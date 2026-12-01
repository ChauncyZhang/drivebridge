package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

var ErrRepositoryProtectionRequired = errors.New("AI repository requires protection protocol")

type RepositoryAccount struct {
	ProfileID    model.ProfileID `json:"profile_id"`
	IdentityHash string          `json:"identity_hash"`
}
type RepositoryScope struct {
	ConfigID string              `json:"config_id"`
	Accounts []RepositoryAccount `json:"accounts"`
}
type RepositoryOptions struct {
	ExpectedSource     string
	ChargeInstallation string
	ExpectedBootstrap  *RepositoryBootstrap
	SpacePolicy        func(context.Context, string, int64) error
	observedConfigID   string
}
type RepositoryIdentity struct {
	Root               string           `json:"root"`
	Scope              RepositoryScope  `json:"scope"`
	ScopeHash          string           `json:"scope_hash"`
	Source             string           `json:"source"`
	Instance           string           `json:"instance"`
	Revision           uint64           `json:"revision"`
	Membership         *RepositoryScope `json:"membership,omitempty"`
	MembershipHash     string           `json:"membership_hash,omitempty"`
	MembershipRevision uint64           `json:"membership_revision,omitempty"`
}
type repositoryUpgrade struct {
	SchemaVersion     int       `json:"schema_version"`
	Source            string    `json:"source"`
	BeforeSchema      string    `json:"before_schema"`
	BeforeRevision    uint64    `json:"before_revision"`
	ScopeHash         string    `json:"scope_hash"`
	OriginalAbsent    bool      `json:"original_absent"`
	Manifest          string    `json:"manifest,omitempty"`
	ManifestSHA256    string    `json:"manifest_sha256,omitempty"`
	At                time.Time `json:"at"`
	ObservationSHA256 string    `json:"observation_sha256,omitempty"`
}
type repositoryProtection struct {
	scope                    RepositoryScope
	domain, source, instance string
	upgrade                  repositoryUpgrade
	members, currentMembers  RepositoryScope
	floor, memberHead        string
	memberChain              []repositoryMembership
	proposedMember           *repositoryMembership
	proposedMemberRaw        []byte
	chargeFence              *repositoryChargeFence
}

func (r *Repository) checkFailureScope(scope FailureScope) error {
	if r.protection == nil {
		return nil
	}
	if scope.ConfigID == r.protection.scope.ConfigID {
		for _, account := range r.protection.members.Accounts {
			if scope.ProfileID == account.ProfileID && scope.IdentityHash == account.IdentityHash {
				return nil
			}
		}
	}
	return model.ErrIdentityChanged
}

func (p *repositoryProtection) boundTarget(t model.AITarget) bool {
	known := 0
	for _, a := range p.members.Accounts {
		if a.ProfileID == t.ProfileID {
			known++
		}
	}
	// A profile shared by multiple historical account epochs is not an account
	// selection. Original-owner adoption must supply its separately verified fact.
	if known != 1 {
		return false
	}
	switch t.Type {
	case "file_entry", "directory_entry":
		return t.MountID != "" && t.EntryID != ""
	case "namespace_op":
		return t.MountID != "" && t.NamespaceID != ""
	case "profile_history":
		return t.MountID == "" && t.EntryID == "" && t.RepositoryID != ""
	}
	return false
}

