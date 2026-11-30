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

func TestAIObserveRecoveryCrashHelper(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_OBSERVE_CRASH_ROOT")
	if root == "" {
		t.Skip("controlled subprocess only")
	}
	raw, err := os.ReadFile(filepath.Join(root, "controlled-observe.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f aiReadCrashFixture
	if err = json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(bg, f.Scope); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(f.Scope.MountID)
	var e *Engine
	e, err = New(Dependencies{Store: s, Source: &fixtureCloud{xml: f.XML, revision: f.Revision}, Publisher: PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }), AISettings: func(context.Context) (config.AISettings, error) { return settings, nil }, AIAdmission: func(ctx context.Context, admit func() error) error {
		if err := admit(); err != nil {
			return err
		}
		if os.Getenv("DRIVEBRIDGE_OBSERVE_CRASH_PHASE") != "before_read" {
			en, err := s.Entry(ctx, f.Request.Expected.Target.EntryID)
			if err != nil {
				return err
			}
			if _, err = e.observeAIPending(ctx, en, f.Request.Expected.Target.JobID); err != nil {
				return err
			}
		}
		os.Exit(directoryRecoveryCrashExit)
		return nil
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.ExecuteAIRecovery(bg, f.Request); err != nil {
		t.Fatal(err)
	}
	t.Fatal("did not reach actual observation crash boundary")
}

func TestAIObserveCrashReconstructsVerifiedJournalWithoutCompletingOrReplayingOriginalJob(t *testing.T) {
	for _, mode := range []string{"unknown_partial", "verified_guard_rejection"} {
		for _, scenario := range []string{"after_read", "before_read", "ai_off", "canceled", "new_save", "corrupt_blob", "wrong_identity"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				s, e, source, en := setup(t, model.KindDocx)
				source.xml += `<p id="c">gamma three</p>`
				source.revision++
				if err := e.RefreshEntry(bg, en.ID); err != nil {
					t.Fatal(err)
				}
				en, _ = s.Entry(bg, en.ID)
				en = stageContent(t, s, en, "alpha recovered\n\nbeta two\n\ngamma recovered\n")
				if mode == "unknown_partial" {
					source.loseResponse = true
					source.applyHook = func() { source.readErr = errors.New("controlled readback unavailable") }
				} else {
					source.applyHook = func() { source.guardDenied = true }
				}
				if err := e.SyncEntry(bg, en.ID); err == nil || source.writes != 1 {
					t.Fatal("fixture did not stop after original first write", err, source.writes)
				}
				source.readErr, source.guardDenied = nil, false
				jobs, err := s.Pending(bg)
				if err != nil || len(jobs) != 1 {
					t.Fatal(err)
				}
				settings := directoryRecoverySettings(en.MountID)
				e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
				capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: jobs[0].ID})
				if err != nil {
					t.Fatal(err)
				}
				r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				r.ActionHash = ai.RecoveryHash(r)
				scope, err := s.Scope(bg)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(aiReadCrashFixture{Scope: scope, Request: r, XML: source.xml, Revision: source.revision})
				if err = os.WriteFile(filepath.Join(source.directory, "controlled-observe.json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(os.Args[0], "-test.run=^TestAIObserveRecoveryCrashHelper$")
				cmd.Env = append(os.Environ(), "DRIVEBRIDGE_OBSERVE_CRASH_ROOT="+source.directory, "DRIVEBRIDGE_OBSERVE_CRASH_PHASE="+scenario)
				output, err := cmd.CombinedOutput()
				var exited *exec.ExitError
				if !errors.As(err, &exited) || exited.ExitCode() != directoryRecoveryCrashExit {
					t.Fatalf("wrong original readback crash: %v %s", err, output)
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
				probe := &aiReadCrashSource{fixtureCloud: source}
				e.source = phasedSource{probe}
				switch scenario {
				case "ai_off":
					settings.Mode = "off"
				case "canceled":
					if err = s.CancelAIRequest(bg, r.ActionID); err != nil {
						t.Fatal(err)
					}
				case "new_save":
					if _, _, err = s.Stage(bg, en.ID, nil, strings.NewReader("new human version\n")); err != nil {
						t.Fatal(err)
					}
				case "wrong_identity":
					e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
				case "corrupt_blob":
					journal, err := s.Journal(bg, jobs[0].ID)
					if err != nil {
						t.Fatal(err)
					}
					var result stepResult
					if json.Unmarshal(journal.Results[0], &result) != nil || result.AfterSnapshot == "" {
						t.Fatal("missing actual readback")
					}
					sn, err := s.Snapshot(bg, result.AfterSnapshot)
					if err != nil {
						t.Fatal(err)
					}
					if err = os.WriteFile(filepath.Join(source.directory, "blobs", string(sn.XML)), []byte("corrupt"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				proof, err := e.AIRecoveryReceipt(bg, r.ActionID)
				complete := scenario == "after_read" || scenario == "ai_off" || scenario == "canceled" || scenario == "before_read" && mode == "verified_guard_rejection"
				if complete {
					if err != nil || !ai.RecoveryReceiptMatches(r, proof) {
						t.Fatal("durable original observation still stranded", err)
					}
				} else if err == nil {
					t.Fatal("unverified/changed observation invented a receipt")
				}
				if probe.reads != 0 || source.writes != 1 {
					t.Fatal("receipt lookup reread cloud or replayed original mutation", probe.reads, source.writes)
				}
				if _, err = s.VerifiedAIJobSnapshot(bg, r.Expected); err == nil {
					t.Fatal("partial journal proof falsely completed original F3")
				}
				if scenario != "after_read" {
					return
				}
				settings.LearnRules = false
				repo, err := ai.OpenRepository(filepath.Join(source.directory, "controlled-observe-manager"))
				if err != nil {
					t.Fatal(err)
				}
				defer repo.Close()
				page, err := s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
				if err != nil {
					t.Fatal(err)
				}
				ownerScope := ai.FailureScope{ConfigID: "controlled-observe-config", MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash}
				if _, err = repo.AcceptFailurePage(bg, ownerScope, page, 20); err != nil {
					t.Fatal(err)
				}
				tasks, err := repo.Tasks(bg)
				if err != nil || len(tasks) != 1 {
					t.Fatal("original owner missing", err, len(tasks))
				}
				task := tasks[0]
				task.State, task.Capture, task.Recovery = "verifying_recovery", &capture, &r
				task, err = repo.SaveTask(bg, task)
				if err != nil {
					t.Fatal(err)
				}
				settings.Budgets.DailyCalls, settings.Budgets.CycleCalls = 1, 1
				call, err := repo.ReserveCall(bg, task.CycleID, "diagnose", settings.Budgets, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if err = repo.FinishCall(bg, call, ai.Usage{}, time.Now()); err != nil {
					t.Fatal(err)
				}
				pipeline := ai.Pipeline{Repository: repo, Worker: admissionPipelineWorker{e}, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
				next, err := pipeline.Process(bg, task)
				if err != nil || next.State != "executing_recovery" || next.Recovery == nil || next.Recovery.Action.DescriptorID != "resume_dependency" || next.CycleID != task.CycleID || next.OwnerKey != task.OwnerKey {
					t.Fatal("reconstructed original read did not advance pipeline", next.State, err)
				}
				resume := *next.Recovery
				next, err = repo.SaveTask(bg, next)
				if err != nil {
					t.Fatal(err)
				}
				next, err = pipeline.Process(bg, next)
				if err != nil || next.State != "verifying_recovery" || source.writes != 1 {
					t.Fatal("original job admission failed/replayed write", next.State, err, source.writes)
				}
				if err = e.SyncEntry(bg, en.ID); err != nil {
					t.Fatal(err)
				}
				next, err = pipeline.Process(bg, next)
				if err != nil || next.State != "completed" || next.CompletedRecovery == nil || !ai.RecoveryReceiptMatches(resume, *next.CompletedRecovery) || source.writes != 2 || !strings.Contains(source.xml, "gamma recovered") {
					t.Fatal("original final F3 lost or first write replayed", next.State, err, source.writes)
				}
				if _, err = repo.ReserveCall(bg, task.CycleID, "diagnose", settings.Budgets, time.Now()); !errors.Is(err, ai.ErrBudget) {
					t.Fatal("observation reconstruction reset budget", err)
				}

			})
		}
	}
}
