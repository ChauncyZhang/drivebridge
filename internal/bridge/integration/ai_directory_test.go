package integration

import (
	"context"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"testing"
	"time"
)

func TestAIDirectoryRecoveryLearnsWithoutDocumentGeneration(t *testing.T) {
	h := newHarness(t)
	if _, err := h.overlay.List(h.ctx, ""); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{h.scope.MountID}
	h.aiSettings = &settings
	h.restart()
	h.cloud.mu.Lock()
	h.cloud.offline = true
	h.cloud.mu.Unlock()
	if err := h.overlay.RefreshDirectory(h.ctx, ""); err == nil {
		t.Fatal("fixture did not fail")
	}
	h.cloud.mu.Lock()
	h.cloud.offline = false
	h.cloud.mu.Unlock()
	entry, err := h.store.EntryByRemote(h.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: entry.MountID, EntryID: entry.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	result, err := h.engine.ExecuteAIRecovery(h.ctx, req)
	if err != nil || result.Outcome != "cooldown" || !result.RetryAt.After(time.Now()) {
		t.Fatal("directory cooldown was bypassed", result, err)
	}
	if err = h.store.RecordDirectoryOnline(h.ctx, entry, nil); err != nil {
		t.Fatal(err)
	}
	expired := capture.Failure
	expired.ID = uuid.NewString()
	expired.At = time.Now().Add(-time.Hour)
	expired.RetryAfterSeconds = 0
	if err = h.store.RecordDirectoryOnline(h.ctx, entry, &expired); err != nil {
		t.Fatal(err)
	}
	capture, err = h.engine.CaptureAI(h.ctx, capture.Expected.Target)
	if err != nil {
		t.Fatal(err)
	}
	req.Expected = capture.Expected
	req.ActionID = uuid.NewString()
	req.ActionHash = ai.RecoveryHash(req)
	result, err = h.engine.ExecuteAIRecovery(h.ctx, req)
	if err != nil || result.Outcome != "completed" {
		t.Fatal(result, err)
	}
	proof, err := h.engine.AIRecoveryReceipt(h.ctx, req.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := h.engine.LearnAIResult(h.ctx, model.AILearningEvidence{Kind: "recovery", Recovery: &proof})
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
	after, err := h.store.Entry(h.ctx, entry.ID)
	if err != nil || after.Generation != entry.Generation {
		t.Fatal("metadata recovery invented document generation", after, err)
	}
	failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: req.FailureCause, Outcome: "not_dispatched"}
	if err = h.store.RecordDirectoryOnline(context.Background(), after, &failure); err != nil {
		t.Fatal(err)
	}
	next, err := h.engine.CaptureAI(h.ctx, capture.Expected.Target)
	if err != nil || len(next.Recipes) != 1 || len(next.RecipeIDs) != 1 || next.RecipeIDs[0] != rules[0].Rule.ID {
		t.Fatal("directory recipe unavailable", next, err)
	}
	if err := h.engine.QuarantineAIRule(h.ctx, next.RecipeIDs[0], "test directory revocation"); err != nil {
		t.Fatal(err)
	}
	stale := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: next.Expected, FailureCause: next.Failure.Cause, Action: next.Recipes[0], RecipeID: next.RecipeIDs[0]}
	stale.ActionHash = ai.RecoveryHash(stale)
	if result, err := h.engine.ExecuteAIRecovery(h.ctx, stale); err == nil || result.Dispatched || result.Outcome == "completed" {
		t.Fatal("revoked directory recipe was admitted", result, err)
	}
}
