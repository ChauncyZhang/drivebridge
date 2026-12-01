package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func testOnlineFailure(cause, phase string, at time.Time) model.OnlineFailure {
	return model.OnlineFailure{SchemaVersion: 1, ID: "diagnostic", Operation: "create", Phase: phase, Cause: cause, Outcome: "dispatched_unconfirmed", Action: "observe_only", At: at}
}

func TestOnlineDiagnosticsRetainFirstLatestAndBoundedHistory(t *testing.T) {
	s, _, _ := openTest(t)
	_, job, _ := recoveryCreate(t, s)
	now := time.Now().UTC()
	for i := range 12 {
		failure := testOnlineFailure("auth_required", fmt.Sprintf("phase_%d", i), now.Add(time.Duration(i)*time.Second))
		require.NoError(t, s.RecordJobOnlineFailure(ctx, job.ID, failure))
	}
	j, err := s.Journal(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, "phase_0", j.Online.First.Phase)
	require.Equal(t, "phase_11", j.Online.Last.Phase)
	require.Len(t, j.Online.History, 8)
	require.Equal(t, "dispatched_unconfirmed", j.Online.Last.Outcome)
	require.NoError(t, s.RecordJobOnlineFailure(ctx, job.ID, *j.Online.Last))
	after, err := s.Journal(ctx, job.ID)
	require.NoError(t, err)
	require.Len(t, after.Online.History, 8)
	require.Equal(t, job.Local, after.Job.Local)
}

func TestCreateObservationTransportFailuresDoNotConsumeValidChecks(t *testing.T) {
	s, _, _ := openTest(t)
	_, job, op := recoveryCreate(t, s)
	require.NoError(t, s.MarkCreateUncertain(ctx, op.ID, "", "", "request_timeout", time.Now()))
	now := time.Now().UTC()
	for i := range 5 {
		failure := testOnlineFailure("auth_required", "list_parent", now.Add(time.Duration(i)*time.Minute))
		got, err := s.RecordCreateObservation(ctx, op.ID, "auth_required", failure, false)
		require.NoError(t, err)
		require.False(t, got.NeedsAttention)
		require.Zero(t, got.EffectiveChecks)
		require.Equal(t, i+1, got.RequestFailures)
	}
	j, err := s.Journal(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, "auth_required", j.Online.Last.Cause)
	require.Equal(t, "list_parent", j.Online.Last.Phase)
	require.Equal(t, model.StatusAwaitingVerification, j.Job.State)
	for i := range 3 {
		got, err := s.RecordCreateObservation(ctx, op.ID, "not_found", testOnlineFailure("resource_missing_unconfirmed", "list_parent", now), true)
		require.NoError(t, err)
		require.Equal(t, i+1, got.EffectiveChecks)
		require.Equal(t, i == 2, got.NeedsAttention)
	}
}

func TestCreateIdentityVerificationUnavailableDoesNotSpendProtocolChecks(t *testing.T) {
	s, _, _ := openTest(t)
	_, job, op := recoveryCreate(t, s)
	require.NoError(t, s.MarkCreateUncertain(ctx, op.ID, "", "", "request_timeout", time.Now()))
	now := time.Now().UTC()
	for i := range 5 {
		got, err := s.RecordCreateObservation(ctx, op.ID, "verification_unavailable",
			testOnlineFailure("verification_unavailable", "list_parent", now.Add(time.Duration(i)*time.Minute)), false)
		require.NoError(t, err)
		require.False(t, got.NeedsAttention, "identity unavailability may be retried without an explicit recheck")
		require.Zero(t, got.EffectiveChecks)
		require.Zero(t, got.UnclassifiedProbes)
		require.Equal(t, i+1, got.RequestFailures)
		require.True(t, got.NextCheckAt.After(got.LastCheckedAt))
	}
	j, err := s.Journal(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, model.StatusAwaitingVerification, j.Job.State)
	require.Equal(t, "verification_unavailable", j.Online.Last.Cause)
	require.Equal(t, "dispatched_unconfirmed", j.Online.Last.Outcome)
}

