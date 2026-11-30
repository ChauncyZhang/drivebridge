package integration

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type aiTestSecrets struct{}

func (aiTestSecrets) Load(context.Context, string) ([]byte, error) {
	return []byte("sk-synthetic-only"), nil
}

type aiEnginePort struct{ h *harness }

func (p aiEnginePort) CaptureAI(ctx context.Context, t model.AITarget) (model.AICapture, error) {
	return p.h.engine.CaptureAI(ctx, t)
}
func (p aiEnginePort) ValidateAI(ctx context.Context, r model.AIPlanRequest) (model.AIValidation, error) {
	return p.h.engine.ValidateAIPlan(ctx, r)
}
func (p aiEnginePort) ApplyAI(ctx context.Context, r model.AIApplyRequest) (model.AIApplyReceipt, error) {
	return p.h.engine.ApplyAIPlan(ctx, r)
}
func (p aiEnginePort) CompletedAI(ctx context.Context, _ model.MountID, id string) (model.AICompletedRepair, error) {
	return p.h.engine.CompletedAIRepair(ctx, id)
}
func (p aiEnginePort) LearnAIResult(ctx context.Context, _ model.MountID, e model.AILearningEvidence) ([]model.AIRuleRecord, error) {
	return p.h.engine.LearnAIResult(ctx, e)
}
func (p aiEnginePort) AIRecoveryActions(context.Context, model.MountID) ([]ai.ActionDescriptor, error) {
	return p.h.engine.AIRecoveryDescriptors(), nil
}
func (p aiEnginePort) RecoverAI(ctx context.Context, r model.AIRecoveryRequest) (model.AIActionResult, error) {
	return p.h.engine.ExecuteAIRecovery(ctx, r)
}
func (p aiEnginePort) CompletedRecoveryAI(ctx context.Context, _ model.MountID, id string) (model.AICompletedRecovery, error) {
	return p.h.engine.AIRecoveryReceipt(ctx, id)
}