func canonicalRepositoryScope(scope RepositoryScope) (RepositoryScope, error) {
	if !repositoryHash(scope.ConfigID) {
		return scope, model.ErrIdentityChanged
	}
	scope.Accounts = append([]RepositoryAccount(nil), scope.Accounts...)
	sort.Slice(scope.Accounts, func(i, j int) bool {
		if scope.Accounts[i].ProfileID == scope.Accounts[j].ProfileID {
			return scope.Accounts[i].IdentityHash < scope.Accounts[j].IdentityHash
		}
		return scope.Accounts[i].ProfileID < scope.Accounts[j].ProfileID
	})
	for i, a := range scope.Accounts {
		if !repositoryUUID(string(a.ProfileID)) || a.IdentityHash == "" || len(a.IdentityHash) > 4096 || strings.TrimSpace(a.IdentityHash) != a.IdentityHash || strings.ContainsAny(a.IdentityHash, "\x00\r\n") || i > 0 && scope.Accounts[i-1] == a {
			return scope, model.ErrIdentityChanged
		}
	}
	return scope, nil
}
func repositoryUUID(id string) bool {
	u, e := uuid.Parse(id)
	return e == nil && u != uuid.Nil && u.String() == id
}
func repositoryHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, b := range s {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

// The caller supplies the complete verified historical roster before local
// ownership. Additions retain immutable genesis; retirement is not inferred.
// Native global root discovery and original-owner adoption remain coordinated work.
func OpenProtectedRepository(ctx context.Context, dir string, scope RepositoryScope, domain string, o RepositoryOptions) (*Repository, error) {
	scope, err := canonicalRepositoryScope(scope)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(domain) || o.ExpectedSource != "" && !repositoryUUID(o.ExpectedSource) || o.ChargeInstallation != "" && !repositoryUUID(o.ChargeInstallation) {
		return nil, model.ErrIdentityChanged
	}
	o, err = bindExpectedBootstrap(dir, scope.ConfigID, o)
	if err != nil {
		return nil, err
	}
	p := &repositoryProtection{scope: scope, members: scope, currentMembers: scope, floor: "3", domain: filepath.Clean(domain), source: o.ExpectedSource, instance: uuid.NewString()}
	if scopeNeedsMembership(scope) {
		p.floor = "4"
	}
	ctx, release, err := p.admit(ctx, true)
	if err != nil {
		return nil, err
	}
	defer release()
	return openRepository(ctx, dir, p, o)
}
func (p *repositoryProtection) admit(ctx context.Context, sharedAccounts bool) (context.Context, func(), error) {
	ids := map[string]bool{}
	for _, a := range p.members.Accounts {
		ids[a.IdentityHash] = true
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, id := range ordered {
		owned, done, err := platform.AdmitHistoryProtection(ctx, p.domain, id, sharedAccounts)
		if err != nil {
			release()
			return nil, nil, err
		}
		ctx = owned
		releases = append(releases, done)
	}
	owned, done, err := platform.AdmitAIRepositoryProtection(ctx, p.domain, p.scope.ConfigID, true)
	if err != nil {
		release()
		return nil, nil, err
	}
	ctx = owned
	releases = append(releases, done)
	return ctx, release, nil
}
func (r *Repository) AdmitHistoryReferences(ctx context.Context) (context.Context, func(), error) {
	return r.admitHistoryReferences(ctx, true)
}

// AdmitCaptureReferences keeps mutable draft and bundle-owner records stable
// through the read-only Worker proof and the local AI task transaction.
func (r *Repository) AdmitCaptureReferences(ctx context.Context) (context.Context, func(), error) {
	return r.admitHistoryReferences(ctx, false)
}

func (r *Repository) admitHistoryReferences(ctx context.Context, sharedAccounts bool) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r.protection == nil {
		return ctx, func() {}, nil
	}
	return r.protection.admit(ctx, sharedAccounts)
}
func (r *Repository) update(ctx context.Context, fn func(*bolt.Tx) error) error {
	ctx, release, err := r.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return r.db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.checkProtectionTx(tx); err != nil {
			return err
		}
		return fn(tx)
	})
}
func (r *Repository) view(ctx context.Context, fn func(*bolt.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.View(func(tx *bolt.Tx) error {
		if err := r.checkProtectionTx(tx); err != nil {
			return err
		}
		return fn(tx)
	})
}
func (r *Repository) checkProtectionTx(tx *bolt.Tx) error {
	m := tx.Bucket([]byte("meta"))
	if m == nil {
		return ErrEvidenceIntegrity
	}
	v := string(m.Get([]byte("schema_version")))
	fence, err := readRepositoryChargeFence(tx)
	if err != nil {
		return err
	}
	p := r.protection
	if p == nil {
		if isProtectedRepositoryFloor(v) {
			return ErrRepositoryProtectionRequired
		}
		if v != "1" && v != "2" {
			return ErrEvidenceIntegrity
		}
		return nil
	}
	if fence != nil {
		v = fence.BaseFloor
	}
	if (fence == nil) != (p.chargeFence == nil) || fence != nil && *fence != *p.chargeFence ||
		v != p.floor || string(m.Get([]byte("protection_source"))) != p.source || string(m.Get([]byte("protection_instance"))) != p.instance {
		return ErrEvidenceIntegrity
	}
	var scope RepositoryScope
	var upgrade repositoryUpgrade
	if aiGet(tx, "meta", "protection_scope", &scope) != nil || aiGet(tx, "meta", "protection_upgrade", &upgrade) != nil || hashJSON(scope) != hashJSON(p.scope) || upgrade != p.upgrade {
		return ErrEvidenceIntegrity
	}
	return p.checkMembershipTx(tx)
}

// Identity is a read-only protocol header, not a complete reference snapshot.
// The final coordinator must still obtain the full typed protection projection.
func (r *Repository) ProtectionIdentity(ctx context.Context) (out RepositoryIdentity, err error) {
	if r.protection == nil {
		return out, ErrRepositoryProtectionRequired
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		p := r.protection
		out = RepositoryIdentity{Root: r.dir, Scope: p.scope, ScopeHash: hashJSON(p.scope), Source: p.source, Instance: p.instance, Revision: uint64(tx.ID())}
		out.Scope.Accounts = append([]RepositoryAccount(nil), p.scope.Accounts...)
		if p.floor == "4" {
			members := p.members
			members.Accounts = append([]RepositoryAccount(nil), members.Accounts...)
			out.Membership, out.MembershipHash, out.MembershipRevision = &members, hashJSON(members), uint64(len(p.memberChain))
		}
		return nil
	})
	return
}

