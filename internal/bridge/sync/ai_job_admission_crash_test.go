package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestAIJobAdmissionCrashHelper(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_ADMISSION_CRASH_ROOT")
	if root == "" {
		t.Skip("controlled subprocess fixture only")
	}
	raw, err := os.ReadFile(filepath.Join(root, "controlled-admission.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture aiReadCrashFixture
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(bg, fixture.Scope); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(fixture.Scope.MountID)
	admissions := 0
	e, err := New(Dependencies{Store: s, Source: &fixtureCloud{xml: fixture.XML, revision: fixture.Revision}, Publisher: PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }), AISettings: func(context.Context) (config.AISettings, error) { return settings, nil }, AIAdmission: func(ctx context.Context, admit func() error) error {
		if err := admit(); err != nil {
			return err
		}
		admissions++
		if admissions == 1 && os.Getenv("DRIVEBRIDGE_ADMISSION_CRASH_PHASE") == "intent" || admissions == 2 {
			os.Exit(directoryRecoveryCrashExit)
		}
		return nil
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.ExecuteAIRecovery(bg, fixture.Request); err != nil {
		t.Fatal(err)
	}
	t.Fatal("controlled crash checkpoint not reached")
}

// A missing continuation after the durable intent must strand this test's
// original blocked job. A second job, cloud write, or invented F3 must fail it.
func TestAIJobAdmissionCrashResumesOnlyOriginalJob(t *testing.T) {
	for _, action := range []string{"retry_not_dispatched", "replan_latest", "resume_dependency"} {
		for _, scenario := range []string{"intent", "admitted", "intent_ai_off", "intent_canceled", "intent_manager_canceled", "intent_new_save", "intent_identity", "intent_cooldown", "intent_policy"} {
			t.Run(action+"/"+scenario, func(t *testing.T) {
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
				r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				r.ActionHash = ai.RecoveryHash(r)
				scope, err := s.Scope(bg)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(aiReadCrashFixture{Scope: scope, Request: r, XML: source.xml, Revision: source.revision})
				if err = os.WriteFile(filepath.Join(source.directory, "controlled-admission.json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				phase := "intent"
				if scenario == "admitted" {
					phase = "admitted"
				}
				cmd := exec.Command(os.Args[0], "-test.run=^TestAIJobAdmissionCrashHelper$")
				cmd.Env = append(os.Environ(), "DRIVEBRIDGE_ADMISSION_CRASH_ROOT="+source.directory, "DRIVEBRIDGE_ADMISSION_CRASH_PHASE="+phase)
				output, err := cmd.CombinedOutput()
				var exited *exec.ExitError
				if !errors.As(err, &exited) || exited.ExitCode() != directoryRecoveryCrashExit {
					t.Fatalf("wrong crash boundary: %v %s", err, output)
				}
				s, err = store.Open(source.directory)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err = s.BindScope(bg, scope); err != nil {
					t.Fatal(err)
				}
				e.store, e.deps.Store = s, s
				e.publisher = PublisherFunc(func(ctx context.Context, c model.PublishCandidate) error {
					_, err := s.CommitPublication(ctx, c)
					return err
				})
				switch scenario {
				case "intent_ai_off":
					settings.Mode = "off"
				case "intent_canceled":
					if err = s.CancelAIRequest(bg, r.ActionID); err != nil {
						t.Fatal(err)
					}
				case "intent_manager_canceled":
					e.deps.AIRequestAllowed = func(context.Context, string) error { return model.ErrVersionChanged }
				case "intent_new_save":
					if _, _, err = s.Stage(bg, en.ID, nil, strings.NewReader("new human save\n")); err != nil {
						t.Fatal(err)
					}
				case "intent_identity":
					e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
				case "intent_cooldown":
					if err = s.RecordJobOnlineFailure(bg, job.ID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: time.Now().UTC(), RetryAfterSeconds: 600}); err != nil {
						t.Fatal(err)
					}
				case "intent_policy":
					settings.PolicyRevision++
				}
				if _, err = e.AIRecoveryReceipt(bg, r.ActionID); err == nil {
					t.Fatal("admission invented original F3")
				}
				if source.writes != 0 {
					t.Fatal("receipt directly wrote cloud content", source.writes)
				}
				j, err := s.Journal(bg, job.ID)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "intent" || scenario == "admitted" {
					if j.Job.State != model.StatusQueued {
						t.Fatal("durable original job stranded after crash", j.Job.State)
					}
					if err = e.SyncEntry(bg, en.ID); err != nil {
						t.Fatal(err)
					}
					proof, err := e.AIRecoveryReceipt(bg, r.ActionID)
					if err != nil || !ai.RecoveryReceiptMatches(r, proof) || source.writes != 1 || !strings.Contains(source.xml, "alpha recovered") {
						t.Fatal("same original job failed to complete once", err, source.writes)
					}
				} else if j.Job.State != model.StatusBlocked {
					t.Fatal("original job resumed after revocation/change/cooldown", j.Job.State)
				}
				intent, err := s.AIRecoveryIntent(bg, r.ActionID)
				if err != nil || intent != r {
					t.Fatal("original action audit replaced", err)
				}
			})
		}
	}
}
