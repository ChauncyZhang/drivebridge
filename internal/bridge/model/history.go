package model

import "time"

// HistoryEvent is an immutable, source-ordered capture. Bodies reference durable
// Store blobs until an archive receipt has been committed by their owning Store.
type HistoryEvent struct {
	AI                     *AIHistoryTrace   `json:"ai,omitempty"`
	ConflictRemoteSnapshot *Snapshot         `json:"conflict_remote_snapshot,omitempty"`
	RestoredFrom           string            `json:"restored_from,omitempty"`
	RemoteSnapshot         *Snapshot         `json:"remote_snapshot,omitempty"`
	LocalSnapshot          *Snapshot         `json:"local_snapshot,omitempty"`
	ID                     string            `json:"id"`
	Source                 string            `json:"source"`
	Sequence               uint64            `json:"sequence"`
	ProfileID              ProfileID         `json:"profile_id"`
	MountID                MountID           `json:"mount_id"`
	IdentityHash           string            `json:"identity_hash"`
	Entry                  Entry             `json:"entry"`
	Kind                   string            `json:"kind"`
	At                     time.Time         `json:"at"`
	Deleted                bool              `json:"deleted"`
	Bodies                 map[string]BlobID `json:"bodies"`
	Media                  map[string]BlobID `json:"media,omitempty"`
	Conflict               *Conflict         `json:"conflict,omitempty"`
	Archived               bool              `json:"archived"`
}

type AIHistoryTrace struct {
	Losses       []string    `json:"losses,omitempty"`
	RequestID    string      `json:"request_id"`
	Origin       string      `json:"origin"`
	JobID        JobID       `json:"job_id"`
	UndoOf       string      `json:"undo_of,omitempty"`
	ValidationID string      `json:"validation_id"`
	DecisionHash string      `json:"decision_hash"`
	LossHash     string      `json:"loss_hash"`
	Original     BlobID      `json:"original"`
	Candidate    BlobID      `json:"candidate"`
	Bundle       AIBundleRef `json:"bundle"`
}

func (e HistoryEvent) Blobs() []BlobID {
	seen := map[BlobID]bool{}
	var out []BlobID
	for _, refs := range []map[string]BlobID{e.Bodies, e.Media} {
		for _, b := range refs {
			if b != "" && !seen[b] {
				seen[b] = true
				out = append(out, b)
			}
		}
	}
	return out
}

type HistoryStatus struct {
	MaintenanceStorage HistoryMaintenanceStorage `json:"maintenance_storage,omitzero"`
	MaintenanceError   string                    `json:"maintenance_error,omitempty"`
	Bytes              int64                     `json:"bytes"`
	BudgetBytes        int64                     `json:"budget_bytes"`
	OverBudget         bool                      `json:"over_budget"`
	UsageAt            time.Time                 `json:"usage_at,omitempty"`
	State              string                    `json:"state"`
	Pending            uint64                    `json:"pending"`
	Archived           uint64                    `json:"archived"`
	OldestAt           time.Time                 `json:"oldest_at,omitempty"`
	LastError          string                    `json:"last_error,omitempty"`
}

type HistoryMaintenanceStorage struct {
	LogicalBytes         uint64 `json:"logical_bytes"`
	ProtectedBytes       uint64 `json:"protected_bytes"`
	BudgetBytes          uint64 `json:"budget_bytes"`
	RepositoryBytes      uint64 `json:"repository_file_bytes"`
	ActiveBytes          uint64 `json:"active_file_bytes"`
	RetiredBytes         uint64 `json:"retired_file_bytes"`
	CandidateEstimate    uint64 `json:"candidate_estimate_bytes"`
	SpoolEstimate        uint64 `json:"spool_estimate_bytes"`
	PeakEstimate         uint64 `json:"peak_file_estimate_bytes"`
	RequiredFreeBytes    uint64 `json:"required_free_bytes"`
	AvailableBytes       uint64 `json:"available_bytes"`
	ReserveBytes         uint64 `json:"reserve_bytes"`
	RetirementMeasured   bool   `json:"retirement_measured,omitempty"`
	FreeBeforeRetirement uint64 `json:"free_before_retirement_bytes,omitempty"`
	FreeAfterRetirement  uint64 `json:"free_after_retirement_bytes,omitempty"`
}

type HistoryRestoreRequest struct {
	ProfileID          ProfileID `json:"profile_id"`
	MountID            MountID   `json:"mount_id"`
	EntryID            EntryID   `json:"entry_id"`
	VersionID          string    `json:"version_id"`
	Role               string    `json:"role,omitempty"`
	RequestID          string    `json:"request_id"`
	ExpectedGeneration uint64    `json:"expected_generation"`
	ExpectedPath       string    `json:"expected_path"`
	ExpectedDeleted    bool      `json:"expected_deleted"`
	ParentID           EntryID   `json:"parent_id"`
	ParentGeneration   uint64    `json:"parent_generation"`
}
type HistoryRestoreResult struct {
	Entry      Entry `json:"entry"`
	Job        Job   `json:"job"`
	LocalSaved bool  `json:"local_saved"`
}

