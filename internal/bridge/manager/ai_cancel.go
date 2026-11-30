package manager

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"os"
	"path/filepath"
)

func (m *Manager) allowedAIRequest(ctx context.Context, id string) error {
	root, err := m.aiRoot(ctx)
	if err != nil {
		return err
	}
	path := filepath.Join(root, "canceled.json")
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
	var ids []string
	if len(raw) > 1<<20 || json.Unmarshal(raw, &ids) != nil {
		return ErrConfig
	}
	for _, v := range ids {
		if v == id {
			return model.ErrVersionChanged
		}
	}
	return nil
}
func (m *Manager) cancelAIRequest(ctx context.Context, mount model.MountID, id string) error {
	if err := m.recordAICancel(ctx, id); err != nil {
		return err
	}
	_ = m.callAIWorker(ctx, mount, "/ai/cancel", struct {
		ID string `json:"id"`
	}{id}, nil)
	return nil
}

func (m *Manager) recordAICancel(ctx context.Context, id string) error {
	if !validID(id) {
		return ErrConfig
	}
	return m.withAIConfigAdmission(ctx, func() error {
		root, err := m.aiRoot(ctx)
		if err != nil {
			return err
		}
		path := filepath.Join(root, "canceled.json")
		if err = platform.CheckNoSymlinks(path); err != nil {
			return err
		}
		var ids []string
		raw, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if len(raw) > 0 && json.Unmarshal(raw, &ids) != nil {
			return ErrConfig
		}
		for _, v := range ids {
			if v == id {
				return nil
			}
		}
		ids = append(ids, id)
		return atomicJSON(path, ids)
	})
}
