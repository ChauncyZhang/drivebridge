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

func TestAIEvaluationBindsDiscoveredEpisodeAfterIntakeAndRestart(t *testing.T) {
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
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer repo.Close()
	manifestPath, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	commit := strings.Repeat("a", 40)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, SourceCommit: commit, JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "resume.json")}
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: model.EntryID(uuid.NewString())}
	prepare := AIEvaluationPreparation{Slot: ai.AutonomyRunSlot{CaseID: "merge-independent-owner-date", Layer: "model", Platform: "portable", Repetition: 1},
		ExecutionID: uuid.NewString(), Target: target, BeforeSHA256: strings.Repeat("b", 64), Generation: 4}
	source := model.AIFailure{SchemaVersion: 1, Seq: 1, Domain: "file", Target: target, EpisodeID: uuid.NewString(),
		EvidenceHash: strings.Repeat("c", 64), SourceBinding: strings.Repeat("d", 64), Generation: prepare.Generation,
		Failure: model.OnlineFailure{Cause: "text_overlap", Outcome: "not_dispatched"}}
	source.Target.ConflictID = model.ConflictID(uuid.NewString())
	url, instance, pid := serveEvaluationTestEndpoint(t, m, "", func(r *http.Request) (any, bool) {
		if r.URL.Path == "/evaluation-build" {
			return commit, true
		}
		result, err := m.aiDispatch(r, repo, nil, nil)
		return result, err == nil
	})
	require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: instance, PID: pid, Address: url, KeyRef: "control.key"}))
	require.NoError(t, os.WriteFile(filepath.Join(root, "control.key"), []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(filepath.Join(root, "control.key"), false))

	var calls atomic.Int32
	workerURL, workerInstance, workerPID := serveEvaluationTestEndpoint(t, m, mount, func(r *http.Request) (any, bool) {
		var in evaluationFailureIPCRequest
		if r.URL.Path != "/ai/evaluation-failure" || decodeInput(r, &in) != nil || in.SourceCommit != commit ||
			in.AccountSHA256 != evaluationAccountSHA256(spec) ||
			in.Source != (model.AIEvaluationFailureRequest{ExecutionID: prepare.ExecutionID, Target: target, Generation: prepare.Generation, RequireConflict: true}) {
			return nil, false
		}
		calls.Add(1)
		return source, true
	})
	require.NoError(t, m.writeEndpoint(mount, endpoint{SchemaVersion: 1, MountID: mount, ConfigFile: m.ConfigFile(), InstanceID: workerInstance,
		PID: workerPID, Address: workerURL, KeyRef: "ipc.key"}))
	require.NoError(t, os.WriteFile(filepath.Join(spec.Paths.Root, "ipc.key"), []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(filepath.Join(spec.Paths.Root, "ipc.key"), false))

	first, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{Prepare: &prepare})
	require.NoError(t, err)
	require.Equal(t, "awaiting_original_task", first.State)
	require.Equal(t, &source, first.Failure)
	require.Nil(t, first.Original)
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{AttachTaskID: uuid.NewString()})
	require.ErrorIs(t, err, ErrConfig)
	before, err := repo.Tasks(ctx)
	require.NoError(t, err)
	require.Empty(t, before, "evaluation cannot create work ahead of real intake")
	require.NoError(t, os.Remove(filepath.Join(spec.Paths.Root, "ipc.json")))

	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	_, err = repo.AcceptFailurePage(ctx, scope, model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: scope.ProfileID,
		IdentityHash: scope.IdentityHash, Through: 1, Next: 1, Done: true, Items: []model.AIFailure{source}}, 0)
	require.NoError(t, err)
	original, err := repo.OriginalEvaluationTask(ctx, scope, source)
	require.NoError(t, err)
	require.NotNil(t, original)

	reopened, err := newManager(m.options, dependencies{domain: m.domain})
	require.NoError(t, err)
	defer reopened.Close()
	recovered, err := reopened.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, original.ID, recovered.Original.TaskID)
	require.Equal(t, original.CycleID, recovered.Original.CycleID)
	require.Equal(t, source.EpisodeID, recovered.Original.EpisodeID)
	require.EqualValues(t, 1, calls.Load(), "original worker lookup must not run again after resume")
	require.Equal(t, first.Budget, recovered.Budget)
	after, err := repo.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, "waiting_slot", after[0].State)
}
