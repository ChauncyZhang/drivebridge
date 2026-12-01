package manager

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

func TestAIRetainedConnectionProbeResumesOriginalWithoutMount(t *testing.T) {
	for _, scenario := range []string{"queued", "changed_configuration", "cycle_budget", "canceled", "current_owner", "disabled", "missing_evidence"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			var calls atomic.Int32
			server := connectionProbeServer(t, &calls)
			defer server.Close()
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "original-model"
			settings.SecretRef, settings.AllowedMounts = "local:"+uuid.NewString(), []model.MountID{mount}
			settings.Budgets.CycleCalls = 2
			if scenario == "cycle_budget" {
				settings.Budgets.CycleCalls = 1
			}
			require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("synthetic-retained-probe-key")))
			settingsPath := config.AISettingsPath(m.ConfigFile())
			settings, err = config.SaveAISettings(ctx, settingsPath, 0, settings)
			require.NoError(t, err)
			original := newNativeRetainedReceiptRepository(t, ctx, m, root)
			configID := hashConfig(m.ConfigFile())
			probe, err := original.EnqueueConnectionProbe(ctx, configID, settings)
			require.NoError(t, err)
			now := time.Now().UTC()
			attempt, err := original.ReserveCall(ctx, probe.CycleID, "diagnose", settings.Budgets, now)
			require.NoError(t, err)
			require.NoError(t, original.FinishCall(ctx, attempt, ai.Usage{}, now))
			if scenario == "changed_configuration" || scenario == "cycle_budget" {
				probe.State = "waiting_condition"
				probe.Wait = &ai.WaitState{Reason: ai.WaitAIConfiguration,
					Condition: ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(settings)},
					TaskID:    probe.ID, CycleID: probe.CycleID, Target: probe.Target, ResumeState: "queued", Since: now}
				probe, err = original.SaveTask(ctx, probe)
				require.NoError(t, err)
			}
			if scenario == "canceled" {
				probe, err = original.Cancel(ctx, probe.ID)
				require.NoError(t, err)
			}
			require.NoError(t, original.Close())
			require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-retained-probe")
				return nil
			}))
			settings.Model = "current-model"
			if scenario == "disabled" {
				settings.Mode = "off"
			}
			settings, err = config.SaveAISettings(ctx, settingsPath, settings.Revision, settings)
			require.NoError(t, err)
			current, err := m.aiRoot(ctx)
			require.NoError(t, err)
			currentRepo := newNativeRetainedReceiptRepository(t, ctx, m, current)
			defer currentRepo.Close()
			if scenario == "current_owner" {
				replacement, err := currentRepo.EnqueueConnectionProbe(ctx, configID, settings)
				require.NoError(t, err)
				require.NotEqual(t, probe.ID, replacement.ID)
			}
			secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
			defer secrets.Close()
			closeServer, err := m.serveAI(ctx, current, currentRepo, nil, &ai.Runner{Repository: currentRepo})
			require.NoError(t, err)
			defer closeServer()
			canResume := scenario == "queued" || scenario == "changed_configuration"
			if canResume {
				for range 2 {
					var reported ai.Task
					require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &reported))
					require.Equal(t, probe.ID, reported.ID, "the current control API must return the original probe")
					require.Equal(t, probe.CycleID, reported.CycleID)
				}
				currentTask, err := currentRepo.ConnectionProbeOwner(ctx, configID)
				require.NoError(t, err)
				require.Nil(t, currentTask)
			}
			if scenario == "missing_evidence" {
				artifact := filepath.Join(root, "artifacts", probe.EvidenceArchive)
				proof, err := os.ReadFile(artifact)
				require.NoError(t, err)
				require.NoError(t, os.Remove(artifact))
				var reported ai.Task
				require.Error(t, m.callAI(ctx, "/probe", struct{}{}, &reported))
				currentTask, err := currentRepo.ConnectionProbeOwner(ctx, configID)
				require.NoError(t, err)
				require.Nil(t, currentTask, "missing original evidence cannot buy a replacement probe")
				var after string
				advanced, err := m.tickRetainedAI(ctx, current, &after, currentRepo, secrets)
				require.ErrorIs(t, err, ai.ErrEvidenceIntegrity)
				require.False(t, advanced)
				require.NoError(t, os.WriteFile(artifact, proof, 0600))
			}
			var after string
			advanced, err := m.tickRetainedAI(ctx, current, &after, currentRepo, secrets)
			require.NoError(t, err)
			canResume = canResume || scenario == "missing_evidence"
			require.Equal(t, canResume, advanced, "original configuration probe needs no original mount process")
			readback := offlineCoordinatedChargeRepository(t, m, root)
			defer readback.Close()
			got, err := readback.Task(ctx, probe.ID)
			require.NoError(t, err)
			require.Equal(t, probe.CycleID, got.CycleID)
			require.Equal(t, probe.Target, got.Target)
			if canResume {
				require.Equal(t, "completed", got.State)
				require.EqualValues(t, 1, calls.Load())
				if scenario == "changed_configuration" {
					require.Len(t, got.WaitHistory, 1)
					require.Equal(t, probe.Wait.Condition, got.WaitHistory[0].Condition)
				}
			} else {
				require.Equal(t, probe.Revision, got.Revision)
				require.Equal(t, probe.State, got.State)
				require.Zero(t, calls.Load())
			}
			usage, err := readback.BudgetUsage(ctx, settings.Budgets.DailyCalls, now)
			require.NoError(t, err)
			require.Equal(t, 1+int(calls.Load()), usage.Used)
		})
	}
}

