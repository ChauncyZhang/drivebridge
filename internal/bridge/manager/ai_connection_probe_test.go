package manager

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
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