func TestCreationReadbackCanReleaseOnlyTheOriginalVerificationPause(t *testing.T) {
	for _, mode := range []string{"verified", "canceled_during_read", "changed_during_read", "protocol_failure", "content_conflict"} {
		t.Run(mode, func(t *testing.T) {
			s, _, _ := openTest(t)
			en, job, op := recoveryCreate(t, s)
			now := time.Now().UTC()
			require.NoError(t, s.MarkCreateUncertain(ctx, op.ID, "", "", "request_timeout", now))
			cause := "verification_unavailable"
			paused, err := s.RecordCreateObservation(ctx, op.ID, cause, testOnlineFailure(cause, "list_parent", now), false)
			require.NoError(t, err)
			// Reconstruct a durable pause created by the prior observer.
			paused.UnclassifiedProbes, paused.RequestFailures, paused.CheckAttempts = 3, 3, 3
			paused.NeedsAttention, paused.PausedReason = true, cause
			require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
				current, err := jobTx(tx, job.ID)
				if err != nil {
					return err
				}
				current.Online.PausedReason = paused.PausedReason
				if err = put(tx, "createops", paused.ID, paused); err != nil {
					return err
				}
				return saveCreateCheckState(tx, paused, current)
			}))
			before, err := s.CreateForJob(ctx, job.ID)
			require.NoError(t, err)
			require.True(t, before.AllowsPausedReadback())
			cause = "request_timeout"
			if mode == "protocol_failure" {
				cause = "protocol_error"
			} else if mode == "content_conflict" {
				cause = "content_mismatch"
			}
			current, err := s.RecordCreateObservation(ctx, op.ID, cause, testOnlineFailure(cause, "readback", now.Add(time.Minute)), mode == "content_conflict")
			require.NoError(t, err)
			require.True(t, current.NeedsAttention)
			original, err := s.CreateForJob(ctx, job.ID)
			require.NoError(t, err)
			target := original
			switch mode {
			case "canceled_during_read":
				f := testOnlineFailure("canceled", "readback", now.Add(time.Minute))
				f.CancelOrigin = "user_stop"
				require.NoError(t, s.RecordJobOnlineFailure(ctx, job.ID, f))
			case "changed_during_read":
				target = before
			}
			err = s.ConfirmCreationReadback(ctx, target, "original-cloud-candidate", "r1", target.TemporaryName)
			if mode == "verified" {
				require.NoError(t, err)
				finished, err := s.CreateForJob(ctx, job.ID)
				require.NoError(t, err)
				require.False(t, finished.NeedsAttention)
				require.True(t, finished.ObservationReady)
				require.Equal(t, "original-cloud-candidate", finished.CandidateToken)
				require.Equal(t, original.State, finished.State)
				require.Equal(t, before.DiagnosticCycle, finished.DiagnosticCycle)
				require.Equal(t, current.RequestFailures, finished.RequestFailures)
				job, err := s.Journal(ctx, job.ID)
				require.NoError(t, err)
				require.Equal(t, model.StatusAwaitingVerification, job.Job.State)
			} else {
				require.Error(t, err)
				after, err := s.CreateForJob(ctx, job.ID)
				require.NoError(t, err)
				require.Equal(t, original, after)
			}
			entry, err := s.Entry(ctx, en.ID)
			require.NoError(t, err)
			require.Empty(t, entry.Token)
		})
	}
}

func TestCreationRenameReadbackRequiresOriginalTokenAndFinalName(t *testing.T) {
	s, _, _ := openTest(t)
	_, job, op := recoveryCreate(t, s)
	const token = "original-cloud-resource"
	_, err := s.BindCreated(ctx, op.ID, token, "")
	require.NoError(t, err)
	require.NoError(t, s.MarkCreateRenaming(ctx, op.ID))
	now := time.Now()
	for range 3 {
		_, err = s.RecordCreateObservation(ctx, op.ID, "rename_unconfirmed", testOnlineFailure("unclassified_error", "readback", now), false)
		require.NoError(t, err)
	}
	original, err := s.CreateForJob(ctx, job.ID)
	require.NoError(t, err)
	require.True(t, original.AllowsPausedReadback())
	require.ErrorIs(t, s.ConfirmCreationReadback(ctx, original, "replacement-resource", "", original.FinalName), model.ErrIdentityChanged)
	require.ErrorIs(t, s.ConfirmCreationReadback(ctx, original, token, "", original.TemporaryName), model.ErrUnknownResult)
	cancel := testOnlineFailure("canceled", "readback", now)
	cancel.CancelOrigin = "user_stop"
	require.NoError(t, s.RecordJobOnlineFailure(ctx, job.ID, cancel))
	require.ErrorIs(t, s.ConfirmCreationReadback(ctx, original, token, "", original.FinalName), model.ErrVersionChanged)
	after, err := s.CreateForJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestCreateObservationLegacyCountsAndProtocolPause(t *testing.T) {
	s, _, _ := openTest(t)
	en, job, op := recoveryCreate(t, s)
	// Simulate a persisted pre-policy record instead of treating a new op as legacy.
	op.RecoveryVersion = 0
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error { return put(tx, "createops", op.ID, op) }))
	require.NoError(t, s.MarkCreateUnknown(ctx, op.ID))
	_, err := s.RecordCreateCheck(ctx, op.ID, "network_or_protocol", "unknown_result", time.Now())
	require.NoError(t, err)
	for i := range 3 {
		got, err := s.RecordCreateObservation(ctx, op.ID, "protocol_error", testOnlineFailure("protocol_error", "document_read", time.Now()), false)
		require.NoError(t, err)
		require.Equal(t, 1, got.LegacyCheckAttempts)
		require.Zero(t, got.EffectiveChecks)
		require.Equal(t, i == 2, got.NeedsAttention)
	}
	paused, err := s.CreateForJob(ctx, job.ID)
	require.NoError(t, err)
	_, err = s.RecheckCreate(context.Background(), model.CreateRecoveryRequest{JobID: job.ID, Action: "recheck", ExpectedGeneration: en.Generation, ExpectedLocal: en.Local, ExpectedDiagnosticCycle: paused.DiagnosticCycle, ExpectedPolicyVersion: paused.RecoveryVersion})
	require.NoError(t, err)
	got, err := s.CreateForJob(ctx, job.ID)
	require.NoError(t, err)
	require.True(t, got.ObservationOnly)
	require.Zero(t, got.UnclassifiedProbes)
	require.Equal(t, 4, got.CheckAttempts)
}

