package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestEvaluationModelEvidenceBindsAttemptAndHTTPToTheOriginalTask(t *testing.T) {
	ctx := t.Context()
	root := pipelineDir(t)
	protection := repositoryProtectionScope()
	repo, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), protection, filepath.Join(root, "domain"),
		RepositoryOptions{ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	defer repo.Close()
	sealed := map[string]string{}
	repo = repo.WithBudgetAdmission(func(_ context.Context, request CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return CoordinatedBudgetUsage{}, func(ctx context.Context, id string) error {
			return repo.view(ctx, func(tx *bolt.Tx) error {
				value, err := originalDailyAttempt(tx, request.At.UTC().Format(time.DateOnly), id)
				sealed[id] = value
				return err
			})
		}, func() {}, nil
	})
	scope := FailureScope{ConfigID: protection.ConfigID, MountID: model.MountID(uuid.NewString()),
		ProfileID: protection.Accounts[0].ProfileID, IdentityHash: protection.Accounts[0].IdentityHash}
	page := intakeFixturePage(scope, 1)
	page.Items[0].Evaluation = true
	_, err = repo.AcceptFailurePage(ctx, scope, page, 1)
	require.NoError(t, err)
	task := intakeTask(t, repo, "entry-1")
	task.State = "diagnosing"
	task, err = repo.SaveTask(ctx, task)
	require.NoError(t, err)
	chargeCtx := context.WithValue(ctx, evaluationChargeKey{}, evaluationChargeTask{ID: task.ID, Revision: task.Revision})
	limits := config.DefaultAISettings().Budgets
	start := time.Now().UTC()
	id, err := repo.ReserveCall(chargeCtx, task.CycleID, "diagnose", limits, start)
	require.NoError(t, err)
	require.NotEmpty(t, sealed[id])

	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, responseText(goodDecision, "completed"))
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
	require.NoError(t, err)

	call, stop, err := repo.CallContext(chargeCtx, id)
	require.NoError(t, err)
	defer stop()
	inputHash := strings.Repeat("a", 64)
	response, usage, err := client.Decide(call, DecisionRequest{Kind: "diagnose",
		Capture: model.AICapture{Expected: model.AIExpected{InputHash: inputHash}}})
	require.NoError(t, err)
	require.EqualValues(t, 1, httpCalls.Load())
	require.NoError(t, repo.FinishCall(ctx, id, usage, time.Now()))
	require.NoError(t, repo.view(ctx, func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte("attempts")).Get([]byte(id))
		require.Contains(t, string(raw), `"task_id":"`+task.ID+`"`)
		require.Contains(t, string(raw), `"http_status":200`)
		require.NotContains(t, string(raw), "sk-unit-secret")
		receipt, err := originalDailyAttempt(tx, start.Format(time.DateOnly), id)
		require.Equal(t, sealed[id], receipt, "later response evidence cannot replace the admission witness")
		return err
	}))
	proof, err := repo.OriginalEvaluationModelEvidence(ctx, scope, page.Items[0])
	require.NoError(t, err)
	require.True(t, proof.Valid())
	require.Equal(t, task.ID, proof.TaskID)
	require.Equal(t, 1, proof.Reservations)
	require.Equal(t, 1, proof.Responses)
	require.True(t, proof.UsageKnown)
	require.EqualValues(t, 10, proof.InputTokens)
	require.EqualValues(t, 5, proof.OutputTokens)
	var exchanges struct {
		Proposals []struct {
			InputSHA256    string `json:"input_sha256"`
			ResponseSHA256 string `json:"response_sha256"`
			PromptSHA256   string `json:"prompt_sha256"`
			SchemaSHA256   string `json:"schema_sha256"`
		} `json:"proposals"`
	}
	b, err := json.Marshal(proof)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &exchanges))
	require.Len(t, exchanges.Proposals, 1, "the original paid HTTP response must carry its exact parsed plan and protocol")
	proposal := exchanges.Proposals[0]
	require.Equal(t, inputHash, proposal.InputSHA256)
	require.Equal(t, hashJSON(response), proposal.ResponseSHA256)
	require.True(t, repositoryHash(proposal.PromptSHA256))
	require.Equal(t, hashJSON(decisionSchema()), proposal.SchemaSHA256)

	server.Close() // The next transport cannot obtain a provider response.
	revoked, err := NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{},
		CheckPolicy: func(context.Context) error { return errors.New("controlled policy revocation") }})
	require.NoError(t, err)
	for _, c := range []*Client{client, revoked} {
		id, err := repo.ReserveCall(chargeCtx, task.CycleID, "diagnose", limits, time.Now())
		require.NoError(t, err)
		call, stop, err := repo.CallContext(chargeCtx, id)
		require.NoError(t, err)
		_, usage, err := c.Decide(call, DecisionRequest{Kind: "diagnose"})
		stop()
		require.Error(t, err)
		require.NoError(t, repo.FinishCall(ctx, id, usage, time.Now()))
	}
	_, err = repo.ReserveCall(ctx, task.CycleID, "diagnose", limits, time.Now())
	require.NoError(t, err)
	_, err = repo.ReserveCall(ctx, "an-unrelated-production-cycle", "diagnose", limits, time.Now())
	require.NoError(t, err)
	incomplete, err := repo.OriginalEvaluationModelEvidence(ctx, scope, page.Items[0])
	require.NoError(t, err)
	require.True(t, incomplete.Valid())
	require.Equal(t, 4, incomplete.Reservations)
	require.Equal(t, 1, incomplete.Responses)
	require.Equal(t, 1, incomplete.Unconfirmed)
	require.Equal(t, 1, incomplete.ReservedOnly)
	require.Equal(t, 1, incomplete.Unattributed)
	require.False(t, incomplete.UsageKnown)
	require.Zero(t, incomplete.InputTokens)
	require.Zero(t, incomplete.OutputTokens)
	require.NotEqual(t, proof.AttemptSHA256, incomplete.AttemptSHA256)
}
