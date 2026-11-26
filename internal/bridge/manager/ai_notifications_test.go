package manager

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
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
