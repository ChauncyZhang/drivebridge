package store

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type gatedAIBackupIO struct {
	database bool
	nativeIO
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (g *gatedAIBackupIO) SyncFile(f *os.File) error {
	if strings.Contains(filepath.ToSlash(f.Name()), "/ai-backup/blobs/") && !g.database || g.database && strings.HasSuffix(filepath.ToSlash(f.Name()), "/ai-backup/store.db") {
		g.once.Do(func() { close(g.entered); <-g.resume })
	}
	return g.nativeIO.SyncFile(f)
}

func TestAIUpgradeBlobCopyDoesNotBlockForegroundSave(t *testing.T) {
	checkForegroundSaveDuringAIBackup(t, false)
}

func TestAIUpgradeDatabaseSyncDoesNotBlockForegroundSave(t *testing.T) {
	checkForegroundSaveDuringAIBackup(t, true)
}

func checkForegroundSaveDuringAIBackup(t *testing.T, database bool) {
	t.Helper()
	s, root, _ := openTest(t)
	e, _ := stage(t, s, entry(t, s, "existing.md"), "original")
	gate := &gatedAIBackupIO{entered: make(chan struct{}), resume: make(chan struct{}), database: database}
	s.io = gate
	release := sync.OnceFunc(func() { close(gate.resume) })
	backupDone := make(chan struct{})
	var backupErr error
	go func() {
		defer close(backupDone)
		_, backupErr = s.BackupAIUpgrade(ctx, filepath.Join(root, "ai-backup"))
	}()
	defer func() {
		release()
		<-backupDone
		require.NoError(t, backupErr)
	}()

	select {
	case <-gate.entered:
	case <-backupDone:
		t.Fatalf("backup exited before reaching the sync gate: %v", backupErr)
	case <-time.After(10 * time.Second):
		t.Fatal("backup did not reach the sync gate")
	}
	// Only the paused backup can own this lock at this point. Assert directly
	// so the result does not depend on foreground disk or scheduler latency.
	require.True(t, s.mu.TryLock(), "backup held the foreground Store lock at the sync gate")
	s.mu.Unlock()

	const text = "newer local save"
	type saveResult struct {
		job model.Job
		err error
	}
	saved := make(chan saveResult, 1)
	go func() {
		_, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader(text))
		saved <- saveResult{job, err}
	}()
	select {
	case result := <-saved:
		require.NoError(t, result.err)
		require.Equal(t, text, read(t, s, result.job.Local))
	case <-time.After(10 * time.Second):
		var stacks bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
		t.Errorf("foreground save did not complete while the backup was paused\n%s", stacks.String())
		release()
		<-saved
	}
}
