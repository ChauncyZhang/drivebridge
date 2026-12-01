package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	syncer "github.com/rclone/rclone/internal/bridge/sync"
	"github.com/stretchr/testify/require"
)

func TestAIRetainedActiveWaitResumesWithOriginalLiveStore(t *testing.T) {
	for _, mode := range []string{"ready", "offline", "desktop_stopped", "folder_changed", "identity_changed", "previously_canceled", "source_replaced", "cooldown"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, mode) })
	}
}

func TestAIRetainedBacklogRestoresOriginalAdmission(t *testing.T) {
	for _, mode := range []string{"ready", "offline", "desktop_stopped", "folder_changed", "identity_changed", "previously_canceled", "source_replaced", "cooldown", "queue_full", "legacy_ready", "diagnose"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, "backlog_"+mode) })
	}
}

func TestAIRetainedLegacySavedPlanArchivesBeforeRecapture(t *testing.T) {
	for _, mode := range []string{"legacy_plan_ready", "legacy_plan_stale", "legacy_plan_diagnose", "legacy_plan_exhausted"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, "backlog_"+mode) })
	}
}

func TestAIRetainedWaitContinuesInNativeRunner(t *testing.T) {
	for _, mode := range []string{"diagnose", "cancel"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, mode) })
	}
}

func TestAIRetainedFreshRecoveryPreservesOriginalUnknownDispatch(t *testing.T) {
	for _, mode := range []string{"recover", "cancel_recovery"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, mode) })
	}
}

func TestAIRetainedRecoveryContinuesAfterVerifiedPredecessor(t *testing.T) {
	for _, mode := range []string{"multi", "multi_replaced", "multi_uncertain", "multi_late_replaced", "multi_already_done"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, mode) })
	}
}

func TestAIRetainedRecoveryRetriesProvenUnacceptedOriginal(t *testing.T) {
	assertRetainedActiveWait(t, "unaccepted")
}

