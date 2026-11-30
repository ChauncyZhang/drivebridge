package ai

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestSharedCooldownKeepsOriginalScopeAndIgnoresUnconfirmedOrReplayedWindows(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer repo.Close()
	now := time.Now().UTC()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	settings := config.DefaultAISettings()
	settings.Mode, settings.Revision, settings.PolicyRevision = "auto", 1, 2
	caps := RecoveryDescriptors(true)
	const instance = "worker"
	main := NewSharedCooldownScope(scope, settings, "verified", caps, instance)
	page := intakeFixturePage(scope, 3)
	fact := model.OnlineFailure{SchemaVersion: 1, ID: "long-source", Operation: "upload", Phase: "upload_dispatch",
		Cause: "rate_limited", APICode: "99991400", Outcome: "not_dispatched", Action: "wait_backoff", At: now, RetryAfterSeconds: 600, ProviderRetryAfterSeconds: 600, ProviderRequestStartedUnixNano: now.Add(-time.Second).UnixNano()}
	fact.ProviderRequestScope = SharedCooldownDispatchScope(scope, settings, "verified", instance)
	page.Items[0].Failure = fact
	targetFact := fact
	targetFact.ID, targetFact.At, targetFact.RetryAfterSeconds = "peer-target", now.Add(-time.Hour), 30
	targetFact.ProviderRetryAfterSeconds, targetFact.ProviderRequestStartedUnixNano = 0, 0
	targetFact.ProviderRequestScope = ""
	page.Items[1].Failure = targetFact
	unknown := targetFact
	unknown.ID, unknown.Outcome = "unknown-target", "dispatched_unconfirmed"
	page.Items[2].Failure = unknown
	_, err = repo.AcceptFailurePageWithCooldown(ctx, scope, page, main, now, func(context.Context) bool { return true })
	require.NoError(t, err)
	task := intakeTask(t, repo, page.Items[1].Target.EntryID)
	deadline, err := repo.SharedCooldownForTask(ctx, task, main, now)
	require.NoError(t, err)
	require.True(t, now.Add(10*time.Minute).Equal(deadline))
	unknownTask := intakeTask(t, repo, page.Items[2].Target.EntryID)
	deadline, err = repo.SharedCooldownForTask(ctx, unknownTask, main, now)
	require.NoError(t, err)
	require.True(t, deadline.IsZero(), "other dispatch outcomes keep their own timed per-target evidence")
	changedPolicy := settings
	changedPolicy.PolicyRevision++
	changedModel := settings
	changedModel.Model = "another-model"
	changedBudget := settings
	changedBudget.Budgets.DailyCalls++
	changedScope := scope
	changedScope.IdentityHash = "new-account"
	newCaps := RecoveryDescriptors(true)
	newCaps[0].Version++
	for _, independent := range []SharedCooldownScope{
		NewSharedCooldownScope(scope, settings, "new-credential", caps, instance),
		NewSharedCooldownScope(scope, changedPolicy, "verified", caps, instance),
		NewSharedCooldownScope(scope, changedModel, "verified", caps, instance),
		NewSharedCooldownScope(scope, changedBudget, "verified", caps, instance),
		NewSharedCooldownScope(scope, settings, "verified", newCaps, instance),
		NewSharedCooldownScope(changedScope, settings, "verified", caps, instance),
	} {
		until, err := repo.SharedCooldownForTask(ctx, task, independent, now)
		require.NoError(t, err)
		require.True(t, until.IsZero(), "a different authenticated boundary cannot inherit the cooldown")
	}
	restarted := NewSharedCooldownScope(scope, settings, "verified", caps, "new-worker")
	until, err := repo.SharedCooldownForTask(ctx, task, restarted, now)
	require.NoError(t, err)
	require.True(t, now.Add(10*time.Minute).Equal(until), "accepted provider evidence survives a worker restart under the same effective policy")
	page.Items[0].Failure.RetryAfterSeconds = 9999
	page.Items[0].Failure.ProviderRetryAfterSeconds = 9999
	_, err = repo.AcceptFailurePageWithCooldown(ctx, scope, page, main, now, func(context.Context) bool {
		t.Error("a replay must not receive a new publication decision")
		return true
	})
	require.NoError(t, err)
	newer := page.Items[0]
	newer.Seq, newer.EvidenceHash, newer.Failure.ID = 4, "new-evidence", "new-diagnostic"
	update := model.AIFailurePage{SchemaVersion: 1, MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash,
		After: 3, Through: 4, Next: 4, Done: true, Items: []model.AIFailure{newer}}
	_, err = repo.AcceptFailurePageWithCooldown(ctx, scope, update, main, now, func(context.Context) bool { return false })
	require.NoError(t, err)
	cursor, err := repo.FailureCursor(ctx, scope)
	require.NoError(t, err)
	require.EqualValues(t, 4, cursor.After, "changed witness does not discard the original failure inventory")
	deadline, err = repo.SharedCooldownForTask(ctx, task, main, now)
	require.NoError(t, err)
	require.True(t, now.Add(10*time.Minute).Equal(deadline), "unconfirmed and replayed evidence cannot lengthen the original provider window")
	newer.Seq, newer.EvidenceHash = 5, "late-reply-earlier-request"
	update.After, update.Next, update.Through, update.Items[0] = 4, 5, 5, newer
	_, err = repo.AcceptFailurePageWithCooldown(ctx, scope, update, restarted, now, func(context.Context) bool { return true })
	require.NoError(t, err)
	deadline, err = repo.SharedCooldownForTask(ctx, task, main, now)
	require.NoError(t, err)
	require.True(t, now.Add(10*time.Minute).Equal(deadline), "a late response from the replaced worker cannot extend the provider window")
	deadline, err = repo.SharedCooldownForTask(ctx, task, main, now.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, deadline.IsZero(), "expiry only permits fresh admission and observation")
}

