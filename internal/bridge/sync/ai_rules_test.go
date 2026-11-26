package syncer

import (
	"bytes"
	"context"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"strings"
	"testing"
	"time"
)

func TestAILearnOnlyConfirmedThenReuse(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha <mark>changed</mark>\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	var local model.AISource
	for _, v := range capture.Sources {
		if v.Ref == "local" {
			local = v
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Assessment: "repairable", Kind: "convert", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "alpha changed\n\nbeta two\n"}}}
	v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected}
	receipt, err := e.ApplyAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &model.AICompletedRepair{Receipt: receipt}}); err == nil {
		t.Fatal("unconfirmed result learned")
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.CompletedAIRepair(bg, req.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &proof})
	if err != nil || len(rules) == 0 {
		t.Fatal(rules, err)
	}
	replayed, replayErr := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &proof})
	if replayErr != nil || len(replayed) == 0 || replayed[0].Bundle != rules[0].Bundle {
		t.Fatal("crash replay changed learned artifact", replayed, replayErr)
	}
	if _, err = s.GC(bg, store.GCOptions{Now: time.Now().Add(48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	active, err := s.ActiveAIBundle(bg, en.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.codecForBundle(bg, active); err != nil {
		t.Fatal("active artifact lost after replay and GC", err)
	}
	// A compiler/regression or corrupted evidence must invalidate only its rule.
	goodCodec, er := e.codecForBundle(bg, active)
	if er != nil {
		t.Fatal(er)
	}
	badRule := rules[0].Rule
	badRule.ID = "invalid-replay"
	badRule.Source = "<u>"
	bundle := goodCodec.Bundle()
	bundle.ID = ""
	bundle.Learned = append(bundle.Learned, badRule)
	badCodec, er := markdown.NewCodec(bundle)
	if er != nil {
		t.Fatal(er)
	}
	if _, er = s.PutBlob(bg, bytes.NewReader(badCodec.Artifact())); er != nil {
		t.Fatal(er)
	}
	if er = s.PublishAIRules(bg, active, []model.AIRuleRecord{{Rule: badRule, Bundle: badCodec.Ref(), Evidence: model.AILearningEvidence{Kind: "repair", Repair: &proof}}}); er != nil {
		t.Fatal(er)
	}
	if _, er = e.checkAIBundle(bg, badCodec.Ref()); er == nil {
		t.Fatal("objectively invalid learned replay was not quarantined")
	}
	persisted, er := s.AIRules(bg)
	if er != nil {
		t.Fatal(er)
	}
	invalidQuarantined := false
	for _, r := range persisted {
		if r.Rule.ID == badRule.ID {
			invalidQuarantined = r.Quarantined
		}
	}
	if !invalidQuarantined {
		t.Fatal("invalid rule revocation was not durable")
	}
	_, next, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha <mark>next</mark>\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	j, _ := s.Journal(bg, next.ID)
	if j.Job.Bundle.ID == "" || !strings.Contains(source.xml, "next") || strings.Contains(source.xml, "mark") {
		t.Fatalf("rule not used: %+v %s", j.Job, source.xml)
	}
	settings.Mode = "off"
	_, offline, er := s.Stage(bg, en.ID, nil, strings.NewReader("alpha <mark>offline</mark>\n\nbeta two\n"))
	if er != nil {
		t.Fatal(er)
	}
	if er = e.SyncEntry(bg, en.ID); er != nil {
		t.Fatal("disabled model also disabled verified local rules", er)
	}
	offlineJob, er := s.Job(bg, offline.ID)
	if er != nil || offlineJob.State != model.StatusSynced {
		t.Fatal("verified local rules did not remain active", offlineJob.State, er)
	}
	settings.Mode = "auto"
	_, third, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha <mark>third</mark>\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: third.ID}); err != nil {
		t.Fatal(err)
	}
	if err = e.QuarantineAIRule(bg, rules[0].Rule.ID, "regression"); err != nil {
		t.Fatal(err)
	}
	writes := source.writes
	_ = e.SyncEntry(bg, en.ID)
	if source.writes != writes {
		t.Fatal("quarantined artifact admitted another mutation")
	}
	blocked, err := s.Journal(bg, third.ID)
	if err != nil || blocked.Job.State != model.StatusBlocked {
		t.Fatal("quarantine did not expose a replannable paused job", blocked.Job.State, err)
	}
	fresh, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: third.ID})
	if err != nil || fresh.Expected.Bundle == blocked.Job.Bundle {
		t.Fatal("new AI plan retained quarantined semantics", fresh.Expected.Bundle, err)
	}
}

func TestAILearnRecoveryWithoutGeneration(t *testing.T) {
	s, e, _, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha changed\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordJobOnlineFailure(bg, job.ID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "protocol_error", Outcome: "not_dispatched"}); err != nil {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), FailureCause: capture.Failure.Cause, Expected: capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	if _, err = e.ExecuteAIRecovery(bg, req); err != nil {
		t.Fatal(err)
	}
	proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "recovery", Recovery: &proof})
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
	next, err := e.CaptureAI(bg, capture.Expected.Target)
	if err != nil || len(next.Recipes) != 1 || next.Expected.Generation != capture.Expected.Generation {
		t.Fatal(next, err)
	}
	if len(next.RecipeIDs) != 1 || next.RecipeIDs[0] != rules[0].Rule.ID {
		t.Fatal("recipe lost its revocation identity")
	}
	selected := model.AIRecoveryRequest{ActionID: uuid.NewString(), RecipeID: next.RecipeIDs[0], Expected: next.Expected, FailureCause: next.Failure.Cause, Action: next.Recipes[0]}
	selected.ActionHash = ai.RecoveryHash(selected)
	e.deps.AIAllowedRules = func(context.Context, []string) error { return model.ErrUnsupportedContent }
	if _, err = e.ExecuteAIRecovery(bg, selected); err == nil {
		t.Fatal("selected recipe ran after shared revocation")
	}
	if _, err = s.AIRecoveryIntent(bg, selected.ActionID); err == nil {
		t.Fatal("revoked recipe was admitted")
	}
	filtered, er := e.CaptureAI(bg, capture.Expected.Target)
	if er != nil || len(filtered.Recipes) != 0 {
		t.Fatal("offline worker selected a shared-revoked recipe", er)
	}
	proof.AfterEvidenceHash = "forged"
	if _, err = e.LearnAIResult(bg, model.AILearningEvidence{Kind: "recovery", Recovery: &proof}); err == nil {
		t.Fatal("forged proof learned")
	}
}
