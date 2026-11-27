package history

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func (r *Repository) admit(ctx context.Context) (context.Context, func(), error) {
	return platform.AdmitHistoryProtection(ctx, r.protectionDomain, r.identity, true)
}
