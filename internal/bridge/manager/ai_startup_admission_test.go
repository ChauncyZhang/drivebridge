package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/stretchr/testify/require"
)

func TestAIStartupLifecycleExclusionPrecedesRepositoryEndpointAndSpawn(t *testing.T) {
	for _, entry := range []string{"run", "ensure"} {
		t.Run(entry, func(t *testing.T) {
			m, _, _, _ := fixture(t, nil)
			root, err := m.aiRoot(context.Background())
			require.NoError(t, err)
			release, err := m.lifecycleLease(context.Background())
			require.NoError(t, err)
			defer release()
			var spawns atomic.Int32
			m.spawn = func(context.Context, []string, string) (int, error) {
				spawns.Add(1)
				return 0, ErrUnavailable
			}
			limited, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if entry == "run" {
				err = m.RunAIRunner(limited)
			} else {
				err = m.EnsureAIRunner(limited)
			}
			require.ErrorIs(t, err, context.DeadlineExceeded, "AI startup must wait outside all original config/root/db/start-lock work")
			require.Zero(t, spawns.Load())
			_, err = os.Stat(root)
			require.True(t, os.IsNotExist(err), "blocked startup must not create repository/control keys/endpoints or a start lock")
		})
	}
}

func TestAIStartupAdmissionFailurePrecedesConfigRead(t *testing.T) {
	for _, entry := range []string{"run", "ensure"} {
		t.Run(entry, func(t *testing.T) {
			m, _, _, _ := fixture(t, nil)
			require.NoError(t, os.WriteFile(m.ConfigFile(), []byte(`{"broken":`), 0600))
			denied := errors.New("original lifecycle admission unavailable")
			var calls atomic.Int32
			m.startLease = func(context.Context) (func(), error) { calls.Add(1); return nil, denied }
			var err error
			if entry == "run" {
				err = m.RunAIRunner(context.Background())
			} else {
				err = m.EnsureAIRunner(context.Background())
			}
			require.ErrorIs(t, err, denied)
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

func TestAIRunnerReleasesStartupLifecycleWhileServiceRemainsReady(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(ctx) }()
	defer func() { cancel(); require.NoError(t, <-done) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		probe, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		err := m.callAI(probe, "/status", nil, nil)
		stop()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original independent runner did not become ready", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	limited, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	release, err := m.lifecycleLease(limited)
	require.NoError(t, err, "running service/model waits must not retain startup admission")
	defer release()
	require.NoError(t, m.callAI(limited, "/status", nil, nil), "read-only status remains available under outer lifecycle exclusion")
}

func TestAIRunnerStartupFailureReleasesLifecycleAndOriginalRepository(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	original, err := ai.OpenRepository(root)
	require.NoError(t, err)
	require.NoError(t, original.Close())
	require.NoError(t, os.MkdirAll(filepath.Join(root, "control.key"), 0700))
	require.Error(t, m.RunAIRunner(ctx), "real control-key filesystem failure must abort startup")
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	release, err := m.lifecycleLease(limited)
	require.NoError(t, err)
	release()
	r := offlineCoordinatedChargeRepository(t, m, root)
	require.NoError(t, r.Close())
	_, err = os.Stat(filepath.Join(root, "endpoint.json"))
	require.True(t, os.IsNotExist(err))
}

func TestAISettingsLifecycleExclusionPrecedesLocalSecretAndPolicyFiles(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	ctx := context.Background()
	release, err := m.lifecycleLease(ctx)
	require.NoError(t, err)
	defer release()
	settings := config.DefaultAISettings()
	settings.Endpoint, settings.Model = "https://example.invalid/v1/responses", "controlled"
	secret := "owned-lifecycle-fixture-value"
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = m.SaveAISettings(limited, AISetupRequest{Settings: settings, Secret: &secret})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = os.Stat(config.AISettingsPath(m.ConfigFile()))
	require.True(t, os.IsNotExist(err), "blocked save must not publish settings")
	_, err = os.Stat(m.aiLocalKeyDir())
	require.True(t, os.IsNotExist(err), "blocked save must not create or store a local key")
	release()
	view, err := m.SaveAISettings(ctx, AISetupRequest{Settings: settings, Secret: &secret})
	require.NoError(t, err, "the same request must remain valid after original exclusion ends")
	require.Equal(t, "local_file", view.SecretState)
	require.Empty(t, view.Settings.SecretRef)
}

func TestAISettingsAdmissionFailurePrecedesOriginalSettingsRead(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	require.NoError(t, os.WriteFile(config.AISettingsPath(m.ConfigFile()), []byte(`{"broken":`), 0600))
	var calls atomic.Int32
	m.startLease = func(context.Context) (func(), error) { calls.Add(1); return nil, ErrPending }
	_, err := m.SaveAISettings(context.Background(), AISetupRequest{Settings: config.DefaultAISettings()})
	require.ErrorIs(t, err, ErrPending)
	require.Equal(t, int32(1), calls.Load())
}

func TestAINativeStartupRefusesLostOriginalRepositoryBeforeDispatch(t *testing.T) {
	for _, entry := range []string{"run", "ensure"} {
		t.Run(entry, func(t *testing.T) {
			m, original, task, now := originalAIRosterFixture(t)
			finishOriginalAIRosterScan(t, m, original)
			path := filepath.Join(original.Root, "ai.db")
			initial, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.Rename(path, path+".retained"))

			var spawns atomic.Int32
			m.spawn = func(context.Context, []string, string) (int, error) {
				spawns.Add(1)
				return 0, ErrUnavailable
			}
			ctx, stop := context.WithTimeout(context.Background(), 600*time.Millisecond)
			defer stop()
			if entry == "run" {
				err = m.RunAIRunner(ctx)
			} else {
				err = m.EnsureAIRunner(ctx)
			}

			for _, name := range []string{"ai.db", "control.key", "endpoint.json", "start.lock"} {
				_, statErr := os.Lstat(filepath.Join(original.Root, name))
				require.Truef(t, os.IsNotExist(statErr), "native %s created %s before verifying the original: %v", entry, name, statErr)
			}
			require.Zero(t, spawns.Load(), "unavailable original cannot authorize a replacement process")
			require.ErrorIs(t, err, ErrAIRootRosterIntegrity)
			retained, err := os.ReadFile(path + ".retained")
			require.NoError(t, err)
			require.Equal(t, initial, retained)
			require.NoError(t, os.Rename(path+".retained", path))
			verified := finishOriginalAIRosterScan(t, m, original)
			require.True(t, verified.Seal.Exhausted)
			runnerCtx, stopRunner := context.WithCancel(context.Background())
			defer stopRunner()
			done := make(chan error, 1)
			go func() { done <- m.RunAIRunner(runnerCtx) }()
			require.Eventually(t, func() bool {
				probeCtx, cancel := context.WithTimeout(runnerCtx, 100*time.Millisecond)
				defer cancel()
				return m.callAI(probeCtx, "/status", nil, nil) == nil
			}, 5*time.Second, 10*time.Millisecond, "the restored original becomes ready")
			require.NoError(t, m.EnsureAIRunner(runnerCtx))
			require.Zero(t, spawns.Load(), "Ensure recognizes the original authenticated live runner")
			stopRunner()
			require.NoError(t, <-done)
			repo := offlineCoordinatedChargeRepository(t, m, original.Root)
			defer func() { require.NoError(t, repo.Close()) }()
			got, err := repo.Task(context.Background(), task.ID)
			require.NoError(t, err)
			require.Equal(t, task, got)
			limits := config.DefaultAISettings().Budgets
			limits.DailyCalls, limits.CycleCalls = 1, 1
			usage, err := repo.BudgetUsage(context.Background(), limits.DailyCalls, now)
			require.NoError(t, err)
			require.Equal(t, 1, usage.Used)
			_, err = repo.ReserveCall(context.Background(), "without-coordination", "diagnose", limits, now)
			require.ErrorIs(t, err, ai.ErrRepositoryProtectionRequired)
		})
	}
}

func TestAINativeStartupRejectsOriginalRollbackAndEqualBytesReplacement(t *testing.T) {
	for _, scenario := range []string{"rollback", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
			defer stop()
			m, original, _, now := originalAIRosterFixture(t)
			path := filepath.Join(original.Root, "ai.db")
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			repo, err := ai.OpenRepository(original.Root)
			require.NoError(t, err)
			_, err = repo.ReserveCall(ctx, "another-original-cycle", "diagnose", config.DefaultAISettings().Budgets, now)
			require.NoError(t, err)
			require.NoError(t, repo.Close())
			finishOriginalAIRosterScan(t, m, original)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NotEqual(t, before, after)
			if scenario == "replacement" {
				require.NoError(t, os.Rename(path, path+".original"))
				before = after
			}
			require.NoError(t, os.WriteFile(path, before, 0600))
			require.ErrorIs(t, m.RunAIRunner(ctx), ErrAIRootRosterIntegrity)
			current, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, current)
			_, err = os.Lstat(filepath.Join(original.Root, "endpoint.json"))
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestAINativeStartupRejectsDetachedLegacyEndpointAndIntegrityLossUnderStartLock(t *testing.T) {
	for _, scenario := range []string{"detached_old_peer", "lost_during_locked_check"} {
		t.Run(scenario, func(t *testing.T) {
			m, original, _, _ := originalAIRosterFixture(t)
			sealed := finishOriginalAIRosterScan(t, m, original)
			path := filepath.Join(original.Root, "ai.db")
			old, err := os.ReadFile(path)
			require.NoError(t, err)
			if scenario == "detached_old_peer" {
				require.NoError(t, os.Rename(path, path+".retained"))
				require.NoError(t, os.WriteFile(path, old, 0600))
			}

			ep := endpoint{SchemaVersion: 1, ConfigFile: original.ConfigFile, InstanceID: uuid.NewString(),
				PID: os.Getpid(), KeyRef: "control.key"}
			key := strings.Repeat("a", 64)
			var probes, statuses, spawns atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
				require.Equal(t, ep.InstanceID, r.Header.Get("X-DriveBridge-Instance"))
				reply := envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true}
				switch r.URL.Path {
				case "/bootstrap":
					var request ai.RepositoryBootstrapRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					if probes.Add(1) == 2 && scenario == "lost_during_locked_check" {
						require.NoError(t, os.Rename(path, path+".retained"))
						http.Error(w, "original unavailable", http.StatusConflict)
						return
					}
					header := sealed.Header
					header.Fence = request.Fence
					raw, encodeErr := json.Marshal(header)
					require.NoError(t, encodeErr)
					reply.Data = raw
				case "/status":
					statuses.Add(1)
				default:
					http.NotFound(w, r)
					return
				}
				require.NoError(t, json.NewEncoder(w).Encode(reply))
			}))
			defer server.Close()
			ep.Address = server.URL
			require.NoError(t, atomicJSON(filepath.Join(original.Root, "endpoint.json"), ep))
			require.NoError(t, os.WriteFile(filepath.Join(original.Root, "control.key"), []byte(key), 0600))
			m.spawn = func(context.Context, []string, string) (int, error) {
				spawns.Add(1)
				return 0, ErrUnavailable
			}
			require.ErrorIs(t, m.EnsureAIRunner(context.Background()), ErrAIRootRosterIntegrity,
				"authenticated old protocol does not replace a fresh original-file check")
			require.Zero(t, spawns.Load(), "a failed recheck cannot authorize spawn")
			require.Zero(t, statuses.Load(), "a stale original must never be handed off as ready")
		})
	}
}