func assertRetainedActiveWait(t *testing.T, mode string) {
	t.Helper()
	backlog := strings.HasPrefix(mode, "backlog_")
	mode = strings.TrimPrefix(mode, "backlog_")
	legacy := strings.HasPrefix(mode, "legacy_")
	legacyPlan := strings.HasPrefix(mode, "legacy_plan_")
	runMulti := strings.HasPrefix(mode, "multi")
	runUnaccepted := mode == "unaccepted"
	runRecovery := mode == "recover" || mode == "cancel_recovery" || runMulti || runUnaccepted
	runNative := mode == "diagnose" || mode == "legacy_plan_diagnose" || mode == "legacy_plan_exhausted" || mode == "cancel" || runRecovery
	var receiptReady atomic.Bool
	var received atomic.Pointer[model.AIRecoveryRequest]
	recovery := make(chan model.AIRecoveryRequest, 4)
	var dispatchCalls, progressCalls atomic.Int32
	var providerReads atomic.Int32
	var lateRejected atomic.Bool
	// A retained receipt can be due just after an idle scan. Allow the next
	// scan and one further round during runner restart and concurrent IO.
	const receiptObservationWindow = 35 * time.Second
	fixtureTimeout := 60 * time.Second
	if runRecovery {
		fixtureTimeout = 3 * receiptObservationWindow
	}
	ctx, cancel := context.WithTimeout(context.Background(), fixtureTimeout)
	defer cancel()
	m, mount, _, stopWorker := fixture(t, nil)
	var captures atomic.Int32
	factory := m.factory
	stores := make(chan *store.Store, 1)
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		sv, err := factory(ctx, spec)
		if err == nil {
			if runNative {
				sv.captureAI = func(ctx context.Context, incoming model.AITarget) (model.AICapture, error) {
					captures.Add(1)
					settings, err := m.loadAISettings(ctx)
					capture := model.AICapture{Expected: model.AIExpected{Target: incoming, PolicyRevision: settings.PolicyRevision, InputHash: "controlled"}, Kind: model.KindFolder, RecoveryDomain: "directory"}
					if runRecovery {
						capture.Failure = model.OnlineFailure{Cause: "api_error_unknown", Outcome: "not_dispatched"}
						capture.Recipes = []model.AIRecoveryAction{{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: incoming.EntryID}}}
					}
					if runMulti {
						entry, readErr := sv.store.Entry(ctx, incoming.EntryID)
						if readErr != nil {
							return model.AICapture{}, readErr
						}
						capture.Kind, capture.RecoveryDomain = model.KindFile, "file"
						capture.Expected.Generation, capture.Expected.IdentityDigest = entry.Generation, spec.Profile.IdentityHash
						capture.Expected.InputHash = strings.Repeat("a", 64)
						capture.Recipes[0].DescriptorID = "refresh_metadata"
					}
					return capture, err
				}
			}
			if runRecovery {
				sv.recoveryAI = func(ctx context.Context, r model.AIRecoveryRequest) (model.AIActionResult, error) {
					attempt := dispatchCalls.Add(1)
					if runMulti && attempt == 1 {
						if err := sv.store.RecordJobOnlineFailure(ctx, r.Expected.Target.JobID, model.OnlineFailure{SchemaVersion: 1, ID: "verified-read-changed-job-evidence",
							Cause: "connection_error", Outcome: "not_dispatched", At: time.Now().Add(-2 * time.Minute)}); err != nil {
							return model.AIActionResult{}, err
						}
					} else if runMulti {
						receiptReady.Store(false)
					}
					received.Store(&r)
					recovery <- r
					return model.AIActionResult{}, model.ErrUnknownResult
				}
				sv.recoveryReceiptAI = func(_ context.Context, id string) (model.AICompletedRecovery, error) {
					original := received.Load()
					if !receiptReady.Load() || original == nil || original.ActionID != id {
						return model.AICompletedRecovery{}, model.ErrUnknownResult
					}
					proof := model.AICompletedRecovery{ActionID: id, DescriptorID: original.Action.DescriptorID, DescriptorVersion: original.Action.DescriptorVersion,
						Expected: original.Expected, BeforeEvidenceHash: original.Expected.InputHash, AfterEvidenceHash: "independent-controlled-readback", Outcome: "completed", CompletedAt: time.Now()}
					raw, _ := json.Marshal([]any{original.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
					sum := sha256.Sum256(raw)
					proof.VerificationHash = hex.EncodeToString(sum[:])
					return proof, nil
				}
				sv.recoveryProgressAI = func(_ context.Context, expected model.AIExpected) (model.AIRecoveryProgress, error) {
					if runMulti && dispatchCalls.Load() == 1 {
						expected.InputHash = strings.Repeat("b", 64)
						call := progressCalls.Add(1)
						if mode == "multi_already_done" && call > 1 {
							return model.AIRecoveryProgress{Done: true}, nil
						}
						if mode == "multi_replaced" || mode == "multi_late_replaced" && call > 1 {
							expected.Target.JobID = model.JobID(uuid.NewString())
						}
						capture := model.AICapture{Expected: expected, Kind: model.KindFile, RemoteFresh: true,
							Failure: model.OnlineFailure{Cause: "connection_error", Outcome: "not_dispatched"}}
						if mode == "multi_uncertain" {
							capture.Failure.Outcome = "dispatched_unconfirmed"
						}
						return model.AIRecoveryProgress{PlanKind: "recover", NextAction: "retry_not_dispatched", Capture: &capture}, nil
					}
					return model.AIRecoveryProgress{Done: true}, nil
				}
			}
			if runUnaccepted {
				engine, setupErr := syncer.New(syncer.Dependencies{Store: sv.store, Source: &aiDiscoverySource{},
					Publisher:  syncer.PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }),
					AISettings: m.loadAISettings, AIAdmission: m.withAIConfigAdmission, AIRequestAllowed: m.allowedAIRequest,
					AIRefreshDirectory: func(ctx context.Context, id model.EntryID) error {
						providerReads.Add(1)
						entry, err := sv.store.Entry(ctx, id)
						if err != nil {
							return err
						}
						if err := sv.store.AdoptDirectory(ctx, entry, nil); err != nil {
							return err
						}
						return sv.store.RecordDirectoryOnline(ctx, entry, nil)
					}}, syncer.Options{})
				if setupErr != nil {
					return nil, setupErr
				}
				sv.captureAI = func(ctx context.Context, target model.AITarget) (model.AICapture, error) {
					capture, err := engine.CaptureAI(ctx, target)
					capture.Recipes = []model.AIRecoveryAction{{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: target.EntryID}}}
					return capture, err
				}
				sv.recoveryDescriptorsAI, sv.recoveryReceiptAI, sv.recoveryProgressAI = engine.AIRecoveryDescriptors, engine.AIRecoveryReceipt, engine.AIRecoveryProgress
				sv.recoveryAI = func(ctx context.Context, req model.AIRecoveryRequest) (model.AIActionResult, error) {
					if dispatchCalls.Add(1) == 1 {
						received.Store(&req)
						recovery <- req
						return model.AIActionResult{}, model.ErrUnknownResult
					}
					_, err := engine.ExecuteAIRecovery(ctx, *received.Load())
					lateRejected.Store(errors.Is(err, model.ErrVersionChanged))
					result, err := engine.ExecuteAIRecovery(ctx, req)
					if err != nil {
						return result, err
					}
					recovery <- req
					return model.AIActionResult{}, model.ErrUnknownResult
				}
			}
			stores <- sv.store
		}
		return sv, err
	}
	_, err := m.Start(ctx, mount, true)
	require.NoError(t, err)
	s := <-stores
	kind := model.KindFolder
	if runMulti {
		kind = model.KindFile
	}
	e, err := s.ObserveEntry(ctx, store.Observation{Remote: "original-wait-target", Kind: kind, Token: "controlled-original-token"})
	require.NoError(t, err)
	now := time.Now().UTC()
	failedAt := now.Add(-2 * time.Minute)
	if mode == "cooldown" {
		failedAt = now
	}
	failure := model.OnlineFailure{SchemaVersion: 1, ID: "original-failure", Cause: "api_error_unknown", Outcome: "not_dispatched", At: failedAt}
	if runMulti {
		_, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader("original pending bytes"))
		require.NoError(t, err)
		require.NoError(t, s.RecordJobOnlineFailure(ctx, job.ID, failure))
	} else {
		require.NoError(t, s.RecordDirectoryOnline(ctx, e, &failure))
	}
	proof, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	owner := ownershipFor(m.ConfigFile(), spec)
	original, err := m.aiRoot(ctx)
	require.NoError(t, err)
	var root *ai.Repository
	var legacySource string
	if legacy {
		originalScope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}}}
		root, err = ai.OpenProtectedRepository(ctx, original, originalScope, m.domain, ai.RepositoryOptions{})
		require.NoError(t, err)
		snapshot, err := root.RepositoryBootstrap(ctx, ai.RepositoryBootstrapRequest{Root: original, ConfigID: originalScope.ConfigID, Fence: uuid.NewString()})
		require.NoError(t, err)
		require.Contains(t, []string{"3", "4"}, snapshot.Floor)
		legacySource = snapshot.Source
	} else {
		root = newNativeRetainedReceiptRepository(t, ctx, m, original)
	}
	defer root.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.SecretRef = "auto", "https://example.invalid/v1/responses", "old", "local:fixture"
	settings.AllowedMounts = []model.MountID{mount}
	if mode == "queue_full" {
		settings.Budgets.QueueSize = 1
	}
	if mode == "legacy_plan_exhausted" {
		settings.Budgets.CycleCalls = 1
	}
	settingsFile := config.AISettingsPath(m.ConfigFile())
	settings, err = config.SaveAISettings(ctx, settingsFile, 0, settings)
	require.NoError(t, err)
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	require.NoError(t, discoverAndObserveTestFailures(ctx, m, root, scope))
	tasks, err := root.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	originalTask := tasks[0]
	if backlog {
		require.Equal(t, "waiting_slot", originalTask.State)
		if legacyPlan {
			originalTask.State = "validating"
			originalTask.Capture = &model.AICapture{Expected: model.AIExpected{Target: originalTask.Target, PolicyRevision: settings.PolicyRevision, InputHash: strings.Repeat("a", 64)}, Kind: model.KindFolder}
			originalTask.Response = &model.AIResponse{Assessment: "repairable", Summary: "saved historical proposal"}
			originalTask, err = root.SaveTask(ctx, originalTask)
			require.NoError(t, err)
		}
	} else {
		originalTask.State, originalTask.ResumeState, originalTask.LastError = "waiting_condition", "diagnosing", "unauthorized"
		originalTask.Wait = &ai.WaitState{Reason: ai.WaitAIConfiguration, TaskID: originalTask.ID, CycleID: originalTask.CycleID, OwnerKey: originalTask.OwnerKey, EpisodeID: originalTask.EpisodeID, Target: originalTask.Target, ResumeState: "diagnosing", Condition: ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(settings)}}
		originalTask, err = root.SaveTask(ctx, originalTask)
		require.NoError(t, err)
	}
	if mode == "previously_canceled" {
		originalTask, err = root.Cancel(ctx, originalTask.ID)
		require.NoError(t, err)
	}
	retainedCount := 1
	if mode == "queue_full" {
		other, err := s.ObserveEntry(ctx, store.Observation{Remote: "occupied-slot", Kind: model.KindFolder, Token: "owned-slot"})
		require.NoError(t, err)
		require.NoError(t, s.RecordDirectoryOnline(ctx, other, &failure))
		require.NoError(t, discoverAndObserveTestFailures(ctx, m, root, scope))
		pending, err := root.Tasks(ctx)
		require.NoError(t, err)
		require.Len(t, pending, 2)
		for _, existing := range pending {
			if existing.Target.EntryID == other.ID {
				existing.State, existing.NextAt = "queued", now.Add(time.Hour)
				_, err = root.SaveTask(ctx, existing)
				require.NoError(t, err)
			}
		}
		retainedCount++
	}
	originalCharges := 0
	if backlog && runNative || legacy {
		attempt, err := root.ReserveCall(ctx, originalTask.CycleID, "diagnose", settings.Budgets, now)
		require.NoError(t, err)
		require.NoError(t, root.FinishCall(ctx, attempt, ai.Usage{InputTokens: 15, OutputTokens: 1}, now))
		originalCharges++
	}
	require.NoError(t, root.Close())

	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-wait-owner")
		return nil
	}))
	currentRoot, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NotEqual(t, original, currentRoot)
	var current *ai.Repository
	if legacy {
		require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, currentRoot))
		require.NoError(t, m.enrollHistoricalAIChargeRoots(ctx))
		require.NoError(t, m.activateNativeChargeRoots(ctx))
		current = offlineCoordinatedChargeRepository(t, m, currentRoot)
	} else {
		current = newNativeRetainedReceiptRepository(t, ctx, m, currentRoot)
	}
	defer current.Close()
	stopAI, err := m.serveAI(ctx, currentRoot, current, nil, &ai.Runner{Repository: current})
	require.NoError(t, err)
	stopAI = sync.OnceFunc(stopAI)
	defer stopAI()

	// The original Store and worker still exclusively own the exact live target.
	verified, err := m.resolveAITargetOwner(ctx, owner, model.AITargetOwnershipRequest{
		Owner:  historyOwnerSnapshotRequest(owner, uuid.NewString(), proof.Source),
		Target: originalTask.Target,
	})
	require.NoError(t, err)
	require.False(t, verified.Offline)
	require.NotEmpty(t, verified.WorkerInstance)
	require.True(t, workerInstanceRunning(owner.Root, verified.WorkerInstance))

	// The retained producer must never claim an unrelated, newly seen fault.
	unrelated, err := s.ObserveEntry(ctx, store.Observation{Remote: "different-target", Kind: model.KindFolder, Token: "different-token"})
	require.NoError(t, err)
	require.NoError(t, s.RecordDirectoryOnline(ctx, unrelated, &model.OnlineFailure{SchemaVersion: 1, ID: "unrelated-failure", Cause: "api_error_unknown", Outcome: "not_dispatched", At: now.Add(-2 * time.Minute)}))
	want := originalTask.State
	switch mode {
	case "ready", "legacy_ready", "legacy_plan_ready":
		want = "queued"
	case "offline":
		stopWorker()
		require.Eventually(t, func() bool { return !workerInstanceRunning(owner.Root, verified.WorkerInstance) }, 5*time.Second, 20*time.Millisecond)
	case "desktop_stopped":
		require.NoError(t, m.writeDesktopState(&desktopState{SchemaVersion: 1, ConfigFile: m.ConfigFile(), Desired: map[model.MountID]bool{mount: false}}))
	case "folder_changed":
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Remotes[0].FolderToken = "a-different-folder"
			return nil
		}))
	case "identity_changed":
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Profiles[0].IdentityHash = strings.Repeat("b", 64)
			return nil
		}))
	case "previously_canceled":
		want = "canceled"
	case "source_replaced", "legacy_plan_stale":
		// Same EntryID and account, but a new producer episode replaces the old fault.
		require.NoError(t, s.RecordDirectoryOnline(ctx, e, nil))
		require.NoError(t, s.RecordDirectoryOnline(ctx, e, &model.OnlineFailure{SchemaVersion: 1, ID: "replacement-failure", Cause: "connection_error", Outcome: "not_dispatched", At: now.Add(-2 * time.Minute)}))
		want = "waiting_recheck"
	}

	settings.Model = "corrected"
	diagnostics := make(chan struct{}, 1)
	var probeCount, diagnosisCount atomic.Int32
	if runRecovery {
		settings.UseLearnedRules = true
		settings.LearnRules = false
	} else if runNative {
		server := retainedDiagnosisServer(t, mode, diagnostics, &probeCount, &diagnosisCount)
		defer server.Close()
		settings.Mode, settings.Endpoint, settings.SecretRef = "diagnose", server.URL, "local:"+uuid.NewString()
		require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-original-key")))
	}
	_, err = config.SaveAISettings(ctx, settingsFile, settings.Revision, settings)
	require.NoError(t, err)
	if runNative {
		stopAI()
		require.NoError(t, current.Close())
		runnerCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- m.RunAIRunner(runnerCtx) }()
		t.Cleanup(stop)
		finish := sync.OnceFunc(func() { stop(); require.NoError(t, <-done) })
		defer finish()
		var got ai.Task
		input := struct{ ID string }{originalTask.ID}
		var lastReadErr error
		readTask := func() bool {
			readCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			var observed ai.Task
			lastReadErr = m.callAI(readCtx, "/task", input, &observed)
			if lastReadErr != nil {
				return false
			}
			got = observed
			return true
		}
		if runRecovery {
			require.Eventually(t, func() bool {
				return readTask() && (got.State == "executing_recovery" || got.State == "verifying_recovery" || got.State == "waiting_condition" && dispatchCalls.Load() > 0)
			}, 12*time.Second, 40*time.Millisecond, "verified original capture should prepare its new recovery intent")
			require.Equal(t, originalTask.CycleID, got.CycleID)
			defer func() {
				t.Logf("last state %s (revision %d, status %q, updated %s, due %s), last status read %v, actual controlled original dispatch calls %d",
					got.State, got.Revision, got.LastError, got.UpdatedAt.Format(time.RFC3339Nano), got.NextAt.Format(time.RFC3339Nano), lastReadErr, dispatchCalls.Load())
			}()
			var request model.AIRecoveryRequest
			select {
			case request = <-recovery:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "fresh proven original recovery must reach the original worker once")
			}
			require.Equal(t, originalTask.Target, request.Expected.Target)
			require.Equal(t, request.Digest(), request.ActionHash)
			require.Eventually(t, func() bool { return readTask() && got.State == "verifying_recovery" }, 3*time.Second, 40*time.Millisecond)
			if runUnaccepted {
				var replacement model.AIRecoveryRequest
				select {
				case replacement = <-recovery:
				case <-time.After(receiptObservationWindow):
					require.FailNow(t, "an original unaccepted recovery must be fenced and reissued")
				}
				require.NotEqual(t, request.ActionID, replacement.ActionID)
				require.Equal(t, request.Expected, replacement.Expected)
				require.True(t, lateRejected.Load())
				require.Eventually(t, func() bool { return readTask() && got.State == "completed" && got.CompletedRecovery != nil }, receiptObservationWindow, 100*time.Millisecond)
				require.Equal(t, originalTask.ID, got.ID)
				require.Equal(t, originalTask.CycleID, got.CycleID)
				require.Equal(t, replacement.ActionID, got.CompletedRecovery.ActionID)
				require.EqualValues(t, 2, dispatchCalls.Load())
				require.EqualValues(t, 1, providerReads.Load())
				_, err := s.AIRecoveryIntent(ctx, request.ActionID)
				require.ErrorIs(t, err, store.ErrNotFound)
				return
			}
			finish()
			receiptReady.Store(mode != "cancel_recovery")
			if runMulti {
				secondCtx, stopSecond := context.WithCancel(ctx)
				secondDone := make(chan error, 1)
				go func() { secondDone <- m.RunAIRunner(secondCtx) }()
				finishSecond := sync.OnceFunc(func() { stopSecond(); require.NoError(t, <-secondDone) })
				defer finishSecond()
				if mode == "multi_already_done" {
					require.Eventually(t, func() bool { return readTask() && got.State == "completed" }, receiptObservationWindow, 100*time.Millisecond)
					require.Equal(t, originalTask.ID, got.ID)
					require.Equal(t, originalTask.CycleID, got.CycleID)
					require.NotNil(t, got.CompletedRecovery)
					require.Equal(t, request.ActionID, got.CompletedRecovery.ActionID)
					require.EqualValues(t, 1, dispatchCalls.Load())
					return
				}
				if mode != "multi" {
					require.Eventually(t, func() bool { return readTask() && got.LastError == "retained_progress_unverified" }, receiptObservationWindow, 100*time.Millisecond)
					require.EqualValues(t, 1, dispatchCalls.Load())
					if mode == "multi_late_replaced" {
						require.Equal(t, "executing_recovery", got.State)
						require.Len(t, got.RecoveryHistory, 1)
					}
					return
				}
				var next model.AIRecoveryRequest
				select {
				case next = <-recovery:
				case <-time.After(receiptObservationWindow):
					require.FailNow(t, "verified predecessor did not authorize the next exact action")
				}
				require.NotEqual(t, request.ActionID, next.ActionID)
				require.Equal(t, request.Expected.Target, next.Expected.Target)
				require.Equal(t, request.Expected.Generation, next.Expected.Generation)
				require.Equal(t, "retry_not_dispatched", next.Action.DescriptorID)
				require.Eventually(t, func() bool { return readTask() && got.State == "verifying_recovery" }, 3*time.Second, 40*time.Millisecond)
				finishSecond()
				receiptReady.Store(true)
				lastCtx, stopLast := context.WithCancel(ctx)
				lastDone := make(chan error, 1)
				go func() { lastDone <- m.RunAIRunner(lastCtx) }()
				defer func() { stopLast(); require.NoError(t, <-lastDone) }()
				require.Eventually(t, func() bool { return readTask() && got.State == "completed" }, receiptObservationWindow, 100*time.Millisecond)
				require.Equal(t, originalTask.ID, got.ID)
				require.Equal(t, originalTask.CycleID, got.CycleID)
				require.Len(t, got.RecoveryHistory, 1)
				require.Equal(t, request.ActionID, got.RecoveryHistory[0].ActionID)
				require.NotNil(t, got.CompletedRecovery)
				require.Equal(t, next.ActionID, got.CompletedRecovery.ActionID)
				require.EqualValues(t, 2, dispatchCalls.Load())
				return
			}

			// Turning AI off still permits checking a previously sent action.
			saved, err := config.LoadAISettings(settingsFile)
			require.NoError(t, err)
			saved.Mode = "off"
			_, err = config.SaveAISettings(ctx, settingsFile, saved.Revision, saved)
			require.NoError(t, err)
			resumedCtx, stopResumed := context.WithCancel(ctx)
			resumed := make(chan error, 1)
			go func() { resumed <- m.RunAIRunner(resumedCtx) }()
			finishResumed := sync.OnceFunc(func() { stopResumed(); require.NoError(t, <-resumed) })
			defer finishResumed()
			want := "completed"
			if mode == "cancel_recovery" {
				want = "canceled"
				require.Eventually(t, func() bool {
					cancelCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
					defer cancel()
					return m.callAI(cancelCtx, "/cancel", input, nil) == nil
				}, 4*time.Second, 25*time.Millisecond)
				require.Eventually(t, func() bool { return readTask() && got.CancellationRequested }, 4*time.Second, 40*time.Millisecond)
				receiptReady.Store(true)
			}
			require.Eventually(t, func() bool { return readTask() && got.State == want && got.CompletedRecovery != nil },
				receiptObservationWindow, 100*time.Millisecond, "the restarted runner observes the exact original receipt")
			require.EqualValues(t, 1, dispatchCalls.Load())
			finishResumed()
			old := offlineCoordinatedChargeRepository(t, m, original)
			defer old.Close()
			retained, err := old.Task(ctx, originalTask.ID)
			require.NoError(t, err)
			require.NotNil(t, retained.Recovery)
			require.Equal(t, request.ActionID, retained.Recovery.ActionID)
			require.Equal(t, request.ActionID, retained.CompletedRecovery.ActionID)
			require.Equal(t, originalTask.CycleID, retained.CycleID)
			require.Equal(t, mode == "cancel_recovery", retained.CancellationRequested)
			return
		}
		if mode == "legacy_plan_exhausted" {
			require.Eventually(t, func() bool {
				return readTask() && got.Wait != nil && got.Wait.Reason == ai.WaitCycleBudget
			}, 15*time.Second, 50*time.Millisecond, "old spent model call must count against fresh recapture")
			require.Equal(t, originalTask.CycleID, got.CycleID)
			require.NotNil(t, got.BudgetStop)
			require.EqualValues(t, 1, got.BudgetStop.Used)
			require.Zero(t, diagnosisCount.Load())
			finish()
			old := offlineCoordinatedChargeRepository(t, m, original)
			defer old.Close()
			evidence, err := old.Evidence(ctx, originalTask.ID)
			require.NoError(t, err)
			require.Contains(t, evidence.Archived, originalTask)
			return
		}
		select {
		case <-diagnostics:
		case <-ctx.Done():
			require.FailNow(t, "the original task never reached the controlled Responses endpoint")
		}
		if mode == "cancel" {
			require.Eventually(t, func() bool {
				cancelCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				defer cancel()
				return m.callAI(cancelCtx, "/cancel", input, nil) == nil
			}, 4*time.Second, 25*time.Millisecond)
		}
		want := "completed"
		if mode == "cancel" {
			want = "canceled"
		}
		require.Eventually(t, func() bool { return readTask() && got.State == want }, 6*time.Second, 40*time.Millisecond)
		require.Equal(t, originalTask.ID, got.ID)
		require.Equal(t, originalTask.CycleID, got.CycleID)
		require.GreaterOrEqual(t, captures.Load(), int32(2))
		require.EqualValues(t, 1, diagnosisCount.Load())
		if mode == "diagnose" || mode == "legacy_plan_diagnose" {
			require.Equal(t, "controlled original diagnosis", got.Summary)
		}
		var usage ai.BudgetUsage
		require.Eventually(t, func() bool {
			readCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			return m.callAI(readCtx, "/budget-usage", nil, &usage) == nil
		}, 3*time.Second, 25*time.Millisecond)
		require.Equal(t, originalCharges+int(probeCount.Load()+diagnosisCount.Load()), usage.Used)
		finish()
		old := offlineCoordinatedChargeRepository(t, m, original)
		defer old.Close()
		budget, err := old.BudgetUsage(ctx, usage.Limit, now)
		require.NoError(t, err)
		require.Equal(t, usage.Used, budget.Used, "paid attempts are stored in the original repository")
		if legacyPlan {
			evidence, err := old.Evidence(ctx, originalTask.ID)
			require.NoError(t, err)
			require.Contains(t, evidence.Archived, originalTask)
		}
		return
	}
	var rootCursor string
	require.NoError(t, m.reconcileRetainedHistoricalAI(ctx, currentRoot, &rootCursor))
	old := offlineCoordinatedChargeRepository(t, m, original)
	defer old.Close()
	got, err := old.Task(ctx, originalTask.ID)
	require.NoError(t, err)
	require.Equal(t, want, got.State)
	retainedTasks, err := old.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, retainedTasks, retainedCount, "the retained intake cannot create a task for a newly observed failure")
	require.Equal(t, originalTask.CycleID, got.CycleID)
	require.Equal(t, originalTask.OriginalFailure, got.OriginalFailure)
	if legacySource != "" {
		identity, err := old.ProtectionIdentity(ctx)
		require.NoError(t, err)
		require.Equal(t, legacySource, identity.Source)
	}
	if mode == "legacy_plan_ready" {
		evidence, err := old.Evidence(ctx, originalTask.ID)
		require.NoError(t, err)
		require.Contains(t, evidence.Archived, originalTask)
		require.Nil(t, got.Capture)
		require.Nil(t, got.Response)
	} else if mode == "legacy_plan_stale" {
		require.Empty(t, got.EvidenceArchive)
		require.Equal(t, originalTask.Capture, got.Capture)
		require.Equal(t, originalTask.Response, got.Response)
	}
	if backlog {
		usage, err := old.BudgetUsage(ctx, settings.Budgets.DailyCalls, now)
		require.NoError(t, err)
		require.Equal(t, originalCharges, usage.Used, "queue admission does not reserve a call")
	}
	_, err = current.Task(ctx, originalTask.ID)
	require.ErrorIs(t, err, ai.ErrNotFound)
}

