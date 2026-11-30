package syncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestAINewCreationKeepsPinnedLearnedCodec(t *testing.T) {
	s, e, source, existing := setup(t, model.KindDocx)
	defer s.Close()
	entry, err := s.EnsureEntry(bg, "created.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{existing.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	bundle := markdown.StartupRuleBundle()
	bundle.Learned = []model.AILearnedRule{{ID: "fixture-mark", Version: 1, Kind: "format", MountID: entry.MountID, EntryID: entry.ID, NodeKind: "docx", Context: "paragraph", Source: "<mark>", Opcode: "unwrap_supported_inline_preserve_text"}}
	codec, err := markdown.NewCodec(bundle)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.PutBlob(bg, bytes.NewReader(codec.Artifact()))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PinAIBundle(bg, "test-create", codec.Ref()); err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader("created <mark>content</mark>\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindAIJobBundle(bg, job.ID, codec.Ref()); err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	after, err := s.Entry(bg, entry.ID)
	if err != nil || after.Status != model.StatusSynced || source.creates != 1 || strings.Contains(source.xml, "mark") {
		t.Fatal(after, err, source.xml)
	}
}

func TestAIPreCreateFormatRepairRequiresNoDispatchedCreation(t *testing.T) {
	s, e, source, existing := setup(t, model.KindDocx)
	defer s.Close()
	entry, err := s.EnsureEntry(bg, "new-ai.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader("new <mark>document</mark>\n"))
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{existing.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	if err = e.SyncEntry(bg, entry.ID); err == nil || source.creates != 0 {
		t.Fatal("fixture created unsupported input")
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil || !capture.PreCreate {
		t.Fatal(capture, err)
	}
	var local model.AISource
	for _, v := range capture.Sources {
		if v.Ref == "local" {
			local = v
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "new document\n"}}}
	validation, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	if err != nil {
		t.Fatal(err)
	}
	if validation.Phase != "pre_create" || len(validation.Losses) == 0 {
		t.Fatal("pre-create proof/losses not recorded", validation)
	}
	receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.CompletedAIRepair(bg, receipt.RequestID)
	if err != nil || proof.FinalSnapshot == "" || source.creates != 1 {
		t.Fatal(proof, err, source.creates)
	}
}

func TestAIPreCreateCandidateMustPassFeishuCreationLayoutCheck(t *testing.T) {
	s, e, remote, _ := setup(t, model.KindDocx)
	entry, err := s.EnsureEntry(bg, "new-ai-list-code.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	suffix := "\n\n   ```text\n   output\n   ```\n\n   Keep this paragraph.\n"
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader("1. **Before**"+suffix))
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 1, []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	if err = e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnsupportedContent) || remote.creates != 0 {
		t.Fatal("original layout was not held for conversion", remote.creates, err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil || !capture.PreCreate {
		t.Fatal("original capture failed", capture.PreCreate, err)
	}
	var local model.AISource
	for _, source := range capture.Sources {
		if source.Ref == "local" {
			local = source
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{
		Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "1. Before" + suffix,
	}}}
	validation, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	var feedback *ai.ValidationError
	if validation.Valid || !errors.As(err, &feedback) || feedback.Feedback.Code != markdown.CreateListContinuation || remote.creates != 0 {
		t.Fatal("local round-trip accepted the lossy candidate without creation feedback", validation.Valid, err)
	}
}

func TestAIPreCreateMovesListContinuationWithoutChangingContent(t *testing.T) {
	s, e, remote, _ := setup(t, model.KindDocx)
	defer s.Close()
	entry, err := s.EnsureEntry(bg, "new-ai-list-continuation.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	const original = "## Notes\n\n7. **Before**\n\n   ```text\n   output 47\n   ```\n\n   Keep [reference](https://example.org/detail) and `code`.\n7. Next item\n"
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(original))
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 1, []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	if err = e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnsupportedContent) || remote.creates != 0 {
		t.Fatal("original layout was not held for conversion", remote.creates, err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil || !capture.PreCreate {
		t.Fatal(capture.PreCreate, err)
	}
	var local model.AISource
	for _, source := range capture.Sources {
		if source.Ref == "local" {
			local = source
		}
	}
	safe := strings.NewReplacer("\n   Keep ", "\nKeep ", "\n7. Next item", "\n\n8. Next item").Replace(string(local.Body))
	validate := func(body string) (model.AIValidation, error) {
		response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{
			Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: body,
		}}}
		return e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	}
	for _, mutation := range []struct{ name, before, after string }{
		{"paragraph text", "Keep ", "Drop "},
		{"fenced code", "output 47", "output 48"},
		{"inline code", "`code`", "`new`"},
		{"link label", "[reference]", "[new]"},
		{"original numbering", "8. Next", "7. Next"},
		{"restart glued to the paragraph", "\n\n8. Next", "\n8. Next"},
		{"unrelated heading", "## Notes", "## Changed"},
		{"unrelated styling", "**Before**", "Before"},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			v, err := validate(strings.Replace(safe, mutation.before, mutation.after, 1))
			if v.Valid || !errors.Is(err, ai.ErrInvalidProposal) || remote.creates != 0 {
				t.Fatal("changed candidate accepted", v.Valid, err, remote.creates)
			}
		})
	}
	validation, err := validate(safe)
	if err != nil || !validation.Valid || validation.Phase != "pre_create" || len(validation.Losses) != 1 {
		t.Fatal("content-preserving relocation rejected", validation.Valid, validation.Losses, err)
	}
	receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &model.AICompletedRepair{Receipt: receipt}}); err == nil {
		t.Fatal("created a continuation rule before independent readback")
	}
	if err = e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.CompletedAIRepair(bg, receipt.RequestID)
	if err != nil || proof.FinalSnapshot == "" || remote.creates != 1 {
		t.Fatal(proof, err, remote.creates)
	}
	result, err := remote.FetchDoc(bg, "created", "")
	if err != nil {
		t.Fatal(err)
	}
	xml := string(result.XML)
	for _, fragment := range []string{
		`<h2>Notes</h2><ol><li seq="7"><p id="created1"><b>Before</b></p><pre lang="text"><code>output 47<br/></code></pre></li></ol>`,
		`>Keep <a href="https://example.org/detail">reference</a> and <code>code</code>.</p><ol><li seq="8">Next item</li></ol>`,
	} {
		if !strings.Contains(xml, fragment) {
			t.Fatal("independent readback lacked preserved content", xml)
		}
	}
	records, err := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &proof})
	if err != nil || len(records) != 1 || records[0].Rule.Opcode != markdown.CreateListContinuation || records[0].Rule.EntryID != entry.ID {
		t.Fatal("confirmed layout should publish one entry-scoped rule", records, err)
	}
	bundle, err := e.codecForBundle(bg, records[0].Bundle)
	if err != nil {
		t.Fatal(err)
	}
	normalized, err := bundle.Normalize([]byte(original))
	if err != nil || string(normalized) != original {
		t.Fatal("creation rule altered normal editing semantics", err)
	}
}

