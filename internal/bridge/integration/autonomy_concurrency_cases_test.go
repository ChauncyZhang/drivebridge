package integration

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type autonomyConcurrencyFixture struct {
	ID         string   `json:"case_id"`
	Scenarios  []string `json:"scenario_ids"`
	Mode       string   `json:"mode"`
	Base       string   `json:"base,omitempty"`
	Input      string   `json:"input"`
	Expected   string   `json:"expected_output"`
	Newer      string   `json:"newer_input,omitempty"`
	Interim    string   `json:"expected_partial,omitempty"`
	Operations int      `json:"expected_cloud_mutations"`
}

func runAutonomyConcurrencyCases(t *testing.T, plan []ai.AutonomyCase) {
	runFrozenAutonomyFixtures(t, "concurrency-restart", 15, plan, func(t *testing.T, id string, c autonomyConcurrencyFixture) {
		if c.ID != id || len(c.Scenarios) == 0 || c.Input == "" || c.Expected == "" || c.Operations < 0 {
			t.Fatal("invalid concurrency fixture", id)
		}
		switch c.Mode {
		case "binary_reopen":
			verifyAutonomyBinaryReopen(t, c)
		case "quarantine_reopen", "cancel_with_learned_rule":
			verifyAutonomyRuleRestart(t, c)
		default:
			verifyAutonomyConcurrentApply(t, c)
		}
	})
}

func prepareConcurrencyApply(t *testing.T, h *harness, capture model.AICapture, output string) model.AIApplyRequest {
	t.Helper()
	ref := "local"
	if capture.DraftEdited {
		ref = "draft"
	}
	for _, source := range capture.Sources {
		if source.Ref != ref {
			continue
		}
		id := uuid.NewString()
		response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{
			{Range: model.AISourceRange{SourceRef: ref, End: len(source.Body)}, BeforeSHA256: source.SHA256, Replacement: output},
		}}
		validation, err := h.engine.ValidateAIPlan(h.ctx, model.AIPlanRequest{RequestID: id, Expected: capture.Expected, Response: response})
		if err != nil {
			t.Fatal("fixture does not have a valid independently provable conversion", err)
		}
		return model.AIApplyRequest{RequestID: id, ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected}
	}
	t.Fatal("missing captured source", ref)
	return model.AIApplyRequest{}
}

