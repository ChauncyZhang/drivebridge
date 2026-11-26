package manager

import (
	"context"
	"fmt"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/platform"
	"time"
)

func (m *Manager) notifyAITask(ctx context.Context, repo *ai.Repository, t ai.Task) {
	if t.State != "stopped" || !platform.DesktopAvailable() {
		return
	}
	claimed, err := m.claimAITaskNotification(ctx, repo, t)
	if err != nil || !claimed {
		return
	}
	_ = platform.Notify(ctx, "DriveBridge 自动处理等待外部条件", "本机修改已保留。请在管理页的 AI 自动处理中查看原因。")
}

func (m *Manager) claimAITaskNotification(ctx context.Context, repo *ai.Repository, t ai.Task) (bool, error) {
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return false, err
	}
	var profile string
	allowed := false
	for _, mount := range core.Mounts {
		if mount.ID == t.Target.MountID {
			if !mount.Notify {
				return false, nil
			}
			allowed = true
			for _, remote := range core.Remotes {
				if remote.ID == mount.RemoteID {
					profile = string(remote.ProfileID)
				}
			}
			break
		}
	}
	if !allowed {
		return false, nil
	}
	settings, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if err != nil {
		return false, err
	}
	reason := t.LastError
	if t.Capture != nil && t.LastError == "external_condition" {
		reason += ":" + t.Capture.Failure.Cause
	}
	subject := hashConfig(fmt.Sprintf("%s:%s:%d:%s", profile, settings.Endpoint, settings.Revision, time.Now().UTC().Format("2006-01-02")))
	return repo.ClaimNotification(ctx, subject, reason)
}
