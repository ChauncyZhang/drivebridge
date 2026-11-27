package manager

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestAIObservationWakeUsesAuthenticatedReadOnlyChangedEvidence(t *testing.T) {
	for _, scenario := range []string{"unchanged", "changed", "wrong_target", "stopped", "off", "canceled", "cooldown", "cooldown_extended", "cooldown_maximum", "passive_off", "passive_stopped", "passive_revoked"} {
		t.Run(scenario, func(t *testing.T) {
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			ctx := context.Background()
			stores := make(chan *store.Store, 1)
			original := m.factory
			calls := 0
			var captureMu sync.Mutex
			capture := model.AICapture{}
			m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
				services, err := original(ctx, spec)
				if err == nil {
					stores <- services.store
					services.captureAI = func(context.Context, model.AITarget) (model.AICapture, error) {
						captureMu.Lock()
						defer captureMu.Unlock()
						calls++
						return capture, nil
					}
				}
				return services, err
			}
			if _, err := m.Start(ctx, mount, true); err != nil {
				t.Fatal(err)
			}
			s := <-stores
			folder, err := s.ObserveEntry(ctx, store.Observation{Remote: "controlled-observation-folder", Kind: model.KindFolder, Token: "controlled-token"})
			if err != nil {
				t.Fatal(err)
			}
			failure := model.OnlineFailure{SchemaVersion: 1, ID: "original", Cause: "api_error_unknown", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
			if err := s.RecordDirectoryOnline(ctx, folder, &failure); err != nil {
				t.Fatal(err)
			}
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
			if scenario == "off" || scenario == "passive_off" || scenario == "passive_stopped" {
				settings.Mode = "off"
			}
			if scenario == "passive_revoked" {
				settings.Mode = "off"
				settings.AllowedMounts = nil
			}
			if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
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
			if err := m.discoverAIMountFailures(ctx, repo, scope, 20, nil); err != nil {
				t.Fatal(err)
			}
			tasks, err := repo.Tasks(ctx)
			if err != nil || len(tasks) != 1 {
				t.Fatal("controlled source not discovered", err)
			}
			task := tasks[0]
			captureMu.Lock()
			capture = model.AICapture{Kind: model.KindFolder, Expected: model.AIExpected{Target: task.Target, Generation: 1, InputHash: "volatile-record", IdentityDigest: "original-object"}, Failure: failure}
			task.State, task.Capture = "waiting_condition", &capture
			task.Wait = &ai.WaitState{Reason: ai.WaitObservation, TaskID: task.ID, CycleID: task.CycleID, OwnerKey: task.OwnerKey, EpisodeID: task.EpisodeID, Target: task.Target, Expected: capture.Expected, ResumeState: "diagnosing", Condition: ai.ResumeCondition{Event: "capture_changed", Epoch: ai.CaptureEpoch(capture)}}
			if scenario == "canceled" {
				task.CancellationRequested = true
			}
			if scenario == "cooldown" || scenario == "cooldown_extended" || scenario == "cooldown_maximum" {
				task.Wait.Condition = ai.ResumeCondition{Event: "cooldown_elapsed", NotBefore: time.Now().Add(-time.Minute)}
			}
			if scenario == "passive_off" || scenario == "passive_stopped" || scenario == "passive_revoked" {
				task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected}
				task.Wait.ResumeState = "verifying_recovery"
				task.Wait.Condition = ai.ResumeCondition{Event: "receipt_observation"}
			}
			if _, err := repo.SaveTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			capture = *task.Capture
			capture.Failure.ID, capture.Failure.At, capture.Expected.InputHash = "new-retry-id", time.Now(), "new-bookkeeping"
			if scenario == "changed" {
				capture.Failure.APICode = "changed-code"
			}
			if scenario == "wrong_target" {
				capture.Expected.Target.EntryID = "another-entry"
				capture.Failure.APICode = "changed-code"
			}
			if scenario == "cooldown_extended" {
				capture.Failure.RetryAfterSeconds = 3600
			}
			if scenario == "cooldown_maximum" {
				capture.Failure.RetryAfterSeconds = 9223372037
			}
			captureMu.Unlock()
			if scenario == "stopped" || scenario == "passive_stopped" {
				if err := m.Stop(ctx, mount, time.Second); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.pollAIFailures(ctx, repo); err != nil {
				t.Fatal(err)
			}
			got, err := repo.Task(ctx, task.ID)
			captureMu.Lock()
			defer captureMu.Unlock()
			want := "waiting_condition"
			if scenario == "changed" || scenario == "cooldown" {
				want = "queued"
			}
			if scenario == "passive_off" || scenario == "passive_revoked" {
				want = "verifying_recovery"
			}
			if err != nil || got.State != want || got.ID != task.ID || got.CycleID != task.CycleID {
				t.Fatalf("wrong observation disposition: %+v %v", got, err)
			}
			if scenario == "off" || scenario == "canceled" || scenario == "stopped" || scenario == "passive_off" || scenario == "passive_stopped" || scenario == "passive_revoked" {
				if calls != 0 {
					t.Fatal("inactive task made a capture call", calls)
				}
			} else if calls != 1 {
				t.Fatal("missing or repeated readonly worker capture", calls)
			}
			if scenario == "passive_off" || scenario == "passive_revoked" {
				next, err := m.aiProcessor(repo, nil)(ctx, got)
				if err != nil || next.Recovery == nil || next.Recovery.ActionID != task.Recovery.ActionID || next.State == "canceled" || next.State == "queued" {
					t.Fatal("manager lost passive intent or required model configuration", err)
				}
			}
		})
	}
}