func TestSharedCooldownRejectsLocalGuardWaitWithoutProviderProvenance(t *testing.T) {
	now := time.Now().UTC()
	f := model.OnlineFailure{SchemaVersion: 1, ID: "local-guard", Operation: "upload", Phase: "upload_dispatch",
		Cause: "rate_limited", Outcome: "not_dispatched", Action: "wait_backoff", At: now, RetryAfterSeconds: 2}
	require.True(t, ProviderCooldownDeadline(f, now).IsZero(), "a local guard's retry time must not seed a provider cooldown")
	f.ProviderRetryAfterSeconds, f.ProviderRequestStartedUnixNano = 2, now.UnixNano()
	require.True(t, ProviderCooldownDeadline(f, now).IsZero(), "an unscoped response only permits per-object backoff")
}

func TestSharedCooldownChecksPreserveOrdinaryObservationAndIndividualDeadline(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer repo.Close()
	now := time.Now().UTC()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	page := intakeFixturePage(scope, 10)
	page.Items[0].NotBefore = now.Add(time.Minute)
	_, err = repo.AcceptFailurePage(ctx, scope, page, 0)
	require.NoError(t, err)
	for i, f := range page.Items {
		task := intakeTask(t, repo, f.Target.EntryID)
		if i == 9 {
			task = waitTask(task, WaitCredentials, ResumeCondition{Event: "capture_changed", Epoch: "original"}, now)
		} else {
			task = waitTask(task, WaitService, ResumeCondition{Event: SharedCooldownEvent, NotBefore: now.Add(time.Hour)}, now)
		}
		_, err = repo.SaveTask(ctx, task)
		require.NoError(t, err)
	}
	ordinary, err := repo.ObservationCandidates(ctx, scope, now, 1)
	require.NoError(t, err)
	require.Len(t, ordinary, 1)
	require.Equal(t, WaitCredentials, ordinary[0].Wait.Reason)
	shared, err := repo.SharedCooldownCandidates(ctx, scope, now, 2)
	require.NoError(t, err)
	require.Len(t, shared, 2)
	for _, task := range shared {
		require.Equal(t, SharedCooldownEvent, task.Wait.Condition.Event)
	}
	own := intakeTask(t, repo, page.Items[0].Target.EntryID)
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	current := NewSharedCooldownScope(scope, settings, "fresh", RecoveryDescriptors(true), "worker")
	event := WakeEvent{Kind: SharedCooldownEvent, Scope: scope, TaskID: own.ID, TaskRevision: own.Revision, Mode: settings.Mode,
		MountRunning: true, Budgets: settings.Budgets, SharedCooldown: &current, VerifyCooldown: func(context.Context) bool { return true }}
	woken, err := repo.WakeEligible(ctx, event, now)
	require.NoError(t, err)
	require.Empty(t, woken, "an independent fresh scope cannot release the target's own original backoff")
	woken, err = repo.WakeEligible(ctx, event, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, []string{own.ID}, woken)
}