func verifyAutonomyConcurrentApply(t *testing.T, c autonomyConcurrencyFixture) {
	t.Helper()
	kind := model.KindDocx
	initial := model.AICapture{Kind: kind, DraftEdited: c.Mode == "new_draft", Sources: []model.AISource{
		{Ref: "base", Body: []byte(c.Base)}, {Ref: "local", Body: []byte(c.Input)}, {Ref: "remote", Body: []byte(c.Base)},
		{Ref: "draft", Body: []byte(c.Input)},
	}}
	f := newEvaluationFixture(t, ai.EvaluationCase{ID: c.ID, Kind: "convert", Capture: initial, Expected: c.Expected})
	h := f.h
	req := prepareConcurrencyApply(t, h, f.capture, c.Expected)
	cloudBefore, writesBefore := observeConcurrencyProvider(t, h, h.docToken)
	switch c.Mode {
	case "new_save":
		latest := h.save(f.name, c.Newer)
		requireUnacceptedConcurrency(t, h, req)
		if h.blob(latest.Local) != c.Newer || h.read(f.name) != c.Newer {
			t.Fatal("stale Apply affected the latest local generation")
		}
	case "new_draft":
		id := f.capture.Expected.Target.ConflictID
		if id == "" || h.store.SaveDraft(h.ctx, id, strings.NewReader(c.Newer)) != nil {
			t.Fatal("cannot simulate a newer user draft")
		}
		requireUnacceptedConcurrency(t, h, req)
		conflicts, err := h.store.Conflicts(h.ctx)
		if err != nil || len(conflicts) != 1 || conflicts[0].ID != id || h.blob(conflicts[0].Draft) != c.Newer {
			t.Fatal("stale Apply affected the independently edited conflict draft", err)
		}
	case "new_remote":
		h.cloud.setDoc(h.docToken, evaluationXML(t, []byte(c.Newer)))
		cloudBefore = c.Newer
		requireUnacceptedConcurrency(t, h, req)
	case "validate_reopen":
		h.restart()
		receipt := acceptConcurrencyRequest(t, h, req)
		completeConcurrencyRequest(t, h, receipt, c.Expected, h.docToken)
		cloudBefore = c.Expected
	case "accepted_reopen":
		receipt := acceptConcurrencyRequest(t, h, req)
		h.restart()
		accepted, err := h.engine.ApplyAIPlan(h.ctx, req)
		if err != nil || accepted != receipt {
			t.Fatal("reopen replaced the already accepted request", err)
		}
		completeConcurrencyRequest(t, h, receipt, c.Expected, h.docToken)
		cloudBefore = c.Expected
	case "disable_before_dispatch", "identity_change":
		receipt := acceptConcurrencyRequest(t, h, req)
		if c.Mode == "identity_change" {
			h.checkIdentity = func(context.Context) error { return model.ErrIdentityChanged }
		} else {
			h.aiSettings.Mode = "off"
			h.aiSettings.PolicyRevision++
		}
		h.restart()
		syncErr := h.engine.SyncEntry(h.ctx, receipt.EntryID)
		journal, err := h.store.Journal(h.ctx, receipt.JobID)
		accepted, receiptErr := h.store.AIReceipt(h.ctx, req.RequestID)
		if err != nil || receiptErr != nil || accepted != receipt || len(journal.Operations) != 0 {
			t.Fatal("revoked request changed original durable identity or dispatched", syncErr, err, receiptErr)
		}
		if c.Mode == "identity_change" && !errors.Is(syncErr, model.ErrIdentityChanged) {
			t.Fatal("foreign account was not rejected", syncErr)
		}
		if proof, err := h.engine.CompletedAIRepair(h.ctx, req.RequestID); err == nil || proof.FinalSnapshot != "" {
			t.Fatal("pre-dispatch revocation manufactured a verified result", proof, err)
		}
	case "disable_after_dispatch", "cancel_after_dispatch", "partial_reopen":
		receipt := acceptConcurrencyRequest(t, h, req)
		h.cloud.mu.Lock()
		h.cloud.applyLoseAndOffline = true
		h.cloud.mu.Unlock()
		if err := h.engine.SyncEntry(h.ctx, receipt.EntryID); !errors.Is(err, model.ErrUnknownResult) {
			t.Fatal("fixture did not lose a real dispatched write", err)
		}
		if body, writes := observeConcurrencyProvider(t, h, h.docToken); body != c.Interim || writes != writesBefore+1 {
			t.Fatal("first write did not leave the independently expected partial state", body, writes)
		}
		journal, err := h.store.Journal(h.ctx, receipt.JobID)
		if err != nil || journal.Job.State != model.StatusAwaitingVerification || len(journal.Operations) != 1 || len(journal.Results) != 0 {
			t.Fatal("unconfirmed write did not preserve its original journal", journal.Job.State, err)
		}
		if c.Mode == "disable_after_dispatch" {
			h.aiSettings.Mode = "off"
			h.aiSettings.PolicyRevision++
		}
		if c.Mode == "cancel_after_dispatch" {
			if err := h.store.CancelAIRequest(h.ctx, req.RequestID); err != nil {
				t.Fatal(err)
			}
		}
		h.restart()
		h.cloud.mu.Lock()
		h.cloud.offline = false
		h.cloud.mu.Unlock()
		completeConcurrencyRequest(t, h, receipt, c.Expected, h.docToken)
		cloudBefore = c.Expected
		providerOps := recordedConcurrencyOperations(h)
		if len(providerOps) != c.Operations || providerOps[0].ID != journal.Operations[0].ID {
			t.Fatal("reopened request replayed or discarded its prior operation")
		}
		if c.Mode == "partial_reopen" && providerOps[1].BlockID == providerOps[0].BlockID {
			t.Fatal("recovery overwrote the already verified block instead of applying the remainder")
		}
	case "duplicate_apply":
		receipt := acceptConcurrentReplays(t, h, req)
		rebound := req
		rebound.ValidationID = uuid.NewString()
		if wrong, err := h.engine.ApplyAIPlan(h.ctx, rebound); !errors.Is(err, model.ErrVersionChanged) || wrong.RequestID != "" {
			t.Fatal("accepted request ID was rebound to a different validation", wrong, err)
		}
		rebound = req
		rebound.Expected.Generation++
		if wrong, err := h.engine.ApplyAIPlan(h.ctx, rebound); !errors.Is(err, model.ErrVersionChanged) || wrong.RequestID != "" {
			t.Fatal("accepted request ID was rebound to a different expected generation", wrong, err)
		}
		completeConcurrencyRequest(t, h, receipt, c.Expected, h.docToken)
		cloudBefore = c.Expected
	case "undo_newer_save":
		receipt := acceptConcurrencyRequest(t, h, req)
		completeConcurrencyRequest(t, h, receipt, c.Expected, h.docToken)
		cloudBefore = c.Expected
		capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: h.scope.MountID, EntryID: receipt.EntryID, DiagnosticCycle: uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		undo := model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: receipt.RequestID, Expected: capture.Expected}
		newer := h.save(f.name, c.Newer)
		if undone, err := h.engine.UndoAIPlan(h.ctx, undo); !errors.Is(err, model.ErrVersionChanged) || undone.RequestID != "" {
			t.Fatal("stale compensation admitted after a newer save", undone, err)
		}
		if h.read(f.name) != c.Newer || h.blob(newer.Local) != c.Newer {
			t.Fatal("losing compensation changed the fresh draft")
		}
	default:
		t.Fatal("unknown concurrency case", c.Mode)
	}
	if observed, writes := observeConcurrencyProvider(t, h, h.docToken); observed != cloudBefore || writes-writesBefore != c.Operations {
		t.Fatalf("write or provider-content invariant failed: body=%q expected=%q mutations=%d expected=%d", observed, cloudBefore, writes-writesBefore, c.Operations)
	}
}