func TestAIProbeReusesOrRefreshesCompletedOriginalAfterStateMove(t *testing.T) {
	for _, scenario := range []string{"cached", "changed", "changed_live", "exhausted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			var calls atomic.Int32
			server := connectionProbeServer(t, &calls)
			defer server.Close()
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "original-model"
			settings.SecretRef, settings.AllowedMounts = "local:"+uuid.NewString(), []model.MountID{mount}
			settings.Budgets.CycleCalls = 2
			if scenario == "exhausted" {
				settings.Budgets.CycleCalls = 1
			}
			require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("synthetic-retained-probe-key")))
			settingsPath := config.AISettingsPath(m.ConfigFile())
			settings, err := config.SaveAISettings(ctx, settingsPath, 0, settings)
			require.NoError(t, err)
			secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
			defer secrets.Close()
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			original := newNativeRetainedReceiptRepository(t, ctx, m, root)
			configID := hashConfig(m.ConfigFile())
			probe, err := original.EnqueueConnectionProbe(ctx, configID, settings)
			require.NoError(t, err)
			runner := ai.Runner{Repository: original, Process: m.aiProcessor(original, secrets)}
			require.NoError(t, runner.TickTask(ctx, probe))
			completed, err := original.Task(ctx, probe.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", completed.State)
			require.EqualValues(t, 1, calls.Load())
			require.NoError(t, original.Close())
			require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-completed-probe")
				return nil
			}))
			if scenario != "cached" {
				settings.Model = "updated-model"
				settings, err = config.SaveAISettings(ctx, settingsPath, settings.Revision, settings)
				require.NoError(t, err)
			}
			currentRoot, err := m.aiRoot(ctx)
			require.NoError(t, err)
			current := newNativeRetainedReceiptRepository(t, ctx, m, currentRoot)
			defer current.Close()
			closeServer, err := m.serveAI(ctx, currentRoot, current, nil, &ai.Runner{Repository: current})
			require.NoError(t, err)
			defer closeServer()
			var releaseOriginal func()
			if scenario == "changed_live" {
				live := offlineCoordinatedChargeRepository(t, m, root)
				releaseServer, err := m.serveAI(ctx, root, live, nil, &ai.Runner{Repository: live})
				require.NoError(t, err)
				releaseOriginal = sync.OnceFunc(func() {
					releaseServer()
					require.NoError(t, live.Close())
				})
				defer releaseOriginal()
				observed, err := m.findRetainedConnectionProbe(ctx, current, "", false, false)
				require.NoError(t, err)
				require.NotNil(t, observed)
				require.False(t, observed.observed.Offline)
			}
			checkIdentity := func(got ai.Task) {
				t.Helper()
				require.Equal(t, probe.ID, got.ID, "refresh must target the old owner")
				require.Equal(t, probe.CycleID, got.CycleID)
				require.Equal(t, probe.Target, got.Target)
			}
			request := func() ai.Task {
				t.Helper()
				var got ai.Task
				require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &got))
				checkIdentity(got)
				return got
			}
			var first ai.Task
			if scenario == "changed" {
				type response struct {
					task ai.Task
					err  error
				}
				responses := make(chan response, 2)
				for range 2 {
					go func() {
						var got ai.Task
						err := m.callAI(ctx, "/probe", struct{}{}, &got)
						responses <- response{got, err}
					}()
				}
				a, b := <-responses, <-responses
				require.NoError(t, a.err)
				require.NoError(t, b.err)
				checkIdentity(a.task)
				checkIdentity(b.task)
				require.Equal(t, a.task.Revision, b.task.Revision)
				first = a.task
			} else {
				first = request()
			}
			if scenario == "cached" {
				require.Equal(t, "completed", first.State)
				require.Equal(t, completed.Revision, first.Revision)
			} else {
				require.Equal(t, "queued", first.State)
				require.Greater(t, first.Revision, completed.Revision)
				require.Equal(t, first.Revision, request().Revision)
				if releaseOriginal != nil {
					releaseOriginal()
				}
				var after string
				advanced, err := m.tickRetainedAI(ctx, currentRoot, &after, current, secrets)
				require.NoError(t, err)
				require.True(t, advanced)
			}
			final := request()
			if scenario == "exhausted" {
				require.Equal(t, "waiting_condition", final.State)
				require.NotNil(t, final.Wait)
				require.Equal(t, ai.WaitCycleBudget, final.Wait.Reason)
			} else {
				require.Equal(t, "completed", final.State)
			}
			expectedCalls := int32(1)
			if scenario == "changed" || scenario == "changed_live" {
				expectedCalls++
			}
			require.Equal(t, expectedCalls, calls.Load())
			currentTask, err := current.ConnectionProbeOwner(ctx, configID)
			require.NoError(t, err)
			require.Nil(t, currentTask)
			var listed []ai.Task
			require.NoError(t, m.callAI(ctx, "/tasks", nil, &listed))
			require.Len(t, listed, 1)
			require.Equal(t, final.ID, listed[0].ID)
			require.Equal(t, final.Revision, listed[0].Revision)
			var overview ai.FailureOverview
			require.NoError(t, m.callAI(ctx, "/overview", nil, &overview))
			require.Len(t, overview.Tasks, 1)
			require.Equal(t, final.ID, overview.Tasks[0].ID)
			require.Equal(t, final.Revision, overview.Tasks[0].Revision)
		})
	}
}

