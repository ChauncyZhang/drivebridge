package manager

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/platform"
)

const workerInstanceLockPrefix = ".ipc-instance-"

func workerInstanceLockPath(root, instance string) string {
	return filepath.Join(root, workerInstanceLockPrefix+instance+".lock")
}

// The worker holds its own instance lock before advertising an IPC endpoint.
// A replacement holding the mount lock cannot prove the old instance is live.
func lockWorkerInstance(root, instance string) (func(), error) {
	if !validID(instance) {
		return nil, ErrInstanceChanged
	}
	path := workerInstanceLockPath(root, instance)
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	lock := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_EXCL|os.O_RDWR))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		_ = lock.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrPending
	}
	return func() {
		_ = lock.Close()
		_ = os.Remove(path)
	}, nil
}

func workerInstanceRunning(root, instance string) bool {
	path := workerInstanceLockPath(root, instance)
	if err := platform.CheckNoSymlinks(path); err != nil {
		return false
	}
	// Don't create markers while observing a stopped or older worker.
	lock := flock.New(path, flock.SetFlag(os.O_RDWR))
	defer lock.Close()
	available, err := lock.TryLock()
	return err == nil && !available
}

// Only called with exclusive mount-runtime ownership. Crashes can leave old
// files but the kernel has already released the corresponding instance locks.
func cleanRetiredWorkerInstanceLocks(root string) {
	if platform.CheckNoSymlinks(root) != nil {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		instance, match := strings.CutPrefix(entry.Name(), workerInstanceLockPrefix)
		instance, suffix := strings.CutSuffix(instance, ".lock")
		if match && suffix && validID(instance) && entry.Type().IsRegular() {
			info, err := entry.Info()
			if err == nil && info.Size() == 0 {
				_ = os.Remove(filepath.Join(root, entry.Name()))
			}
		}
	}
}
