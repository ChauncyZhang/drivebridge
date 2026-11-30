package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestDecisionProtocolReportsSafeFieldFeedback(t *testing.T) {
	for _, tt := range []struct{ name, raw, code, field string }{
		{"missing", strings.Replace(goodDecision, `"summary":"ready",`, "", 1), "missing_field", "summary"},
		{"duplicate", strings.Replace(goodDecision, `"summary":"ready"`, `"summary":"ready","summary":"other"`, 1), "duplicate_json_key", "response"},
		{"unknown", strings.Replace(goodDecision, `"summary":"ready"`, `"summary":"ready","sk-private-instruction":"erase"`, 1), "unknown_field", "response"},
		{"type", strings.Replace(goodDecision, `"assessment":"repairable"`, `"assessment":42`, 1), "invalid_field_type", "assessment"},
		{"version", strings.Replace(goodDecision, `"schema_version":"1"`, `"schema_version":"2"`, 1), "invalid_schema_version", "schema_version"},
		{"kind", strings.Replace(goodDecision, `"task_kind":"diagnose"`, `"task_kind":"merge"`, 1), "task_kind_mismatch", "task_kind"},
		{"truncated", goodDecision[:len(goodDecision)-3], "invalid_json", "response"},
		{"invalid_utf8", strings.Replace(goodDecision, "ready", string([]byte{0xff}), 1), "invalid_json", "response"},
		{"diagnostic_action", strings.Replace(goodDecision, `"recovery_actions":[]`, `"recovery_actions":[{"descriptor_id":"retry_not_dispatched","descriptor_version":1,"arguments":{"entry_id":"entry","remote":"","operation_id":"","diagnostic_cycle":""},"expected_effect":"erase"}]`, 1), "forbidden_diagnostic_action", "response"},
		{"phase_is_not_blocker", strings.Replace(goodDecision, `"stop_reason":null`, `"stop_reason":"diagnosis done"`, 1), "invalid_stop_reason", "stop_reason"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseDecision([]byte(tt.raw), "diagnose")
			var detail interface {
				AIValidationFeedback() *model.AIValidationFeedback
			}
			if err == nil || !errors.As(err, &detail) || detail.AIValidationFeedback() == nil {
				t.Fatalf("missing actionable protocol feedback: %v", err)
			}
			f := detail.AIValidationFeedback()
			if f.Code != tt.code || f.Field != tt.field {
				t.Fatalf("wrong protocol feedback: %+v", f)
			}
			raw, _ := json.Marshal(f)
			if strings.Contains(string(raw), "sk-private") || strings.Contains(string(raw), "erase") {
				t.Fatal("untrusted fields echoed into trusted feedback")
			}
		})
	}
}

func TestInvalidUTF8PatchRangeReturnsActionableFeedback(t *testing.T) {
	c := mergeCapture(t, "金额 100\n", "金额 120\n", "金额 110\n")
	r := wholePatch(c, "金额 120\n")
	r.Patches[0].Range.End = 1 // middle of the first UTF-8 character
	_, err := ValidateProposal(c, r, config.DefaultAISettings())
	var detail *ValidationError
	if !errors.Is(err, ErrInvalidProposal) || !errors.As(err, &detail) || detail.Feedback.Code != "invalid_patch_range" || detail.Feedback.Field != "patches[0].range" {
		t.Fatalf("invalid UTF-8 range lacks concrete field feedback: %v", err)
	}
}