func TestAILegacyRetainedProbeKeepsOriginalCyclesAndCancellation(t *testing.T) {
	for _, scenario := range []string{"background", "exhausted", "canceled", "current_unindexed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			legacy, err := ai.OpenRepository(root)
			require.NoError(t, err)
			older, err := legacy.Enqueue(ctx, model.AITarget{MountID: mount, DiagnosticCycle: "probe:1"}, "probe", "1")
			require.NoError(t, err)
			older.State, older.CreatedAt = "completed", older.CreatedAt.Add(-time.Hour)
			older, err = legacy.SaveTask(ctx, older)
			require.NoError(t, err)
			probe, err := legacy.Enqueue(ctx, model.AITarget{MountID: mount, DiagnosticCycle: "probe:2"}, "probe", "2")
			require.NoError(t, err)
			unattributed, err := legacy.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-unattributed-probe"}, "probe", "unattributed")
			require.NoError(t, err)
			unattributed, err = legacy.Cancel(ctx, unattributed.ID)
			require.NoError(t, err)
			settings := config.DefaultAISettings()
			settings.Budgets.CycleCalls = 2
			if scenario == "exhausted" {
				settings.Budgets.CycleCalls = 1
			}
			now := time.Now().UTC()
			attempt, err := legacy.ReserveCall(ctx, older.CycleID, "diagnose", settings.Budgets, now)
			require.NoError(t, err)
			require.NoError(t, legacy.FinishCall(ctx, attempt, ai.Usage{}, now))
			if scenario == "canceled" {
				probe, err = legacy.Cancel(ctx, probe.ID)
				require.NoError(t, err)
			}
			require.NoError(t, legacy.Close())
			var calls atomic.Int32
			server := connectionProbeServer(t, &calls)
			defer server.Close()
			settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "legacy-resumed-model"
			settings.SecretRef, settings.AllowedMounts = "local:"+uuid.NewString(), []model.MountID{mount}
			require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("synthetic-legacy-probe-key")))
			settings, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
			require.NoError(t, err)
			original := newNativeRetainedReceiptRepository(t, ctx, m, root)
			configID := hashConfig(m.ConfigFile())
			unindexed, err := original.ConnectionProbeOwner(ctx, configID)
			require.NoError(t, err)
			require.Nil(t, unindexed)
			require.NoError(t, original.Close())
			require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-legacy-probe")
				return nil
			}))
			currentRoot, err := m.aiRoot(ctx)
			require.NoError(t, err)
			if scenario == "current_unindexed" {
				legacyCurrent, err := ai.OpenRepository(currentRoot)
				require.NoError(t, err)
				_, err = legacyCurrent.Enqueue(ctx, model.AITarget{MountID: mount, DiagnosticCycle: "probe:3"}, "probe", "3")
				require.NoError(t, err)
				require.NoError(t, legacyCurrent.Close())
			}
			current := newNativeRetainedReceiptRepository(t, ctx, m, currentRoot)
			defer current.Close()
			closeServer, err := m.serveAI(ctx, currentRoot, current, nil, &ai.Runner{Repository: current})
			require.NoError(t, err)
			defer closeServer()
			request := func() ai.Task {
				t.Helper()
				var got ai.Task
				require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &got))
				require.Equal(t, probe.ID, got.ID)
				require.Equal(t, probe.CycleID, got.CycleID)
				require.Equal(t, probe.Target, got.Target)
				return got
			}
			if scenario == "exhausted" || scenario == "canceled" {
				request()
			}
			secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
			defer secrets.Close()
			var after string
			advanced, err := m.tickRetainedAI(ctx, currentRoot, &after, current, secrets)
			require.NoError(t, err)
			require.Equal(t, scenario == "background" || scenario == "exhausted", advanced)
			if scenario == "current_unindexed" {
				require.Zero(t, calls.Load())
				owner, err := current.ConnectionProbeOwner(ctx, configID)
				require.NoError(t, err)
				require.Nil(t, owner, "retained scheduler cannot bind or supersede a current legacy task")
				return
			}
			got := request()
			switch scenario {
			case "background":
				require.Equal(t, "completed", got.State)
				require.EqualValues(t, 1, calls.Load())
			case "exhausted":
				require.Equal(t, "waiting_condition", got.State)
				require.Equal(t, ai.WaitCycleBudget, got.Wait.Reason)
				require.Zero(t, calls.Load())
			case "canceled":
				require.Equal(t, "canceled", got.State)
				require.True(t, got.CancellationRequested)
				require.Zero(t, calls.Load())
			}
			replacement, err := current.ConnectionProbeOwner(ctx, configID)
			require.NoError(t, err)
			require.Nil(t, replacement)
			readback := offlineCoordinatedChargeRepository(t, m, root)
			defer readback.Close()
			preserved, err := readback.Task(ctx, older.ID)
			require.NoError(t, err)
			require.Equal(t, older.Revision, preserved.Revision)
			require.Equal(t, older.CycleID, preserved.CycleID)
			unowned, err := readback.Task(ctx, unattributed.ID)
			require.NoError(t, err)
			require.Equal(t, unattributed, unowned)
			usage, err := readback.BudgetUsage(ctx, settings.Budgets.DailyCalls, now)
			require.NoError(t, err)
			require.Equal(t, 1+int(calls.Load()), usage.Used)
		})
	}
}