func TestUnknownCancellationCannotAutoResumeRemainingWrites(t *testing.T) {
	s, _, _ := openTest(t)
	_, job, _ := recoveryCreate(t, s)
	f := testOnlineFailure("canceled", "write_dispatch", time.Now())
	f.CancelOrigin = "unspecified_cancel"
	require.NoError(t, s.RecordJobOnlineFailure(ctx, job.ID, f))
	due, err := s.JobOnlineDue(ctx, job.ID, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.False(t, due)
	require.NoError(t, s.ClearJobOnlinePause(ctx, job.ID))
	due, err = s.JobOnlineDue(ctx, job.ID, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.True(t, due)
}

func TestObservationCannotReleaseCancellationOrBusinessPause(t *testing.T) {
	for _, reason := range []string{"canceled", "multiple_matches", "content_mismatch", "location_changed", "identity_changed"} {
		t.Run(reason, func(t *testing.T) {
			s, _, _ := openTest(t)
			en, job, op := recoveryCreate(t, s)
			require.NoError(t, s.MarkCreateUnknown(ctx, op.ID))
			f := testOnlineFailure(reason, "list_parent", time.Now())
			f.CancelOrigin = "unspecified_cancel"
			_, err := s.RecordCreateObservation(ctx, op.ID, reason, f, false)
			require.NoError(t, err)
			if reason != "canceled" {
				_, err = s.RecheckCreate(ctx, model.CreateRecoveryRequest{JobID: job.ID, Action: "recheck", ExpectedGeneration: en.Generation, ExpectedLocal: en.Local})
				require.NoError(t, err)
			}
			require.NoError(t, s.RecordCreationObserved(ctx, op.ID, "candidate", "r1"))
			if reason == "canceled" {
				due, err := s.JobOnlineDue(ctx, job.ID, time.Now().Add(time.Hour))
				require.NoError(t, err)
				require.False(t, due)
			} else {
				got, err := s.CreateForJob(ctx, job.ID)
				require.NoError(t, err)
				require.True(t, got.NeedsAttention)
			}
		})
	}
}

func TestBusinessPauseSurvivesLaterFailureThreshold(t *testing.T) {
	s, _, _ := openTest(t)
	en, job, op := recoveryCreate(t, s)
	require.NoError(t, s.MarkCreateUnknown(ctx, op.ID))
	_, err := s.RecordCreateObservation(ctx, op.ID, "multiple_matches", testOnlineFailure("multiple_candidates", "list_parent", time.Now()), true)
	require.NoError(t, err)
	for range 3 {
		_, err = s.RecheckCreate(ctx, model.CreateRecoveryRequest{JobID: job.ID, Action: "recheck", ExpectedGeneration: en.Generation, ExpectedLocal: en.Local})
		require.NoError(t, err)
		_, err = s.RecordCreateObservation(ctx, op.ID, "not_found", testOnlineFailure("resource_missing_unconfirmed", "list_parent", time.Now()), true)
		require.NoError(t, err)
	}
	_, err = s.RecheckCreate(ctx, model.CreateRecoveryRequest{JobID: job.ID, Action: "recheck", ExpectedGeneration: en.Generation, ExpectedLocal: en.Local})
	require.NoError(t, err)
	require.NoError(t, s.RecordCreationObserved(ctx, op.ID, "candidate", "r1"))
	got, err := s.CreateForJob(ctx, job.ID)
	require.NoError(t, err)
	require.True(t, got.NeedsAttention)
	require.Equal(t, "multiple_matches", got.PausedReason)
}

func TestServiceWaitCannotOverflowLocalJitter(t *testing.T) {
	s, _, _ := openTest(t)
	_, _, op := recoveryCreate(t, s)
	require.NoError(t, s.MarkCreateUnknown(ctx, op.ID))
	now := time.Now()
	f := testOnlineFailure("rate_limited", "list_parent", now)
	f.RetryAfterSeconds = int64((1<<63-1)/int64(time.Second)) + 1
	got, err := s.RecordCreateObservation(ctx, op.ID, "rate_limited", f, false)
	require.NoError(t, err)
	require.True(t, got.NextCheckAt.After(now.Add(200*365*24*time.Hour)))
}
