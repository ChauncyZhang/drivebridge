package ai

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func legacyRepositoryForUpgrade(t *testing.T) (string, Task, string) {
	t.Helper()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	r, err := OpenRepository(dir)
	require.NoError(t, err)
	task, err := r.Enqueue(context.Background(), model.AITarget{MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}, "original", "input")
	require.NoError(t, err)
	artifact, err := r.PutArtifact(context.Background(), []byte("complete original artifact"))
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return dir, task, artifact
}

func TestProtectedAIRepositoryBackupSpaceFailurePreservesOriginal(t *testing.T) {
	dir, task, artifact := legacyRepositoryForUpgrade(t)
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	denied := errors.New("controlled insufficient original backup space")
	r, err := OpenProtectedRepository(context.Background(), dir, repositoryProtectionScope(), filepath.Join(filepath.Dir(dir), "domain"), RepositoryOptions{SpacePolicy: func(context.Context, string, int64) error { return denied }})
	if r != nil {
		r.Close()
	}
	require.ErrorIs(t, err, denied)
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after, "failed backup cannot migrate buckets/indexes/floor")
	legacy, err := OpenRepository(dir)
	require.NoError(t, err)
	defer legacy.Close()
	got, err := legacy.Task(context.Background(), task.ID)
	require.NoError(t, err)
	require.Equal(t, task, got)
	_, err = legacy.Artifact(context.Background(), artifact)
	require.NoError(t, err)
}

func TestProtectedAIRepositoryMidCopyFailureLeavesOriginalRetryable(t *testing.T) {
	for _, fault := range []string{"space", "canceled"} {
		t.Run(fault, func(t *testing.T) {
			dir, task, artifact := legacyRepositoryForUpgrade(t)
			before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			interrupted := false
			policy := func(ctx context.Context, _ string, _ int64) error {
				folders, e := os.ReadDir(filepath.Join(dir, "upgrades"))
				if e != nil && !os.IsNotExist(e) {
					return e
				}
				for _, folder := range folders {
					info, e := os.Stat(filepath.Join(dir, "upgrades", folder.Name(), "ai.db"))
					if e == nil && info.Size() > 0 {
						interrupted = true
						if fault == "canceled" {
							cancel()
							return ctx.Err()
						}
						return ErrRepositorySpace
					}
				}
				return nil
			}
			scope := repositoryProtectionScope()
			domain := filepath.Join(filepath.Dir(dir), "domain")
			r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{SpacePolicy: policy})
			if r != nil {
				r.Close()
			}
			if fault == "space" {
				require.ErrorIs(t, err, ErrRepositorySpace)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.True(t, interrupted, "fault must occur after actual recovery bytes were copied")
			after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			folders, err := os.ReadDir(filepath.Join(dir, "upgrades"))
			require.NoError(t, err)
			require.Empty(t, folders, "an incomplete own backup cannot become the recovery baseline")
			r, err = OpenProtectedRepository(context.Background(), dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			defer r.Close()
			got, err := r.Task(context.Background(), task.ID)
			require.NoError(t, err)
			require.Equal(t, task, got)
			body, err := r.Artifact(context.Background(), artifact)
			require.NoError(t, err)
			require.Equal(t, "complete original artifact", string(body))
		})
	}
}

func TestProtectedAIRepositoryVerifiesOriginalRecoveryBytesOnReopen(t *testing.T) {
	for _, damage := range []string{"manifest", "database", "artifact"} {
		t.Run(damage, func(t *testing.T) {
			dir, _, artifact := legacyRepositoryForUpgrade(t)
			scope := repositoryProtectionScope()
			domain := filepath.Join(filepath.Dir(dir), "domain")
			r, err := OpenProtectedRepository(context.Background(), dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			manifest := filepath.Join(dir, filepath.FromSlash(r.protection.upgrade.Manifest))
			backup := filepath.Dir(manifest)
			require.NoError(t, r.Close())
			path := manifest
			if damage == "database" {
				path = filepath.Join(backup, "ai.db")
			}
			if damage == "artifact" {
				path = filepath.Join(backup, "artifacts", artifact)
			}
			require.NoError(t, os.WriteFile(path, []byte("damaged original recovery bytes"), 0600))
			before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			next, err := OpenProtectedRepository(context.Background(), dir, scope, domain, RepositoryOptions{})
			if next != nil {
				next.Close()
			}
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			folders, err := os.ReadDir(filepath.Join(dir, "upgrades"))
			require.NoError(t, err)
			require.Len(t, folders, 1, "damaged baseline must never be replaced by a new one")
		})
	}
}

func TestProtectedAIRepositoryRewoundFloorCannotReinitializeOriginalSeal(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	scope := repositoryProtectionScope()
	domain := filepath.Join(root, "domain")
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("meta")).Put([]byte("schema_version"), []byte("2")) }))
	require.ErrorIs(t, r.ReservePlan(ctx, "cycle", "plan"), ErrEvidenceIntegrity)
	_, err = r.PutArtifact(ctx, []byte("new artifact"))
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.NoError(t, r.Close())
	for _, kind := range []string{"protected", "legacy"} {
		var opened *Repository
		if kind == "protected" {
			opened, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
		} else {
			opened, err = OpenRepository(dir)
		}
		if opened != nil {
			opened.Close()
		}
		require.ErrorIs(t, err, ErrEvidenceIntegrity, "rewound floor must not erase a committed protection seal: %s", kind)
	}
}

