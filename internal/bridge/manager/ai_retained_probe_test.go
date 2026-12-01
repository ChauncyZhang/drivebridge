package manager

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIRetainedConnectionProbeResumesOriginalWithoutMount(t *testing.T) {
	for _, scenario := range []string{"queued", "changed_configuration", "cycle_budget", "canceled", "current_owner", "disabled", "missing_evidence"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			var calls atomic.Int32
			server := connectionProbeServer(t, &calls)
			defer server.Close()
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model = "diagnose", server.URL, "original-model"
			settings.SecretRef, settings.AllowedMounts = "local:"+uuid.NewString(), []model.MountID{mount}
			settings.Budgets.CycleCalls = 2
			if scenario == "cycle_budget" {
				settings.Budgets.CycleCalls = 1
			}
			require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("synthetic-retained-probe-key")))
			settingsPath := config.AISettingsPath(m.ConfigFile())
			settings, err = config.SaveAISettings(ctx, settingsPath, 0, settings)
			require.NoError(t, err)
			original := newNativeRetainedReceiptRepository(t, ctx, m, root)
			configID := hashConfig(m.ConfigFile())
			probe, err := original.EnqueueConnectionProbe(ctx, configID, settings)
			require.NoError(t, err)
			now := time.Now().UTC()
			attempt, err := original.ReserveCall(ctx, probe.CycleID, "diagnose", settings.Budgets, now)
			require.NoError(t, err)
			require.NoError(t, original.FinishCall(ctx, attempt, ai.Usage{}, now))
			if scenario == "changed_configuration" || scenario == "cycle_budget" {
				probe.State = "waiting_condition"
				probe.Wait = &ai.WaitState{Reason: ai.WaitAIConfiguration,
					Condition: ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(settings)},
					TaskID:    probe.ID, CycleID: probe.CycleID, Target: probe.Target, ResumeState: "queued", Since: now}
				probe, err = original.SaveTask(ctx, probe)
				require.NoError(t, err)
			}
			if scenario == "canceled" {
				probe, err = original.Cancel(ctx, probe.ID)
				require.NoError(t, err)
			}
			require.NoError(t, original.Close())
			require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-retained-probe")
				return nil
			}))
			settings.Model = "current-model"
			if scenario == "disabled" {
				settings.Mode = "off"
			}
			settings, err = config.SaveAISettings(ctx, settingsPath, settings.Revision, settings)
			require.NoError(t, err)
			current, err := m.aiRoot(ctx)
			require.NoError(t, err)
			currentRepo := newNativeRetainedReceiptRepository(t, ctx, m, current)
			defer currentRepo.Close()
			if scenario == "current_owner" {
				replacement, err := currentRepo.EnqueueConnectionProbe(ctx, configID, settings)
				require.NoError(t, err)
				require.NotEqual(t, probe.ID, replacement.ID)
			}
			secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
			defer secrets.Close()
			closeServer, err := m.serveAI(ctx, current, currentRepo, nil, &ai.Runner{Repository: currentRepo})
			require.NoError(t, err)
			defer closeServer()
			canResume := scenario == "queued" || scenario == "changed_configuration"
			if canResume {
				for range 2 {
					var reported ai.Task
					require.NoError(t, m.callAI(ctx, "/probe", struct{}{}, &reported))
					require.Equal(t, probe.ID, reported.ID, "the current control API must return the original probe")
					require.Equal(t, probe.CycleID, reported.CycleID)
				}
				currentTask, err := currentRepo.ConnectionProbeOwner(ctx, configID)
				require.NoError(t, err)
				require.Nil(t, currentTask)
			}
			if scenario == "missing_evidence" {
				artifact := filepath.Join(root, "artifacts", probe.EvidenceArchive)
				proof, err := os.ReadFile(artifact)
				require.NoError(t, err)
				require.NoError(t, os.Remove(artifact))
				var reported ai.Task
				require.Error(t, m.callAI(ctx, "/probe", struct{}{}, &reported))
				currentTask, err := currentRepo.ConnectionProbeOwner(ctx, configID)
				require.NoError(t, err)
				require.Nil(t, currentTask, "missing original evidence cannot buy a replacement probe")
				var after string
				advanced, err := m.tickRetainedAI(ctx, current, &after, currentRepo, secrets)
				require.ErrorIs(t, err, ai.ErrEvidenceIntegrity)
				require.False(t, advanced)
				require.NoError(t, os.WriteFile(artifact, proof, 0600))
			}
			var after string
			advanced, err := m.tickRetainedAI(ctx, current, &after, currentRepo, secrets)
			require.NoError(t, err)
			canResume = canResume || scenario == "missing_evidence"
			require.Equal(t, canResume, advanced, "original configuration probe needs no original mount process")
			readback := offlineCoordinatedChargeRepository(t, m, root)
			defer readback.Close()
			got, err := readback.Task(ctx, probe.ID)
			require.NoError(t, err)
			require.Equal(t, probe.CycleID, got.CycleID)
			require.Equal(t, probe.Target, got.Target)
			if canResume {
				require.Equal(t, "completed", got.State)
				require.EqualValues(t, 1, calls.Load())
				if scenario == "changed_configuration" {
					require.Len(t, got.WaitHistory, 1)
					require.Equal(t, probe.Wait.Condition, got.WaitHistory[0].Condition)
				}
			} else {
				require.Equal(t, probe.Revision, got.Revision)
				require.Equal(t, probe.State, got.State)
				require.Zero(t, calls.Load())
			}
			usage, err := readback.BudgetUsage(ctx, settings.Budgets.DailyCalls, now)
			require.NoError(t, err)
			require.Equal(t, 1+int(calls.Load()), usage.Used)
		})
	}
}