func TestAIWindowsNativeStartupRetainsConfigCaseAliases(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows config hashing and file path spelling")
	}
	m, original, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, original)
	base := filepath.Base(original.ConfigFile)
	alternative := strings.ToUpper(base)
	if alternative == base {
		alternative = strings.ToLower(base)
	}
	require.NotEqual(t, base, alternative)
	m.options.ConfigFile = filepath.Join(filepath.Dir(original.ConfigFile), alternative)
	require.Equal(t, hashConfig(original.ConfigFile), hashConfig(m.ConfigFile()))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, original.Root, root, "only config spelling changes in this fixture")
	path := filepath.Join(root, "ai.db")
	require.NoError(t, os.Rename(path, path+".retained"))
	m.spawn = func(context.Context, []string, string) (int, error) {
		t.Error("case alias escaped original start admission")
		return 0, ErrUnavailable
	}
	require.ErrorIs(t, m.EnsureAIRunner(ctx), ErrAIRootRosterIntegrity)
	require.ErrorIs(t, m.RunAIRunner(ctx), ErrAIRootRosterIntegrity)
	for _, name := range []string{"ai.db", "start.lock", "endpoint.json"} {
		_, err := os.Lstat(filepath.Join(root, name))
		require.True(t, os.IsNotExist(err), name)
	}
}

