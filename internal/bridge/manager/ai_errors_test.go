package manager

import (
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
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

func TestAIUTF8PatchFeedbackSurvivesWorkerIPC(t *testing.T) {
	capture, _, err := ai.BuildContext(model.AIExpected{}, map[string][]byte{"local": []byte("金额 120\n")}, nil, 65536)
	if err != nil {
		t.Fatal(err)
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: 1}}}}
	_, rejected := ai.ValidateProposal(capture, response, config.DefaultAISettings())
	if rejected == nil {
		t.Fatal("partial UTF-8 range was accepted")
	}
	raw, err := json.Marshal(aiWorkerErrorInfo(rejected))
	if err != nil {
		t.Fatal(err)
	}
	var received Error
	if err := json.Unmarshal(raw, &received); err != nil {
		t.Fatal(err)
	}
	f := received.AIValidationFeedback()
	if !errors.Is(&received, ai.ErrInvalidProposal) || f == nil || f.Code != "invalid_patch_range" || f.Field != "patches[0].range" {
		t.Fatal("actual range rejection lost its actionable field across IPC")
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