func retainedDiagnosisServer(t *testing.T, mode string, observer chan<- struct{}, probes, diagnoses *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input []struct{ Content []struct{ Text string } } `json:"input"`
		}
		if r.Header.Get("Authorization") != "Bearer controlled-original-key" || json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload.Input) == 0 || len(payload.Input[0].Content) == 0 {
			http.Error(w, "bad controlled request", http.StatusBadRequest)
			return
		}
		var request ai.DecisionRequest
		if json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &request) != nil || request.Kind != "diagnose" {
			http.Error(w, "expected diagnostic request", http.StatusBadRequest)
			return
		}
		summary := "controlled original diagnosis"
		if _, suffix, synthetic := strings.Cut(request.Objective, "exactly "); strings.Contains(request.Objective, "Synthetic protocol probe.") && synthetic {
			probes.Add(1)
			summary, _, _ = strings.Cut(suffix, " and ")
		} else {
			if request.Capture.Expected.InputHash != "controlled" {
				http.Error(w, "missing original captured content", http.StatusBadRequest)
				return
			}
			diagnoses.Add(1)
			select {
			case observer <- struct{}{}:
			default:
			}
			if mode == "cancel" {
				select {
				case <-r.Context().Done():
				case <-time.After(8 * time.Second):
				}
				return
			}
		}
		decision := map[string]any{"schema_version": "1", "task_kind": "diagnose", "assessment": "repairable", "summary": summary, "evidence_refs": []any{}, "patches": []any{}, "decisions": []any{}, "recovery_actions": []any{}, "rule_proposal": nil, "missing_evidence": []any{}, "stop_reason": nil}
		raw, _ := json.Marshal(decision)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(raw)}}}}})
	}))
}
