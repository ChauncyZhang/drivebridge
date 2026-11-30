package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

type RepositoryBootstrapRequest struct {
	Root           string `json:"root"`
	ConfigID       string `json:"config_id"`
	Fence          string `json:"fence"`
	ExpectedSource string `json:"expected_source,omitempty"`
}

// Bootstrap observes original ownership headers and presence, never complete
// references, historical account adoption, quota migration or dispatch authority.
type RepositoryBootstrap struct {
	OriginObservationSHA256 string           `json:"origin_observation_sha256,omitempty"`
	FileIdentity            string           `json:"file_identity,omitempty"`
	SchemaVersion           int              `json:"schema_version"`
	Root                    string           `json:"root"`
	Fence                   string           `json:"fence"`
	Floor                   string           `json:"floor"`
	State                   string           `json:"state"`
	Revision                uint64           `json:"revision"`
	HeaderSHA256            string           `json:"header_sha256"`
	Source                  string           `json:"source,omitempty"`
	Instance                string           `json:"instance,omitempty"`
	ScopeHash               string           `json:"scope_hash,omitempty"`
	Scope                   *RepositoryScope `json:"scope,omitempty"`
	HasTasks                bool             `json:"has_tasks"`
	HasBudgets              bool             `json:"has_budgets"`
	HasAttempts             bool             `json:"has_attempts"`
	Membership              *RepositoryScope `json:"membership,omitempty"`
	MembershipHash          string           `json:"membership_hash,omitempty"`
	ChargeInstallation      string           `json:"charge_installation,omitempty"`
	ChargeBaseFloor         string           `json:"charge_base_floor,omitempty"`
	MembershipRevision      uint64           `json:"membership_revision,omitempty"`
}

func ReadRepositoryBootstrap(ctx context.Context, req RepositoryBootstrapRequest) (out RepositoryBootstrap, err error) {
	err = readOriginalRepository(ctx, req, func(r *Repository) error {
		var e error
		out, e = r.RepositoryBootstrap(ctx, req)
		return e
	})
	if err != nil {
		return RepositoryBootstrap{}, err
	}
	return out, nil
}

// Offline observations share O_RDONLY ownership and the actual opened inode
// pin. They never initialize or migrate the original repository.
func readOriginalRepository(ctx context.Context, req RepositoryBootstrapRequest, observe func(*Repository) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validBootstrapRequest(req) {
		return model.ErrIdentityChanged
	}
	path := filepath.Join(req.Root, "ai.db")
	// Observe identity and metadata through one actual read-only handle.
	// Windows Lstat defers loading its file ID until SameFile, which could
	// otherwise combine old metadata with a replacement pathname's identity.
	original, err := openRegularRepositoryReadOnly(path)
	if err != nil {
		return err
	}
	before, statErr := original.Stat()
	if err := errors.Join(statErr, original.Close()); err != nil {
		return err
	}
	if !before.Mode().IsRegular() || before.Size() == 0 {
		return ErrEvidenceIntegrity
	}
	timeout := 100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < timeout {
		timeout = time.Until(deadline)
	}
	if timeout <= 0 {
		return ctx.Err()
	}
	// ReadOnly uses O_RDONLY without O_CREATE and excludes the original writer.
	// Do not use OpenRepository: even a legacy open migrates/indexes original data.
	var opened os.FileInfo
	var identity string
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: timeout, OpenFile: func(name string, _ int, _ os.FileMode) (*os.File, error) {
		f, err := openRegularRepositoryReadOnly(name)
		if err != nil {
			return nil, err
		}
		opened, err = f.Stat()
		if err == nil && (!os.SameFile(before, opened) || !opened.Mode().IsRegular()) {
			err = model.ErrVersionChanged
		}
		if err == nil {
			identity, err = repositoryFileIdentity(f)
		}
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		return f, nil
	}})
	if err != nil {
		return errors.Join(err, ctx.Err())
	}
	defer db.Close()
	r := &Repository{dir: req.Root, db: db, fileIdentity: identity, fileInfo: opened}
	if err := observe(r); err != nil {
		return err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err = errors.Join(platform.CheckNoSymlinks(path), ctx.Err()); err != nil {
		return err
	}
	if !os.SameFile(before, after) || !os.SameFile(opened, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return model.ErrVersionChanged
	}
	return nil
}
func (r *Repository) RepositoryBootstrap(ctx context.Context, req RepositoryBootstrapRequest) (RepositoryBootstrap, error) {
	if err := ctx.Err(); err != nil {
		return RepositoryBootstrap{}, err
	}
	if !validBootstrapRequest(req) || req.Root != r.dir {
		return RepositoryBootstrap{}, model.ErrIdentityChanged
	}
	if err := r.checkOriginalFile(); err != nil {
		return RepositoryBootstrap{}, err
	}
	var out RepositoryBootstrap
	var upgrade repositoryUpgrade
	var memberChain []repositoryMembership
	var fence *repositoryChargeFence
	err := r.db.View(func(tx *bolt.Tx) error {
		if r.protection != nil {
			if err := r.checkProtectionTx(tx); err != nil {
				return err
			}
		}
		var err error
		out, upgrade, err = bootstrapHeaderTx(ctx, tx, req)
		out.FileIdentity = r.fileIdentity
		if err == nil && out.membershipFloor() == "4" {
			_, memberChain, err = readRepositoryMembershipTx(ctx, tx, *out.Scope, out.Source, out.membershipFloor(), upgrade)
		}
		if err == nil && out.Floor == chargeRepositoryFloor {
			fence, err = readRepositoryChargeFence(tx)
		}
		return err
	})
	if err == nil && isProtectedRepositoryFloor(out.Floor) {
		err = verifyRepositoryUpgrade(ctx, r.dir, *out.Scope, upgrade)
	}
	if err == nil {
		err = verifyRepositoryMembership(ctx, r.dir, dereferenceScope(out.Scope), memberChain)
	}
	if err == nil && fence != nil {
		err = verifyRepositoryChargeFence(ctx, r.dir, *out.Scope, upgrade, fence)
	}
	if err == nil {
		err = r.db.View(func(tx *bolt.Tx) error {
			after, _, err := bootstrapHeaderTx(ctx, tx, req)
			if err != nil {
				return err
			}
			if after.Revision != out.Revision || after.HeaderSHA256 != out.HeaderSHA256 {
				return model.ErrVersionChanged
			}
			return ctx.Err()
		})
	}
	if err != nil {
		return RepositoryBootstrap{}, err
	}
	if err := r.checkOriginalFile(); err != nil {
		return RepositoryBootstrap{}, err
	}
	return out, nil
}

