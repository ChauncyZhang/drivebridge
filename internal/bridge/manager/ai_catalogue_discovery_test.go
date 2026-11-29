package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIRootCandidatesRetainCatalogueOnlyOriginalRepository(t *testing.T) {
	for _, mode := range []string{"current_moved", "catalogue_only_config", "missing_catalogue_config"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, _ := fixture(t, nil)
			historical := m
			if mode != "current_moved" {
				historical, mount, _, _ = fixture(t, nil)
				historical.domain = m.domain
			}
			spec, err := historical.spec(ctx, mount)
			require.NoError(t, err)
			owner := ownershipFor(historical.ConfigFile(), spec)
			_, err = historical.registerHistoryRoot(ctx, owner)
			require.NoError(t, err)
			workers, err := historical.owners(ctx)
			require.NoError(t, err)
			require.Empty(t, workers, "fixture must have only catalogue provenance")
			oldAI := filepath.Join(spec.Config.StateDir, "ai", hashConfig(historical.ConfigFile()))
			r, err := ai.OpenRepository(oldAI)
			require.NoError(t, err)
			defer r.Close()
			task, err := r.Enqueue(ctx, model.AITarget{Type: "file_entry", ProfileID: spec.Profile.ID, MountID: mount, EntryID: model.EntryID(uuid.NewString())}, "original-format", "original-input")
			require.NoError(t, err)
			task, err = r.Cancel(ctx, task.ID)
			require.NoError(t, err)
			limits := config.DefaultAISettings().Budgets
			limits.DailyCalls = 1
			limits.CycleCalls = 1
			now := time.Now().UTC()
			_, err = r.ReserveCall(ctx, "original-accountless-probe", "diagnose", limits, now)
			require.NoError(t, err)
			before, err := os.ReadFile(filepath.Join(oldAI, "ai.db"))
			require.NoError(t, err)
			if mode == "current_moved" {
				require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
					c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-state")
					return nil
				}))
			}
			if mode == "missing_catalogue_config" {
				require.NoError(t, os.Remove(historical.ConfigFile()))
			}
			release, err := m.lifecycleLease(ctx)
			require.NoError(t, err)
			defer release()
			limited, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			got, err := m.knownAIRootCandidates(limited)
			require.NoError(t, err, "read-only discovery must not reopen a live original repository")
			var found *AIRootCandidate
			for i := range got.Roots {
				if got.Roots[i].Root == oldAI {
					found = &got.Roots[i]
					break
				}
			}
			require.NotNil(t, found, "original catalogue-only AI root disappeared after move/config retirement")
			require.Equal(t, "unverified_database", found.State)
			require.Equal(t, historical.ConfigFile(), found.ConfigFile)
			var originalHint bool
			for _, hint := range found.AccountHints {
				originalHint = originalHint || hint.Kind == "history_root_catalogue" && hint.ProfileID == owner.Scope.ProfileID && hint.IdentityHash == owner.Scope.IdentityHash
			}
			require.True(t, originalHint, "current config is not original account epoch provenance")
			after, err := os.ReadFile(filepath.Join(oldAI, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			afterTask, err := r.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, afterTask)
			_, err = r.ReserveCall(ctx, "another-probe", "diagnose", limits, now)
			require.ErrorIs(t, err, ai.ErrBudget)
			if mode == "missing_catalogue_config" {
				_, err = os.Stat(historical.ConfigFile())
				require.True(t, os.IsNotExist(err), "missing original config must not be manufactured")
			}
		})
	}
}

func catalogueDiscoveryTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if os.IsNotExist(err) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		key, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		info, e := entry.Info()
		if e != nil {
			return e
		}
		out[key] = info.Mode().String()
		if info.Mode().IsRegular() {
			raw, e := os.ReadFile(path)
			if e != nil {
				if runtime.GOOS == "windows" && strings.HasSuffix(path, ".lock") && info.Size() == 0 && errors.Is(e, syscall.Errno(33)) {
					out[key] += "/locked-empty/" + info.ModTime().UTC().Format(time.RFC3339Nano)
					return nil
				}
				return e
			}
			hash := sha256.Sum256(raw)
			out[key] += hex.EncodeToString(hash[:])
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

func TestAIRootCatalogueDiscoveryDoesNotReenterOwnersOrRepairEvidence(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	_, err := m.registerHistoryRoot(ctx, owner)
	require.NoError(t, err)
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	require.NoError(t, os.Remove(name))
	require.NoError(t, os.Remove(name+".origin"))
	release, err := platform.AcquireHistoryProtectionAt(ctx, m.domain, owner.Scope.IdentityHash, false)
	require.NoError(t, err)
	defer release()
	lock, err := privateLock(name + ".lock")
	require.NoError(t, err)
	defer lock.Close()
	ok, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, ok)
	before := catalogueDiscoveryTree(t, m.domain)
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	got, err := m.knownAIRootCandidates(limited)
	require.NoError(t, err)
	require.Len(t, got.HistoryRoots, 1)
	require.Equal(t, "journal_only", got.HistoryRoots[0].State)
	require.Equal(t, before, catalogueDiscoveryTree(t, m.domain), "observing paths must not repair, open roots, or create any lock")
	public, err := json.Marshal(got)
	require.NoError(t, err)
	for _, field := range []string{"auth_ref", "secret_ref", "folder_token", "user_open_id", "complete"} {
		require.NotContains(t, string(public), `"`+field+`"`)
	}
}

