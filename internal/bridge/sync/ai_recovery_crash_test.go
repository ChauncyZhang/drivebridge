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

const directoryRecoveryCrashExit = 77

func directoryRecoverySettings(mount model.MountID) config.AISettings {
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{mount}
	return s
}

// A real child process exits after the durable intent and optionally after the
// complete directory observation, without Store.Close or a recovery receipt.
func TestAIDirectoryRecoveryCrashHelper(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_RECOVERY_CRASH_ROOT")
	if root == "" {
		t.Skip("subprocess fixture only")
	}
	raw, err := os.ReadFile(filepath.Join(root, "controlled-recovery.json"))
	if err != nil {
		t.Fatal(err)
	}
	var req model.AIRecoveryRequest
	if err = json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	scopeRaw, err := os.ReadFile(filepath.Join(root, "controlled-scope.json"))
	if err != nil {
		t.Fatal(err)
	}
	var scope store.Scope
	if err = json.Unmarshal(scopeRaw, &scope); err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(bg, scope); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(req.Expected.Target.MountID)
	e, err := New(Dependencies{Store: s, Source: &fixtureCloud{}, Publisher: PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }), AISettings: func(context.Context) (config.AISettings, error) { return settings, nil }, AIRefreshDirectory: func(ctx context.Context, id model.EntryID) error {
		if os.Getenv("DRIVEBRIDGE_RECOVERY_CRASH_PHASE") == "after_read" {
			en, err := s.Entry(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.AdoptDirectory(ctx, en, nil); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordDirectoryOnline(ctx, en, nil); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(directoryRecoveryCrashExit)
		return nil
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.ExecuteAIRecovery(bg, req); err != nil {
		t.Fatal(err)
	}
	t.Fatal("crash checkpoint was not reached")
}

func TestAIDirectoryRecoveryReconstructsOnlyPostAdmissionOriginalProof(t *testing.T) {
	for _, scenario := range []string{"after_read", "ai_off_after_read", "canceled_after_read", "before_read", "cleared_diagnostic_only", "new_failure_after_read", "wrong_identity", "route_changed", "same_name_replacement"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, source, en := setup(t, model.KindDocx)
			folder, err := s.ObserveEntry(bg, store.Observation{Remote: "controlled-recovery-folder", Kind: model.KindFolder, Token: "controlled-private-token"})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.AdoptDirectory(bg, folder, nil); err != nil {
				t.Fatal(err)
			}
			failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "connection_error", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
			if err = s.RecordDirectoryOnline(bg, folder, &failure); err != nil {
				t.Fatal(err)
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			e.deps.AIRefreshDirectory = func(context.Context, model.EntryID) error { return nil }
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID})
			if err != nil {
				t.Fatal(err)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: folder.ID}}}
			req.ActionHash = ai.RecoveryHash(req)
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(source.directory, "controlled-recovery.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			scope, err := s.Scope(bg)
			if err != nil {
				t.Fatal(err)
			}
			scopeRaw, err := json.Marshal(scope)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(source.directory, "controlled-scope.json"), scopeRaw, 0600); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			phase := "after_read"
			if scenario == "before_read" || scenario == "cleared_diagnostic_only" {
				phase = "before_read"
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestAIDirectoryRecoveryCrashHelper$")
			cmd.Env = append(os.Environ(), "DRIVEBRIDGE_RECOVERY_CRASH_ROOT="+source.directory, "DRIVEBRIDGE_RECOVERY_CRASH_PHASE="+phase)
			output, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != directoryRecoveryCrashExit {
				t.Fatalf("child did not reach durable crash boundary: %v %s", err, output)
			}
			reopened, err := store.Open(source.directory)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err = reopened.BindScope(bg, scope); err != nil {
				t.Fatal(err)
			}
			e.store, e.deps.Store = reopened, reopened
			if _, err = reopened.AIRecoveryIntent(bg, req.ActionID); err != nil {
				t.Fatal("original intent was not durable", err)
			}
			if _, err = reopened.AIRecoveryReceipt(bg, req.ActionID); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("fixture unexpectedly already has a receipt", err)
			}
			reads := 0
			e.deps.AIRefreshDirectory = func(context.Context, model.EntryID) error { reads++; return nil }
			switch scenario {
			case "ai_off_after_read":
				settings.Mode, settings.PolicyRevision = "off", 2
			case "canceled_after_read":
				if err = reopened.CancelAIRequest(bg, req.ActionID); err != nil {
					t.Fatal(err)
				}
			case "cleared_diagnostic_only":
				if err = reopened.RecordDirectoryOnline(bg, folder, nil); err != nil {
					t.Fatal(err)
				}
			case "new_failure_after_read":
				failure.ID, failure.At = uuid.NewString(), time.Now()
				if err = reopened.RecordDirectoryOnline(bg, folder, &failure); err != nil {
					t.Fatal(err)
				}
			case "wrong_identity":
				e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
			case "route_changed":
				finishRecoveryNamespace(t, reopened, model.NamespaceOp{Kind: "rename", Src: folder.Remote, Dst: "renamed-recovery-folder"})
			case "same_name_replacement":
				finishRecoveryNamespace(t, reopened, model.NamespaceOp{Kind: "delete", Src: folder.Remote})
				if _, err = reopened.ObserveEntry(bg, store.Observation{Remote: folder.Remote, Kind: model.KindFolder, Token: "different-controlled-token"}); err != nil {
					t.Fatal(err)
				}
			}
			proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
			if scenario == "after_read" || scenario == "ai_off_after_read" || scenario == "canceled_after_read" {
				if err != nil || proof.ActionID != req.ActionID || proof.Expected != req.Expected || proof.AfterEvidenceHash == "" || proof.VerificationHash == "" {
					t.Fatal("completed original observation still requires manual recovery after restart", err)
				}
				if scenario != "canceled_after_read" {
					result, err := e.ExecuteAIRecovery(bg, req)
					if err != nil || result.Outcome != "completed" {
						t.Fatal("original request could not replay its stored result", result.Outcome, err)
					}
				}
			} else if err == nil {
				t.Fatal("unproven, old, changed-owner or changed-route observation became success")
			}
			if reads != 0 {
				t.Fatal("receipt reconstruction repeated the action", reads)
			}
			if strings.Contains(proof.VerificationHash, "controlled-private-token") {
				t.Fatal("private resource binding leaked")
			}
		})
	}
}
