package manager

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAISharedCooldownUsesScopedProviderDeadlineBeforeTargetCapture(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model = "auto", "https://example.invalid/responses", "fixture"
	s.AllowedMounts = []model.MountID{mount}
	s, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, s)
	require.NoError(t, err)
	stores := make(chan *store.Store, 1)
	workerInstances := make(chan string, 1)
	var captures atomic.Int32
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		worker, err := original(ctx, spec)
		if err != nil {
			return nil, err
		}
		worker.recoveryDescriptorsAI = func() []ai.ActionDescriptor { return ai.RecoveryDescriptors(true) }
		worker.captureAI = func(ctx context.Context, target model.AITarget) (model.AICapture, error) {
			captures.Add(1)
			metadata, err := worker.store.Metadata(ctx, target.EntryID)
			if err != nil || metadata.DirectoryOnline == nil || metadata.DirectoryOnline.Last == nil {
				return model.AICapture{}, model.ErrUnknownResult
			}
			settings, err := m.loadAISettings(ctx)
			if err != nil {
				return model.AICapture{}, err
			}
			return model.AICapture{Kind: model.KindFolder, Expected: model.AIExpected{
				Target: target, InputHash: "individual-input", IdentityDigest: "verified-original", Generation: 1, PolicyRevision: settings.PolicyRevision,
			}, Failure: *metadata.DirectoryOnline.Last}, nil
		}
		stores <- worker.store
		instance, _ := ctx.Value(workerCooldownContextKey{}).(string)
		workerInstances <- instance
		return worker, nil
	}
	_, err = m.Start(ctx, mount, true)
	require.NoError(t, err)
	mountStore := <-stores
	instance := <-workerInstances
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	worker, _, err := readEndpointAt(spec.Paths.Root, mount, m.ConfigFile())
	require.NoError(t, err)
	require.NotEmpty(t, instance)
	require.Equal(t, worker.InstanceID, instance)
	providerScope := func() string {
		digest := m.providerCooldownScope(ctx, spec, instance)
		require.Len(t, digest, 64)
		return digest
	}
	require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
	originalCredential := providerScope()
	now := time.Now().UTC()
	entries := map[string]model.EntryID{}
	for _, fixture := range []struct {
		name, api string
		at        time.Time
		retry     int64
	}{
		{"long-wait", "99991400", now, 900},
		{"short-wait", "99991400", now.Add(-time.Hour), 120},
		{"different-api", "99991401", now.Add(-time.Hour), 120},
		{"later-limited", "99991400", now.Add(-time.Hour), 120},
	} {
		entry, err := mountStore.ObserveEntry(ctx, store.Observation{Remote: fixture.name, Kind: model.KindFolder, Token: "fixture-" + fixture.name})
		require.NoError(t, err)
		f := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Operation: "list_directory", Phase: "directory_refresh", Cause: "rate_limited", Outcome: "not_dispatched", Action: "wait_backoff", APICode: fixture.api, At: fixture.at, RetryAfterSeconds: fixture.retry, ProviderRetryAfterSeconds: fixture.retry, ProviderRequestStartedUnixNano: fixture.at.UnixNano()}
		f.ProviderRequestScope = originalCredential
		if fixture.name == "later-limited" {
			f.Cause = "service_unavailable"
		}
		require.NoError(t, mountStore.RecordDirectoryOnline(ctx, entry, &f))
		entries[fixture.name] = entry.ID
	}
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
	require.NotEqual(t, originalCredential, providerScope())
	require.NoError(t, m.pollAIFailures(ctx, repo))
	before, err := repo.Tasks(ctx)
	require.NoError(t, err)
	testSecrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
	defer testSecrets.Close()
	for _, prior := range before {
		if prior.Target.EntryID == entries["short-wait"] {
			next, err := m.aiProcessor(repo, testSecrets)(ctx, prior)
			require.NoError(t, err)
			require.Equal(t, "diagnosing", next.State, "a previously unseen response under old credentials cannot seed the new epoch")
			captures.Store(0)
		}
	}
	freshLong, err := mountStore.Entry(ctx, entries["long-wait"])
	require.NoError(t, err)
	// Prepare and sync a new settings file while the old one is still
	// active. A request starting before the atomic rename belongs to the old
	// settings even if the new inode's ModTime predates that request.
	path := config.AISettingsPath(m.ConfigFile())
	prepared := filepath.Join(filepath.Dir(path), "prepared-settings")
	newSettings := s
	newSettings.Model, newSettings.Revision, newSettings.PolicyRevision = "new-policy-model", s.Revision+1, s.PolicyRevision+1
	raw, err := json.Marshal(newSettings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(prepared, raw, 0600))
	previousPolicy := providerScope()
	requestBeforePublication := time.Now().UTC()
	lastWrite := requestBeforePublication.Add(-time.Second)
	require.NoError(t, os.Chtimes(prepared, lastWrite, lastWrite))
	require.NoError(t, platform.ReplaceSharedFile(prepared, path))
	s = newSettings
	currentPolicy := providerScope()
	require.NotEqual(t, previousPolicy, currentPolicy)
	delayed := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Operation: "list_directory", Phase: "directory_refresh",
		Cause: "rate_limited", Outcome: "not_dispatched", Action: "wait_backoff", APICode: "99991400", At: time.Now().UTC(),
		RetryAfterSeconds: 900, ProviderRetryAfterSeconds: 900, ProviderRequestStartedUnixNano: requestBeforePublication.UnixNano(), ProviderRequestScope: previousPolicy}
	require.NoError(t, mountStore.RecordDirectoryOnline(ctx, freshLong, &delayed))
	require.NoError(t, m.pollAIFailures(ctx, repo))
	records, err := repo.Tasks(ctx)
	require.NoError(t, err)
	for _, task := range records {
		if task.Target.EntryID != entries["short-wait"] {
			continue
		}
		got, err := m.aiProcessor(repo, testSecrets)(ctx, task)
		require.NoError(t, err)
		require.Equal(t, "diagnosing", got.State, "a pre-publication request cannot establish the new model's provider window")
		captures.Store(0)
	}
	firstNew := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Operation: "list_directory", Phase: "directory_refresh",
		Cause: "rate_limited", Outcome: "not_dispatched", Action: "wait_backoff", APICode: "99991400", At: time.Now().UTC(), RetryAfterSeconds: 900, ProviderRetryAfterSeconds: 900}
	firstNew.ProviderRequestStartedUnixNano = firstNew.At.UnixNano()
	firstNew.ProviderRequestScope = currentPolicy
	require.NoError(t, mountStore.RecordDirectoryOnline(ctx, freshLong, &firstNew))
	latestDeadline := ai.RetryAfterDeadline(firstNew)
	require.NoError(t, m.pollAIFailures(ctx, repo))
	require.NoError(t, repo.Close())
	repo, err = ai.OpenRepository(root)
	require.NoError(t, err)
	tasks, err := repo.Tasks(ctx)
	require.NoError(t, err)
	rows := map[model.EntryID]ai.Task{}
	for _, task := range tasks {
		// History maintenance can report its own account-level wait while
		// these directory failures are pending.
		if task.Target.Type == "profile_history" {
			continue
		}
		require.Equal(t, "directory_entry", task.Target.Type)
		require.NotContains(t, rows, task.Target.EntryID)
		rows[task.Target.EntryID] = task
	}
	require.Len(t, rows, len(entries))
	for _, entry := range entries {
		require.Contains(t, rows, entry)
	}
	require.Equal(t, "waiting_slot", rows[entries["long-wait"]].State)
	secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
	defer secrets.Close()
	process := m.aiProcessor(repo, secrets)
	b := rows[entries["short-wait"]]
	require.Equal(t, "queued", b.State)
	wait, err := process(ctx, b)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", wait.State)
	require.Equal(t, ai.WaitService, wait.Wait.Reason)
	require.True(t, latestDeadline.Equal(wait.Wait.Condition.NotBefore), "share the authenticated upstream deadline")
	require.Zero(t, captures.Load(), "do not capture or contact providers during the verified group cooldown")
	_, err = repo.SaveTask(ctx, wait)
	require.NoError(t, err)
	laterTask := rows[entries["later-limited"]]
	captured, err := process(ctx, laterTask)
	require.NoError(t, err)
	require.Equal(t, "diagnosing", captured.State)
	_, err = repo.SaveTask(ctx, captured)
	require.NoError(t, err)
	later, err := mountStore.Entry(ctx, laterTask.Target.EntryID)
	require.NoError(t, err)
	newCause := firstNew
	newCause.ID, newCause.At, newCause.RetryAfterSeconds = uuid.NewString(), now.Add(-time.Hour), 30
	newCause.ProviderRetryAfterSeconds, newCause.ProviderRequestStartedUnixNano = 0, 0
	newCause.ProviderRequestScope = ""
	require.NoError(t, mountStore.RecordDirectoryOnline(ctx, later, &newCause))
	require.NoError(t, m.pollAIFailures(ctx, repo))
	withStaleClassification, err := repo.Task(ctx, laterTask.ID)
	require.NoError(t, err)
	require.Equal(t, "service_unavailable", withStaleClassification.Failure, "old captured task phase still carries its original cause")
	parked, err := process(ctx, withStaleClassification)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", parked.State, "the pre-capture check uses the latest authenticated intake")
	require.EqualValues(t, 1, captures.Load(), "the older task cannot bypass the current shared delay")
	captures.Store(0)
	c := rows[entries["different-api"]]
	require.Equal(t, "queued", c.State)
	independent, err := process(ctx, c)
	require.NoError(t, err)
	require.Equal(t, "diagnosing", independent.State)
	require.EqualValues(t, 1, captures.Load())
	long, err := mountStore.Entry(ctx, entries["long-wait"])
	require.NoError(t, err)
	newLimit := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Operation: "list_directory", Phase: "directory_refresh",
		Cause: "rate_limited", Outcome: "not_dispatched", Action: "wait_backoff", APICode: "99991400", At: time.Now().UTC(), RetryAfterSeconds: 1800, ProviderRetryAfterSeconds: 1800}
	newLimit.ProviderRequestStartedUnixNano = newLimit.At.UnixNano()
	newLimit.ProviderRequestScope = providerScope()
	require.NoError(t, mountStore.RecordDirectoryOnline(ctx, long, &newLimit))
	require.NoError(t, m.pollAIFailures(ctx, repo))
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	firstExpiry := latestDeadline.Add(time.Second)
	require.NoError(t, m.wakeAIObservedTasks(ctx, repo, scope, worker, firstExpiry))
	stillWaiting, err := repo.Task(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", stillWaiting.State, "newer provider evidence extends the original shared wait")
	require.EqualValues(t, 1, captures.Load(), "checking the extended cooldown never re-captures the target")
	require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
	require.NoError(t, m.wakeAIObservedTasks(ctx, repo, scope, worker, firstExpiry.Add(time.Minute)))
	resumed, err := repo.Task(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", resumed.State, "the old credential's cooldown cannot suppress re-verification after reauthorization")
	require.Equal(t, b.CycleID, resumed.CycleID)
	afterCredentialChange, err := process(ctx, resumed)
	require.NoError(t, err)
	require.Equal(t, "diagnosing", afterCredentialChange.State)
	require.EqualValues(t, 2, captures.Load())
	usage, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, now)
	require.NoError(t, err)
	require.Zero(t, usage.Used)
}
