package model

import (
	"errors"

	"github.com/google/uuid"
)

const AIEvaluationFileName = "fixture.md"

func AIEvaluationDirectory(executionID string) (string, error) {
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil || id.String() != executionID {
		return "", errors.New("invalid evaluation execution ID")
	}
	return "drivebridge-ai-eval-" + executionID, nil
}

type AIEvaluationFileRequest struct {
	ExecutionID string  `json:"execution_id"`
	EntryID     EntryID `json:"entry_id"`
	RequestID   string  `json:"request_id"`
}

type AIEvaluationFileProof struct {
	Completed    AICompletedRepair `json:"completed"`
	File         FileIdentity      `json:"file"`
	ObjectSHA256 string            `json:"object_sha256"`
	ParentSHA256 string            `json:"parent_sha256"`
}

// AIEvaluationFailureRequest binds discovery to a dedicated fixture and the
// single save generation intentionally exercised by an evaluation run.
type AIEvaluationFailureRequest struct {
	ExecutionID     string   `json:"execution_id"`
	Target          AITarget `json:"target"`
	Generation      uint64   `json:"generation"`
	RequireConflict bool     `json:"require_conflict,omitempty"`
}
