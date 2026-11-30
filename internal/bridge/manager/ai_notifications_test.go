package manager

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAINotificationsRespectPreferenceAndCoalesceDocumentFailures(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	task := ai.Task{State: "stopped", Target: model.AITarget{MountID: mount}, CycleID: "first-document", LastError: "credential_unavailable"}
	claimed, err := m.claimAITaskNotification(ctx, repo, task)
	if err != nil || !claimed {
		t.Fatal("first blocker suppressed", err)
	}
	task.CycleID = "second-document"
	claimed, err = m.claimAITaskNotification(ctx, repo, task)
	if err != nil || claimed {
		t.Fatal("same account/cause notified once per document", err)
	}
	core, err := config.Load(m.options.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	core.Mounts[0].Notify = false
	if err = config.Save(m.options.ConfigFile, core); err != nil {
		t.Fatal(err)
	}
	task.LastError = "another_blocker"
	claimed, err = m.claimAITaskNotification(ctx, repo, task)
	if err != nil || claimed {
		t.Fatal("mount notification preference ignored", err)
	}
}

func TestAINotificationsGroupActionableWaitsAcrossSettingsChanges(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	task := ai.Task{State: "waiting_condition", Target: model.AITarget{MountID: mount}, Wait: &ai.WaitState{Reason: ai.WaitCredentials}, LastError: "external_condition"}
	settings := config.DefaultAISettings()
	for i := 0; i < 20; i++ {
		task.ID = strings.Repeat("x", i+1)
		claimed, err := m.claimAITaskNotification(ctx, repo, task)
		if err != nil || claimed != (i == 0) {
			t.Fatal("same login reason generated repeated notifications", i, claimed, err)
		}
		if i == 0 {
			if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
				t.Fatal(err)
			}
		}
	}
	task.Wait.Reason = ai.WaitPermission
	if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || !claimed {
		t.Fatal("different actionable reason suppressed", err)
	}
	task.Wait.Reason = ai.WaitAIConfiguration
	if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || !claimed {
		t.Fatal("AI setup repair need was not notified", err)
	}
	if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || claimed {
		t.Fatal("same AI setup problem notified repeatedly", err)
	}
	for _, reason := range []ai.WaitReason{ai.WaitWorker, ai.WaitService, ai.WaitObservation, ai.WaitDailyBudget, ai.WaitCycleBudget} {
		task.Wait.Reason = reason
		if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || claimed {
			t.Fatal("transient/automatic wait generated manual notification", reason, err)
		}
	}
	core, err := config.Load(m.options.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	core.Profiles[0].IdentityHash = strings.Repeat("b", 64)
	if err := config.Save(m.options.ConfigFile, core); err != nil {
		t.Fatal(err)
	}
	task.Wait.Reason = ai.WaitCredentials
	if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || !claimed {
		t.Fatal("different account identity inherited old notification suppression", err)
	}
}
