package manager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// This is an opaque event from verified Feishu identity binding, never a key,
// token, credential reference, or proof of access to an individual document.
type aiCredentialSignal struct {
	SchemaVersion int             `json:"schema_version"`
	ProfileID     model.ProfileID `json:"profile_id"`
	IdentityHash  string          `json:"identity_hash"`
	Epoch         string          `json:"epoch"`
	VerifiedAt    time.Time       `json:"verified_at"`
}

func (m *Manager) aiCredentialEpochPath(ctx context.Context, id model.ProfileID) (string, error) {
	if !validID(string(id)) {
		return "", ErrConfig
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "credential-events", string(id)+".json"), nil
}

func (m *Manager) recordAICredentialEpoch(ctx context.Context, id model.ProfileID, identity string) error {
	path, err := m.aiCredentialEpochPath(ctx, id)
	if err != nil {
		return err
	}
	return atomicJSON(path, aiCredentialSignal{SchemaVersion: 1, ProfileID: id, IdentityHash: identity, Epoch: uuid.NewString(), VerifiedAt: time.Now().UTC()})
}

func (m *Manager) aiCredentialEpoch(ctx context.Context, p model.Profile) (string, error) {
	path, err := m.aiCredentialEpochPath(ctx, p.ID)
	if err != nil {
		return "", err
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return ai.CredentialEpochUnobserved, nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", err
	}
	var signal aiCredentialSignal
	if len(raw) > 4096 || json.Unmarshal(raw, &signal) != nil || signal.SchemaVersion != 1 || signal.ProfileID != p.ID || signal.IdentityHash != p.IdentityHash || !validID(signal.Epoch) || signal.VerifiedAt.IsZero() {
		return "", ErrInstanceChanged
	}
	return signal.Epoch, nil
}
