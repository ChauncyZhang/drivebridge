package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/auth"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func connectionProbeServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var input struct {
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Input) == 0 || len(input.Input[0].Content) == 0 {
			http.Error(w, "invalid synthetic request", 400)
			return
		}
		var request struct {
			Kind      string `json:"task_kind"`
			Objective string `json:"objective"`
		}
		if json.Unmarshal([]byte(input.Input[0].Content[0].Text), &request) != nil || !strings.Contains(request.Objective, "Synthetic protocol probe.") {
			http.Error(w, "unexpected non-probe", 400)
			return
		}
		parts := strings.SplitN(request.Objective, "exactly ", 2)
		if len(parts) != 2 {
			http.Error(w, "missing nonce", 400)
			return
		}
		nonce := strings.SplitN(parts[1], " and ", 2)[0]
		decision := map[string]any{"schema_version": "1", "task_kind": "diagnose", "assessment": "repairable", "summary": nonce, "evidence_refs": []any{}, "patches": []any{}, "decisions": []any{}, "recovery_actions": []any{}, "rule_proposal": nil, "missing_evidence": []any{}, "stop_reason": nil}
		raw, _ := json.Marshal(decision)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(raw)}}}}})
	}))
}

func connectionProbeHost(t *testing.T, endpoint string) (*Manager, *ai.Repository, *ai.Runner, config.AISettings) {
	t.Helper()
	ctx := context.Background()
	m, mount, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}}}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.Close() })
	secrets := platform.NewAISecretsWithLocalDir(filepath.Join(filepath.Dir(root), "controlled-keys"))
	t.Cleanup(secrets.Close)
	ref, err := secrets.SaveSession(ctx, "controlled", []byte("controlled-only-secret"))
	require.NoError(t, err)
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model, s.SecretRef = "diagnose", endpoint, "controlled-model", ref
	s.AllowedMounts = []model.MountID{mount}
	saved, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s)
	require.NoError(t, err)
	runner := &ai.Runner{Repository: repo, Process: m.aiProcessor(repo, secrets)}
	closeServer, err := m.serveAI(ctx, root, repo, secrets, runner)
	require.NoError(t, err)
	t.Cleanup(closeServer)
	return m, repo, runner, saved
}

func TestAIConnectionProbeCannotUseGenericEnqueueOrForgedInputs(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	m, repo, _, _ := connectionProbeHost(t, server.URL)
	for _, input := range []any{nil, map[string]any{"target": "arbitrary"}} {
		var task ai.Task
		require.Error(t, m.callAI(ctx, "/probe", input, &task))
		require.Empty(t, task.ID)
	}
	var task ai.Task
	require.Error(t, m.callAI(ctx, "/enqueue", aiEnqueueRequest{Target: model.AITarget{Type: "connection_probe", RepositoryID: hashConfig(m.ConfigFile())}, Failure: "probe", InputHash: "forged"}, &task))
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	spec, err := m.spec(ctx, core.Mounts[0].ID)
	require.NoError(t, err)
	require.Error(t, m.callAI(ctx, "/enqueue", aiEnqueueRequest{Target: model.AITarget{Type: "file_entry", ProfileID: spec.Profile.ID, MountID: spec.Mount.ID, EntryID: model.EntryID(uuid.NewString())}, Failure: "probe", InputHash: "forged-file-purpose"}, &task))
	tasks, err := repo.Tasks(ctx)
	require.NoError(t, err)
	require.Empty(t, tasks)
	require.Zero(t, calls.Load())
}

func TestAIConnectionProbeInflightRevocationPublishesNoStaleResult(t *testing.T) {
	for _, change := range []string{"cancel", "mode_off", "configuration"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			entered := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				close(entered)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			m, repo, runner, s := connectionProbeHost(t, server.URL)
			var task ai.Task
			require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &task))
			done := make(chan error, 1)
			go func() { done <- runner.Tick(ctx) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("synthetic model request did not enter")
			}
			// Original reference/config admission is released over model transport.
			limited, cancel := context.WithTimeout(ctx, time.Second)
			guarded, releaseGuard, err := platform.AdmitAIRepositoryProtection(limited, m.domain, hashConfig(m.ConfigFile()), false)
			require.NoError(t, err)
			_ = guarded
			releaseGuard()
			cancel()
			if change == "cancel" {
				_, err = repo.Cancel(ctx, task.ID)
				require.NoError(t, err)
				runner.Cancel(task.ID)
			} else {
				if change == "mode_off" {
					s.Mode = "off"
				} else {
					s.SecretRef = "session:changed"
				}
				_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s)
				require.NoError(t, err)
			}
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("revocation did not stop probe")
			}
			if change == "cancel" {
				got, err := repo.Task(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, "canceled", got.State)
				require.True(t, got.CancellationRequested)
			}
			require.Equal(t, int32(1), calls.Load())
			again, err := repo.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task.CycleID, again.CycleID)
			// One more admitted check must consume the same original day allowance.
			limits := s.Budgets
			limits.DailyCalls = 1
			_, err = repo.ReserveCall(ctx, "different-owner", "diagnose", limits, time.Now())
			require.ErrorIs(t, err, ai.ErrBudget)
		})
	}
}

func TestAIConnectionProbeLateValidReplyDoesNotPublishOldConfiguration(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var m *Manager
	var saved config.AISettings
	responder := connectionProbeServer(t, &calls)
	defer responder.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		changed := saved
		changed.SecretRef = "session:replacement"
		if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), saved.Revision, changed); err != nil {
			http.Error(w, "controlled setting write failed", 500)
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), "POST", responder.URL, r.Body)
		if err != nil {
			return
		}
		reply, err := http.DefaultClient.Do(request)
		if err != nil {
			return
		}
		defer reply.Body.Close()
		var envelope json.RawMessage
		if json.NewDecoder(reply.Body).Decode(&envelope) == nil {
			_, _ = w.Write(envelope)
		}
	}))
	defer server.Close()
	var repo *ai.Repository
	var runner *ai.Runner
	m, repo, runner, saved = connectionProbeHost(t, server.URL)
	var task ai.Task
	require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &task))
	require.NoError(t, runner.Tick(ctx))
	got, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.NotEqual(t, "completed", got.State)
	secrets := platform.NewAISecrets()
	defer secrets.Close()
	client, err := ai.NewClient(ai.ClientOptions{Endpoint: saved.Endpoint, Model: saved.Model, SecretRef: saved.SecretRef, Secrets: secrets})
	require.NoError(t, err)
	saved.Budgets.DailyCalls = 1
	_, err = repo.EnsureProbe(ctx, client, saved, task.CycleID)
	require.ErrorIs(t, err, ai.ErrBudget, "an old-config cached success would incorrectly bypass the exhausted allowance")
	require.Equal(t, int32(1), calls.Load())
}

func TestAIConnectionProbeManagerPollResumesSameTaskAfterKeyChange(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var reject atomic.Bool
	reject.Store(true)
	responder := connectionProbeServer(t, &calls)
	defer responder.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			http.Error(w, "controlled unauthorized", 401)
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), "POST", responder.URL, r.Body)
		if err != nil {
			return
		}
		reply, err := http.DefaultClient.Do(request)
		if err != nil {
			return
		}
		defer reply.Body.Close()
		var envelope json.RawMessage
		if json.NewDecoder(reply.Body).Decode(&envelope) == nil {
			_, _ = w.Write(envelope)
		}
	}))
	defer server.Close()
	m, repo, runner, s := connectionProbeHost(t, server.URL)
	var original ai.Task
	require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &original))
	require.NoError(t, runner.Tick(ctx))
	waiting, err := repo.Task(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", waiting.State)
	require.NotNil(t, waiting.Wait)
	var key struct {
		Ref string `json:"ref"`
	}
	require.NoError(t, m.callAI(ctx, "/secret", struct {
		Value   []byte `json:"value"`
		Session bool   `json:"session"`
	}{[]byte("controlled-replacement"), true}, &key))
	s.SecretRef = key.Ref
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s)
	require.NoError(t, err)
	reject.Store(false)
	poll, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	require.NoError(t, m.pollAIFailures(poll, repo, runner))
	woke, err := repo.Task(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", woke.State)
	require.Equal(t, original.CycleID, woke.CycleID)
	require.NoError(t, runner.Tick(ctx))
	completed, err := repo.Task(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.State)
	require.Equal(t, original.CycleID, completed.CycleID)
	require.Len(t, completed.WaitHistory, 1)
}

