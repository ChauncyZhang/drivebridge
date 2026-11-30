package model

import "time"

// AIFailure is an observed failure, never permission to replay its operation.
// Source paths, provider tokens and document contents stay in the worker.
type AIFailure struct {
	SchemaVersion int           `json:"schema_version"`
	Seq           uint64        `json:"seq"`
	Domain        string        `json:"domain"`
	Target        AITarget      `json:"target"`
	EpisodeID     string        `json:"episode_id"`
	EvidenceHash  string        `json:"evidence_hash"`
	SourceBinding string        `json:"source_binding,omitempty"`
	Generation    uint64        `json:"generation"`
	Failure       OnlineFailure `json:"failure"`
	NotBefore     time.Time     `json:"not_before,omitempty"`
	// Evaluation is scheduling provenance supplied by the authenticated worker
	// only after matching the exact native evaluation submission and local input.
	Evaluation bool `json:"evaluation,omitempty"`
}

type AIFailurePageRequest struct {
	MountID MountID `json:"mount_id"`
	After   uint64  `json:"after"`
	Through uint64  `json:"through"`
	Limit   int     `json:"limit"`
}

// Through freezes a scan's high-water. Updates above it belong to the next
// scan. Next may advance through deleted rows, but never beyond Through.
type AIFailurePage struct {
	SchemaVersion int         `json:"schema_version"`
	MountID       MountID     `json:"mount_id"`
	ProfileID     ProfileID   `json:"profile_id"`
	IdentityHash  string      `json:"identity_hash"`
	After         uint64      `json:"after"`
	Through       uint64      `json:"through"`
	Next          uint64      `json:"next"`
	Done          bool        `json:"done"`
	Indexing      bool        `json:"indexing"`
	Items         []AIFailure `json:"items"`
	// Removed closes a source's inventory row, not its AI task. Completion
	// still requires the original executor's independent confirmation.
	Removed []AIFailure `json:"removed,omitempty"`
}