func TestAIRepositoryMissingKnownDatabaseNeverCreatesNewEmptyState(t *testing.T) {
	for _, kind := range []string{"legacy", "protected", "expected_source"} {
		t.Run(kind, func(t *testing.T) {
			root := pipelineDir(t)
			dir := filepath.Join(root, "ai")
			scope := repositoryProtectionScope()
			options := RepositoryOptions{}
			if kind == "expected_source" {
				options.ExpectedSource = uuid.NewString()
			} else {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "artifacts"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "artifacts", "original-evidence"), []byte("original durable bytes"), 0600))
			}
			var r *Repository
			var err error
			if kind == "legacy" {
				r, err = OpenRepository(dir)
			} else {
				r, err = OpenProtectedRepository(context.Background(), dir, scope, filepath.Join(root, "domain"), options)
			}
			if r != nil {
				r.Close()
			}
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			_, err = os.Stat(filepath.Join(dir, "ai.db"))
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestProtectedAIRepositoryCannotCreateUnboundOrForeignActionTarget(t *testing.T) {
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(context.Background(), filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	for _, target := range []model.AITarget{{MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}, {Type: "file_entry", ProfileID: model.ProfileID(uuid.NewString()), MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}} {
		_, err := r.Enqueue(context.Background(), target, "controlled", "input")
		require.ErrorIs(t, err, model.ErrIdentityChanged)
	}
	tasks, err := r.Tasks(context.Background())
	require.NoError(t, err)
	require.Empty(t, tasks)
}

func TestProtectedAIRepositoryCannotRepairMissingProtocolIdentityByReopen(t *testing.T) {
	for _, fault := range []string{"source", "source_replaced", "instance", "scope", "upgrade"} {
		t.Run(fault, func(t *testing.T) {
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			scope := repositoryProtectionScope()
			r, err := OpenProtectedRepository(context.Background(), dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			require.NoError(t, r.Close())
			db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, nil)
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx *bolt.Tx) error {
				if fault == "source_replaced" {
					return tx.Bucket([]byte("meta")).Put([]byte("protection_source"), []byte(uuid.NewString()))
				}
				return tx.Bucket([]byte("meta")).Delete([]byte("protection_" + fault))
			}))
			require.NoError(t, db.Close())
			before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			next, err := OpenProtectedRepository(context.Background(), dir, scope, domain, RepositoryOptions{})
			if next != nil {
				next.Close()
			}
			require.ErrorIs(t, err, ErrEvidenceIntegrity, "missing identity is damage, not a fresh session: %s", fault)
			after, e := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, e)
			require.Equal(t, before, after)
		})
	}
}
