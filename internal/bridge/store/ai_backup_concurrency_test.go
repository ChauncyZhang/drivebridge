package store

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type gatedAIBackupIO struct {
	nativeIO
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (g *gatedAIBackupIO) SyncFile(f *os.File) error {
	if strings.Contains(filepath.ToSlash(f.Name()), "/ai-backup/blobs/") {
		g.once.Do(func() { close(g.entered); <-g.resume })
	}
	return g.nativeIO.SyncFile(f)
}
func TestAIUpgradeBlobCopyDoesNotBlockForegroundSave(t *testing.T) {
	s, root, _ := openTest(t)
	e, _ := stage(t, s, entry(t, s, "existing.md"), "original")
	gate := &gatedAIBackupIO{entered: make(chan struct{}), resume: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.resume) })
	defer release()
	s.io = gate
	done := make(chan error, 1)
	go func() { _, err := s.BackupAIUpgrade(ctx, filepath.Join(root, "ai-backup")); done <- err }()
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("backup did not reach blob copy")
	}
	saved := make(chan error, 1)
	go func() { _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("newer local save")); saved <- err }()
	select {
	case err := <-saved:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		t.Error("backup blob copy held the foreground Store lock")
	}
	release()
	require.NoError(t, <-done)
}
