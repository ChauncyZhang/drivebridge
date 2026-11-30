package syncer

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestIndependentOriginalF3CanSupersedePendingReadWithoutInventingItsReceipt(t *testing.T) {
	for _, scenario := range []string{"original_f3", "ai_off", "no_f3", "wrong_proof", "mutable_pending", "new_human_save", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAIReadRecheckFixture(t)
			f.source.readErr = nil
			if scenario != "no_f3" {
				if err := f.s.ResumeJob(bg, f.task.Target.JobID); err != nil {
					t.Fatal(err)
				}
				if err := f.e.SyncEntry(bg, f.task.Target.EntryID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "ai_off" {
				f.settings.Mode = "off"
			}
			if scenario == "new_human_save" {
				if _, _, err := f.s.Stage(bg, f.task.Target.EntryID, nil, strings.NewReader("new human save after original F3\n")); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "canceled" {
				if _, err := f.repo.Cancel(bg, f.task.ID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "mutable_pending" {
				f.task.Recovery.Action.DescriptorID = "resume_dependency"
				f.task.Recovery.ActionHash = ai.RecoveryHash(*f.task.Recovery)
				var err error
				f.task, err = f.repo.SaveTask(bg, f.task)
				if err != nil {
					t.Fatal(err)
				}
			}
			reads := f.source.reads
			candidates, err := f.repo.ResolutionCandidates(bg, f.scope, time.Now(), 8)
			wantCandidates := 1
			if scenario == "mutable_pending" || scenario == "canceled" {
				wantCandidates = 0
			}
			if err != nil || len(candidates) != wantCandidates {
				t.Fatal("original proof cannot reconcile readonly-pending owner", scenario, len(candidates), err)
			}
			if wantCandidates == 0 {
				return
			}
			result, err := f.s.AIFailureResolution(bg, *f.task.OriginalFailure)
			if scenario == "no_f3" || scenario == "new_human_save" {
				if err == nil {
					t.Fatal("missing/new-generation F3 accepted")
				}
				return
			}
			if err != nil {
				t.Fatal("actual original F3 cannot be established", err)
			}
			if scenario == "wrong_proof" {
				result.Failure.Target.JobID = model.JobID(uuid.NewString())
				result.ProofHash = result.Digest()
			}
			proof := ai.ResolutionProof{Scope: f.scope, TaskID: f.task.ID, TaskRevision: f.task.Revision, OwnerKey: f.task.OwnerKey, CycleID: f.task.CycleID, Result: result}
			ids, err := f.repo.ResolveByProofs(bg, []ai.ResolutionProof{proof}, time.Now())
			if scenario == "wrong_proof" {
				if err != nil || len(ids) != 0 {
					t.Fatal("foreign F3 accepted", ids, err)
				}
				return
			}
			if err != nil || len(ids) != 1 {
				t.Fatal("original independent F3 did not resolve original failure", ids, err)
			}
			got, err := f.repo.Task(bg, f.task.ID)
			if err != nil || got.State != "resolved_by_followup" || got.Recovery == nil || *got.Recovery != f.request || got.CompletedRecovery != nil || len(got.RecoveryHistory) != 0 || got.CycleID != f.task.CycleID || got.OwnerKey != f.task.OwnerKey || got.Resolution == nil || f.source.reads != reads || f.source.writes != 1 {
				t.Fatal("original F3 replaced old read audit or repeated cloud access", got.State, err)
			}
			if _, err = f.s.AIRecoveryReceipt(bg, f.request.ActionID); err == nil {
				t.Fatal("independent F3 fabricated old read receipt")
			}
		})
	}
}
