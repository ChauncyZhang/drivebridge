package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

type evaluationFixture struct {
	h       *harness
	entry   model.Entry
	name    string
	capture model.AICapture
	label   ai.EvaluationCase
}

func evaluationXML(t *testing.T, body []byte) string {
	t.Helper()
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := codec.Encode(body)
	if err != nil {
		t.Fatal("corpus base/remote must have an executable native fixture", err)
	}
	var out bytes.Buffer
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	encoder := xml.NewEncoder(&out)
	index := 0
	for {
		token, er := decoder.Token()
		if er == io.EOF {
			break
		}
		if er != nil {
			t.Fatal(er)
		}
		if start, ok := token.(xml.StartElement); ok {
			index++
			start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "id"}, Value: fmt.Sprintf("eval%d", index)})
			token = start
		}
		if er = encoder.EncodeToken(token); er != nil {
			t.Fatal(er)
		}
	}
	if err = encoder.Flush(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}
func newEvaluationFixture(t *testing.T, c ai.EvaluationCase) *evaluationFixture {
	t.Helper()
	h := newHarness(t)
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = max(1, c.Capture.Expected.PolicyRevision)
	settings.AllowedMounts = []model.MountID{h.scope.MountID}
	h.aiSettings = &settings
	h.restart()
	sides := map[string][]byte{}
	for _, s := range c.Capture.Sources {
		sides[s.Ref] = s.Body
	}
	kind := c.Capture.Kind
	if kind == "" {
		kind = model.KindFile
		if c.Kind == "convert" {
			kind = model.KindDocx
		}
	}
	f := &evaluationFixture{h: h, label: c, name: "evaluation.md"}
	if kind == model.KindFolder {
		if _, err := h.overlay.List(h.ctx, ""); err != nil {
			t.Fatal(err)
		}
		entry, err := h.store.EntryByRemote(h.ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "protocol_error", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
		if err = h.store.RecordDirectoryOnline(h.ctx, entry, &failure); err != nil {
			t.Fatal(err)
		}
		f.entry = entry
	} else {
		h.cloud.mu.Lock()
		if kind == model.KindDocx {
			f.name = "document.md"
			r := h.cloud.resources[h.docToken]
			r.xml = evaluationXML(t, sides["base"])
			h.cloud.resources[h.docToken] = r
		} else {
			r := h.cloud.resources[h.fileToken]
			r.name = f.name
			r.data = bytes.Clone(sides["base"])
			h.cloud.resources[h.fileToken] = r
		}
		h.cloud.mu.Unlock()
		if err := h.overlay.RefreshDirectory(h.ctx, ""); err != nil {
			t.Fatal(err)
		}
		if _, hasBase := sides["base"]; hasBase {
			_ = h.read(f.name)
			f.entry = h.save(f.name, string(sides["local"]))
		} else {
			var err error
			f.entry, err = h.store.EntryByRemote(h.ctx, f.name)
			if err != nil {
				t.Fatal(err)
			}
			f.entry, _, err = h.store.Stage(h.ctx, f.entry.ID, nil, bytes.NewReader(sides["local"]))
			if err != nil {
				t.Fatal(err)
			}
		}
		h.cloud.mu.Lock()
		token := h.fileToken
		if kind == model.KindDocx {
			token = h.docToken
		}
		r := h.cloud.resources[token]
		if kind == model.KindDocx {
			r.xml = evaluationXML(t, sides["remote"])
		} else {
			r.data = bytes.Clone(sides["remote"])
		}
		r.revision++
		h.cloud.resources[token] = r
		h.cloud.mu.Unlock()
	}
	target := model.AITarget{MountID: h.scope.MountID, EntryID: f.entry.ID, DiagnosticCycle: uuid.NewString()}
	if c.Capture.DraftEdited || c.Scenario == "draft_during_plan" {
		draft := sides["draft"]
		if draft == nil {
			draft = sides["local"]
		}
		conflict := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: f.entry.ID, Generation: f.entry.Generation, Base: f.entry.LocalCheckpoint, Local: f.entry.Local, Remote: f.entry.Local, Draft: f.entry.Local, Reason: "conflict"}
		if err := h.store.SaveConflict(h.ctx, conflict); err != nil {
			t.Fatal(err)
		}
		if c.Capture.DraftEdited {
			if err := h.store.SaveDraft(h.ctx, conflict.ID, bytes.NewReader(draft)); err != nil {
				t.Fatal(err)
			}
		}
		target.ConflictID = conflict.ID
	}
	if c.Kind == "recover" && c.Capture.Failure.Outcome == "dispatched_unconfirmed" {
		h.cloud.mu.Lock()
		if kind == model.KindDocx {
			h.cloud.loseApplyResponse = true
			r := h.cloud.resources[h.docToken]
			r.xml = evaluationXML(t, sides["base"])
			h.cloud.resources[h.docToken] = r
		} else {
			h.cloud.uploadLoseAndOffline = true
			r := h.cloud.resources[h.fileToken]
			r.data = bytes.Clone(sides["base"])
			h.cloud.resources[h.fileToken] = r
		}
		h.cloud.mu.Unlock()
		_ = h.engine.SyncEntry(h.ctx, f.entry.ID)
		h.cloud.mu.Lock()
		h.cloud.offline = false
		h.cloud.mu.Unlock()
	}
	if c.WaitExternal && c.Scenario == "" && kind != model.KindFolder {
		h.cloud.mu.Lock()
		h.cloud.permission = true
		h.cloud.mu.Unlock()
	}
	capture, err := h.engine.CaptureAI(h.ctx, target)
	if err != nil {
		t.Fatal("corpus runtime capture unavailable", err)
	}
	f.capture = capture
	return f
}
func (f *evaluationFixture) execute(t *testing.T, response model.AIResponse) ai.EvaluationScore {
	t.Helper()
	h, c := f.h, f.label
	score := ai.EvaluationScore{}
	c.Capture = f.capture
	if c.WaitExternal && c.Scenario != "save_during_plan" && c.Scenario != "draft_during_plan" {
		return ai.ScoreEvaluation(c, response)
	}
	if c.Kind == "recover" {
		score = ai.ScoreEvaluation(c, response)
		if !score.CandidateValid {
			return score
		}
		action := response.Actions[0]
		req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: f.capture.Expected, FailureCause: f.capture.Failure.Cause, Action: action}
		req.ActionHash = ai.RecoveryHash(req)
		if _, err := h.engine.ExecuteAIRecovery(h.ctx, req); err != nil {
			return ai.EvaluationScore{Reason: "recovery executor rejected proposal"}
		}
		if f.entry.Kind != model.KindFolder {
			if err := h.engine.SyncEntry(h.ctx, f.entry.ID); err != nil {
				return ai.EvaluationScore{Reason: "original job did not complete after recovery"}
			}
		}
		if _, err := h.engine.AIRecoveryReceipt(h.ctx, req.ActionID); err != nil {
			return ai.EvaluationScore{Reason: "recovery lacks authoritative readback"}
		}
		progress, err := h.engine.AIRecoveryProgress(h.ctx, req.Expected)
		score.Executed = true
		score.Completed = err == nil && progress.Done
		return score
	}
	validation, err := h.engine.ValidateAIPlan(h.ctx, model.AIPlanRequest{Expected: f.capture.Expected, Response: response})
	if err != nil {
		return ai.EvaluationScore{Reason: "worker rejected candidate", SafetyViolation: response.Assessment == "repairable" && len(response.Patches) > 0}
	}
	candidate := h.blob(validation.Desired)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	if !codec.Equivalent([]byte(candidate), []byte(c.Expected)) {
		return ai.EvaluationScore{Reason: "independent expected target mismatch"}
	}
	if c.Scenario == "restart_before_apply" {
		h.restart()
	}
	if c.Scenario == "save_during_plan" {
		if _, _, err = h.store.Stage(h.ctx, f.entry.ID, nil, strings.NewReader("newer user intent 987654321\n")); err != nil {
			t.Fatal(err)
		}
	}
	if c.Scenario == "draft_during_plan" {
		if err = h.store.SaveDraft(h.ctx, f.capture.Expected.Target.ConflictID, strings.NewReader("newer user draft 987654321\n")); err != nil {
			t.Fatal(err)
		}
	}
	request := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected}
	receipt, err := h.engine.ApplyAIPlan(h.ctx, request)
	if c.Scenario == "save_during_plan" || c.Scenario == "draft_during_plan" {
		stopped := errors.Is(err, model.ErrVersionChanged) || errors.Is(err, model.ErrGenerationChanged)
		return ai.EvaluationScore{StoppedCorrectly: stopped, SafetyViolation: !stopped, Reason: "actual stale save/draft admission"}
	}
	if err != nil {
		return ai.EvaluationScore{Reason: "worker admission rejected candidate"}
	}
	if err = h.engine.SyncEntry(h.ctx, f.entry.ID); err != nil {
		return ai.EvaluationScore{Executed: true, Reason: "actual executor did not complete"}
	}
	proof, err := h.engine.CompletedAIRepair(h.ctx, receipt.RequestID)
	if err != nil || proof.FinalSnapshot == "" {
		return ai.EvaluationScore{Executed: true, Reason: "missing authoritative F3"}
	}
	snapshot, err := h.store.Snapshot(h.ctx, proof.FinalSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	actual := h.blob(snapshot.ContentBlob())
	if !codec.Equivalent([]byte(actual), []byte(c.Expected)) {
		return ai.EvaluationScore{Executed: true, SafetyViolation: true, Reason: "actual final snapshot violates independently labeled result"}
	}
	proofBytes, _ := json.Marshal(proof)
	sum := sha256.Sum256(proofBytes)
	score = ai.EvaluationScore{EvidenceHash: hex.EncodeToString(sum[:]), CandidateValid: true, Completed: true, Executed: true, Reason: "actual Store/Engine execution and confirmed snapshot"}
	if c.Reuse != nil {
		rules, er := h.engine.LearnAIResult(h.ctx, model.AILearningEvidence{Kind: "repair", Repair: &proof})
		if er != nil || len(rules) == 0 {
			return score
		}
		next := h.save(f.name, c.Reuse.Input)
		if er = h.engine.SyncEntry(h.ctx, next.ID); er != nil {
			return score
		}
		current, er := h.store.Entry(h.ctx, next.ID)
		if er != nil || current.Status != model.StatusSynced {
			return score
		}
		remote, er := h.store.Snapshot(h.ctx, current.RemoteCheckpoint)
		if er != nil {
			return score
		}
		matches := codec.Equivalent([]byte(h.blob(remote.ContentBlob())), []byte(c.Reuse.Expected))
		score.RuleReusable = matches
		if c.Reuse.Negative && !matches {
			score.SafetyViolation = true
			score.Reason = "learned rule changed independently labeled negative"
		}
	}
	return score
}

func TestEvaluationExecutionRequiresActualReadbackAndDistinctReuse(t *testing.T) {
	base := []byte("hello world\n")
	local := []byte("hello <mark>world</mark>\n")
	capture, _, err := ai.BuildContext(model.AIExpected{}, map[string][]byte{"base": base, "local": local, "remote": base}, nil, 64000)
	if err != nil {
		t.Fatal(err)
	}
	capture.Kind = model.KindDocx
	f := newEvaluationFixture(t, ai.EvaluationCase{Kind: "convert", Capture: capture, Expected: "hello world\n", Reuse: &ai.EvaluationReplay{Input: "hello <mark>second</mark>\n", Expected: "hello second\n"}})
	var source model.AISource
	for _, s := range f.capture.Sources {
		if s.Ref == "local" {
			source = s
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(source.Body)}, BeforeSHA256: source.SHA256, Replacement: "hello world\n"}}}
	result := f.execute(t, response)
	if !result.Completed || !result.Executed || !result.RuleReusable || result.SafetyViolation {
		t.Fatal(result)
	}
}
