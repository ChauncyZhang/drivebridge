package model

import (
	"encoding/hex"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	AccountPersonalDirectory = "个人目录"
	AIEvaluationFileName     = "fixture.md"
	AIEvaluationDocumentName = "fixture"
	aiEvaluationDirPrefix    = "drivebridge-ai-eval-"
)

func AIEvaluationDirectory(executionID string) (string, error) {
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil || id.String() != executionID {
		return "", errors.New("invalid evaluation execution ID")
	}
	return aiEvaluationDirPrefix + executionID, nil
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

// IsAIEvaluationFile recognizes the exact account-projected evaluation filename.
func IsAIEvaluationFile(e Entry) bool {
	return e.Kind == KindFile && e.CloudName == AIEvaluationFileName && isAIEvaluationPath(e)
}

func IsAIEvaluationDocument(e Entry) bool {
	return e.Kind == KindDocx && e.CloudName == AIEvaluationDocumentName && isAIEvaluationPath(e)
}

func isAIEvaluationPath(e Entry) bool {
	if e.Token == "" {
		return false
	}
	prefix := AccountPersonalDirectory + "/" + aiEvaluationDirPrefix
	id, ok := strings.CutPrefix(e.Remote, prefix)
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, "/"+AIEvaluationFileName)
	if !ok {
		return false
	}
	_, err := AIEvaluationDirectory(id)
	return err == nil
}

type AIEvaluationFileRequest struct {
	ExecutionID string  `json:"execution_id"`
	EntryID     EntryID `json:"entry_id"`
	RequestID   string  `json:"request_id"`
}

type AIEvaluationFileProof struct {
	Completed      AICompletedRepair           `json:"completed"`
	File           FileIdentity                `json:"file,omitzero"`
	Document       *AIEvaluationDocumentRead   `json:"document,omitempty"`
	ObjectSHA256   string                      `json:"object_sha256"`
	ParentSHA256   string                      `json:"parent_sha256"`
	RepairEvidence *AIEvaluationRepairEvidence `json:"repair_evidence,omitempty"`
	NativeMount    *AIEvaluationNativeMount    `json:"native_mount,omitempty"`
}

type AIEvaluationContentObservation struct {
	ObservationID string    `json:"observation_id"`
	SHA256        string    `json:"sha256"`
	StartedAt     time.Time `json:"started_at"`
	CompletedAt   time.Time `json:"completed_at"`
}

// The document proof binds the fresh Markdown projection to the provider's
// original document revision and native XML.
type AIEvaluationDocumentRead struct {
	AIEvaluationContentObservation
	Revision  string `json:"revision"`
	XMLSHA256 string `json:"xml_sha256"`
}

func (p AIEvaluationFileProof) ContentObservation() (AIEvaluationContentObservation, bool) {
	if p.Document != nil {
		return p.Document.AIEvaluationContentObservation, p.File == (FileIdentity{}) && p.Document.Valid()
	}
	return AIEvaluationObservedContent(p.File, AIEvaluationDocumentRead{})
}

func (d AIEvaluationDocumentRead) Valid() bool {
	o := d.AIEvaluationContentObservation
	return d.Revision != "" && fileSHA.MatchString(d.XMLSHA256) && fileSHA.MatchString(o.SHA256) &&
		observationUUID.MatchString(o.ObservationID) && !o.StartedAt.IsZero() && !o.CompletedAt.Before(o.StartedAt)
}

func AIEvaluationObservedContent(file FileIdentity, document AIEvaluationDocumentRead) (AIEvaluationContentObservation, bool) {
	if document != (AIEvaluationDocumentRead{}) {
		return document.AIEvaluationContentObservation, file == (FileIdentity{}) && document.Valid()
	}
	return AIEvaluationContentObservation{ObservationID: file.ObservationID, SHA256: file.SHA256, StartedAt: file.StartedAt, CompletedAt: file.CompletedAt},
		file.Kind == FileIdentityObservation && file.Validate() == nil
}

