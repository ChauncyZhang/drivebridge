package manager

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	syncer "github.com/rclone/rclone/internal/bridge/sync"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

type namespaceReadbackSource struct {
	syncer.Source
	list func(context.Context, string) ([]larkcli.DriveItem, error)
}

func (s namespaceReadbackSource) List(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	return s.list(ctx, parent)
}

func TestAINativeHistoricalNamespaceReadbackUsesOnlyOriginalConfirmedReceipt(t *testing.T) {
	for _, mode := range []string{"confirmed", "canceled", "pending", "absent", "observed", "diagnosis_drift", "temporary", "canceled_pending", "policy_changed", "cancel_during_read", "foreign_request", "path_revoked", "done_by_executor", "startup", "moved_native_startup", "retired", "retired_canceled", "retired_pending", "retired_pending_cleanup", "retired_fenced", "retired_mismatched", "retired_runner"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			retiring := strings.HasPrefix(mode, "retired")
			m, owner, stored := snapshotFixture(t)
			protection, err := stored.HistoryProtection(ctx)
			require.NoError(t, err)
			require.NoError(t, m.recordOwnership(owner))
			_, err = m.registerHistoryRoot(ctx, owner)
			require.NoError(t, err)
			_, err = m.bindHistoryRoot(ctx, owner, protection.Source)
			require.NoError(t, err)

			op, err := stored.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "original-folder"})
			require.NoError(t, err)
			_, err = stored.SealNamespace(ctx, op.ID)
			require.NoError(t, err)
			entry, err := stored.CommitNamespace(ctx, op.ID)
			require.NoError(t, err)
			require.NoError(t, stored.FinishNamespace(ctx, op.ID))
			require.NoError(t, stored.BeginNamespaceDispatch(ctx, op.ID, "create_folder"))
			require.NoError(t, stored.BindNamespaceFolder(ctx, op.ID, "original-created-folder"))
			require.NoError(t, stored.ConfirmNamespaceStep(ctx, op.ID, "create_folder"))
			require.NoError(t, stored.BeginNamespaceDispatch(ctx, op.ID, "rename"))
			require.NoError(t, stored.RecordNamespaceOnlineFailure(ctx, op.ID, model.OnlineFailure{
				ID: "original", Cause: "request_timeout", Outcome: "dispatched_unconfirmed", At: time.Now().UTC(),
			}))
			beforeCapture, err := stored.NamespaceJournal(ctx, op.ID)
			require.NoError(t, err)
			scope, err := stored.Scope(ctx)
			require.NoError(t, err)
			var reads atomic.Int32
			var canceled, changed, pathRevoked atomic.Bool
			source := namespaceReadbackSource{list: func(_ context.Context, parent string) ([]larkcli.DriveItem, error) {
				reads.Add(1)
				if scope.FolderToken != parent {
					return nil, model.ErrIdentityChanged
				}
				name := "original-folder"
				if mode == "temporary" {
					name = beforeCapture.TemporaryName
				}
				if mode == "cancel_during_read" {
					canceled.Store(true)
				}
				return []larkcli.DriveItem{{Token: "original-created-folder", ParentToken: parent, Type: "folder", Name: name}}, nil
			}}
			e, err := syncer.New(syncer.Dependencies{Store: stored, Source: source,
				Publisher: syncer.PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }),
				AISettings: func(context.Context) (config.AISettings, error) {
					settings := config.AISettings{Mode: "auto", AllowedMounts: []model.MountID{owner.Scope.MountID}}
					if changed.Load() {
						settings.PolicyRevision++
					}
					return settings, nil
				},
				ShouldSyncPath: func(context.Context, string) (bool, error) { return !pathRevoked.Load(), nil },
				AIRequestAllowed: func(context.Context, string) error {
					if canceled.Load() {
						return model.ErrVersionChanged
					}
					return nil
				},
			}, syncer.Options{})
			require.NoError(t, err)
			target := model.AITarget{Type: "namespace_op", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID,
				EntryID: entry.ID, NamespaceID: op.ID}
			capture, err := e.CaptureAI(ctx, target)
			require.NoError(t, err)
			require.True(t, capture.NamespaceObservation)
			request := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause,
				Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1,
					Arguments: model.AIActionArgs{EntryID: entry.ID}}}
			request.ActionHash = ai.RecoveryHash(request)
			var proof model.AICompletedRecovery
			if mode != "absent" {
				_, _, err = stored.BeginAIRecovery(ctx, request)
				require.NoError(t, err)
			}
			if mode == "confirmed" || mode == "canceled" || retiring && mode != "retired_pending" && mode != "retired_pending_cleanup" && mode != "retired_fenced" {
				observed, err := stored.PrepareAINamespaceObservation(ctx, request.ActionID, time.Now().UTC())
				require.NoError(t, err)
				proof, err = stored.ConfirmAINamespaceObservation(ctx, observed, time.Now().UTC())
				require.NoError(t, err)
				require.True(t, ai.RecoveryReceiptMatches(request, proof))
			}

			if mode == "done_by_executor" {
				destination, err := stored.NamespaceDestinationProof(ctx, op.ID)
				require.NoError(t, err)
				require.NoError(t, stored.ConfirmNamespaceDestination(ctx, destination))
			}
			if mode == "foreign_request" || mode == "retired_mismatched" {
				request.Action.ExpectedEffect = "different"
				request.ActionHash = ai.RecoveryHash(request)
			}

			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			moved := mode == "moved_native_startup"
			var original *ai.Repository
			if moved {
				original = newNativeRetainedReceiptRepository(t, ctx, m, root)
				require.False(t, original.MigratedLegacyState())
			} else {
				original, err = ai.OpenRepository(root)
				require.NoError(t, err)
			}
			task, err := original.Enqueue(ctx, target, "failure", "original-input")
			require.NoError(t, err)
			task.Capture, task.Recovery, task.State = &capture, &request, "executing_recovery"
			task, err = original.SaveTask(ctx, task)
			require.NoError(t, err)
			if mode == "canceled" || mode == "canceled_pending" || mode == "retired_canceled" {
				task, err = original.Cancel(ctx, task.ID)
				require.NoError(t, err)
			}
			require.NoError(t, original.Close())

			if mode == "diagnosis_drift" {
				require.NoError(t, stored.RecordNamespaceOnlineFailure(ctx, op.ID, model.OnlineFailure{
					ID: "more-recent", Cause: "unclassified_error", Outcome: "dispatched_unconfirmed", At: time.Now().UTC(),
				}))
			}
			changed.Store(mode == "policy_changed")
			pathRevoked.Store(mode == "path_revoked")
			var executorCalls atomic.Int32
			spec, err := m.spec(ctx, target.MountID)
			require.NoError(t, err)
			var resume func(context.Context, model.AIRecoveryRequest) (model.AICompletedRecovery, error)
			if mode != "pending" {
				resume = e.ResumeOriginalNamespaceReceipt
			}
			closeWorker, err := m.serveWorker(&worker{manager: m, spec: spec, instance: uuid.NewString(), ready: true,
				services: &workerServices{store: stored, resumeOriginalNamespaceAI: resume,
					recoveryReceiptAI: func(context.Context, string) (model.AICompletedRecovery, error) {
						executorCalls.Add(1)
						return model.AICompletedRecovery{}, model.ErrUnknownResult
					},
					recoveryAI: func(context.Context, model.AIRecoveryRequest) (model.AIActionResult, error) {
						executorCalls.Add(1)
						return model.AIActionResult{}, model.ErrUnknownResult
					},
				},
			})
			require.NoError(t, err)
			closeWorker = sync.OnceFunc(closeWorker)
			defer closeWorker()
			if moved {
				require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
					c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-ai-with-original-namespace")
					return nil
				}))
			}
			if mode == "startup" || moved {
				run, stop := context.WithCancel(ctx)
				defer stop()
				done := make(chan error, 1)
				go func() { done <- m.RunAIRunner(run) }()
				var after ai.Task
				var startup error
				var exited bool
				require.Eventually(t, func() bool {
					select {
					case startup = <-done:
						exited = true
						return true
					default:
					}
					check, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
					defer cancel()
					err := m.callAI(check, "/task", struct {
						ID string `json:"id"`
					}{task.ID}, &after)
					return err == nil && after.CompletedRecovery != nil
				}, 20*time.Second, 35*time.Millisecond, "runner should continue the pending original journal without UI")
				require.NoError(t, startup)
				require.False(t, exited)
				require.Equal(t, "completed", after.State)
				require.Equal(t, task.CycleID, after.CycleID)
				require.True(t, ai.RecoveryReceiptMatches(request, *after.CompletedRecovery))
				require.EqualValues(t, 1, reads.Load())
				require.Zero(t, executorCalls.Load())
				stop()
				require.NoError(t, <-done)
				reopened := offlineCoordinatedChargeRepository(t, m, root)
				defer reopened.Close()
				retained, err := reopened.Task(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, task.Recovery, retained.Recovery)
				return
			}
			require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
			require.NoError(t, m.activateNativeChargeRoots(ctx))
			repo := offlineCoordinatedChargeRepository(t, m, root)
			defer repo.Close()
			if retiring {
				bound, err := m.bindAIHistoricalTarget(ctx, repo, task.ID, task.Revision, owner)
				require.NoError(t, err)
				require.NotEmpty(t, bound.TargetBinding)
				if mode == "retired_pending" || mode == "retired_pending_cleanup" || mode == "retired_fenced" {
					// The ordinary namespace operation can finish without also
					// completing the separately admitted AI observation.
					destination, err := stored.NamespaceDestinationProof(ctx, op.ID)
					require.NoError(t, err)
					require.NoError(t, stored.ConfirmNamespaceDestination(ctx, destination))
					_, err = stored.AIRecoveryReceipt(ctx, request.ActionID)
					require.ErrorIs(t, err, model.ErrUnknownResult)
					if mode == "retired_fenced" {
						require.NoError(t, stored.CancelAIRequest(ctx, request.ActionID))
					}
				}
				closeWorker()
				require.NoError(t, stored.Close())
				if mode == "retired_pending_cleanup" {
					// Resume a cleanup journal whose mapping was removed before
					// this version could reconcile the original AI receipt.
					record := removalRecord{Schema: 1, Mount: owner.Scope.MountID, Owners: []ownership{owner}, Cache: spec.Paths.Cache}
					require.NoError(t, atomicJSON(m.removalPath(record.Mount), record))
					require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error { c.Mounts = nil; return nil }))
				}
				stopAI, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
				require.NoError(t, err)
				err = m.DeleteMount(ctx, owner.Scope.MountID)
				stopAI()
				if mode == "retired_fenced" {
					require.ErrorIs(t, err, model.ErrVersionChanged)
					require.FileExists(t, filepath.Join(owner.Root, "store.db"))
					_, err = m.spec(ctx, owner.Scope.MountID)
					require.NoError(t, err)
					return
				}
				require.NoError(t, err)
				require.NoDirExists(t, owner.Root)
				if mode == "retired_runner" {
					require.NoError(t, repo.Close())
					run, stop := context.WithCancel(ctx)
					done := make(chan error, 1)
					go func() { done <- m.RunAIRunner(run) }()
					defer func() { stop(); require.NoError(t, <-done) }()
					var after ai.Task
					require.Eventually(t, func() bool {
						check, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
						defer cancel()
						err := m.callAI(check, "/task", struct {
							ID string `json:"id"`
						}{task.ID}, &after)
						return err == nil && after.CompletedRecovery != nil
					}, 18*time.Second, 100*time.Millisecond)
					require.Equal(t, "completed", after.State)
					require.Equal(t, task.CycleID, after.CycleID)
					require.Equal(t, &proof, after.CompletedRecovery)
					require.Zero(t, reads.Load())
					require.Zero(t, executorCalls.Load())
					return
				}
				err = m.reconcileAIHistoricalTargets(ctx, repo, root)
				after, readErr := repo.Task(ctx, task.ID)
				require.NoError(t, readErr)
				if mode == "retired_mismatched" {
					require.ErrorIs(t, err, model.ErrVersionChanged)
					require.Nil(t, after.CompletedRecovery)
				} else {
					require.NoError(t, err)
					want := "completed"
					if mode == "retired_canceled" {
						want = "canceled"
					}
					require.Equal(t, want, after.State)
					require.NotNil(t, after.CompletedRecovery)
					if mode == "retired_pending" || mode == "retired_pending_cleanup" {
						require.True(t, ai.RecoveryReceiptMatches(request, *after.CompletedRecovery))
					} else {
						require.Equal(t, &proof, after.CompletedRecovery)
					}
				}
				require.Equal(t, task.CycleID, after.CycleID)
				require.Equal(t, task.Recovery, after.Recovery)
				require.Zero(t, reads.Load())
				require.Zero(t, executorCalls.Load())
				return
			}
			journalBefore, err := stored.NamespaceJournal(ctx, op.ID)
			require.NoError(t, err)
			err = m.reconcileAIHistoricalTargets(ctx, repo, root)
			switch mode {
			case "confirmed", "canceled", "observed", "diagnosis_drift", "done_by_executor":
				require.NoError(t, err)
			case "pending", "temporary", "canceled_pending":
				require.ErrorIs(t, err, model.ErrUnknownResult)
			case "policy_changed", "cancel_during_read", "foreign_request":
				require.ErrorIs(t, err, model.ErrVersionChanged)
			case "absent":
				require.ErrorIs(t, err, model.ErrAIReceiptAbsent)
			case "path_revoked":
				require.ErrorIs(t, err, model.ErrIdentityChanged)
			}
			after, err := repo.Task(ctx, task.ID)
			require.NoError(t, err)
			switch mode {
			case "confirmed":
				require.Equal(t, "completed", after.State)
				require.Equal(t, &proof, after.CompletedRecovery)
			case "observed", "diagnosis_drift", "done_by_executor":
				require.Equal(t, "completed", after.State)
				require.NotNil(t, after.CompletedRecovery)
				require.True(t, ai.RecoveryReceiptMatches(request, *after.CompletedRecovery))
				proof, err := stored.AIRecoveryReceipt(ctx, request.ActionID)
				require.NoError(t, err)
				require.Equal(t, proof, *after.CompletedRecovery)
			case "canceled":
				require.Equal(t, "canceled", after.State)
				require.Equal(t, &proof, after.CompletedRecovery)
			default:
				require.Equal(t, task.State, after.State)
				require.Nil(t, after.CompletedRecovery)
			}
			require.Equal(t, task.CycleID, after.CycleID)
			require.Equal(t, task.Recovery, after.Recovery)
			require.Zero(t, executorCalls.Load())
			journalAfter, err := stored.NamespaceJournal(ctx, op.ID)
			require.NoError(t, err)
			switch mode {
			case "observed", "diagnosis_drift":
				require.False(t, journalAfter.ActionPending)
				require.True(t, journalAfter.Completed["rename"])
				require.EqualValues(t, 1, reads.Load())
			case "temporary", "cancel_during_read":
				require.Equal(t, journalBefore, journalAfter)
				require.EqualValues(t, 1, reads.Load())
				if mode == "temporary" {
					require.ErrorIs(t, m.reconcileAIHistoricalTargets(ctx, repo, root), model.ErrUnknownResult)
					require.EqualValues(t, 1, reads.Load(), "same original observation observes its durable retry time")
				}
			default:
				require.Equal(t, journalBefore, journalAfter)
				require.Zero(t, reads.Load())
			}
		})
	}
}
