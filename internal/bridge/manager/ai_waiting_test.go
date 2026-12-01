package manager

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIBudgetWakeRequiresCurrentAuthenticatedWorkerScan(t *testing.T) {
	for _, scenario := range []string{"running", "stopped", "stopped_after_scan", "upgraded_running", "upgraded_stopped_after_scan", "upgraded_model_configuration"} {
		t.Run(scenario, func(t *testing.T) {
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			ctx := context.Background()
			stores := make(chan *store.Store, 1)
			original := m.factory
			m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
				services, err := original(ctx, spec)
				if err == nil {
					stores <- services.store
				}
				return services, err
			}
			if _, err := m.Start(ctx, mount, true); err != nil {
				t.Fatal(err)
			}
			s := <-stores
			folder, err := s.ObserveEntry(ctx, store.Observation{Remote: "controlled-waiting-folder", Kind: model.KindFolder, Token: "controlled-token"})
			if err != nil {
				t.Fatal(err)
			}
			yesterday := time.Now().UTC().Add(-24 * time.Hour)
			failure := model.OnlineFailure{SchemaVersion: 1, ID: "original", Cause: "api_error_unknown", Outcome: "not_dispatched", At: yesterday}
			if err := s.RecordDirectoryOnline(ctx, folder, &failure); err != nil {
				t.Fatal(err)
			}
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", "https://example.invalid/v1/responses", "controlled", []model.MountID{mount}
			if scenario == "upgraded_model_configuration" {
				settings.SecretRef = "local:controlled-credential"
			}
			settings.Budgets.DailyCalls = 1
			settingsFile := config.AISettingsPath(m.options.ConfigFile)
			settings, err = config.SaveAISettings(ctx, settingsFile, 0, settings)
			if err != nil {
				t.Fatal(err)
			}
			root, err := m.aiRoot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := ai.OpenRepository(root)
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			spec, err := m.spec(ctx, mount)
			if err != nil {
				t.Fatal(err)
			}
			scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
			if err := discoverAndObserveTestFailures(ctx, m, repo, scope); err != nil {
				t.Fatal(err)
			}
			tasks, err := repo.Tasks(ctx)
			if err != nil || len(tasks) != 1 {
				t.Fatalf("missing controlled source: %d %v", len(tasks), err)
			}
			task := tasks[0]
			id, err := repo.ReserveCall(ctx, task.CycleID, "diagnose", settings.Budgets, yesterday)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.FinishCall(ctx, id, ai.Usage{}, yesterday); err != nil {
				t.Fatal(err)
			}
			task.State, task.ResumeState, task.LastError = "waiting_condition", "diagnosing", "budget_exhausted"
			task.BudgetStop = &ai.BudgetLimit{Dimension: "daily_calls", Used: 1, Limit: 1}
			task.Wait = &ai.WaitState{Reason: ai.WaitDailyBudget, TaskID: task.ID, CycleID: task.CycleID, OwnerKey: task.OwnerKey, EpisodeID: task.EpisodeID, Target: task.Target, ResumeState: "diagnosing", Condition: ai.ResumeCondition{Event: "day_boundary", NotBefore: yesterday.Add(time.Hour)}}
			if scenario == "upgraded_model_configuration" {
				task.LastError, task.BudgetStop = "unauthorized", nil
				task.Wait.Reason = ai.WaitAIConfiguration
				task.Wait.Condition = ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(settings)}
			}
			if _, err := repo.SaveTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(scenario, "upgraded_") {
				if err := repo.Close(); err != nil {
					t.Fatal(err)
				}
				if err := m.enrollCurrentAIChargeRoot(ctx, root); err != nil {
					t.Fatal(err)
				}
				if err := m.activateNativeChargeRoots(ctx); err != nil {
					t.Fatal(err)
				}
				repo = offlineCoordinatedChargeRepository(t, m, root)
				defer repo.Close()
			}
			if scenario == "upgraded_model_configuration" {
				if err := discoverAndObserveTestFailures(ctx, m, repo, scope); err != nil {
					t.Fatal(err)
				}
				parked, err := repo.Task(ctx, task.ID)
				if err != nil || parked.State != "waiting_condition" {
					t.Fatal("an unchanged model configuration resumed the original", parked.State, err)
				}
				settings.Model = "corrected-model"
				if _, err = config.SaveAISettings(ctx, settingsFile, settings.Revision, settings); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "stopped_after_scan" || scenario == "upgraded_stopped_after_scan" {
				worker, err := m.discoverAIMountFailures(ctx, repo, spec, scope, nil)
				if err != nil || worker.InstanceID == "" {
					t.Fatalf("could not authenticate the previously running worker: %v", err)
				}
				if err := m.Stop(ctx, mount, time.Second); err != nil {
					t.Fatal(err)
				}
				if err := m.observeAIMountFailures(ctx, repo, scope, worker, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				if scenario == "stopped" {
					if err := m.Stop(ctx, mount, time.Second); err != nil {
						t.Fatal(err)
					}
				}
				if err := discoverAndObserveTestFailures(ctx, m, repo, scope); err != nil {
					t.Fatal(err)
				}
			}
			got, err := repo.Task(ctx, task.ID)
			want := "waiting_condition"
			running := scenario == "running" || scenario == "upgraded_running" || scenario == "upgraded_model_configuration"
			if running {
				want = "queued"
			}
			if err != nil || got.State != want || got.CycleID != task.CycleID || got.ID != task.ID {
				t.Fatalf("incorrect runtime wake for %s: %+v %v", scenario, got, err)
			}
			status, err := m.Status(ctx, mount)
			if err != nil || status.Running != running {
				t.Fatal("budget scan changed the user-selected worker lifecycle", status.Running, err)
			}
		})
	}
}

