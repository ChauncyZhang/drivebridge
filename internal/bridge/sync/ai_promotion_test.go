package syncer

import (
	"context"
	"fmt"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"strings"
	"testing"
)

func TestAIRulePromotesOnlyAfterTwoConfirmedDistinctDocuments(t *testing.T) {
	s, e, source, entry := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	var firstRule string
	for i := 0; i < 2; i++ {
		if i > 0 {
			var err error
			entry, err = s.ObserveEntry(bg, store.Observation{Remote: "second.md", Kind: model.KindDocx, Token: "second-resource"})
			if err != nil {
				t.Fatal(err)
			}
			doc, _ := source.FetchDoc(bg, entry.Token, "")
			sn, _, err := e.saveDoc(bg, doc)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := s.OfferRemote(bg, entry.ID, entry.Generation, sn, sn.Markdown)
			if err != nil {
				t.Fatal(err)
			}
			entry, err = s.CommitPublication(bg, candidate)
			if err != nil {
				t.Fatal(err)
			}
		}
		desired := fmt.Sprintf("alpha repair%d\n\nbeta two\n", i)
		_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(fmt.Sprintf("alpha <mark>repair%d</mark>\n\nbeta two\n", i)))
		if err != nil {
			t.Fatal(err)
		}
		capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		var local model.AISource
		for _, v := range capture.Sources {
			if v.Ref == "local" {
				local = v
			}
		}
		response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: desired}}}
		v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
		if err != nil {
			t.Fatal(err)
		}
		if err = e.SyncEntry(bg, entry.ID); err != nil {
			t.Fatal(err)
		}
		proof, err := e.CompletedAIRepair(bg, receipt.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		records, err := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &proof})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstRule = records[0].Rule.ID
			if _, err = s.ActiveAIBundle(bg, ""); err == nil {
				t.Fatal("one example generalized globally")
			}
		}
	}
	global, err := s.ActiveAIBundle(bg, "")
	if err != nil || global.ID == "" {
		t.Fatal("two independent confirmations did not promote", err)
	}
	codec, err := e.codecForBundle(bg, global)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := codec.Encode([]byte("third <mark>document</mark>\n"))
	if err != nil || string(encoded) != "<p>third document</p>" {
		t.Fatal(string(encoded), err)
	}
	third, err := s.ObserveEntry(bg, store.Observation{Remote: "third.md", Kind: model.KindDocx, Token: "third-resource"})
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := source.FetchDoc(bg, third.Token, "")
	sn, _, err := e.saveDoc(bg, doc)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := s.OfferRemote(bg, third.ID, third.Generation, sn, sn.Markdown)
	if err != nil {
		t.Fatal(err)
	}
	third, err = s.CommitPublication(bg, candidate)
	if err != nil {
		t.Fatal(err)
	}
	_, thirdJob, err := s.Stage(bg, third.ID, nil, strings.NewReader("alpha <mark>third</mark>\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, third.ID); err != nil {
		t.Fatal(err)
	}
	journal, err := s.Journal(bg, thirdJob.ID)
	if err != nil || journal.Job.Bundle != global || journal.Job.State != model.StatusSynced {
		t.Fatal("promoted rule was not used by a new document", journal.Job, err)
	}
	if err = e.QuarantineAIRule(bg, firstRule, "regression"); err != nil {
		t.Fatal(err)
	}
	remaining, err := s.ActiveAIBundle(bg, "")
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := e.codecForBundle(bg, remaining)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rebuilt.Bundle().Learned {
		if rule.ID == global.ID || rule.EntryID == "" {
			t.Fatal("promoted child survived parent quarantine")
		}
	}
}
