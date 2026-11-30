package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

// Paired controls verify scenario boundaries that are shared across fixtures
// and do not add cases to the frozen 160-case scoring denominator.
func runAutonomyScenarioPairedControls(t *testing.T) {
	t.Run("S02_conflicting_sentence", verifyAutonomySentenceGuard)
	t.Run("S07_original_base", verifyAutonomyBaseControl)
	t.Run("S12_list_structure", verifyAutonomyListGuard)
	t.Run("S16_roundtrip", verifyAutonomyRoundtripControl)
	t.Run("S25_create_identity", verifyAutonomyCreateControl)
	t.Run("S33_context_budget", verifyAutonomyContextControl)
	t.Run("S41_recovery_recipe", verifyAutonomyRecoveryRecipeControl)
	t.Run("S44_compensate_preserving_edits", verifyAutonomyUndoControl)
}

func verifyAutonomySentenceGuard(t *testing.T) {
	const before = "Rollout is scheduled.\n\nStable release notes.\n"
	const local = "Rollout is approved.\n\nStable release notes.\n"
	const remote = "Rollout is not approved until review.\n\nStable release notes.\n"
	const unsafe = "Rollout is approved, with a review afterward.\n\nStable release notes.\n"
	executeAutonomyMergeFixture(t, autonomyMergeFixture{ID: "conflicting-approval", Kind: "file",
		Base: before, Local: local, Remote: remote, Proposal: unsafe, Expected: remote, Guard: "reject"})
}

func verifyAutonomyListGuard(t *testing.T) {
	const before = "Deployment checklist\n\nOld content.\n"
	const local = "Deployment checklist\n\n1. <mark>Review change</mark>\n2. Apply change\n"
	const unsafe = "Deployment checklist\n\n1. Apply change\n2. Review change\n"
	verifyAutonomyFormatFixture(t, autonomyFormatFixture{ID: "ordered-list-changed", Kind: "file",
		Base: before, Local: local, Remote: before, Proposal: unsafe, Expected: before,
		Rejection: "format_content_or_structure_not_preserved"})
}

func verifyAutonomyUndoControl(t *testing.T) {
	const before = "alpha one\n\nsection two\n\nsection three\n"
	const original = "alpha <mark>one</mark>\n\nsection two\n\nsection three\n"
	const originalRemote = "alpha one\n\nremote before repair\n\nsection three\n"
	const newerRemote = "alpha one\n\nremote before repair\n\nlatest cloud change\n"
	const newerLocal = originalRemote + "\nlatest local edit\n"
	const final = "alpha <mark>one</mark>\n\nremote before repair\n\nlatest cloud change\n\nlatest local edit\n"
	f := newEvaluationFixture(t, ai.EvaluationCase{Kind: "convert", Expected: originalRemote, Capture: model.AICapture{
		Kind: model.KindFile, Sources: []model.AISource{
			{Ref: "base", Body: []byte(before)}, {Ref: "local", Body: []byte(original)}, {Ref: "remote", Body: []byte(originalRemote)},
		},
	}})
	h := f.h
	applied := acceptConcurrencyRequest(t, h, prepareConcurrencyApply(t, h, f.capture, before))
	completeConcurrencyRequest(t, h, applied, originalRemote, h.fileToken)
	h.save(f.name, newerLocal)
	h.cloud.setFile(h.fileToken, []byte(newerRemote))
	capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{MountID: h.scope.MountID, EntryID: applied.EntryID})
	require.NoError(t, err)
	undo := model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: applied.RequestID, Expected: capture.Expected}
	_, beforeWrites := observeConcurrencyProvider(t, h, h.fileToken)
	reversal, err := h.engine.UndoAIPlan(h.ctx, undo)
	require.NoError(t, err)
	completeConcurrencyRequest(t, h, reversal, final, h.fileToken)
	repeat, err := h.engine.UndoAIPlan(h.ctx, undo)
	require.NoError(t, err)
	require.Equal(t, reversal, repeat)
	_, afterWrites := observeConcurrencyProvider(t, h, h.fileToken)
	require.Equal(t, beforeWrites+1, afterWrites)
}

