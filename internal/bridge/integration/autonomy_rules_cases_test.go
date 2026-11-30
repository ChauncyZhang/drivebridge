package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type autonomyRuleFixture struct {
	ID             string   `json:"case_id"`
	Scenarios      []string `json:"scenario_ids"`
	Recipe         string   `json:"recipe"`
	Disposition    string   `json:"expected_disposition"`
	FirstInput     string   `json:"first_input"`
	FirstExpected  string   `json:"first_expected"`
	SecondInput    string   `json:"second_input,omitempty"`
	SecondExpected string   `json:"second_expected,omitempty"`
	ThirdInput     string   `json:"third_input,omitempty"`
	ThirdExpected  string   `json:"third_expected,omitempty"`
}

const requestsPerFormatRepair = 2 // initial diagnosis and the first verified format proposal

func runFrozenAutonomyFixtures[T any](t *testing.T, bucket string, count int, run func(*testing.T, string, T)) {
	t.Helper()
	const dir = "testdata/ai-autonomy"
	raw, err := os.ReadFile(filepath.Join(dir, bucket+"-sha256.json"))
	if err != nil {
		t.Fatal(err)
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil || len(files) != count {
		t.Fatalf("%s requires %d frozen fixtures: %v (%d)", bucket, count, err, len(files))
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(strings.TrimSuffix(name, ".json"), func(t *testing.T) {
			if filepath.Base(name) != name || !strings.HasPrefix(name, bucket+"-") || !strings.HasSuffix(name, ".json") {
				t.Fatal("invalid fixture path", name)
			}
			payload, err := os.ReadFile(filepath.Join(dir, "fixtures", name))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(payload)
			if hex.EncodeToString(sum[:]) != files[name] {
				t.Fatal("fixture differs from the frozen hash")
			}
			var fixture T
			parser := json.NewDecoder(bytes.NewReader(payload))
			parser.DisallowUnknownFields()
			if err := parser.Decode(&fixture); err != nil {
				t.Fatal(err)
			}
			run(t, strings.TrimSuffix(name, ".json"), fixture)
		})
	}
}

func TestAutonomyLearnedRuleCases(t *testing.T) {
	runFrozenAutonomyFixtures(t, "rules", 20, func(t *testing.T, id string, c autonomyRuleFixture) {
		if c.ID != id || len(c.Scenarios) == 0 || c.FirstInput == "" || c.FirstExpected == "" {
			t.Fatal("invalid independently labeled format-rule fixture", id)
		}
		verifyAutonomyRuleFixture(t, c)
	})
}

func ruleFixtureProposal(t *testing.T, recipe string) func(string) string {
	t.Helper()
	switch recipe {
	case "mark":
		return strings.NewReplacer("<mark>", "", "</mark>", "").Replace
	case "underline":
		return strings.NewReplacer("<u>", "", "</u>", "").Replace
	case "span":
		return strings.NewReplacer("<span>", "", "</span>", "").Replace
	case "bullet":
		return strings.NewReplacer("◦ ", "- ").Replace
	case "compound":
		return strings.NewReplacer("<mark>", "", "</mark>", "", "• ", "- ").Replace
	default:
		t.Fatal("unknown test recipe", recipe)
		return nil
	}
}

type autonomyRuleTrial struct {
	h        *harness
	settings *config.AISettings
	path     string
	repo     *ai.Repository
	pipeline ai.Pipeline
	calls    atomic.Int32
}

func openAutonomyRuleTrial(t *testing.T, c autonomyRuleFixture) *autonomyRuleTrial {
	t.Helper()
	h, s := newAutonomyAIHarness(t)
	f := &autonomyRuleTrial{h: h, settings: s, path: filepath.Join(h.root, "ai-rules")}
	repo, err := ai.OpenRepository(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.repo = repo
	t.Cleanup(func() { _ = f.repo.Close() })
	f.pipeline = ai.Pipeline{Repository: repo, Worker: aiEnginePort{h}, Model: syntheticAIClientWithFormat(t, &f.calls, ruleFixtureProposal(t, c.Recipe)),
		Settings: func(context.Context) (config.AISettings, error) { return *s, nil }}
	return f
}

func (f *autonomyRuleTrial) restart(t *testing.T) {
	t.Helper()
	f.h.restart()
	if err := f.repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.repo, f.pipeline.Repository = repo, repo
}

func (f *autonomyRuleTrial) firstRepair(t *testing.T, name, token, input, expected string, stopBeforeProof bool) ai.Task {
	t.Helper()
	h := f.h
	_ = h.read(name)
	entry := h.save(name, input)
	target := model.AITarget{MountID: h.scope.MountID, EntryID: entry.ID, DiagnosticCycle: uuid.NewString()}
	task, err := f.repo.Enqueue(h.ctx, target, "unsupported_content", string(entry.Local))
	if err != nil {
		t.Fatal(err)
	}
	oldCloud := h.cloud.doc(t, token)
	for step := 0; step < 20; step++ {
		next, err := f.pipeline.Process(h.ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		task, err = f.repo.SaveTask(h.ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		switch task.State {
		case "verifying":
			if task.Receipt == nil || h.cloud.doc(t, token) != oldCloud {
				t.Fatal("first repair verified without a new provider readback")
			}
			// An accepted plan does not publish a rule. Check both the worker
			// evidence API and the durable rule table before the first dispatch.
			if _, err := h.engine.LearnAIResult(h.ctx, model.AILearningEvidence{Kind: "repair", Repair: &model.AICompletedRepair{Receipt: *task.Receipt}}); err == nil {
				t.Fatal("accepted plan learned a rule before F3")
			}
			if stopBeforeProof {
				return task
			}
			if err := h.engine.SyncEntry(h.ctx, entry.ID); err != nil {
				t.Fatal("first repair could not sync", err)
			}
		case "completed":
			if task.Completed == nil || task.Completed.FinalSnapshot == "" || h.cloud.doc(t, token) != expected {
				t.Fatalf("first repair lacks independently expected readback: %q != %q", h.cloud.doc(t, token), expected)
			}
			return task
		case "stale", "stopped", "canceled", "waiting":
			t.Fatal("first task did not reach verified repair", task.State, task.LastError, task.ValidationFeedback)
		}
	}
	t.Fatal("first repair did not terminate")
	return task
}

func (f *autonomyRuleTrial) saveNext(t *testing.T, name, input string) (model.Entry, model.Job) {
	t.Helper()
	entry := f.h.save(name, input)
	jobs, err := f.h.store.Pending(f.h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if job.EntryID == entry.ID && job.Generation == entry.Generation {
			return entry, job
		}
	}
	t.Fatal("independent saved revision did not produce a durable job")
	return model.Entry{}, model.Job{}
}

func (f *autonomyRuleTrial) addDocument(t *testing.T, name string) string {
	t.Helper()
	token := uuid.NewString()
	h := f.h
	h.cloud.mu.Lock()
	h.cloud.resources[token] = resource{kind: model.KindDocx, name: strings.TrimSuffix(name, ".md"),
		parent: h.scope.FolderToken, xml: `<p id="a">alpha beta gamma</p><p id="b">stable line</p>`, revision: 1}
	h.cloud.mu.Unlock()
	if err := h.overlay.RefreshDirectory(h.ctx, ""); err != nil {
		t.Fatal(err)
	}
	_ = h.read(name)
	return token
}

func verifyAutonomyRuleFixture(t *testing.T, c autonomyRuleFixture) {
	t.Helper()
	f := openAutonomyRuleTrial(t, c)
	h := f.h
	const primary = "document.md"
	h.cloud.setDoc(h.docToken, `<p id="a">alpha beta gamma</p><p id="b">stable line</p>`)
	disabled := c.Disposition == "disabled" || c.Disposition == "forged_evidence"
	f.settings.LearnRules = !disabled
	task := f.firstRepair(t, primary, h.docToken, c.FirstInput, c.FirstExpected, c.Disposition == "await_first_proof")
	rules, err := h.store.AIRules(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != requestsPerFormatRepair {
		t.Fatal("first use must exercise the actual diagnostic and proposal requests", f.calls.Load())
	}
	if disabled || c.Disposition == "await_first_proof" {
		if len(rules) != 0 || len(task.Rules) != 0 {
			t.Fatal("unverified or unauthorized result published a rule", rules)
		}
		if c.Disposition == "forged_evidence" {
			f.settings.LearnRules = true
			fake := *task.Completed
			fake.FinalSnapshot = model.SnapshotID(strings.Repeat("1", 64))
			if _, err := h.engine.LearnAIResult(h.ctx, model.AILearningEvidence{Kind: "repair", Repair: &fake}); !errors.Is(err, store.ErrIntegrity) {
				t.Fatal("forged F3 body authorized learning", err)
			}
			rules, err = h.store.AIRules(h.ctx)
			if err != nil || len(rules) != 0 {
				t.Fatal("forged evidence changed the artifact table", rules, err)
			}
		}
		return
	}
	if len(task.Rules) != 1 || len(rules) != 1 || rules[0].Rule.EntryID != task.Target.EntryID || rules[0].Rule.MountID != h.scope.MountID ||
		rules[0].Evidence.Repair == nil || rules[0].Evidence.Repair.Receipt.RequestID != task.Receipt.RequestID {
		t.Fatal("learned rule lost independently verified first-use scope", rules)
	}
	firstRule := rules[0]
	if c.Recipe == "compound" && firstRule.Rule.Opcode != markdown.ComposeFormatOperators {
		t.Fatal("compound rule was widened into an incomplete single operator", firstRule.Rule)
	}
	switch c.Disposition {
	case "protect_structure":
		var bundle markdown.RuleBundle
		if err := json.Unmarshal([]byte(h.blob(model.BlobID(firstRule.Bundle.ID))), &bundle); err != nil {
			t.Fatal(err)
		}
		bundle.ID = firstRule.Bundle.ID
		codec, err := markdown.NewCodec(bundle)
		if err != nil || codec.Ref() != firstRule.Bundle {
			t.Fatal("persisted signed rule bundle cannot be reused", err)
		}
		protected, err := codec.Normalize([]byte(c.SecondInput))
		if err != nil || string(protected) != c.SecondExpected || c.SecondInput != c.SecondExpected {
			t.Fatalf("persisted rule modified protected context: %q, %v", protected, err)
		}
	case "idempotent":
		f.restart(t)
		record, err := h.engine.LearnAIResult(h.ctx, model.AILearningEvidence{Kind: "repair", Repair: task.Completed})
		rules, readErr := h.store.AIRules(h.ctx)
		if err != nil || readErr != nil || len(record) != 1 || len(rules) != 1 || record[0].Bundle != firstRule.Bundle ||
			record[0].Rule.ID != firstRule.Rule.ID || f.calls.Load() != requestsPerFormatRepair {
			t.Fatal("restart replay duplicated or replaced the first published rule", err, readErr)
		}
	case "reuse", "reuse_restart", "reuse_model_off", "different_entry", "quarantine", "quarantine_newer_draft", "promotion":
		verifyAutonomyRuleReuse(t, f, c, firstRule)
	default:
		t.Fatal("unknown rule verification disposition", c.Disposition)
	}
}

func verifyAutonomyRuleReuse(t *testing.T, f *autonomyRuleTrial, c autonomyRuleFixture, rule model.AIRuleRecord) {
	t.Helper()
	h := f.h
	name, token := "document.md", h.docToken
	input, expected := c.SecondInput, c.SecondExpected
	beforeCalls := f.calls.Load()
	if c.Disposition == "reuse_restart" {
		f.restart(t)
	}
	if c.Disposition == "reuse_model_off" {
		f.settings.Mode = "off"
	}
	if c.Disposition == "different_entry" {
		name = "unverified.md"
		token = f.addDocument(t, name)
	}
	wantBundle := rule.Bundle
	if c.Disposition == "promotion" {
		promotedToken := f.addDocument(t, "independent.md")
		task := f.firstRepair(t, "independent.md", promotedToken, c.SecondInput, c.SecondExpected, false)
		if len(task.Rules) == 0 || f.calls.Load() != beforeCalls+requestsPerFormatRepair {
			t.Fatal("second independent document did not obtain its own confirmed proof")
		}
		beforeCalls += requestsPerFormatRepair
		promoted, err := h.store.ActiveAIBundle(h.ctx, "")
		if err != nil || promoted.ID == "" || promoted == rule.Bundle {
			t.Fatal("two independent sources did not yield a distinct promoted bundle", promoted, err)
		}
		wantBundle = promoted
		name = "third.md"
		token = f.addDocument(t, name)
		input, expected = c.ThirdInput, c.ThirdExpected
	}
	entry, job := f.saveNext(t, name, input)
	if c.Disposition == "quarantine" || c.Disposition == "quarantine_newer_draft" {
		if _, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID}); err != nil {
			t.Fatal(err)
		}
		job, err := h.store.Job(h.ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if job.Bundle != rule.Bundle {
			t.Fatal("fixture failed to bind the upcoming revision to the learned artifact", job.Bundle)
		}
		if err := h.engine.QuarantineAIRule(h.ctx, rule.Rule.ID, "fixture_regression"); err != nil {
			t.Fatal(err)
		}
	}
	oldCloud := h.cloud.doc(t, token)
	err := h.engine.SyncEntry(h.ctx, entry.ID)
	final, readErr := h.store.Job(h.ctx, job.ID)
	if readErr != nil || f.calls.Load() != beforeCalls {
		t.Fatal("evaluating replay changed model usage or lost the original job", readErr)
	}
	switch c.Disposition {
	case "different_entry", "quarantine", "quarantine_newer_draft":
		draft, draftErr := h.store.Entry(h.ctx, entry.ID)
		if final.State != model.StatusBlocked || h.cloud.doc(t, token) != oldCloud || draftErr != nil || h.blob(draft.Local) != input {
			t.Fatal("unauthorized rule modified a different target or lost the newer local draft", final.State, err, draftErr)
		}
	case "reuse", "reuse_restart", "reuse_model_off", "promotion":
		remote := h.cloud.doc(t, token)
		if err != nil || final.State != model.StatusSynced || final.Bundle != wantBundle || remote != expected {
			journal, _ := h.store.Journal(h.ctx, job.ID)
			t.Fatalf("zero-model reuse must use the verified bundle and cloud body: job=%s bundle=%t body=%q want=%q code=%q diagnostic=%+v operations=%d err=%v", final.State, final.Bundle == wantBundle, remote, expected, journal.ErrorCode, journal.Diagnostic, len(journal.Operations), err)
		}
	}
}