// A real Responses transport and strict JSON protocol drive the actual durable
// Store/Overlay/VFS/Engine; only the upstream service and model are synthetic.
func TestAIAutonomousEndToEnd(t *testing.T) {
	h := newHarness(t)
	_ = h.read("document.md")
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.AllowedMounts = []model.MountID{h.scope.MountID}
	settings.PolicyRevision = 1
	h.aiSettings = &settings
	h.restart()
	var calls atomic.Int32
	client := syntheticAIClient(t, &calls)
	repoPath := filepath.Join(h.root, "ai")
	repo, err := ai.OpenRepository(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { repo.Close() }()
	pipeline := ai.Pipeline{Repository: repo, Worker: aiEnginePort{h}, Model: client, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	drive := func(entry model.Entry, cause string) ai.Task {
		t.Helper()
		task, err := repo.Enqueue(h.ctx, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, DiagnosticCycle: uuid.NewString()}, cause, string(entry.Local))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20; i++ {
			next, er := pipeline.Process(h.ctx, task)
			if er != nil {
				t.Fatal(er)
			}
			task, er = repo.SaveTask(h.ctx, next)
			if er != nil {
				t.Fatal(er)
			}
			if task.State == "verifying_recovery" && task.Recovery != nil && (task.Recovery.Action.DescriptorID == "retry_not_dispatched" || task.Recovery.Action.DescriptorID == "resume_dependency" || task.Recovery.Action.DescriptorID == "replan_latest") {
				if er = h.engine.SyncEntry(h.ctx, entry.ID); er != nil {
					t.Fatal(er)
				}
			}
			if task.State == "verifying" {
				if er = h.engine.SyncEntry(h.ctx, entry.ID); er != nil {
					t.Fatal(er)
				}
			}
			if task.State == "completed" {
				return task
			}
			if task.State == "stopped" || task.State == "stale" {
				t.Fatalf("automatic task stopped: %+v", task)
			}
		}
		t.Fatal("autonomous pipeline did not finish")
		return task
	}
	entry := h.save("document.md", "alpha <mark>repaired</mark> gamma\n\nstable anchor 中文😀\n\ntail\n")
	repaired := drive(entry, "unsupported_content")
	if len(repaired.Rules) != 1 || h.cloud.doc(t, h.docToken) != "alpha repaired gamma\n\nstable anchor 中文😀\n\ntail\n" {
		t.Fatal("first format repair/learning missing")
	}
	// Restart both owners before reuse; neither the page nor a user approval
	// callback exists anywhere in this execution chain.
	h.restart()
	if err = repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = ai.OpenRepository(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	pipeline.Repository = repo
	before := calls.Load()
	entry = h.save("document.md", "alpha <mark>second</mark> gamma\n\nstable anchor 中文😀\n\ntail\n")
	if err = h.engine.SyncEntry(h.ctx, entry.ID); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before {
		t.Fatal("learned rule called model")
	}
	h.cloud.setDoc(h.docToken, `<p id="a">alpha REMOTE gamma</p><p id="anchor">stable anchor 中文😀</p><p id="b">tail</p>`)
	entry = h.save("document.md", "alpha LOCAL gamma\n\nstable anchor 中文😀\n\ntail\n")
	merged := drive(entry, "conflict")
	if !strings.Contains(h.cloud.doc(t, h.docToken), "LOCAL REMOTE") {
		t.Fatal("AI did not autonomously merge")
	}
	entry = h.save("document.md", "alpha LOCAL REMOTE gamma\n\nstable anchor 中文😀\n\ntail\n\nsubsequent user edit\n")
	capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: entry.MountID, EntryID: entry.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.engine.UndoAIPlan(h.ctx, model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: merged.Receipt.RequestID, Expected: capture.Expected}); err != nil {
		t.Fatal(err)
	}
	if err = h.engine.SyncEntry(h.ctx, entry.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.cloud.doc(t, h.docToken), "subsequent user edit") {
		t.Fatal("undo lost subsequent edit")
	}
	entry = h.save("document.md", h.read("document.md")+"\nrecovery pending\n")
	jobs, _ := h.store.Pending(h.ctx)
	if len(jobs) != 1 {
		t.Fatal(jobs)
	}
	if err = h.store.RecordJobOnlineFailure(h.ctx, jobs[0].ID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "protocol_error", Outcome: "not_dispatched", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	recovered := drive(entry, "protocol_error")
	recoveredOriginal, err := h.store.Journal(h.ctx, jobs[0].ID)
	if err != nil || recoveredOriginal.Job.State != model.StatusSynced {
		t.Fatal("task completed before original recovery F3", recoveredOriginal.Job.State, err)
	}
	if recovered.CompletedRecovery == nil || recovered.CompletedRecovery.VerificationHash == "" {
		t.Fatal("recovery not independently verified")
	}
}

func syntheticAIClient(t *testing.T, calls *atomic.Int32) *ai.Client {
	t.Helper()
	return syntheticAIClientWithFormat(t, calls, strings.NewReplacer("<mark>", "", "</mark>", "").Replace)
}

func syntheticAIClientWithFormat(t *testing.T, calls *atomic.Int32, format func(string) string) *ai.Client {
	t.Helper()
	return syntheticAIClientWithCredential(t, calls, format, aiTestSecrets{}, "ai/test")
}

func syntheticAIClientWithCredential(t *testing.T, calls *atomic.Int32, format func(string) string, secrets ai.SecretProvider, ref string) *ai.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer sk-synthetic-only" {
			t.Error("wrong Responses transport")
		}
		var payload struct {
			Store bool `json:"store"`
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload.Input) != 1 || len(payload.Input[0].Content) != 1 {
			t.Error("invalid payload")
			w.WriteHeader(400)
			return
		}
		var request struct {
			Kind      string `json:"task_kind"`
			Objective string `json:"objective"`
			Capture   struct {
				Expected model.AIExpected `json:"expected"`
				Sources  []struct {
					Ref, SHA256, Body string
					ByteLength        int `json:"byte_length"`
				} `json:"sources"`
			} `json:"capture"`
		}
		if json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &request) != nil {
			t.Error("invalid readable model input")
			w.WriteHeader(400)
			return
		}
		out := model.AIResponse{SchemaVersion: "1", Kind: request.Kind, Assessment: "repairable", Summary: "synthetic verified plan", Evidence: []model.AISourceRange{}, Patches: []model.AIPatch{}, Decisions: []model.AIDecision{}, Actions: []model.AIRecoveryAction{}, MissingEvidence: []string{}}
		switch request.Kind {
		case "convert", "merge":
			var local, remote string
			var localHash string
			for _, source := range request.Capture.Sources {
				if source.Ref == "local" {
					local = source.Body
					localHash = source.SHA256
				}
				if source.Ref == "remote" {
					remote = source.Body
				}
			}
			replacement := format(local)
			if request.Kind == "merge" {
				replacement = strings.ReplaceAll(local, "alpha LOCAL gamma", "alpha LOCAL REMOTE gamma")
			}
			out.Patches = []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local)}, BeforeSHA256: localHash, Replacement: replacement}}
			out.Decisions = []model.AIDecision{{HunkID: "changed-paragraph", Choice: "combined", Reason: "preserve source intent", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local)}, {SourceRef: "remote", End: len(remote)}}, Discarded: []model.AISourceRange{}}}
		case "recover":
			out.Actions = []model.AIRecoveryAction{{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: request.Capture.Expected.Target.EntryID}, ExpectedEffect: "fresh verified snapshot"}}
		}
		raw, _ := json.Marshal(out)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(raw)}}}}})
	}))
	t.Cleanup(server.Close)
	client, err := ai.NewClient(ai.ClientOptions{Endpoint: server.URL, Model: "synthetic-stateful", SecretRef: ref, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (p aiEnginePort) AIRecoveryProgress(ctx context.Context, in model.AIExpected) (model.AIRecoveryProgress, error) {
	return p.h.engine.AIRecoveryProgress(ctx, in)
}
