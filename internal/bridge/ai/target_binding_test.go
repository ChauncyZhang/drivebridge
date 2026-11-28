package ai

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type targetBindingFixture struct {
	repo    *Repository
	store   *store.Store
	task    Task
	request model.AITargetOwnershipRequest
	proof   model.AITargetOwnership
	scope   RepositoryScope
	domain  string
	now     time.Time
}

func originalTargetBindingFixture(t *testing.T, state string) targetBindingFixture {
	t.Helper()
	ctx := context.Background()
	root := pipelineDir(t)
	domain := filepath.Join(root, "domain")
	scope := store.Scope{MountID: model.MountID(uuid.NewString()), ProfileID: model.ProfileID(uuid.NewString()), RemoteID: model.RemoteID(uuid.NewString()), IdentityHash: "original-verified-account", FolderToken: "original-root"}
	s, err := store.OpenProtected(ctx, filepath.Join(root, "mounts", string(scope.MountID)), scope, domain, store.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	en, err := s.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
	require.NoError(t, err)
	en, job, err := s.Stage(ctx, en.ID, nil, strings.NewReader("original accepted local body"))
	require.NoError(t, err)
	dir := filepath.Join(root, "ai")
	legacy, err := OpenRepository(dir)
	require.NoError(t, err)
	task, err := legacy.Enqueue(ctx, model.AITarget{MountID: scope.MountID, EntryID: en.ID, JobID: job.ID, DiagnosticCycle: "original-cycle"}, "original-failure", "input")
	require.NoError(t, err)
	task.State = state
	task.Capture = &model.AICapture{Kind: model.KindFile, Expected: model.AIExpected{Target: task.Target, Generation: en.Generation, IdentityDigest: "resource-specific-not-account-identity"}, Sources: []model.AISource{{Ref: "original-source", Body: []byte("full original source body")}}}
	if state == "verifying" {
		task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: uuid.NewString(), CandidateHash: strings.Repeat("b", 64), Expected: task.Capture.Expected}
	}
	task, err = legacy.SaveTask(ctx, task)
	require.NoError(t, err)
	now := time.Now().UTC()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = legacy.ReserveCall(ctx, task.CycleID, "merge", limits, now)
	require.NoError(t, err)
	for _, p := range []string{"original-plan-1", "original-plan-2", "original-plan-3"} {
		require.NoError(t, legacy.ReservePlan(ctx, task.CycleID, p))
	}
	for _, cycle := range []string{task.CycleID, "original-other-cycle-2", "original-other-cycle-3"} {
		require.NoError(t, legacy.ReserveEntryCycle(ctx, string(en.ID), cycle, now))
	}
	require.NoError(t, legacy.db.Update(func(tx *bolt.Tx) error {
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(tx.Bucket([]byte("tasks")).Get([]byte(task.ID)), &fields))
		fields["opaque_original"] = json.RawMessage(`{"exact_integer":9007199254740993,"receipt":"original-opaque-value"}`)
		raw, e := json.Marshal(fields)
		if e != nil {
			return e
		}
		return tx.Bucket([]byte("tasks")).Put([]byte(task.ID), raw)
	}))
	require.NoError(t, legacy.Close())
	ps := RepositoryScope{ConfigID: strings.Repeat("c", 64), Accounts: []RepositoryAccount{{ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash}}}
	r, err := OpenProtectedRepository(ctx, dir, ps, domain, RepositoryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	p, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	raw, _ := json.Marshal(scope)
	req := model.AITargetOwnershipRequest{Owner: model.HistoryProtectionRequest{ProfileID: scope.ProfileID, MountID: scope.MountID, IdentityHash: scope.IdentityHash, Root: filepath.Join(root, "mounts", string(scope.MountID)), ScopeHash: hashBytes(raw), Fence: uuid.NewString(), ExpectedSource: p.Source}, Target: task.Target}
	proof, err := s.AITargetOwnership(ctx, req)
	require.NoError(t, err)
	return targetBindingFixture{r, s, task, req, proof, ps, domain, now}
}

