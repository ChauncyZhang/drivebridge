package manager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

type rosterReadMutationContext struct {
	context.Context
	calls, at int
	mutate    func()
}

func TestAIRootRosterRetainsConcurrentConfigsWithoutLosingOriginalMember(t *testing.T) {
	ctx := context.Background()
	first, a, _, _ := originalAIRosterFixture(t)
	second, b, _, _ := originalAIRosterFixture(t)
	second.domain = first.domain
	second.startLease = first.startLease
	errorsOut := make(chan error, 2)
	for _, item := range []struct {
		m *Manager
		c AIRootCandidate
	}{{first, a}, {second, b}} {
		go func(item struct {
			m *Manager
			c AIRootCandidate
		}) {
			for i := 0; i < 10; i++ {
				_, err := item.m.scanAIRepositoryRoot(ctx, item.c, 500)
				if errors.Is(err, ErrInstanceChanged) {
					continue
				}
				errorsOut <- err
				return
			}
			errorsOut <- ErrInstanceChanged
		}(item)
	}
	require.NoError(t, <-errorsOut)
	require.NoError(t, <-errorsOut)
	roster, err := first.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Len(t, roster.Roots, 2)
	found := map[string]bool{}
	for _, root := range roster.Roots {
		found[root.Root] = true
		require.NotNil(t, root.Seal)
	}
	require.True(t, found[a.Root])
	require.True(t, found[b.Root])
}

func TestAIRootRosterPhysicalAliasNeverCreatesAnotherLogicalSource(t *testing.T) {
	ctx := context.Background()
	m, original, _, _ := originalAIRosterFixture(t)
	sealed := finishOriginalAIRosterScan(t, m, original)
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "physical-alias")
		return nil
	}))
	alias, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(alias, 0700))
	require.NoError(t, os.Link(filepath.Join(original.Root, "ai.db"), filepath.Join(alias, "ai.db")))
	_, err = m.scanAIRepositoryRoot(ctx, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: alias}, 500)
	require.ErrorIs(t, err, ErrAIRootRosterIntegrity)
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Len(t, roster.Roots, 2)
	for _, root := range roster.Roots {
		require.Equal(t, sealed.FileIdentity, root.FileIdentity)
		if root.Root == alias {
			require.Equal(t, "waiting_alias", root.State)
			require.Equal(t, aiRosterRootKey(original.ConfigFile, original.Root), root.AliasOf)
			require.Nil(t, root.Seal)
		}
	}
	canonical, err := m.scanAIRepositoryRoot(ctx, original, 500)
	require.NoError(t, err, "a known alias cannot turn its original canonical source into a reverse alias")
	require.Empty(t, canonical.AliasOf)
	require.NotNil(t, canonical.Seal)
}

func TestAIRootRosterRejectsRehashedSuccessorDroppingOriginalSeal(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, candidate)
	j, err := m.loadAIRootJournal(ctx)
	require.NoError(t, err)
	var record aiRosterRecord
	require.NoError(t, json.Unmarshal(j.Records[j.Roster.Head], &record))
	record.Previous = j.Roster.Head
	record.Revision++
	record.Roots[0].Seal = nil
	record.Roots[0].State = "scanning"
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(m.aiRosterPaths()[0], "records", historyRootDigest(raw)+".json"), raw, 0600))
	_, err = m.readAIRootRoster(ctx)
	require.ErrorIs(t, err, ErrAIRootRosterIntegrity, "a rehashed successor cannot retire old sealed evidence")
}

func TestAIRootRosterWaitsForAccountBeforeCreatingGlobalLocalLock(t *testing.T) {
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	cfg, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: cfg.Profiles[0].ID, IdentityHash: cfg.Profiles[0].IdentityHash}}}
	r, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, r.Close())
	release, err := platform.AcquireHistoryProtectionAt(ctx, m.domain, cfg.Profiles[0].IdentityHash, false)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = m.scanAIRepositoryRoot(limited, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, 500)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = os.Stat(filepath.Join(m.domain, "ai-root-roster", "publication.lock"))
	require.True(t, os.IsNotExist(err), "waiting account admission cannot hold or create the later global local lock")
}

func (c *rosterReadMutationContext) Err() error {
	c.calls++
	if c.at > 0 && c.calls == c.at {
		c.mutate()
	}
	return c.Context.Err()
}

func TestAIRootRosterRejectsNewPreparedRecordDuringRead(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, candidate)
	count := &rosterReadMutationContext{Context: ctx}
	j, err := m.loadAIRootJournal(count)
	require.NoError(t, err)
	require.Greater(t, count.calls, 2)
	var record aiRosterRecord
	require.NoError(t, json.Unmarshal(j.Records[j.Roster.Head], &record))
	record.Previous = j.Roster.Head
	record.Revision++
	record.Roots[0].LastError = "concurrent-prepared-source-observation"
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	mutated := false
	call := &rosterReadMutationContext{Context: ctx, at: count.calls - 1, mutate: func() {
		require.NoError(t, os.WriteFile(filepath.Join(m.aiRosterPaths()[0], "records", historyRootDigest(raw)+".json"), raw, 0600))
		mutated = true
	}}
	_, err = m.readAIRootRoster(call)
	require.True(t, mutated)
	require.ErrorIs(t, err, ErrInstanceChanged, "matching old heads do not justify omitting a newly durable prepared source record")
}

