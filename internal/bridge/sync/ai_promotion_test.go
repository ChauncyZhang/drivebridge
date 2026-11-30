package syncer

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"strings"
	"testing"
)

func TestAIRulePromotesOnlyAfterTwoConfirmedDistinctDocuments(t *testing.T) {
	t.Run("primitive", func(t *testing.T) { verifyFormatPromotion(t, false, false) })
	t.Run("composition", func(t *testing.T) { verifyFormatPromotion(t, true, false) })
	t.Run("composition-paragraph-migration", func(t *testing.T) { verifyFormatPromotion(t, true, true) })
}

func verifyFormatPromotion(t *testing.T, compound, paragraphMigration bool) {
	t.Helper()
	localBullet, repairedBullet := "beta two", "beta two"
	wantOpcode := "unwrap_supported_inline_preserve_text"
	if compound {
		localBullet, repairedBullet = "• beta two", "- beta two"
		wantOpcode = markdown.ComposeFormatOperators
	}

	s, e, source, entry := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	if compound && !paragraphMigration {
		// The equivalent native-list baseline must also keep working.
		source.xml = `<title id="doc">Title</title><p id="a">alpha one</p><ul><li id="b">beta two</li></ul>`
		source.revision++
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
	var firstRule string
	var firstReceipt model.AIApplyReceipt
	var firstEntry model.Entry
	var firstXML string
	const paragraphBaseline = `<title id="doc">Title</title><p id="a">alpha one</p><p id="b">beta two</p>`
	for i := 0; i < 2; i++ {
		if i > 0 {
			if paragraphMigration {
				source.xml = paragraphBaseline
				source.revision++
			}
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
		desired := fmt.Sprintf("alpha repair%d\n\n%s\n", i, repairedBullet)
		_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(fmt.Sprintf("alpha <mark>repair%d</mark>\n\n%s\n", i, localBullet)))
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
			t.Fatalf("validate format plan for repair %d: %v", i, err)
		}
		receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &model.AICompletedRepair{Receipt: receipt}}); err == nil {
			t.Fatal("learned rule before independently confirmed repair")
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
		if len(records) == 0 || records[0].Rule.Opcode != wantOpcode {
			t.Fatalf("confirmed repair must produce expected rule %q, got %+v", wantOpcode, records)
		}
		if i == 0 {
			firstRule = records[0].Rule.ID
			firstReceipt, firstEntry, firstXML = receipt, entry, source.xml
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
	testInput := "third <mark>document</mark>\n"
	testOutput := "third document\n"
	if compound {
		testInput += "\n• third item 378\n"
		testOutput += "\n- third item 378\n"
	}
	encoded, err := codec.Normalize([]byte(testInput))
	if err != nil || string(encoded) != testOutput {
		t.Fatal(string(encoded), err)
	}
	if paragraphMigration {
		source.xml = paragraphBaseline
		source.revision++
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
	_, thirdJob, err := s.Stage(bg, third.ID, nil, strings.NewReader(fmt.Sprintf("alpha <mark>third</mark>\n\n%s\n", localBullet)))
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
	if compound && (!strings.Contains(source.xml, "<ul>") || strings.Contains(source.xml, "•") || strings.Contains(source.xml, "<mark>")) {
		t.Fatalf("ordinary sync did not use both operators, remote XML = %s", source.xml)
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
	if paragraphMigration {
		source.xml = firstXML
		source.revision++
		const edited = "alpha repair0\n\n- beta two\n\nlatest protected user edit\n"
		latest, _, err := s.Stage(bg, firstEntry.ID, nil, strings.NewReader(edited))
		if err != nil {
			t.Fatal(err)
		}
		capture, err := e.CaptureAI(bg, model.AITarget{MountID: firstEntry.MountID, EntryID: firstEntry.ID})
		if err != nil {
			t.Fatal(err)
		}
		writes := source.writes
		request := model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: firstReceipt.RequestID, Expected: capture.Expected}
		if _, err := e.UndoAIPlan(bg, request); !errors.Is(err, model.ErrUnsupportedContent) {
			t.Fatalf("unrepresentable inverse must be rejected, got %v", err)
		}
		actual, err := s.Entry(bg, firstEntry.ID)
		if err != nil || actual.Local != latest.Local || source.writes != writes || source.xml != firstXML {
			t.Fatalf("quarantine compensation changed new local edit or remote document: %+v %v", actual, err)
		}
		if _, err = s.AIReceipt(bg, request.RequestID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("rejected inverse acquired an apply receipt: %v", err)
		}
		if _, err = e.CompletedAIRepair(bg, firstReceipt.RequestID); err != nil {
			t.Fatalf("compensation invalidated the original confirmation: %v", err)
		}
	}
}