func TestAIRootCatalogueDiscoveryRefusesDamagedOrUnattributedNamespace(t *testing.T) {
	for _, damage := range []string{"catalogue", "origin", "head", "mirror_missing", "unknown_namespace", "unattributed_checkpoint"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			_, err := m.registerHistoryRoot(ctx, owner)
			require.NoError(t, err)
			name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
			switch damage {
			case "catalogue":
				require.NoError(t, os.WriteFile(name, []byte("{"), 0600))
			case "origin":
				var o historyRootOrigin
				_, err = readHistoryRootJSON(name+".origin", &o)
				require.NoError(t, err)
				o.Instance = uuid.NewString()
				require.NoError(t, atomicJSON(name+".origin", o))
			case "head":
				var w historyRootWitness
				_, err = readHistoryRootJSON(name+".head", &w)
				require.NoError(t, err)
				w.Instance = uuid.NewString()
				require.NoError(t, atomicJSON(name+".head", w))
			case "mirror_missing":
				removeRootJournal(t, m.historyRootLineagePath(owner.Scope.IdentityHash))
			case "unknown_namespace":
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(name), "unknown-source.json"), []byte("{}"), 0600))
			case "unattributed_checkpoint":
				removeRootJournal(t, name)
				removeRootJournal(t, m.historyRootLineagePath(owner.Scope.IdentityHash))
				require.NoError(t, os.MkdirAll(name+".checkpoints", 0700))
			}
			before := catalogueDiscoveryTree(t, m.domain)
			got, err := m.knownAIRootCandidates(ctx)
			require.Error(t, err, "unavailable original catalogue provenance is not empty healthy discovery")
			require.Empty(t, got.Roots)
			require.Equal(t, before, catalogueDiscoveryTree(t, m.domain), "discovery must preserve original damaged/unattributed metadata")
		})
	}
}

func TestAIRootCatalogueDiscoveryObservesEmptyDomainWithoutCreatingIt(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	before := catalogueDiscoveryTree(t, m.domain)
	got, err := m.knownAIRootCandidates(context.Background())
	require.NoError(t, err)
	require.Empty(t, got.HistoryRoots)
	require.Equal(t, before, catalogueDiscoveryTree(t, m.domain))
}

func TestAIRootCatalogueDiscoveryRechecksActualOriginalGeneration(t *testing.T) {
	for _, change := range []string{"new_owner", "reformatted_original", "new_namespace"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			_, err := m.registerHistoryRoot(ctx, owner)
			require.NoError(t, err)
			before, err := m.observeHistoryRootCatalogues(ctx)
			require.NoError(t, err)
			if change == "reformatted_original" {
				name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
				raw, err := os.ReadFile(name)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(name, append([]byte(" \n"), raw...), 0600))
			} else {
				other := owner
				other.Root = filepath.Join(filepath.Dir(filepath.Dir(owner.Root)), "old-other-state", "mounts", string(owner.Scope.MountID))
				other.VFSRoot = filepath.Join(other.Root, "vfs")
				if change == "new_namespace" {
					other.Scope.IdentityHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				}
				_, err = m.registerHistoryRoot(ctx, other)
				require.NoError(t, err)
			}
			require.ErrorIs(t, m.recheckHistoryRootObservation(ctx, before), ErrInstanceChanged, "actual generation changed after its original snapshot")
		})
	}
}

func TestAIRootCatalogueDiscoveryRetainsConflictingOriginalEpochs(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	_, err := m.registerHistoryRoot(ctx, owner)
	require.NoError(t, err)
	other := owner
	other.Scope.IdentityHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	_, err = m.registerHistoryRoot(ctx, other)
	require.NoError(t, err)
	got, err := m.knownAIRootCandidates(ctx)
	require.NoError(t, err)
	require.Len(t, got.Roots, 1)
	require.True(t, got.Roots[0].AmbiguousAccounts, "same original ProfileID with different identities must not choose current profile")
	require.Len(t, got.Roots[0].AccountHints, 2)
	actual := map[string]bool{}
	for _, hint := range got.Roots[0].AccountHints {
		require.Equal(t, owner.Scope.ProfileID, hint.ProfileID)
		actual[hint.IdentityHash] = true
	}
	require.True(t, actual[owner.Scope.IdentityHash])
	require.True(t, actual[other.Scope.IdentityHash])
}
