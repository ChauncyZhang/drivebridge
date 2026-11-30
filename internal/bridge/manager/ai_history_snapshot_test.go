package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceSnapshotIncludesHistoricalRootOutsideCurrentConfig(t *testing.T) {
	for _, mode := range []string{"live_and_historical", "historical_owner_busy", "historical_alias_owner_busy", "historical_root_missing", "registered_empty", "unknown_configured_store", "changed_repo_binding"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			m, current := historyStoreOwner(t)
			spec, err := m.spec(ctx, current.Scope.MountID)
			require.NoError(t, err)
			open := func(o ownership, label string) (*store.Store, model.HistoryProtection) {
				t.Helper()
				s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				entry, err := s.EnsureEntry(ctx, "protected.txt", model.KindFile)
				require.NoError(t, err)
				_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader(label))
				require.NoError(t, err)
				got, err := s.HistoryProtection(ctx)
				require.NoError(t, err)
				require.NotEmpty(t, got.Versions)
				return s, got
			}
			root := filepath.Dir(filepath.Dir(current.Root))
			target := historyMaintenanceTarget{Profile: current.Scope.ProfileID, Identity: current.Scope.IdentityHash, StateDir: root}
			if mode == "unknown_configured_store" {
				s, err := store.OpenProtected(ctx, current.Root, current.Scope, m.domain, store.Options{})
				require.NoError(t, err)
				require.NoError(t, s.Close())
			}
			historical := current
			historical.Scope.MountID = model.MountID(uuid.NewString())
			historical.Root = filepath.Join(root, "mounts", string(historical.Scope.MountID))
			historical.VFSRoot = filepath.Join(historical.Root, "vfs")
			archived, wantArchived := open(historical, "historical original protected body")
			if mode != "historical_owner_busy" {
				require.NoError(t, archived.Close())
			}
			if mode == "historical_alias_owner_busy" {
				alias := historical
				alias.ConfigFile = filepath.Join(filepath.Dir(historical.ConfigFile), "alternate.json")
				_, err := m.registerHistoryRoot(ctx, alias)
				require.NoError(t, err)
				_, err = m.bindHistoryRoot(ctx, alias, wantArchived.Source)
				require.NoError(t, err)
				lock, err := privateLock(m.runtimeLockPath(historical.Scope.MountID))
				require.NoError(t, err)
				defer lock.Close()
				owned, err := lock.TryLock()
				require.NoError(t, err)
				require.True(t, owned)
			}
			if mode == "historical_root_missing" {
				require.NoError(t, os.Rename(historical.Root, historical.Root+"-isolated"))
			}
			var wantCurrent model.HistoryProtection
			switch mode {
			case "registered_empty":
				_, err := m.registerHistoryRoot(ctx, current)
				require.NoError(t, err)
			case "unknown_configured_store":
			default:
				s, expected := open(current, "current original protected body")
				wantCurrent = expected
				w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
				stop, err := m.serveWorker(w)
				require.NoError(t, err)
				defer stop()
			}
			if mode == "changed_repo_binding" {
				target.StateDir = filepath.Join(root, "an-older-state-dir")
			}
			got, release, err := m.acquireHistoryMaintenanceSnapshot(ctx, target)
			switch mode {
			case "historical_owner_busy", "historical_alias_owner_busy", "historical_root_missing", "unknown_configured_store", "changed_repo_binding":
				require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
				require.Nil(t, release)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, release)
			defer release()
			require.Contains(t, got.Acknowledged, wantArchived.Source)
			require.Equal(t, wantArchived.Acknowledged, got.Acknowledged[wantArchived.Source])
			if wantCurrent.Source == "" {
				require.Len(t, got.Acknowledged, 1)
			} else {
				require.Len(t, got.Acknowledged, 2)
				require.Equal(t, wantCurrent.Acknowledged, got.Acknowledged[wantCurrent.Source])
			}
			for _, id := range append(wantArchived.Versions, wantCurrent.Versions...) {
				require.True(t, got.Protected[id])
			}

			blocked, stop := context.WithTimeout(ctx, 80*time.Millisecond)
			defer stop()
			unlock, err := platform.AcquireHistoryProtectionAt(blocked, m.domain, target.Identity, true)
			if unlock != nil {
				unlock()
			}
			require.Error(t, err, "policy and source proofs must remain inside the account barrier")
			configWait, stopConfig := context.WithTimeout(ctx, 80*time.Millisecond)
			defer stopConfig()
			releaseConfig, err := m.configWriterLock(configWait)
			if releaseConfig != nil {
				releaseConfig()
			}
			require.Error(t, err, "configuration cannot change before the operation commits")
		})
	}
}
