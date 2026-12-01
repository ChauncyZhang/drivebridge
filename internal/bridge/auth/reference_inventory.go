package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// HistoricalReference records verified account/config provenance. Disabled is
// preserved: prior ownership and quota survive revocation, while this snapshot
// grants no current credential, document access, or execution authorization.
type HistoricalReference struct {
	ConfigID     string          `json:"config_id"`
	ConfigFile   string          `json:"config_file"`
	ProfileID    model.ProfileID `json:"profile_id"`
	IdentityHash string          `json:"identity_hash"`
	Disabled     bool            `json:"disabled,omitempty"`
}

type PendingReference struct {
	ConfigID  string          `json:"config_id"`
	ProfileID model.ProfileID `json:"profile_id"`
	State     string          `json:"state"`
}

type ReferenceInventory struct {
	SchemaVersion              int                   `json:"schema_version"`
	Present                    bool                  `json:"present"`
	SHA256                     string                `json:"sha256,omitempty"`
	References                 []HistoricalReference `json:"references"`
	Pending                    []PendingReference    `json:"pending"`
	UnreferencedIdentityHashes []string              `json:"unreferenced_identity_hashes,omitempty"`
}

// ReadReferenceInventory reads only the original identity registry metadata.
// It never creates files, obtains credentials, starts a CLI, or re-enters an
// outer lifecycle/account lease. SHA256 binds the exact validated bytes; a
// coordinator must retain its outer ownership and recheck freshness before
// using this observation as part of a final, complete source inventory.
// Missing registry is explicitly unobserved, not proof of verified emptiness.
func ReadReferenceInventory(ctx context.Context, domain string) (out ReferenceInventory, err error) {
	if err = ctx.Err(); err != nil {
		return out, err
	}
	if !filepath.IsAbs(domain) || filepath.Clean(domain) != domain {
		return out, ErrInvalid
	}
	name := filepath.Join(domain, "auth", "registry.json")
	if err = platform.CheckNoSymlinks(name); err != nil {
		return out, err
	}
	info, err := os.Lstat(name)
	if os.IsNotExist(err) {
		return ReferenceInventory{SchemaVersion: 1}, ctx.Err()
	}
	if err != nil {
		return out, err
	}
	const maximum = 32 << 20
	if !info.Mode().IsRegular() || info.Size() > maximum {
		return out, ErrInvalid
	}
	f, err := os.Open(name)
	if err != nil {
		return out, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return out, err
	}
	if !os.SameFile(info, opened) {
		return out, ErrBusy
	}
	raw, err := io.ReadAll(io.LimitReader(f, maximum+1))
	if err != nil {
		return out, err
	}
	if len(raw) > maximum {
		return out, ErrInvalid
	}
	current, err := os.Lstat(name)
	if err != nil {
		return out, err
	}
	finished, err := f.Stat()
	if err != nil {
		return out, err
	}
	if !os.SameFile(opened, current) || !current.Mode().IsRegular() || opened.Size() != finished.Size() || !opened.ModTime().Equal(finished.ModTime()) {
		return out, ErrBusy
	}
	r, err := decodeRegistry(raw)
	if err != nil {
		return out, err
	}
	if err = ctx.Err(); err != nil {
		return out, err
	}
	h := sha256.Sum256(raw)
	out = ReferenceInventory{SchemaVersion: 1, Present: true, SHA256: hex.EncodeToString(h[:])}
	disabled, referenced := map[string]bool{}, map[string]bool{}
	for _, ref := range r.Disabled {
		disabled[ref] = true
	}
	for _, ref := range r.References {
		out.References = append(out.References, HistoricalReference{ConfigID: ref.ConfigID, ConfigFile: ref.ConfigFile, ProfileID: ref.ProfileID, IdentityHash: ref.IdentityHash, Disabled: disabled[ref.AuthRef]})
		referenced[ref.AuthRef] = true
	}
	for _, pending := range r.Enrollments {
		out.Pending = append(out.Pending, PendingReference{ConfigID: pending.ConfigID, ProfileID: pending.ProfileID, State: pending.State})
	}
	for _, identity := range r.Identities {
		if !referenced[identity.AuthRef] {
			out.UnreferencedIdentityHashes = append(out.UnreferencedIdentityHashes, identity.IdentityHash)
		}
	}
	sort.Slice(out.References, func(i, j int) bool {
		a, b := out.References[i], out.References[j]
		if a.ConfigID == b.ConfigID {
			return a.ProfileID < b.ProfileID
		}
		return a.ConfigID < b.ConfigID
	})
	sort.Slice(out.Pending, func(i, j int) bool {
		a, b := out.Pending[i], out.Pending[j]
		if a.ConfigID == b.ConfigID {
			return a.ProfileID < b.ProfileID
		}
		return a.ConfigID < b.ConfigID
	})
	sort.Strings(out.UnreferencedIdentityHashes)
	if err = ctx.Err(); err != nil {
		return ReferenceInventory{}, err
	}
	return out, nil
}