func TestAIRootRosterRecoversLostCopyWithoutChangingOriginal(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	sealed := finishOriginalAIRosterScan(t, m, candidate)
	before, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(m.aiRosterPaths()[0]))
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Equal(t, sealed.Seal, roster.Roots[0].Seal)
	_, err = m.scanAIRepositoryRoot(ctx, candidate, 500)
	require.NoError(t, err)
	for _, base := range m.aiRosterPaths() {
		_, err := os.Stat(filepath.Join(base, "head.json"))
		require.NoError(t, err)
	}
	after, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAIRootRosterRecoversOnlyMissingOriginalReceipt(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, candidate)
	path := aiRosterReceipt(candidate.Root)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	_, err = m.scanAIRepositoryRoot(ctx, candidate, 500)
	require.NoError(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after, "only original proven missing receipt may be restored")
	require.NoError(t, os.WriteFile(path, []byte(`{"foreign":"owner"}`), 0600))
	_, err = m.scanAIRepositoryRoot(ctx, candidate, 500)
	require.Error(t, err)
	after, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte(`{"foreign":"owner"}`), after)
}

func TestAIRootRosterNeverChoosesShorterOrDamagedEvidence(t *testing.T) {
	for _, damage := range []string{"both_journals", "owners_and_journals", "missing_page", "corrupt_record", "fork", "changed_owner"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			m, candidate, _, _ := originalAIRosterFixture(t)
			sealed := finishOriginalAIRosterScan(t, m, candidate)
			before, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
			require.NoError(t, err)
			j, err := m.loadAIRootJournal(ctx)
			require.NoError(t, err)
			switch damage {
			case "both_journals", "owners_and_journals":
				for _, base := range m.aiRosterPaths() {
					require.NoError(t, os.RemoveAll(base))
				}
				if damage == "owners_and_journals" {
					require.NoError(t, os.RemoveAll(m.aiRosterOwners()))
				}
			case "missing_page":
				for _, base := range m.aiRosterPaths() {
					require.NoError(t, os.Remove(filepath.Join(base, "pages", sealed.Scan.PageHead+".json")))
				}
			case "corrupt_record":
				require.NoError(t, os.WriteFile(filepath.Join(m.aiRosterPaths()[0], "records", j.Roster.Head+".json"), []byte(`{"damaged":true}`), 0600))
			case "fork":
				var record aiRosterRecord
				require.NoError(t, json.Unmarshal(j.Records[j.Roster.Head], &record))
				record.Roots[0].LastError = "forged-fork"
				raw, err := json.Marshal(record)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(m.aiRosterPaths()[0], "records", historyRootDigest(raw)+".json"), raw, 0600))
			case "changed_owner":
				key := aiRosterRootKey(candidate.ConfigFile, candidate.Root)
				owner := j.Owners[key]
				owner.Instance = "foreign"
				raw, err := json.Marshal(owner)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(m.aiRosterOwners(), key+".owner.json"), raw, 0600))
			}
			_, err = m.readAIRootRoster(ctx)
			require.Error(t, err)
			_, err = m.scanAIRepositoryRoot(ctx, candidate, 500)
			require.Error(t, err)
			after, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestAIRootRosterRetainsMissingHistoricalConfigAndRoot(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, candidate)
	caller, _, _, _ := fixture(t, nil)
	caller.domain = m.domain
	require.NoError(t, os.Remove(candidate.ConfigFile))
	require.NoError(t, os.Rename(candidate.Root, candidate.Root+".unavailable"))
	discovery, err := caller.knownAIRootCandidates(ctx)
	require.NoError(t, err)
	found := false
	for _, root := range discovery.Roots {
		if root.Root == candidate.Root {
			found = true
			require.Equal(t, "missing", root.State)
			require.Equal(t, candidate.ConfigFile, root.ConfigFile)
		}
	}
	require.True(t, found, "retired/missing current config must not erase original source membership")
}

func TestAIRootRosterRejectsProtectedSourceWithoutOriginalHandoff(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	sealed := finishOriginalAIRosterScan(t, m, candidate)
	loaded, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: loaded.Profiles[0].ID, IdentityHash: loaded.Profiles[0].IdentityHash}}}
	r, err := ai.OpenProtectedRepository(ctx, candidate.Root, scope, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, r.Close())
	_, err = m.scanAIRepositoryRoot(ctx, candidate, 500)
	require.Error(t, err)
	roster, err := m.readAIRootRoster(ctx)
	require.NoError(t, err)
	require.Empty(t, roster.Roots[0].Source)
	require.Equal(t, sealed.Seal, roster.Roots[0].Seal)
}

func TestAIRootRosterIndependentMarkerPreventsFreshCatalogueAfterLoss(t *testing.T) {
	ctx := context.Background()
	m, candidate, _, _ := originalAIRosterFixture(t)
	finishOriginalAIRosterScan(t, m, candidate)
	for _, base := range m.aiRosterPaths() {
		require.NoError(t, os.RemoveAll(base))
	}
	require.NoError(t, os.RemoveAll(m.aiRosterOwners()))
	// A new config has neither old owner receipt nor old worker provenance;
	// the independent installation marker must itself prohibit fresh creation.
	newManager, _, _, _ := fixture(t, nil)
	newManager.domain = m.domain
	newManager.startLease = m.startLease
	root, err := newManager.aiRoot(ctx)
	require.NoError(t, err)
	r, err := ai.OpenRepository(root)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	_, err = newManager.scanAIRepositoryRoot(ctx, AIRootCandidate{ConfigFile: newManager.ConfigFile(), Root: root}, 1)
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(m.aiRosterPaths()[0], "head.json"))
	require.True(t, os.IsNotExist(err))
}
