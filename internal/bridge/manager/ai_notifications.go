package manager

import (
	"context"
	"fmt"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func (m *Manager) notifyAITask(ctx context.Context, repo *ai.Repository, t ai.Task) {
	if aiNotificationReason(t) == "" || !platform.DesktopAvailable() {
		return
	}
	claimed, err := m.claimAITaskNotification(ctx, repo, t)
	if err != nil || !claimed {
		return
	}
	_ = platform.Notify(ctx, "DriveBridge 自动处理等待外部条件", "本机修改已保留。请在管理页的 AI 自动处理中查看原因。")
}

func (m *Manager) claimAITaskNotification(ctx context.Context, repo *ai.Repository, t ai.Task) (bool, error) {
	reason := aiNotificationReason(t)
	if reason == "" {
		return false, nil
	}
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return false, err
	}
	var profile, identity string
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
					for _, p := range core.Profiles {
						if p.ID == remote.ProfileID {
							identity = p.IdentityHash
						}
					}
				}
			}
			break
		}
	}
	if !allowed {
		return false, nil
	}
	subject := hashConfig(fmt.Sprintf("%s:%s:%s:%s", m.options.ConfigFile, profile, identity, time.Now().UTC().Format("2006-01-02")))
	return repo.ClaimNotification(ctx, subject, reason)
}

func aiNotificationReason(t ai.Task) string {
	if t.CancellationRequested {
		return ""
	}
	if t.State == "waiting_condition" && t.Wait != nil {
		switch t.Wait.Reason {
		case ai.WaitCredentials, ai.WaitPermission, ai.WaitAIConfiguration:
			return string(t.Wait.Reason)
		default:
			return ""
		}
	}
	if t.State != "stopped" {
		return ""
	}
	reason := t.LastError
	if t.Capture != nil && reason == "external_condition" {
		reason += ":" + t.Capture.Failure.Cause
	}
	return reason
}
