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
	ExpectedSource string
	SpacePolicy    func(context.Context, string, int64) error
}
type RepositoryIdentity struct {
	Root      string          `json:"root"`
	Scope     RepositoryScope `json:"scope"`
	ScopeHash string          `json:"scope_hash"`
	Source    string          `json:"source"`
	Instance  string          `json:"instance"`
	Revision  uint64          `json:"revision"`
}
type repositoryUpgrade struct {
	SchemaVersion  int       `json:"schema_version"`
	Source         string    `json:"source"`
	BeforeSchema   string    `json:"before_schema"`
	BeforeRevision uint64    `json:"before_revision"`
	ScopeHash      string    `json:"scope_hash"`
	OriginalAbsent bool      `json:"original_absent"`
	Manifest       string    `json:"manifest,omitempty"`
	ManifestSHA256 string    `json:"manifest_sha256,omitempty"`
	At             time.Time `json:"at"`
}
type repositoryProtection struct {
	scope                    RepositoryScope
	domain, source, instance string
	upgrade                  repositoryUpgrade
}

func (r *Repository) checkFailureScope(scope FailureScope) error {
	if r.protection == nil {
		return nil
	}
	if scope.ConfigID == r.protection.scope.ConfigID {
		for _, account := range r.protection.scope.Accounts {
			if scope.ProfileID == account.ProfileID && scope.IdentityHash == account.IdentityHash {
				return nil
			}
		}
	}
	return model.ErrIdentityChanged
}

