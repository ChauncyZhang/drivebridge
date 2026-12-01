package manager

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationBatchIncludesDocumentFormatFixtures(t *testing.T) {
	path, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	manifest, _, err := loadEvaluationManifest(path)
	require.NoError(t, err)
	slots, err := evaluationBatchSlots(manifest, path)
	require.NoError(t, err)
	for _, name := range []string{"format-mark-chinese", "format-span", "format-underline"} {
		require.Contains(t, slots, ai.AutonomyRunSlot{CaseID: name, Layer: "model", Platform: "portable", Repetition: 1})
		fixture, err := evaluationMountedInputs(manifest, path, name)
		require.NoError(t, err)
		require.Equal(t, string(model.KindDocx), fixture.Kind)
		require.Equal(t, fixture.Base, fixture.Remote)
	}
}

func TestAIEvaluationBatchIncludesOverlappingDocumentMerge(t *testing.T) {
	path, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	manifest, _, err := loadEvaluationManifest(path)
	require.NoError(t, err)
	slots, err := evaluationBatchSlots(manifest, path)
	require.NoError(t, err)
	const name = "merge-docx-combined-sentence"
	require.Contains(t, slots, ai.AutonomyRunSlot{CaseID: name, Layer: "model", Platform: "portable", Repetition: 1})
	fixture, err := evaluationMountedInputs(manifest, path, name)
	require.NoError(t, err)
	require.Equal(t, string(model.KindDocx), fixture.Kind)
	require.NotEqual(t, *fixture.Base, *fixture.Remote)
}

func TestAIEvaluationBatchResumesBeforeChoosingAnotherFile(t *testing.T) {
	ctx := t.Context()
	m, _, _, stop := fixture(t, nil)
	defer stop()
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	core.Remotes[0].AccountRoot = true
	core.Remotes[0].FolderToken = accountToken(core.Profiles[0].ID)
	require.NoError(t, config.Save(m.ConfigFile(), core))
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	commit := strings.Repeat("a", 40)
	day := time.Now().UTC().Truncate(24 * time.Hour)
	uses := atomic.Int32{}
	url, instance, pid := serveEvaluationTestEndpoint(t, m, "", func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/evaluation-build":
			return commit, true
		case "/budget-usage":
			uses.Add(1)
			return ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format(time.DateOnly), ResetAt: day.Add(24 * time.Hour), Used: 1, Limit: 1}, true
		}
		return nil, false
	})
	require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(),
		InstanceID: instance, PID: pid, Address: url, KeyRef: "control.key"}))
	key := filepath.Join(root, "control.key")
	require.NoError(t, os.WriteFile(key, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(key, false))
	manifestPath, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	manifest, _, err := loadEvaluationManifest(manifestPath)
	require.NoError(t, err)
	slots, err := evaluationBatchSlots(manifest, manifestPath)
	require.NoError(t, err)
	require.Greater(t, len(slots), 1)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	batch := AIEvaluationResumeOptions{ManifestPath: manifestPath, SourceCommit: commit, JournalPath: filepath.Join(base, "batch")}
	first, err := m.AdvanceAIEvaluationFileBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, &slots[0], first.Selected)
	require.Equal(t, "waiting_daily_budget", first.State)
	require.False(t, first.Passed)
	require.Zero(t, first.VerifiedRuns)
	require.Equal(t, 352, first.Audit.RequiredRuns)
	require.Equal(t, 1, first.PendingJournals)
	require.NotNil(t, first.Active.RunFile)
	require.Nil(t, first.Active.Provision)

	// Pre-existing local work outside the frozen first slot is still resumed
	// before another journal or cloud fixture can be created.
	batch.JournalPath = filepath.Join(base, "with-existing")
	manualPath := filepath.Join(batch.JournalPath, "user-selected.json")
	single := batch
	single.JournalPath = manualPath
	later := slots[len(slots)-1]
	original, err := m.ResumeAIEvaluation(ctx, single, AIEvaluationResumeRequest{RunFile: &AIEvaluationFilePreparation{Slot: later}})
	require.NoError(t, err)
	reopened, err := newManager(m.options, dependencies{domain: m.domain})
	require.NoError(t, err)
	defer reopened.Close()
	for range 2 {
		resumed, err := reopened.AdvanceAIEvaluationFileBatch(ctx, batch)
		require.NoError(t, err)
		require.Equal(t, "waiting_daily_budget", resumed.State)
		require.Equal(t, &later, resumed.Selected)
		require.Equal(t, original.RunFile, resumed.Active.RunFile)
		require.Equal(t, 1, resumed.PendingJournals)
	}
	require.EqualValues(t, 4, uses.Load())
	paths, err := evaluationAuditPaths(batch.JournalPath, nil, 352)
	require.NoError(t, err)
	require.Equal(t, []string{manualPath}, paths)
}
