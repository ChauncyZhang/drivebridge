package ai

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type bindingCaptureWorker struct {
	pipelineWorker
	capture  model.AICapture
	observed model.AITarget
}

func (w *bindingCaptureWorker) CaptureAI(_ context.Context, target model.AITarget) (model.AICapture, error) {
	w.observed = target
	return w.capture, nil
}

func TestBoundPipelineKeepsOriginalCycleAndRollingAliases(t *testing.T) {
	for _, scenario := range []string{"cycle", "rolling_alias"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, "queued")
			bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
			require.NoError(t, err)
			capture := *bound.Capture
			capture.Expected.Target = f.proof.Target
			if scenario == "cycle" {
				capture.Expected.Target.DiagnosticCycle = "fresh-observation-cycle"
			}
			worker := &bindingCaptureWorker{capture: capture}
			settings := config.DefaultAISettings()
			settings.Mode = "diagnose"
			settings.AllowedMounts = []model.MountID{bound.Target.MountID}
			p := Pipeline{Repository: f.repo, Worker: worker, Model: &pipelineModel{}, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
			next, err := p.Process(ctx, bound)
			require.NoError(t, err)
			require.Equal(t, bound.CycleID, next.CycleID, "fresh capture cannot replace the bound original budget cycle")
			require.ErrorIs(t, f.repo.ReserveEntryCycle(ctx, hashJSON([]any{bound.Target.MountID, bound.Target.EntryID}), "fourth-unrelated-cycle", time.Now()), ErrBudget, "original rolling allowance cannot reset under a typed-target key")
			require.Equal(t, f.proof.Target, worker.observed)
			require.Equal(t, bound.Target, next.Target)
		})
	}
}

func TestBoundTargetRequestMatchingAcceptsOriginalAndTypedCapture(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "queued")
	bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
	require.NoError(t, err)
	for _, shape := range []string{"original", "typed"} {
		t.Run(shape, func(t *testing.T) {
			task := bound
			capture := *bound.Capture
			capture.Expected.InputHash = strings.Repeat("a", 64)
			if shape == "typed" {
				capture.Expected.Target = f.proof.Target
			}
			task.Capture = &capture
			task.Response = &model.AIResponse{Kind: "merge"}
			task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: uuid.NewString(), CandidateHash: strings.Repeat("b", 64), Expected: capture.Expected}
			require.True(t, absentApplyIntent(task), "a verified binding must recognize both untouched old intents and new typed capture requests")
			task.Apply = nil
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: bound.Target.EntryID}}}
			task.Recovery.ActionHash = task.Recovery.Digest()
			require.True(t, readonlyRefreshIntent(task))
		})
	}
}

func TestBoundPipelineRejectsLostEvidenceBeforeAnyWorkerOrBudgetEffect(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "queued")
	bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
	require.NoError(t, err)
	before, err := f.repo.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(f.repo.dir, "artifacts", bound.TargetBinding)))
	worker := &bindingCaptureWorker{capture: *bound.Capture}
	settings := config.DefaultAISettings()
	settings.Mode = "diagnose"
	settings.AllowedMounts = []model.MountID{bound.Target.MountID}
	p := Pipeline{Repository: f.repo, Worker: worker, Model: &pipelineModel{}, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	_, err = p.Process(ctx, bound)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.Empty(t, worker.observed.MountID, "a cached binding cannot bypass missing durable evidence")
	after, err := f.repo.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
