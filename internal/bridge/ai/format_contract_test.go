package ai

import (
	"context"
	"errors"
	"fmt"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDecisionChoiceSchemaMatchesValidator(t *testing.T) {
	p := decisionSchema()["properties"].(map[string]any)
	items := p["decisions"].(map[string]any)["items"].(map[string]any)
	choice := items["properties"].(map[string]any)["choice"].(map[string]any)
	want := []string{"preserved", "combined", "selected_local", "selected_remote", "deduplicated", "deleted_by_policy"}
	if !reflect.DeepEqual(choice["enum"], want) {
		t.Fatalf("schema omitted validator enum: %v", choice["enum"])
	}
	if !strings.Contains(promptFor("convert"), "choice=preserved") {
		t.Fatal("convert prompt does not distinguish preservation from description")
	}
}
func TestRealMarkCandidateReportsProtocolFieldInsteadOfContentLoss(t *testing.T) {
	before := []byte("AI format 100 <mark>first value</mark>\n\nShared topic: baseline.\n")
	after := []byte("AI format 100 first value\n\nShared topic: baseline.\n")
	c := model.AICapture{Sources: []model.AISource{{Ref: "local", Body: before, SHA256: hashBytes(before), Complete: true}}}
	r := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(before)}, BeforeSHA256: hashBytes(before), Replacement: string(after)}}, Decisions: []model.AIDecision{{Choice: "Remove only the wrapper", Sources: []model.AISourceRange{{SourceRef: "local", End: len(before)}}}}}
	_, err := ValidateProposal(c, r, config.DefaultAISettings())
	if !errors.Is(err, ErrInvalidProposal) {
		t.Fatal("invalid choice accepted")
	}
	var detail interface {
		AIValidationFeedback() *model.AIValidationFeedback
	}
	if !errors.As(err, &detail) || detail.AIValidationFeedback().Field != "decisions[0].choice" {
		t.Fatalf("lost exact protocol reason: %v", err)
	}
	r.Decisions[0].Choice = "preserved"
	candidate, err := ValidateProposal(c, r, config.DefaultAISettings())
	if err != nil {
		t.Fatal(err)
	}
	codec, _ := markdown.NewCodec(markdown.StartupRuleBundle())
	if _, err = codec.CheckTransform(before, candidate.Body); err != nil {
		t.Fatal(err)
	}
}
func TestPlanBudgetIgnoresTransformAnnotations(t *testing.T) {
	r := model.AIResponse{Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: 1}, BeforeSHA256: "hash", Replacement: "body", TransformID: "first-name"}}}
	want := repairPlanHash("input", r.Patches)
	r.Patches[0].TransformID = "another-name"
	if repairPlanHash("input", r.Patches) != want {
		t.Fatal("annotation changed repair plan")
	}
	r.Patches[0].Replacement = "different"
	if repairPlanHash("input", r.Patches) == want {
		t.Fatal("distinct candidate hidden")
	}
}
func TestBudgetStopExplainsPlanLimit(t *testing.T) {
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	for i := 0; i < 3; i++ {
		if err = repo.ReservePlan(context.Background(), "cycle", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	err = repo.ReservePlan(context.Background(), "cycle", "fourth")
	if !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	p := Pipeline{}
	next, _ := p.modelError(Task{}, err)
	if next.BudgetStop == nil || next.BudgetStop.Dimension != "candidate_plans" || next.BudgetStop.Used != 3 || next.BudgetStop.Limit != 3 {
		t.Fatal("missing plan quota explanation")
	}
	limits := config.DefaultAISettings().Budgets
	limits.CycleCalls = 1
	_, err = repo.ReserveCall(context.Background(), "call-cycle", "diagnose", limits, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.ReserveCall(context.Background(), "call-cycle", "diagnose", limits, time.Now())
	next, _ = p.modelError(Task{}, err)
	if next.BudgetStop == nil || next.BudgetStop.Dimension != "cycle_calls" {
		t.Fatal("call quota has wrong reason")
	}
}

type fieldFeedbackModel struct{ request DecisionRequest }

func (m *fieldFeedbackModel) Decide(_ context.Context, r DecisionRequest) (model.AIResponse, Usage, error) {
	m.request = r
	return model.AIResponse{Kind: r.Kind, Assessment: "repairable"}, Usage{}, nil
}
func TestRetryReceivesProgramFieldFeedback(t *testing.T) {
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := config.DefaultAISettings()
	s.Mode = "auto"
	s.AllowedMounts = []model.MountID{"mount"}
	m := &fieldFeedbackModel{}
	p := Pipeline{Repository: repo, Worker: &pipelineWorker{}, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	task := Task{State: "validating", Failure: "unsupported_content", Target: model.AITarget{MountID: "mount"}, CycleID: "feedback-cycle", Capture: &model.AICapture{RemoteFresh: true}}
	next, _ := p.workerError(task, &ValidationError{Feedback: model.AIValidationFeedback{Code: "invalid_decision_choice", Field: "decisions[0].choice", Allowed: decisionChoices()}})
	if next.State != "planning" {
		t.Fatal("validation not replanned")
	}
	_, err = p.Process(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if m.request.ValidationFeedback == nil || m.request.ValidationFeedback.Code != "invalid_decision_choice" || len(m.request.ValidationFeedback.Allowed) != 6 {
		t.Fatal("model received only generic feedback")
	}
}
