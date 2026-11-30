package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

var ErrAIFormatNeedsMerge = errors.New("format repair requires semantic reconciliation")

var ErrAIReceiptAbsent = errors.New("AI execution receipt is absent")

var ErrAIJobBlocked = errors.New("accepted AI job is blocked")

var ErrAIRepeatedAction = errors.New("AI action has no new evidence")

// AIBundleRef identifies immutable conversion semantics, independently of the
// currently active rules. References must remain readable until their jobs end.
type AIBundleRef struct {
	ID                string `json:"id"`
	CodecVersion      uint32 `json:"codec_version"`
	ProjectionVersion int    `json:"projection_version"`
}

type AITarget struct {
	Type            string     `json:"type,omitempty"`
	ProfileID       ProfileID  `json:"profile_id,omitempty"`
	RepositoryID    string     `json:"repository_id,omitempty"`
	NamespaceID     string     `json:"namespace_id,omitempty"`
	MountID         MountID    `json:"mount_id"`
	EntryID         EntryID    `json:"entry_id"`
	JobID           JobID      `json:"job_id"`
	ConflictID      ConflictID `json:"conflict_id"`
	DiagnosticCycle string     `json:"diagnostic_cycle"`
}
type AIExpected struct {
	DraftEdited    bool        `json:"draft_edited"`
	Target         AITarget    `json:"target"`
	Generation     uint64      `json:"generation"`
	IdentityDigest string      `json:"identity_digest"`
	InputHash      string      `json:"input_hash"`
	DraftHash      string      `json:"draft_hash"`
	RemoteRevision string      `json:"remote_revision"`
	Bundle         AIBundleRef `json:"bundle"`
	PolicyRevision uint64      `json:"policy_revision"`
}
type AISource struct {
	Ref           string `json:"ref"`
	Side          string `json:"side"`
	SHA256        string `json:"sha256"`
	Body          []byte `json:"body"`
	OriginalStart int    `json:"original_start"`
	Complete      bool   `json:"complete"`
}
type AISourceRange struct {
	SourceRef string `json:"source_ref"`
	Start     int    `json:"start"`
	End       int    `json:"end"`
}
type AICapture struct {
	// ResourceHash identifies the captured remote object within its account.
	// It is local quota evidence, excluded from the Responses payload.
	ResourceHash string `json:"resource_hash,omitempty"`

	// NamespaceObservation advertises only the worker's implemented, bound
	// mkdir rename observation. Execution still rechecks the original journal.
	NamespaceObservation bool     `json:"namespace_observation,omitempty"`
	RecipeIDs            []string `json:"recipe_ids,omitempty"`
	// CreateFormatRuleID is an authenticated local replay capability. The
	// Responses client omits it from the model input.
	CreateFormatRuleID string             `json:"create_format_rule_id,omitempty"`
	PreCreate          bool               `json:"pre_create"`
	RecoveryDomain     string             `json:"recovery_domain"`
	Kind               Kind               `json:"kind"`
	Recipes            []AIRecoveryAction `json:"recipes"`
	RemoteSnapshot     SnapshotID         `json:"remote_snapshot,omitempty"`
	Status             Status             `json:"status"`
	RemoteFresh        bool               `json:"remote_fresh"`
	DraftEdited        bool               `json:"draft_edited"`
	Expected           AIExpected         `json:"expected"`
	Sources            []AISource         `json:"sources"`
	Failure            OnlineFailure      `json:"failure"`
	Coverage           []AISourceRange    `json:"coverage"`
	Protected          []AISourceRange    `json:"protected"`
}

// AICaptureReferences identifies the worker-owned inputs backing a capture.
// The task publisher uses it for a read-only check before committing new links.
type AICaptureReferences struct {
	Expected   AIExpected `json:"expected"`
	SnapshotID SnapshotID `json:"snapshot_id"`
}

func (r AICaptureReferences) HasArtifacts() bool {
	return r.Expected.DraftHash != "" || r.Expected.DraftEdited || r.Expected.Bundle != (AIBundleRef{})
}

type AIPatch struct {
	BeforeText   *string       `json:"before_text"`
	Range        AISourceRange `json:"range"`
	BeforeSHA256 string        `json:"before_sha256"`
	Replacement  string        `json:"replacement"`
	TransformID  string        `json:"transform_id"`
}
type AIDecision struct {
	HunkID    string          `json:"hunk_id"`
	Choice    string          `json:"choice"`
	Reason    string          `json:"reason"`
	Sources   []AISourceRange `json:"sources"`
	Discarded []AISourceRange `json:"discarded"`
}
type AIActionArgs struct {
	EntryID         EntryID `json:"entry_id"`
	Remote          string  `json:"remote"`
	OperationID     string  `json:"operation_id"`
	DiagnosticCycle string  `json:"diagnostic_cycle"`
}
type AIRecoveryAction struct {
	DescriptorID      string       `json:"descriptor_id"`
	DescriptorVersion uint32       `json:"descriptor_version"`
	Arguments         AIActionArgs `json:"arguments"`
	ExpectedEffect    string       `json:"expected_effect"`
}
type AIRecoveryRequest struct {
	RecipeID     string           `json:"recipe_id,omitempty"`
	FailureCause string           `json:"failure_cause"`
	ActionID     string           `json:"action_id"`
	ActionHash   string           `json:"action_hash"`
	Expected     AIExpected       `json:"expected"`
	Action       AIRecoveryAction `json:"action"`
}

