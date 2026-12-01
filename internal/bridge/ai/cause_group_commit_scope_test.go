package ai

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type heldScopeReplyModel struct {
	entered, reply chan struct{}
	replying       atomic.Bool
	calls          atomic.Int32
}

func (m *heldScopeReplyModel) Decide(ctx context.Context, q DecisionRequest) (model.AIResponse, Usage, error) {
	if m.calls.Add(1) == 1 {
		close(m.entered)
		select {
		case <-m.reply:
		case <-ctx.Done():
			return model.AIResponse{}, Usage{Unknown: true}, ctx.Err()
		}
	}
	m.replying.Store(true)
	return model.AIResponse{Kind: q.Kind, SchemaVersion: "1", Assessment: "repairable", Summary: "proposal from the former worker"},
		Usage{InputTokens: 2, OutputTokens: 3}, nil
}

func TestTechnicalCauseRechecksWitnessAfterWaitingForRepositoryWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	repo, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer repo.Close()
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
	target := model.AITarget{Type: "file_entry", EntryID: "file", JobID: "job", MountID: "mount", ProfileID: "profile"}
	c := model.AICapture{Kind: model.KindFile, Expected: model.AIExpected{Target: target, Generation: 2, InputHash: "input", IdentityDigest: "binding"}, Failure: model.OnlineFailure{SchemaVersion: 1, Cause: "request_timeout", Phase: "rename_dispatch", Operation: "upload", Outcome: "dispatched_unconfirmed"}}
	task := Task{State: "diagnosing", Target: target, Capture: &c, CycleID: "original-cycle"}
	m := &heldScopeReplyModel{entered: make(chan struct{}), reply: make(chan struct{})}
	valid, noted := &atomic.Bool{}, &atomic.Bool{}
	valid.Store(true)
	prePublicationChecked := make(chan struct{})
	p := Pipeline{Repository: repo, Worker: &diagnosticWorker{capture: c}, Model: m, CredentialEpoch: "verified",
		TechnicalScope: FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"},
		VerifyTechnicalScope: func(context.Context) bool {
			current := valid.Load()
			if m.replying.Load() && noted.CompareAndSwap(false, true) {
				close(prePublicationChecked)
			}
			return current
		},
		Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	done := make(chan error, 1)
	go func() { _, err := p.Process(ctx, task); done <- err }()
	select {
	case <-m.entered:
	case <-ctx.Done():
		t.Fatal("diagnosis never reserved its original attempt")
	}
	blocker, err := repo.db.Begin(true)
	require.NoError(t, err)
	defer blocker.Rollback()
	close(m.reply)
	select {
	case <-prePublicationChecked:
	case <-ctx.Done():
		t.Fatal("did not reach the pre-publication witness check")
	}
	valid.Store(false)
	require.NoError(t, blocker.Rollback())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the original attempt was not settled")
	}
	valid.Store(true)
	task.CycleID = "successor-cycle"
	next, err := p.Process(ctx, task)
	require.NoError(t, err)
	require.Nil(t, next.Response, "a successor cannot inherit an obsolete advice")
	require.NotNil(t, next.Recovery)
	require.EqualValues(t, 1, m.calls.Load())
	usage, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, usage.Used)
	require.EqualValues(t, 2, usage.InputTokens)
}
