package syncer

import (
	"context"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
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
	proof.AfterEvidenceHash = "forged"
	if _, err = e.LearnAIResult(bg, model.AILearningEvidence{Kind: "recovery", Recovery: &proof}); err == nil {
		t.Fatal("forged proof learned")
	}
}
