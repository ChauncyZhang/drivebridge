package syncer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIJobAdmissionRechecksRevocationAtActualResume(t *testing.T) {
	for _, scenario := range []string{"worker_canceled", "manager_canceled", "new_save", "source_cooldown", "policy_changed", "ai_off"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, source, en := setup(t, model.KindDocx)
			_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha recovered\n\nbeta two\n"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Prepare(bg, job.ID); err != nil {
				t.Fatal(err)
			}
			if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
			if err != nil {
				t.Fatal(err)
			}
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			r.ActionHash = ai.RecoveryHash(r)
			managerCanceled, admissions := false, 0
			e.deps.AIRequestAllowed = func(context.Context, string) error {
				if managerCanceled {
					return model.ErrVersionChanged
				}
				return nil
			}
			e.deps.AIAdmission = func(ctx context.Context, admit func() error) error {
				admissions++
				if admissions == 2 {
					switch scenario {
					case "worker_canceled":
						if err := s.CancelAIRequest(ctx, r.ActionID); err != nil {
							return err
						}
					case "manager_canceled":
						managerCanceled = true
					case "new_save":
						if _, _, err := s.Stage(ctx, en.ID, nil, strings.NewReader("new human save\n")); err != nil {
							return err
						}
					case "source_cooldown":
						if err := s.RecordJobOnlineFailure(ctx, job.ID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: time.Now().UTC(), RetryAfterSeconds: 600}); err != nil {
							return err
						}
					case "policy_changed":
						settings.PolicyRevision++
					case "ai_off":
						settings.Mode = "off"
					}
				}
				return admit()
			}
			_, _ = e.ExecuteAIRecovery(bg, r)
			j, err := s.Journal(bg, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if admissions != 2 || j.Job.State != model.StatusBlocked || source.writes != 0 {
				t.Fatal("revoked/changed original job admitted after durable intent", scenario, admissions, j.Job.State, source.writes)
			}
			if _, err = s.AIRecoveryReceipt(bg, r.ActionID); err == nil {
				t.Fatal("rejected admission invented completion")
			}
		})
	}
}