func validBootstrapRequest(req RepositoryBootstrapRequest) bool {
	return filepath.IsAbs(req.Root) && filepath.Clean(req.Root) == req.Root && repositoryHash(req.ConfigID) && repositoryUUID(req.Fence) && (req.ExpectedSource == "" || repositoryUUID(req.ExpectedSource))
}

func bootstrapHeaderTx(ctx context.Context, tx *bolt.Tx, req RepositoryBootstrapRequest) (RepositoryBootstrap, repositoryUpgrade, error) {
	out := RepositoryBootstrap{SchemaVersion: 1, Root: req.Root, Fence: req.Fence, Revision: uint64(tx.ID())}
	var upgrade repositoryUpgrade
	if err := ctx.Err(); err != nil {
		return out, upgrade, err
	}
	meta := tx.Bucket([]byte("meta"))
	if meta == nil || tx.Bucket([]byte("tasks")) == nil {
		return out, upgrade, ErrEvidenceIntegrity
	}
	fields := map[string][]byte{}
	for _, key := range []string{"schema_version", "protection_scope", "protection_source", "protection_instance", "protection_upgrade", repositoryMembershipHead} {
		fields[key] = append([]byte(nil), meta.Get([]byte(key))...)
	}
	out.Floor = string(fields["schema_version"])
	fence, err := readRepositoryChargeFence(tx)
	if err != nil {
		return out, upgrade, err
	}
	if fence != nil {
		out.ChargeInstallation, out.ChargeBaseFloor = fence.Installation, fence.BaseFloor
		fields[repositoryChargeFenceKey] = append([]byte(nil), meta.Get([]byte(repositoryChargeFenceKey))...)
	}
	out.HeaderSHA256 = hashJSON(fields)
	present := func(name string) bool {
		b := tx.Bucket([]byte(name))
		if b == nil {
			return false
		}
		key, _ := b.Cursor().First()
		return key != nil
	}
	out.HasTasks, out.HasBudgets, out.HasAttempts = present("tasks"), present("budgets"), present("attempts")
	switch out.Floor {
	case "1", "2":
		if meta.Get([]byte(repositoryMembershipHead)) != nil || tx.Bucket([]byte(repositoryMembershipBucket)) != nil {
			return out, upgrade, ErrEvidenceIntegrity
		}
		for _, key := range []string{"protection_scope", "protection_source", "protection_instance", "protection_upgrade"} {
			if meta.Get([]byte(key)) != nil {
				return out, upgrade, ErrEvidenceIntegrity
			}
		}
		if req.ExpectedSource != "" {
			return out, upgrade, model.ErrVersionChanged
		}
		out.State = "legacy_unattributed"
	case "3", "4", chargeRepositoryFloor:
		var scope RepositoryScope
		if json.Unmarshal(fields["protection_scope"], &scope) != nil || json.Unmarshal(fields["protection_upgrade"], &upgrade) != nil {
			return out, upgrade, ErrEvidenceIntegrity
		}
		canonical, err := canonicalRepositoryScope(scope)
		if err != nil || hashJSON(canonical) != hashJSON(scope) {
			return out, upgrade, ErrEvidenceIntegrity
		}
		out.Source, out.Instance, out.Scope, out.ScopeHash = string(fields["protection_source"]), string(fields["protection_instance"]), &scope, hashJSON(scope)
		out.OriginObservationSHA256 = upgrade.ObservationSHA256
		out.State = "protected_header"
		if !repositoryUUID(out.Source) || !repositoryUUID(out.Instance) || upgrade.Source != out.Source || upgrade.ScopeHash != out.ScopeHash {
			return out, upgrade, ErrEvidenceIntegrity
		}
		if scope.ConfigID != req.ConfigID {
			return out, upgrade, model.ErrIdentityChanged
		}
		if req.ExpectedSource != "" && req.ExpectedSource != out.Source {
			return out, upgrade, model.ErrVersionChanged
		}
		_, chain, err := readRepositoryMembershipTx(ctx, tx, scope, out.Source, out.membershipFloor(), upgrade)
		if err != nil {
			return out, upgrade, err
		}
		if len(chain) > 0 {
			members := chain[len(chain)-1].Scope
			out.Membership, out.MembershipHash, out.MembershipRevision = &members, hashJSON(members), uint64(len(chain))
		}
	default:
		return out, upgrade, ErrEvidenceIntegrity
	}
	if !ValidRepositoryBootstrap(req, out) {
		return out, upgrade, ErrEvidenceIntegrity
	}
	return out, upgrade, ctx.Err()
}

