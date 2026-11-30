package integration

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

type autonomyMaintenanceFixture struct {
	ID           string   `json:"case_id"`
	Scenarios    []string `json:"scenario_ids"`
	Mode         string   `json:"mode"`
	Bodies       []string `json:"bodies,omitempty"`
	RepeatNewest int      `json:"repeat_newest,omitempty"`
	Tail         string   `json:"tail,omitempty"`
	Expected     string   `json:"expected_disposition"`
	Retained     int      `json:"expected_retained,omitempty"`
	ExpectedUsed int      `json:"expected_calls,omitempty"`
}

func runAutonomyMaintenanceObservabilityCases(t *testing.T, plan []ai.AutonomyCase) {
	runFrozenAutonomyFixtures(t, "maintenance-observability", 20, plan, func(t *testing.T, id string, c autonomyMaintenanceFixture) {
		require.Equal(t, id, c.ID)
		require.NotEmpty(t, c.Scenarios)
		require.NotEmpty(t, c.Expected)
		switch c.Mode {
		case "history_scope", "history_resolved", "budget_visibility", "stale_coverage":
			verifyMaintenanceObservability(t, c)
		default:
			verifyAutonomyMaintenance(t, c)
		}
	})
}

type autonomyMaintenanceTrial struct {
	ctx       context.Context
	store     *store.Store
	options   history.Options
	volume    uint64
	repo      *history.Repository
	entry     model.Entry
	policy    history.RetentionPolicy
	versions  []history.Version
	bodies    []string
	catalogue []byte
}

func openMaintenanceTrial(t *testing.T, c autonomyMaintenanceFixture) *autonomyMaintenanceTrial {
	t.Helper()
	require.GreaterOrEqual(t, len(c.Bodies), 3)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()
	worker, err := store.Open(filepath.Join(root, "store"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.Close() })
	scope := store.Scope{MountID: model.MountID(uuid.NewString()), ProfileID: model.ProfileID(uuid.NewString()),
		RemoteID: model.RemoteID(uuid.NewString()), IdentityHash: uuid.NewString(), FolderToken: "history-test-root"}
	require.NoError(t, worker.BindScope(ctx, scope))
	f := &autonomyMaintenanceTrial{ctx: ctx, store: worker, volume: 12 << 30, bodies: append([]string(nil), c.Bodies...)}
	if c.RepeatNewest > 0 {
		n := len(f.bodies) - 1
		f.bodies[n] = strings.Repeat(f.bodies[n], c.RepeatNewest)
	}
	f.options = history.Options{Dir: filepath.Join(root, "maintenance"), ProtectionDomain: filepath.Join(root, "history-protection"),
		ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash, GitExecutable: os.Getenv("DRIVEBRIDGE_TEST_GIT"),
		AvailableSpace: func(string) (uint64, error) { return f.volume, nil }}
	entry, err := worker.EnsureEntry(ctx, "accepted-history.md", model.KindFile)
	require.NoError(t, err)
	f.entry = entry
	for _, body := range f.bodies {
		_, _, err = worker.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	f.reopen(t)
	_, err = f.repo.Ingest(ctx, worker)
	require.NoError(t, err)
	page, err := f.repo.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, page.Versions, len(f.bodies))
	f.versions = page.Versions
	source, watermark, err := worker.HistoryCursor(ctx)
	require.NoError(t, err)
	f.policy = history.RetentionPolicy{MinimumVersions: 1, Now: time.Now().Add(64 * 24 * time.Hour), Acknowledged: map[string]uint64{source: watermark}}
	f.catalogue = f.readCatalogue(t)
	f.verifyOriginal(t)
	return f
}

func (f *autonomyMaintenanceTrial) reopen(t *testing.T) {
	t.Helper()
	repo, err := history.Open(f.ctx, f.options)
	require.NoError(t, err)
	f.repo = repo
}

func (f *autonomyMaintenanceTrial) readCatalogue(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.options.Dir, "active.json"))
	require.NoError(t, err)
	return raw
}