func TestAINativeEnsureReloadsOriginalRosterAfterStartLockWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions provide a deterministic marker after first admission")
	}
	m, original, _, _ := originalAIRosterFixture(t)
	m.options.ReadyTimeout = 10 * time.Second
	lock := flock.New(filepath.Join(original.Root, "start.lock"))
	require.NoError(t, lock.Lock())
	defer lock.Close()
	require.NoError(t, os.Chmod(original.Root, 0755))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var spawns atomic.Int32
	m.spawn = func(context.Context, []string, string) (int, error) {
		spawns.Add(1)
		return 0, ErrUnavailable
	}
	done := make(chan error, 1)
	go func() { done <- m.EnsureAIRunner(ctx) }()
	require.Eventually(t, func() bool {
		info, err := os.Stat(original.Root)
		return err == nil && info.Mode().Perm() == 0700
	}, 5*time.Second, 5*time.Millisecond, "Ensure completed its initial roster check before waiting on the actual lock")
	sealed := finishOriginalAIRosterScan(t, m, original)
	require.True(t, sealed.Seal.Exhausted)
	path := filepath.Join(original.Root, "ai.db")
	require.NoError(t, os.Rename(path, path+".retained"))
	require.NoError(t, lock.Unlock())
	err := <-done
	require.Zero(t, spawns.Load(), "a root enrolled during the wait must prevent spawning without its original file")
	require.ErrorIs(t, err, ErrAIRootRosterIntegrity)
	_, err = os.Lstat(path)
	require.True(t, os.IsNotExist(err))
}
