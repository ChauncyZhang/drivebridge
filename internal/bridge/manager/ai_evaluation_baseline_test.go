package manager

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationPreparesOnlyAnIndependentlyVerifiedOrdinaryFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	core.Remotes[0].AccountRoot = true
	core.Remotes[0].FolderToken = accountToken(core.Profiles[0].ID)
	require.NoError(t, config.Save(m.ConfigFile(), core))
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	manifestPath, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	manifest, _, err := loadEvaluationManifest(manifestPath)
	require.NoError(t, err)
	slot := ai.AutonomyRunSlot{CaseID: "merge-same-line-compatible", Layer: "model", Platform: "portable", Repetition: 1}
	values, err := evaluationMountedInputs(manifest, manifestPath, slot.CaseID)
	require.NoError(t, err)
	commit := strings.Repeat("a", 40)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, SourceCommit: commit, JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "resume.json")}
	request := AIEvaluationFilePreparation{Slot: slot, ExecutionID: uuid.NewString()}
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	budget := ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format("2006-01-02"), ResetAt: day.Add(24 * time.Hour), Used: 1, Limit: 2, Remaining: 1}
	baseline := model.AIEvaluationFileBaseline{EntryID: model.EntryID(uuid.NewString()), Generation: 8,
		SnapshotID: model.SnapshotID(uuid.NewString()), BaseSHA256: digestEvaluationBytes([]byte(*values.Base)),
		File: model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(),
			SHA256: digestEvaluationBytes([]byte(*values.Remote)), StartedAt: now, CompletedAt: now},
		ObjectSHA256: strings.Repeat("c", 64), ParentSHA256: strings.Repeat("d", 64)}
	var wrongBuild, wrongBytes atomic.Bool
	wrongBuild.Store(true)
	wrongBytes.Store(true)
	url, instance, pid := serveEvaluationTestEndpoint(t, m, "", func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/evaluation-build":
			if wrongBuild.Load() {
				return strings.Repeat("f", 40), true
			}
			return commit, true
		case "/budget-usage":
			return budget, true
		}
		return nil, false
	})
	require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: instance, PID: pid, Address: url, KeyRef: "control.key"}))
	keyPath := filepath.Join(root, "control.key")
	require.NoError(t, os.WriteFile(keyPath, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(keyPath, false))
	var observations, discoveries atomic.Int32
	account := evaluationAccountSHA256(spec)
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: baseline.EntryID}
	workerURL, workerInstance, workerPID := serveEvaluationTestEndpoint(t, m, mount, func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/ai/evaluation-baseline":
			var in evaluationBaselineIPCRequest
			if decodeInput(r, &in) != nil || in.SourceCommit != commit || in.AccountSHA256 != account ||
				in.Baseline != (model.AIEvaluationBaselineRequest{ExecutionID: request.ExecutionID, BaseSHA256: baseline.BaseSHA256, RemoteSHA256: baseline.File.SHA256}) {
				return nil, false
			}
			observations.Add(1)
			if wrongBytes.Load() {
				wrong := baseline
				wrong.File.SHA256 = digestEvaluationBytes([]byte("unrelated provider bytes"))
				return wrong, true
			}
			return baseline, true
		case "/ai/evaluation-failure":
			var in evaluationFailureIPCRequest
			if decodeInput(r, &in) != nil || in.SourceCommit != commit || in.AccountSHA256 != account ||
				in.Source != (model.AIEvaluationFailureRequest{ExecutionID: request.ExecutionID, Target: target, Generation: 9, RequireConflict: true}) {
				return nil, false
			}
			discoveries.Add(1)
			return nil, true
		}
		return nil, false
	})
	require.NoError(t, m.writeEndpoint(mount, endpoint{SchemaVersion: 1, MountID: mount, ConfigFile: m.ConfigFile(), InstanceID: workerInstance, PID: workerPID, Address: workerURL, KeyRef: "ipc.key"}))
	keyPath = filepath.Join(spec.Paths.Root, "ipc.key")
	require.NoError(t, os.WriteFile(keyPath, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(keyPath, false))

	call := AIEvaluationResumeRequest{PrepareFile: &request}
	_, err = m.ResumeAIEvaluation(ctx, opts, call)
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, observations.Load())
	wrongBuild.Store(false)
	_, err = m.ResumeAIEvaluation(ctx, opts, call)
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, discoveries.Load())
	wrongBytes.Store(false)
	status, err := m.ResumeAIEvaluation(ctx, opts, call)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_save", status.State)
	require.Equal(t, &baseline, status.Baseline)
	require.Equal(t, target, status.Preparation.Target)
	require.Equal(t, baseline.Generation+1, status.Preparation.Generation)
	require.Equal(t, digestEvaluationBytes([]byte(*values.Local)), status.Preparation.LocalSHA256)
	require.Equal(t, baseline.File.SHA256, status.Preparation.BeforeSHA256)
	require.Equal(t, &budget, status.Budget)
	require.Nil(t, status.Original)
	require.Zero(t, status.VerifiedRuns)

	reopened, err := newManager(m.options, dependencies{domain: m.domain})
	require.NoError(t, err)
	defer reopened.Close()
	after, err := reopened.ResumeAIEvaluation(ctx, opts, call)
	require.NoError(t, err)
	require.Equal(t, status, after)
	require.EqualValues(t, 2, observations.Load(), "restart must retain the original verified baseline")
	require.EqualValues(t, 2, discoveries.Load())
	other := request
	other.ExecutionID = uuid.NewString()
	_, err = reopened.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{PrepareFile: &other})
	require.ErrorIs(t, err, ErrPending)
}
