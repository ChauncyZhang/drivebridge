package manager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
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