func TestAIConnectionProbeProtectedWithoutBorrowedMountOrAccount(t *testing.T) {
	for _, scopeMode := range []string{"old_mount_setting", "stale_mount_setting"} {
		t.Run(scopeMode, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, _ := fixture(t, nil)
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			repo, err := ai.OpenProtectedRepository(ctx, root, ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile())}, m.domain, ai.RepositoryOptions{})
			require.NoError(t, err)
			defer repo.Close()
			secrets := platform.NewAISecretsWithLocalDir(filepath.Join(filepath.Dir(root), "test-keys"))
			defer secrets.Close()
			ref, err := secrets.SaveSession(ctx, "controlled-probe", []byte("controlled-only-key"))
			require.NoError(t, err)
			var calls atomic.Int32
			server := connectionProbeServer(t, &calls)
			defer server.Close()
			s := config.DefaultAISettings()
			s.Mode, s.Endpoint, s.Model, s.SecretRef = "diagnose", server.URL, "controlled-model", ref
			if scopeMode == "old_mount_setting" {
				s.AllowedMounts = []model.MountID{mount}
			} else {
				s.AllowedMounts = []model.MountID{model.MountID(uuid.NewString())}
			}
			saved, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s)
			require.NoError(t, err)
			runner := &ai.Runner{Repository: repo, Process: m.aiProcessor(repo, secrets)}
			closeServer, err := m.serveAI(ctx, root, repo, secrets, runner)
			require.NoError(t, err)
			defer closeServer()
			var task ai.Task
			require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &task), "authenticated protected probe must not require a fake file/account")
			require.Empty(t, task.Target.MountID)
			require.Empty(t, task.Target.ProfileID)
			require.Empty(t, task.Target.EntryID)
			require.Equal(t, "connection_probe", task.Target.Type)
			originalID, originalCycle := task.ID, task.CycleID
			require.NoError(t, runner.Tick(ctx))
			got, err := repo.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", got.State)
			require.Equal(t, int32(1), calls.Load(), "no worker, provider credential or user content is needed")
			saved.Budgets.QueueSize++
			_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), saved.Revision, saved)
			require.NoError(t, err)
			var again ai.Task
			require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &again))
			require.Equal(t, originalID, again.ID)
			require.Equal(t, originalCycle, again.CycleID, "settings revisions cannot buy another cycle")
		})
	}
}

func TestAINativeConnectionProbeRetainsOriginalDailyBudgetAcrossStateMove(t *testing.T) {
	ctx := context.Background()
	m, original, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, original)
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-native-probe-budget")
		return nil
	}))
	moved, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NotEqual(t, original.Root, moved)

	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "controlled-model"
	settings.SecretRef = "local:" + uuid.NewString()
	settings.AllowedMounts = []model.MountID{core.Mounts[0].ID}
	settings.Budgets.DailyCalls = 1
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-only-probe-secret")))
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
	require.NoError(t, err)

	runnerCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runnerCtx) }()
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
		defer cancel()
		return m.callAI(check, "/status", nil, nil) == nil
	}, 5*time.Second, 10*time.Millisecond)
	var task ai.Task
	require.NoError(t, m.callAI(runnerCtx, "/probe", struct{}{}, &task))
	var recorded ai.Task
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
		defer cancel()
		var tasks []ai.Task
		if err := m.callAI(check, "/tasks", nil, &tasks); err != nil {
			return false
		}
		for _, current := range tasks {
			if current.ID == task.ID && (current.State == "completed" || current.State == "waiting_condition" || current.State == "stopped") {
				recorded = current
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "the actual moved runner processes the ordinary probe route")
	stop()
	require.NoError(t, <-done)
	require.Zero(t, calls.Load(), "moving the state directory must not renew the exhausted original daily allowance")
	require.NotEqual(t, "completed", recorded.State)
}

func TestAINativeDailyAllowanceSerializesTwoLiveChargingRoots(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	first, firstMount, _, _ := fixture(t, nil)
	second, secondMount, _, _ := fixture(t, nil)
	second.domain, second.startLease = first.domain, first.startLease
	managers := []*Manager{first, second}
	for i, host := range managers {
		mount := []model.MountID{firstMount, secondMount}[i]
		settings := config.DefaultAISettings()
		settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "controlled-model"
		settings.SecretRef = "local:" + uuid.NewString()
		settings.AllowedMounts = []model.MountID{mount}
		settings.Budgets.DailyCalls = 1
		require.NoError(t, platform.SaveLocalAISecret(ctx, host.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-only-probe-secret")))
		_, err := config.SaveAISettings(ctx, config.AISettingsPath(host.ConfigFile()), 0, settings)
		require.NoError(t, err)
	}
	type running struct {
		host   *Manager
		cancel context.CancelFunc
		done   chan error
	}
	runners := make([]running, 0, len(managers))
	for _, host := range managers {
		runnerCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		runners = append(runners, running{host: host, cancel: cancel, done: done})
		t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
		go func() { done <- host.RunAIRunner(runnerCtx) }()
		require.Eventually(t, func() bool {
			check, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			return host.callAI(check, "/status", nil, nil) == nil
		}, 5*time.Second, 10*time.Millisecond)
	}
	withGate, cancelGate := context.WithTimeout(ctx, 5*time.Second)
	defer cancelGate()
	release, err := platform.AcquireAIRootRosterProtection(withGate, first.domain, false)
	require.NoError(t, err)
	tasks := make([]ai.Task, len(runners))
	for i, runner := range runners {
		err = runner.host.callAI(withGate, "/probe", struct{}{}, &tasks[i])
		if err != nil {
			break
		}
	}
	release()
	require.NoError(t, err)
	got := make([]ai.Task, len(runners))
	for i, runner := range runners {
		require.Eventually(t, func() bool {
			check, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			var rows []ai.Task
			if runner.host.callAI(check, "/tasks", nil, &rows) != nil {
				return false
			}
			for _, row := range rows {
				if row.ID == tasks[i].ID && (row.State == "completed" || row.State == "waiting_condition") {
					got[i] = row
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
	}
	require.EqualValues(t, 1, calls.Load(), "two native charging roots share exactly one remaining real call")
	states := []string{got[0].State, got[1].State}
	require.ElementsMatch(t, []string{"completed", "waiting_condition"}, states)
	for _, runner := range runners {
		check, stop := context.WithTimeout(ctx, time.Second)
		var usage ai.BudgetUsage
		err := runner.host.callAI(check, "/budget-usage", nil, &usage)
		stop()
		require.NoError(t, err)
		require.Equal(t, 1, usage.Used, "reported usage includes the original accepted charge on the other live root")
		require.Zero(t, usage.Remaining)
	}

	for _, task := range got {
		if task.State == "waiting_condition" {
			require.NotNil(t, task.Wait)
			require.Equal(t, ai.WaitDailyBudget, task.Wait.Reason)
			require.NotNil(t, task.BudgetStop)
			require.EqualValues(t, 1, task.BudgetStop.Used)
		}
	}
}

func offlineCoordinatedChargeRepository(t *testing.T, m *Manager, root string) *ai.Repository {
	t.Helper()
	ctx := context.Background()
	req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
	header, err := ai.ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "5", header.Floor)
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Equal(t, roster.Instance, header.ChargeInstallation)
	repo, err := ai.OpenProtectedRepository(ctx, root, chargeScopeForOriginal(AIRootCandidate{ConfigFile: m.ConfigFile()}, header),
		m.domain, ai.RepositoryOptions{ExpectedBootstrap: &header, ChargeInstallation: roster.Instance})
	require.NoError(t, err)
	return repo
}

func nativeChargeRollbackFixture(t *testing.T) (*Manager, AIRootCandidate) {
	t.Helper()
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	task, err := repo.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-ordinary-task"}, "format", "original-input")
	require.NoError(t, err)
	_, err = repo.Cancel(ctx, task.ID)
	require.NoError(t, err)
	_, err = repo.ReserveCall(ctx, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now().UTC())
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	original := AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}
	finishOriginalAIRosterScan(t, m, original)
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	return m, original
}

func TestAINativeDailyBudgetDoesNotRegainAlreadyDispatchedChargeAfterRollback(t *testing.T) {
	ctx := context.Background()
	m, original := nativeChargeRollbackFixture(t)
	path := filepath.Join(original.Root, "ai.db")
	earlier, err := os.ReadFile(path)
	require.NoError(t, err)
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "before-rollback"
	settings.SecretRef = "local:" + uuid.NewString()
	settings.AllowedMounts = []model.MountID{core.Mounts[0].ID}
	settings.Budgets.DailyCalls = 2
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-only-probe-secret")))
	saved, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
	require.NoError(t, err)
	runProbe := func() (ai.Task, error) {
		runnerCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- m.RunAIRunner(runnerCtx) }()
		defer func() { stop(); require.NoError(t, <-done) }()
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			return m.callAI(check, "/status", nil, nil) == nil
		}, 5*time.Second, 10*time.Millisecond)
		var task ai.Task
		err := m.callAI(runnerCtx, "/probe", struct{}{}, &task)
		if err != nil {
			return task, err
		}
		var result ai.Task
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			var rows []ai.Task
			if m.callAI(check, "/tasks", nil, &rows) != nil {
				return false
			}
			for _, r := range rows {
				if r.ID == task.ID && (r.State == "completed" || r.State == "stopped" || r.State == "waiting_condition" || r.LastError == "ai_unavailable") {
					result = r
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
		return result, nil
	}
	first, err := runProbe()
	require.NoError(t, err)
	require.Equal(t, "completed", first.State)
	require.EqualValues(t, 1, calls.Load())
	current, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEqual(t, earlier, current)
	require.NoError(t, os.WriteFile(path, earlier, 0600))
	saved.Model = "after-rollback"
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), saved.Revision, saved)
	require.NoError(t, err)

	restart, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	require.ErrorIs(t, m.RunAIRunner(restart), ErrAIRootRosterIntegrity, "a whole valid old transaction cannot replace the charged source")
	require.EqualValues(t, 1, calls.Load(), "a complete prior on-disk transaction cannot renew a call already sent to Responses")
}

func TestAINativeDailyBudgetChecksOriginalCounterAfterNewerRevision(t *testing.T) {
	ctx := context.Background()
	m, original := nativeChargeRollbackFixture(t)
	path := filepath.Join(original.Root, "ai.db")
	earlier, err := os.ReadFile(path)
	require.NoError(t, err)
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "before-rollback"
	settings.SecretRef = "local:" + uuid.NewString()
	settings.AllowedMounts = []model.MountID{core.Mounts[0].ID}
	settings.Budgets.DailyCalls = 2
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-only-probe-secret")))
	saved, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
	require.NoError(t, err)
	runProbe := func() (ai.Task, error) {
		runnerCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- m.RunAIRunner(runnerCtx) }()
		defer func() { stop(); require.NoError(t, <-done) }()
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			return m.callAI(check, "/status", nil, nil) == nil
		}, 5*time.Second, 10*time.Millisecond)
		var task ai.Task
		err := m.callAI(runnerCtx, "/probe", struct{}{}, &task)
		if err != nil {
			return task, err
		}
		var result ai.Task
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			var rows []ai.Task
			if m.callAI(check, "/tasks", nil, &rows) != nil {
				return false
			}
			for _, r := range rows {
				if r.ID == task.ID && (r.State == "completed" || r.State == "stopped" || r.State == "waiting_condition" || r.LastError == "ai_unavailable") {
					result = r
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
		return result, nil
	}
	first, err := runProbe()
	require.NoError(t, err)
	require.Equal(t, "completed", first.State)
	require.EqualValues(t, 1, calls.Load())
	current, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEqual(t, earlier, current)
	require.NoError(t, os.WriteFile(path, earlier, 0600))
	rolledBack := offlineCoordinatedChargeRepository(t, m, original.Root)
	for k := 0; k < 20; k++ {
		claimed, err := rolledBack.ClaimNotification(ctx, uuid.NewString(), "independent-local-evidence")
		require.NoError(t, err)
		require.True(t, claimed)
	}
	newer, err := rolledBack.RepositoryBootstrap(ctx, ai.RepositoryBootstrapRequest{Root: original.Root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()})
	require.NoError(t, err)
	require.NoError(t, rolledBack.Close())
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Greater(t, newer.Revision, roster.Roots[0].HighRevision, "independent valid writes may advance revision without restoring an original charge")
	saved.Model = "after-rollback"
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), saved.Revision, saved)
	require.NoError(t, err)

	second, err := runProbe()
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load(), "a newer transaction revision must not hide a missing original daily charge")
	require.NotEqual(t, "completed", second.State)
}