func TestTargetBindingPreservesOriginalDispositionEvidenceAndBudgets(t *testing.T) {
	for _, state := range []string{"queued", "stopped", "canceled", "verifying"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, state)
			bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
			require.NoError(t, err)
			require.Equal(t, f.task.Target, bound.Target)
			require.Equal(t, f.proof.Target, bound.ActionTarget())
			require.Equal(t, f.task.State, bound.State)
			require.Equal(t, f.task.CycleID, bound.CycleID)
			require.Equal(t, f.task.Apply, bound.Apply)
			require.Equal(t, f.task.Capture, bound.Capture)
			require.Equal(t, f.task.Revision+1, bound.Revision)
			require.NotEmpty(t, bound.TargetBinding)
			require.Equal(t, bound.TargetBinding, bound.EvidenceArchive)
			evidence, err := f.repo.Evidence(ctx, bound.ID)
			require.NoError(t, err)
			require.NotEmpty(t, evidence.Archived)
			require.Equal(t, f.task, evidence.Archived[0], "original target and unknown request survive without rewriting old evidence")
			header, err := f.repo.ProtectionIdentity(ctx)
			require.NoError(t, err)
			again, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
			require.NoError(t, err)
			require.Equal(t, bound, again)
			after, err := f.repo.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.Equal(t, header, after, "lost acknowledgement cannot make a second binding transaction or reset usage")
			limits := config.DefaultAISettings().Budgets
			limits.DailyCalls, limits.CycleCalls = 1, 1
			_, err = f.repo.ReserveCall(ctx, "another-cycle", "merge", limits, f.now)
			var daily *BudgetError
			require.ErrorAs(t, err, &daily)
			require.Equal(t, "daily_calls", daily.Dimension)
			_, err = f.repo.ReserveCall(ctx, bound.CycleID, "merge", limits, f.now.Add(24*time.Hour))
			var cycle *BudgetError
			require.ErrorAs(t, err, &cycle)
			require.Equal(t, "cycle_calls", cycle.Dimension)
			require.ErrorIs(t, f.repo.ReservePlan(ctx, bound.CycleID, "fourth-plan"), ErrBudget)
			require.ErrorIs(t, f.repo.ReserveEntryCycle(ctx, string(bound.Target.EntryID), "fourth-cycle", f.now), ErrBudget)
			due, err := f.repo.DueTasks(ctx, f.now.Add(time.Hour), 20)
			require.NoError(t, err)
			require.Empty(t, due, "an ownership binding alone cannot bypass the still-required global quota/adoption gate")
			require.NoError(t, f.repo.db.View(func(tx *bolt.Tx) error {
				raw := tx.Bucket([]byte("tasks")).Get([]byte(bound.ID))
				require.Contains(t, string(raw), "9007199254740993")
				require.Contains(t, string(raw), "original-opaque-value")
				return nil
			}))
			require.NoError(t, f.repo.Close())
			r, err := OpenProtectedRepository(ctx, f.repo.dir, f.scope, f.domain, RepositoryOptions{ExpectedSource: header.Source})
			require.NoError(t, err)
			defer r.Close()
			reloaded, err := r.Task(ctx, bound.ID)
			require.NoError(t, err)
			require.Equal(t, bound, reloaded)
		})
	}
}

func TestTargetBindingListsAndOriginalIdentityCannotDiverge(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "queued")
	bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
	require.NoError(t, err)
	for _, list := range []string{"all", "recent"} {
		t.Run(list, func(t *testing.T) {
			var rows []Task
			var err error
			if list == "all" {
				rows, err = f.repo.Tasks(ctx)
			} else {
				rows, err = f.repo.RecentTasks(ctx, 20)
			}
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, f.proof.Target, rows[0].ActionTarget())
		})
	}
	for _, field := range []string{"binding", "cycle", "archive"} {
		t.Run(field, func(t *testing.T) {
			modified := bound
			switch field {
			case "binding":
				modified.TargetBinding = ""
			case "cycle":
				modified.CycleID = "new-allowance"
			case "archive":
				modified.EvidenceArchive = ""
			}
			_, err := f.repo.SaveTask(ctx, modified)
			require.ErrorIs(t, err, ErrTaskChanged)
		})
	}
	_, err = f.repo.BindTarget(ctx, bound.ID, bound.Revision+100, f.request, f.proof)
	require.ErrorIs(t, err, ErrTaskChanged, "a future task revision cannot masquerade as an idempotent acknowledgement")
}