func verifyAutonomyCreateControl(t *testing.T) {
	for _, mode := range []string{"one_original_candidate", "ambiguous_candidates"} {
		t.Run(mode, func(t *testing.T) {
			h, _ := newAutonomyAIHarness(t)
			root, err := h.vfs.Root()
			require.NoError(t, err)
			const finalName = "controlled-original-folder"
			_, err = root.Mkdir(finalName)
			require.NoError(t, err)
			actions, err := h.store.NamespaceActions(h.ctx)
			require.NoError(t, err)
			require.Len(t, actions, 1)
			op := actions[0]
			h.cloud.mu.Lock()
			h.cloud.folderCreateLoseAndOffline = true
			h.cloud.mu.Unlock()
			require.Error(t, h.engine.SyncNow(h.ctx))
			original, err := h.store.NamespaceJournal(h.ctx, op.ID)
			require.NoError(t, err)
			require.Equal(t, "create_folder", original.Step)
			require.True(t, original.ActionPending && original.Dispatched)
			require.False(t, original.Completed["create_folder"])
			h.restart()
			h.cloud.mu.Lock()
			h.cloud.offline = false
			var actualToken string
			for token, item := range h.cloud.resources {
				if item.name == original.TemporaryName && item.kind == model.KindFolder {
					actualToken = token
				}
			}
			if mode == "ambiguous_candidates" {
				h.cloud.resources["same-name-unrelated-object"] = h.cloud.resources[actualToken]
			}
			h.cloud.mu.Unlock()
			require.NotEmpty(t, actualToken)
			err = h.engine.SyncNow(h.ctx)
			journal, loadErr := h.store.NamespaceJournal(h.ctx, op.ID)
			require.NoError(t, loadErr)
			bound, loadErr := h.store.Entry(h.ctx, op.ResultID)
			require.NoError(t, loadErr)
			h.cloud.mu.Lock()
			actual, writes, renames := h.cloud.resources[actualToken], h.cloud.creates, h.cloud.folderRenames
			h.cloud.mu.Unlock()
			require.Equal(t, 1, writes, "neither observation can repeat the original create")
			if mode == "ambiguous_candidates" {
				require.ErrorIs(t, err, model.ErrUnknownResult)
				require.True(t, journal.ActionPending)
				require.Empty(t, bound.Token)
				require.Equal(t, original.TemporaryName, actual.name)
				require.Zero(t, renames)
				return
			}
			require.NoError(t, err)
			require.False(t, journal.ActionPending)
			require.True(t, journal.Completed["create_folder"] && journal.Completed["rename"])
			require.Equal(t, actualToken, bound.Token)
			require.Equal(t, finalName, actual.name)
			require.Equal(t, 1, renames, "only the prior unexecuted step may continue")
		})
	}
}

func verifyAutonomyContextControl(t *testing.T) {
	shared := make([]string, 70)
	for i := range shared {
		shared[i] = fmt.Sprintf("Identical retained segment %d with enough surrounding prose and a fixed branch ledger.\n\n", i)
	}
	start, end := strings.Join(shared[:35], ""), strings.Join(shared[35:], "")
	full := start + "Verified local decision\n\n" + end
	inputs := map[string][]byte{"base": []byte(start + "Earlier decision\n\n" + end),
		"local": []byte(full), "remote": []byte(start + "Independent verified decision\n\n" + end)}
	covered, mapping, err := ai.BuildContext(model.AIExpected{}, inputs, nil, 4096)
	require.NoError(t, err)
	for _, src := range covered.Sources {
		require.False(t, src.Complete)
		got, err := mapping.Restore(src.Ref, src.Body)
		require.NoError(t, err)
		require.Equal(t, inputs[src.Ref], got)
	}
	require.Contains(t, string(mapping["local"].Masked), "Verified local decision")
	oversize := start + strings.Repeat("Unique changed local content ", 2000) + end
	inputs["local"] = []byte(oversize)
	_, untrusted, err := ai.BuildContext(model.AIExpected{}, inputs, nil, 4096)
	require.ErrorIs(t, err, ai.ErrContextLimit)
	require.Nil(t, untrusted)
}

