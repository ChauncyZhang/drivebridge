package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
)

// ManagementUIRuntime keeps the GUI and desktop on the configuration's claimed
// state root. Default installations retain their existing host location.
func (m *Manager) ManagementUIRuntime(ctx context.Context) (directory, key string, err error) {
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return "", "", err
	}
	p, err := m.paths(c)
	if err != nil {
		return "", "", err
	}
	// Preserve the pre-existing GUI identity byte-for-byte, including Windows
	// path case, so this change only moves explicitly relocated state roots.
	sum := sha256.Sum256([]byte(filepath.Clean(m.ConfigFile())))
	return filepath.Join(p.StateDir, "ui"), hex.EncodeToString(sum[:]), nil
}