func (f *autonomyMaintenanceTrial) verifyOriginal(t *testing.T) {
	t.Helper()
	require.Equal(t, f.catalogue, f.readCatalogue(t), "prepublication must preserve the original catalogue")
	for i, version := range f.versions {
		raw, err := f.repo.Read(f.ctx, version.ID, "local")
		require.NoError(t, err)
		require.Equal(t, f.bodies[len(f.bodies)-1-i], string(raw))
	}
}

func (f *autonomyMaintenanceTrial) ready(t *testing.T, job history.MaintenanceJob) history.MaintenanceJob {
	t.Helper()
	b := history.MaintenanceBudget{MaxVersions: 8, MaxBytes: 256 << 10}
	for range 25 {
		if job.Phase == "ready_to_verify" {
			return job
		}
		next, err := f.repo.StepMaintenance(f.ctx, job, b)
		require.NoError(t, err)
		require.Equal(t, job.ID, next.ID)
		require.Equal(t, job.CandidateEpoch, next.CandidateEpoch)
		job = next
	}
	t.Fatal("maintenance did not reach its bounded publish checkpoint")
	return history.MaintenanceJob{}
}

func verifyAutonomyMaintenance(t *testing.T, c autonomyMaintenanceFixture) {
	t.Helper()
	f := openMaintenanceTrial(t, c)
	ctx := f.ctx
	newest, oldest := f.versions[0], f.versions[len(f.versions)-1]
	if c.Mode == "low_space" || c.Mode == "space_returns" || c.Mode == "protected_over_budget" {
		var expected error
		if c.Mode == "protected_over_budget" {
			f.policy.MaxBytes = newest.Bodies["local"].Size - 1
			expected = history.ErrMaintenanceProtectedBudget
		} else {
			f.volume = 1 << 20
			expected = history.ErrMaintenanceLowSpace
		}
		job, err := f.repo.StartMaintenance(ctx, f.policy)
		require.ErrorIs(t, err, expected)
		var report *history.MaintenanceSpaceError
		require.ErrorAs(t, err, &report)
		require.Empty(t, job.ID)
		require.NoFileExists(t, filepath.Join(f.options.Dir, "compact-job.json"))
		f.verifyOriginal(t)
		if c.Mode != "space_returns" {
			require.Equal(t, c.Expected, expected.Error())
			return
		}
		f.volume = 12 << 30
	}
	if c.Mode == "resume_version" {
		require.NoError(t, f.repo.Pin(ctx, oldest.ID, true))
	}
	if c.Mode == "retired_reader" {
		stream, err := f.repo.OpenBody(ctx, newest.ID, "local")
		require.NoError(t, err)
		defer stream.Close()
		verifyMaintenanceRetirement(t, f, c, stream)
		return
	}
	job, err := f.repo.StartMaintenance(ctx, f.policy)
	require.NoError(t, err)
	require.NotEmpty(t, job.SourceHead)
	require.NotEmpty(t, job.CandidateEpoch)
	one := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 16 << 10}
	switch c.Mode {
	case "resume_version", "resume_blob":
		first, err := f.repo.StepMaintenance(ctx, job, one)
		require.NoError(t, err)
		if c.Mode == "resume_version" {
			require.Equal(t, 1, first.CompletedVersions)
			require.NotEmpty(t, first.CandidateHead)
		} else {
			require.Equal(t, one.MaxBytes, first.CopiedBytesInVersion)
			require.Zero(t, first.CompletedVersions)
		}
		f.reopen(t)
		resumed, err := f.repo.ResumeMaintenance(ctx, f.policy)
		require.NoError(t, err)
		require.Equal(t, first, resumed)
		next, err := f.repo.StepMaintenance(ctx, resumed, one)
		require.NoError(t, err)
		if c.Mode == "resume_version" {
			require.Equal(t, 2, next.CompletedVersions)
		} else {
			require.Equal(t, 2*one.MaxBytes, next.CopiedBytesInVersion)
		}
		f.verifyOriginal(t)
		job = next
	case "policy_supersedes", "obsolete_low_space":
		_, err := f.repo.StepMaintenance(ctx, job, one)
		require.NoError(t, err)
		f.policy.MinimumVersions = 2
		_, err = f.repo.ResumeMaintenance(ctx, f.policy)
		require.ErrorIs(t, err, history.ErrMaintenancePolicyChanged)
		if c.Mode == "obsolete_low_space" {
			f.volume = 1 << 20
			_, err = f.repo.StartMaintenance(ctx, f.policy)
			require.ErrorIs(t, err, history.ErrMaintenanceLowSpace)
			foreign := filepath.Join(f.options.Dir, "epochs", uuid.NewString(), "history.git")
			require.NoError(t, os.MkdirAll(foreign, 0700))
			removed, err := f.repo.ReclaimAbandonedMaintenance(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, removed)
			require.NoDirExists(t, filepath.Join(f.options.Dir, filepath.FromSlash(job.CandidateEpoch)))
			require.DirExists(t, foreign)
			f.volume = 12 << 30
		}
		fresh, err := f.repo.StartMaintenance(ctx, f.policy)
		require.NoError(t, err)
		require.NotEqual(t, fresh.ID, job.ID)
		require.Equal(t, fresh.SourceHead, job.SourceHead)
		_, err = f.repo.StepMaintenance(ctx, job, one)
		require.ErrorIs(t, err, history.ErrMaintenanceChanged)
		f.verifyOriginal(t)
		job = fresh
	case "source_tail":
		_, err := f.repo.StepMaintenance(ctx, job, one)
		require.NoError(t, err)
		_, _, err = f.store.Stage(ctx, f.entry.ID, nil, strings.NewReader(c.Tail))
		require.NoError(t, err)
		ingested, err := f.repo.Ingest(ctx, f.store)
		require.NoError(t, err)
		require.Positive(t, ingested.Archived)
		source, watermark, err := f.store.HistoryCursor(ctx)
		require.NoError(t, err)
		f.policy.Acknowledged[source] = watermark
	}
	job = f.ready(t, job)
	snapshot := func(context.Context) (history.RetentionPolicy, error) { return f.policy, nil }
	var expected error
	switch c.Mode {
	case "corrupt_candidate":
		oid := newest.Bodies["local"].OID
		name := filepath.Join(f.options.Dir, filepath.FromSlash(job.CandidateEpoch), "objects", oid[:2], oid[2:])
		require.NoError(t, os.Chmod(name, 0600))
		require.NoError(t, os.WriteFile(name, []byte("corrupt candidate only"), 0600))
		expected = history.ErrIntegrity
	case "late_pin", "expand_after_pin":
		require.NoError(t, f.repo.Pin(ctx, oldest.ID, true))
		expected = history.ErrMaintenanceChanged
	case "late_lease":
		stream, err := f.repo.OpenBody(ctx, oldest.ID, "local")
		require.NoError(t, err)
		defer stream.Close()
		require.Equal(t, f.bodies[0], string(requireMaintenanceContents(t, stream)))
		expected = history.ErrMaintenanceChanged
	case "worker_unavailable":
		expected = errors.New("authenticated worker protection unavailable")
		snapshot = func(context.Context) (history.RetentionPolicy, error) { return history.RetentionPolicy{}, expected }
	case "source_tail":
		require.Equal(t, 1, job.TailVersions)
	}
	if expected != nil {
		result, err := f.repo.PublishMaintenance(ctx, job, snapshot)
		require.ErrorIs(t, err, expected)
		require.Empty(t, result.Epoch)
		f.verifyOriginal(t)
		if c.Mode != "expand_after_pin" {
			require.Equal(t, c.Expected, "guard")
			return
		}
		expanded, ok, err := f.repo.ExpandMaintenance(ctx, err)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, job.ID, expanded.ID)
		require.Equal(t, job.CandidateEpoch, expanded.CandidateEpoch)
		require.Equal(t, c.Retained, expanded.PlannedVersions)
		job = f.ready(t, expanded)
	}
	published, err := f.repo.PublishMaintenance(ctx, job, snapshot)
	require.NoError(t, err)
	require.Equal(t, "published", c.Expected)
	require.Equal(t, c.Retained, published.Retained)
	require.Equal(t, job.CandidateEpoch, published.Epoch)
	require.NotEqual(t, f.catalogue, f.readCatalogue(t))
	f.reopen(t)
	reopened, err := f.repo.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, reopened.Versions, c.Retained)
	body, err := f.repo.Read(ctx, newest.ID, "local")
	require.NoError(t, err)
	require.Equal(t, f.bodies[len(f.bodies)-1], string(body))
	switch c.Mode {
	case "resume_version", "expand_after_pin":
		body, err := f.repo.Read(ctx, oldest.ID, "local")
		require.NoError(t, err)
		require.Equal(t, f.bodies[0], string(body))
	case "source_tail":
		body, err := f.repo.Read(ctx, reopened.Versions[0].ID, "local")
		require.NoError(t, err)
		require.Equal(t, c.Tail, string(body))
	default:
		_, err := f.repo.Read(ctx, oldest.ID, "local")
		require.ErrorIs(t, err, history.ErrBodyUnavailable)
	}
	if c.Mode == "retirement_unavailable" {
		oldEpoch := filepath.Join(f.options.Dir, filepath.FromSlash(job.SourceEpoch))
		blocked := errors.New("original root cannot provide an authenticated snapshot")
		count, err := f.repo.ReclaimRetiredHistory(ctx, time.Now().Add(8*24*time.Hour), func(context.Context) (history.RetentionPolicy, func(), error) {
			return history.RetentionPolicy{}, nil, blocked
		})
		require.ErrorIs(t, err, blocked)
		require.Zero(t, count)
		require.DirExists(t, oldEpoch)
	}
}

