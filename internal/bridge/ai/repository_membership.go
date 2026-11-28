package ai

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const repositoryMembershipBucket = "protection_membership"
const repositoryMembershipHead = "protection_membership_head"
const maxRepositoryMembershipRecords = 100000

// The genesis scope remains immutable. Membership only adds proven historical
// pairs; observations of disappearance never retire an account or its references.
type repositoryMembership struct {
	SchemaVersion    int               `json:"schema_version"`
	Source           string            `json:"source"`
	GenesisScopeHash string            `json:"genesis_scope_hash"`
	Revision         uint64            `json:"revision"`
	Previous         string            `json:"previous,omitempty"`
	Scope            RepositoryScope   `json:"scope"`
	Snapshot         repositoryUpgrade `json:"snapshot"`
	BeforeInstance   string            `json:"before_instance,omitempty"`
}

func scopeContainsMembers(all, before RepositoryScope) bool {
	if all.ConfigID != before.ConfigID {
		return false
	}
	pairs := map[RepositoryAccount]bool{}
	for _, a := range all.Accounts {
		pairs[a] = true
	}
	for _, a := range before.Accounts {
		if !pairs[a] {
			return false
		}
	}
	return true
}

func scopeNeedsMembership(scope RepositoryScope) bool {
	if len(scope.Accounts) == 0 {
		return true
	}
	for i := 1; i < len(scope.Accounts); i++ {
		if scope.Accounts[i-1].ProfileID == scope.Accounts[i].ProfileID {
			return true
		}
	}
	return false
}

// Records are content addressed and connected to the original source/genesis.
// Readonly validation does not admit writers or verify complete external refs.
func readRepositoryMembershipTx(ctx context.Context, tx *bolt.Tx, genesis RepositoryScope, source, floor string, upgrade repositoryUpgrade) (string, []repositoryMembership, error) {
	m := tx.Bucket([]byte("meta"))
	b := tx.Bucket([]byte(repositoryMembershipBucket))
	head := string(m.Get([]byte(repositoryMembershipHead)))
	if floor == "3" {
		if head != "" || m.Get([]byte(repositoryMembershipHead)) != nil || b != nil || scopeNeedsMembership(genesis) {
			return "", nil, ErrEvidenceIntegrity
		}
		return "", nil, nil
	}
	if floor != "4" || !repositoryHash(head) || b == nil {
		return "", nil, ErrEvidenceIntegrity
	}
	seen := map[string]bool{}
	var reverse []repositoryMembership
	for key := head; key != ""; {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		if seen[key] || len(seen) >= maxRepositoryMembershipRecords {
			return "", nil, ErrEvidenceIntegrity
		}
		seen[key] = true
		raw := b.Get([]byte(key))
		var record repositoryMembership
		if hashBytes(raw) != key || json.Unmarshal(raw, &record) != nil || record.SchemaVersion != 1 || record.Source != source || record.GenesisScopeHash != hashJSON(genesis) || record.Revision == 0 || record.Previous != "" && !repositoryHash(record.Previous) {
			return "", nil, ErrEvidenceIntegrity
		}
		canonical, err := canonicalRepositoryScope(record.Scope)
		if err != nil || hashJSON(canonical) != hashJSON(record.Scope) || !scopeContainsMembers(record.Scope, genesis) {
			return "", nil, ErrEvidenceIntegrity
		}
		reverse = append(reverse, record)
		key = record.Previous
	}
	if b.Stats().KeyN != len(reverse) {
		return "", nil, ErrEvidenceIntegrity
	}
	chain := make([]repositoryMembership, len(reverse))
	prior := genesis
	for i := range reverse {
		r := reverse[len(reverse)-1-i]
		if r.Revision != uint64(i+1) || !scopeContainsMembers(r.Scope, prior) || r.Snapshot.Source != source || r.Snapshot.ScopeHash != hashJSON(genesis) {
			return "", nil, ErrEvidenceIntegrity
		}
		if r.Snapshot.BeforeSchema == "3" || r.Snapshot.BeforeSchema == "4" {
			if r.Snapshot.OriginalAbsent || !repositoryUUID(r.BeforeInstance) || r.Snapshot.BeforeSchema == "3" && i != 0 || r.Snapshot.BeforeSchema == "4" && i == 0 || hashJSON(r.Scope) == hashJSON(prior) {
				return "", nil, ErrEvidenceIntegrity
			}
		} else if i != 0 || r.BeforeInstance != "" || r.Snapshot != upgrade || hashJSON(r.Scope) != hashJSON(genesis) {
			return "", nil, ErrEvidenceIntegrity
		}
		chain[i], prior = r, r.Scope
	}
	return head, chain, nil
}

