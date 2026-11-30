package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func waitingFixture(t *testing.T) (*Repository, Task, FailureScope) {
	t.Helper()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	if _, err := r.AcceptFailurePage(context.Background(), scope, intakeFixturePage(scope, 1), 20); err != nil {
		t.Fatal(err)
	}
	task := intakeTask(t, r, "entry-1")
	task.State = "diagnosing"
	task.Capture = &model.AICapture{Expected: model.AIExpected{Target: task.Target, Generation: 1, InputHash: "original-input", IdentityDigest: "identity-seal", PolicyRevision: 1}}
	return r, task, scope
}

func saveWaitingFixture(t *testing.T, r *Repository, task Task, reason WaitReason, condition ResumeCondition, now time.Time) Task {
	t.Helper()
	task = waitTask(task, reason, condition, now)
	saved, err := r.SaveTask(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func finishFixtureCalls(t *testing.T, r *Repository, task Task, n int, limits config.AIBudgets, now time.Time) {
	t.Helper()
	for i := 0; i < n; i++ {
		id, err := r.ReserveCall(context.Background(), task.CycleID, "diagnose", limits, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.FinishCall(context.Background(), id, Usage{}, now); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWaitingReadmitsOnlyWithOriginalInstallationDailyBudget(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 23, 59, 59, 0, time.UTC)
	nextDay := now.Add(time.Second)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls = 2
	finishFixtureCalls(t, r, task, 1, limits, now)
	task = saveWaitingFixture(t, r, task, WaitAIConfiguration,
		ResumeCondition{Event: "model_configuration_changed", Epoch: "old"}, now)
	var checked, released int
	coordinated := r.WithBudgetAdmission(func(_ context.Context, req CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		checked++
		require.False(t, req.Adopt, "wake must not register a reservation")
		require.True(t, req.SeparateCycles)
		require.Equal(t, []string{task.CycleID}, req.Cycles)
		used := CoordinatedBudgetUsage{ByCycle: map[string]CoordinatedCycleBudgetUsage{task.CycleID: {}}}
		if req.At.Before(nextDay) {
			used.DailyCalls = 1 // A different retained StateDir used the remaining call.
		}
		return used, nil, func() { released++ }, nil
	})
	event := WakeEvent{Scope: scope, Kind: "model_configuration_changed", Mode: "auto", MountRunning: true,
		ModelConfigured: true, Epoch: "corrected", Budgets: limits}
	ids, err := coordinated.WakeEligible(ctx, event, now)
	require.NoError(t, err)
	require.Empty(t, ids, "an old StateDir charge still counts against today's limit")
	after, err := coordinated.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, WaitDailyBudget, after.Wait.Reason)
	require.EqualValues(t, 2, after.BudgetStop.Used)
	require.Equal(t, nextDay, after.Wait.Condition.NotBefore)

	event.Kind = "day_boundary"
	ids, err = coordinated.WakeEligible(ctx, event, nextDay)
	require.NoError(t, err)
	require.Equal(t, []string{task.ID}, ids)
	after, err = coordinated.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task.CycleID, after.CycleID)
	require.Len(t, after.WaitHistory, 2)
	require.Equal(t, 2, checked)
	require.Equal(t, checked, released)
	usage, err := r.BudgetUsage(ctx, limits.DailyCalls, nextDay)
	require.NoError(t, err)
	require.Zero(t, usage.Used, "a wake cannot charge the new day")
}

func TestWaitingActiveTimeRecoversAfterPeerReservationSettles(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx, now := context.Background(), time.Now().UTC()
	limits := config.DefaultAISettings().Budgets
	task = saveWaitingFixture(t, r, task, WaitAIConfiguration,
		ResumeCondition{Event: "model_configuration_changed", Epoch: "old"}, now)
	active := 5 * time.Minute
	coordinated := r.WithBudgetAdmission(func(_ context.Context, req CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		require.Equal(t, []string{task.CycleID}, req.Cycles)
		used := CoordinatedBudgetUsage{ByCycle: map[string]CoordinatedCycleBudgetUsage{task.CycleID: {Active: active}}}
		return used, nil, func() {}, nil
	})
	event := WakeEvent{Scope: scope, Kind: "model_configuration_changed", Mode: "auto", MountRunning: true,
		ModelConfigured: true, Epoch: "corrected", Budgets: limits}
	ids, err := coordinated.WakeEligible(ctx, event, now)
	require.NoError(t, err)
	require.Empty(t, ids)
	parked, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, WaitCycleBudget, parked.Wait.Reason)
	require.Equal(t, "cycle_active_seconds", parked.BudgetStop.Dimension)

	event.Kind = "budget_changed"
	ids, err = coordinated.WakeEligible(ctx, event, now.Add(time.Second))
	require.NoError(t, err)
	require.Empty(t, ids)
	stillParked, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, parked.Revision, stillParked.Revision, "an unchanged check does not rewrite wait history")

	active -= 30 * time.Second
	ids, err = coordinated.WakeEligible(ctx, event, now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, []string{task.ID}, ids, "the original reservation settled below the fixed time cap")
	queued, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task.CycleID, queued.CycleID)
}

