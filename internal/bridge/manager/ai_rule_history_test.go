package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestConfirmedRuleReadbackKeepsOriginalInputThroughCacheAndRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "original-rule-retry.md", Kind: model.KindFile, Token: "original-rule-retry-token"})
	require.NoError(t, err)
	const input = "raw original format before the previously confirmed rule"
	local, err := s.PutBlob(ctx, strings.NewReader(input))
	require.NoError(t, err)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	const remote = "verified output after the learned rule"
	sum := sha256.Sum256([]byte(remote))
	now := time.Now().UTC()
	snapshot, err := s.SaveFileSnapshot(ctx, entry.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
		ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now}, strings.NewReader(remote))
	require.NoError(t, err)
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID,
		EntryID: entry.ID, JobID: model.JobID(uuid.NewString())}
	proof := model.AIRuleResolution{Candidate: model.AIRuleRetryCandidate{MountID: target.MountID, EntryID: target.EntryID,
		JobID: target.JobID, Generation: entry.Generation, IdentityDigest: owner.Scope.IdentityHash, Local: local, To: codec.Ref()}, FinalSnapshot: snapshot.ID}
	var fenced atomic.Bool
	var observed atomic.Int32
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), ready: true, services: &workerServices{store: s,
		ruleResolutionsAI: func(context.Context) ([]model.AIRuleResolution, error) {
			observed.Add(1)
			independent, stop := context.WithTimeout(context.Background(), 90*time.Millisecond)
			defer stop()
			_, release, err := platform.AdmitHistoryProtection(independent, m.domain, owner.Scope.IdentityHash, false)
			if err == nil {
				release()
			}
			fenced.Store(errors.Is(err, context.DeadlineExceeded))
			wrong := proof
			wrong.Candidate.IdentityDigest = "different-account"
			return []model.AIRuleResolution{proof, wrong}, nil
		}}}
	stopWorker, err := m.serveWorker(w)
	require.NoError(t, err)
	defer func() {
		if stopWorker != nil {
			stopWorker()
		}
	}()
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer repo.Close()
	task, err := repo.Enqueue(ctx, target, "unsupported_content", "original-rule-input")
	require.NoError(t, err)
	require.NoError(t, m.pollAIFailures(ctx, repo))
	require.EqualValues(t, 1, observed.Load())
	require.True(t, fenced.Load(), "the original Worker read and AI publication must exclude cache cleanup")
	current, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, &proof, current.RuleResolution)
	require.Equal(t, task.CycleID, current.CycleID)
	require.NoError(t, repo.Close())
	stopWorker()
	stopWorker = nil
	require.NoError(t, s.Close())
	localPath := filepath.Join(owner.Root, "blobs", string(local))
	old := now.Add(-2 * store.PreparedBlobGrace)
	require.NoError(t, os.Chtimes(localPath, old, old))
	_, err = m.CleanCache(ctx, target.MountID)
	require.NoError(t, err)
	data, err := os.ReadFile(localPath)
	require.NoError(t, err)
	require.Equal(t, input, string(data))
	require.NoError(t, m.DeleteMount(ctx, target.MountID))
	require.NoDirExists(t, owner.Root)
	archive, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	page, err := archive.List(ctx, history.Query{MountID: target.MountID, EntryID: entry.ID})
	require.NoError(t, err)
	var originalVersion string
	for _, v := range page.Versions {
		if v.Event.Bodies["local"] == local {
			originalVersion = v.ID
			break
		}
	}
	require.NotEmpty(t, originalVersion)
	data, err = archive.Read(ctx, originalVersion, "local")
	require.NoError(t, err)
	require.Equal(t, input, string(data))
}

func TestMountRemovalSealsConfirmedRuleBeforeAIReadsIt(t *testing.T) {
	for _, mode := range []string{"completed", "unconfirmed", "interrupted_after_seal", "original_task", "original_canceled", "original_bound", "original_retained", "original_interrupted", "original_generation_changed"} {
		t.Run(mode, func(t *testing.T) { testRuleRetirementBeforeReadback(t, mode) })
	}
}

