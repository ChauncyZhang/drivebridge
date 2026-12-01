package syncer

import (
	"context"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// Exercise the actual executor, not only the runner's earlier cooldown gate:
// a direct authenticated recovery request must not bypass server backoff.
func TestAIRecoveryExecutorHonorsRoundedMaximumCooldownBeforeAdmission(t *testing.T) {
	for _, seconds := range []int64{60, 9223372037} {
		t.Run(strconv.FormatInt(seconds, 10), func(t *testing.T) {
			s, e, _, en := setup(t, model.KindDocx)
			defer s.Close()
			folder, err := s.ObserveEntry(bg, store.Observation{Remote: "controlled-cooldown-folder", Kind: model.KindFolder, Token: "controlled-token"})
			if err != nil {
				t.Fatal(err)
			}
			settings := config.DefaultAISettings()
			settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 1, []model.MountID{en.MountID}
			e.deps.AISettings = func(_ context.Context) (config.AISettings, error) { return settings, nil }
			refreshes := 0
			e.deps.AIRefreshDirectory = func(_ context.Context, _ model.EntryID) error { refreshes++; return nil }
			failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: e.now(), RetryAfterSeconds: seconds}
			if err := s.RecordDirectoryOnline(bg, folder, &failure); err != nil {
				t.Fatal(err)
			}
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID})
			if err != nil {
				t.Fatal(err)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: folder.ID}}}
			req.ActionHash = ai.RecoveryHash(req)
			result, err := e.ExecuteAIRecovery(bg, req)
			if err != nil || result.Outcome != "cooldown" || !result.RetryAt.After(e.now()) || refreshes != 0 {
				t.Fatal("executor ignored original server cooldown", result.Outcome, refreshes, err)
			}
			if _, err := s.AIRecoveryIntent(bg, req.ActionID); err == nil {
				t.Fatal("cooldown request admitted a recovery intent")
			}
		})
	}
}
