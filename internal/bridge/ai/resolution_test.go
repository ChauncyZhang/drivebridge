package ai

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestResolutionProofClosesOnlyExactOriginalEpisodeAndPreservesBudget(t *testing.T) {
	for _, scenario := range []string{"valid", "no_confirmation", "other_identity", "other_episode", "other_job", "other_generation", "corrupt_proof", "canceled", "new_capture"} {
		t.Run(scenario, func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			ctx, now := context.Background(), time.Now().UTC()
			finishFixtureCalls(t, r, task, 8, config.DefaultAISettings().Budgets, now)
			task.LastError = "original_diagnostic"
			task.State = "waiting_recheck"
			task, err := r.SaveTask(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			inventory, err := r.FailureInventory(ctx, scope)
			if err != nil || len(inventory) != 1 {
				t.Fatal(err)
			}
			fact := inventory[0].Failure
			result := model.AIFailureResolution{SchemaVersion: 1, Failure: fact, IdentityHash: scope.IdentityHash, Kind: "job_f3", FinalSnapshot: "confirmed", AfterEvidenceHash: "after", VerifiedAt: now}
			proof := ResolutionProof{Scope: scope, TaskID: task.ID, TaskRevision: task.Revision, OwnerKey: task.OwnerKey, CycleID: task.CycleID, Result: result}
			switch scenario {
			case "no_confirmation":
				proof.Result.FinalSnapshot = ""
			case "other_identity":
				proof.Scope.IdentityHash = "other"
			case "other_episode":
				proof.Result.Failure.EpisodeID = "other"
			case "other_job":
				proof.Result.Failure.Target.JobID = "other"
			case "other_generation":
				proof.Result.Failure.Generation++
			case "canceled":
				if _, err := r.Cancel(ctx, task.ID); err != nil {
					t.Fatal(err)
				}
			case "new_capture":
				task.Capture.Expected.Generation++
				if _, err := r.SaveTask(ctx, task); err != nil {
					t.Fatal(err)
				}
			}
			proof.Result.ProofHash = proof.Result.Digest()
			if scenario == "corrupt_proof" {
				proof.Result.ProofHash = "wrong"
			}
			ids, err := r.ResolveByProofs(ctx, []ResolutionProof{proof}, now)
			want := 0
			if scenario == "valid" {
				want = 1
			}
			if err != nil || len(ids) != want {
				t.Fatalf("wrong resolution for %s: %v %v", scenario, ids, err)
			}
			if want == 1 {
				got, err := r.Task(ctx, task.ID)
				if err != nil || got.State != "resolved_by_followup" || got.LastError != "original_diagnostic" || got.CycleID != task.CycleID || got.Resolution == nil {
					t.Fatal("resolution lost original history or budget identity", err)
				}
				if _, err := r.ReserveCall(ctx, task.CycleID, "merge", config.DefaultAISettings().Budgets, now); err == nil {
					t.Fatal("resolution reset spent cycle budget")
				}
				if _, err := r.SaveTask(ctx, task); err != ErrTaskChanged {
					t.Fatal("old phase overwrote confirmed completion", err)
				}
			}
		})
	}
}

func TestResolutionCandidatesAreBoundedFairAndDoNotChangeTaskRevision(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, now := context.Background(), time.Now().UTC()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 5), 20); err != nil {
		t.Fatal(err)
	}
	tasks, err := r.Tasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]uint64{}
	for _, task := range tasks {
		task.State = "waiting_recheck"
		task, err := r.SaveTask(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		versions[task.ID] = task.Revision
	}
	seen := map[string]bool{}
	for attempt, want := range []int{2, 2, 1, 0} {
		candidates, err := r.ResolutionCandidates(ctx, scope, now, 2)
		if err != nil || len(candidates) != want {
			t.Fatalf("batch%d did not respect persistent fairness/bounds: %d %v", attempt, len(candidates), err)
		}
		for _, task := range candidates {
			if seen[task.ID] || task.Revision != versions[task.ID] {
				t.Fatal("probe duplicated a claim or invalidated active task CAS")
			}
			seen[task.ID] = true
		}
	}
	if candidates, err := r.ResolutionCandidates(ctx, scope, now.Add(31*time.Second), 2); err != nil || len(candidates) != 2 {
		t.Fatal("bounded proof check did not become due again", err)
	}
}

func TestCanonicalRuleResolutionCannotBypassOwnerIdentityBinding(t *testing.T) {
	r, task, scope := waitingFixture(t)
	task.State = "stopped"
	ctx := context.Background()
	if _, err := r.SaveTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	proof := model.AIRuleResolution{Candidate: model.AIRuleRetryCandidate{MountID: task.Target.MountID, EntryID: task.Target.EntryID, JobID: task.Target.JobID, Generation: 1, IdentityDigest: "other-account"}, FinalSnapshot: "confirmed"}
	if ids, err := r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{proof}); err != nil || len(ids) != 0 {
		t.Fatal("legacy shortcut bypassed canonical identity binding", ids, err)
	}
	if ids, err := r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{proof}, scope); err != nil || len(ids) != 0 {
		t.Fatal("other-account rule receipt bypassed identity binding", ids, err)
	}
	proof.Candidate.IdentityDigest = scope.IdentityHash
	if ids, err := r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{proof}, scope); err != nil || len(ids) != 1 {
		t.Fatal("confirmed matching scoped rule was not associated", ids, err)
	}
}
