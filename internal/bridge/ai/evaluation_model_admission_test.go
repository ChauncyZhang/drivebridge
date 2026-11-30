package ai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestEvaluationYieldsWhenProductionArrivesBeforeModelCharge(t *testing.T) {
	for _, mode := range []string{"ordinary", "probe", "shared_diagnosis", "canceled_during_preparation"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			root := pipelineDir(t)
			repositoryScope := repositoryProtectionScope()
			repo, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), repositoryScope, filepath.Join(root, "domain"),
				RepositoryOptions{ChargeInstallation: uuid.NewString()})
			require.NoError(t, err)
			defer repo.Close()
			sealedCalls := 0
			var awaitingCharge func(context.Context) error
			repo = repo.WithBudgetAdmission(func(callCtx context.Context, request CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
				if request.Adopt && awaitingCharge != nil {
					inject := awaitingCharge
					awaitingCharge = nil
					if err := inject(callCtx); err != nil {
						return CoordinatedBudgetUsage{}, nil, nil, err
					}
				}
				return CoordinatedBudgetUsage{}, func(context.Context, string) error {
					sealedCalls++
					return nil
				}, func() {}, nil
			})
			scope := FailureScope{ConfigID: repositoryScope.ConfigID, IdentityHash: repositoryScope.Accounts[0].IdentityHash,
				ProfileID: repositoryScope.Accounts[0].ProfileID, MountID: model.MountID(uuid.NewString())}
			pending := intakeFixturePage(scope, 2)
			pending.Items[0].Evaluation = true
			first := pending
			first.Items, first.Next, first.Through = pending.Items[:1], 1, 1
			_, err = repo.AcceptFailurePage(ctx, scope, first, 1)
			require.NoError(t, err)
			pending.After, pending.Items = 1, pending.Items[1:]
			task := intakeTask(t, repo, "entry-1")
			settings := config.DefaultAISettings()
			settings.Mode, settings.AllowedMounts = "diagnose", []model.MountID{scope.MountID}
			settings.PolicyRevision, settings.Budgets.QueueSize = 1, 1
			task.State = "diagnosing"
			capture := model.AICapture{Kind: model.KindDocx, RemoteFresh: true, Expected: model.AIExpected{
				Target: task.Target, Generation: 1, PolicyRevision: 1, InputHash: hashJSON("evaluation-input"),
				IdentityDigest: hashJSON(scope.IdentityHash),
			}}
			if mode == "shared_diagnosis" {
				capture.Kind, capture.RecoveryDomain = model.KindFile, "binary"
				capture.Failure = model.OnlineFailure{SchemaVersion: 1, ID: "assessment", Operation: "upload",
					Phase: "content_dispatch", Cause: "request_timeout", Outcome: "dispatched_unconfirmed", Action: "observe_only"}
			}
			task.Capture = &capture
			task, err = repo.SaveTask(ctx, task)
			require.NoError(t, err)
			worker := &diagnosticWorker{capture: capture}
			provider := &causeBatchModel{}
			var probe *Client
			var probeRequests atomic.Int32
			if mode == "probe" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					probeRequests.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				}))
				defer server.Close()
				probe, err = NewClient(ClientOptions{Endpoint: server.URL, Model: "controlled", Secrets: testSecrets{}})
				require.NoError(t, err)
			}
			pipeline := Pipeline{Repository: repo, Worker: worker, Model: provider, CredentialEpoch: "credential-epoch",
				TechnicalScope: scope, VerifyTechnicalScope: func(context.Context) bool { return true },
				Settings: func(context.Context) (config.AISettings, error) { return settings, nil },
				Ready: func(callCtx context.Context, settings config.AISettings, cycleID string) error {
					if mode == "canceled_during_preparation" {
						_, err := repo.Cancel(callCtx, task.ID)
						return err
					}
					if mode == "ordinary" {
						awaitingCharge = func(budgetCtx context.Context) error {
							_, err := repo.AcceptFailurePage(budgetCtx, scope, pending, 0)
							return err
						}
						return nil
					}
					_, err := repo.AcceptFailurePage(callCtx, scope, pending, 0)
					if err != nil || probe == nil {
						return err
					}
					_, err = repo.EnsureProbe(callCtx, probe, settings, cycleID)
					return err
				}}
			runner := &Runner{Repository: repo, Process: pipeline.Process}
			require.NoError(t, runner.Tick(ctx))
			after, err := repo.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task.CycleID, after.CycleID)
			require.Equal(t, task.Capture, after.Capture)
			require.Empty(t, provider.requests)
			require.Zero(t, probeRequests.Load())
			budget, err := repo.BudgetUsage(ctx, settings.Budgets.DailyCalls, time.Now())
			require.NoError(t, err)
			require.Zero(t, budget.Used, "the evaluation must not reserve a paid request")
			require.Zero(t, sealedCalls)
			if mode == "canceled_during_preparation" {
				require.Equal(t, "canceled", after.State)
				require.True(t, after.CancellationRequested)
				return
			}
			require.Equal(t, "waiting_slot", after.State)
			require.Equal(t, task.State, after.ResumeState)

			require.NoError(t, repo.PromoteFailureWaiting(ctx, 1, []FailureScope{scope}))
			due, err := repo.DueTasks(ctx, time.Now().Add(time.Second), 1)
			require.NoError(t, err)
			require.Len(t, due, 1)
			require.EqualValues(t, "entry-2", due[0].Target.EntryID)
			_, err = repo.Cancel(ctx, due[0].ID)
			require.NoError(t, err)
			require.NoError(t, repo.PromoteFailureWaiting(ctx, 1, []FailureScope{scope}))
			due, err = repo.DueTasks(ctx, time.Now().Add(time.Second), 1)
			require.NoError(t, err)
			require.Len(t, due, 1)
			require.Equal(t, task.ID, due[0].ID)
			require.Equal(t, task.CycleID, due[0].CycleID)
			require.Equal(t, task.State, due[0].State)
			require.Equal(t, task.Capture, due[0].Capture)
			require.Empty(t, due[0].ResumeState)

			future := pending
			future.After, future.Next, future.Through = 2, 3, 3
			later := future.Items[0]
			later.Target.EntryID, later.Target.JobID = "entry-future", "job-future"
			later.Seq, later.EpisodeID, later.NotBefore = 3, "future-production", time.Now().Add(time.Hour)
			future.Items = []model.AIFailure{later}
			_, err = repo.AcceptFailurePage(ctx, scope, future, 0)
			require.NoError(t, err)
			pipeline.Ready = nil
			require.NoError(t, runner.Tick(ctx))
			require.Len(t, provider.requests, 1, "a production item in cooldown cannot keep evaluation waiting")
			budget, err = repo.BudgetUsage(ctx, settings.Budgets.DailyCalls, time.Now())
			require.NoError(t, err)
			require.Equal(t, 1, budget.Used)
			require.Equal(t, 1, sealedCalls)
		})
	}
}
