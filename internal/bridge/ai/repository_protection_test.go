package ai

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func repositoryProtectionScope() RepositoryScope {
	return RepositoryScope{ConfigID: strings.Repeat("c", 64), Accounts: []RepositoryAccount{{ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: "verified-account-a"}, {ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: "verified-account-b"}}}
}

func TestProtectedAIRepositoryAdmitsBeforeCreatingOrOpeningRoot(t *testing.T) {
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	domain, dir := filepath.Join(root, "domain"), filepath.Join(root, "ai")
	release, err := platform.AcquireHistoryProtectionAt(context.Background(), domain, scope.Accounts[1].IdentityHash, false)
	require.NoError(t, err)
	limited, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r, err := OpenProtectedRepository(limited, dir, scope, domain, RepositoryOptions{})
	if r != nil {
		r.Close()
	}
	release()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err), "waiting protected open cannot create a fresh root")
	r, err = OpenProtectedRepository(context.Background(), dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	identity, err := r.ProtectionIdentity(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, identity.Source)
	require.NotEmpty(t, identity.Instance)
	require.Positive(t, identity.Revision)
	require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
		require.Equal(t, "3", string(tx.Bucket([]byte("meta")).Get([]byte("schema_version"))))
		return nil
	}))
}

func TestProtectedAIRepositoryReadOnlyIdentityDoesNotReenterAdmission(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	domain := filepath.Join(root, "domain")
	r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	before, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.Accounts[0].IdentityHash, false)
	require.NoError(t, err)
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err = r.ReservePlan(limited, "original-cycle", "original-plan")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	after, err := r.ProtectionIdentity(ctx)
	release()
	require.NoError(t, err)
	require.Equal(t, before, after, "readonly identity must not charge, rotate or mutate source state")
}

func TestProtectedAIRepositoryLegacyOpenRefusesFloorThree(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	dir := filepath.Join(root, "ai")
	domain := filepath.Join(root, "domain")
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	before, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	legacy, err := OpenRepository(dir)
	if legacy != nil {
		legacy.Close()
	}
	require.ErrorIs(t, err, ErrRepositoryProtectionRequired)
	scope.ConfigID = strings.Repeat("d", 64)
	rejected, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	if rejected != nil {
		rejected.Close()
	}
	require.True(t, errors.Is(err, model.ErrIdentityChanged), "a foreign config cannot rebind the existing AI root")
	scope.ConfigID = strings.Repeat("c", 64)
	reopened, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: before.Source})
	require.NoError(t, err)
	defer reopened.Close()
	after, err := reopened.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Source, after.Source)
	require.NotEqual(t, before.Instance, after.Instance)
}

func TestProtectedAIRepositoryArtifactAndPruneNeedOuterAdmission(t *testing.T) {
	for _, operation := range []string{"artifact", "prune"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			scope := repositoryProtectionScope()
			domain := filepath.Join(root, "domain")
			r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			defer r.Close()
			task, err := r.Enqueue(ctx, model.AITarget{Type: "file_entry", ProfileID: scope.Accounts[0].ProfileID, MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}, "controlled", "input")
			require.NoError(t, err)
			task.State = "completed"
			task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("original source")}}}
			_, err = r.SaveTask(ctx, task)
			require.NoError(t, err)
			release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.Accounts[0].IdentityHash, false)
			require.NoError(t, err)
			limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if operation == "artifact" {
				_, err = r.PutArtifact(limited, []byte("new original artifact"))
			} else {
				err = r.Prune(limited, time.Now().Add(8*24*time.Hour))
			}
			release()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			files, e := os.ReadDir(filepath.Join(r.dir, "artifacts"))
			require.True(t, os.IsNotExist(e) || e == nil && len(files) == 0, "reference files cannot cross the held account fence")
		})
	}
}

