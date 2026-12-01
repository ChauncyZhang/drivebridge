package ai

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestOriginalDailyChargeUsesExactOriginalRevisionAndUTCDate(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(pipelineDir(t), "ai")
	repo, err := OpenRepository(root)
	require.NoError(t, err)
	day := time.Date(2030, 2, 3, 0, 0, 0, 0, time.UTC)
	limits := config.DefaultAISettings().Budgets
	old, err := repo.ReserveCall(ctx, "previous-day", "diagnose", limits, day.Add(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, repo.FinishCall(ctx, old, Usage{InputTokens: 9, OutputTokens: 5}, day.Add(-time.Second)))
	for _, kind := range []string{"diagnose", "learn_rule"} {
		_, err = repo.ReserveCall(ctx, "current-original", kind, limits, day)
		require.NoError(t, err)
	}
	bootstrap := bootstrapRequest(root)
	before, err := repo.RepositoryBootstrap(ctx, bootstrap)
	require.NoError(t, err)
	req := RepositoryDailyChargeRequest{Bootstrap: bootstrap, Snapshot: before, DayUTC: "2030-02-03"}
	charge, err := repo.RepositoryDailyCharge(ctx, req)
	require.NoError(t, err)
	require.True(t, ValidRepositoryDailyCharge(req, charge))
	require.Equal(t, 2, charge.Calls)
	require.NotEmpty(t, charge.CounterSHA256)
	forged := charge
	forged.OriginalRevision++
	require.False(t, ValidRepositoryDailyCharge(req, forged))
	_, err = repo.ReserveCall(ctx, "new-accepted-reservation", "diagnose", limits, day)
	require.NoError(t, err)
	_, err = repo.RepositoryDailyCharge(ctx, req)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.NoError(t, repo.Close())
	after, err := ReadRepositoryBootstrap(ctx, bootstrap)
	require.NoError(t, err)
	req.Snapshot = after
	path := filepath.Join(root, "ai.db")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	charge, err = ReadRepositoryDailyCharge(ctx, req)
	require.NoError(t, err)
	require.True(t, ValidRepositoryDailyCharge(req, charge))
	require.Equal(t, 3, charge.Calls)
	req.DayUTC = "2030-02-04"
	absent, err := ReadRepositoryDailyCharge(ctx, req)
	require.NoError(t, err)
	require.Zero(t, absent.Calls)
	require.Empty(t, absent.CounterSHA256)
	req.DayUTC = "2030-02-31"
	_, err = ReadRepositoryDailyCharge(ctx, req)
	require.ErrorIs(t, err, model.ErrIdentityChanged)
	final, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, final, "typed budget evidence must never migrate or charge the repository")
	require.Equal(t, after.FileIdentity, charge.OriginalFileIdentity)
}

func TestOriginalDailyChargeRejectsMalformedCountersAndMissingOriginal(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []string{`{"Calls":-1}`, `{"not_the_counter":100}`, `{"Calls":null}`, `{"Calls":1,"Calls":0}`, `{"Calls":1.5}`} {
		t.Run(raw, func(t *testing.T) {
			root := filepath.Join(pipelineDir(t), "ai")
			repo, err := OpenRepository(root)
			require.NoError(t, err)
			require.NoError(t, repo.update(ctx, func(tx *bolt.Tx) error {
				return tx.Bucket([]byte("budgets")).Put([]byte("day:2030-02-03"), []byte(raw))
			}))
			require.NoError(t, repo.Close())
			bootstrap := bootstrapRequest(root)
			observed, err := ReadRepositoryBootstrap(ctx, bootstrap)
			require.NoError(t, err)
			req := RepositoryDailyChargeRequest{Bootstrap: bootstrap, Snapshot: observed, DayUTC: "2030-02-03"}
			charge, err := ReadRepositoryDailyCharge(ctx, req)
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			require.Equal(t, RepositoryDailyCharge{}, charge)
			path := filepath.Join(root, "ai.db")
			require.NoError(t, os.Rename(path, path+".original"))
			charge, err = ReadRepositoryDailyCharge(ctx, req)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.Equal(t, RepositoryDailyCharge{}, charge)
		})
	}
}