func testRuleRetirementBeforeReadback(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "original-confirmed-retry.md", Kind: model.KindDocx, Token: "confirmed-rule-token"})
	require.NoError(t, err)
	const original = "original <mark>100</mark>\n"
	_, job, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(original))
	require.NoError(t, err)
	old, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, bytes.NewReader(old.Artifact()))
	require.NoError(t, err)
	require.NoError(t, s.PinAIBundle(ctx, "fixture-original-codec", old.Ref()))
	require.NoError(t, s.BindAIJobBundle(ctx, job.ID, old.Ref()))
	_, _, err = s.Prepare(ctx, job.ID)
	require.NoError(t, err)
	require.NoError(t, s.PauseJob(ctx, job.ID, model.StatusBlocked, "unsupported_content"))
	var aiRoot string
	var task ai.Task
	var budgetBefore ai.BudgetUsage
	now := time.Now().UTC()
	dailyLimit := config.DefaultAISettings().Budgets.DailyCalls
	if strings.HasPrefix(mode, "original_") {
		root, err := m.aiRoot(ctx)
		require.NoError(t, err)
		require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
		require.NoError(t, m.activateNativeChargeRoots(ctx))
		aiRoot = root
		repo := offlineCoordinatedChargeRepository(t, m, root)
		defer repo.Close()
		scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, IdentityHash: owner.Scope.IdentityHash}
		failures, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: scope.MountID})
		require.NoError(t, err)
		require.Len(t, failures.Items, 1)
		_, err = repo.AcceptFailurePage(ctx, scope, failures, 0)
		require.NoError(t, err)
		tasks, err := repo.Tasks(ctx)
		require.NoError(t, err)
		require.Len(t, tasks, 1)
		task = tasks[0]
		require.NotEmpty(t, task.OwnerKey)
		require.Equal(t, "waiting_slot", task.State)
		if mode == "original_canceled" {
			task, err = repo.Cancel(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, "canceled", task.State)
		}
		if mode == "original_bound" {
			require.NoError(t, s.Close())
			task, err = m.bindAIHistoricalTarget(ctx, repo, task.ID, task.Revision, owner)
			require.NoError(t, err)
			require.NotEmpty(t, task.TargetBinding)
			s, err = m.openHistoryStore(ctx, owner, store.Options{}, false)
			require.NoError(t, err)
			defer s.Close()
		}
		if mode == "original_generation_changed" {
			task.OriginalFailure.Generation++
			task, err = repo.SaveTask(ctx, task)
			require.NoError(t, err)
		}
		budgetBefore, err = repo.BudgetUsage(ctx, dailyLimit, now)
		require.NoError(t, err)
		require.NoError(t, repo.Close())
	}
	modified := old.Bundle()
	modified.ID = ""
	rule := model.AILearnedRule{ID: "verified-retry-rule", Version: 1, Kind: "format", MountID: owner.Scope.MountID,
		NodeKind: "docx", Context: "paragraph", Source: "<mark>", Opcode: "unwrap_supported_inline_preserve_text"}
	modified.Learned = append(modified.Learned, rule)
	learned, err := markdown.NewCodec(modified)
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, bytes.NewReader(learned.Artifact()))
	require.NoError(t, err)
	require.NoError(t, s.PublishAIRules(ctx, model.AIBundleRef{}, []model.AIRuleRecord{{Rule: rule, Bundle: learned.Ref()}}))
	candidates, err := s.AIRuleRetryCandidates(ctx, 1)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.NoError(t, s.AcceptAIRuleRetry(ctx, candidates[0], []string{"inline marker removed"}))
	if mode == "unconfirmed" {
		require.NoError(t, s.Close())
		require.ErrorIs(t, m.DeleteMount(ctx, owner.Scope.MountID), ErrMountUnsynced)
		require.DirExists(t, owner.Root)
		return
	}
	_, _, err = s.Prepare(ctx, job.ID)
	require.NoError(t, err)
	remote, err := s.PutBlob(ctx, strings.NewReader("original 100\n"))
	require.NoError(t, err)
	publish, err := s.Confirm(ctx, job.ID, model.Snapshot{Token: entry.Token, Revision: "confirmed-rule-revision", Markdown: remote})
	require.NoError(t, err)
	_, err = s.CommitPublication(ctx, publish)
	require.NoError(t, err)
	verified, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Len(t, verified, 1)
	require.NoError(t, s.Close())
	if mode == "interrupted_after_seal" || mode == "original_interrupted" {
		spec, err := m.spec(ctx, owner.Scope.MountID)
		require.NoError(t, err)
		projection, err := m.prepareRemovalAIProjection(ctx, owner, []ownership{owner})
		require.NoError(t, err)
		require.NoError(t, m.auditRemoval(ctx, owner, projection))
		record := removalRecord{Schema: 1, Mount: spec.Mount.ID, Owners: []ownership{owner}, Cache: spec.Paths.Cache, Mountpoint: spec.Mount.Mountpoint}
		require.NoError(t, atomicJSON(m.removalPath(record.Mount), record))
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Mounts = nil
			return nil
		}))
		require.NoError(t, m.retireRemovedHistoryRoot(ctx, owner))
		if mode == "original_interrupted" {
			repo := offlineCoordinatedChargeRepository(t, m, aiRoot)
			defer repo.Close()
			require.FileExists(t, filepath.Join(owner.Root, "store.db"))
			ids, err := m.reconcileRetiredRuleReadback(ctx, repo)
			require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
			require.Empty(t, ids)
			stillPending, err := repo.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, stillPending)
			require.NoError(t, repo.Close())
		}
	}

	require.NoError(t, m.DeleteMount(ctx, owner.Scope.MountID))
	require.NoDirExists(t, owner.Root)
	root, err := m.historyRemovalRoot(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, "retired", root.State)
	require.Equal(t, verified, root.Retirement.AI.Rules, "the original proof must survive before any AI task has read it")
	r, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	page, err := r.List(ctx, history.Query{EntryID: entry.ID})
	require.NoError(t, err)
	for id, body := range map[string][]byte{old.Ref().ID: old.Artifact(), learned.Ref().ID: learned.Artifact()} {
		var version string
		for _, item := range page.Versions {
			if string(item.Event.Bodies[model.HistoryArtifactBundle]) == id {
				version = item.ID
				break
			}
		}
		require.NotEmpty(t, version)
		require.Contains(t, root.Retirement.Protection.Versions, version)
		readback, err := r.Read(ctx, version, model.HistoryArtifactBundle)
		require.NoError(t, err)
		require.Equal(t, body, readback)
	}
	if aiRoot == "" {
		return
	}
	if mode == "original_retained" {
		parent, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		newState := filepath.Join(parent, "moved-state")
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.StateDir = newState
			return nil
		}))
		current, err := m.aiRoot(ctx)
		require.NoError(t, err)
		require.NotEqual(t, current, aiRoot)
		var cursor string
		require.NoError(t, m.reconcileRetainedHistoricalAI(ctx, current, &cursor))
	}
	repo := offlineCoordinatedChargeRepository(t, m, aiRoot)
	defer repo.Close()
	if mode != "original_retained" {
		require.NoError(t, m.pollAIFailures(ctx, repo))
	}
	finished, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	budgetAfter, err := repo.BudgetUsage(ctx, dailyLimit, now)
	require.NoError(t, err)
	require.Equal(t, budgetBefore, budgetAfter)
	if mode == "original_canceled" || mode == "original_generation_changed" {
		require.Equal(t, task, finished)
		return
	}
	require.Equal(t, "resolved_by_rule", finished.State)
	require.Equal(t, &verified[0], finished.RuleResolution)
	require.Equal(t, task.State, finished.RuleResolvedFrom)
	require.Equal(t, task.CycleID, finished.CycleID)
	require.Equal(t, task.Failures, finished.Failures)
	require.Equal(t, task.TargetBinding, finished.TargetBinding)
	require.Equal(t, task.EvidenceArchive, finished.EvidenceArchive)
	if task.Wait != nil {
		require.Nil(t, finished.Wait)
		require.Len(t, finished.WaitHistory, len(task.WaitHistory)+1)
		require.False(t, finished.WaitHistory[len(task.WaitHistory)].ResumedAt.IsZero())
	}
	require.NoError(t, m.pollAIFailures(ctx, repo))
	again, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, finished, again)
}