func verifyMaintenanceRetirement(t *testing.T, f *autonomyMaintenanceTrial, c autonomyMaintenanceFixture, stream io.ReadCloser) {
	t.Helper()
	ctx := f.ctx
	job, err := f.repo.StartMaintenance(ctx, f.policy)
	require.NoError(t, err)
	job = f.ready(t, job)
	published, err := f.repo.PublishMaintenance(ctx, job, func(context.Context) (history.RetentionPolicy, error) { return f.policy, nil })
	require.NoError(t, err)
	require.Equal(t, c.Retained, published.Retained)
	snapshot := func(context.Context) (history.RetentionPolicy, func(), error) { return f.policy, nil, nil }
	now := time.Now().Add(8 * 24 * time.Hour)
	n, err := f.repo.ReclaimRetiredHistory(ctx, now, snapshot)
	require.NoError(t, err)
	require.Zero(t, n)
	oldEpoch := filepath.Join(f.options.Dir, filepath.FromSlash(job.SourceEpoch))
	require.DirExists(t, oldEpoch)
	first := f.bodies[len(f.bodies)-1]
	require.Equal(t, first, string(requireMaintenanceContents(t, stream)))
	require.NoError(t, stream.Close())
	n, err = f.repo.ReclaimRetiredHistory(ctx, now, snapshot)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, "retired_after_close", c.Expected)
	require.NoDirExists(t, oldEpoch)
	live, err := f.repo.Read(ctx, f.versions[0].ID, "local")
	require.NoError(t, err)
	require.Equal(t, first, string(live))
}