type HistoryPolicy struct {
	KeepDays        int   `json:"keep_days"`
	MinimumVersions int   `json:"minimum_versions"`
	MaxBytes        int64 `json:"max_bytes"`
}

func DefaultHistoryPolicy() HistoryPolicy {
	return HistoryPolicy{KeepDays: 30, MinimumVersions: 10, MaxBytes: 5 << 30}
}
func (p HistoryPolicy) Valid() bool {
	return p.KeepDays >= 1 && p.KeepDays <= 36500 && p.MinimumVersions >= 1 && p.MinimumVersions <= 100000 && p.MaxBytes >= 1<<20
}

type HistoryProtection struct {
	Source       string   `json:"source"`
	Acknowledged uint64   `json:"acknowledged"`
	Versions     []string `json:"versions"`
}

// HistorySnapshotReference identifies an original snapshot within its mount
// and entry. Source is set when the durable AI task has a bound Store owner.
type HistorySnapshotReference struct {
	MountID    MountID    `json:"mount_id"`
	EntryID    EntryID    `json:"entry_id"`
	SnapshotID SnapshotID `json:"snapshot_id"`
	Source     string     `json:"source,omitempty"`
}

const (
	HistoryArtifactDraft  = "draft"
	HistoryArtifactBundle = "ai_bundle"
	HistoryArtifactLocal  = "local"
)

func IsHistoryArtifactRole(role string) bool {
	return role == HistoryArtifactDraft || role == HistoryArtifactBundle || role == HistoryArtifactLocal
}

// HistoryArtifactReference identifies worker-owned bytes directly named by AI
// evidence. An input or verification digest is never an artifact reference.
type HistoryArtifactReference struct {
	MountID MountID `json:"mount_id"`
	EntryID EntryID `json:"entry_id"`
	BlobID  BlobID  `json:"blob_id"`
	Role    string  `json:"role"`
	Source  string  `json:"source,omitempty"`
}

func (r AIRuleResolution) HistoryArtifacts(source string) []HistoryArtifactReference {
	c := r.Candidate
	var refs []HistoryArtifactReference
	for _, item := range []struct {
		id   BlobID
		role string
	}{{c.Local, HistoryArtifactLocal}, {BlobID(c.From.ID), HistoryArtifactBundle}, {BlobID(c.To.ID), HistoryArtifactBundle}} {
		if item.id != "" {
			refs = append(refs, HistoryArtifactReference{MountID: c.MountID, EntryID: c.EntryID, BlobID: item.id, Role: item.role, Source: source})
		}
	}
	return refs
}

// HistoryProtectionRequest binds a read-only snapshot to one maintenance fence.
// ScopeHash covers the complete owning mount scope, including its remote root.
type HistoryProtectionRequest struct {
	ProfileID        ProfileID `json:"profile_id"`
	MountID          MountID   `json:"mount_id"`
	IdentityHash     string    `json:"identity_hash"`
	Root             string    `json:"root"`
	ScopeHash        string    `json:"scope_hash"`
	Fence            string    `json:"fence"`
	ExpectedInstance string    `json:"expected_instance,omitempty"`
	ExpectedSource   string    `json:"expected_source,omitempty"`
}
type AIRetiredRepair struct {
	Request AIApplyRequest    `json:"request"`
	Proof   AICompletedRepair `json:"proof"`
}

type AIRetiredRecovery struct {
	Request          AIRecoveryRequest            `json:"request"`
	Proof            AICompletedRecovery          `json:"proof"`
	TargetCompletion *AIRetiredRecoveryCompletion `json:"target_completion,omitempty"`
}

// AIRetiredRecoveryCompletion records the independently verified final state
// of the target. An individual recovery action receipt can describe less.
type AIRetiredRecoveryCompletion struct {
	Kind         string     `json:"kind"`
	EvidenceHash string     `json:"evidence_hash"`
	SnapshotID   SnapshotID `json:"snapshot_id,omitempty"`
}

type AIRetirementEvidence struct {
	Repairs    []AIRetiredRepair   `json:"repairs,omitempty"`
	Recoveries []AIRetiredRecovery `json:"recoveries,omitempty"`
	Rules      []AIRuleResolution  `json:"rules,omitempty"`
}

// HistoryRetirementSnapshot includes the typed receipts needed after
// the original Store is removed. It contains no local or cloud file bytes.
type HistoryRetirementSnapshot struct {
	HistoryProtectionSnapshot
	AI *AIRetirementEvidence `json:"ai,omitempty"`
}

type HistoryProtectionSnapshot struct {
	SchemaVersion int               `json:"schema_version"`
	ProfileID     ProfileID         `json:"profile_id"`
	MountID       MountID           `json:"mount_id"`
	IdentityHash  string            `json:"identity_hash"`
	Root          string            `json:"root"`
	ScopeHash     string            `json:"scope_hash"`
	Instance      string            `json:"instance"`
	Revision      uint64            `json:"revision"`
	Fence         string            `json:"fence"`
	Protection    HistoryProtection `json:"protection"`
}
