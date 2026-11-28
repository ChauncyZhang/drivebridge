package model

// AITargetOwnershipRequest asks the original protected Store to resolve an old
// target. The owner is a durable root/source, not a mutable config lookup or an
// AIExpected.IdentityDigest (which can identify a binary resource).
type AITargetOwnershipRequest struct {
	Owner  HistoryProtectionRequest `json:"owner"`
	Target AITarget                 `json:"target"`
}

// AITargetOwnership is a read-only local ownership fact, never completion or
// authorization to replay a mutation. OriginalTarget stays unchanged; Target
// only fills its missing type/profile from the original Store. ResourceHash is
// an opaque account+provider-object identity, empty for an uncreated object.
// It does not grant a new budget or replace original quota/episode aliases.
type AITargetOwnership struct {
	SchemaVersion  int      `json:"schema_version"`
	OriginalTarget AITarget `json:"original_target"`
	Target         AITarget `json:"target"`
	IdentityHash   string   `json:"identity_hash"`
	Root           string   `json:"root"`
	ScopeHash      string   `json:"scope_hash"`
	Source         string   `json:"source"`
	Instance       string   `json:"instance"`
	Revision       uint64   `json:"revision"`
	Fence          string   `json:"fence"`
	Kind           Kind     `json:"kind"`
	OperationKind  string   `json:"operation_kind,omitempty"`
	Generation     uint64   `json:"generation"`
	Tombstoned     bool     `json:"tombstoned"`
	ResourceHash   string   `json:"resource_hash,omitempty"`
}
