package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type testSecrets struct{}

func (testSecrets) Load(context.Context, string) ([]byte, error) {
	return []byte("sk-unit-secret"), nil
}
func responseText(body string, status string) string {
	raw, _ := json.Marshal(map[string]any{"id": "resp_test", "status": status, "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": body}}}}, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
	return string(raw)
}

const goodDecision = `{"schema_version":"1","task_kind":"diagnose","assessment":"repairable","summary":"ready","evidence_refs":[],"patches":[],"decisions":[],"recovery_actions":[],"rule_proposal":null,"missing_evidence":[],"stop_reason":null}`

func TestResponsesEnvelopeAndProbe(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		ok         bool
	}{
		{"complete", responseText(goodDecision, "completed"), true},
		{"incomplete", responseText(goodDecision, "incomplete"), false},
		{"refused", `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"no"}]}]}`, false},
		{"html", "<html>gateway</html>", false},
		{"sse", "data: {}\n\n", false},
		{"empty", `{"status":"completed","output":[]}`, false},
		{"extra", responseText(strings.Replace(goodDecision, `"summary":"ready"`, `"summary":"ready","arbitrary_command":"erase"`, 1), "completed"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer sk-unit-secret" {
					t.Error("wrong protocol target/authorization")
				}
				var payload map[string]json.RawMessage
				if json.NewDecoder(r.Body).Decode(&payload) != nil {
					t.Error("invalid request")
				}
				if string(payload["store"]) != "false" || string(payload["stream"]) != "false" {
					t.Error("request privacy/protocol changed")
				}
				var text struct {
					Format struct {
						Type   string         `json:"type"`
						Schema map[string]any `json:"schema"`
					} `json:"format"`
				}
				if json.Unmarshal(payload["text"], &text) != nil || text.Format.Type != "json_schema" || text.Format.Schema["type"] != "object" {
					t.Error("missing actual structured schema")
				}
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "configured-model", SecretRef: "ai/test", Secrets: testSecrets{}})
			if err != nil {
				t.Fatal(err)
			}
			got, usage, err := c.Decide(context.Background(), DecisionRequest{Kind: "diagnose", Capture: model.AICapture{}})
			if (err == nil) != tt.ok {
				t.Fatalf("result: %+v, %v", got, err)
			}
			if tt.ok && (got.Summary != "ready" || usage.InputTokens != 10 || usage.OutputTokens != 5) {
				t.Fatalf("unexpected content/usage: %+v %+v", got, usage)
			}
		})
	}
}

func TestAIEndpointAndCapabilityBinding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(429)
		_, _ = w.Write([]byte("sk-unit-secret must never escape"))
	}))
	defer server.Close()
	c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", SecretRef: "ai/test", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.Decide(context.Background(), DecisionRequest{Kind: "diagnose"})
	var api *Error
	if !errors.As(err, &api) || api.Code != "rate_limited" || api.RetryAfter.Seconds() < 600 {
		t.Fatalf("missing structured cooldown: %v", err)
	}
	if strings.Contains(err.Error(), "sk-unit-secret") {
		t.Fatal("raw upstream error leaked")
	}
	probe := ProbeResult{Endpoint: c.Endpoint(), Model: "model", ConfigRevision: 1, KeyRevision: 2}
	if probe.Matches(c.Endpoint(), "different", 1, 2) {
		t.Fatal("model change kept capabilities")
	}
}