func verifyAutonomyBaseControl(t *testing.T) {
	const remote, local = "Original remote body\n", "New independent local body\n"
	for _, mode := range []string{"exact_base", "missing_base"} {
		t.Run(mode, func(t *testing.T) {
			sources := []model.AISource{{Ref: "local", Body: []byte(local)}, {Ref: "remote", Body: []byte(remote)}}
			if mode == "exact_base" {
				sources = append(sources, model.AISource{Ref: "base", Body: []byte(remote)})
			}
			f := newEvaluationFixture(t, ai.EvaluationCase{Kind: "merge", Capture: model.AICapture{Kind: model.KindFile, Sources: sources}})
			h := f.h
			before, writes := observeConcurrencyProvider(t, h, h.fileToken)
			err := h.engine.SyncEntry(h.ctx, f.entry.ID)
			after, count := observeConcurrencyProvider(t, h, h.fileToken)
			if mode == "missing_base" {
				require.ErrorIs(t, err, model.ErrVersionChanged)
				conflicts, err := h.store.Conflicts(h.ctx)
				require.NoError(t, err)
				require.Len(t, conflicts, 1)
				require.Equal(t, "missing_base", conflicts[0].Reason)
				require.Equal(t, local, h.blob(conflicts[0].Local))
				require.Equal(t, before, after)
				require.Equal(t, writes, count)
				return
			}
			require.NoError(t, err)
			require.Equal(t, local, after)
			require.Equal(t, writes+1, count)
			current, err := h.store.Entry(h.ctx, f.entry.ID)
			require.NoError(t, err)
			require.Equal(t, model.StatusSynced, current.Status)
			snapshot, err := h.store.Snapshot(h.ctx, current.RemoteCheckpoint)
			require.NoError(t, err)
			require.Equal(t, local, h.blob(snapshot.ContentBlob()))
		})
	}
}

func verifyAutonomyRoundtripControl(t *testing.T) {
	const base, draft, want = "Prior saved text\n", "New <mark>retained content</mark>\n", "New retained content\n"
	for _, mode := range []string{"matching_provider_bytes", "mismatched_provider_bytes"} {
		t.Run(mode, func(t *testing.T) {
			f := newEvaluationFixture(t, ai.EvaluationCase{Kind: "convert", Expected: want, Capture: model.AICapture{
				Kind: model.KindFile, Sources: []model.AISource{
					{Ref: "base", Body: []byte(base)}, {Ref: "local", Body: []byte(draft)}, {Ref: "remote", Body: []byte(base)},
				},
			}})
			h := f.h
			req := prepareConcurrencyApply(t, h, f.capture, want)
			receipt := acceptConcurrencyRequest(t, h, req)
			_, writes := observeConcurrencyProvider(t, h, h.fileToken)
			if mode == "matching_provider_bytes" {
				completeConcurrencyRequest(t, h, receipt, want, h.fileToken)
				return
			}
			const changed = "Different body returned after successful upload\n"
			h.cloud.mu.Lock()
			h.cloud.uploadReadbackOverride = []byte(changed)
			h.cloud.mu.Unlock()
			require.ErrorIs(t, h.engine.SyncEntry(h.ctx, receipt.EntryID), model.ErrUnknownResult)
			_, err := h.engine.CompletedAIRepair(h.ctx, req.RequestID)
			require.ErrorIs(t, err, model.ErrUnknownResult)
			require.ErrorIs(t, h.engine.SyncEntry(h.ctx, receipt.EntryID), model.ErrUnknownResult)
			got, count := observeConcurrencyProvider(t, h, h.fileToken)
			require.Equal(t, changed, got)
			require.Equal(t, writes+1, count)
			journal, err := h.store.Journal(h.ctx, receipt.JobID)
			require.NoError(t, err)
			require.Empty(t, journal.ConfirmedSnapshot)
			require.Equal(t, model.StatusAwaitingVerification, journal.Job.State)
			rules, err := h.store.AIRules(h.ctx)
			require.NoError(t, err)
			require.Empty(t, rules)
		})
	}
}