func refuseOrphanedRepository(dir string, expected bool) (bool, error) {
	path := filepath.Join(dir, "ai.db")
	if err := platform.CheckNoSymlinks(path); err != nil {
		return false, err
	}
	info, err := os.Stat(path)
	if err == nil && info.Size() > 0 {
		if !info.Mode().IsRegular() {
			return false, ErrEvidenceIntegrity
		}
		return true, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if expected {
		return false, ErrEvidenceIntegrity
	}
	for _, name := range []string{"artifacts", "upgrades", "endpoint.json", "control.key"} {
		if _, e := os.Lstat(filepath.Join(dir, name)); e == nil {
			return false, ErrEvidenceIntegrity
		} else if !os.IsNotExist(e) {
			return false, e
		}
	}
	return false, nil
}
func validateRepositoryScopeTx(tx *bolt.Tx, scope RepositoryScope) error {
	accounts := map[RepositoryAccount]bool{}
	profiles := map[model.ProfileID]bool{}
	for _, a := range scope.Accounts {
		accounts[a] = true
		profiles[a.ProfileID] = true
	}
	if b := tx.Bucket([]byte("failure_cursors")); b != nil {
		if err := b.ForEach(func(_, raw []byte) error {
			var c FailureCursor
			if json.Unmarshal(raw, &c) != nil {
				return ErrEvidenceIntegrity
			}
			if c.Scope.ConfigID != scope.ConfigID || !accounts[RepositoryAccount{ProfileID: c.Scope.ProfileID, IdentityHash: c.Scope.IdentityHash}] {
				return model.ErrIdentityChanged
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if b := tx.Bucket([]byte("tasks")); b != nil {
		return b.ForEach(func(_, raw []byte) error {
			var t Task
			if json.Unmarshal(raw, &t) != nil {
				return ErrEvidenceIntegrity
			}
			if t.Target.ProfileID != "" && !profiles[t.Target.ProfileID] {
				return model.ErrIdentityChanged
			}
			return nil
		})
	}
	return nil
}
func openRepository(ctx context.Context, dir string, p *repositoryProtection, o RepositoryOptions) (result *Repository, err error) {
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, model.ErrIdentityChanged
	}
	if err = platform.CheckNoSymlinks(dir); err != nil {
		return nil, err
	}
	existed, err := refuseOrphanedRepository(dir, o.ExpectedSource != "" || o.ExpectedBootstrap != nil)
	if err != nil {
		return nil, err
	}
	if err = platform.EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	var openedInfo os.FileInfo
	var openedIdentity string
	db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, &bolt.Options{Timeout: 100 * time.Millisecond, OpenFile: func(name string, flags int, mode os.FileMode) (*os.File, error) {
		if existed {
			flags &^= os.O_CREATE
		}
		f, e := os.OpenFile(name, flags, mode)
		if e != nil {
			return nil, e
		}
		openedInfo, e = f.Stat()
		if e == nil {
			openedIdentity, e = repositoryFileIdentity(f)
		}
		if e == nil && o.ExpectedBootstrap != nil && openedIdentity != o.ExpectedBootstrap.FileIdentity {
			e = model.ErrVersionChanged
		}
		if e != nil {
			return nil, errors.Join(e, f.Close())
		}
		return f, nil
	}})
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	r := &Repository{db: db, dir: dir, protection: p, fileIdentity: openedIdentity, fileInfo: openedInfo, expectedBootstrap: o.ExpectedBootstrap}
	if err = r.checkObservedOriginal(ctx, o.observedConfigID); err != nil {
		return nil, err
	}
	version := ""
	err = db.View(func(tx *bolt.Tx) error {
		m := tx.Bucket([]byte("meta"))
		if m == nil {
			if existed {
				return ErrEvidenceIntegrity
			}
			return nil
		}
		version = string(m.Get([]byte("schema_version")))
		fence, err := readRepositoryChargeFence(tx)
		if err != nil {
			return err
		}
		if isProtectedRepositoryFloor(version) && p == nil {
			return ErrRepositoryProtectionRequired
		}
		if version != "1" && version != "2" && !isProtectedRepositoryFloor(version) {
			return ErrEvidenceIntegrity
		}
		if p == nil {
			if m.Get([]byte("protection_upgrade")) != nil || m.Get([]byte("protection_source")) != nil {
				return ErrEvidenceIntegrity
			}
			return nil
		}
		if !isProtectedRepositoryFloor(version) && (m.Get([]byte("protection_upgrade")) != nil || m.Get([]byte("protection_source")) != nil || m.Get([]byte(repositoryMembershipHead)) != nil || tx.Bucket([]byte(repositoryMembershipBucket)) != nil) {
			return ErrEvidenceIntegrity
		}
		if p.source != "" && string(m.Get([]byte("protection_source"))) != p.source {
			return model.ErrVersionChanged
		}
		if isProtectedRepositoryFloor(version) {
			baseFloor := version
			if fence != nil {
				if o.ChargeInstallation == "" {
					return ErrRepositoryProtectionRequired
				}
				if o.ChargeInstallation != fence.Installation {
					return model.ErrIdentityChanged
				}
				p.chargeFence = fence
				baseFloor = fence.BaseFloor
			}
			if !repositoryUUID(string(m.Get([]byte("protection_source")))) || !repositoryUUID(string(m.Get([]byte("protection_instance")))) {
				return ErrEvidenceIntegrity
			}
			var scope RepositoryScope
			if e := aiGet(tx, "meta", "protection_scope", &scope); e != nil {
				return errors.Join(ErrEvidenceIntegrity, e)
			}
			requested := p.members
			p.scope = scope
			p.source = string(m.Get([]byte("protection_source")))
			if e := aiGet(tx, "meta", "protection_upgrade", &p.upgrade); e != nil {
				return errors.Join(ErrEvidenceIntegrity, e)
			}
			if p.upgrade.Source != p.source {
				return ErrEvidenceIntegrity
			}
			if err := p.loadMembershipTx(ctx, tx, baseFloor, requested); err != nil {
				return err
			}
		}
		return validateRepositoryScopeTx(tx, p.members)
	})
	if err != nil {
		return nil, err
	}
	if p != nil {
		if !isProtectedRepositoryFloor(version) {
			// Original floor3 writers reserialize the genesis upgrade and erase
			// unknown proof fields. Existing floor4 excludes those writers.
			if o.ExpectedBootstrap != nil {
				p.floor = "4"
			}
			p.source = uuid.NewString()
			err = db.View(func(tx *bolt.Tx) error {
				p.upgrade = repositoryUpgrade{SchemaVersion: 1, Source: p.source, BeforeSchema: version, BeforeRevision: uint64(tx.ID()), ScopeHash: hashJSON(p.scope), OriginalAbsent: !existed, At: time.Now().UTC(), ObservationSHA256: r.observationHash()}
				return nil
			})
			if err == nil && existed {
				p.upgrade.Manifest, p.upgrade.ManifestSHA256, err = r.backupProtection(ctx, o.SpacePolicy)
			}
		}
		if err == nil {
			err = verifyRepositoryUpgrade(ctx, dir, p.scope, p.upgrade)
		}
		if err == nil {
			err = verifyRepositoryMembership(ctx, dir, p.scope, p.memberChain)
		}
		if err == nil {
			err = r.prepareMembership(ctx, version, o)
		}
		if err == nil {
			err = r.prepareChargeFence(ctx, version, o)
		}
		if err != nil {
			return nil, err
		}
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.checkObservedFile(); err != nil {
			return err
		}
		floor := "2"
		if p != nil {
			floor = p.floor
			if p.chargeFence != nil {
				floor = chargeRepositoryFloor
			}
		}
		if p != nil && !isProtectedRepositoryFloor(version) && uint64(tx.ID()) != p.upgrade.BeforeRevision+1 {
			return model.ErrVersionChanged
		}
		if p != nil && p.proposedMember != nil && uint64(tx.ID()) != p.proposedMember.Snapshot.BeforeRevision+1 {
			return model.ErrVersionChanged
		}
		if err := initializeRepositoryTx(tx, floor); err != nil {
			return err
		}
		if p == nil {
			return nil
		}
		if !isProtectedRepositoryFloor(version) {
			if err := aiPut(tx, "meta", "protection_scope", p.scope); err != nil {
				return err
			}
			if err := aiPut(tx, "meta", "protection_upgrade", p.upgrade); err != nil {
				return err
			}
		}
		if p.chargeFence != nil {
			if _, err := tx.CreateBucketIfNotExists([]byte(originalEntryAliasesBucket)); err != nil {
				return err
			}
			if _, err := tx.CreateBucketIfNotExists([]byte(nativeTaskAdmissionBucket)); err != nil {
				return err
			}
			if err := aiPut(tx, "meta", repositoryChargeFenceKey, *p.chargeFence); err != nil {
				return err
			}
		}
		m := tx.Bucket([]byte("meta"))
		if p.proposedMember != nil {
			b, err := tx.CreateBucketIfNotExists([]byte(repositoryMembershipBucket))
			if err != nil {
				return err
			}
			if b.Get([]byte(p.memberHead)) != nil {
				return ErrEvidenceIntegrity
			}
			if err := b.Put([]byte(p.memberHead), p.proposedMemberRaw); err != nil {
				return err
			}
			if err := m.Put([]byte(repositoryMembershipHead), []byte(p.memberHead)); err != nil {
				return err
			}
		}
		if err := m.Put([]byte("protection_source"), []byte(p.source)); err != nil {
			return err
		}
		return m.Put([]byte("protection_instance"), []byte(p.instance))
	})
	if err != nil {
		return nil, err
	}
	if err = r.checkObservedFile(); err != nil {
		return nil, err
	}
	if err = platform.SecurePrivate(filepath.Join(dir, "ai.db"), false); err != nil {
		return nil, err
	}
	return r, nil
}
