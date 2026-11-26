package manager

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func (m *Manager) notifyAITask(ctx context.Context, repo *ai.Repository, t ai.Task) {
	if t.State != "stopped" || !platform.DesktopAvailable() {
		return
	}
	claimed, err := repo.ClaimNotification(ctx, t.CycleID, t.LastError)
	if err != nil || !claimed {
		return
	}
	_ = platform.Notify(ctx, "DriveBridge 自动处理等待外部条件", "本机修改已保留。请在管理页的 AI 自动处理中查看原因。")
}