func TestAINativeDailyAdmissionReleasesRosterWhenPeerReadStalls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peer, original, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, peer, original)
	host, _, _, _ := fixture(t, nil)
	host.domain, host.startLease = peer.domain, peer.startLease
	root, err := host.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	_, err = host.registerAIChargingRoot(ctx, root, repo)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	require.NoError(t, host.activateNativeChargeRoots(ctx))
	repo = offlineCoordinatedChargeRepository(t, host, root)
	defer func() { require.NoError(t, repo.Close()) }()
	owner, err := host.registerAIChargingRoot(ctx, root, repo)
	require.NoError(t, err)
	observed, err := peer.retainedAIRoot(ctx, original.Root)
	require.NoError(t, err)
	require.NotNil(t, observed)

	hit := make(chan struct{}, 1)
	releasePeer := make(chan struct{})
	ep := endpoint{SchemaVersion: 1, ConfigFile: original.ConfigFile, InstanceID: uuid.NewString(), PID: os.Getpid(), KeyRef: "control.key"}
	key := strings.Repeat("b", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
		require.Equal(t, ep.InstanceID, r.Header.Get("X-DriveBridge-Instance"))
		switch r.URL.Path {
		case "/bootstrap":
			var req ai.RepositoryBootstrapRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			value := observed.Header
			value.Fence = req.Fence
			raw, err := json.Marshal(value)
			require.NoError(t, err)
			require.NoError(t, json.NewEncoder(w).Encode(envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true, Data: raw}))
		case "/daily-charge":
			hit <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-releasePeer:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() { close(releasePeer); server.Close() }()
	ep.Address = server.URL
	require.NoError(t, atomicJSON(filepath.Join(original.Root, "endpoint.json"), ep))
	require.NoError(t, os.WriteFile(filepath.Join(original.Root, "control.key"), []byte(key), 0600))
	result := make(chan error, 1)
	go func() {
		_, _, release, err := host.admitOriginalBudgets(ctx, owner, repo, ai.CoordinatedBudgetRequest{At: time.Now(), Adopt: true})
		if release != nil {
			release()
		}
		result <- err
	}()
	select {
	case <-hit:
	case err := <-result:
		t.Fatalf("did not reach the typed peer read: %v", err)
	case <-time.After(4 * time.Second):
		cancel()
		t.Fatal("did not reach the typed peer read")
	}
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		cancel()
		<-result
		t.Fatal("stalled peer kept the installation roster charging gate")
	}
	free, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	release, err := platform.AcquireAIRootRosterProtection(free, host.domain, false)
	require.NoError(t, err)
	release()
}

func TestAINativeDailyBudgetDiscoversUnenrolledHistoricalWorkerRoot(t *testing.T) {
	ctx := context.Background()
	m, original, _, _ := originalAIRosterFixture(t)
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	spec, err := m.spec(ctx, core.Mounts[0].ID)
	require.NoError(t, err)
	require.NoError(t, m.recordOwner(spec))
	initial, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Empty(t, initial.Roots, "old installed runner did not enroll its AI database")
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-native-probe-budget")
		return nil
	}))
	moved, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NotEqual(t, original.Root, moved)
	discovery, err := m.knownAIRootCandidates(ctx)
	require.NoError(t, err)
	found := false
	for _, candidate := range discovery.Roots {
		if candidate.Root == original.Root && candidate.State == "unverified_database" {
			found = true
		}
	}
	require.True(t, found, "the old root is present in real recorded worker history")
	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "controlled-model"
	settings.SecretRef = "local:" + uuid.NewString()
	settings.AllowedMounts = []model.MountID{core.Mounts[0].ID}
	settings.Budgets.DailyCalls = 1
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-only-probe-secret")))
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
	require.NoError(t, err)

	runnerCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runnerCtx) }()
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
		defer cancel()
		return m.callAI(check, "/status", nil, nil) == nil
	}, 5*time.Second, 10*time.Millisecond)
	var task ai.Task
	require.NoError(t, m.callAI(runnerCtx, "/probe", struct{}{}, &task))
	var recorded ai.Task
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
		defer cancel()
		var tasks []ai.Task
		if err := m.callAI(check, "/tasks", nil, &tasks); err != nil {
			return false
		}
		for _, current := range tasks {
			if current.ID == task.ID && (current.State == "completed" || current.State == "waiting_condition" || current.State == "stopped") {
				recorded = current
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "the actual moved runner processes the ordinary probe route")
	stop()
	require.NoError(t, <-done)
	require.Zero(t, calls.Load(), "moving the state directory must not renew the exhausted original daily allowance")
	require.NotEqual(t, "completed", recorded.State)
}

