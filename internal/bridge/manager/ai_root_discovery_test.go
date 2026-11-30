package manager

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/stretchr/testify/require"
)

func TestAIRootCandidatesRetainOriginalStateAndObserveLiveRepositoryWithoutOpening(t *testing.T) {
	m, mount, _, _ := fixture(t, nil)
	ctx := context.Background()
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	owner := ownershipFor(m.ConfigFile(), spec)
	oldState := filepath.Join(filepath.Dir(spec.Config.StateDir), "original-state")
	owner.Root = filepath.Join(oldState, "mounts", string(mount))
	owner.VFSRoot = filepath.Join(owner.Root, "vfs")
	require.NoError(t, m.recordOwnership(owner))
	oldAI := filepath.Join(oldState, "ai", hashConfig(m.ConfigFile()))
	r, err := ai.OpenRepository(oldAI)
	require.NoError(t, err)
	defer r.Close()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "original-accountless-probe", "diagnose", limits, time.Now().UTC())
	require.NoError(t, err)
	before, err := os.ReadFile(filepath.Join(oldAI, "ai.db"))
	require.NoError(t, err)
	release, err := m.lifecycleLease(ctx)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	got, err := m.knownAIRootCandidates(limited)
	require.NoError(t, err, "candidate discovery must neither acquire lifecycle again nor open a live AI database")
	require.Len(t, got.Roots, 2)
	currentAI := filepath.Join(spec.Config.StateDir, "ai", hashConfig(m.ConfigFile()))
	found := map[string]AIRootCandidate{}
	for _, root := range got.Roots {
		found[root.Root] = root
	}
	require.Equal(t, "unverified_database", found[oldAI].State)
	require.Equal(t, "missing", found[currentAI].State)
	require.Len(t, found[oldAI].AccountHints, 1)
	require.Equal(t, owner.Scope.IdentityHash, found[oldAI].AccountHints[0].IdentityHash)
	require.Equal(t, "recorded_worker", found[oldAI].AccountHints[0].Kind)
	after, err := os.ReadFile(filepath.Join(oldAI, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = os.Stat(currentAI)
	require.True(t, os.IsNotExist(err), "discovery is not permission to initialize missing original state")
	_, err = r.ReserveCall(ctx, "another-probe", "diagnose", limits, time.Now().UTC())
	require.ErrorIs(t, err, ai.ErrBudget)
}

func TestAIRootCandidatesFindLoginOnlyAndRetainOrphanedMetadata(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	other, _, _, _ := fixture(t, nil)
	historicalConfigAuthRegistry(t, m, other.ConfigFile())
	root, err := other.aiRoot(context.Background())
	require.NoError(t, err)
	metadata := filepath.Join(root, "credential-events", "original.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(metadata), 0700))
	require.NoError(t, os.WriteFile(metadata, []byte("original epoch metadata"), 0600))
	got, err := m.knownAIRootCandidates(context.Background())
	require.NoError(t, err)
	require.True(t, got.References.Present)
	var found bool
	for _, candidate := range got.Roots {
		if candidate.Root == root {
			found = true
			require.Equal(t, other.ConfigFile(), candidate.ConfigFile)
			require.Equal(t, "orphaned_metadata", candidate.State)
			require.Len(t, candidate.AccountHints, 1)
			require.Equal(t, "verified_reference", candidate.AccountHints[0].Kind)
		}
	}
	require.True(t, found, "no Store/worker is required to retain original AI-only state")
	_, err = os.Stat(filepath.Join(root, "ai.db"))
	require.True(t, os.IsNotExist(err))
	public, err := json.Marshal(got)
	require.NoError(t, err)
	for _, field := range []string{"auth_ref", "secret_ref", "folder_token", "user_open_id"} {
		require.NotContains(t, string(public), `"`+field+`"`)
	}
}

func TestAIRootCandidatesKeepConflictingAccountEpochHintsWithoutChoosingCurrent(t *testing.T) {
	m, mount, _, _ := fixture(t, nil)
	spec, err := m.spec(context.Background(), mount)
	require.NoError(t, err)
	owner := ownershipFor(m.ConfigFile(), spec)
	require.NoError(t, m.recordOwnership(owner))
	historicalConfigAuthRegistry(t, m, m.ConfigFile())
	path := filepath.Join(m.domain, "auth", "registry.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var data map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &data))
	var refs []map[string]any
	require.NoError(t, json.Unmarshal(data["references"], &refs))
	refs[0]["profile_id"] = spec.Profile.ID
	data["references"], err = json.Marshal(refs)
	require.NoError(t, err)
	raw, err = json.Marshal(data)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0600))
	before, err := os.ReadFile(m.ConfigFile())
	require.NoError(t, err)
	got, err := m.knownAIRootCandidates(context.Background())
	require.NoError(t, err)
	require.Len(t, got.Roots, 1)
	require.True(t, got.Roots[0].AmbiguousAccounts)
	require.Len(t, got.Roots[0].AccountHints, 2)
	after, err := os.ReadFile(m.ConfigFile())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAIRootCandidatesRefuseInvalidDatabaseObjectsWithoutReinitializing(t *testing.T) {
	for _, kind := range []string{"empty_database", "database_directory", "root_file"} {
		t.Run(kind, func(t *testing.T) {
			m, _, _, _ := fixture(t, nil)
			root, err := m.aiRoot(context.Background())
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(root), 0700))
			if kind == "root_file" {
				require.NoError(t, os.WriteFile(root, []byte("original invalid root"), 0600))
			} else {
				require.NoError(t, os.Mkdir(root, 0700))
				path := filepath.Join(root, "ai.db")
				if kind == "empty_database" {
					require.NoError(t, os.WriteFile(path, nil, 0600))
				} else {
					require.NoError(t, os.Mkdir(path, 0700))
				}
			}
			got, err := m.knownAIRootCandidates(context.Background())
			require.Error(t, err)
			require.Empty(t, got.Roots)
			_, err = os.Stat(filepath.Join(root, "control.key"))
			require.True(t, os.IsNotExist(err) || kind == "root_file")
		})
	}
}
