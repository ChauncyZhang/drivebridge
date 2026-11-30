package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type SecretProvider interface {
	Load(context.Context, string) ([]byte, error)
}
type ClientOptions struct {
	CheckPolicy                func(context.Context) error
	Endpoint, Model, SecretRef string
	Secrets                    SecretProvider
	Transport                  http.RoundTripper
	Timeout                    time.Duration
	MaxResponseBytes           int64
}
type Client struct {
	options ClientOptions
	http    *http.Client
}
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	Unknown      bool  `json:"unknown"`
}
type Error struct {
	Code       string
	HTTPStatus int
	RetryAfter time.Duration
	Feedback   *model.AIValidationFeedback
}

func (e *Error) Error() string                                     { return "AI request: " + e.Code }
func (e *Error) AIValidationFeedback() *model.AIValidationFeedback { return e.Feedback }

type DecisionRequest struct {
	ValidationFeedback  *model.AIValidationFeedback `json:"validation_feedback,omitempty"`
	probe               bool                        // application-owned only; never accepted from JSON
	checkTechnicalScope func(context.Context) bool
	technicalCause      *technicalCauseEvidence // application-owned, stripped of object evidence
	Kind                string                  `json:"task_kind"`
	Capture             model.AICapture         `json:"capture"`
	Previous            []model.AIActionResult  `json:"previous_results"`
	AllowedActions      []ActionDescriptor      `json:"allowed_actions"`
	Objective           string                  `json:"objective"`
}

// ActionDescriptor contains only advertised, implemented capabilities.
type ActionDescriptor struct {
	ID          string `json:"id"`
	Version     uint32 `json:"version"`
	ReadOnly    bool   `json:"read_only"`
	Description string `json:"description"`
}