func requireUnacceptedConcurrency(t *testing.T, h *harness, req model.AIApplyRequest) {
	t.Helper()
	receipt, err := h.engine.ApplyAIPlan(h.ctx, req)
	if !errors.Is(err, model.ErrVersionChanged) || receipt.RequestID != "" {
		t.Fatal("stale Apply was accepted or reported the wrong reason", receipt, err)
	}
	if _, err := h.store.AIReceipt(h.ctx, req.RequestID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("stale request left a durable apply receipt", err)
	}
}

func acceptConcurrencyRequest(t *testing.T, h *harness, req model.AIApplyRequest) model.AIApplyReceipt {
	t.Helper()
	receipt, err := h.engine.ApplyAIPlan(h.ctx, req)
	if err != nil || receipt.RequestID != req.RequestID || receipt.JobID == "" || receipt.Generation != req.Expected.Generation+1 {
		t.Fatal("original request was not accepted exactly once", receipt, err)
	}
	return receipt
}

func acceptConcurrentReplays(t *testing.T, h *harness, req model.AIApplyRequest) model.AIApplyReceipt {
	t.Helper()
	var checks atomic.Int32
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	h.checkIdentity = func(ctx context.Context) error {
		if checks.Add(1) > 2 {
			return nil
		}
		ready <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	type call struct {
		receipt model.AIApplyReceipt
		err     error
	}
	out := make(chan call, 2)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	for range 2 {
		go func() {
			receipt, err := h.engine.ApplyAIPlan(ctx, req)
			out <- call{receipt, err}
		}()
	}
	await(t, ready)
	await(t, ready)
	close(release)
	first, second := await(t, out), await(t, out)
	if first.err != nil || second.err != nil || first.receipt != second.receipt ||
		first.receipt.RequestID != req.RequestID || first.receipt.Generation != req.Expected.Generation+1 {
		t.Fatal("two admitted replays must return the same original receipt", first, second)
	}
	return first.receipt
}

func completeConcurrencyRequest(t *testing.T, h *harness, receipt model.AIApplyReceipt, expected, token string) {
	t.Helper()
	if err := h.engine.SyncEntry(h.ctx, receipt.EntryID); err != nil {
		t.Fatal("accepted job failed to synchronize", err)
	}
	job, err := h.store.Job(h.ctx, receipt.JobID)
	proof, verifyErr := h.engine.CompletedAIRepair(h.ctx, receipt.RequestID)
	body, _ := observeConcurrencyProvider(t, h, token)
	if err != nil || verifyErr != nil || job.State != model.StatusSynced ||
		proof.Receipt != receipt || proof.FinalSnapshot == "" || body != expected {
		t.Fatalf("same original job lacks independent F3: status=%s body=%q expected=%q errors=%v %v", job.State, body, expected, err, verifyErr)
	}
}

func observeConcurrencyProvider(t *testing.T, h *harness, token string) (string, int) {
	t.Helper()
	h.cloud.mu.Lock()
	defer h.cloud.mu.Unlock()
	resource := h.cloud.resources[token]
	body := string(resource.data)
	if resource.kind == model.KindDocx {
		body = nativeParagraphReadback(t, resource.xml)
	}
	return body, h.cloud.applies + h.cloud.uploads + h.cloud.creates + h.cloud.deletes
}

func recordedConcurrencyOperations(h *harness) []model.Operation {
	h.cloud.mu.Lock()
	defer h.cloud.mu.Unlock()
	return append([]model.Operation(nil), h.cloud.applied...)
}

func verifyAutonomyBinaryReopen(t *testing.T, c autonomyConcurrencyFixture) {
	t.Helper()
	h, _ := newAutonomyAIHarness(t)
	_ = h.read("data.bin")
	entry := h.save("data.bin", c.Input)
	pending, err := h.store.Pending(h.ctx)
	if err != nil || len(pending) != 1 {
		t.Fatal("original queue item was not persisted", err)
	}
	original := pending[0]
	_, writesBefore := observeConcurrencyProvider(t, h, h.fileToken)
	h.cloud.mu.Lock()
	h.cloud.uploadLoseAndOffline = true
	h.cloud.mu.Unlock()
	if err := h.engine.SyncEntry(h.ctx, entry.ID); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("expected original upload before losing response", err)
	}
	h.restart()
	h.cloud.mu.Lock()
	h.cloud.offline = false
	h.cloud.mu.Unlock()
	capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: h.scope.MountID, EntryID: entry.ID, JobID: original.ID})
	if err != nil || capture.Failure.Outcome != "dispatched_unconfirmed" {
		t.Fatal("reopen lost original unknown upload state", err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause,
		Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	result, err := h.engine.ExecuteAIRecovery(h.ctx, req)
	proof, receiptErr := h.engine.AIRecoveryReceipt(h.ctx, req.ActionID)
	job, readErr := h.store.Job(h.ctx, original.ID)
	body, writes := observeConcurrencyProvider(t, h, h.fileToken)
	if err != nil || receiptErr != nil || readErr != nil || result.Outcome != "completed" || !ai.RecoveryReceiptMatches(req, proof) ||
		job.State != model.StatusSynced || body != c.Expected || writes-writesBefore != c.Operations {
		t.Fatal("reopened upload did not verify original bytes with zero duplicate upload", result, err, receiptErr, readErr, job.State)
	}
}

func verifyAutonomyRuleRestart(t *testing.T, c autonomyConcurrencyFixture) {
	t.Helper()
	f := openAutonomyRuleTrial(t, autonomyRuleFixture{Recipe: "mark"})
	h := f.h
	const name = "document.md"
	h.cloud.setDoc(h.docToken, evaluationXML(t, []byte(c.Base)))
	task := f.firstRepair(t, name, h.docToken, c.Input, c.Expected, false)
	if len(task.Rules) != 1 {
		t.Fatal("first F3 did not publish a scoped rule")
	}
	before, writes := observeConcurrencyProvider(t, h, h.docToken)
	entry, job := f.saveNext(t, name, c.Newer)
	capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: h.scope.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil || capture.Expected.Bundle != task.Rules[0].Bundle {
		t.Fatal("latest input not bound to previous durable rule", err)
	}
	var accepted model.AIApplyReceipt
	var expectedJob model.JobID
	switch c.Mode {
	case "quarantine_reopen":
		if err := h.engine.QuarantineAIRule(h.ctx, task.Rules[0].Rule.ID, "controlled_reopen"); err != nil {
			t.Fatal(err)
		}
		expectedJob = job.ID
	case "cancel_with_learned_rule":
		req := prepareConcurrencyApply(t, h, capture, c.Interim)
		accepted = acceptConcurrencyRequest(t, h, req)
		expectedJob = accepted.JobID
		if err := h.store.CancelAIRequest(h.ctx, accepted.RequestID); err != nil {
			t.Fatal(err)
		}
	}
	f.restart(t)
	_ = h.engine.SyncEntry(h.ctx, entry.ID)
	after, count := observeConcurrencyProvider(t, h, h.docToken)
	actual, err := h.store.Journal(h.ctx, expectedJob)
	if err != nil || actual.Job.State != model.StatusBlocked || len(actual.Operations) != 0 || after != before || count-writes != c.Operations {
		t.Fatal("reopen activated a canceled or quarantined job", actual.Job.State, err, after, count-writes)
	}
	rules, err := h.store.AIRules(h.ctx)
	if err != nil || len(rules) != 1 || rules[0].Rule.ID != task.Rules[0].Rule.ID || rules[0].Quarantined != (c.Mode == "quarantine_reopen") {
		t.Fatal("reopen lost learned rule provenance or revocation", rules, err)
	}
	current, err := h.store.Entry(h.ctx, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode == "quarantine_reopen" && h.blob(current.Local) != c.Newer {
		t.Fatal("quarantine lost the newer user input")
	}
	if c.Mode == "cancel_with_learned_rule" {
		saved, err := h.store.AIOriginalInput(h.ctx, accepted.RequestID)
		if err != nil || h.blob(saved) != c.Newer {
			t.Fatal("canceled repair lost original unconverted user input", err)
		}
	}
}