func TestAINativeDailyBudgetDurablyAdoptsAnAlreadyExhaustedHistoricalCounter(t *testing.T) {
	ctx := context.Background()
	m, mount, _, _ := fixture(t, nil)
	oldRoot, err := m.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(oldRoot)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	original := AIRootCandidate{ConfigFile: m.ConfigFile(), Root: oldRoot}
	finishOriginalAIRosterScan(t, m, original)
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	oldFile := filepath.Join(oldRoot, "ai.db")
	before, err := os.ReadFile(oldFile)
	require.NoError(t, err)
	repo = offlineCoordinatedChargeRepository(t, m, oldRoot)
	cfg := config.DefaultAISettings()
	cfg.Budgets.DailyCalls = 1
	// Simulate interruption after the original transaction persisted its
	// normal charge but before its own independent roster witness advanced.
	interrupted := repo.WithBudgetAdmission(func(context.Context, ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return ai.CoordinatedBudgetUsage{}, func(context.Context, string) error { return nil }, func() {}, nil
	})
	_, err = interrupted.ReserveCall(ctx, "old-already-spent", "diagnose", cfg.Budgets, time.Now().UTC())
	require.NoError(t, err)
	require.NoError(t, repo.Close())

	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	cfg.Mode, cfg.Endpoint, cfg.Model = "diagnose", server.URL, "controlled-model"
	cfg.AllowedMounts = []model.MountID{mount}
	cfg.SecretRef = "local:" + uuid.NewString()
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), cfg.SecretRef, []byte("controlled-only-probe-secret")))
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, cfg)
	require.NoError(t, err)
	move := func(dir string) {
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.StateDir = filepath.Join(filepath.Dir(c.StateDir), dir)
			return nil
		}))
	}
	probe := func() ai.Task {
		runner, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- m.RunAIRunner(runner) }()
		defer func() { cancel(); require.NoError(t, <-done) }()
		require.Eventually(t, func() bool {
			check, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			return m.callAI(check, "/status", nil, nil) == nil
		}, 5*time.Second, 10*time.Millisecond)
		var task ai.Task
		require.NoError(t, m.callAI(runner, "/probe", struct{}{}, &task))
		var found ai.Task
		require.Eventually(t, func() bool {
			check, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			var tasks []ai.Task
			if m.callAI(check, "/tasks", nil, &tasks) != nil {
				return false
			}
			for _, row := range tasks {
				if row.ID == task.ID && (row.State == "completed" || row.State == "waiting_condition" || row.LastError == "ai_unavailable") {
					found = row
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
		return found
	}
	move("first-new-charging-root")
	first := probe()
	require.Equal(t, "waiting_condition", first.State)
	require.Zero(t, calls.Load())
	require.NoError(t, os.WriteFile(oldFile, before, 0600))
	repo = offlineCoordinatedChargeRepository(t, m, oldRoot)
	for i := 0; i < 20; i++ {
		claimed, err := repo.ClaimNotification(ctx, uuid.NewString(), "independent-local-evidence")
		require.NoError(t, err)
		require.True(t, claimed)
	}
	require.NoError(t, repo.Close())
	move("second-new-charging-root")
	second := probe()
	require.Zero(t, calls.Load(), "observing an old exhausted day durably preserves its charge even when it never permits a local reservation")
	require.NotEqual(t, "completed", second.State)
}

func TestAINativeDailyAdmissionReobservesStablePeerAfterUnrelatedCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, original, _, _ := originalAIRosterFixture(t)
	observed := finishOriginalAIRosterScan(t, peer, original)
	repo, err := ai.OpenRepository(original.Root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	ep := endpoint{SchemaVersion: 1, ConfigFile: original.ConfigFile, InstanceID: uuid.NewString(), PID: os.Getpid(), KeyRef: "control.key"}
	key := strings.Repeat("c", 64)
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
		require.Equal(t, ep.InstanceID, r.Header.Get("X-DriveBridge-Instance"))
		reply := envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true}
		var v any
		var err error
		switch r.URL.Path {
		case "/bootstrap":
			var req ai.RepositoryBootstrapRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			v, err = repo.RepositoryBootstrap(r.Context(), req)
		case "/daily-charge":
			var req ai.RepositoryDailyChargeRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if reads.Add(1) == 1 {
				require.NoError(t, repo.ReservePlan(r.Context(), "unrelated-source-work", "test-local-plan"))
			}
			v, err = repo.RepositoryDailyCharge(r.Context(), req)
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			reply.Error = aiErrorInfo(err)
		} else {
			reply.Data, _ = json.Marshal(v)
		}
		require.NoError(t, json.NewEncoder(w).Encode(reply))
	}))
	defer server.Close()
	ep.Address = server.URL
	require.NoError(t, atomicJSON(filepath.Join(original.Root, "endpoint.json"), ep))
	require.NoError(t, os.WriteFile(filepath.Join(original.Root, "control.key"), []byte(key), 0600))
	charge, err := peer.readRetainedDailyCharge(ctx, observed, time.Now().UTC().Format(time.DateOnly), ai.CoordinatedBudgetRequest{})
	require.NoError(t, err, "an unrelated commit requires a fresh proof from the same original peer")
	require.Equal(t, 1, charge.Calls)
	require.EqualValues(t, 2, reads.Load())
}

func TestAINativeDailyMigrationFencesHistoricalAndCurrentRoots(t *testing.T) {
	ctx := context.Background()
	m, original, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, original)
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-native-probe-budget")
		return nil
	}))
	moved, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NotEqual(t, original.Root, moved)

	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "controlled-model"
	settings.SecretRef = "local:" + uuid.NewString()
	settings.AllowedMounts = []model.MountID{core.Mounts[0].ID}
	settings.Budgets.DailyCalls = 1
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("controlled-only-probe-secret")))
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
	require.NoError(t, err)

	runnerCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runnerCtx) }()
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			t.Errorf("AI runner exited during startup: %v", err)
			return true
		default:
		}
		check, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
		defer cancel()
		return m.callAI(check, "/status", nil, nil) == nil
	}, 12*time.Second, 25*time.Millisecond)
	if t.Failed() {
		return
	}
	roster, err := m.readAIRootRoster(runnerCtx)
	require.NoError(t, err)
	for _, root := range []string{moved, original.Root} {
		request := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
		var header ai.RepositoryBootstrap
		var readErr error
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(runnerCtx, 500*time.Millisecond)
			defer cancel()
			if root == moved {
				readErr = m.callAI(check, "/bootstrap", request, &header)
			} else {
				header, readErr = ai.ReadRepositoryBootstrap(check, request)
			}
			// Startup reconciliation can write either root during the read.
			// Validate the first stable proof without retrying a bad fence.
			return !errors.Is(readErr, model.ErrVersionChanged) && !errors.Is(readErr, bolt.ErrTimeout)
		}, 5*time.Second, 25*time.Millisecond)
		require.NoError(t, readErr)
		require.Equal(t, "5", header.Floor, "a native charge source must be fenced before the new runner is usable")
		require.Equal(t, roster.Instance, header.ChargeInstallation)
	}
	legacy, err := ai.OpenRepository(original.Root)
	if legacy != nil {
		require.NoError(t, legacy.Close())
	}
	require.ErrorIs(t, err, ai.ErrRepositoryProtectionRequired)
	var task ai.Task
	require.NoError(t, m.callAI(runnerCtx, "/probe", struct{}{}, &task))
	var recorded ai.Task
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
		defer cancel()
		var tasks []ai.Task
		if err := m.callAI(check, "/tasks", nil, &tasks); err != nil {
			return false
		}
		for _, current := range tasks {
			if current.ID == task.ID && (current.State == "completed" || current.State == "waiting_condition" || current.State == "stopped") {
				recorded = current
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "the actual moved runner processes the ordinary probe route")
	stop()
	require.NoError(t, <-done)
	require.Zero(t, calls.Load(), "moving the state directory must not renew the exhausted original daily allowance")
	require.NotEqual(t, "completed", recorded.State)
}

func TestAINativeDailyEnsureRejectsAnOtherwiseReadyUncoordinatedPeer(t *testing.T) {
	ctx := context.Background()
	m, original, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, original)
	repo, err := ai.OpenRepository(original.Root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	closePeer, err := m.serveAI(ctx, original.Root, repo, nil, &ai.Runner{Repository: repo})
	require.NoError(t, err)
	defer closePeer()
	require.NoError(t, m.callAI(ctx, "/status", nil, nil))
	require.ErrorIs(t, m.EnsureAIRunner(ctx), ai.ErrRepositoryProtectionRequired, "a healthy legacy endpoint must not be reported ready for coordinated work")
	require.NoError(t, m.callAI(ctx, "/status", nil, nil), "read observation must not close the original process without proof")
}