func TestOriginalDailyAdmissionRejectsReservationFromPreviousUTCDate(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(pipelineDir(t), "ai")
	repo, err := OpenRepository(root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	var admissions, releases int
	active := repo.WithBudgetAdmission(func(_ context.Context, _ CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		admissions++
		return CoordinatedBudgetUsage{}, func(context.Context, string) error {
			t.Error("an expired UTC date must not seal a reservation")
			return nil
		}, func() { releases++ }, nil
	})
	now := time.Now().UTC()
	beforeDay := now.AddDate(0, 0, -1)
	id, err := active.ReserveCall(ctx, "crossed-day", "diagnose", config.DefaultAISettings().Budgets, beforeDay)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Empty(t, id)
	require.Equal(t, 1, admissions)
	require.Equal(t, 1, releases)
	usage, err := repo.BudgetUsage(ctx, 100, beforeDay)
	require.NoError(t, err)
	require.Zero(t, usage.Used)
}

func TestOriginalDailyChargeMatchesImmutableAttemptWhenDayCountIsUnchanged(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(pipelineDir(t), "ai")
	repo, err := OpenRepository(root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	now := time.Date(2030, 2, 3, 0, 0, 0, 0, time.UTC)
	id, err := repo.ReserveCall(ctx, "exact-original-cycle", "diagnose", config.DefaultAISettings().Budgets, now)
	require.NoError(t, err)
	bootstrap := bootstrapRequest(root)
	snapshot, err := repo.RepositoryBootstrap(ctx, bootstrap)
	require.NoError(t, err)
	req := RepositoryDailyChargeRequest{Bootstrap: bootstrap, Snapshot: snapshot, DayUTC: "2030-02-03", SealAttempt: id}
	sealed, err := repo.RepositoryDailyCharge(ctx, req)
	require.NoError(t, err)
	require.NotEmpty(t, sealed.SealedAttemptSHA256)
	require.NoError(t, repo.FinishCall(ctx, id, Usage{InputTokens: 9, OutputTokens: 5}, now.Add(time.Second)))
	req.Snapshot, err = repo.RepositoryBootstrap(ctx, bootstrap)
	require.NoError(t, err)
	req.SealAttempt = ""
	req.ExpectedAttempts = map[string]string{id: sealed.SealedAttemptSHA256}
	retained, err := repo.RepositoryDailyCharge(ctx, req)
	require.NoError(t, err)
	require.Equal(t, sealed.Calls, retained.Calls)
	require.Equal(t, sealed.CounterSHA256, retained.CounterSHA256)
	require.NoError(t, repo.update(ctx, func(tx *bolt.Tx) error {
		var a attempt
		if err := aiGet(tx, "attempts", id, &a); err != nil {
			return err
		}
		a.Cycle = "different-prior-intent"
		return aiPut(tx, "attempts", id, a)
	}))
	req.Snapshot, err = repo.RepositoryBootstrap(ctx, bootstrap)
	require.NoError(t, err)
	stale, err := repo.RepositoryDailyCharge(ctx, req)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.Equal(t, RepositoryDailyCharge{}, stale)
}

func TestOriginalDailyCallContextCannotOutliveTheChargedUTCDate(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(pipelineDir(t), "ai")
	repo, err := OpenRepository(root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	started := midnight.Add(-time.Second)
	id, err := repo.ReserveCall(ctx, "near-day-boundary", "diagnose", config.DefaultAISettings().Budgets, started)
	require.NoError(t, err)
	active := repo.WithBudgetAdmission(func(context.Context, CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		t.Fatal("reading a committed reservation must not acquire a second charge")
		return CoordinatedBudgetUsage{}, nil, nil, nil
	})
	call, closeCall, err := active.CallContext(ctx, id)
	defer closeCall()
	if !time.Now().UTC().Before(midnight) {
		require.ErrorIs(t, err, model.ErrVersionChanged)
		return
	}
	require.NoError(t, err)
	deadline, ok := call.Deadline()
	require.True(t, ok)
	require.False(t, deadline.After(midnight), "a prior-day reservation cannot dispatch after crossing UTC midnight")
}

func TestOriginalCycleChargeUsesPriorDayAndExactRequestedKeys(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(pipelineDir(t), "ai")
	repo, err := OpenRepository(root)
	require.NoError(t, err)
	defer repo.Close()
	now := time.Date(2031, 2, 15, 3, 15, 0, 0, time.UTC)
	before := now.Add(-24 * time.Hour)
	limits := config.DefaultAISettings().Budgets
	reserved, err := repo.ReserveCall(ctx, "old-cycle", "diagnose", limits, before)
	require.NoError(t, err)
	require.NoError(t, repo.FinishCall(ctx, reserved, Usage{}, before.Add(5*time.Second)))
	_, err = repo.ReserveCall(ctx, "old-cycle", "learn_rule", limits, before.Add(time.Minute))
	require.NoError(t, err)
	require.NoError(t, repo.ReservePlan(ctx, "old-cycle", "original-candidate"))
	initial := RepositoryBootstrapRequest{Root: root, ConfigID: repositoryProtectionScope().ConfigID, Fence: uuid.NewString()}
	header, err := repo.RepositoryBootstrap(ctx, initial)
	require.NoError(t, err)
	req := RepositoryDailyChargeRequest{Bootstrap: initial, Snapshot: header, DayUTC: now.Format(time.DateOnly),
		At: now, Cycles: []string{"old-cycle", "absent-cycle"}}
	charge, err := repo.RepositoryDailyCharge(ctx, req)
	require.NoError(t, err)
	require.True(t, ValidRepositoryDailyCharge(req, charge))
	require.Zero(t, charge.Calls, "the UTC-day counter is independent of the original cycle")
	original := charge.Cycles["old-cycle"]
	require.Equal(t, 1, original.Calls)
	require.Equal(t, 1, original.Learning)
	require.Equal(t, 5*time.Second, original.Spent)
	require.Equal(t, 95*time.Second, original.Active)
	require.Equal(t, []string{"original-candidate"}, original.Plans)
	require.Equal(t, RepositoryCycleCharge{}, charge.Cycles["absent-cycle"])

	delete(charge.Cycles, "absent-cycle")
	require.False(t, ValidRepositoryDailyCharge(req, charge))
	req.Cycles = []string{"old-cycle", "old-cycle"}
	_, err = repo.RepositoryDailyCharge(ctx, req)
	require.ErrorIs(t, err, model.ErrIdentityChanged)
}