func TestWaitingDailyBudgetUsesRealUTCBoundaryAndSurvivesRestart(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx := context.Background()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls = 1
	now := time.Date(2026, 11, 27, 23, 59, 59, 0, time.UTC)
	nextDay := now.Add(time.Second)
	finishFixtureCalls(t, r, task, 1, limits, now)
	task.LastError = "budget_exhausted"
	task.BudgetStop = &BudgetLimit{Dimension: "daily_calls", Used: 1, Limit: 1}
	task = saveWaitingFixture(t, r, task, WaitDailyBudget, ResumeCondition{Event: "day_boundary", NotBefore: nextDay}, now)
	if due, err := r.DueTasks(ctx, nextDay.Add(time.Hour), 20); err != nil || len(due) != 0 {
		t.Fatal("waiting task entered execution before eligibility check", err)
	}
	event := WakeEvent{Scope: scope, Kind: "day_boundary", Mode: "auto", MountRunning: true, PolicyRevision: 1, Budgets: limits}
	if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 0 {
		t.Fatal("daily wait woke before UTC boundary", err)
	}
	dir := r.dir
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ids, err := r.WakeEligible(ctx, event, nextDay)
	if err != nil || len(ids) != 1 || ids[0] != task.ID {
		t.Fatal("eligible original task did not wake after restart", ids, err)
	}
	got, err := r.Task(ctx, task.ID)
	if err != nil || got.State != "queued" || got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || got.Capture != nil || got.Wait != nil || len(got.WaitHistory) != 1 || got.LastError != "budget_exhausted" {
		t.Fatalf("wake lost history, identity or recapture boundary: %+v %v", got, err)
	}
	if _, err := r.ReserveCall(ctx, task.CycleID, "diagnose", limits, nextDay); err != nil {
		t.Fatal("new day did not restore daily availability", err)
	}
	if _, err := r.ReserveCall(ctx, task.CycleID, "diagnose", limits, nextDay); !errors.Is(err, ErrBudget) {
		t.Fatal("wake reset or bypassed daily consumption", err)
	}
}

func TestWaitingCycleLimitCannotResetByDayOrSettingsRevision(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx := context.Background()
	limits := config.DefaultAISettings().Budgets
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	finishFixtureCalls(t, r, task, 8, limits, now)
	task.LastError = "budget_exhausted"
	task.BudgetStop = &BudgetLimit{Dimension: "cycle_calls", Used: 8, Limit: 8}
	task = saveWaitingFixture(t, r, task, WaitCycleBudget, ResumeCondition{Event: "budget_changed"}, now)
	event := WakeEvent{Scope: scope, Kind: "day_boundary", Mode: "auto", MountRunning: true, PolicyRevision: 9, Budgets: limits}
	if ids, err := r.WakeEligible(ctx, event, now.Add(24*time.Hour)); err != nil || len(ids) != 0 {
		t.Fatal("cross-day/policy change reset original cycle", err)
	}
	event.Kind = "budget_changed"
	if ids, err := r.WakeEligible(ctx, event, now.Add(24*time.Hour)); err != nil || len(ids) != 0 {
		t.Fatal("unchanged limits bought a new cycle", err)
	}
	event.Budgets.CycleCalls = 9 // controlled explicit user increase, not a revision reset
	if ids, err := r.WakeEligible(ctx, event, now.Add(24*time.Hour)); err != nil || len(ids) != 1 {
		t.Fatal("explicit configurable increase did not resume original cycle", err)
	}
	if _, err := r.ReserveCall(ctx, task.CycleID, "diagnose", event.Budgets, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReserveCall(ctx, task.CycleID, "diagnose", event.Budgets, now.Add(24*time.Hour)); !errors.Is(err, ErrBudget) {
		t.Fatal("old eight calls were discarded", err)
	}
}

func TestWaitingWakeRequiresChangedConditionLiveMountAndSameIdentity(t *testing.T) {
	for _, scenario := range []string{"canceled", "disabled", "user_stopped", "other_identity", "unchanged_epoch", "wrong_event", "policy_changed"} {
		t.Run(scenario, func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			ctx, now := context.Background(), time.Now().UTC()
			task = saveWaitingFixture(t, r, task, WaitService, ResumeCondition{Event: "service_recovered", Epoch: "old"}, now)
			event := WakeEvent{Scope: scope, Kind: "service_recovered", Epoch: "new", Mode: "auto", MountRunning: true, PolicyRevision: 2, Budgets: config.DefaultAISettings().Budgets}
			switch scenario {
			case "canceled":
				if _, err := r.Cancel(ctx, task.ID); err != nil {
					t.Fatal(err)
				}
			case "disabled":
				event.Mode = "off"
			case "user_stopped":
				event.MountRunning = false
			case "other_identity":
				event.Scope.IdentityHash = "other-account"
			case "unchanged_epoch":
				event.Epoch = "old"
			case "wrong_event":
				event.Kind = "credentials_recovered"
			}
			ids, err := r.WakeEligible(ctx, event, now)
			want := 0
			if scenario == "policy_changed" {
				want = 1
			}
			if err != nil || len(ids) != want {
				t.Fatalf("unsafe/missing wake for %s: %v %v", scenario, ids, err)
			}
			if want == 1 {
				got, err := r.Task(ctx, task.ID)
				if err != nil || got.CycleID != task.CycleID || got.Capture != nil || got.Response != nil || got.State != "queued" {
					t.Fatal("policy change reused stale candidate or reset budget identity", err)
				}
			}
		})
	}
}