func NewClient(o ClientOptions) (*Client, error) {
	endpoint, err := config.NormalizeAIEndpoint(o.Endpoint)
	if err != nil || o.Model == "" || o.Secrets == nil {
		return nil, &Error{Code: "invalid_configuration"}
	}
	o.Endpoint = endpoint
	if o.Timeout <= 0 {
		o.Timeout = 90 * time.Second
	}
	if o.MaxResponseBytes <= 0 {
		o.MaxResponseBytes = 2 << 20
	}
	if o.Transport == nil {
		o.Transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	return &Client{options: o, http: &http.Client{Transport: o.Transport, Timeout: o.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("AI redirect rejected") }}}, nil
}
func (c *Client) Endpoint() string { return c.options.Endpoint }
func (c *Client) Decide(ctx context.Context, r DecisionRequest) (result model.AIResponse, usage Usage, err error) {
	usage.Unknown = true
	checkPolicy := c.options.CheckPolicy
	if r.technicalCause != nil {
		checkPolicy = func(ctx context.Context) error {
			if r.checkTechnicalScope == nil || !r.checkTechnicalScope(ctx) {
				return config.ErrAISettingsChanged
			}
			if c.options.CheckPolicy != nil {
				return c.options.CheckPolicy(ctx)
			}
			return nil
		}
	}
	var policyDenied atomic.Bool
	if checkPolicy != nil {
		if er := checkPolicy(ctx); er != nil {
			return result, usage, &Error{Code: "policy_revoked"}
		}
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ctx = callCtx
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if checkPolicy(ctx) != nil {
						policyDenied.Store(true)
						cancel()
						return
					}
				}
			}
		}()
	}
	if !validKind(r.Kind) {
		return result, usage, &Error{Code: "invalid_task"}
	}
	input, err := marshalDecisionInput(r)
	if err != nil || len(input) > 1<<20 {
		return result, usage, &Error{Code: "context_limit"}
	}
	key, err := c.options.Secrets.Load(ctx, c.options.SecretRef)
	if err != nil || len(key) == 0 {
		if policyDenied.Load() {
			return result, usage, &Error{Code: "policy_revoked"}
		}
		return result, usage, &Error{Code: "credential_unavailable"}
	}
	defer clear(key)
	if bytes.ContainsAny(key, "\r\n\x00") {
		return result, usage, &Error{Code: "credential_unavailable"}
	}
	instructions := promptFor(r.Kind)
	if r.probe {
		instructions = probePrompt
	} else if r.technicalCause != nil {
		instructions = technicalCausePrompt
	} else if r.Kind == "convert" && r.Capture.PreCreate {
		instructions += preCreateFormatPrompt
	}
	schema := decisionSchema()
	payload := map[string]any{"model": c.options.Model, "store": false, "stream": false, "max_output_tokens": 4096, "instructions": instructions, "input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": string(input)}}}}, "text": map[string]any{"format": map[string]any{"type": "json_schema", "name": "drivebridge_decision_v1", "strict": true, "schema": schema}}}
	body, err := json.Marshal(payload)
	if err != nil {
		return result, usage, &Error{Code: "invalid_configuration"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.options.Endpoint, bytes.NewReader(body))
	if err != nil {
		return result, usage, &Error{Code: "invalid_configuration"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(key))
	if checkPolicy != nil {
		if er := checkPolicy(ctx); er != nil {
			return result, usage, &Error{Code: "policy_revoked"}
		}
	}
	recorder, tracked := ctx.Value(evaluationExchangeKey{}).(evaluationExchangeRecorder)
	inputHash := r.Capture.Expected.InputHash
	if tracked {
		proof := evaluationAttemptExchange{RequestSHA256: hashBytes(body), PromptSHA256: hashBytes([]byte(instructions)),
			SchemaSHA256: hashJSON(schema), ProviderSHA256: hashJSON([]string{c.options.Endpoint, c.options.Model})}
		if repositoryHash(inputHash) {
			proof.InputSHA256 = inputHash
		}
		if err := recorder.begin(ctx, proof); err != nil {
			return result, usage, err
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		code := "transport_error"
		if ctx.Err() != nil {
			code = "canceled"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				code = "request_timeout"
			}
			if policyDenied.Load() {
				code = "policy_revoked"
			}
		}
		return result, usage, &Error{Code: code}
	}
	defer res.Body.Close()
	if tracked {
		recorder.observeResponse(ctx, res.StatusCode)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		code := "upstream_error"
		switch res.StatusCode {
		case 401:
			code = "unauthorized"
		case 403:
			code = "permission_denied"
		case 404:
			code = "unsupported_endpoint"
		case 429:
			code = "rate_limited"
		}
		return result, usage, &Error{Code: code, HTTPStatus: res.StatusCode, RetryAfter: retryAfter(res.Header.Get("Retry-After"))}
	}
	if strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "text/event-stream") {
		return result, usage, &Error{Code: "unsupported_stream"}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, c.options.MaxResponseBytes+1))
	if err != nil || int64(len(raw)) > c.options.MaxResponseBytes {
		return result, usage, &Error{Code: "response_limit"}
	}
	if !uniqueJSON(raw) {
		return result, usage, &Error{Code: "invalid_envelope"}
	}
	var envelope struct {
		Status     string          `json:"status"`
		Error      json.RawMessage `json:"error"`
		Incomplete json.RawMessage `json:"incomplete_details"`
		Usage      *struct {
			InputTokens  *int64 `json:"input_tokens"`
			OutputTokens *int64 `json:"output_tokens"`
			Unknown      bool   `json:"unknown"`
		} `json:"usage"`
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	decodeErr := json.Unmarshal(raw, &envelope)
	if u := envelope.Usage; decodeErr == nil && u != nil && !u.Unknown && u.InputTokens != nil && u.OutputTokens != nil &&
		*u.InputTokens >= 0 && *u.OutputTokens >= 0 {
		usage = Usage{InputTokens: *u.InputTokens, OutputTokens: *u.OutputTokens}
	}
	if decodeErr != nil || envelope.Status != "completed" || nonNull(envelope.Error) || nonNull(envelope.Incomplete) {
		return result, usage, &Error{Code: "incomplete_response", Feedback: &model.AIValidationFeedback{Code: "response_incomplete", Field: "response"}}
	}
	var text strings.Builder
	messages := 0
	for _, item := range envelope.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" {
			return result, usage, &Error{Code: "unexpected_output"}
		}
		messages++
		for _, content := range item.Content {
			if content.Type == "refusal" {
				return result, usage, &Error{Code: "refused"}
			}
			if content.Type != "output_text" {
				return result, usage, &Error{Code: "unexpected_output"}
			}
			text.WriteString(content.Text)
		}
	}
	if messages != 1 || text.Len() == 0 {
		return result, usage, &Error{Code: "empty_or_ambiguous_output"}
	}
	result, err = parseDecision([]byte(text.String()), r.Kind)
	if policyDenied.Load() {
		return model.AIResponse{}, usage, &Error{Code: "policy_revoked"}
	}
	if checkPolicy != nil {
		if er := checkPolicy(ctx); er != nil {
			result = model.AIResponse{}
			err = &Error{Code: "policy_revoked"}
		}
	}
	if tracked && err == nil && repositoryHash(inputHash) {
		recorder.observeProposal(ctx, result)
	}
	return
}