func requireMaintenanceContents(t *testing.T, stream io.Reader) []byte {
	t.Helper()
	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	return body
}

func verifyMaintenanceObservability(t *testing.T, c autonomyMaintenanceFixture) {
	t.Helper()
	if c.Mode == "stale_coverage" {
		f := newAutonomyDiscoveryTrial(t, autonomyDiscoveryFixture{Source: "directory", Count: 4})
		ctx := f.h.ctx
		page := f.page(t, 0, 0, 50)
		_, err := f.repo.AcceptFailurePage(ctx, f.scope, page, 1)
		require.NoError(t, err)
		prior, err := f.repo.FailureCursor(ctx, f.scope)
		require.NoError(t, err)
		require.True(t, prior.Complete)
		require.NoError(t, f.repo.NoteFailureScan(ctx, f.scope, c.Expected, "runtime_stopped"))
		overview, err := f.repo.FailureOverview(ctx, nil, f.scope.ConfigID, "", 1)
		require.NoError(t, err)
		require.Len(t, overview.Tasks, 1)
		require.Equal(t, 4, overview.Health.Domains["directory"])
		require.Len(t, overview.Health.Scans, 1)
		require.Equal(t, c.Expected, overview.Health.Scans[0].State)
		require.False(t, overview.Health.Scans[0].Complete)
		require.Equal(t, prior.After, overview.Health.Scans[0].After)
		require.Zero(t, discoveryProviderWrites(f.h))
		return
	}
	ctx := context.Background()
	temp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(temp, "observability")
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer func() { _ = repo.Close() }()
	if c.Mode == "budget_visibility" {
		now := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Hour)
		limits := config.DefaultAISettings().Budgets
		limits.DailyCalls = c.ExpectedUsed
		for i := range c.ExpectedUsed {
			call, err := repo.ReserveCall(ctx, "persistent-typed-cycle", "diagnose", limits, now)
			require.NoError(t, err)
			if i == 0 {
				require.NoError(t, repo.FinishCall(ctx, call, ai.Usage{InputTokens: 47, OutputTokens: 12}, now))
			}
		}
		require.NoError(t, repo.Close())
		repo, err = ai.OpenRepository(root)
		require.NoError(t, err)
		usage, err := repo.BudgetUsage(ctx, limits.DailyCalls, now)
		require.NoError(t, err)
		require.Equal(t, c.ExpectedUsed, usage.Used)
		require.Equal(t, c.ExpectedUsed-1, usage.UnknownUsageCalls)
		require.Equal(t, int64(47), usage.InputTokens)
		require.Equal(t, int64(12), usage.OutputTokens)
		require.Zero(t, usage.Remaining)
		_, err = repo.ReserveCall(ctx, "different-original-cycle", "diagnose", limits, now)
		require.ErrorIs(t, err, ai.ErrBudget)
		require.Equal(t, "daily_exhausted", c.Expected)
		return
	}
	scope := ai.FailureScope{ConfigID: "controlled", ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: "fixture-account", RepositoryID: uuid.NewString()}
	page, err := repo.ObserveHistoryFailure(ctx, scope, model.HistoryStatus{MaintenanceError: "over_budget_protected", OverBudget: true, Bytes: 4096, BudgetBytes: 3072})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "over_budget_protected", page.Items[0].Failure.Cause)
	_, err = repo.AcceptFailurePage(ctx, scope, page, 3)
	require.NoError(t, err)
	tasks, err := repo.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	original := tasks[0]
	require.Equal(t, "waiting_maintenance", original.State)
	require.Equal(t, scope.ProfileID, original.Target.ProfileID)
	require.Equal(t, scope.RepositoryID, original.Target.RepositoryID)
	require.Empty(t, original.Target.MountID)
	require.Empty(t, original.Target.EntryID)
	require.NotEmpty(t, original.OwnerKey)
	if c.Mode == "history_resolved" {
		page, err = repo.ObserveHistoryFailure(ctx, scope, model.HistoryStatus{State: "ready"})
		require.NoError(t, err)
		require.Len(t, page.Removed, 1)
		_, err = repo.AcceptFailurePage(ctx, scope, page, 3)
		require.NoError(t, err)
		observed, err := repo.Task(ctx, original.ID)
		require.NoError(t, err)
		require.Equal(t, original.CycleID, observed.CycleID)
		require.Equal(t, original.OwnerKey, observed.OwnerKey)
		require.Equal(t, c.Expected, observed.State)
		require.Nil(t, observed.Resolution)
	} else {
		require.Equal(t, c.Expected, original.State)
	}
}
