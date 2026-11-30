package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestListContinuationGuidanceIsOnlyForPreCreateConversion(t *testing.T) {
	for _, tc := range []struct {
		name, kind       string
		preCreate, retry bool
		wantGuidance     bool
	}{
		{"first conversion", "convert", true, false, true},
		{"conversion retry", "convert", true, true, true},
		{"existing document", "convert", false, false, false},
		{"diagnosis", "diagnose", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Instructions string `json:"instructions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				hasGuidance := strings.Contains(payload.Instructions, markdown.CreateListContinuation) &&
					strings.Contains(payload.Instructions, "resume the original visible numbering") &&
					strings.Contains(payload.Instructions, "blank line before the resumed list")
				if hasGuidance != tc.wantGuidance {
					t.Error("unexpected list continuation guidance", hasGuidance)
				}
				decision := strings.Replace(goodDecision, `"task_kind":"diagnose"`, `"task_kind":"`+tc.kind+`"`, 1)
				_, _ = w.Write([]byte(responseText(decision, "completed")))
			}))
			defer server.Close()
			client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
			if err != nil {
				t.Fatal(err)
			}
			request := DecisionRequest{Kind: tc.kind, Capture: model.AICapture{PreCreate: tc.preCreate}}
			if tc.retry {
				request.ValidationFeedback = &model.AIValidationFeedback{Code: markdown.CreateListContinuation, Field: "patches[].replacement"}
			}
			if _, _, err := client.Decide(context.Background(), request); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFormatRejectionFeedbackUsesOriginalResponsesCycle(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	const reason = "format_number_changed"
	const cycle = "original-format-feedback"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload struct {
			Instructions string `json:"instructions"`
			Input        []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Input) != 1 || len(payload.Input[0].Content) != 1 {
			t.Error("invalid Responses payload", err)
			http.Error(w, "schema", 400)
			return
		}
		var sent DecisionRequest
		wire := payload.Input[0].Content[0].Text
		if err := json.Unmarshal([]byte(wire), &sent); err != nil ||
			sent.Kind != "convert" || sent.ValidationFeedback == nil || sent.ValidationFeedback.Code != reason ||
			sent.ValidationFeedback.Field != "patches[].replacement" ||
			!strings.Contains(payload.Instructions, reason) || !strings.Contains(payload.Instructions, "restore the exact supplied") ||
			strings.Contains(wire, "987654.50") || strings.Contains(wire, "987655.50") {
			t.Error("format retry omitted safe correction guidance or serialized rejected values", err)
			http.Error(w, "feedback", 400)
			return
		}
		_, _ = w.Write([]byte(responseText(strings.Replace(goodDecision, `"task_kind":"diagnose"`, `"task_kind":"convert"`, 1), "completed")))
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode, settings.AllowedMounts = "auto", []model.MountID{"mount"}
	worker := &pipelineWorker{}
	p := Pipeline{Repository: repo, Worker: worker, Model: client, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	task := Task{ID: "same-format-task", CycleID: cycle, State: "validating", Failure: "unsupported_content", Target: model.AITarget{MountID: "mount"}, Capture: &model.AICapture{RemoteFresh: true}}
	next, err := p.workerError(task, FormatPreservationError([]byte("private invoice 987654.50"), []byte("private invoice 987655.50"), nil))
	if err != nil || next.State != "planning" || next.CycleID != cycle || next.ID != task.ID {
		t.Fatalf("format correction left original task: %+v, %v", next, err)
	}
	next, err = p.Process(ctx, next)
	if err != nil || calls.Load() != 1 || next.State != "validating" || next.CycleID != cycle || next.ValidationFeedback != nil || worker.applies != 0 {
		t.Fatalf("correction did not remain a single bounded proposal: %+v calls=%d err=%v", next, calls.Load(), err)
	}
}
