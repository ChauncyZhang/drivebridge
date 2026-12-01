package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"time"
)

type bindingPublicationContext struct {
	context.Context
	dir           string
	once          sync.Once
	beforePublish func()
}

func (c *bindingPublicationContext) Err() error {
	files, _ := os.ReadDir(filepath.Join(c.dir, "artifacts"))
	if len(files) > 0 {
		c.once.Do(c.beforePublish)
	}
	return c.Context.Err()
}

func TestTargetBindingOriginalRowCASPreservesConcurrentCancellationAndOpaqueData(t *testing.T) {
	for _, change := range []string{"cancel", "opaque_without_revision"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, "queued")
			triggered := false
			hook := &bindingPublicationContext{Context: ctx, dir: f.repo.dir, beforePublish: func() {
				triggered = true
				if change == "cancel" {
					_, err := f.repo.Cancel(ctx, f.task.ID)
					require.NoError(t, err)
					return
				}
				require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
					var fields map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(tx.Bucket([]byte("tasks")).Get([]byte(f.task.ID)), &fields))
					fields["late_original_metadata"] = json.RawMessage(`{"exact":9007199254740995}`)
					raw, err := json.Marshal(fields)
					if err != nil {
						return err
					}
					return tx.Bucket([]byte("tasks")).Put([]byte(f.task.ID), raw)
				}))
			}}
			_, err := f.repo.BindTarget(hook, f.task.ID, f.task.Revision, f.request, f.proof)
			require.True(t, triggered, "actual immutable file publication must precede the concurrent original-row change")
			require.ErrorIs(t, err, ErrTaskChanged)
			current, err := f.repo.Task(ctx, f.task.ID)
			require.NoError(t, err)
			require.Empty(t, current.TargetBinding)
			if change == "cancel" {
				require.Equal(t, "canceled", current.State)
				require.True(t, current.CancellationRequested)
			} else {
				require.NoError(t, f.repo.db.View(func(tx *bolt.Tx) error {
					require.Contains(t, string(tx.Bucket([]byte("tasks")).Get([]byte(f.task.ID))), "9007199254740995")
					return nil
				}))
			}
		})
	}
}

func TestTargetBindingAdmitsBeforeArtifactsAndDoesNotOverwriteOnFileFailure(t *testing.T) {
	for _, fault := range []string{"account_exclusion", "artifact_failure"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, "queued")
			before, err := f.repo.ProtectionIdentity(ctx)
			require.NoError(t, err)
			var release func()
			if fault == "account_exclusion" {
				release, err = platform.AcquireHistoryProtectionAt(ctx, f.domain, f.scope.Accounts[0].IdentityHash, false)
				require.NoError(t, err)
				defer release()
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(f.repo.dir, "artifacts"), []byte("controlled storage failure"), 0600))
			}
			limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			_, err = f.repo.BindTarget(limited, f.task.ID, f.task.Revision, f.request, f.proof)
			require.Error(t, err)
			if fault == "account_exclusion" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				release()
				_, err = os.Stat(filepath.Join(f.repo.dir, "artifacts"))
				require.True(t, os.IsNotExist(err))
			}
			after, err := f.repo.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			current, err := f.repo.Task(ctx, f.task.ID)
			require.NoError(t, err)
			require.Equal(t, f.task, current)
		})
	}
}

func TestTargetBindingEvidenceRequiresOriginalBindingInArchiveChain(t *testing.T) {
	for _, change := range []string{"missing_head", "missing_parent", "different_cycle", "different_binding"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, "completed")
			bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
			require.NoError(t, err)
			require.NoError(t, f.repo.Prune(ctx, f.now.Add(8*24*time.Hour)))
			evidence, err := f.repo.Evidence(ctx, bound.ID)
			require.NoError(t, err)
			require.Len(t, evidence.Artifacts, 2)
			require.Equal(t, bound.TargetBinding, evidence.Artifacts[1])
			current := evidence.Current
			current.EvidenceArchive = ""
			if change != "missing_head" {
				original := evidence.Archived[0]
				switch change {
				case "missing_parent":
					original.EvidenceArchive = ""
				case "different_cycle":
					original.CycleID = "different-original-allowance"
				case "different_binding":
					original.TargetBinding = "different-original-binding"
				}
				raw, err := json.Marshal(original)
				require.NoError(t, err)
				archive, err := json.Marshal(taskEvidenceArchive{SchemaVersion: 1, TaskID: original.ID, TaskRevision: original.Revision, Task: raw})
				require.NoError(t, err)
				current.EvidenceArchive, err = f.repo.PutArtifact(ctx, archive)
				require.NoError(t, err)
			}
			require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
				return aiPut(tx, "tasks", current.ID, current)
			}))
			loaded, err := f.repo.Task(ctx, current.ID)
			require.NoError(t, err, "the separately addressed binding still verifies")
			require.Equal(t, f.proof.Target, loaded.ActionTarget())
			_, err = f.repo.Evidence(ctx, current.ID)
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
		})
	}
}