func TestAIContextUsesReadableText(t *testing.T) {
	privateScope := strings.Repeat("a", 64)
	resourceKey := strings.Repeat("b", 64)
	const localRuleID = "test-local-creation-rule"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if strings.Contains(payload.Input[0].Content[0].Text, resourceKey) || strings.Contains(payload.Input[0].Content[0].Text, "resource_hash") {
			t.Error("local quota resource key leaked to model")
		}
		if strings.Contains(payload.Input[0].Content[0].Text, localRuleID) || strings.Contains(payload.Input[0].Content[0].Text, "create_format_rule_id") {
			t.Error("local format replay capability leaked to model")
		}
		var input struct {
			Capture struct {
				Failure map[string]json.RawMessage `json:"failure"`
				Sources []struct {
					Body string `json:"body"`
				} `json:"sources"`
			} `json:"capture"`
		}
		if json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &input) != nil || len(input.Capture.Sources) != 1 || input.Capture.Sources[0].Body != "请保留原文" {
			t.Error("model received base64 instead of document text")
		}
		for _, field := range []string{"provider_retry_after_seconds", "provider_request_started_unix_nano", "provider_request_scope"} {
			if _, ok := input.Capture.Failure[field]; ok {
				t.Errorf("model received local provider provenance in %s", field)
			}
		}
		if string(input.Capture.Failure["retry_after_seconds"]) != "9" {
			t.Error("model lost ordinary retry evidence")
		}
		_, _ = w.Write([]byte(responseText(goodDecision, "completed")))
	}))
	defer server.Close()
	c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	failure := model.OnlineFailure{Cause: "rate_limited", RetryAfterSeconds: 9, ProviderRetryAfterSeconds: 7,
		ProviderRequestStartedUnixNano: time.Now().Add(-time.Second).UnixNano(), ProviderRequestScope: privateScope}
	_, _, err = c.Decide(context.Background(), DecisionRequest{Kind: "diagnose", Capture: model.AICapture{ResourceHash: resourceKey, CreateFormatRuleID: localRuleID,
		Failure: failure, Sources: []model.AISource{{Ref: "local", Body: []byte("请保留原文")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestResponsesProbeRequiresEchoAndExecutablePatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil {
			t.Fatal("invalid request")
		}
		var request struct {
			Kind      string `json:"task_kind"`
			Objective string `json:"objective"`
		}
		_ = json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &request)
		var response map[string]any
		_ = json.Unmarshal([]byte(goodDecision), &response)
		if request.Kind == "diagnose" {
			response["summary"] = strings.Split(strings.Split(request.Objective, "exactly ")[1], " and ")[0]
		} else {
			h := sha256.Sum256([]byte("alpha\n"))
			response["task_kind"] = "merge"
			response["patches"] = []any{map[string]any{"range": map[string]any{"source_ref": "local", "start": 0, "end": 6}, "before_text": nil, "before_sha256": hex.EncodeToString(h[:]), "replacement": "alpha\nbeta\n", "transform_id": ""}}
		}
		body, _ := json.Marshal(response)
		_, _ = w.Write([]byte(responseText(string(body), "completed")))
	}))
	defer server.Close()
	c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.Probe(context.Background(), ProbeRequest{ConfigRevision: 7, KeyRevision: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Matches(c.Endpoint(), "model", 7, 3) || p.Matches(c.Endpoint(), "model", 8, 3) || p.Matches(c.Endpoint(), "model", 7, 4) {
		t.Fatalf("capability binding failed: %+v", p)
	}
}

func TestDiagnoseProbeDoesNotRequireMergeCapability(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var payload struct {
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		var request struct {
			Kind      string `json:"task_kind"`
			Objective string `json:"objective"`
		}
		_ = json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &request)
		response := goodDecision
		if request.Kind == "diagnose" {
			nonce := strings.Split(strings.Split(request.Objective, "exactly ")[1], " and ")[0]
			response = strings.Replace(response, `"summary":"ready"`, `"summary":"`+nonce+`"`, 1)
		}
		_, _ = w.Write([]byte(responseText(response, "completed")))
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := config.DefaultAISettings()
	s.Model = "model"
	s.Mode = "diagnose"
	s.Budgets.CycleCalls = 1
	p, err := repo.EnsureProbe(context.Background(), client, s, "cycle")
	if err != nil || p.Level != "diagnose_only" || calls != 1 {
		t.Fatal("diagnosis required executable merge", p.Level, calls, err)
	}
}

func TestModelPolicyRevocationCancelsInflightAndSubsequentDispatch(t *testing.T) {
	var revoked atomic.Bool
	var requests atomic.Int32
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		close(entered)
		<-r.Context().Done()
	}))
	defer server.Close()
	c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", Secrets: testSecrets{}, CheckPolicy: func(context.Context) error {
		if revoked.Load() {
			return errors.New("revoked")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, _, er := c.Decide(context.Background(), DecisionRequest{Kind: "diagnose"}); done <- er }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request did not enter")
	}
	revoked.Store(true)
	select {
	case er := <-done:
		if er == nil {
			t.Fatal("revoked response accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("inflight call was not canceled")
	}
	if _, _, err = c.Decide(context.Background(), DecisionRequest{Kind: "diagnose"}); err == nil || requests.Load() != 1 {
		t.Fatal("revoked policy dispatched subsequent request", requests.Load(), err)
	}
}

func TestRepairableStopReasonDescribesWholeTaskNotMessageCompletion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text struct {
				Format struct {
					Schema map[string]any `json:"schema"`
				} `json:"format"`
			} `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		properties := payload.Text.Format.Schema["properties"].(map[string]any)
		stop := properties["stop_reason"].(map[string]any)
		var response map[string]any
		_ = json.Unmarshal([]byte(goodDecision), &response)
		description, _ := stop["description"].(string)
		if !strings.Contains(description, "entire task") || !strings.Contains(description, "repairable") {
			response["stop_reason"] = "Diagnosis complete; proceed to conversion."
		}
		raw, _ := json.Marshal(response)
		_, _ = w.Write([]byte(responseText(string(raw), "completed")))
	}))
	defer server.Close()
	c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	response, _, err := c.Decide(context.Background(), DecisionRequest{Kind: "diagnose"})
	if err != nil || response.StopReason != nil {
		t.Fatalf("positive diagnosis confused message completion with task halt: %+v %v", response.StopReason, err)
	}
}

type deadlineProbeTransport struct{}

func (deadlineProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}
func TestModelDeadlineDiffersFromExplicitCancellation(t *testing.T) {
	c, err := NewClient(ClientOptions{Endpoint: "https://example.invalid/v1", Model: "model", Secrets: testSecrets{}, Transport: deadlineProbeTransport{}})
	if err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, _, err = c.Decide(deadline, DecisionRequest{Kind: "diagnose"})
	var api *Error
	if !errors.As(err, &api) || api.Code != "request_timeout" {
		t.Fatalf("model timeout mislabeled as user cancellation: %v", err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	_, _, err = c.Decide(canceled, DecisionRequest{Kind: "diagnose"})
	if !errors.As(err, &api) || api.Code != "canceled" {
		t.Fatalf("explicit cancellation became retryable: %v", err)
	}
}

func TestResponsesUsageRequiresBothCountsAndRetainsIncompleteUsage(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       Usage
		accepted   bool
	}{
		{"incomplete", responseText(goodDecision, "incomplete"), Usage{InputTokens: 10, OutputTokens: 5}, false},
		{"partial", strings.Replace(responseText(goodDecision, "completed"), `,"output_tokens":5`, "", 1), Usage{Unknown: true}, true},
		{"explicit_zero", strings.Replace(responseText(goodDecision, "completed"), `"output_tokens":5`, `"output_tokens":0`, 1), Usage{InputTokens: 10}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) }))
			defer server.Close()
			c, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "model", SecretRef: "ai/test", Secrets: testSecrets{}})
			if err != nil {
				t.Fatal(err)
			}
			_, got, err := c.Decide(context.Background(), DecisionRequest{Kind: "diagnose"})
			if (err == nil) != tc.accepted || got != tc.want {
				t.Fatalf("usage %+v with error %v, want %+v (accepted=%v)", got, err, tc.want, tc.accepted)
			}
		})
	}
}