func TestWaitingWakeRetainsOverflowUntilSlotIsActuallyAvailable(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx, now := context.Background(), time.Now().UTC()
	task = saveWaitingFixture(t, r, task, WaitService, ResumeCondition{Event: "service_recovered", Epoch: "old"}, now)
	other, err := r.EnqueueWithLimit(ctx, model.AITarget{MountID: "mount", EntryID: "other"}, "conflict", "other", 1)
	if err != nil {
		t.Fatal(err)
	}
	event := WakeEvent{Scope: scope, Kind: "service_recovered", Epoch: "new", Mode: "auto", MountRunning: true, Budgets: config.DefaultAISettings().Budgets}
	event.Budgets.QueueSize = 1
	if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 0 {
		t.Fatal("wake exceeded active queue capacity", err)
	}
	if got, err := r.Task(ctx, task.ID); err != nil || got.Wait == nil || got.State != "waiting_condition" {
		t.Fatal("full queue discarded eligible task", err)
	}
	if _, err := r.Cancel(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 1 || ids[0] != task.ID {
		t.Fatal("original waiting task did not fill released slot", err)
	}
}

func TestWaitingAdmittedRequestResumesOnlyOriginalReadbackWithAIOff(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx, now := context.Background(), time.Now().UTC()
	task.State = "executing"
	task.Apply = &model.AIApplyRequest{RequestID: "original-request", Expected: task.Capture.Expected}
	task = saveWaitingFixture(t, r, task, WaitWorker, ResumeCondition{Event: "worker_recovered", Epoch: "old-instance"}, now)
	event := WakeEvent{Scope: scope, Kind: "worker_recovered", Epoch: "new-instance", Mode: "off", MountRunning: true}
	ids, err := r.WakeEligible(ctx, event, now)
	if err != nil || len(ids) != 1 {
		t.Fatal("AI off prevented confirmation of admitted operation", err)
	}
	got, err := r.Task(ctx, task.ID)
	if err != nil || got.State != "verifying" || got.Apply == nil || got.Apply.RequestID != "original-request" || got.CycleID != task.CycleID || !passiveReceipt(got) {
		t.Fatal("admitted mutation was replanned or assigned a new request", err)
	}
}

func TestPipelineTypedBudgetStopBecomesBoundCondition(t *testing.T) {
	for _, dimension := range []string{"daily_calls", "cycle_calls", "candidate_plans"} {
		t.Run(dimension, func(t *testing.T) {
			r, task, _ := waitingFixture(t)
			p := Pipeline{Repository: r}
			next, err := p.modelError(task, budgetLimit(dimension, 8, 8))
			if err != nil || next.State != "waiting_condition" || next.Wait == nil || next.Wait.TaskID != task.ID || next.Wait.ResumeState != task.State || next.CycleID != task.CycleID || next.BudgetStop == nil || next.LastError != "budget_exhausted" {
				t.Fatalf("typed budget stop still requires manual task restart: %+v %v", next, err)
			}
			if dimension == "daily_calls" {
				deadline := next.Wait.Condition.NotBefore
				if next.Wait.Reason != WaitDailyBudget || next.Wait.Condition.Event != "day_boundary" || !deadline.After(next.Wait.Since) || deadline.Sub(next.Wait.Since) > 24*time.Hour || deadline.UTC().Hour() != 0 || deadline.UTC().Minute() != 0 || deadline.UTC().Second() != 0 {
					t.Fatal("daily budget wait is not bound to the real UTC day", next.Wait)
				}
			} else if next.Wait.Reason != WaitCycleBudget || next.Wait.Condition.Event != "budget_changed" {
				t.Fatal("fixed cycle limit became a next-day retry", next.Wait)
			}
		})
	}
}
