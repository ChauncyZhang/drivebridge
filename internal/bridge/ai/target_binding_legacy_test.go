package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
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

func TestTargetBindingActualOldJoinedTaskAndStorePreserveOriginalLineage(t *testing.T) {
	joined := os.Getenv("DRIVEBRIDGE_TEST_OLD_AI_JOINED_BINARY")
	oldStore := os.Getenv("DRIVEBRIDGE_TEST_OLD_STORE_BINARY")
	if joined == "" || oldStore == "" {
		t.Skip("exact old joined task/Store producer binaries required")
	}
	ctx := context.Background()
	root := filepath.Dir(pipelineDir(t))
	scope := store.Scope{MountID: model.MountID(uuid.NewString()), ProfileID: model.ProfileID(uuid.NewString()), RemoteID: model.RemoteID(uuid.NewString()), IdentityHash: "original-joined-verified-account", FolderToken: "original-joined-root"}
	storeDir := filepath.Join(root, "mounts", string(scope.MountID))
	result := filepath.Join(root, "old-store-result.json")
	storeCase := filepath.Join(root, "old-store-case.json")
	raw, err := json.Marshal(struct {
		Root   string
		Floor  int
		Scope  store.Scope
		Result string
	}{storeDir, 5, scope, result})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(storeCase, raw, 0600))
	run := func(binary, pattern string, vars ...string) {
		t.Helper()
		child, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		command := exec.CommandContext(child, binary, "-test.run="+pattern)
		command.Env = append([]string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir()}, vars...)
		out, e := command.CombinedOutput()
		require.NoError(t, e, "actual old producer: %s", out)
	}
	run(oldStore, "^TestDriveBridgeOldStoreProcess$", "DRIVEBRIDGE_TEST_OLD_STORE_CASE="+storeCase, "DRIVEBRIDGE_TEST_OLD_STORE_MODE=seed")
	var originalStore struct {
		Entry model.Entry
		Job   model.Job
	}
	raw, err = os.ReadFile(result)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &originalStore))
	body, err := os.ReadFile(filepath.Join(storeDir, "blobs", string(originalStore.Entry.Local)))
	require.NoError(t, err)
	require.Equal(t, "legacy store original", string(body))
	dir := filepath.Join(root, "ai")
	aiCase := filepath.Join(root, "old-ai-case.json")
	raw, err = json.Marshal(struct {
		Root       string
		Target     model.AITarget
		Body       []byte
		Generation uint64
	}{dir, model.AITarget{MountID: scope.MountID, EntryID: originalStore.Entry.ID, JobID: originalStore.Job.ID}, body, originalStore.Job.Generation})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(aiCase, raw, 0600))
	run(joined, "^TestCodexOldAIJoinedTargetFixture$", "DRIVEBRIDGE_TEST_OLD_AI_TARGET_CASE="+aiCase, "DRIVEBRIDGE_TEST_OLD_AI_TARGET_MODE=produce")
	run(joined, "^TestCodexOldAIJoinedTargetFixture$", "DRIVEBRIDGE_TEST_OLD_AI_TARGET_CASE="+aiCase, "DRIVEBRIDGE_TEST_OLD_AI_TARGET_MODE=inspect")
	var original oldRepositoryFixture
	raw, err = os.ReadFile(filepath.Join(dir, "old-ai-joined-result.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &original))
	require.Len(t, original.Tasks, 4)
	require.True(t, original.Tasks[2].CancellationRequested)
	domain := filepath.Join(root, "domain")
	s, err := store.OpenProtected(ctx, storeDir, scope, domain, store.Options{})
	require.NoError(t, err)
	defer s.Close()
	ps := RepositoryScope{ConfigID: strings.Repeat("c", 64), Accounts: []RepositoryAccount{{ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash}}}
	r, err := OpenProtectedRepository(ctx, dir, ps, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	usage := func() map[string]string {
		out := map[string]string{}
		require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
			for _, name := range []string{"budgets", "attempts"} {
				require.NoError(t, tx.Bucket([]byte(name)).ForEach(func(k, v []byte) error { out[name+":"+string(k)] = string(v); return nil }))
			}
			return nil
		}))
		return out
	}
	beforeUsage := usage()
	history, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	scopeRaw, _ := json.Marshal(scope)
	for _, task := range original.Tasks {
		require.Empty(t, task.Target.Type)
		require.Empty(t, task.Target.ProfileID)
		owner := model.HistoryProtectionRequest{ProfileID: scope.ProfileID, MountID: scope.MountID, IdentityHash: scope.IdentityHash, Root: storeDir, ScopeHash: hashBytes(scopeRaw), Fence: uuid.NewString(), ExpectedSource: history.Source}
		req := model.AITargetOwnershipRequest{Owner: owner, Target: task.Target}
		proof, e := s.AITargetOwnership(ctx, req)
		require.NoError(t, e)
		bound, e := r.BindTarget(ctx, task.ID, task.Revision, req, proof)
		require.NoError(t, e)
		require.Equal(t, task.Target, bound.Target)
		require.Equal(t, task.CycleID, bound.CycleID)
		require.Equal(t, task.State, bound.State)
		require.Equal(t, task.Apply, bound.Apply)
		require.Equal(t, task.CancellationRequested, bound.CancellationRequested)
		require.Equal(t, proof.Target, bound.ActionTarget())
		evidence, e := r.Evidence(ctx, bound.ID)
		require.NoError(t, e)
		require.Equal(t, task, evidence.Archived[0])
	}
	require.Equal(t, beforeUsage, usage(), "binding must not rewrite even the original raw counter/reservation bytes")
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "another-cycle", "merge", limits, original.Now)
	var daily *BudgetError
	require.ErrorAs(t, err, &daily)
	require.Equal(t, "daily_calls", daily.Dimension)
	_, err = r.ReserveCall(ctx, original.Tasks[0].CycleID, "merge", limits, original.Now.Add(24*time.Hour))
	var cycle *BudgetError
	require.ErrorAs(t, err, &cycle)
	require.Equal(t, "cycle_calls", cycle.Dimension)
	require.ErrorIs(t, r.ReservePlan(ctx, original.Tasks[0].CycleID, "fourth-plan"), ErrBudget)
	require.ErrorIs(t, r.ReserveEntryCycle(ctx, string(originalStore.Entry.ID), "fourth-cycle", original.Now), ErrBudget)
	require.NoError(t, r.Close())
	out, err := oldRepositoryCommand(t, oldRepositoryBinary(t), dir, "inspect").CombinedOutput()
	var refused *exec.ExitError
	require.True(t, errors.As(err, &refused), "%s", out)
	require.Equal(t, 79, refused.ExitCode())
	r, err = OpenProtectedRepository(ctx, dir, ps, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	for _, task := range original.Tasks {
		got, e := r.Task(ctx, task.ID)
		require.NoError(t, e)
		require.Equal(t, task.Target, got.Target)
		require.Equal(t, scope.ProfileID, got.ActionTarget().ProfileID)
	}
	require.Equal(t, beforeUsage, usage())
	require.NoError(t, s.Close())
	run(oldStore, "^TestDriveBridgeOldStoreProcess$", "DRIVEBRIDGE_TEST_OLD_STORE_CASE="+storeCase, "DRIVEBRIDGE_TEST_OLD_STORE_MODE=probe")
}
