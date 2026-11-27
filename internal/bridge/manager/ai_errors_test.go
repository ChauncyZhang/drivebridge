package manager

import (
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"testing"
)

func TestAIWorkerErrorsRetainRejectionSemantics(t *testing.T) {
	for _, original := range []error{model.ErrUnsupportedContent, ai.ErrInvalidProposal, model.ErrAIJobBlocked, model.ErrAIReceiptAbsent, model.ErrAIFormatNeedsMerge} {
		raw, err := json.Marshal(aiWorkerErrorInfo(original))
		if err != nil {
			t.Fatal(err)
		}
		var received Error
		if err = json.Unmarshal(raw, &received); err != nil || !errors.Is(&received, original) {
			t.Fatal("worker rejection lost its type", string(raw), err)
		}
	}
}

func TestAIFieldFeedbackSurvivesWorkerIPC(t *testing.T) {
	original := &ai.ValidationError{Feedback: model.AIValidationFeedback{Code: "invalid_decision_choice", Field: "decisions[0].choice", Allowed: []string{"preserved"}}}
	raw, err := json.Marshal(aiWorkerErrorInfo(original))
	if err != nil {
		t.Fatal(err)
	}
	var received Error
	if err = json.Unmarshal(raw, &received); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(&received, ai.ErrInvalidProposal) || received.AIValidationFeedback() == nil || received.AIValidationFeedback().Field != "decisions[0].choice" {
		t.Fatal("field feedback lost across IPC")
	}
}