func TestAINativeDailyStartupAdoptsUnrosteredProtectedRepository(t *testing.T) {
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile())}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	request := ai.RepositoryBootstrapRequest{Root: root, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
	original, err := repo.RepositoryBootstrap(ctx, request)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	require.Contains(t, []string{"3", "4"}, original.Floor)

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runCtx) }()
	defer stop()
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runCtx, 100*time.Millisecond)
		defer cancel()
		return m.callAI(check, "/status", nil, nil) == nil
	}, 5*time.Second, 10*time.Millisecond)
	var migrated ai.RepositoryBootstrap
	require.NoError(t, m.callAI(runCtx, "/bootstrap", request, &migrated))
	require.Equal(t, "5", migrated.Floor)
	require.Equal(t, original.Source, migrated.Source)
	require.Equal(t, original.FileIdentity, migrated.FileIdentity)
	stop()
	require.NoError(t, <-done)
}

func TestAINativeDailyStartupCannotMutateOrEnrollForeignFence(t *testing.T) {
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile())}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	original, err := m.registerAIChargingRoot(ctx, root, repo)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	foreign, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{ExpectedBootstrap: &original.Header, ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	require.NoError(t, foreign.Close())
	path := filepath.Join(root, "ai.db")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	require.ErrorIs(t, m.RunAIRunner(ctx), ErrAIRootRosterIntegrity)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after), "native startup wrote to a foreign installation")
	current, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Equal(t, roster.Head, current.Head)
	request := ai.RepositoryBootstrapRequest{Root: root, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
	header, err := ai.ReadRepositoryBootstrap(ctx, request)
	require.NoError(t, err)
	_, err = m.registerAIChargeMember(ctx, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, header)
	require.ErrorIs(t, err, ErrAIRootRosterIntegrity, "direct enrollment must enforce the same installation binding")
}

func TestAINativeDailyFirstVerifiedAccountJoinsExistingRunner(t *testing.T) {
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	run := func() (context.Context, context.CancelFunc, <-chan error) {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- m.RunAIRunner(runCtx) }()
		t.Cleanup(stop)
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(runCtx, 250*time.Millisecond)
			defer cancel()
			return m.callAI(check, "/status", nil, nil) == nil
		}, 6*time.Second, 25*time.Millisecond)
		return runCtx, stop, done
	}
	read := func(ctx context.Context) (ai.RepositoryBootstrap, error) {
		request := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
		var result ai.RepositoryBootstrap
		err := m.callAI(ctx, "/bootstrap", request, &result)
		return result, err
	}

	readReady := func(runCtx context.Context) ai.RepositoryBootstrap {
		t.Helper()
		var snapshot ai.RepositoryBootstrap
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(runCtx, 500*time.Millisecond)
			defer cancel()
			candidate, err := read(check)
			if errors.Is(err, model.ErrVersionChanged) {
				// The initial failure scan may concurrently write an unrelated
				// transaction after bootstrap collects its first revision.
				return false
			}
			require.NoError(t, err)
			snapshot = candidate
			return true
		}, 5*time.Second, 30*time.Millisecond)
		return snapshot
	}

	runCtx, stop, done := run()
	initial := readReady(runCtx)
	require.NotNil(t, initial.Membership)
	require.Empty(t, initial.Membership.Accounts)
	historicalConfigAuthRegistry(t, m, m.ConfigFile())
	refs, err := auth.ReadReferenceInventory(ctx, m.domain)
	require.NoError(t, err)
	require.Len(t, refs.References, 1)
	ref := refs.References[0]
	want := []ai.RepositoryAccount{{ProfileID: ref.ProfileID, IdentityHash: ref.IdentityHash}}

	var expanded ai.RepositoryBootstrap
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			t.Logf("runner exited during verified membership refresh: %v", err)
			return true
		default:
		}
		check, cancel := context.WithTimeout(runCtx, 300*time.Millisecond)
		defer cancel()
		current, err := read(check)
		if err != nil || current.Membership == nil || len(current.Membership.Accounts) != 1 {
			return false
		}
		expanded = current
		return true
	}, 25*time.Second, 50*time.Millisecond, "the running process must pick up the verified local account without manual restart")
	require.NotNil(t, expanded.Membership, "the membership refresh must keep the native runner active")
	require.Equal(t, want, expanded.Membership.Accounts)
	require.Equal(t, initial.Source, expanded.Source)
	require.Equal(t, initial.ScopeHash, expanded.ScopeHash)
	require.Equal(t, initial.ChargeInstallation, expanded.ChargeInstallation)
	require.Greater(t, expanded.MembershipRevision, initial.MembershipRevision)
	stop()
	require.NoError(t, <-done)

	runCtx, stop, done = run()
	current := readReady(runCtx)
	require.NotNil(t, current.Membership)
	require.Equal(t, want, current.Membership.Accounts)
	require.Equal(t, expanded.MembershipRevision, current.MembershipRevision)
	stop()
	require.NoError(t, <-done)
}

func TestAINativeStartupBindsHistoricalTaskToItsOriginalStoreAutomatically(t *testing.T) {
	ctx := context.Background()
	m, owner, stored := snapshotFixture(t)
	entry, err := stored.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
	require.NoError(t, err)
	protection, err := stored.HistoryProtection(ctx)
	require.NoError(t, err)
	require.NoError(t, m.recordOwnership(owner))
	_, err = m.registerHistoryRoot(ctx, owner)
	require.NoError(t, err)
	_, err = m.bindHistoryRoot(ctx, owner, protection.Source)
	require.NoError(t, err)
	require.NoError(t, stored.Close())

	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	legacy, err := ai.OpenRepository(root)
	require.NoError(t, err)
	target := model.AITarget{MountID: owner.Scope.MountID, EntryID: entry.ID}
	task, err := legacy.Enqueue(ctx, target, "format", "original-format-input")
	require.NoError(t, err)
	canceled, err := legacy.Cancel(ctx, task.ID)
	require.NoError(t, err)
	_, err = legacy.ReserveCall(ctx, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now().UTC())
	require.NoError(t, err)
	require.NoError(t, legacy.Close())

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runCtx) }()
	var bound ai.Task
	var prematureExit error
	require.Eventually(t, func() bool {
		select {
		case prematureExit = <-done:
			return true
		default:
		}
		check, cancel := context.WithTimeout(runCtx, 400*time.Millisecond)
		defer cancel()
		var result []ai.Task
		if m.callAI(check, "/tasks", nil, &result) != nil {
			return false
		}
		for _, row := range result {
			if row.ID == task.ID && row.TargetBinding != "" {
				bound = row
				return true
			}
		}
		return false
	}, 16*time.Second, 40*time.Millisecond, "an original canceled task acquires its proven reference without asking the user")
	require.NoError(t, prematureExit)
	require.Equal(t, canceled.ID, bound.ID)
	require.Equal(t, canceled.Target, bound.Target)
	require.Equal(t, canceled.CycleID, bound.CycleID)
	require.Equal(t, canceled.State, bound.State)
	stop()
	require.NoError(t, <-done)

	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer func() { require.NoError(t, repo.Close()) }()
	read, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, owner.Scope.ProfileID, read.ActionTarget().ProfileID)
	require.Equal(t, entry.ID, read.ActionTarget().EntryID)
	evidence, err := repo.Evidence(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, canceled, evidence.Archived[0])
	used, err := repo.BudgetUsage(ctx, config.DefaultAISettings().Budgets.DailyCalls, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, 1, used.Used)
}

type nativeCycleOriginal struct {
	manager *Manager
	root    string
	close   func()
}

func nativeCycleBudgetPeers(t *testing.T) (*ai.Repository, *ai.Repository, nativeCycleOriginal) {
	t.Helper()
	ctx := context.Background()
	first, _, _, _ := fixture(t, nil)
	second, _, _, _ := fixture(t, nil)
	second.domain, second.startLease = first.domain, first.startLease
	roots := make([]string, 2)
	for i, m := range []*Manager{first, second} {
		root, err := m.aiRoot(ctx)
		require.NoError(t, err)
		require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
		roots[i] = root
	}
	require.NoError(t, first.activateNativeChargeRoots(ctx))
	admitted := func(m *Manager, root string) (*ai.Repository, func()) {
		repo := offlineCoordinatedChargeRepository(t, m, root)
		closeServer, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
		if err != nil {
			require.NoError(t, repo.Close())
		}
		require.NoError(t, err)
		close := sync.OnceFunc(func() {
			closeServer()
			require.NoError(t, repo.Close())
		})
		t.Cleanup(close)
		owner, err := m.retainedAIRoot(ctx, root)
		require.NoError(t, err)
		require.NotNil(t, owner)
		return repo.WithBudgetAdmission(func(ctx context.Context, request ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
			return m.admitOriginalBudgets(ctx, *owner, repo, request)
		}), close
	}
	before, close := admitted(first, roots[0])
	after, _ := admitted(second, roots[1])
	return before, after, nativeCycleOriginal{manager: first, root: roots[0], close: close}
}

