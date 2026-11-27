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
	"time"
)

func learnPromotedRetryRule(t *testing.T, s *store.Store, e *Engine, source *fixtureCloud, en model.Entry) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if i > 0 {
			var err error
			en, err = s.ObserveEntry(bg, store.Observation{Remote: "rule-proof-second.md", Kind: model.KindDocx, Token: "second-proof"})
			if err != nil {
				t.Fatal(err)
			}
			doc, _ := source.FetchDoc(bg, en.Token, "")
			sn, _, err := e.saveDoc(bg, doc)
			if err != nil {
				t.Fatal(err)
			}
			p, err := s.OfferRemote(bg, en.ID, en.Generation, sn, sn.Markdown)
			if err != nil {
				t.Fatal(err)
			}
			en, err = s.CommitPublication(bg, p)
			if err != nil {
				t.Fatal(err)
			}
		}
		_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader(fmt.Sprintf("alpha <mark>proof%d</mark>\n\nbeta two\n", i)))
		if err != nil {
			t.Fatal(err)
		}
		cap, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		local := cap.Sources[0]
		for _, v := range cap.Sources {
			if v.Ref == "local" {
				local = v
			}
		}
		response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: fmt.Sprintf("alpha proof%d\n\nbeta two\n", i)}}}
		v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: cap.Expected, Response: response})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
		if err != nil {
			t.Fatal(err)
		}
		if err = e.SyncEntry(bg, en.ID); err != nil {
			t.Fatal(err)
		}
		proof, err := e.CompletedAIRepair(bg, receipt.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &proof}); err != nil {
			t.Fatal(err)
		}
	}
}
func TestConfirmedRulesAutomaticallyRetryOldBlockedInput(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	old, err := s.EnsureEntry(bg, "old-waiter.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	old, j, err := s.Stage(bg, old.ID, nil, strings.NewReader("old <mark>100</mark>\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, old.ID); err == nil || source.creates != 0 {
		t.Fatal("fixture not blocked before dispatch")
	}
	learnPromotedRetryRule(t, s, e, source, en)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		job, err := s.Job(bg, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if job.State == model.StatusSynced {
			after, _ := s.Entry(bg, old.ID)
			if after.Generation != old.Generation || job.Local != j.Local {
				t.Fatalf("automatic retry changed input: generation %d=>%d local %s=>%s; job generation=%d local=%s", old.Generation, after.Generation, old.Local, after.Local, job.Generation, job.Local)
			}
			resolutions, err := s.AIRuleResolutions(bg)
			if err != nil || len(resolutions) != 1 || resolutions[0].FinalSnapshot == "" {
				t.Fatal("missing independent completion", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("confirmed rule did not automatically recover old blocked job")
}

func TestConfirmedRuleRetryRechecksRevokedMountBeforeWrite(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	old, err := s.EnsureEntry(bg, "revoked-old.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Stage(bg, old.ID, nil, strings.NewReader("old <mark>100</mark>\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, old.ID); err == nil {
		t.Fatal("fixture not blocked")
	}
	learnPromotedRetryRule(t, s, e, source, en)
	candidates, err := s.AIRuleRetryCandidates(bg, 16)
	if err != nil || len(candidates) != 1 {
		t.Fatal(candidates, err)
	}
	accepted, err := e.adoptConfirmedRule(bg, candidates[0])
	if err != nil || !accepted {
		t.Fatal(err)
	}
	settings.AllowedMounts = nil
	if err = e.SyncEntry(bg, old.ID); err == nil {
		t.Fatal("revoked mount allowed automatic write")
	}
	if source.creates != 0 {
		t.Fatal("revoked rule retry created a document")
	}
}