func (p *repositoryProtection) boundTarget(t model.AITarget) bool {
	known := false
	for _, a := range p.scope.Accounts {
		known = known || a.ProfileID == t.ProfileID
	}
	if !known {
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
	if !repositoryHash(scope.ConfigID) || len(scope.Accounts) == 0 {
		return scope, model.ErrIdentityChanged
	}
	scope.Accounts = append([]RepositoryAccount(nil), scope.Accounts...)
	sort.Slice(scope.Accounts, func(i, j int) bool { return scope.Accounts[i].ProfileID < scope.Accounts[j].ProfileID })
	for i, a := range scope.Accounts {
		if !repositoryUUID(string(a.ProfileID)) || a.IdentityHash == "" || len(a.IdentityHash) > 4096 || strings.TrimSpace(a.IdentityHash) != a.IdentityHash || strings.ContainsAny(a.IdentityHash, "\x00\r\n") || i > 0 && scope.Accounts[i-1].ProfileID == a.ProfileID {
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

// The caller must supply the complete historical roster before local ownership.
// Membership changes and native root discovery are separate coordinated work.
func OpenProtectedRepository(ctx context.Context, dir string, scope RepositoryScope, domain string, o RepositoryOptions) (*Repository, error) {
	scope, err := canonicalRepositoryScope(scope)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(domain) || o.ExpectedSource != "" && !repositoryUUID(o.ExpectedSource) {
		return nil, model.ErrIdentityChanged
	}
	p := &repositoryProtection{scope: scope, domain: filepath.Clean(domain), source: o.ExpectedSource, instance: uuid.NewString()}
	ctx, release, err := p.admit(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return openRepository(ctx, dir, p, o)
}
func (p *repositoryProtection) admit(ctx context.Context) (context.Context, func(), error) {
	ids := map[string]bool{}
	for _, a := range p.scope.Accounts {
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
		owned, done, err := platform.AdmitHistoryProtection(ctx, p.domain, id, true)
		if err != nil {
			release()
			return nil, nil, err
		}
		ctx = owned
		releases = append(releases, done)
	}
	return ctx, release, nil
}
func (r *Repository) AdmitHistoryReferences(ctx context.Context) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r.protection == nil {
		return ctx, func() {}, nil
	}
	return r.protection.admit(ctx)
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
	p := r.protection
	if p == nil {
		if v == "3" {
			return ErrRepositoryProtectionRequired
		}
		if v != "1" && v != "2" {
			return ErrEvidenceIntegrity
		}
		return nil
	}
	if v != "3" || string(m.Get([]byte("protection_source"))) != p.source || string(m.Get([]byte("protection_instance"))) != p.instance {
		return ErrEvidenceIntegrity
	}
	var scope RepositoryScope
	var upgrade repositoryUpgrade
	if aiGet(tx, "meta", "protection_scope", &scope) != nil || aiGet(tx, "meta", "protection_upgrade", &upgrade) != nil || hashJSON(scope) != hashJSON(p.scope) || upgrade != p.upgrade {
		return ErrEvidenceIntegrity
	}
	return nil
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
	accounts := map[model.ProfileID]string{}
	for _, a := range scope.Accounts {
		accounts[a.ProfileID] = a.IdentityHash
	}
	if b := tx.Bucket([]byte("failure_cursors")); b != nil {
		if err := b.ForEach(func(_, raw []byte) error {
			var c FailureCursor
			if json.Unmarshal(raw, &c) != nil {
				return ErrEvidenceIntegrity
			}
			if c.Scope.ConfigID != scope.ConfigID || accounts[c.Scope.ProfileID] != c.Scope.IdentityHash {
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
			if t.Target.ProfileID != "" && accounts[t.Target.ProfileID] == "" {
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
	existed, err := refuseOrphanedRepository(dir, o.ExpectedSource != "")
	if err != nil {
		return nil, err
	}
	if err = platform.EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, &bolt.Options{Timeout: 100 * time.Millisecond})
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	r := &Repository{db: db, dir: dir, protection: p}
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
		if version == "3" && p == nil {
			return ErrRepositoryProtectionRequired
		}
		if version != "1" && version != "2" && version != "3" {
			return ErrEvidenceIntegrity
		}
		if p == nil {
			if m.Get([]byte("protection_upgrade")) != nil || m.Get([]byte("protection_source")) != nil {
				return ErrEvidenceIntegrity
			}
			return nil
		}
		if version != "3" && (m.Get([]byte("protection_upgrade")) != nil || m.Get([]byte("protection_source")) != nil) {
			return ErrEvidenceIntegrity
		}
		if p.source != "" && string(m.Get([]byte("protection_source"))) != p.source {
			return model.ErrVersionChanged
		}
		if version == "3" {
			if !repositoryUUID(string(m.Get([]byte("protection_source")))) || !repositoryUUID(string(m.Get([]byte("protection_instance")))) {
				return ErrEvidenceIntegrity
			}
			var scope RepositoryScope
			if e := aiGet(tx, "meta", "protection_scope", &scope); e != nil {
				return errors.Join(ErrEvidenceIntegrity, e)
			}
			if hashJSON(scope) != hashJSON(p.scope) {
				return model.ErrIdentityChanged
			}
			p.source = string(m.Get([]byte("protection_source")))
			if e := aiGet(tx, "meta", "protection_upgrade", &p.upgrade); e != nil {
				return errors.Join(ErrEvidenceIntegrity, e)
			}
			if p.upgrade.Source != p.source {
				return ErrEvidenceIntegrity
			}
		}
		return validateRepositoryScopeTx(tx, p.scope)
	})
	if err != nil {
		return nil, err
	}
	if p != nil {
		if version != "3" {
			p.source = uuid.NewString()
			err = db.View(func(tx *bolt.Tx) error {
				p.upgrade = repositoryUpgrade{SchemaVersion: 1, Source: p.source, BeforeSchema: version, BeforeRevision: uint64(tx.ID()), ScopeHash: hashJSON(p.scope), OriginalAbsent: !existed, At: time.Now().UTC()}
				return nil
			})
			if err == nil && existed {
				p.upgrade.Manifest, p.upgrade.ManifestSHA256, err = r.backupProtection(ctx, o.SpacePolicy)
			}
		}
		if err == nil {
			err = verifyRepositoryUpgrade(ctx, dir, p.scope, p.upgrade)
		}
		if err != nil {
			return nil, err
		}
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		floor := "2"
		if p != nil {
			floor = "3"
		}
		if p != nil && version != "3" && uint64(tx.ID()) != p.upgrade.BeforeRevision+1 {
			return model.ErrVersionChanged
		}
		if err := initializeRepositoryTx(tx, floor); err != nil {
			return err
		}
		if p == nil {
			return nil
		}
		if err := aiPut(tx, "meta", "protection_scope", p.scope); err != nil {
			return err
		}
		if err := aiPut(tx, "meta", "protection_upgrade", p.upgrade); err != nil {
			return err
		}
		m := tx.Bucket([]byte("meta"))
		if err := m.Put([]byte("protection_source"), []byte(p.source)); err != nil {
			return err
		}
		return m.Put([]byte("protection_instance"), []byte(p.instance))
	})
	if err != nil {
		return nil, err
	}
	if err = platform.SecurePrivate(filepath.Join(dir, "ai.db"), false); err != nil {
		return nil, err
	}
	return r, nil
}