type distinctCreationSource struct{ *fixtureCloud }

func (r distinctCreationSource) CreateDoc(ctx context.Context, parent, title string, body []byte) (cloud.Document, error) {
	doc, err := r.fixtureCloud.CreateDoc(ctx, parent, title, body)
	if err == nil {
		doc.Token = fmt.Sprintf("created-%d", r.creates)
		r.items[len(r.items)-1].Token = doc.Token
	}
	return doc, err
}

type creationFormatWorker struct{ *Engine }

func (w creationFormatWorker) ValidateAI(ctx context.Context, request model.AIPlanRequest) (model.AIValidation, error) {
	return w.ValidateAIPlan(ctx, request)
}
func (w creationFormatWorker) ApplyAI(ctx context.Context, request model.AIApplyRequest) (model.AIApplyReceipt, error) {
	return w.ApplyAIPlan(ctx, request)
}
func (w creationFormatWorker) CompletedAI(ctx context.Context, _ model.MountID, requestID string) (model.AICompletedRepair, error) {
	return w.CompletedAIRepair(ctx, requestID)
}

func TestCreationFormatRulePromotesAndRepairsThirdDocumentWithoutModel(t *testing.T) {
	s, e, remote, existing := setup(t, model.KindDocx)
	defer s.Close()
	e.source = distinctCreationSource{remote}
	settings := config.DefaultAISettings()
	settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 1, []model.MountID{existing.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	pipeline := ai.Pipeline{Repository: repo, Settings: e.deps.AISettings, Worker: creationFormatWorker{e}}
	var global model.AIBundleRef
	for i := 1; i <= 3; i++ {
		entry, err := s.EnsureEntry(bg, fmt.Sprintf("rule-create-%d.md", i), model.KindDocx)
		if err != nil {
			t.Fatal(err)
		}
		prefix := fmt.Sprintf("3. Item %d\n\n   ```text\n   original code %d\n   ```\n\n", i, i)
		paragraph := fmt.Sprintf("Keep paragraph %d.", i)
		_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(prefix+"   "+paragraph+"\n3. Next\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err = e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnsupportedContent) || remote.creates != i-1 {
			t.Fatal("unsafe source reached provider", i, remote.creates, err)
		}
		target := model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID}
		capture, err := e.CaptureAI(bg, target)
		if err != nil || !capture.PreCreate {
			t.Fatal("creation capture unavailable", i, err)
		}
		want := prefix + paragraph + "\n\n4. Next\n"
		var receipt model.AIApplyReceipt
		if i < 3 {
			if capture.CreateFormatRuleID != "" || len(capture.Sources) != 1 {
				t.Fatal("rule reused outside the confirmed scope", i)
			}
			local := capture.Sources[0]
			proposal := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{
				Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: want,
			}}}
			v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: proposal})
			if err != nil {
				t.Fatal(err)
			}
			receipt, err = e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
			if err != nil {
				t.Fatal(err)
			}
		} else {
			if capture.CreateFormatRuleID == "" || capture.Expected.Bundle != global {
				t.Fatal("confirmed promoted rule was not captured on the third document")
			}
			task, err := repo.Enqueue(bg, target, "unsupported_content", capture.Expected.InputHash)
			if err != nil {
				t.Fatal(err)
			}
			for _, phase := range []string{"validating", "executing", "verifying"} {
				next, err := pipeline.Process(bg, task)
				if err != nil || next.State != phase {
					t.Fatalf("expected %s for model-free repair, got %s: %v", phase, next.State, err)
				}
				task, err = repo.SaveTask(bg, next)
				if err != nil {
					t.Fatal(err)
				}
			}
			if task.Receipt == nil || task.Response.Patches[0].Replacement != want {
				t.Fatal("promoted rule failed to reproduce the exact expected output")
			}
			receipt = *task.Receipt
		}
		if err := e.SyncEntry(bg, entry.ID); err != nil {
			t.Fatal(err)
		}
		proof, err := e.CompletedAIRepair(bg, receipt.RequestID)
		if err != nil || proof.FinalSnapshot == "" || remote.creates != i ||
			!strings.Contains(remote.xml, paragraph) || !strings.Contains(remote.xml, `<li seq="4">Next</li>`) {
			t.Fatal("controlled readback failed", i, remote.creates, err)
		}
		if i == 3 {
			if err := e.QuarantineAIRule(bg, capture.CreateFormatRuleID, "controlled test"); err != nil {
				t.Fatal(err)
			}
			break
		}
		learned, err := e.LearnAIResult(bg, model.AILearningEvidence{Kind: "repair", Repair: &proof})
		if err != nil || len(learned) != i {
			t.Fatal("unexpected rule learning lifecycle", i, len(learned), err)
		}
		global, err = s.ActiveAIBundle(bg, "")
		if i == 1 && !errors.Is(err, store.ErrNotFound) || i == 2 && (err != nil || global.ID == "") {
			t.Fatal("rule promotion ignored distinct confirmations", i, err)
		}
	}
	entry, err := s.EnsureEntry(bg, "rule-create-quarantined.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader("1. Item\n\n   ```text\n   code\n   ```\n\n   Keep this paragraph.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnsupportedContent) || remote.creates != 3 {
		t.Fatal("quarantined rule reached the provider", remote.creates, err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil || !capture.PreCreate || capture.CreateFormatRuleID != "" {
		t.Fatal("quarantined rule was offered for replay", capture.CreateFormatRuleID, err)
	}
}
