package model

import (
	"errors"
	"path"

	"github.com/google/uuid"
)

const (
	AccountPersonalDirectory = "个人目录"
	AIEvaluationFileName     = "fixture.md"
)

func AIEvaluationDirectory(executionID string) (string, error) {
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil || id.String() != executionID {
		return "", errors.New("invalid evaluation execution ID")
	}
	return "drivebridge-ai-eval-" + executionID, nil
}

// AIEvaluationMountedDirectory is the account projection of the provider
// root fixture. Provider listings still use AIEvaluationDirectory directly.
func AIEvaluationMountedDirectory(executionID string) (string, error) {
	dir, err := AIEvaluationDirectory(executionID)
	if err != nil {
		return "", err
	}
	return path.Join(AccountPersonalDirectory, dir), nil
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
	LocalSHA256     string   `json:"local_sha256,omitempty"`
	RequireConflict bool     `json:"require_conflict,omitempty"`
}

type AIEvaluationBaselineRequest struct {
	ExecutionID  string `json:"execution_id"`
	BaseSHA256   string `json:"base_sha256"`
	RemoteSHA256 string `json:"remote_sha256"`
}

type AIEvaluationFileBaseline struct {
	EntryID      EntryID      `json:"entry_id"`
	Generation   uint64       `json:"generation"`
	SnapshotID   SnapshotID   `json:"snapshot_id"`
	BaseSHA256   string       `json:"base_sha256"`
	File         FileIdentity `json:"file"`
	ObjectSHA256 string       `json:"object_sha256"`
	ParentSHA256 string       `json:"parent_sha256"`
}