func TestAINativeQuotaDoesNotRenewSameCycleAcrossOriginalRepositories(t *testing.T) {
	ctx := context.Background()
	before, after, _ := nativeCycleBudgetPeers(t)

	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 10, 1
	originalCycle := "the-same-persisted-original-cycle"
	at := time.Now().UTC()
	_, err := before.ReserveCall(ctx, originalCycle, "diagnose", limits, at)
	require.NoError(t, err)
	_, err = after.ReserveCall(ctx, originalCycle, "diagnose", limits, at)
	require.ErrorIs(t, err, ai.ErrBudget, "an independent repository must not renew the original cycle allowance")
	_, err = after.ReserveCall(ctx, "different-cycle", "diagnose", limits, at)
	require.NoError(t, err)
}

func TestAINativeCycleQuotasShareActiveTimeLearningAndPlans(t *testing.T) {
	ctx := context.Background()
	before, after, _ := nativeCycleBudgetPeers(t)
	now := time.Now().UTC()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls, limits.LearningCalls = 30, 8, 1

	learning := "original-learning-cycle"
	_, err := before.ReserveCall(ctx, learning, "learn_rule", limits, now)
	require.NoError(t, err)
	_, err = after.ReserveCall(ctx, learning, "learn_rule", limits, now)
	requireBudgetDimension(t, err, "learning_calls")
	_, err = after.ReserveCall(ctx, learning, "diagnose", limits, now)
	require.NoError(t, err, "learning and ordinary calls retain separate limits")

	active := "original-active-cycle"
	for range 3 {
		id, err := before.ReserveCall(ctx, active, "diagnose", limits, now)
		require.NoError(t, err)
		require.NoError(t, before.FinishCall(ctx, id, ai.Usage{}, now.Add(90*time.Second)))
	}
	id, err := before.ReserveCall(ctx, active, "diagnose", limits, now)
	require.NoError(t, err)
	_, err = after.ReserveCall(ctx, active, "diagnose", limits, now)
	requireBudgetDimension(t, err, "cycle_active_seconds")
	require.NoError(t, before.FinishCall(ctx, id, ai.Usage{}, now.Add(5*time.Second)))
	_, err = after.ReserveCall(ctx, active, "diagnose", limits, now)
	require.NoError(t, err, "a real completion can settle unused active reservation time")

	planned := "original-plan-cycle"
	require.NoError(t, before.ReservePlan(ctx, planned, "first-plan"))
	require.NoError(t, before.ReservePlan(ctx, planned, "second-plan"))
	require.NoError(t, after.ReservePlan(ctx, planned, "third-plan"))
	require.NoError(t, before.ReservePlan(ctx, planned, "third-plan"), "a duplicate global plan is idempotent")
	requireBudgetDimension(t, after.ReservePlan(ctx, planned, "fourth-plan"), "candidate_plans")
	require.NoError(t, after.ReservePlan(ctx, "unrelated-plan-cycle", "fourth-plan"))
}

func requireBudgetDimension(t *testing.T, err error, dimension string) {
	t.Helper()
	var budget *ai.BudgetError
	require.ErrorAs(t, err, &budget)
	require.Equal(t, dimension, budget.Dimension)
}

func TestAINativeCycleRejectsResetCounterWithoutChangingDailyCharge(t *testing.T) {
	ctx := context.Background()
	before, after, original := nativeCycleBudgetPeers(t)
	now := time.Now().UTC()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 10, 1
	cycle := "sealed-original-cycle"
	_, err := before.ReserveCall(ctx, cycle, "diagnose", limits, now)
	require.NoError(t, err)
	roster, err := original.manager.readAIRootRoster(ctx)
	require.NoError(t, err)
	var witness uint64
	for _, root := range roster.Roots {
		if root.Root == original.root {
			require.Equal(t, 1, root.CycleCharges[cycle].Calls)
			witness = root.CycleCharges[cycle].Revision
		}
	}
	require.Positive(t, witness)
	original.close()
	database, err := bolt.Open(filepath.Join(original.root, "ai.db"), 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	require.NoError(t, database.Update(func(tx *bolt.Tx) error {
		budgets := tx.Bucket([]byte("budgets"))
		key := []byte("cycle:" + cycle)
		var counter map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(budgets.Get(key), &counter))
		counter["Calls"] = json.RawMessage("0")
		raw, err := json.Marshal(counter)
		require.NoError(t, err)
		require.Greater(t, uint64(tx.ID()), witness)
		return budgets.Put(key, raw)
	}))
	require.NoError(t, database.Close())
	used, err := after.BudgetUsage(ctx, limits.DailyCalls, now)
	require.NoError(t, err)
	require.Equal(t, 1, used.Used, "the same accountable daily reservation remains in the original source")
	_, err = after.ReserveCall(ctx, cycle, "diagnose", limits, now)
	require.ErrorIs(t, err, ErrAIRootRosterIntegrity)
	_, err = after.ReserveCall(ctx, "separate-original-cycle", "diagnose", limits, now)
	require.NoError(t, err)
}

func TestAINativeEntryQuotaKeepsTheSameRollingWindowAcrossRepositories(t *testing.T) {
	ctx := context.Background()
	before, after, _ := nativeCycleBudgetPeers(t)
	at := time.Now().UTC()
	entry := "the-same-original-entry"
	require.NoError(t, before.ReserveEntryCycle(ctx, entry, "older-cycle", at.Add(-23*time.Hour)))
	require.NoError(t, after.ReserveEntryCycle(ctx, entry, "second-cycle", at))
	require.NoError(t, before.ReserveEntryCycle(ctx, entry, "third-cycle", at))
	require.NoError(t, after.ReserveEntryCycle(ctx, entry, "older-cycle", at), "rechecking the same cycle does not restart its 24-hour window")
	requireBudgetDimension(t, after.ReserveEntryCycle(ctx, entry, "fourth-cycle", at), "entry_cycles_24h")
	require.NoError(t, after.ReserveEntryCycle(ctx, "unrelated-entry", "fourth-cycle", at))
	require.NoError(t, after.ReserveEntryCycle(ctx, entry, "fourth-cycle", at.Add(time.Hour)), "the original reservation expires at exactly 24 hours")
	requireBudgetDimension(t, before.ReserveEntryCycle(ctx, entry, "fifth-cycle", at.Add(time.Hour)), "entry_cycles_24h")
	require.ErrorIs(t, before.ReserveEntryCycle(ctx, entry, "stale-clock-cycle", at), ErrAIRootRosterIntegrity)
}

type resourceQuotaCapture struct {
	ai.WorkerPort
	resource string
}

func (w resourceQuotaCapture) CaptureAI(_ context.Context, target model.AITarget) (model.AICapture, error) {
	return model.AICapture{Expected: model.AIExpected{Target: target}, ResourceHash: w.resource}, nil
}

