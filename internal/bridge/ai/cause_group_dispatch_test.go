package ai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type scopeRevocationSecrets struct {
	valid *atomic.Bool
}

func (s scopeRevocationSecrets) Load(context.Context, string) ([]byte, error) {
	// Secret loading takes place after the first policy check, and before
	// the actual HTTP boundary. Account authority can change in this interval.
	s.valid.Store(false)
	return []byte("sk-dispatch-boundary-fixture"), nil
}

func TestTechnicalCauseDispatchChecksAccountAfterLoadingModelSecret(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer repo.Close()
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		_, _ = w.Write([]byte(responseText(goodDecision, "completed")))
	}))
	defer server.Close()
	valid := &atomic.Bool{}
	valid.Store(true)
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model = "auto", server.URL, "scope-boundary"
	s.AllowedMounts = []model.MountID{"mount"}
	client, err := NewClient(ClientOptions{Endpoint: s.Endpoint, Model: s.Model, Secrets: scopeRevocationSecrets{valid}})
	require.NoError(t, err)
	target := model.AITarget{Type: "file_entry", EntryID: "file", JobID: "job", MountID: "mount", ProfileID: "profile"}
	c := model.AICapture{Kind: model.KindFile, Expected: model.AIExpected{Target: target, Generation: 2, InputHash: strings.Repeat("a", 64), IdentityDigest: "binding"}, Failure: model.OnlineFailure{SchemaVersion: 1, Cause: "request_timeout", Phase: "rename_dispatch", Operation: "upload", Outcome: "dispatched_unconfirmed"}}
	w := &diagnosticWorker{capture: c}
	task := Task{State: "diagnosing", Target: target, Capture: &c, CycleID: "existing-cycle"}
	p := Pipeline{Repository: repo, Worker: w, Model: client, CredentialEpoch: "verified",
		TechnicalScope:       FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"},
		VerifyTechnicalScope: func(context.Context) bool { return valid.Load() },
		Settings:             func(context.Context) (config.AISettings, error) { return s, nil }}
	next, err := p.Process(ctx, task)
	require.NoError(t, err)
	require.Zero(t, sent.Load(), "revoked account proof crossed the Responses request boundary")
	require.Nil(t, next.Recovery)
	require.Equal(t, "queued", next.State)
	usage, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, usage.Used, "keep the original charged reservation")
	require.Equal(t, 1, usage.UnknownUsageCalls)
}

type scopeRevokingModel struct {
	valid *atomic.Bool
	calls int
}

func (m *scopeRevokingModel) Decide(_ context.Context, q DecisionRequest) (model.AIResponse, Usage, error) {
	m.calls++
	m.valid.Store(false)
	return model.AIResponse{Kind: q.Kind, SchemaVersion: "1", Assessment: "repairable", Summary: "obsolete witness advice"}, Usage{InputTokens: 4, OutputTokens: 6}, nil
}

func TestTechnicalCauseDoesNotPublishAdviceAfterAccountWitnessChanges(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer repo.Close()
	valid := &atomic.Bool{}
	valid.Store(true)
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
	target := model.AITarget{Type: "file_entry", EntryID: "file", JobID: "job", MountID: "mount", ProfileID: "profile"}
	c := model.AICapture{Kind: model.KindFile, Expected: model.AIExpected{Target: target, Generation: 2, InputHash: strings.Repeat("a", 64), IdentityDigest: "binding"}, Failure: model.OnlineFailure{SchemaVersion: 1, Cause: "request_timeout", Phase: "rename_dispatch", Operation: "upload", Outcome: "dispatched_unconfirmed"}}
	w := &diagnosticWorker{capture: c}
	task := Task{State: "diagnosing", Target: target, Capture: &c, CycleID: "existing-cycle"}
	m := &scopeRevokingModel{valid: valid}
	p := Pipeline{Repository: repo, Worker: w, Model: m, CredentialEpoch: "verified",
		TechnicalScope:       FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"},
		VerifyTechnicalScope: func(context.Context) bool { return valid.Load() },
		Settings:             func(context.Context) (config.AISettings, error) { return s, nil }}
	next, err := p.Process(ctx, task)
	require.NoError(t, err)
	require.Nil(t, next.Response)
	require.Nil(t, next.Recovery)
	require.Equal(t, "queued", next.State)
	valid.Store(true) // replacement authenticated worker, same scoped facts and capability set
	task.CycleID = "other-cycle"
	follower, err := p.Process(ctx, task)
	require.NoError(t, err)
	require.NotNil(t, follower.Recovery)
	require.Nil(t, follower.Response)
	require.NotContains(t, follower.Summary, "obsolete")
	require.Equal(t, 1, m.calls, "the original attempted dispatch is retained")
	usage, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, usage.Used)
	require.EqualValues(t, 4, usage.InputTokens)
	require.EqualValues(t, 6, usage.OutputTokens)
}
