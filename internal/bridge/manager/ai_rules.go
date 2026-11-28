package manager

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"os"
	"path/filepath"
)

// The small revocation manifest is read without opening the runner's live DB.
// It survives offline workers and is checked inside the admission lock.
func (m *Manager) allowedAIRules(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		return err
	}
	path := filepath.Join(root, "quarantine.json")
	if err = platform.CheckNoSymlinks(path); err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var denied []string
	if len(raw) > 1<<20 || json.Unmarshal(raw, &denied) != nil {
		return ErrConfig
	}
	for _, a := range ids {
		for _, b := range denied {
			if a == b {
				return model.ErrUnsupportedContent
			}
		}
	}
	return nil
}
func (m *Manager) quarantineAI(ctx context.Context, repo *ai.Repository, id string) error {
	requestCtx := ctx
	ctx, release, err := repo.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	var mount model.MountID
	err = m.withAIConfigAdmission(ctx, func() error {
		if err := repo.Quarantine(ctx, id, "disabled"); err != nil {
			return err
		}
		records, err := repo.Rules(ctx)
		if err != nil {
			return err
		}
		var denied []string
		for _, r := range records {
			if r.Quarantined {
				denied = append(denied, r.Rule.ID)
			}
			if r.Rule.ID == id {
				mount = r.Rule.MountID
			}
		}
		root, err := m.aiRoot(ctx)
		if err != nil {
			return err
		}
		return atomicJSON(filepath.Join(root, "quarantine.json"), denied)
	})
	release()
	if err != nil {
		return err
	}
	// Manifest is already durable; an offline worker will reject the rule before
	// its next write even if it cannot accept this immediate cache invalidation.
	_ = m.QuarantineAIRule(requestCtx, mount, id)
	return nil
}