func TestAILegacyProbeResumesFromUnchangedStateDirectory(t *testing.T) {
	for _, scenario := range []string{"enabled", "enabled_after_start", "exhausted", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, stopFixture := fixture(t, nil)
			defer stopFixture()
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			legacy, err := ai.OpenRepository(root)
			require.NoError(t, err)
			previous, err := legacy.Enqueue(ctx, model.AITarget{MountID: mount, DiagnosticCycle: "probe:1"}, "probe", "1")
			require.NoError(t, err)
			previous.State = "completed"
			previous, err = legacy.SaveTask(ctx, previous)
			require.NoError(t, err)
			probe, err := legacy.Enqueue(ctx, model.AITarget{MountID: mount, DiagnosticCycle: "probe:2"}, "probe", "2")
			require.NoError(t, err)
			settings := config.DefaultAISettings()
			settings.Budgets.CycleCalls = 2
			if scenario == "exhausted" {
				settings.Budgets.CycleCalls = 1
			}
			now := time.Now().UTC()
			attempt, err := legacy.ReserveCall(ctx, previous.CycleID, "diagnose", settings.Budgets, now)
			require.NoError(t, err)
			require.NoError(t, legacy.FinishCall(ctx, attempt, ai.Usage{}, now))
			if scenario == "canceled" {
				probe, err = legacy.Cancel(ctx, probe.ID)
				require.NoError(t, err)
			}
			require.NoError(t, legacy.Close())

			var calls atomic.Int32
			server := connectionProbeServer(t, &calls)
			defer server.Close()
			settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "legacy-startup-model"
			if scenario == "enabled_after_start" {
				settings.Mode = "off"
			}
			settings.SecretRef, settings.AllowedMounts = "local:"+uuid.NewString(), []model.MountID{mount}
			require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("synthetic-startup-probe-key")))
			path := config.AISettingsPath(m.ConfigFile())
			settings, err = config.SaveAISettings(ctx, path, 0, settings)
			require.NoError(t, err)

			runnerCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- m.RunAIRunner(runnerCtx) }()
			t.Cleanup(func() {
				stop()
				require.NoError(t, <-done)
			})
			tasks := func() ([]ai.Task, bool) {
				check, cancel := context.WithTimeout(runnerCtx, 300*time.Millisecond)
				defer cancel()
				var rows []ai.Task
				ok := m.callAI(check, "/tasks", nil, &rows) == nil && len(rows) == 2
				return rows, ok
			}
			var rows []ai.Task
			require.Eventually(t, func() bool {
				var ok bool
				rows, ok = tasks()
				return ok
			}, 6*time.Second, 30*time.Millisecond)
			require.Equal(t, previous.ID, rows[0].ID)
			require.Equal(t, probe.ID, rows[1].ID)
			if scenario == "enabled_after_start" {
				require.Never(t, func() bool {
					observed, ok := tasks()
					return calls.Load() != 0 || ok && (observed[1].Revision != probe.Revision || observed[1].State != "queued")
				}, 1500*time.Millisecond, 50*time.Millisecond)
				settings.Mode = "diagnose"
				_, err = config.SaveAISettings(ctx, path, settings.Revision, settings)
				require.NoError(t, err)
			}
			expectedState := "completed"
			expectedCalls := int32(1)
			switch scenario {
			case "exhausted":
				expectedState, expectedCalls = "waiting_condition", 0
			case "canceled":
				expectedState, expectedCalls = "canceled", 0
			}
			deadline := 5 * time.Second
			if scenario == "enabled_after_start" {
				deadline = 15 * time.Second
			}
			require.Eventuallyf(t, func() bool {
				observed, ok := tasks()
				if !ok || observed[1].State != expectedState {
					return false
				}
				rows = observed
				return true
			}, deadline, 30*time.Millisecond, "startup must automatically settle the existing probe as %s without calling /probe", expectedState)
			require.Equal(t, probe.ID, rows[1].ID)
			require.Equal(t, probe.Target, rows[1].Target)
			require.Equal(t, probe.CycleID, rows[1].CycleID)
			require.Equal(t, previous.Revision, rows[0].Revision)
			if scenario == "exhausted" {
				require.NotNil(t, rows[1].Wait)
				require.Equal(t, ai.WaitCycleBudget, rows[1].Wait.Reason)
			}
			if scenario == "canceled" {
				require.True(t, rows[1].CancellationRequested)
				require.Equal(t, probe.Revision, rows[1].Revision)
			}
			require.Equal(t, expectedCalls, calls.Load())
			var usage ai.BudgetUsage
			require.NoError(t, m.callAI(ctx, "/budget-usage", nil, &usage))
			require.Equal(t, 1+int(expectedCalls), usage.Used)
		})
	}
}
