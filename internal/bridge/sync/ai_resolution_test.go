package syncer

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIFollowupResolutionRequiresOriginalInputLinkAndFinalReadback(t *testing.T) {
	for _, scenario := range []string{"one_hop", "two_hops"} {
		t.Run(scenario, func(t *testing.T) {
			e, en, original, _, _ := aiPlanFixture(t)
			defer e.store.Close()
			failure := model.OnlineFailure{SchemaVersion: 1, ID: "original-failure", Cause: "connection_error", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
			if err := e.store.RecordJobOnlineFailure(bg, original.Expected.Target.JobID, failure); err != nil {
				t.Fatal(err)
			}
			capture, err := e.CaptureAI(bg, original.Expected.Target)
			if err != nil {
				t.Fatal(err)
			}
			var local, remote model.AISource
			for _, source := range capture.Sources {
				if source.Ref == "local" {
					local = source
				} else if source.Ref == "remote" {
					remote = source
				}
			}
			response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "alpha local and remote\n\nbeta two\n"}}, Decisions: []model.AIDecision{{Choice: "combined", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}}}}
			validation, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response, RequestID: uuid.NewString()})
			if err != nil {
				t.Fatal(err)
			}
			page := model.AIFailurePage{}
			for i := 0; i < 10; i++ {
				page, err = e.store.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
				if err != nil || !page.Indexing {
					break
				}
			}
			if err != nil || len(page.Items) != 1 {
				t.Fatal("original failure missing", err)
			}
			originalFailure := page.Items[0]
			receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.AIFailureResolution(bg, originalFailure); err == nil {
				t.Fatal("accepted followup without F3 closed the original failure")
			}
			if scenario == "two_hops" {
				current, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: receipt.JobID})
				if err != nil {
					t.Fatal(err)
				}
				for _, source := range current.Sources {
					if source.Ref == "local" {
						local = source
					} else if source.Ref == "remote" {
						remote = source
					}
				}
				response.Patches[0].Range.End, response.Patches[0].BeforeSHA256 = len(local.Body), local.SHA256
				response.Decisions[0].Sources = []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}
				second, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: current.Expected, Response: response, RequestID: uuid.NewString()})
				if err != nil {
					t.Fatal(err)
				}
				receipt, err = e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: second.ID, CandidateHash: second.CandidateHash, Expected: second.Expected})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := e.SyncEntry(bg, en.ID); err != nil {
				t.Fatal(err)
			}
			proof, err := e.store.AIFailureResolution(bg, originalFailure)
			if err != nil || proof.Kind != "ai_followup_f3" || proof.FinalSnapshot == "" || proof.Failure.Target.JobID == receipt.JobID || proof.Failure.Generation != original.Expected.Generation {
				t.Fatalf("explicit original -> followup F3 relationship missing: %+v %v", proof, err)
			}
			if _, _, err := e.store.Stage(bg, en.ID, nil, strings.NewReader("new human save\n")); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.AIFailureResolution(bg, originalFailure); err == nil {
				t.Fatal("old followup proof marked a newer save complete")
			}
		})
	}
}