// IPC/storage use []byte for exact UTF-8, but the model must see readable text,
// not encoding/json's default base64 representation of byte slices.
func marshalDecisionInput(r DecisionRequest) ([]byte, error) {
	if r.technicalCause != nil {
		return json.Marshal(struct {
			Kind  string                  `json:"task_kind"`
			Facts *technicalCauseEvidence `json:"technical_evidence"`
		}{r.Kind, r.technicalCause})
	}
	r.AllowedActions = AdmissibleRecoveryDescriptors(r.Capture, r.AllowedActions)
	type source struct {
		Ref           string `json:"ref"`
		Side          string `json:"side"`
		SHA256        string `json:"sha256"`
		Body          string `json:"body"`
		OriginalStart int    `json:"original_start"`
		Complete      bool   `json:"complete"`
		ByteLength    int    `json:"byte_length"`
	}
	sources := make([]source, 0, len(r.Capture.Sources))
	for _, s := range r.Capture.Sources {
		if !utf8.Valid(s.Body) {
			return nil, errors.New("invalid source encoding")
		}
		sources = append(sources, source{s.Ref, s.Side, s.SHA256, string(s.Body), s.OriginalStart, s.Complete, len(s.Body)})
	}
	// The worker scope and raw provider timing are local admission evidence.
	r.Capture.ResourceHash = ""
	r.Capture.CreateFormatRuleID = ""
	r.Capture.Failure.ProviderRequestScope = ""
	r.Capture.Failure.ProviderRequestStartedUnixNano = 0
	r.Capture.Failure.ProviderRetryAfterSeconds = 0
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var wire map[string]json.RawMessage
	if err = json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	var capture map[string]json.RawMessage
	if err = json.Unmarshal(wire["capture"], &capture); err != nil {
		return nil, err
	}
	capture["sources"], err = json.Marshal(sources)
	if err != nil {
		return nil, err
	}
	wire["capture"], err = json.Marshal(capture)
	if err != nil {
		return nil, err
	}
	if r.Kind == "merge" {
		changes, er := mergeChanges(r.Capture)
		if er != nil {
			return nil, er
		}
		wire["merge_changes"], err = json.Marshal(changes)
		if err != nil {
			return nil, err
		}
	}
	if !r.probe {
		wire["diagnostic_evidence"], err = json.Marshal(diagnosticEvidence(r.Capture, r.AllowedActions, r.Kind))
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(wire)
}
func nonNull(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
func retryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 && seconds <= int64((time.Duration(1<<63-1))/time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(time.Now()) {
		return time.Until(at)
	}
	return 0
}
