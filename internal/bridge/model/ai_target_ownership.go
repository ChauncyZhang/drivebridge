package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/google/uuid"
)

// AITargetOwnershipRequest asks the original protected Store to resolve an old
// target. The owner is a durable root/source, not a mutable config lookup or an
// AIExpected.IdentityDigest (which can identify a binary resource).
type AITargetOwnershipRequest struct {
	Owner  HistoryProtectionRequest `json:"owner"`
	Target AITarget                 `json:"target"`
}

// AITargetOwnership is a read-only local ownership fact, never completion or
// authorization to replay a mutation. OriginalTarget stays unchanged; Target
// fills missing type/profile and a committed mkdir's original ResultID from
// the original Store. ResourceHash is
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

// ValidAITargetOwnership checks protocol bindings, not caller authorization.
// Only an authenticated original-owner observation can supply this fact.
func ValidAITargetOwnership(req AITargetOwnershipRequest, proof AITargetOwnership) bool {
	o := req.Owner
	if proof.SchemaVersion != 1 || proof.OriginalTarget != req.Target || proof.Root != o.Root || proof.ScopeHash != o.ScopeHash || proof.Source != o.ExpectedSource || proof.Fence != o.Fence || proof.IdentityHash != o.IdentityHash || !ownershipUUID(proof.Instance) || proof.Revision == 0 || o.ExpectedInstance != "" && proof.Instance != o.ExpectedInstance {
		return false
	}
	want := req.Target
	if want.ProfileID != "" && want.ProfileID != o.ProfileID || want.MountID != o.MountID || want.EntryID == "" && want.NamespaceID == "" || want.RepositoryID != "" {
		return false
	}
	if want.EntryID == "" && proof.Target.EntryID != "" {
		if want.NamespaceID == "" || proof.OperationKind != "mkdir" || proof.Kind != KindFolder || proof.Generation == 0 || proof.Tombstoned || !ownershipUUID(string(proof.Target.EntryID)) {
			return false
		}
		want.EntryID = proof.Target.EntryID
	}
	if want.EntryID == "" && (proof.Kind != "" || proof.Generation != 0 || proof.ResourceHash != "" || proof.Tombstoned) {
		return false
	}
	typ := "file_entry"
	switch proof.Kind {
	case KindDocx, KindFile:
	case KindFolder:
		typ = "directory_entry"
	case "":
		if want.EntryID != "" || want.NamespaceID == "" || proof.ResourceHash != "" || proof.Generation != 0 || proof.Tombstoned {
			return false
		}
	default:
		return false
	}
	if want.NamespaceID != "" {
		if want.JobID != "" || want.ConflictID != "" {
			return false
		}
		typ = "namespace_op"
		switch proof.OperationKind {
		case "rename", "replace", "delete", "mkdir":
		default:
			return false
		}
	} else if proof.OperationKind != "" {
		return false
	}
	if want.Type != "" && want.Type != typ {
		return false
	}
	want.Type, want.ProfileID = typ, o.ProfileID
	if proof.Target != want {
		return false
	}
	if proof.ResourceHash != "" {
		raw, err := hex.DecodeString(proof.ResourceHash)
		if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != proof.ResourceHash {
			return false
		}
	}
	return true
}

func ownershipUUID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}

// AIResourceHash provides a stable account and provider-object key for local
// ownership and quota accounting. Uncreated resources have no provider key.
func AIResourceHash(identity string, kind Kind, token string) string {
	if identity == "" || kind == "" || token == "" {
		return ""
	}
	raw, _ := json.Marshal([]any{"drivebridge/ai-resource/v1", identity, kind, token})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