func TestAINativePipelineSharesFileQuotaAcrossResourceAliases(t *testing.T) {
	ctx := context.Background()
	before, after, _ := nativeCycleBudgetPeers(t)
	objectID := model.AIResourceHash("same-verified-account", model.KindFile, "controlled-provider-object")
	run := func(repo *ai.Repository, resource, cycle string) ai.Task {
		target := model.AITarget{Type: "file_entry", ProfileID: model.ProfileID(uuid.NewString()),
			MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}
		settings := config.DefaultAISettings()
		settings.Mode, settings.AllowedMounts = "diagnose", []model.MountID{target.MountID}
		pipeline := ai.Pipeline{Repository: repo, Worker: resourceQuotaCapture{resource: resource},
			Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
		next, err := pipeline.Process(ctx, ai.Task{ID: uuid.NewString(), State: "queued", Target: target,
			Failure: "format", CycleID: cycle, OwnerKey: "current-verified-work"})
		require.NoError(t, err)
		return next
	}
	require.Equal(t, "diagnosing", run(before, objectID, "first-cycle").State)
	require.Equal(t, "diagnosing", run(after, objectID, "second-cycle").State)
	require.Equal(t, "diagnosing", run(before, objectID, "third-cycle").State)
	fourth := run(after, objectID, "fourth-cycle")
	require.NotNil(t, fourth.BudgetStop)
	require.Equal(t, "entry_cycles_24h", fourth.BudgetStop.Dimension)
	otherAccount := model.AIResourceHash("different-verified-account", model.KindFile, "controlled-provider-object")
	require.Equal(t, "diagnosing", run(after, otherAccount, "fourth-cycle").State)
}

func TestAINativeStartupKeepsOldEntryWindowForResyncedProviderObject(t *testing.T) {
	ctx := context.Background()
	m, owner, stored := snapshotFixture(t)
	entry, err := stored.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
	require.NoError(t, err)
	protection, err := stored.HistoryProtection(ctx)
	require.NoError(t, err)
	require.NoError(t, m.recordOwnership(owner))
	_, err = m.registerHistoryRoot(ctx, owner)
	require.NoError(t, err)
	_, err = m.bindHistoryRoot(ctx, owner, protection.Source)
	require.NoError(t, err)
	require.NoError(t, stored.Close())

	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	legacy, err := ai.OpenRepository(root)
	require.NoError(t, err)
	target := model.AITarget{MountID: owner.Scope.MountID, EntryID: entry.ID}
	task, err := legacy.Enqueue(ctx, target, "format", "original-format-input")
	require.NoError(t, err)
	canceled, err := legacy.Cancel(ctx, task.ID)
	require.NoError(t, err)
	_, err = legacy.ReserveCall(ctx, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now().UTC())
	require.NoError(t, err)
	at := time.Now().UTC()
	for _, prior := range []string{"old-entry-cycle-first", "old-entry-cycle-second", "old-entry-cycle-third"} {
		require.NoError(t, legacy.ReserveEntryCycle(ctx, string(entry.ID), prior, at))
	}
	require.NoError(t, legacy.Close())

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runCtx) }()
	var bound ai.Task
	var prematureExit error
	require.Eventually(t, func() bool {
		select {
		case prematureExit = <-done:
			return true
		default:
		}
		check, cancel := context.WithTimeout(runCtx, 400*time.Millisecond)
		defer cancel()
		var result []ai.Task
		if m.callAI(check, "/tasks", nil, &result) != nil {
			return false
		}
		for _, row := range result {
			if row.ID == task.ID && row.TargetBinding != "" {
				bound = row
				return true
			}
		}
		return false
	}, 16*time.Second, 40*time.Millisecond, "an original canceled task acquires its proven reference without asking the user")
	require.NoError(t, prematureExit)
	require.Equal(t, canceled.ID, bound.ID)
	require.Equal(t, canceled.Target, bound.Target)
	require.Equal(t, canceled.CycleID, bound.CycleID)
	require.Equal(t, canceled.State, bound.State)
	stop()
	require.NoError(t, <-done)

	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer func() { require.NoError(t, repo.Close()) }()
	read, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, owner.Scope.ProfileID, read.ActionTarget().ProfileID)
	require.Equal(t, entry.ID, read.ActionTarget().EntryID)
	evidence, err := repo.Evidence(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, canceled, evidence.Archived[0])
	used, err := repo.BudgetUsage(ctx, config.DefaultAISettings().Budgets.DailyCalls, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, 1, used.Used)
	retained, err := m.retainedAIRoot(ctx, root)
	require.NoError(t, err)
	require.NotNil(t, retained)
	coordinated := repo.WithBudgetAdmission(func(ctx context.Context, request ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return m.admitOriginalBudgets(ctx, *retained, repo, request)
	})
	remounted := model.AITarget{Type: "file_entry", ProfileID: owner.Scope.ProfileID, MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}
	settings := config.DefaultAISettings()
	settings.Mode, settings.AllowedMounts = "diagnose", []model.MountID{remounted.MountID}
	key := model.AIResourceHash(owner.Scope.IdentityHash, model.KindFile, "original-provider-object")
	p := ai.Pipeline{Repository: coordinated, Worker: resourceQuotaCapture{resource: key},
		Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	observed, err := p.Process(ctx, ai.Task{ID: uuid.NewString(), State: "queued", Target: remounted, Failure: "format",
		CycleID: "fourth-original-entry-cycle", OwnerKey: "newly-verified-owner"})
	require.NoError(t, err)
	require.NotNil(t, observed.BudgetStop, "a remounted object must adopt its original pre-upgrade file window")
	require.Equal(t, "entry_cycles_24h", observed.BudgetStop.Dimension)
}

func TestAINativeMembershipReloadKeepsExistingSessionSecret(t *testing.T) {
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	run := func() (context.Context, context.CancelFunc, <-chan error) {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- m.RunAIRunner(runCtx) }()
		t.Cleanup(stop)
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(runCtx, 250*time.Millisecond)
			defer cancel()
			return m.callAI(check, "/status", nil, nil) == nil
		}, 6*time.Second, 25*time.Millisecond)
		return runCtx, stop, done
	}
	read := func(ctx context.Context) (ai.RepositoryBootstrap, error) {
		request := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
		var result ai.RepositoryBootstrap
		err := m.callAI(ctx, "/bootstrap", request, &result)
		return result, err
	}

	readReady := func(runCtx context.Context) ai.RepositoryBootstrap {
		t.Helper()
		var snapshot ai.RepositoryBootstrap
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(runCtx, 500*time.Millisecond)
			defer cancel()
			candidate, err := read(check)
			if errors.Is(err, model.ErrVersionChanged) {
				// The initial failure scan may concurrently write an unrelated
				// transaction after bootstrap collects its first revision.
				return false
			}
			require.NoError(t, err)
			snapshot = candidate
			return true
		}, 5*time.Second, 30*time.Millisecond)
		return snapshot
	}

	runCtx, stop, done := run()
	var calls atomic.Int32
	server := connectionProbeServer(t, &calls)
	defer server.Close()
	var secret struct {
		Ref string `json:"ref"`
	}
	require.NoError(t, m.callAI(runCtx, "/secret", struct {
		Value   []byte `json:"value"`
		Session bool   `json:"session"`
	}{[]byte("controlled-session-only"), true}, &secret))
	require.True(t, strings.HasPrefix(secret.Ref, "session:"))
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "controlled-model"
	settings.AllowedMounts = []model.MountID{core.Mounts[0].ID}
	settings.SecretRef = secret.Ref
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
	require.NoError(t, err)
	initial := readReady(runCtx)
	require.NotNil(t, initial.Membership)
	require.Empty(t, initial.Membership.Accounts)
	historicalConfigAuthRegistry(t, m, m.ConfigFile())
	refs, err := auth.ReadReferenceInventory(ctx, m.domain)
	require.NoError(t, err)
	require.Len(t, refs.References, 1)
	ref := refs.References[0]
	want := []ai.RepositoryAccount{{ProfileID: ref.ProfileID, IdentityHash: ref.IdentityHash}}

	var expanded ai.RepositoryBootstrap
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			t.Logf("runner exited during verified membership refresh: %v", err)
			return true
		default:
		}
		check, cancel := context.WithTimeout(runCtx, 300*time.Millisecond)
		defer cancel()
		current, err := read(check)
		if err != nil || current.Membership == nil || len(current.Membership.Accounts) != 1 {
			return false
		}
		expanded = current
		return true
	}, 25*time.Second, 50*time.Millisecond, "the running process must pick up the verified local account without manual restart")
	require.NotNil(t, expanded.Membership, "the membership refresh must keep the native runner active")
	require.Equal(t, want, expanded.Membership.Accounts)
	require.Equal(t, initial.Source, expanded.Source)
	require.Equal(t, initial.ScopeHash, expanded.ScopeHash)
	require.Equal(t, initial.ChargeInstallation, expanded.ChargeInstallation)
	require.Greater(t, expanded.MembershipRevision, initial.MembershipRevision)
	var task ai.Task
	require.NoError(t, m.callAI(runCtx, "/probe", struct{}{}, &task))
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(runCtx, 350*time.Millisecond)
		defer cancel()
		var readback ai.Task
		err := m.callAI(check, "/task", struct {
			ID string `json:"id"`
		}{task.ID}, &readback)
		return err == nil && readback.State == "completed"
	}, 7*time.Second, 30*time.Millisecond, "the same process must retain its session secret across its internal scope reload")
	require.EqualValues(t, 1, calls.Load())
	stop()
	require.NoError(t, <-done)
}

func TestAINativeStartupReconcilesVerifiedHistoricalApplyWithoutReplayingIt(t *testing.T) {
	for _, mode := range []string{"verified", "moved_state_verified", "moved_native_verified", "moved_native_canceled", "accepted_with_equivalent_time", "canceled", "absent", "mismatched", "replaced"} {
		t.Run(mode, func(t *testing.T) { testNativeHistoricalApplyReadback(t, mode) })
	}
}

