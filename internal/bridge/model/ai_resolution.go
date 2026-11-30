package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// AIFailureResolution is issued by the original fact/execution owner, never by
// the model. The digest detects mismatched evidence; authenticated IPC and the
// runner's original owner/episode checks establish its provenance.
type AIFailureResolution struct {
	SchemaVersion     int        `json:"schema_version"`
	Failure           AIFailure  `json:"failure"`
	IdentityHash      string     `json:"identity_hash"`
	Kind              string     `json:"kind"`
	FinalSnapshot     SnapshotID `json:"final_snapshot,omitempty"`
	AfterEvidenceHash string     `json:"after_evidence_hash"`
	VerifiedAt        time.Time  `json:"verified_at"`
	ProofHash         string     `json:"proof_hash"`
}

func (p AIFailureResolution) Digest() string {
	p.ProofHash = ""
	raw, _ := json.Marshal(p)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}