func verifyRepositoryMembership(ctx context.Context, dir string, genesis RepositoryScope, chain []repositoryMembership) error {
	for _, r := range chain {
		if err := verifyRepositorySnapshot(ctx, dir, genesis, r.Snapshot, true); err != nil {
			return err
		}
		if r.Snapshot.BeforeSchema != "3" && r.Snapshot.BeforeSchema != "4" {
			continue
		}
		backup := filepath.Join(dir, filepath.FromSlash(r.Snapshot.Manifest))
		db, err := bolt.Open(filepath.Join(filepath.Dir(backup), "ai.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: 100 * time.Millisecond})
		if err != nil {
			return errors.Join(ErrEvidenceIntegrity, err)
		}
		err = db.View(func(tx *bolt.Tx) error {
			m := tx.Bucket([]byte("meta"))
			if m == nil || string(m.Get([]byte("protection_source"))) != r.Source || string(m.Get([]byte("protection_instance"))) != r.BeforeInstance || string(m.Get([]byte(repositoryMembershipHead))) != r.Previous {
				return ErrEvidenceIntegrity
			}
			var scope RepositoryScope
			if json.Unmarshal(m.Get([]byte("protection_scope")), &scope) != nil || hashJSON(scope) != hashJSON(genesis) {
				return ErrEvidenceIntegrity
			}
			return ctx.Err()
		})
		err = errors.Join(err, db.Close())
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) prepareMembership(ctx context.Context, version string, o RepositoryOptions) error {
	p := r.protection
	if p.floor != "4" || hashJSON(p.members) == hashJSON(p.currentMembers) && p.memberHead != "" {
		return nil
	}
	if len(p.memberChain) >= maxRepositoryMembershipRecords {
		return ErrEvidenceIntegrity
	}
	record := repositoryMembership{SchemaVersion: 1, Source: p.source, GenesisScopeHash: hashJSON(p.scope), Revision: uint64(len(p.memberChain) + 1), Previous: p.memberHead, Scope: p.members, Snapshot: p.upgrade}
	if version == "3" || version == "4" {
		err := r.db.View(func(tx *bolt.Tx) error {
			record.Snapshot = repositoryUpgrade{SchemaVersion: 1, Source: p.source, BeforeSchema: version, BeforeRevision: uint64(tx.ID()), ScopeHash: hashJSON(p.scope), At: time.Now().UTC(), ObservationSHA256: r.observationHash()}
			record.BeforeInstance = string(tx.Bucket([]byte("meta")).Get([]byte("protection_instance")))
			return ctx.Err()
		})
		if err != nil {
			return err
		}
		copyProtection := *p
		copyProtection.upgrade = record.Snapshot
		copyRepository := &Repository{db: r.db, dir: r.dir, protection: &copyProtection, expectedBootstrap: r.expectedBootstrap, fileIdentity: r.fileIdentity, fileInfo: r.fileInfo}
		var errBackup error
		record.Snapshot.Manifest, record.Snapshot.ManifestSHA256, errBackup = copyRepository.backupProtection(ctx, o.SpacePolicy)
		if errBackup != nil {
			return errBackup
		}
	}
	if err := verifyRepositoryMembership(ctx, r.dir, p.scope, []repositoryMembership{record}); err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	p.memberHead, p.proposedMember, p.proposedMemberRaw = hashBytes(raw), &record, raw
	p.memberChain = append(p.memberChain, record)
	return nil
}

func (p *repositoryProtection) loadMembershipTx(ctx context.Context, tx *bolt.Tx, version string, requested RepositoryScope) error {
	genesis, err := canonicalRepositoryScope(p.scope)
	if err != nil || hashJSON(genesis) != hashJSON(p.scope) || requested.ConfigID != genesis.ConfigID {
		return model.ErrIdentityChanged
	}
	head, chain, err := readRepositoryMembershipTx(ctx, tx, p.scope, p.source, version, p.upgrade)
	if err != nil {
		return err
	}
	current := p.scope
	if len(chain) > 0 {
		current = chain[len(chain)-1].Scope
	}
	if !scopeContainsMembers(requested, current) {
		return model.ErrIdentityChanged
	}
	p.currentMembers, p.members, p.memberHead, p.memberChain, p.floor = current, requested, head, chain, version
	if hashJSON(requested) != hashJSON(current) {
		p.floor = "4"
	}
	return nil
}

func (p *repositoryProtection) checkMembershipTx(tx *bolt.Tx) error {
	head, chain, err := readRepositoryMembershipTx(context.Background(), tx, p.scope, p.source, p.floor, p.upgrade)
	if err != nil {
		return err
	}
	if head != p.memberHead || hashJSON(chain) != hashJSON(p.memberChain) {
		return ErrEvidenceIntegrity
	}
	return nil
}