func testNativeHistoricalApplyReadback(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, owner, stored := snapshotFixture(t)
	entry, err := stored.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "controlled-object"})
	require.NoError(t, err)
	protection, err := stored.HistoryProtection(ctx)
	require.NoError(t, err)
	require.NoError(t, m.recordOwnership(owner))
	_, err = m.registerHistoryRoot(ctx, owner)
	require.NoError(t, err)
	_, err = m.bindHistoryRoot(ctx, owner, protection.Source)
	require.NoError(t, err)

	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	nativeMoved := mode == "moved_native_verified" || mode == "moved_native_canceled"
	moved := mode == "moved_state_verified" || nativeMoved
	canceled := mode == "canceled" || mode == "moved_native_canceled"
	var original *ai.Repository
	if nativeMoved {
		original = newNativeRetainedReceiptRepository(t, ctx, m, root)
		require.False(t, original.MigratedLegacyState())
	} else {
		original, err = ai.OpenRepository(root)
		require.NoError(t, err)
	}
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID}
	task, err := original.Enqueue(ctx, target, "format", "original-input")
	require.NoError(t, err)
	apply := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: uuid.NewString(), CandidateHash: strings.Repeat("a", 64),
		Expected: model.AIExpected{Target: target, Generation: entry.Generation,
			IdentityDigest: owner.Scope.IdentityHash, InputHash: strings.Repeat("b", 64)}}
	task.Apply, task.State = &apply, "executing"
	task, err = original.SaveTask(ctx, task)
	require.NoError(t, err)
	if canceled {
		task, err = original.Cancel(ctx, task.ID)
		require.NoError(t, err)
	}
	if moved {
		_, err = original.ReserveCall(ctx, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now().UTC())
		require.NoError(t, err)
	}
	if nativeMoved {
		require.NoError(t, original.ReserveEntryCycle(ctx, string(entry.ID), task.CycleID, time.Now().UTC()))
	}
	expected := model.AICompletedRepair{Receipt: model.AIApplyReceipt{RequestID: apply.RequestID, ValidationID: apply.ValidationID,
		CandidateHash: apply.CandidateHash, EntryID: entry.ID, JobID: model.JobID(uuid.NewString()), Generation: entry.Generation + 1,
		Origin: "ai", AcceptedAt: time.Now().UTC()}, FinalSnapshot: model.SnapshotID(uuid.NewString()),
		InputHash: apply.Expected.InputHash, OutputHash: apply.CandidateHash, ValidationHash: strings.Repeat("c", 64)}
	if mode == "accepted_with_equivalent_time" {
		receipt := expected.Receipt
		receipt.AcceptedAt = receipt.AcceptedAt.In(time.FixedZone("prior-offset", 6*60*60))
		task.Receipt = &receipt
		task.State = "verifying"
		task, err = original.SaveTask(ctx, task)
		require.NoError(t, err)
	}
	require.NoError(t, original.Close())

	spec, err := m.spec(ctx, target.MountID)
	require.NoError(t, err)
	var reads, writes atomic.Int32
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), ready: true, services: &workerServices{
		store: stored, completeAI: func(_ context.Context, id string) (model.AICompletedRepair, error) {
			reads.Add(1)
			if id != apply.RequestID {
				return model.AICompletedRepair{}, model.ErrIdentityChanged
			}
			switch mode {
			case "absent":
				return model.AICompletedRepair{}, model.ErrAIReceiptAbsent
			case "mismatched":
				foreign := expected
				foreign.OutputHash = strings.Repeat("d", 64)
				return foreign, nil
			case "replaced":
				ep, _, err := readEndpointAt(owner.Root, owner.Scope.MountID, owner.ConfigFile)
				if err != nil {
					return model.AICompletedRepair{}, err
				}
				ep.InstanceID = uuid.NewString()
				if err := atomicJSON(filepath.Join(owner.Root, "ipc.json"), ep); err != nil {
					return model.AICompletedRepair{}, err
				}
			}
			return expected, nil
		}, applyAI: func(context.Context, model.AIApplyRequest) (model.AIApplyReceipt, error) {
			writes.Add(1)
			return model.AIApplyReceipt{}, model.ErrUnknownResult
		},
	}}
	closeWorker, err := m.serveWorker(w)
	require.NoError(t, err)
	defer closeWorker()
	if moved {
		prior, err := m.retainedAIRoot(ctx, root)
		require.NoError(t, err)
		scanned := finishOriginalAIRosterScan(t, m, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root})
		if nativeMoved {
			require.NotEmpty(t, prior.CycleCharges)
			require.NotEmpty(t, prior.EntryCycles)
			require.Equal(t, prior.DailyCharges, scanned.DailyCharges)
			require.Equal(t, prior.CycleCharges, scanned.CycleCharges)
			require.Equal(t, prior.EntryCycles, scanned.EntryCycles)
		}
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-ai-with-original-mount")
			return nil
		}))
	}
	if mode == "absent" || mode == "mismatched" || mode == "replaced" {
		require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
		require.NoError(t, m.activateNativeChargeRoots(ctx))
		protected := offlineCoordinatedChargeRepository(t, m, root)
		defer protected.Close()
		var rejection error
		switch mode {
		case "absent":
			rejection = model.ErrAIReceiptAbsent
		case "mismatched":
			rejection = ai.ErrEvidenceIntegrity
		case "replaced":
			rejection = ErrInstanceChanged
		}
		require.ErrorIs(t, m.reconcileAIHistoricalTargets(ctx, protected, root), rejection)
		after, err := protected.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task.State, after.State)
		require.Equal(t, task.Apply, after.Apply)
		require.Nil(t, after.Completed)
		require.Nil(t, after.Receipt)
		require.Positive(t, reads.Load())
		require.Zero(t, writes.Load())
		return
	}
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(ctx) }()
	var readback ai.Task
	var startup error
	readbackWindow := 6 * time.Second
	if moved {
		// The original repository can be visited on the next ten-second
		// historical scan when startup overlaps the retained owner tick.
		readbackWindow = 26 * time.Second
	}
	require.Eventually(t, func() bool {
		select {
		case startup = <-done:
			return true
		default:
		}
		check, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		defer stop()
		if moved {
			if m.callAI(check, "/status", nil, nil) != nil || reads.Load() == 0 {
				return false
			}
		}
		err := m.callAI(check, "/task", struct {
			ID string `json:"id"`
		}{task.ID}, &readback)
		return err == nil && readback.Completed != nil
	}, readbackWindow, 100*time.Millisecond, "the retained executing request can finish by exact readback")
	require.NoError(t, startup)
	wantState := "completed"
	if canceled {
		wantState = "canceled"
		require.True(t, readback.CancellationRequested)
	}
	require.Equal(t, wantState, readback.State)
	require.NotNil(t, readback.Completed)
	require.Equal(t, expected, *readback.Completed)
	require.Equal(t, task.CycleID, readback.CycleID)
	if moved {
		var usage ai.BudgetUsage
		require.NoError(t, m.callAI(ctx, "/budget-usage", nil, &usage))
		require.Equal(t, 1, usage.Used, "the original day's charge remains visible across the state move")
		assertRetainedHistoricalAIRunnerTask(t, ctx, m, root, readback)
	}
	require.Positive(t, reads.Load())
	require.Zero(t, writes.Load())
	cancel()
	require.NoError(t, <-done)
}

func newNativeRetainedReceiptRepository(t *testing.T, ctx context.Context, m *Manager, root string) *ai.Repository {
	t.Helper()
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	repo := offlineCoordinatedChargeRepository(t, m, root)
	owner, err := m.retainedAIRoot(ctx, root)
	require.NoError(t, err)
	require.NotNil(t, owner)
	return repo.WithBudgetAdmission(func(ctx context.Context, request ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return m.admitOriginalBudgets(ctx, *owner, repo, request)
	})
}

func assertRetainedHistoricalAIRunnerTask(t *testing.T, ctx context.Context, m *Manager, root string, expected ai.Task) {
	t.Helper()
	original := offlineCoordinatedChargeRepository(t, m, root)
	defer original.Close()
	closeServer, err := m.serveAI(ctx, root, original, nil, &ai.Runner{Repository: original})
	require.NoError(t, err)
	defer closeServer()
	var reported ai.Task
	require.NoError(t, m.callAI(ctx, "/task", struct {
		ID string `json:"id"`
	}{expected.ID}, &reported))
	require.Equal(t, expected, reported, "a live retained repository returns the same original task as the offline read")

	endpoint, key, err := readAIEndpointAt(root, m.ConfigFile())
	require.NoError(t, err)
	bootstrap := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
	snapshot, err := original.RepositoryBootstrap(ctx, bootstrap)
	require.NoError(t, err)
	didClaim, err := original.ClaimNotification(ctx, uuid.NewString(), "unrelated-local-evidence")
	require.NoError(t, err)
	require.True(t, didClaim)
	var stale *ai.Task
	err = callEndpoint(ctx, endpoint, key, "/bootstrap/task", ai.RepositoryTaskRequest{Bootstrap: bootstrap, Snapshot: snapshot, ID: expected.ID}, &stale)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Nil(t, stale, "an earlier repository revision cannot lend authority to the current task")
}
