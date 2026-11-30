package ai

import (
	"errors"

	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Only program-generated fields and fixed codes cross IPC. Rejected document
// values, model instructions and arbitrary error strings are never feedback.
type ValidationError struct {
	Feedback model.AIValidationFeedback
	Cause    error
}

func (e *ValidationError) Error() string { return "AI validation: " + e.Feedback.Code }
func (e *ValidationError) Unwrap() error {
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidProposal
}
func (e *ValidationError) AIValidationFeedback() *model.AIValidationFeedback { return &e.Feedback }
func FormatPreservationError(before, after []byte, cause error) *ValidationError {
	return &ValidationError{
		Feedback: model.AIValidationFeedback{
			Code: markdown.FormatRejectionCode(before, after), Field: "patches[].replacement",
		},
		Cause: errors.Join(ErrInvalidProposal, cause),
	}
}

func decisionChoices() []string {
	return []string{"preserved", "combined", "selected_local", "selected_remote", "deduplicated", "deleted_by_policy"}
}
func validDecisionChoice(choice string) bool {
	for _, v := range decisionChoices() {
		if choice == v {
			return true
		}
	}
	return false
}
