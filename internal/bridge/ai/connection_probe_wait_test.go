package ai

import (
	"context"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
	"time"
)

func TestConnectionProbeBoundWaitsWakeWithoutBorrowedAccountOrNewBudget(t *testing.T) {
	for _, reason := range []string{"service", "configuration", "daily", "cycle"} {
		t.Run(reason, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			scope := repositoryProtectionScope()
			r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{})
			require.NoError(t, err)
			defer r.Close()
			s := config.DefaultAISettings()
			s.Mode = "diagnose"
			s.Endpoint = "https://example.test/v1/responses"
			s.Model = "controlled"
			s.SecretRef = "session:original"
			task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
			require.NoError(t, err)
			now := time.Now().UTC()
			if reason == "daily" || reason == "cycle" {
				if reason == "daily" {
					s.Budgets.DailyCalls = 1
				} else {
					s.Budgets.CycleCalls = 1
				}
				id, err := r.reserveConnectionProbeCall(ctx, task, "diagnose", s.Budgets, now)
				require.NoError(t, err)
				require.NoError(t, r.FinishCall(ctx, id, Usage{}, now))
			}
			p := Pipeline{Repository: r, Settings: func(context.Context) (config.AISettings, error) { return s, nil }, Ready: func(ctx context.Context, _ config.AISettings, _ string) error {
				if reason == "service" {
					return &Error{Code: "transport_error"}
				}
				if reason == "configuration" {
					return &Error{Code: "credential_unavailable"}
				}
				_, err := r.reserveConnectionProbeCall(ctx, task, "diagnose", s.Budgets, now)
				return err
			}}
			next, err := p.Process(ctx, task)
			require.NoError(t, err)
			require.Equal(t, "waiting_condition", next.State)
			require.NotNil(t, next.Wait)
			task, err = r.SaveTask(ctx, next)
			require.NoError(t, err)
			original := historicalOriginalRows(t, r)
			same := s
			same.Revision++
			ids, err := r.WakeConnectionProbe(ctx, scope.ConfigID, same, now)
			require.NoError(t, err)
			require.Empty(t, ids, "settings revision alone is not new evidence")
			require.Equal(t, original, historicalOriginalRows(t, r))
			wakeAt := now
			switch reason {
			case "service":
				wakeAt = task.Wait.Condition.NotBefore.Add(time.Millisecond)
			case "configuration":
				s.SecretRef = "session:updated"
			case "daily":
				wakeAt = task.Wait.Condition.NotBefore.Add(time.Millisecond)
			case "cycle":
				ids, err = r.WakeConnectionProbe(ctx, scope.ConfigID, s, now.Add(24*time.Hour))
				require.NoError(t, err)
				require.Empty(t, ids, "a day does not reset cycle allowance")
				s.Budgets.CycleCalls++
			}
			ids, err = r.WakeConnectionProbe(ctx, scope.ConfigID, s, wakeAt)
			require.NoError(t, err)
			require.Equal(t, []string{task.ID}, ids)
			got, err := r.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, "queued", got.State)
			require.Equal(t, task.CycleID, got.CycleID)
			require.Nil(t, got.Wait)
			require.Len(t, got.WaitHistory, 1)
			for key, value := range original {
				if key != "tasks:"+task.ID {
					require.Equal(t, value, historicalOriginalRows(t, r)[key], key)
				}
			}
		})
	}
}

func TestConnectionProbeWakeHonorsActiveCapAndUserCancellation(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	s.Budgets.QueueSize = 1
	task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	p := Pipeline{Repository: r, Settings: func(context.Context) (config.AISettings, error) { return s, nil }, Ready: func(context.Context, config.AISettings, string) error { return &Error{Code: "transport_error"} }}
	waiting, err := p.Process(ctx, task)
	require.NoError(t, err)
	task, err = r.SaveTask(ctx, waiting)
	require.NoError(t, err)
	task, err = r.Task(ctx, task.ID)
	require.NoError(t, err)
	other, err := r.Enqueue(ctx, model.AITarget{Type: "file_entry", ProfileID: scope.Accounts[0].ProfileID, MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}, "original-other", "input")
	require.NoError(t, err)
	when := task.Wait.Condition.NotBefore.Add(time.Second)
	ids, err := r.WakeConnectionProbe(ctx, scope.ConfigID, s, when)
	require.NoError(t, err)
	require.Empty(t, ids)
	unchanged, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, unchanged)
	_, err = r.Cancel(ctx, other.ID)
	require.NoError(t, err)
	_, err = r.Cancel(ctx, task.ID)
	require.NoError(t, err)
	ids, err = r.WakeConnectionProbe(ctx, scope.ConfigID, s, when)
	require.NoError(t, err)
	require.Empty(t, ids)
	again, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	require.Equal(t, task.ID, again.ID)
	require.Equal(t, "canceled", again.State)
}