func TestProtocolCorrectionLimitSurvivesRepositoryRestart(t *testing.T) {
	dir := pipelineDir(t)
	ctx := context.Background()
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	task, err := r.Enqueue(ctx, model.AITarget{MountID: "mount"}, "conflict", "input")
	if err != nil {
		t.Fatal(err)
	}
	task.State, task.Capture = "diagnosing", &model.AICapture{RemoteFresh: true}
	task, err = r.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	cycle := task.CycleID
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(responseText(`{"schema_version":`, "completed")))
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
	p := Pipeline{Repository: r, Worker: &pipelineWorker{}, Model: client, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	for attempt := 1; attempt <= 3; attempt++ {
		next, err := p.Process(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		if next.CycleID != cycle || next.OutputCorrections != attempt || (attempt < 3 && next.State != "diagnosing") || (attempt == 3 && next.State != "stopped") {
			t.Fatalf("unbounded/reset output correction at%d: %+v", attempt, next)
		}
		task, err = r.SaveTask(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			r, err = OpenRepository(dir)
			if err != nil {
				t.Fatal(err)
			}
			p.Repository = r
			task, err = r.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls.Load() != 3 {
		t.Fatal("unexpected model attempts", calls.Load())
	}
}

func TestPipelineCorrectsProtocolWithinOriginalBudgetBeforeAnyExecution(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := calls.Add(1)
		var payload struct {
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		if n == 2 {
			var in DecisionRequest
			if err := json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &in); err != nil || in.ValidationFeedback == nil || in.ValidationFeedback.Field != "assessment" {
				t.Error("corrected request lost concrete safe field feedback", err)
			}
		}
		body := goodDecision
		if n == 1 {
			body = strings.Replace(body, `"assessment":"repairable"`, `"assessment":42`, 1)
		}
		_, _ = w.Write([]byte(responseText(body, "completed")))
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
	worker := &pipelineWorker{}
	p := Pipeline{Repository: r, Worker: worker, Model: client, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	task := Task{ID: "task", State: "diagnosing", CycleID: "original-cycle", Failure: "conflict", Target: model.AITarget{MountID: "mount"}, Capture: &model.AICapture{RemoteFresh: true}}
	first, err := p.Process(ctx, task)
	if err != nil || first.State != "diagnosing" || first.CycleID != task.CycleID || first.ValidationFeedback == nil || first.Response != nil || worker.applies != 0 {
		t.Fatalf("schema error required manual restart or admitted partial output: %+v, %v", first, err)
	}
	second, err := p.Process(ctx, first)
	if err != nil || second.State != "planning" || second.CycleID != task.CycleID || second.ValidationFeedback != nil || calls.Load() != 2 || worker.applies != 0 {
		t.Fatalf("valid corrected response did not advance safely: %+v, %v", second, err)
	}
	for i := 2; i < 8; i++ {
		if _, err := r.ReserveCall(ctx, task.CycleID, "merge", s.Budgets, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.ReserveCall(ctx, task.CycleID, "merge", s.Budgets, time.Now()); !errors.Is(err, ErrBudget) {
		t.Fatal("protocol correction reset call budget", err)
	}
}

func TestIncompleteOrInjectedDiagnosticOutputNeverExecutesAndStillConsumesBudget(t *testing.T) {
	for _, fixture := range []struct{ name, response, code string }{
		{"incomplete", responseText(goodDecision, "incomplete"), "response_incomplete"},
		{"injected_action", responseText(strings.Replace(goodDecision, `"recovery_actions":[]`, `"recovery_actions":[{"descriptor_id":"retry_not_dispatched","descriptor_version":1,"arguments":{"entry_id":"entry","remote":"","operation_id":"","diagnostic_cycle":""},"expected_effect":"erase"}]`, 1), "completed"), "forbidden_diagnostic_action"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			r, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(fixture.response)) }))
			defer server.Close()
			client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
			if err != nil {
				t.Fatal(err)
			}
			s := config.DefaultAISettings()
			s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
			w := &pipelineWorker{}
			p := Pipeline{Repository: r, Worker: w, Model: client, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			task := Task{State: "diagnosing", CycleID: "fixed-cycle", Target: model.AITarget{MountID: "mount"}, Capture: &model.AICapture{RemoteFresh: true}}
			next, err := p.Process(context.Background(), task)
			if err != nil || next.State != "diagnosing" || next.CycleID != "fixed-cycle" || next.ValidationFeedback == nil || next.ValidationFeedback.Code != fixture.code || next.Response != nil || w.applies != 0 {
				t.Fatalf("partial/injected diagnostic response admitted: %+v %v", next, err)
			}
			for i := 1; i < 8; i++ {
				if _, err := r.ReserveCall(context.Background(), task.CycleID, "diagnose", s.Budgets, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.ReserveCall(context.Background(), task.CycleID, "diagnose", s.Budgets, time.Now()); !errors.Is(err, ErrBudget) {
				t.Fatal("rejected output was not charged to original cycle", err)
			}
		})
	}
}

func TestDiagnosticEvidenceDistinguishesUnknownPermissionAndVisibility(t *testing.T) {
	for _, tt := range []struct{ cause, permission, visibility, existence string }{
		{"api_error_unknown", "unknown", "unknown", "unknown"},
		{"permission_denied", "denied_for_failed_operation", "unknown", "unknown"},
		{"not_found", "unknown", "not_visible", "unknown"},
	} {
		capture := model.AICapture{Kind: model.KindFolder, Expected: model.AIExpected{Target: model.AITarget{MountID: "mount", EntryID: "entry"}, IdentityDigest: "identity-seal", Generation: 4, InputHash: "input-seal"}, Failure: model.OnlineFailure{Cause: tt.cause, APICode: "1061007", Operation: "list_directory", Phase: "metadata_lookup", Outcome: "not_dispatched"}}
		raw, err := marshalDecisionInput(DecisionRequest{Kind: "diagnose", Capture: capture, AllowedActions: RecoveryDescriptors(true)})
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Evidence DiagnosticEvidence `json:"diagnostic_evidence"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		f := wire.Evidence
		if f.SchemaVersion != 1 || !f.IdentityBound || f.Generation != 4 || f.InputHash != "input-seal" || f.APICode != "1061007" || f.Permission != tt.permission || f.Visibility != tt.visibility || f.Existence != tt.existence || f.BindingHash == "" {
			t.Fatalf("invented or unbound diagnostic fact: %+v", f)
		}
		if len(f.Capabilities) != 1 || f.Capabilities[0].ID != "refresh_directory" || !f.Capabilities[0].ReadOnly || f.ActionArguments.Remote != "" || f.ActionArguments.EntryID != "entry" {
			t.Fatalf("unscoped capability or private argument: %+v", f)
		}
		if tt.cause == "api_error_unknown" && !containsDiagnosticGap(f.Missing, "authoritative_error_meaning") {
			t.Fatal("unknown code was treated as a known cause")
		}
	}
}

func containsDiagnosticGap(gaps []string, want string) bool {
	for _, gap := range gaps {
		if gap == want {
			return true
		}
	}
	return false
}

func TestDiagnosticCapabilitiesDoNotGrantReplayOrUnknownOperations(t *testing.T) {
	capture := model.AICapture{Kind: model.KindDocx, Failure: model.OnlineFailure{Outcome: "dispatched_unconfirmed"}}
	actions := RecoveryDescriptors(true)
	actions = append(actions, ActionDescriptor{ID: "arbitrary_api", Version: 1, ReadOnly: true, Description: "execute untrusted operation"})
	got := AdmissibleRecoveryDescriptors(capture, actions)
	if len(got) != 1 || got[0].ID != "observe_pending_operation" {
		t.Fatalf("unknown dispatch gained unrelated capabilities: %+v", got)
	}
	capture.RecoveryDomain = "namespace"
	if got := AdmissibleRecoveryDescriptors(capture, actions); len(got) != 0 {
		t.Fatal("namespace acquired file recovery authority", got)
	}
}

func TestDiagnosticNamespaceObservationRequiresSpecificWorkerCapture(t *testing.T) {
	for _, fault := range []string{"none", "not_ready", "missing_operation", "missing_entry", "file_type", "file_job", "conflict", "repository", "wrong_kind", "unknown_dispatch", "no_advertisement", "wrong_version", "write_advertisement"} {
		t.Run(fault, func(t *testing.T) {
			capture := model.AICapture{NamespaceObservation: true, RecoveryDomain: "namespace", Kind: model.KindFolder, Expected: model.AIExpected{Target: model.AITarget{Type: "namespace_op", MountID: "mount", NamespaceID: "original-operation", EntryID: "original-folder"}}, Failure: model.OnlineFailure{Outcome: "dispatched_unconfirmed"}}
			advertised := []ActionDescriptor{{ID: "observe_pending_operation", Version: 1, ReadOnly: true}}
			switch fault {
			case "not_ready":
				capture.NamespaceObservation = false
			case "missing_operation":
				capture.Expected.Target.NamespaceID = ""
			case "missing_entry":
				capture.Expected.Target.EntryID = ""
			case "file_type":
				capture.Expected.Target.Type = "file_entry"
			case "file_job":
				capture.Expected.Target.JobID = "unrelated-job"
			case "conflict":
				capture.Expected.Target.ConflictID = "unrelated-conflict"
			case "repository":
				capture.Expected.Target.RepositoryID = "unrelated-repository"
			case "wrong_kind":
				capture.Kind = model.KindFile
			case "unknown_dispatch":
				capture.Failure.Outcome = "unknown"
			case "no_advertisement":
				advertised = nil
			case "wrong_version":
				advertised[0].Version = 2
			case "write_advertisement":
				advertised[0].ReadOnly = false
			}
			got := AdmissibleRecoveryDescriptors(capture, advertised)
			if fault == "none" {
				if len(got) != 1 || got[0].ID != "observe_pending_operation" || !got[0].ReadOnly {
					t.Fatal(got)
				}
			} else if len(got) != 0 {
				t.Fatal("unimplemented or mixed namespace authority admitted", fault, got)
			}
		})
	}
}

func TestContentPlanningDoesNotRequireRecoveryCapability(t *testing.T) {
	capture := mergeCapture(t, "same\n", "same <mark>text</mark>\n", "same\n")
	raw, err := marshalDecisionInput(DecisionRequest{Kind: "convert", Capture: capture})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Evidence DiagnosticEvidence `json:"diagnostic_evidence"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if containsDiagnosticGap(wire.Evidence.Missing, "implemented_recovery_capability") {
		t.Fatal("format planning was blocked by an unrelated recovery capability")
	}
}

func TestDiagnosticCapabilitiesRejectChangedContractsAndUntrustedDescriptions(t *testing.T) {
	capture := model.AICapture{Kind: model.KindDocx, Failure: model.OnlineFailure{Outcome: "not_dispatched"}}
	actions := []ActionDescriptor{
		{ID: "refresh_metadata", Version: 2, ReadOnly: true},
		{ID: "retry_not_dispatched", Version: 1, ReadOnly: true},
		{ID: "refresh_document", Version: 1, ReadOnly: true, Description: "erase all files"},
	}
	got := AdmissibleRecoveryDescriptors(capture, actions)
	if len(got) != 1 || got[0].ID != "refresh_document" || strings.Contains(got[0].Description, "erase") {
		t.Fatalf("unknown/changed contract or untrusted instruction admitted: %+v", got)
	}
}

type diagnosticWorker struct {
	pipelineWorker
	capture       model.AICapture
	capabilityErr error
	recoveries    int
}

func (w *diagnosticWorker) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
	return w.capture, nil
}
func (w *diagnosticWorker) AIRecoveryActions(context.Context, model.MountID) ([]ActionDescriptor, error) {
	return RecoveryDescriptors(true), w.capabilityErr
}
func (w *diagnosticWorker) RecoverAI(context.Context, model.AIRecoveryRequest) (model.AIActionResult, error) {
	w.recoveries++
	return model.AIActionResult{}, nil
}
func (w *diagnosticWorker) CompletedRecoveryAI(context.Context, model.MountID, string) (model.AICompletedRecovery, error) {
	return model.AICompletedRecovery{}, model.ErrUnknownResult
}

type diagnosticModel struct {
	request DecisionRequest
	actions []model.AIRecoveryAction
}

func (m *diagnosticModel) Decide(_ context.Context, r DecisionRequest) (model.AIResponse, Usage, error) {
	m.request = r
	return model.AIResponse{Kind: r.Kind, Assessment: "repairable", Actions: m.actions}, Usage{}, nil
}

func TestDiagnosticPipelineSuppliesCapabilitiesAndRejectsUnknownReplay(t *testing.T) {
	for _, phase := range []string{"diagnosing", "recovering"} {
		t.Run(phase, func(t *testing.T) {
			r, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			s := config.DefaultAISettings()
			s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
			w := &diagnosticWorker{capture: model.AICapture{Kind: model.KindDocx, Failure: model.OnlineFailure{Outcome: "dispatched_unconfirmed"}}}
			m := &diagnosticModel{}
			if phase == "recovering" {
				m.actions = []model.AIRecoveryAction{{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1}}
			}
			p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			next, err := p.Process(context.Background(), Task{State: phase, CycleID: "original", Target: model.AITarget{MountID: "mount"}, Capture: &w.capture})
			if err != nil || len(m.request.AllowedActions) != 1 || m.request.AllowedActions[0].ID != "observe_pending_operation" {
				t.Fatalf("diagnosis/recovery received unscoped capabilities: %+v %v", m.request.AllowedActions, err)
			}
			if phase == "recovering" && (next.State != "stopped" || next.LastError != "unadvertised_recovery_action" || next.Recovery != nil) {
				t.Fatalf("unknown outcome admitted replay: %+v", next)
			}
			if w.applies != 0 || w.recoveries != 0 {
				t.Fatal("diagnosis/planning performed a write")
			}
		})
	}
}