func ValidRepositoryBootstrap(req RepositoryBootstrapRequest, out RepositoryBootstrap) bool {
	if out.OriginObservationSHA256 != "" && !repositoryHash(out.OriginObservationSHA256) {
		return false
	}
	if out.FileIdentity != "" && !repositoryHash(out.FileIdentity) {
		return false
	}
	if !validBootstrapRequest(req) || out.SchemaVersion != 1 || out.Root != req.Root || out.Fence != req.Fence || out.Revision == 0 || !repositoryHash(out.HeaderSHA256) {
		return false
	}
	if out.Floor == chargeRepositoryFloor {
		if !repositoryUUID(out.ChargeInstallation) || out.ChargeBaseFloor != "3" && out.ChargeBaseFloor != "4" {
			return false
		}
	} else if out.ChargeInstallation != "" || out.ChargeBaseFloor != "" {
		return false
	}
	if out.Floor == "1" || out.Floor == "2" {
		return out.State == "legacy_unattributed" && req.ExpectedSource == "" && out.Scope == nil && out.Source == "" && out.Instance == "" && out.ScopeHash == "" && out.Membership == nil && out.MembershipHash == "" && out.MembershipRevision == 0 && out.OriginObservationSHA256 == ""
	}
	if !isProtectedRepositoryFloor(out.Floor) || out.State != "protected_header" || out.Scope == nil || !repositoryUUID(out.Source) || !repositoryUUID(out.Instance) || out.Scope.ConfigID != req.ConfigID || out.ScopeHash != hashJSON(*out.Scope) || req.ExpectedSource != "" && req.ExpectedSource != out.Source {
		return false
	}
	canonical, err := canonicalRepositoryScope(*out.Scope)
	if err != nil || hashJSON(canonical) != hashJSON(*out.Scope) {
		return false
	}
	if out.membershipFloor() == "3" {
		return !scopeNeedsMembership(*out.Scope) && out.Membership == nil && out.MembershipHash == "" && out.MembershipRevision == 0
	}
	if out.Membership == nil || out.MembershipRevision == 0 || out.MembershipHash != hashJSON(*out.Membership) || !scopeContainsMembers(*out.Membership, *out.Scope) {
		return false
	}
	canonical, err = canonicalRepositoryScope(*out.Membership)
	return err == nil && hashJSON(canonical) == hashJSON(*out.Membership)
}

func dereferenceScope(scope *RepositoryScope) RepositoryScope {
	if scope == nil {
		return RepositoryScope{}
	}
	return *scope
}

func (out RepositoryBootstrap) membershipFloor() string {
	if out.Floor == chargeRepositoryFloor {
		return out.ChargeBaseFloor
	}
	return out.Floor
}
