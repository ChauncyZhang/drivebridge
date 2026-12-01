package manager

import (
	"archive/zip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestLegacyAIQuarantineStartsWorkerButCannotAuthorizeMaintenance(t *testing.T) {
	m, _, runtime, _ := fixture(t, nil)
	archive, err := zip.OpenReader("../store/testdata/legacy_ai_gc_v5.zip")
	require.NoError(t, err)
	defer archive.Close()
	contents := map[string][]byte{}
	var original struct {
		Scope store.Scope `json:"scope"`
	}
	for _, file := range archive.File {
		r, err := file.Open()
		require.NoError(t, err)
		contents[file.Name], err = io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
	}
	require.NoError(t, json.Unmarshal(contents["fixture.json"], &original))
	ctx := context.Background()
	c, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	c.Profiles[0].ID, c.Profiles[0].IdentityHash = original.Scope.ProfileID, original.Scope.IdentityHash
	c.Remotes[0].ID, c.Remotes[0].ProfileID, c.Remotes[0].FolderToken = original.Scope.RemoteID, original.Scope.ProfileID, original.Scope.FolderToken
	c.Mounts[0].ID, c.Mounts[0].RemoteID = original.Scope.MountID, original.Scope.RemoteID
	require.NoError(t, config.Save(m.options.ConfigFile, c))
	spec, err := m.spec(ctx, original.Scope.MountID)
	require.NoError(t, err)
	for name, raw := range contents {
		if name == "fixture.json" {
			continue
		}
		require.True(t, name == "store.db" || strings.HasPrefix(name, "blobs/"))
		require.NotContains(t, name, "..")
		path := filepath.Join(spec.Paths.Root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, raw, 0600))
	}
	// This new disk-upgrade scenario uses the production readiness budget.
	// The original fixture's other tests keep their existing 2s assertion.
	m.options.ReadyTimeout = 30 * time.Second
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := m.openHistoryStore(ctx, ownershipFor(m.options.ConfigFile, spec), store.Options{}, true)
		if err != nil {
			return nil, err
		}
		if err = s.ValidateForStartup(ctx); err != nil {
			s.Close()
			return nil, err
		}
		return &workerServices{store: s, runtime: runtime, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}, nil
	}
	workerCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	t.Cleanup(func() { cancel(); workers.Wait() })
	m.spawn = func(_ context.Context, args []string, _ string) (int, error) {
		for _, arg := range args {
			if arg == "_ai_runner" {
				return 0, ErrUnavailable
			}
		}
		workers.Add(1)
		go func() { defer workers.Done(); _ = m.RunWorker(workerCtx, original.Scope.MountID) }()
		return os.Getpid(), nil
	}
	state, err := m.Start(ctx, original.Scope.MountID, true)
	require.NoError(t, err)
	require.True(t, state.Running, "the ordinary worker must become ready with old unknown AI work quarantined")
	owner := ownershipFor(m.options.ConfigFile, spec)
	snapshot, err := m.localWorker(original.Scope.MountID).services.store.HistoryProtectionSnapshot(ctx, historyOwnerSnapshotRequest(owner, uuid.NewString(), ""))
	require.NoError(t, err)
	require.Equal(t, 2, snapshot.SchemaVersion)
	request := historyOwnerSnapshotRequest(owner, uuid.NewString(), snapshot.Protection.Source)
	_, err = m.snapshotHistoryOwner(ctx, owner, request)
	require.ErrorIs(t, err, ErrHistoryProtectionSnapshot, "authenticated RPC must not turn schema2 into complete schema1 proof")
	require.Error(t, m.localWorker(original.Scope.MountID).services.store.Validate(ctx), "lifecycle deletion audits stay strict")
}
