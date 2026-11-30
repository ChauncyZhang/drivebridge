package manager

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationResumeKeepsOriginalTaskAndBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	core.Remotes[0].AccountRoot = true
	core.Remotes[0].FolderToken = accountToken(core.Profiles[0].ID)
	require.NoError(t, config.Save(m.ConfigFile(), core))
	settings := config.DefaultAISettings()
	settings.Budgets.DailyCalls = 1
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), settings.Revision, settings)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer repo.Close()
	profile := core.Profiles[0]
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: profile.ID, EntryID: model.EntryID(uuid.NewString()), JobID: model.JobID(uuid.NewString()), DiagnosticCycle: uuid.NewString()}
	original, err := repo.Enqueue(ctx, target, "controlled", "before")
	require.NoError(t, err)
	original.OwnerKey = strings.Repeat("b", 64)
	original.EpisodeID = uuid.NewString()
	original, err = repo.SaveTask(ctx, original)
	require.NoError(t, err)
	id, err := repo.ReserveCall(ctx, original.CycleID, "diagnose", settings.Budgets, time.Now())
	require.NoError(t, err)
	require.NoError(t, repo.FinishCall(ctx, id, ai.Usage{}, time.Now()))
	closeServer, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	require.NoError(t, err)
	stopServer := sync.OnceFunc(closeServer)
	defer stopServer()

	manifest, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	options := AIEvaluationResumeOptions{ManifestPath: manifest, JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "resume.json"), SourceCommit: strings.Repeat("a", 40)}
	slot := ai.AutonomyRunSlot{CaseID: "merge-docx-independent-paragraphs", Layer: "model", Platform: "portable", Repetition: 1}
	prepare := AIEvaluationPreparation{Slot: slot, ExecutionID: uuid.NewString(), Target: target, BeforeSHA256: strings.Repeat("c", 64)}
	first, err := m.ResumeAIEvaluation(ctx, options, AIEvaluationResumeRequest{Prepare: &prepare})
	require.NoError(t, err)
	require.Equal(t, "awaiting_original_task", first.State)
	require.Equal(t, 1, first.Budget.Used)
	require.Zero(t, first.Budget.Remaining)
	require.Zero(t, first.VerifiedRuns)

	binary, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, binary, "-test.run=^TestAIEvaluationResumeChild$")
	child.Env = append(os.Environ(), "DRIVEBRIDGE_EVALUATION_TEST_CHILD=1", "DRIVEBRIDGE_EVALUATION_TEST_CONFIG="+m.ConfigFile(),
		"DRIVEBRIDGE_EVALUATION_TEST_MANIFEST="+manifest, "DRIVEBRIDGE_EVALUATION_TEST_JOURNAL="+options.JournalPath,
		"DRIVEBRIDGE_EVALUATION_TEST_COMMIT="+options.SourceCommit, "DRIVEBRIDGE_EVALUATION_TEST_ORIGINAL="+original.ID)
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, string(output))
	require.Equal(t, 73, exit.ExitCode(), string(output))
	attached, err := m.ResumeAIEvaluation(ctx, options, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, "waiting_daily_budget", attached.State)
	require.Equal(t, original.ID, attached.Original.TaskID)
	require.Equal(t, original.CycleID, attached.Original.CycleID)
	require.Equal(t, original.EpisodeID, attached.Original.EpisodeID)
	require.Equal(t, original.OwnerKey, attached.Original.OwnerKey)
	_, err = m.ResumeAIEvaluation(ctx, options, AIEvaluationResumeRequest{AttachTaskID: uuid.NewString()})
	require.ErrorIs(t, err, ErrInstanceChanged)

	_, err = m.ResumeAIEvaluation(ctx, options, AIEvaluationResumeRequest{Prepare: &AIEvaluationPreparation{
		Slot: slot, ExecutionID: uuid.NewString(), Target: target, BeforeSHA256: prepare.BeforeSHA256}})
	require.ErrorIs(t, err, ErrPending)
	changedBuild := options
	changedBuild.SourceCommit = strings.Repeat("d", 40)
	_, err = m.ResumeAIEvaluation(ctx, changedBuild, AIEvaluationResumeRequest{})
	require.ErrorIs(t, err, ErrInstanceChanged)

	clone, err := newManager(m.options, dependencies{domain: m.domain})
	require.NoError(t, err)
	defer clone.Close()
	after, err := clone.ResumeAIEvaluation(ctx, options, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, attached.Original, after.Original)
	require.Equal(t, attached.Budget, after.Budget)
	require.Equal(t, attached.State, after.State)
	require.False(t, after.Passed)
	require.Equal(t, runtime.GOOS, after.Platform)
	stopServer()
	unavailable, err := clone.ResumeAIEvaluation(ctx, options, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, "original_task_unavailable", unavailable.State)
	require.Equal(t, attached.Original, unavailable.Original)
	require.Equal(t, attached.Budget, unavailable.Budget)
}

func TestAIEvaluationResumeChild(t *testing.T) {
	if os.Getenv("DRIVEBRIDGE_EVALUATION_TEST_CHILD") != "1" {
		t.Skip("evaluated from the restart test")
	}
	m, err := New(Options{ConfigFile: os.Getenv("DRIVEBRIDGE_EVALUATION_TEST_CONFIG")})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, err = m.ResumeAIEvaluation(ctx, AIEvaluationResumeOptions{
		ManifestPath: os.Getenv("DRIVEBRIDGE_EVALUATION_TEST_MANIFEST"),
		JournalPath:  os.Getenv("DRIVEBRIDGE_EVALUATION_TEST_JOURNAL"),
		SourceCommit: os.Getenv("DRIVEBRIDGE_EVALUATION_TEST_COMMIT"),
	}, AIEvaluationResumeRequest{AttachTaskID: os.Getenv("DRIVEBRIDGE_EVALUATION_TEST_ORIGINAL")})
	require.NoError(t, err)
	// End the driver immediately after the journal commit, before its normal cleanup.
	os.Exit(73)
}

func TestAIEvaluationBudgetRemainsMonotonicAcrossResume(t *testing.T) {
	day := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)
	reset := day.Add(24 * time.Hour)
	old := ai.BudgetUsage{SchemaVersion: 1, DayUTC: "2026-01-12", ResetAt: reset, Used: 1, Limit: 1, Remaining: 0}
	require.True(t, validEvaluationBudget(old, &old, reset.Add(-time.Second)))
	rolledBack := old
	rolledBack.Used, rolledBack.Remaining = 0, 1
	require.False(t, validEvaluationBudget(rolledBack, &old, reset.Add(-time.Second)))
	newDay := ai.BudgetUsage{SchemaVersion: 1, DayUTC: "2026-01-13", ResetAt: reset.Add(24 * time.Hour), Limit: 1, Remaining: 1}
	require.False(t, validEvaluationBudget(newDay, &old, reset.Add(-time.Second)))
	require.True(t, validEvaluationBudget(newDay, &old, reset))
	require.Equal(t, "waiting_cycle_budget", evaluationTaskState(ai.Task{Wait: &ai.WaitState{Reason: ai.WaitCycleBudget}}))
}