// Digest preserves the v1 recovery hash field order and excludes ActionID.
// It is an integrity binding, not authorization to execute the action.
func (r AIRecoveryRequest) Digest() string {
	raw, _ := json.Marshal(struct {
		FailureCause string
		RecipeID     string
		Expected     AIExpected
		Action       AIRecoveryAction
	}{r.FailureCause, r.RecipeID, r.Expected, r.Action})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// Learned rules are declarative data. Opcodes are implemented by the codec;
// no script, regular expression, or arbitrary remote payload is accepted.
type AIFormatOperator struct {
	Opcode string `json:"opcode"`
	Source string `json:"source"`
}

type AILearnedRule struct {
	ID               string             `json:"id"`
	Version          uint32             `json:"version"`
	Kind             string             `json:"kind"`
	MountID          MountID            `json:"mount_id"`
	EntryID          EntryID            `json:"entry_id"`
	NodeKind         string             `json:"node_kind"`
	Context          string             `json:"context"`
	Source           string             `json:"source"`
	Opcode           string             `json:"opcode"`
	NegativeContexts []string           `json:"negative_contexts"`
	FormatSteps      []AIFormatOperator `json:"format_steps,omitempty" ai_response:"-"`
	Actions          []AIRecoveryAction `json:"actions"`
}
type AIResponse struct {
	SchemaVersion   string             `json:"schema_version"`
	Kind            string             `json:"task_kind"`
	Assessment      string             `json:"assessment"`
	Summary         string             `json:"summary"`
	Evidence        []AISourceRange    `json:"evidence_refs"`
	Patches         []AIPatch          `json:"patches"`
	Decisions       []AIDecision       `json:"decisions"`
	Actions         []AIRecoveryAction `json:"recovery_actions"`
	Rule            *AILearnedRule     `json:"rule_proposal"`
	MissingEvidence []string           `json:"missing_evidence"`
	StopReason      *string            `json:"stop_reason"`
}
type AIValidation struct {
	Converted     BlobID     `json:"converted,omitempty"`
	Phase         string     `json:"phase,omitempty"`
	Losses        []string   `json:"losses,omitempty"`
	UndoOf        string     `json:"undo_of,omitempty"`
	ID            string     `json:"id"`
	InputHash     string     `json:"input_hash"`
	CandidateHash string     `json:"candidate_hash"`
	DecisionHash  string     `json:"decision_hash"`
	ProtectedHash string     `json:"protected_hash"`
	LossHash      string     `json:"loss_hash"`
	Expected      AIExpected `json:"expected"`
	Desired       BlobID     `json:"desired"`
	Valid         bool       `json:"valid"`
	Failures      []string   `json:"failures"`
	ExpiresAt     time.Time  `json:"expires_at"`

	EvaluationPlan *AIEvaluationValidatedPlan `json:"evaluation_plan,omitempty"`
}
type AIPlanRequest struct {
	Expected  AIExpected `json:"expected"`
	Response  AIResponse `json:"response"`
	RequestID string     `json:"request_id"`
}
type AIApplyRequest struct {
	RequestID     string     `json:"request_id"`
	ValidationID  string     `json:"validation_id"`
	CandidateHash string     `json:"candidate_hash"`
	Expected      AIExpected `json:"expected"`
}
type AIUnacceptedApply struct {
	Apply       AIApplyRequest `json:"apply"`
	StoreSource string         `json:"store_source"`
}
type AIUnacceptedRecovery struct {
	Recovery    AIRecoveryRequest `json:"recovery"`
	StoreSource string            `json:"store_source"`
}
type AIApplyReceipt struct {
	OriginalRequestID string    `json:"original_request_id,omitempty"`
	ValidationID      string    `json:"validation_id"`
	RequestID         string    `json:"request_id"`
	CandidateHash     string    `json:"candidate_hash"`
	EntryID           EntryID   `json:"entry_id"`
	JobID             JobID     `json:"job_id"`
	Generation        uint64    `json:"generation"`
	Origin            string    `json:"origin"`
	AcceptedAt        time.Time `json:"accepted_at"`
}
type AIStageRequest struct {
	Apply  AIApplyRequest `json:"apply"`
	Remote Snapshot       `json:"remote"`
	Bundle AIBundleRef    `json:"bundle"`
}
type AIActionResult struct {
	ActionID     string    `json:"action_id"`
	Outcome      string    `json:"outcome"`
	Dispatched   bool      `json:"dispatched"`
	EvidenceRefs []string  `json:"evidence_refs"`
	RetryAt      time.Time `json:"retry_at"`
}
type AICompletedRepair struct {
	Receipt        AIApplyReceipt `json:"receipt"`
	FinalSnapshot  SnapshotID     `json:"final_snapshot"`
	InputHash      string         `json:"input_hash"`
	OutputHash     string         `json:"output_hash"`
	ValidationHash string         `json:"validation_hash"`
}
type AICompletedRecovery struct {
	ActionID           string     `json:"action_id"`
	DescriptorID       string     `json:"descriptor_id"`
	DescriptorVersion  uint32     `json:"descriptor_version"`
	Expected           AIExpected `json:"expected"`
	BeforeEvidenceHash string     `json:"before_evidence_hash"`
	AfterEvidenceHash  string     `json:"after_evidence_hash"`
	VerificationHash   string     `json:"verification_hash"`
	Outcome            string     `json:"outcome"`
	CompletedAt        time.Time  `json:"completed_at"`
}

type AIRecoveryProgress struct {
	RetryAt    time.Time  `json:"retry_at,omitempty"`
	Done       bool       `json:"done"`
	Stale      bool       `json:"stale"`
	PlanKind   string     `json:"plan_kind"`
	NextAction string     `json:"next_action"`
	Capture    *AICapture `json:"capture,omitempty"`
}

// AIReadRecoveryObservation is a current readonly recheck of an original
// refresh intent. It is not a completion receipt or permission to replay it.
type AIReadRecoveryObservation struct {
	ActionID   string              `json:"action_id"`
	ActionHash string              `json:"action_hash"`
	Expected   AIExpected          `json:"expected"`
	RetryAt    time.Time           `json:"retry_at"`
	Progress   *AIRecoveryProgress `json:"progress,omitempty"`
}
type AILearningEvidence struct {
	Kind     string               `json:"kind"`
	Repair   *AICompletedRepair   `json:"repair"`
	Recovery *AICompletedRecovery `json:"recovery"`
}
type AIUndoRequest struct {
	RequestID         string     `json:"request_id"`
	OriginalRequestID string     `json:"original_request_id"`
	Expected          AIExpected `json:"expected"`
}

type AIRuleRecord struct {
	Parents     []string             `json:"parents,omitempty"`
	Supporting  []AILearningEvidence `json:"supporting,omitempty"`
	Rule        AILearnedRule        `json:"rule"`
	Bundle      AIBundleRef          `json:"bundle"`
	Evidence    AILearningEvidence   `json:"evidence"`
	Quarantined bool                 `json:"quarantined"`
	Reason      string               `json:"reason"`
	CreatedAt   time.Time            `json:"created_at"`
}

// AIValidationFeedback contains only worker-generated metadata, never raw errors.
type AIValidationFeedback struct {
	Code    string   `json:"code"`
	Field   string   `json:"field"`
	Allowed []string `json:"allowed,omitempty"`
}

// AIRuleRetryCandidate binds an unsent job to one immutable confirmed rule bundle.
type AIRuleRetryCandidate struct {
	JobID          JobID       `json:"job_id"`
	EntryID        EntryID     `json:"entry_id"`
	MountID        MountID     `json:"mount_id"`
	Generation     uint64      `json:"generation"`
	Local          BlobID      `json:"local"`
	IdentityDigest string      `json:"identity_digest"`
	From           AIBundleRef `json:"from"`
	To             AIBundleRef `json:"to"`
}
type AIRuleRetryRecord struct {
	FinalSnapshot      SnapshotID           `json:"final_snapshot,omitempty"`
	ConfirmedAt        time.Time            `json:"confirmed_at,omitempty"`
	OriginalDiagnostic *SyncDiagnostic      `json:"original_diagnostic,omitempty"`
	OriginalOnline     *OnlineRecord        `json:"original_online,omitempty"`
	Candidate          AIRuleRetryCandidate `json:"candidate"`
	Accepted           bool                 `json:"accepted"`
	Reason             string               `json:"reason"`
	OriginalError      string               `json:"original_error"`
	Losses             []string             `json:"losses,omitempty"`
	At                 time.Time            `json:"at"`
}
type AIRuleResolution struct {
	Candidate     AIRuleRetryCandidate `json:"candidate"`
	FinalSnapshot SnapshotID           `json:"final_snapshot"`
	Losses        []string             `json:"losses,omitempty"`
}
