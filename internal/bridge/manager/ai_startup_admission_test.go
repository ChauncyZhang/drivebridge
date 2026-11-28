package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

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
	r, err := ai.OpenRepository(root)
	require.NoError(t, err, "failed server publication must release original database ownership")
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
