package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type acceptedApplyPipelineWorker struct{ admissionPipelineWorker }

func (w acceptedApplyPipelineWorker) ReceiptAI(ctx context.Context, _ model.MountID, id string) (model.AIApplyReceipt, error) {
	return w.store.AIReceipt(ctx, id)
}

type acceptedApplyUnavailableWorker struct{ acceptedApplyPipelineWorker }

func (w acceptedApplyUnavailableWorker) RecoverAI(context.Context, model.AIRecoveryRequest) (model.AIActionResult, error) {
	return model.AIActionResult{}, errors.New("controlled IPC unavailable")
}

// Unlike a manually enqueued legacy request, this starts from a real failed
// original sync and the canonical failure owner, then accepts an AI repair.
func acceptedApplyPipelineFixture(t *testing.T) (*Engine, *fixtureCloud, *config.AISettings, *ai.Repository, ai.Task, model.AIApplyReceipt) {
	t.Helper()
	e, en, _, source, settings := aiPlanFixture(t)
	t.Cleanup(func() { _ = e.store.Close() })
	settings.LearnRules = false
	settings.Budgets.DailyCalls, settings.Budgets.CycleCalls = 1, 1
	if err := e.SyncEntry(bg, en.ID); err == nil {
		t.Fatal("concurrent source changes did not produce original conflict")
	}
	page, err := e.store.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
	if err != nil || len(page.Items) != 1 {
		t.Fatal("original failed owner absent", err, len(page.Items))
	}
	capture, err := e.CaptureAI(bg, page.Items[0].Target)
	if err != nil {
		t.Fatal(err)
	}
	var local, remote model.AISource
	for _, s := range capture.Sources {
		if s.Ref == "local" {
			local = s
		}
		if s.Ref == "remote" {
			remote = s
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "alpha local and remote\n\nbeta two\n"}}, Decisions: []model.AIDecision{{HunkID: "paragraph-a", Choice: "combined", Reason: "preserve complementary edits", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}}}}
	validation, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	if err != nil {
		t.Fatal(err)
	}
	apply := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected}
	repo, err := ai.OpenRepository(filepath.Join(source.directory, "controlled-accepted-apply-manager"))
	if err != nil {
		t.Fatal(err)
	}
	scope, err := e.store.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.AcceptFailurePage(bg, ai.FailureScope{ConfigID: "controlled-apply-config", MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash}, page, 20); err != nil {
		t.Fatal(err)
	}
	tasks, err := repo.Tasks(bg)
	if err != nil || len(tasks) != 1 || tasks[0].OwnerKey == "" {
		t.Fatal("canonical task absent", err, len(tasks))
	}
	task := tasks[0]
	task.State, task.Capture, task.Apply, task.Response = "verifying", &capture, &apply, &response
	task, err = repo.SaveTask(bg, task)
	if err != nil {
		t.Fatal(err)
	}
	call, err := repo.ReserveCall(bg, task.CycleID, "merge", settings.Budgets, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.FinishCall(bg, call, ai.Usage{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	receipt, err := e.ApplyAIPlan(bg, apply)
	if err != nil {
		t.Fatal(err)
	}
	settings.Mode, settings.PolicyRevision = "off", settings.PolicyRevision+1
	_ = e.SyncEntry(bg, en.ID)
	if source.writes != 0 {
		t.Fatal("disabled policy dispatched an accepted repair")
	}
	paused, err := e.store.Journal(bg, receipt.JobID)
	if err != nil || paused.Online == nil || paused.Online.Last == nil || paused.Online.Last.Cause != "ai_policy_changed" {
		t.Fatal("AI admission change was mislabeled as a content or cloud failure", err)
	}
	settings.Mode, settings.PolicyRevision = "auto", settings.PolicyRevision+1
	return e, source, settings, repo, task, receipt
}

func TestAcceptedApplyPolicyHandoffKeepsCanonicalOwnerAndOriginalRepairProof(t *testing.T) {
	for _, scenario := range []string{"lost_response", "known_receipt", "raw_executing"} {
		t.Run(scenario, func(t *testing.T) {
			e, source, settings, repo, task, receipt := acceptedApplyPipelineFixture(t)
			defer func() { _ = repo.Close() }()
			original := *task.Apply
			if scenario == "known_receipt" {
				task.Receipt = &receipt
			}
			if scenario == "raw_executing" {
				task.State = "executing"
			}
			p := ai.Pipeline{Repository: repo, Worker: acceptedApplyPipelineWorker{admissionPipelineWorker{e}}, Settings: func(context.Context) (config.AISettings, error) { return *settings, nil }}
			if scenario == "raw_executing" {
				next, err := p.Process(bg, task)
				if err != nil || next.State != "verifying" || next.Apply == nil || *next.Apply != original {
					t.Fatal("raw saved application discarded", next.State, err)
				}
				task = next
			}
			next, err := p.Process(bg, task)
			if err != nil || next.State != "executing_recovery" || next.Apply == nil || *next.Apply != original || next.Receipt == nil || *next.Receipt != receipt || next.Recovery == nil || next.Recovery.Expected.Target.JobID != receipt.JobID || next.Recovery.Expected.Generation != receipt.Generation || next.Recovery.Expected.PolicyRevision != settings.PolicyRevision || source.writes != 0 {
				expected := original.Expected
				expected.Target.JobID, expected.Target.ConflictID, expected.Generation = receipt.JobID, "", receipt.Generation
				progress, progressErr := e.AIRecoveryProgress(bg, expected)
				if progress.Capture != nil {
					t.Log("progress", progress.PlanKind, progress.NextAction, progressErr, "target", progress.Capture.Expected.Target == expected.Target, "generation", progress.Capture.Expected.Generation == expected.Generation, "identity", progress.Capture.Expected.IdentityDigest == expected.IdentityDigest, "policy", progress.Capture.Expected.PolicyRevision == settings.PolicyRevision, "kind", progress.Capture.Kind == task.Capture.Kind, "failure", progress.Capture.Failure.Cause)
				}
				t.Fatal("accepted original repair not handed to current policy", next.State, next.LastError, err)
			}
			if next.OwnerKey != task.OwnerKey || next.CycleID != task.CycleID || next.EpisodeID != task.EpisodeID || next.Target != task.Target || next.OriginalFailure.SourceBinding != task.OriginalFailure.SourceBinding {
				t.Fatal("accepted repair changed original failure owner or budget")
			}
			next, err = repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			child := *next.Recovery
			root := filepath.Join(source.directory, "controlled-accepted-apply-manager")
			if err = repo.Close(); err != nil {
				t.Fatal(err)
			}
			repo, err = ai.OpenRepository(root)
			if err != nil {
				t.Fatal(err)
			}
			p.Repository = repo
			next, err = repo.Task(bg, next.ID)
			if err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "verifying_recovery" || source.writes != 0 {
				t.Fatal("saved original-job admission did not resume after restart", next.State, err)
			}
			if err = e.SyncEntry(bg, receipt.EntryID); err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "verifying" || next.Recovery != nil || next.Apply == nil || *next.Apply != original || next.Completed != nil {
				t.Fatal("recovery bypassed original repair F3 observation", next.State, err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "learning" || next.Completed == nil || next.Completed.Receipt != receipt || next.Completed.FinalSnapshot == "" || next.CompletedRecovery != nil || len(next.RecoveryHistory) != 1 || source.writes != 1 {
				t.Fatal("original repair did not finish exactly once", next.State, err, source.writes)
			}
			raw, err := repo.Artifact(bg, next.Previous[0].EvidenceRefs[0])
			var archived model.AIRecoveryRequest
			if err != nil || json.Unmarshal(raw, &archived) != nil || archived != child {
				t.Fatal("accepted original-job request audit was lost", err)
			}
			resolution, err := e.store.AIFailureResolution(bg, *task.OriginalFailure)
			if err != nil || resolution.Kind != "ai_followup_f3" || resolution.FinalSnapshot != next.Completed.FinalSnapshot || resolution.ProofHash == "" || resolution.Failure.SourceBinding != task.OriginalFailure.SourceBinding {
				t.Fatal("final repair cannot close original failure", resolution.Kind, err)
			}
			for _, wrongTarget := range []string{"job", "conflict"} {
				foreign := *task.OriginalFailure
				if wrongTarget == "job" {
					foreign.Target.JobID = model.JobID(uuid.NewString())
				} else {
					foreign.Target.ConflictID = model.ConflictID(uuid.NewString())
				}
				if _, err := e.store.AIFailureResolution(bg, foreign); err == nil {
					t.Fatal("repair completion associated with foreign original", wrongTarget)
				}
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "completed" || next.OwnerKey != task.OwnerKey || next.CycleID != task.CycleID {
				t.Fatal(next.State, err)
			}
			journal, err := e.store.Journal(bg, receipt.JobID)
			if err != nil || journal.Job.Generation != receipt.Generation || journal.Job.Local != model.BlobID(original.CandidateHash) || journal.Job.State != model.StatusSynced {
				t.Fatal("handoff replaced the accepted job or candidate", err)
			}
			if _, err = repo.ReserveCall(bg, task.CycleID, "merge", settings.Budgets, time.Now()); !errors.Is(err, ai.ErrBudget) {
				t.Fatal("accepted policy handoff reset original model budget", err)
			}
		})
	}
}

func TestAcceptedApplyContinuationPreservesPendingRecoveryAndCurrentPolicy(t *testing.T) {
	for _, scenario := range []string{"missing_admission", "cancel", "transport_wait", "policy_before_admission", "policy_after_admission", "unknown_dispatched"} {
		t.Run(scenario, func(t *testing.T) {
			e, source, settings, repo, task, _ := acceptedApplyPipelineFixture(t)
			defer repo.Close()
			worker := acceptedApplyPipelineWorker{admissionPipelineWorker{e}}
			p := ai.Pipeline{Repository: repo, Worker: worker, Settings: func(context.Context) (config.AISettings, error) { return *settings, nil }}
			next, err := p.Process(bg, task)
			if err != nil || next.Recovery == nil || next.State != "executing_recovery" {
				t.Fatal("initial accepted repair handoff failed", next.State, err)
			}
			next, err = repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			originalRecovery := *next.Recovery
			switch scenario {
			case "cancel":
				next, err = repo.Cancel(bg, next.ID)
				if err != nil || next.State != "verifying_recovery" || next.Apply == nil || next.Recovery == nil || *next.Recovery != originalRecovery {
					t.Fatal("cancel discarded pending recovery observation", next.State, err)
				}
				return
			case "transport_wait":
				p.Worker = acceptedApplyUnavailableWorker{worker}
				next, err = p.Process(bg, next)
				if err != nil || next.State != "waiting_condition" || next.Wait == nil || next.Wait.ResumeState != "verifying_recovery" || next.Recovery == nil || *next.Recovery != originalRecovery {
					t.Fatal("transport wait lost pending recovery observation", next.State, err)
				}
				return
			case "policy_after_admission", "unknown_dispatched":
				next, err = p.Process(bg, next)
				if err != nil || next.State != "verifying_recovery" {
					t.Fatal(err)
				}
				if scenario == "unknown_dispatched" {
					source.loseResponse = true
					source.applyHook = func() { source.readErr = errors.New("controlled original readback unavailable") }
					if err = e.SyncEntry(bg, task.Target.EntryID); err == nil || source.writes != 1 {
						t.Fatal("original mutation did not lose response", err, source.writes)
					}
				}
			default:
				// Crash after persisting the request and before delivery.
				next.State = "verifying_recovery"
			}
			if scenario != "missing_admission" {
				settings.Mode, settings.PolicyRevision = "off", settings.PolicyRevision+1
				_ = e.SyncEntry(bg, task.Target.EntryID)
				settings.Mode, settings.PolicyRevision = "auto", settings.PolicyRevision+1
			}
			writes := 0
			if scenario == "unknown_dispatched" {
				source.readErr = nil
				writes = 1
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "executing_recovery" || next.Apply == nil || *next.Apply != *task.Apply || next.Recovery == nil || source.writes != writes || next.CycleID != task.CycleID || next.OwnerKey != task.OwnerKey {
				t.Fatal("pending accepted-job recovery did not continue", next.State, next.LastError, err)
			}
			if scenario == "unknown_dispatched" && next.Recovery.Action.DescriptorID != "observe_pending_operation" {
				t.Fatal("policy change replaced an unconfirmed write with another mutation")
			}
			if scenario == "missing_admission" && *next.Recovery != originalRecovery {
				t.Fatal("unchanged explicit absence replaced the original request")
			}
			if scenario != "missing_admission" && (next.Recovery.ActionID == originalRecovery.ActionID || next.Recovery.Expected.PolicyRevision != settings.PolicyRevision || len(next.Previous) != 1) {
				t.Fatal("current policy did not retain the old immutable request audit")
			}
			next, err = repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "verifying_recovery" {
				t.Fatal(err)
			}
			if err = e.SyncEntry(bg, task.Target.EntryID); err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "verifying" {
				t.Fatal("missing original repair verification", next.State, err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "learning" || next.Completed == nil || source.writes != 1 || next.CycleID != task.CycleID {
				t.Fatal("recovery repeated or lost original accepted repair", next.State, err, source.writes)
			}
		})
	}
}