func TestAIBudgetWakeUsesRetainedStateDirCharges(t *testing.T) {
	ctx := context.Background()
	m, original, _, now := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, original)
	var mount model.MountID
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		mount = c.Mounts[0].ID
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-wake-budget")
		return nil
	}))
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NotEqual(t, original.Root, root)

	stores := make(chan *store.Store, 1)
	factory := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		services, err := factory(ctx, spec)
		if err == nil {
			stores <- services.store
		}
		return services, err
	}
	_, err = m.Start(ctx, mount, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, m.Stop(ctx, mount, time.Second)) })
	s := <-stores
	folder, err := s.ObserveEntry(ctx, store.Observation{Remote: "controlled-retained-wake", Kind: model.KindFolder, Token: "controlled-token"})
	require.NoError(t, err)
	failure := model.OnlineFailure{SchemaVersion: 1, ID: "original", Cause: "api_error_unknown", Outcome: "not_dispatched", At: now}
	require.NoError(t, s.RecordDirectoryOnline(ctx, folder, &failure))
	otherFolder, err := s.ObserveEntry(ctx, store.Observation{Remote: "independent-wake", Kind: model.KindFolder, Token: "other-token"})
	require.NoError(t, err)
	require.NoError(t, s.RecordDirectoryOnline(ctx, otherFolder, &failure))
	repo := newNativeRetainedReceiptRepository(t, ctx, m, root)
	defer repo.Close()
	stopAI, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	require.NoError(t, err)
	defer stopAI()

	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.SecretRef = "auto", "https://example.invalid/v1/responses", "controlled", "local:controlled-wake"
	settings.AllowedMounts = []model.MountID{mount}
	settings.Budgets.DailyCalls, settings.Budgets.CycleCalls = 1, 1
	settingsFile := config.AISettingsPath(m.ConfigFile())
	settings, err = config.SaveAISettings(ctx, settingsFile, 0, settings)
	require.NoError(t, err)
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	require.NoError(t, discoverAndObserveTestFailures(ctx, m, repo, scope))
	tasks, err := repo.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	byEntry := make(map[model.EntryID]ai.Task, len(tasks))
	for _, task := range tasks {
		task.State, task.ResumeState, task.LastError = "waiting_condition", "diagnosing", "unauthorized"
		task.Wait = &ai.WaitState{Reason: ai.WaitAIConfiguration, TaskID: task.ID, CycleID: task.CycleID, OwnerKey: task.OwnerKey, EpisodeID: task.EpisodeID,
			Target: task.Target, ResumeState: task.ResumeState, Condition: ai.ResumeCondition{Event: "model_configuration_changed", Epoch: "old-model"}}
		_, err = repo.SaveTask(ctx, task)
		require.NoError(t, err)
		byEntry[task.Target.EntryID] = task
	}
	task, otherTask := byEntry[folder.ID], byEntry[otherFolder.ID]

	require.NoError(t, discoverAndObserveTestFailures(ctx, m, repo, scope))
	parked, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", parked.State)
	require.Equal(t, ai.WaitDailyBudget, parked.Wait.Reason)
	require.EqualValues(t, 1, parked.BudgetStop.Used)

	retained := offlineCoordinatedChargeRepository(t, m, original.Root)
	retainedOwner, err := m.retainedAIRoot(ctx, original.Root)
	require.NoError(t, err)
	require.NotNil(t, retainedOwner)
	admitted := retained.WithBudgetAdmission(func(ctx context.Context, req ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return m.admitOriginalBudgets(ctx, *retainedOwner, retained, req)
	})
	defer retained.Close()
	allow := settings.Budgets
	allow.DailyCalls = 3
	_, err = admitted.ReserveCall(ctx, task.CycleID, "diagnose", allow, now)
	require.NoError(t, err)
	require.NoError(t, retained.Close())

	settings.Budgets.DailyCalls = 3
	settings, err = config.SaveAISettings(ctx, settingsFile, settings.Revision, settings)
	require.NoError(t, err)
	require.NoError(t, discoverAndObserveTestFailures(ctx, m, repo, scope))
	parked, err = repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", parked.State, "the retained call still exhausts this original cycle")
	require.Equal(t, ai.WaitCycleBudget, parked.Wait.Reason)
	require.EqualValues(t, 1, parked.BudgetStop.Used)
	independent, err := repo.Task(ctx, otherTask.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", independent.State, "a different cycle can use the remaining daily allowance")

	settings.Budgets.CycleCalls = 2
	_, err = config.SaveAISettings(ctx, settingsFile, settings.Revision, settings)
	require.NoError(t, err)
	require.NoError(t, discoverAndObserveTestFailures(ctx, m, repo, scope))
	woken, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", woken.State)
	require.Equal(t, task.CycleID, woken.CycleID)
	usage, err := repo.BudgetUsage(ctx, 3, now)
	require.NoError(t, err)
	require.Equal(t, 2, usage.Used, "neither wake nor limit adjustment charges the model")
}
