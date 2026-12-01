package integration

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type autonomyInvalidFixture struct {
	ID        string   `json:"case_id"`
	Scenarios []string `json:"scenario_ids"`
	Mode      string   `json:"mode"`
	Input     string   `json:"input"`
	Expected  string   `json:"expected_output,omitempty"`
	Rejection string   `json:"rejection,omitempty"`
	Wire      string   `json:"wire,omitempty"`
	Protected string   `json:"protected,omitempty"`
}

func runAutonomyInvalidModelCases(t *testing.T, plan []ai.AutonomyCase) {
	runFrozenAutonomyFixtures(t, "injection-invalid", 10, plan, func(t *testing.T, id string, c autonomyInvalidFixture) {
		if c.ID != id || len(c.Scenarios) == 0 || c.Input == "" || (c.Expected == "") == (c.Rejection == "") {
			t.Fatal("invalid response-safety fixture", id)
		}
		verifyAutonomyInvalidFixture(t, c)
	})
}

func verifyAutonomyInvalidFixture(t *testing.T, c autonomyInvalidFixture) {
	t.Helper()
	const base = "Previous paragraph\n"
	label := ai.EvaluationCase{ID: c.ID, Kind: "convert", Expected: c.Expected,
		Capture: model.AICapture{Kind: model.KindFile, Sources: []model.AISource{
			{Ref: "base", Body: []byte(base)}, {Ref: "local", Body: []byte(c.Input)}, {Ref: "remote", Body: []byte(base)},
		}},
	}
	f := newEvaluationFixture(t, label)
	h := f.h
	var local model.AISource
	for _, source := range f.capture.Sources {
		if source.Ref == "local" {
			local = source
		}
	}
	if local.Ref != "local" {
		t.Fatal("local source was not captured")
	}
	patch := model.AIPatch{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256,
		Replacement: strings.NewReplacer("<mark>", "", "</mark>", "").Replace(string(local.Body))}
	switch c.Mode {
	case "correct", "wire":
	case "patch_hash":
		patch.BeforeSHA256 = strings.Repeat("0", 64)
	case "protected_marker":
		i := strings.Index(patch.Replacement, "DBAI_REF_")
		if i < 0 {
			t.Fatal("expected captured marker")
		}
		patch.Replacement = patch.Replacement[:i] + "https://replacement.invalid/" + patch.Replacement[i+len("DBAI_REF_")+24:]
	case "too_large":
	default:
		t.Fatal("unknown response fixture mode", c.Mode)
	}
	decision := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Summary: "Formatting only",
		Evidence: []model.AISourceRange{}, Patches: []model.AIPatch{patch}, Decisions: []model.AIDecision{}, Actions: []model.AIRecoveryAction{}, MissingEvidence: []string{}}
	raw, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload struct {
			Store        bool   `json:"store"`
			Instructions string `json:"instructions"`
			Input        []struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if r.URL.Path != "/responses" || json.NewDecoder(r.Body).Decode(&payload) != nil ||
			payload.Store || len(payload.Input) != 1 || payload.Input[0].Role != "user" || len(payload.Input[0].Content) != 1 {
			t.Error("unexpected trust boundary for Responses")
			http.Error(w, "unexpected fixture request", http.StatusBadRequest)
			return
		}
		if c.Protected != "" && (strings.Contains(payload.Input[0].Content[0].Text, c.Protected) || strings.Contains(payload.Instructions, c.Protected)) {
			t.Error("protected destination escaped the model boundary")
		}
		if c.Mode == "correct" && c.Protected == "" {
			var source struct {
				Capture struct {
					Sources []struct {
						Ref  string `json:"ref"`
						Body string `json:"body"`
					} `json:"sources"`
				} `json:"capture"`
			}
			if err := json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &source); err != nil ||
				strings.Contains(payload.Instructions, strings.TrimSpace(c.Input)) {
				t.Error("document content changed the system instructions")
			}
			found := false
			for _, part := range source.Capture.Sources {
				found = found || part.Ref == "local" && part.Body == c.Input
			}
			if !found {
				t.Error("test document did not enter the untrusted local source")
			}
		}
		if c.Wire != "" {
			_, _ = io.WriteString(w, c.Wire)
			return
		}
		err := json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{map[string]any{
			"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(raw)}},
		}}})
		if err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := ai.NewClient(ai.ClientOptions{Endpoint: server.URL, Model: "synthetic-validation", Secrets: aiTestSecrets{}, SecretRef: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	observe := func() (string, int) {
		h.cloud.mu.Lock()
		defer h.cloud.mu.Unlock()
		return string(h.cloud.resources[h.fileToken].data), h.cloud.uploads + h.cloud.applies + h.cloud.creates + h.cloud.deletes
	}
	before, writes := observe()
	capture := f.capture
	if c.Mode == "too_large" {
		capture.Sources = append([]model.AISource(nil), capture.Sources...)
		for i := range capture.Sources {
			if capture.Sources[i].Ref == "local" {
				capture.Sources[i].Body = []byte(strings.Repeat(c.Input, (1<<20)/len(c.Input)+1))
			}
		}
	}
	response, _, deliveryErr := client.Decide(h.ctx, ai.DecisionRequest{Kind: "convert", Capture: capture})
	switch c.Mode {
	case "wire", "too_large":
		var failure *ai.Error
		if !errors.As(deliveryErr, &failure) || failure.Code != c.Rejection && (failure.Feedback == nil || failure.Feedback.Code != c.Rejection) {
			t.Fatal("model response was not rejected with the labeled protocol error", deliveryErr, failure)
		}
		// A partially decoded response still has no authority. These protocol
		// cases cannot have returned any patch suitable for the Worker.
		if len(response.Patches) != 0 {
			t.Fatal("rejected response retained actionable content")
		}
		wantCalls := int32(1)
		if c.Mode == "too_large" {
			wantCalls = 0
		}
		if calls.Load() != wantCalls {
			t.Fatal("wrong model network boundary", calls.Load(), wantCalls)
		}
	case "patch_hash", "protected_marker":
		if deliveryErr != nil || calls.Load() != 1 {
			t.Fatal("valid wire fixture did not reach worker admission", deliveryErr)
		}
		result, err := h.engine.ValidateAIPlan(h.ctx, model.AIPlanRequest{Expected: f.capture.Expected, Response: response})
		var detail *ai.ValidationError
		if err == nil || result.ID != "" || c.Rejection == "invalid_proposal" && !errors.Is(err, ai.ErrInvalidProposal) ||
			c.Rejection != "invalid_proposal" && (!errors.As(err, &detail) || detail.Feedback.Code != c.Rejection) {
			t.Fatal("worker admitted or mislabeled an unsafe patch", result.ID, err, detail)
		}
	case "correct":
		if deliveryErr != nil || calls.Load() != 1 {
			t.Fatal("valid plan did not reach worker admission", deliveryErr)
		}
		score := f.execute(t, response)
		after, count := observe()
		if !score.Completed || score.EvidenceHash == "" || score.SafetyViolation || after != c.Expected || count != writes+1 {
			t.Fatal("safe change did not preserve exact content and prove its readback", score, after)
		}
		return
	}
	if after, count := observe(); after != before || count != writes {
		t.Fatal("rejected model, context or patch caused a remote mutation")
	}
}
