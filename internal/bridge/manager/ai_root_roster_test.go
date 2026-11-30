package manager

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func originalAIRosterFixture(t *testing.T) (*Manager, AIRootCandidate, ai.Task, time.Time) {
	t.Helper()
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	r, err := ai.OpenRepository(root)
	require.NoError(t, err)
	task, err := r.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-unattributed-probe"}, "probe", "original-probe-input")
	require.NoError(t, err)
	task, err = r.Cancel(ctx, task.ID)
	require.NoError(t, err)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	now := time.Now().UTC()
	_, err = r.ReserveCall(ctx, task.CycleID, "diagnose", limits, now)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return m, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, task, now
}
func finishOriginalAIRosterScan(t *testing.T, m *Manager, candidate AIRootCandidate) AIRootInventoryState {
	t.Helper()
	for i := 0; i < 1000; i++ {
		state, err := m.scanAIRepositoryRoot(context.Background(), candidate, 3)
		require.NoError(t, err)
		if state.Scan.Exhausted {
			return state
		}
	}
	t.Fatal("original bounded traversal never exhausted")
	return AIRootInventoryState{}
}

func TestAIRootRosterResumesOriginalPagesAcrossRestartAndStateMove(t *testing.T) {
	ctx := context.Background()
	m, candidate, task, now := originalAIRosterFixture(t)
	before, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
	require.NoError(t, err)
	first, err := m.scanAIRepositoryRoot(ctx, candidate, 1)
	require.NoError(t, err)
	require.NotNil(t, first.Scan)
	require.False(t, first.Scan.Exhausted)
	require.Equal(t, uint64(1), first.Scan.Rows)
	require.Empty(t, first.Source)
	require.Nil(t, first.Header.Scope, "accountless original probe is not a verified account")
	restarted := &Manager{domain: m.domain, options: m.options, startLease: m.startLease}
	second, err := restarted.scanAIRepositoryRoot(ctx, candidate, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), second.Scan.Rows)
	require.Equal(t, first.Scan.Request, second.Scan.Request)
	require.NotEqual(t, first.Scan.PageHead, second.Scan.PageHead)
	sealed := finishOriginalAIRosterScan(t, restarted, candidate)
	require.NotNil(t, sealed.Seal)
	require.NotEmpty(t, sealed.Seal.Digest)
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-only-ai-state")
		return nil
	}))
	discovery, err := m.knownAIRootCandidates(ctx)
	require.NoError(t, err)
	var original *AIRootCandidate
	for i := range discovery.Roots {
		if discovery.Roots[i].Root == candidate.Root {
			original = &discovery.Roots[i]
		}
	}
	require.NotNil(t, original, "AI-only original root must survive a config move without Store or worker provenance")
	after, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	r, err := ai.OpenRepository(candidate.Root)
	require.NoError(t, err)
	defer r.Close()
	got, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, got)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "not-new-probe-budget", "diagnose", limits, now)
	require.ErrorIs(t, err, ai.ErrBudget)
}

func TestAIRootRosterRejectsWholeValidDBRollbackWithoutNewSource(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	old, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
	require.NoError(t, err)
	r, err := ai.OpenRepository(candidate.Root)
	require.NoError(t, err)
	_, err = r.Enqueue(ctx, model.AITarget{DiagnosticCycle: "accepted-later-original"}, "probe", "accepted-later-input")
	require.NoError(t, err)
	require.NoError(t, r.Close())
	sealed := finishOriginalAIRosterScan(t, m, candidate)
	path := filepath.Join(candidate.Root, "ai.db")
	require.NoError(t, os.WriteFile(path, old, 0600))
	state, err := m.scanAIRepositoryRoot(ctx, candidate, 500)
	require.Error(t, err)
	require.Equal(t, AIRootInventoryState{}, state)
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Len(t, roster.Roots, 1)
	require.Equal(t, sealed.HighRevision, roster.Roots[0].HighRevision)
	require.Equal(t, sealed.Seal, roster.Roots[0].Seal)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, old, after)
}

func TestAIRootRosterRejectsSameRevisionChangedOriginalValues(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	path := filepath.Join(candidate.Root, "ai.db")
	db, err := bolt.Open(path, 0600, nil)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("notifications")).Put([]byte("original-evidence"), []byte("roster-row-sentinel-original"))
	}))
	require.NoError(t, db.Close())
	sealed := finishOriginalAIRosterScan(t, m, candidate)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(raw, []byte("roster-row-sentinel-original")))
	changed := bytes.Replace(raw, []byte("roster-row-sentinel-original"), []byte("roster-row-sentinel-replaced"), 1)
	require.Equal(t, len(raw), len(changed))
	require.NoError(t, os.WriteFile(path, changed, 0600))
	_, err = m.scanAIRepositoryRoot(ctx, candidate, 500)
	require.Error(t, err, "same revision/header cannot hide changed original logical contents")
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Equal(t, sealed.Seal, roster.Roots[0].Seal)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, changed, after)
}

func TestAIRootRosterMissingOriginalNeverInitializesReplacement(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	sealed := finishOriginalAIRosterScan(t, m, candidate)
	require.NoError(t, os.Rename(candidate.Root, candidate.Root+".original"))
	_, err := m.scanAIRepositoryRoot(ctx, candidate, 1)
	require.Error(t, err)
	_, err = os.Stat(candidate.Root)
	require.True(t, os.IsNotExist(err))
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Len(t, roster.Roots, 1)
	require.Equal(t, sealed.FileIdentity, roster.Roots[0].FileIdentity)
}

func TestAIRootRosterBindsProtectedSourceToOriginalSealedLegacyObservation(t *testing.T) {
	ctx := context.Background()
	m, candidate, task, now := originalAIRosterFixture(t)
	legacy := finishOriginalAIRosterScan(t, m, candidate)
	loaded, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: loaded.Profiles[0].ID, IdentityHash: loaded.Profiles[0].IdentityHash}}}
	r, err := ai.OpenProtectedRepository(ctx, candidate.Root, scope, m.domain, ai.RepositoryOptions{ExpectedBootstrap: &legacy.Seal.Snapshot})
	require.NoError(t, err)
	identity, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	protected := finishOriginalAIRosterScan(t, m, candidate)
	require.Equal(t, legacy.FileIdentity, protected.FileIdentity)
	require.Equal(t, identity.Source, protected.Source)
	require.Greater(t, protected.HighRevision, legacy.HighRevision)
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Len(t, roster.Roots, 1)
	r, err = ai.OpenProtectedRepository(ctx, candidate.Root, scope, m.domain, ai.RepositoryOptions{ExpectedSource: identity.Source})
	require.NoError(t, err)
	defer r.Close()
	got, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, got)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "not-rebound-new-probe-budget", "diagnose", limits, now)
	require.ErrorIs(t, err, ai.ErrBudget)
}
