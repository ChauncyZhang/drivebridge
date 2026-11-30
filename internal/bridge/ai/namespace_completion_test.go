package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestNamespaceOriginalReceiptTerminatesPassivelyWithoutAuto(t *testing.T) {
	for _, scenario := range []string{"auto", "off", "review", "revoked", "policy_changed", "canceled", "manual_canceled", "invalid_proof"} {
		t.Run(scenario, func(t *testing.T) {
			r, task, _ := waitingFixture(t)
			task.Target.Type, task.Target.NamespaceID, task.Target.JobID = "namespace_op", "original-namespace", ""
			task.OriginalFailure.Target = task.Target
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Hour)
			task.Capture = &model.AICapture{NamespaceObservation: true, Kind: model.KindFolder, RecoveryDomain: "namespace", Expected: model.AIExpected{Target: task.Target, Generation: 1, IdentityDigest: "original-identity", InputHash: strings.Repeat("a", 64), PolicyRevision: 1}, Failure: model.OnlineFailure{Cause: "request_timeout", Outcome: "dispatched_unconfirmed"}}
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, FailureCause: task.Capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			proof := model.AICompletedRecovery{ActionID: task.Recovery.ActionID, DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Expected: task.Recovery.Expected, BeforeEvidenceHash: task.Recovery.Expected.InputHash, AfterEvidenceHash: "original-namespace-confirmation", Outcome: "completed", CompletedAt: time.Now()}
			proof.VerificationHash = hashJSON([]any{task.Recovery.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{task.Target.MountID}
			switch scenario {
			case "off", "review":
				s.Mode = scenario
			case "revoked":
				s.AllowedMounts = nil
			case "canceled":
				task.CancellationRequested = true
			case "manual_canceled":
				task.CancellationRequested, task.OriginalFailure = true, nil
			case "policy_changed":
				s.PolicyRevision++
			case "invalid_proof":
				proof.AfterEvidenceHash = ""
			}
			w := &recoveryProofWorker{proof: proof}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "canceled" || scenario == "manual_canceled" {
				if got.State != "canceled" {
					t.Fatal(got.State)
				}
			} else if scenario == "invalid_proof" {
				if got.State == "completed" || got.CompletedRecovery != nil {
					t.Fatal("invalid original proof became completion")
				}
			} else if got.State != "completed" || got.CompletedRecovery == nil {
				t.Fatal("exact original completion entered an auto-mode wait loop", scenario, got.State, got.LastError)
			}
			if got.Recovery == nil || *got.Recovery != *task.Recovery || got.CycleID != task.CycleID || w.applies != 0 || w.recoveries != 0 {
				t.Fatal("passive completion replaced intent or executed an action")
			}
		})
	}
}

func TestNamespaceLegacyFailureKeepsOriginalResolutionAndBudgetAfterEnrichment(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	page := intakeFixturePage(scope, 1)
	page.Items[0].Domain, page.Items[0].Generation = "namespace", 0
	page.Items[0].Target.Type, page.Items[0].Target.NamespaceID, page.Items[0].Target.EntryID, page.Items[0].Target.JobID = "namespace_op", "original-namespace", "", ""
	page.Items[0].Failure = model.OnlineFailure{Cause: "request_timeout", Outcome: "dispatched_unconfirmed"}
	if _, err = r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
		t.Fatal(err)
	}
	task := intakeTask(t, r, "")
	original := *task.OriginalFailure
	limits := config.DefaultAISettings().Budgets
	limits.CycleCalls = 1
	finishFixtureCalls(t, r, task, 1, limits, time.Now())
	page.After, page.Through, page.Next = 1, 2, 2
	page.Items[0].Seq, page.Items[0].Generation, page.Items[0].Target.EntryID, page.Items[0].EvidenceHash = 2, 1, "original-created-folder", "fresh-evidence"
	if _, err = r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
		t.Fatal(err)
	}
	current, err := r.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.State = "waiting_recheck"
	current.Capture = &model.AICapture{NamespaceObservation: true, Kind: model.KindFolder, RecoveryDomain: "namespace", Expected: model.AIExpected{Target: current.Target, Generation: 1, IdentityDigest: "original-identity", InputHash: strings.Repeat("a", 64), PolicyRevision: 1}, Failure: original.Failure}
	current.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: current.Capture.Expected, FailureCause: current.Capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: current.Target.EntryID}}}
	current.Recovery.ActionHash = RecoveryHash(*current.Recovery)
	if _, err = r.SaveTask(ctx, current); err != nil {
		t.Fatal(err)
	}
	candidates, err := r.ResolutionCandidates(ctx, scope, time.Now(), 20)
	if err != nil || len(candidates) != 1 || candidates[0].ID != task.ID {
		t.Fatal("legacy generation-zero namespace evidence lost original resolution eligibility", candidates, err)
	}
	if *candidates[0].OriginalFailure != original || candidates[0].OwnerKey != task.OwnerKey || candidates[0].CycleID != task.CycleID {
		t.Fatal("enrichment rewrote original identity or evidence")
	}
	result := model.AIFailureResolution{SchemaVersion: 1, Failure: original, IdentityHash: scope.IdentityHash, Kind: "namespace_confirmation", AfterEvidenceHash: "original-journal-confirmation", VerifiedAt: time.Now()}
	result.ProofHash = result.Digest()
	proof := ResolutionProof{Scope: scope, TaskID: candidates[0].ID, TaskRevision: candidates[0].Revision, OwnerKey: candidates[0].OwnerKey, CycleID: candidates[0].CycleID, Result: result}
	ids, err := r.ResolveByProofs(ctx, []ResolutionProof{proof}, time.Now())
	if err != nil || len(ids) != 1 || ids[0] != task.ID {
		t.Fatal("exact original namespace confirmation could not retire its old observation task", ids, err)
	}
	resolved, err := r.Task(ctx, task.ID)
	if err != nil || resolved.State != "resolved_by_followup" || resolved.Recovery == nil || *resolved.Recovery != *current.Recovery || *resolved.OriginalFailure != original || resolved.CycleID != task.CycleID {
		t.Fatal("completion rewrote original intent or evidence", resolved.State, err)
	}
	if _, err = r.ReserveCall(ctx, task.CycleID, "diagnose", limits, time.Now()); !errors.Is(err, ErrBudget) {
		t.Fatal("enrichment reset original budget", err)
	}
}