// AIEvaluationNativeMount identifies an authenticated worker and the kernel
// volume it originally mounted. Raw mount paths and device names stay local.
type AIEvaluationNativeMount struct {
	SourceCommit  string    `json:"source_commit"`
	AccountSHA256 string    `json:"account_sha256"`
	MountID       MountID   `json:"mount_id"`
	InstanceID    string    `json:"instance_id"`
	Platform      string    `json:"platform"`
	Arch          string    `json:"arch"`
	VolumeSHA256  string    `json:"volume_sha256"`
	MountedAt     time.Time `json:"mounted_at"`
}

// AIEvaluationRepairEvidence binds the original dispatch count to its durable
// apply receipt. ProviderResponse is true if every dispatched step reported acceptance.
type AIEvaluationRepairEvidence struct {
	RequestID        string      `json:"request_id"`
	JobID            JobID       `json:"job_id"`
	CandidateSHA256  string      `json:"candidate_sha256"`
	Dispatches       int         `json:"dispatches"`
	ProviderResponse bool        `json:"provider_response"`
	RecordedAt       time.Time   `json:"recorded_at"`
	PolicyRevision   uint64      `json:"policy_revision"`
	Bundle           AIBundleRef `json:"bundle"`
	DecisionSHA256   string      `json:"decision_sha256"`

	Plan               *AIEvaluationValidatedPlan      `json:"plan,omitempty"`
	DocumentOperations *AIEvaluationDocumentOperations `json:"document_operations,omitempty"`
}

type AIEvaluationDocumentOperations struct {
	JournalSHA256 string `json:"journal_sha256"`
	Acknowledged  int    `json:"acknowledged"`
}

func (e AIEvaluationRepairEvidence) Matches(receipt AIApplyReceipt) bool {
	validDispatches := e.Dispatches == 1 || e.Dispatches == 0 && !e.ProviderResponse
	if d := e.DocumentOperations; d != nil {
		validDispatches = fileSHA.MatchString(d.JournalSHA256) && d.Acknowledged >= 0 && d.Acknowledged <= e.Dispatches &&
			e.ProviderResponse == (e.Dispatches > 0 && d.Acknowledged == e.Dispatches)
	}
	return receipt.Origin == "ai" && e.RequestID == receipt.RequestID && e.JobID == receipt.JobID &&
		e.CandidateSHA256 == receipt.CandidateHash && !e.RecordedAt.IsZero() && !e.RecordedAt.Before(receipt.AcceptedAt) &&
		e.PolicyRevision > 0 && validDispatches
}

// AIEvaluationValidatedPlan identifies the exact model response and original
// local, remote and base content admitted by the worker's independent validator.
type AIEvaluationValidatedPlan struct {
	Autonomous             bool   `json:"autonomous"`
	InputSHA256            string `json:"input_sha256"`
	ResponseSHA256         string `json:"response_sha256"`
	PolicySHA256           string `json:"policy_sha256"`
	BaseSHA256             string `json:"base_sha256"`
	LocalSHA256            string `json:"local_sha256"`
	RemoteSHA256           string `json:"remote_sha256"`
	RemoteDocumentRevision string `json:"remote_document_revision,omitempty"`
}

func (p AIEvaluationValidatedPlan) MatchesInput(inputSHA256 string) bool {
	if p.InputSHA256 != inputSHA256 {
		return false
	}
	for _, h := range []string{p.InputSHA256, p.ResponseSHA256, p.PolicySHA256, p.BaseSHA256, p.LocalSHA256, p.RemoteSHA256} {
		raw, err := hex.DecodeString(h)
		if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != h {
			return false
		}
	}
	return true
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
	EntryID      EntryID                  `json:"entry_id"`
	Generation   uint64                   `json:"generation"`
	SnapshotID   SnapshotID               `json:"snapshot_id"`
	BaseSHA256   string                   `json:"base_sha256"`
	File         FileIdentity             `json:"file,omitzero"`
	Document     AIEvaluationDocumentRead `json:"document,omitzero"`
	ObjectSHA256 string                   `json:"object_sha256"`
	ParentSHA256 string                   `json:"parent_sha256"`
}

func (b AIEvaluationFileBaseline) ContentObservation() (AIEvaluationContentObservation, bool) {
	return AIEvaluationObservedContent(b.File, b.Document)
}
