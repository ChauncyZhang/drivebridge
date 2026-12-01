package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIQuarantineManifestProtectsOfflineWorkerAndDerivedRecipe(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	parent := strings.Repeat("a", 64)
	child := strings.Repeat("b", 64)
	records := []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: parent, Kind: "recovery", MountID: mount}, Evidence: model.AILearningEvidence{Kind: "recovery"}}, {Rule: model.AILearnedRule{ID: child, Kind: "recovery", MountID: mount}, Parents: []string{parent}, Evidence: model.AILearningEvidence{Kind: "recovery"}}}
	if err = repo.PublishRules(ctx, records); err != nil {
		t.Fatal(err)
	}
	if err = m.quarantineAI(ctx, repo, parent); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{parent, child} {
		if err = m.allowedAIRules(ctx, []string{id}); !errors.Is(err, model.ErrUnsupportedContent) {
			t.Fatal("offline manifest failed to deny", id, err)
		}
	}
	if err = m.allowedAIRules(ctx, []string{strings.Repeat("c", 64)}); err != nil {
		t.Fatal("unrelated rule revoked", err)
	}
}

// An uncontended flock does not wait on Done. This notifies only when the
// operation actually reaches its contended account admission, preserving the
// original context's cancellation/deadline semantics without timing sleeps.
type aiPolicyWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *aiPolicyWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestAIQuarantineAdmitsBeforePolicyLockAndPreservesBlockedState(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.options.ConfigFile), Accounts: []ai.RepositoryAccount{{ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}}}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	defer repo.Close()
	parent, child := strings.Repeat("a", 64), strings.Repeat("b", 64)
	records := []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: parent, Kind: "recovery", MountID: mount}, Evidence: model.AILearningEvidence{Kind: "recovery"}}, {Rule: model.AILearnedRule{ID: child, Kind: "recovery", MountID: mount}, Parents: []string{parent}, Evidence: model.AILearningEvidence{Kind: "recovery"}}}
	require.NoError(t, repo.PublishRules(ctx, records))
	before, err := repo.ProtectionIdentity(ctx)
	require.NoError(t, err)
	owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, spec.Profile.IdentityHash, false)
	require.NoError(t, err)
	defer release()
	base, cancel := context.WithCancel(ctx)
	defer cancel()
	wait := &aiPolicyWaitContext{Context: base, waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- m.quarantineAI(wait, repo, parent) }()
	select {
	case <-wait.waiting:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("quarantine did not reach the contended account admission")
	}
	policyCtx, stopPolicy := context.WithTimeout(ctx, 150*time.Millisecond)
	err = m.withAIConfigAdmission(policyCtx, func() error { return nil })
	stopPolicy()
	cancel()
	quarantineErr := <-done
	require.NoError(t, err, "an account waiter must not own the AI settings/policy lock")
	require.ErrorIs(t, quarantineErr, context.Canceled)
	after, err := repo.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = os.Stat(filepath.Join(root, "quarantine.json"))
	require.True(t, os.IsNotExist(err), "canceled admission cannot publish an uncommitted manifest")
	stored, err := repo.Rules(ctx)
	require.NoError(t, err)
	for _, record := range stored {
		require.False(t, record.Quarantined)
	}
	// Reuse the coordinator's actual account ownership instead of reentering
	// its OS lock, and finish the same original parent/derived-rule operation.
	require.NoError(t, m.quarantineAI(owned, repo, parent))
	for _, id := range []string{parent, child} {
		require.ErrorIs(t, m.allowedAIRules(ctx, []string{id}), model.ErrUnsupportedContent)
	}
}

func TestAIQuarantineReleasesAdmissionBeforeWorkerDelivery(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.options.ConfigFile), Accounts: []ai.RepositoryAccount{{ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}}}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	defer repo.Close()
	parent := strings.Repeat("a", 64)
	require.NoError(t, repo.PublishRules(ctx, []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: parent, Kind: "recovery", MountID: mount}, Evidence: model.AILearningEvidence{Kind: "recovery"}}}))
	instance, key := uuid.NewString(), strings.Repeat("c", 64)
	entered, finished := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finished) }) }
	defer finish()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ai/quarantine" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("X-DriveBridge-Instance") != instance {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		close(entered)
		select {
		case <-finished:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(envelope{InstanceID: instance, PID: os.Getpid(), MountID: mount, ConfigFile: m.options.ConfigFile, Ready: true})
	}))
	defer server.Close()
	require.NoError(t, platform.EnsurePrivateDir(spec.Paths.Root))
	require.NoError(t, os.WriteFile(filepath.Join(spec.Paths.Root, "ipc.key"), []byte(key), 0600))
	require.NoError(t, m.writeEndpoint(mount, endpoint{SchemaVersion: 1, MountID: mount, ConfigFile: m.options.ConfigFile, InstanceID: instance, PID: os.Getpid(), Address: server.URL, KeyRef: "ipc.key"}))
	requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.quarantineAI(requestCtx, repo, parent) }()
	select {
	case <-entered:
	case <-requestCtx.Done():
		finish()
		<-done
		t.Fatal("quarantine did not reach its authenticated worker delivery")
	}
	// The manifest is authoritative before delivery. An unavailable/slow
	// worker must not retain account admission or the policy lock over its RPC.
	denied := m.allowedAIRules(ctx, []string{parent})
	accountLocks, accountErr := filepath.Glob(filepath.Join(m.domain, "history", "protection", "*.lock"))
	var accountFree bool
	if accountErr == nil && len(accountLocks) == 1 {
		account := flock.New(accountLocks[0], flock.SetFlag(os.O_RDWR))
		accountFree, accountErr = account.TryLock()
		accountErr = errors.Join(accountErr, account.Close())
	}
	policy := flock.New(config.AISettingsPath(m.ConfigFile())+".lock", flock.SetFlag(os.O_RDWR))
	policyFree, policyErr := policy.TryLock()
	policyErr = errors.Join(policyErr, policy.Close())
	finish()
	quarantineErr := <-done
	require.ErrorIs(t, denied, model.ErrUnsupportedContent)
	require.NoError(t, accountErr)
	require.Len(t, accountLocks, 1)
	require.True(t, accountFree, "worker delivery retained account admission after the durable manifest")
	require.NoError(t, policyErr)
	require.True(t, policyFree, "worker delivery retained the local policy lock")
	require.NoError(t, quarantineErr)
}