func verifyAutonomyRecoveryRecipeControl(t *testing.T) {
	for _, mode := range []string{"verified_recipe_reuse", "quarantined_recipe_rejected"} {
		t.Run(mode, func(t *testing.T) {
			h, s := newAutonomyAIHarness(t)
			_ = h.read("data.bin")
			var entry model.Entry
			addFailure := func(body string) model.AITarget {
				t.Helper()
				entry = h.save("data.bin", body)
				pending, err := h.store.Pending(h.ctx)
				require.NoError(t, err)
				for _, job := range pending {
					if job.EntryID == entry.ID && job.Generation == entry.Generation {
						failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "protocol_error", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
						require.NoError(t, h.store.RecordJobOnlineFailure(h.ctx, job.ID, failure))
						return model.AITarget{MountID: h.scope.MountID, EntryID: entry.ID, JobID: job.ID, DiagnosticCycle: uuid.NewString()}
					}
				}
				t.Fatal("missing original saved job")
				return model.AITarget{}
			}
			t1 := addFailure("Initial queued binary body retained")
			capture, err := h.engine.CaptureAI(h.ctx, t1)
			require.NoError(t, err)
			request := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause,
				Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}}}
			request.ActionHash = ai.RecoveryHash(request)
			result, err := h.engine.ExecuteAIRecovery(h.ctx, request)
			require.NoError(t, err)
			require.Equal(t, "completed", result.Outcome)
			proof, err := h.engine.AIRecoveryReceipt(h.ctx, request.ActionID)
			require.NoError(t, err)
			require.True(t, ai.RecoveryReceiptMatches(request, proof))
			rules, err := h.engine.LearnAIResult(h.ctx, model.AILearningEvidence{Kind: "recovery", Recovery: &proof})
			require.NoError(t, err)
			require.Len(t, rules, 1)
			require.NoError(t, h.engine.SyncEntry(h.ctx, t1.EntryID))
			t2 := addFailure("Independent later binary input")
			second, err := h.engine.CaptureAI(h.ctx, t2)
			require.NoError(t, err)
			require.Equal(t, []string{rules[0].Rule.ID}, second.RecipeIDs)
			_, writes := observeConcurrencyProvider(t, h, h.fileToken)
			if mode == "quarantined_recipe_rejected" {
				require.NoError(t, h.engine.QuarantineAIRule(h.ctx, rules[0].Rule.ID, "controlled_revocation"))
				stale := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: second.Expected, FailureCause: second.Failure.Cause,
					Action: second.Recipes[0], RecipeID: second.RecipeIDs[0]}
				stale.ActionHash = ai.RecoveryHash(stale)
				_, err := h.engine.ExecuteAIRecovery(h.ctx, stale)
				require.ErrorIs(t, err, model.ErrVersionChanged)
				_, err = h.store.AIRecoveryIntent(h.ctx, stale.ActionID)
				require.ErrorIs(t, err, store.ErrNotFound)
				fresh, err := h.engine.CaptureAI(h.ctx, t2)
				require.NoError(t, err)
				require.Empty(t, fresh.Recipes)
				_, after := observeConcurrencyProvider(t, h, h.fileToken)
				require.Equal(t, writes, after)
				return
			}
			var calls atomic.Int32
			repo, err := ai.OpenRepository(filepath.Join(h.root, "controlled-recipe-use"))
			require.NoError(t, err)
			defer repo.Close()
			task, err := repo.Enqueue(h.ctx, t2, capture.Failure.Cause, second.Expected.InputHash)
			require.NoError(t, err)
			pipeline := ai.Pipeline{Repository: repo, Worker: aiEnginePort{h}, Model: syntheticAIClient(t, &calls), Settings: func(context.Context) (config.AISettings, error) { return *s, nil }}
			for _, state := range []string{"executing_recovery", "verifying_recovery"} {
				next, err := pipeline.Process(h.ctx, task)
				require.NoError(t, err)
				task, err = repo.SaveTask(h.ctx, next)
				require.NoError(t, err)
				require.Equal(t, state, task.State)
				require.Equal(t, rules[0].Rule.ID, task.Recovery.RecipeID)
			}
			again, err := h.engine.AIRecoveryReceipt(h.ctx, task.Recovery.ActionID)
			require.NoError(t, err)
			require.True(t, ai.RecoveryReceiptMatches(*task.Recovery, again))
			require.Zero(t, calls.Load())
			_, after := observeConcurrencyProvider(t, h, h.fileToken)
			require.Equal(t, writes, after)
			if err := h.engine.SyncEntry(h.ctx, entry.ID); err != nil {
				t.Fatal(err)
			}
			remote, _ := observeConcurrencyProvider(t, h, h.fileToken)
			require.True(t, strings.Contains(remote, "Independent later binary input"))
		})
	}
}