func TestProtectedAIRepositoryRejectsForeignFailureScopeBeforePublication(t *testing.T) {
	for _, operation := range []string{"intake", "history_observation", "scan_state"} {
		for _, field := range []string{"config", "profile", "identity"} {
			t.Run(operation+"/"+field, func(t *testing.T) {
				ctx := context.Background()
				root := pipelineDir(t)
				roster := repositoryProtectionScope()
				r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), roster, filepath.Join(root, "domain"), RepositoryOptions{})
				require.NoError(t, err)
				defer r.Close()
				scope := FailureScope{ConfigID: roster.ConfigID, ProfileID: roster.Accounts[0].ProfileID, IdentityHash: roster.Accounts[0].IdentityHash, MountID: "original-mount"}
				if operation == "history_observation" {
					scope.MountID, scope.RepositoryID = "", "original-history"
				}
				before, err := r.ProtectionIdentity(ctx)
				require.NoError(t, err)
				foreign := scope
				switch field {
				case "config":
					foreign.ConfigID = strings.Repeat("d", 64)
				case "profile":
					foreign.ProfileID = model.ProfileID(uuid.NewString())
				case "identity":
					foreign.IdentityHash = "different-verified-account"
				}
				if operation == "intake" {
					_, err = r.AcceptFailurePage(ctx, foreign, intakeFixturePage(foreign, 1), 20)
				} else if operation == "scan_state" {
					err = r.NoteFailureScan(ctx, foreign, "waiting_worker", "controlled_unavailable")
				} else {
					_, err = r.ObserveHistoryFailure(ctx, foreign, model.HistoryStatus{State: "error", LastError: "history_error_unknown"})
				}
				require.ErrorIs(t, err, model.ErrIdentityChanged, "matching page contents cannot authorize a foreign repository scope")
				after, err := r.ProtectionIdentity(ctx)
				require.NoError(t, err)
				require.Equal(t, before, after, "rejected failure cannot publish references, cursors or an empty writer transaction")
				if operation == "intake" || operation == "scan_state" {
					if operation == "scan_state" {
						require.NoError(t, r.NoteFailureScan(ctx, scope, "waiting_worker", "controlled_unavailable"))
					}
					_, err = r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 1), 20)
				} else {
					var page model.AIFailurePage
					page, err = r.ObserveHistoryFailure(ctx, scope, model.HistoryStatus{State: "error", LastError: "history_error_unknown"})
					require.NoError(t, err)
					_, err = r.AcceptFailurePage(ctx, scope, page, 20)
				}
				require.NoError(t, err)
				tasks, err := r.Tasks(ctx)
				require.NoError(t, err)
				require.Len(t, tasks, 1)
				require.Equal(t, scope.ProfileID, tasks[0].Target.ProfileID)
			})
		}
	}
}

func TestProtectedAIRepositoryRequiresOrderedOuterAccountOwnership(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	domain, dir := filepath.Join(root, "domain"), filepath.Join(root, "ai")
	b, releaseB, err := platform.AdmitHistoryProtection(ctx, domain, scope.Accounts[1].IdentityHash, false)
	require.NoError(t, err)
	defer releaseB()
	r, err := OpenProtectedRepository(b, dir, scope, domain, RepositoryOptions{})
	if r != nil {
		r.Close()
	}
	require.Error(t, err, "holding only a later account must not acquire the earlier member out of order")
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	_, statErr := os.Stat(dir)
	require.True(t, os.IsNotExist(statErr), "unsafe outer ownership cannot create an AI root")
	releaseB()
	a, releaseA, err := platform.AdmitHistoryProtection(ctx, domain, scope.Accounts[0].IdentityHash, false)
	require.NoError(t, err)
	defer releaseA()
	b, releaseB, err = platform.AdmitHistoryProtection(a, domain, scope.Accounts[1].IdentityHash, false)
	require.NoError(t, err)
	defer releaseB()
	r, err = OpenProtectedRepository(b, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	require.NoError(t, r.ReservePlan(b, "original-cycle", "original-plan"))
}

func TestProtectedAIRepositoryWritersAdmitBeforeLocalWriterContention(t *testing.T) {
	for _, operation := range []string{"task_save", "cancel", "intake", "scan_state", "history", "budget", "notification", "wake", "rules"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			scope := repositoryProtectionScope()
			domain := filepath.Join(root, "domain")
			r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			defer r.Close()
			target := model.AITarget{Type: "file_entry", ProfileID: scope.Accounts[0].ProfileID, MountID: "original-mount", EntryID: "original-entry"}
			task, err := r.Enqueue(ctx, target, "controlled", "input")
			require.NoError(t, err)
			before, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			unblock, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.Accounts[1].IdentityHash, false)
			require.NoError(t, err)
			defer unblock()
			writer, err := r.db.Begin(true)
			require.NoError(t, err)
			defer writer.Rollback()
			limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				fs := FailureScope{ConfigID: scope.ConfigID, ProfileID: target.ProfileID, IdentityHash: scope.Accounts[0].IdentityHash, MountID: target.MountID}
				switch operation {
				case "task_save":
					_, err = r.SaveTask(limited, task)
				case "cancel":
					_, err = r.Cancel(limited, task.ID)
				case "intake":
					_, err = r.AcceptFailurePage(limited, fs, intakeFixturePage(fs, 1), 20)
				case "scan_state":
					err = r.NoteFailureScan(limited, fs, "waiting_worker", "controlled_unavailable")
				case "history":
					fs.MountID, fs.RepositoryID = "", "original-history"
					_, err = r.ObserveHistoryFailure(limited, fs, model.HistoryStatus{State: "error", LastError: "history_error_unknown"})
				case "budget":
					_, err = r.ReserveCall(limited, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now())
				case "notification":
					_, err = r.ClaimNotification(limited, task.CycleID, "controlled")
				case "wake":
					_, err = r.WakeEligible(limited, WakeEvent{Scope: fs}, time.Now())
				case "rules":
					err = r.PublishRules(limited, nil)
				}
				done <- err
			}()
			select {
			case err = <-done:
			case <-time.After(2 * time.Second):
				writer.Rollback()
				unblock()
				<-done
				t.Fatal("account admission waited behind the local writer")
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NoError(t, writer.Rollback())
			unblock()
			after, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after, "blocked admission cannot charge usage or publish task/reference changes")
			got, err := r.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, got)
		})
	}
}
