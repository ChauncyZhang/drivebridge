package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func membershipIntegrityFixture(t *testing.T) (*Repository, RepositoryScope, RepositoryScope, string) {
	t.Helper()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	genesis := repositoryProtectionScope()
	r, err := OpenProtectedRepository(context.Background(), dir, genesis, domain, RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, r.Close())
	members := genesis
	members.Accounts = append(append([]RepositoryAccount(nil), genesis.Accounts...), RepositoryAccount{ProfileID: genesis.Accounts[0].ProfileID, IdentityHash: "new-member"})
	r, err = OpenProtectedRepository(context.Background(), dir, members, domain, RepositoryOptions{})
	require.NoError(t, err)
	return r, genesis, members, domain
}

func TestAIRepositoryMembershipRejectsMissingRewoundOrRehashedEvidence(t *testing.T) {
	for _, damage := range []string{"lost_head", "lost_record", "bad_record", "rewound_floor", "extra_record", "dropped_member", "revision", "genesis_hash", "backup_scope_hash", "backup_bytes"} {
		t.Run(damage, func(t *testing.T) {
			r, genesis, members, domain := membershipIntegrityFixture(t)
			dir := r.dir
			head := r.protection.memberHead
			record := *r.protection.proposedMember
			source := r.protection.source
			require.NoError(t, r.Close())
			if damage == "backup_bytes" {
				path := filepath.Join(filepath.Dir(filepath.Join(dir, filepath.FromSlash(record.Snapshot.Manifest))), "ai.db")
				require.NoError(t, os.WriteFile(path, []byte("damaged original pre-membership snapshot"), 0600))
			} else {
				db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, nil)
				require.NoError(t, err)
				require.NoError(t, db.Update(func(tx *bolt.Tx) error {
					meta, b := tx.Bucket([]byte("meta")), tx.Bucket([]byte(repositoryMembershipBucket))
					switch damage {
					case "lost_head":
						return meta.Delete([]byte(repositoryMembershipHead))
					case "lost_record":
						return b.Delete([]byte(head))
					case "bad_record":
						return b.Put([]byte(head), []byte(`{}`))
					case "rewound_floor":
						return meta.Put([]byte("schema_version"), []byte("3"))
					case "extra_record":
						raw := []byte(`{"unattributed":"original"}`)
						return b.Put([]byte(hashBytes(raw)), raw)
					case "dropped_member":
						record.Scope = genesis
					case "revision":
						record.Revision++
					case "genesis_hash":
						record.GenesisScopeHash = hashBytes([]byte("foreign genesis"))
					case "backup_scope_hash":
						record.Snapshot.ScopeHash = hashBytes([]byte("foreign snapshot scope"))
					}
					raw, err := json.Marshal(record)
					if err != nil {
						return err
					}
					if err = b.Delete([]byte(head)); err != nil {
						return err
					}
					key := hashBytes(raw)
					if err = b.Put([]byte(key), raw); err != nil {
						return err
					}
					return meta.Put([]byte(repositoryMembershipHead), []byte(key))
				}))
				require.NoError(t, db.Close())
			}
			before := bootstrapTree(t, dir)
			r, err := OpenProtectedRepository(context.Background(), dir, members, domain, RepositoryOptions{ExpectedSource: source})
			if r != nil {
				r.Close()
			}
			require.Error(t, err)
			require.Equal(t, before, bootstrapTree(t, dir), "damaged membership cannot be silently replaced or rebased")
			req := bootstrapRequest(dir)
			req.ExpectedSource = source
			out, err := ReadRepositoryBootstrap(context.Background(), req)
			require.Error(t, err)
			require.Equal(t, RepositoryBootstrap{}, out)
			require.Equal(t, before, bootstrapTree(t, dir))
		})
	}
}

func TestAIRepositoryMembershipDamagedLiveChainRejectsReferenceAndBudgetWrites(t *testing.T) {
	r, _, _, _ := membershipIntegrityFixture(t)
	defer r.Close()
	original := historicalOriginalRows(t, r)
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(repositoryMembershipBucket)).Put([]byte(r.protection.memberHead), []byte(`{}`))
	}))
	before := bootstrapTree(t, r.dir)
	_, err := r.ReserveCall(context.Background(), "new-cycle", "diagnose", config.DefaultAISettings().Budgets, time.Now())
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	_, err = r.PutArtifact(context.Background(), []byte("must not publish"))
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.Equal(t, original, historicalOriginalRows(t, r))
	require.Equal(t, before, bootstrapTree(t, r.dir))
}

func TestAIRepositoryMembershipInterruptedSnapshotKeepsOriginalDatabase(t *testing.T) {
	for _, fault := range []string{"space", "cancel"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			scope := repositoryProtectionScope()
			r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			header, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.NoError(t, r.Close())
			before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			scope.Accounts = append(scope.Accounts, RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-member"})
			interrupted := false
			policy := func(context.Context, string, int64) error {
				paths, _ := filepath.Glob(filepath.Join(dir, "upgrades", "*", "ai.db"))
				for _, path := range paths {
					if info, err := os.Stat(path); err == nil && info.Size() > 0 {
						interrupted = true
						if fault == "cancel" {
							cancel()
							return ctx.Err()
						}
						return ErrRepositorySpace
					}
				}
				return nil
			}
			r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: header.Source, SpacePolicy: policy})
			if r != nil {
				r.Close()
			}
			require.True(t, interrupted, "failure must follow actual original snapshot bytes")
			if fault == "space" {
				require.ErrorIs(t, err, ErrRepositorySpace)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			entries, err := os.ReadDir(filepath.Join(dir, "upgrades"))
			require.NoError(t, err)
			require.Empty(t, entries, "only incomplete owned snapshot is removed")
		})
	}
}
