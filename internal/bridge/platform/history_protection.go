package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gofrs/flock"
)

// AcquireHistoryProtection admits reference writers (shared) or the final
// history publication coordinator (exclusive) for one verified account. The
// lock domain is independent of config, StateDir, cache and installation IDs.
// Acquire after the lifecycle lease and before entry/config/policy/store/history
// locks. Cancellation bounds acquisition only; release after the entire protected
// operation. A read-only snapshot RPC must not acquire writer admission again.
func AcquireHistoryProtection(ctx context.Context, profileIdentity string, shared bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	return AcquireHistoryProtectionAt(ctx, filepath.Join(root, "DriveBridge"), profileIdentity, shared)
}

// AcquireHistoryProtectionAt uses the supplied canonical OS-user domain. Managers
// already owning an injected domain use this entry point so lifecycle and history
// protection share the same scope. profileIdentity is the verified account's
// identity hash, never a config-local profile UUID, mount ID or worker instance.
// The fixed lock file is never truncated, replaced or removed, including on
// cancellation and process exit. Process death releases the OS lock, not the file.
func AcquireHistoryProtectionAt(ctx context.Context, domain, profileIdentity string, shared bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(domain) || profileIdentity == "" || len(profileIdentity) > 4096 || strings.TrimSpace(profileIdentity) != profileIdentity || strings.IndexFunc(profileIdentity, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("invalid history protection scope")
	}
	root := filepath.Join(domain, "history", "protection")
	key := sha256.Sum256([]byte("drivebridge/history-protection/v1\x00" + profileIdentity))
	return acquireFixedProtection(ctx, root, hex.EncodeToString(key[:]), shared)
}

// AI config ownership is a separate namespace, never an account identity. It
// coordinates unbound probes and membership changes before any local DB lock.
func acquireAIRepositoryProtectionAt(ctx context.Context, domain, configID string, shared bool) (func(), error) {
	if !filepath.IsAbs(domain) || len(configID) != 64 || strings.ToLower(configID) != configID {
		return nil, fmt.Errorf("invalid AI repository protection scope")
	}
	if _, err := hex.DecodeString(configID); err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte("drivebridge/ai-repository-protection/v1\x00" + configID))
	return acquireFixedProtection(ctx, filepath.Join(domain, "ai", "protection"), hex.EncodeToString(key[:]), shared)
}

// The installation-wide AI roster has its own namespace. Callers acquire
// lifecycle, proven accounts and config admissions before this fixed gate.
func AcquireAIRootRosterProtection(ctx context.Context, domain string, shared bool) (func(), error) {
	if !filepath.IsAbs(domain) || filepath.Clean(domain) != domain {
		return nil, fmt.Errorf("invalid AI roster domain")
	}
	return acquireFixedProtection(ctx, filepath.Join(domain, "ai-root-roster"), "publication", shared)
}

func acquireFixedProtection(ctx context.Context, root, key string, shared bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := EnsurePrivateDir(root); err != nil {
		return nil, err
	}
	name := filepath.Join(root, key+".lock")
	if err := CheckNoSymlinks(name); err != nil {
		return nil, err
	}
	// Create once. Never use atomic file replacement for this file: participants
	// waiting on its original inode must continue to contend with new processes.
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if os.IsExist(err) {
		info, e := os.Lstat(name)
		if e != nil {
			return nil, e
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("history protection lock is not a regular file")
		}
		f, err = os.OpenFile(name, os.O_RDWR, 0600)
	}
	if err != nil {
		return nil, err
	}
	before, statErr := f.Stat()
	if err = errors.Join(statErr, f.Close()); err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("history protection lock is not a regular file")
	}
	if err = SecurePrivate(name, false); err != nil {
		return nil, err
	}
	if err = SyncDir(root); err != nil {
		return nil, err
	}
	// The file already exists. Do not recreate a vanished file inside a waiter.
	l := flock.New(name, flock.SetFlag(os.O_RDWR))
	var ok bool
	if shared {
		ok, err = l.TryRLockContext(ctx, 5*time.Millisecond)
	} else {
		ok, err = l.TryLockContext(ctx, 5*time.Millisecond)
	}
	if err != nil || !ok {
		_ = l.Close()
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = fmt.Errorf("history protection unavailable")
		}
		return nil, err
	}
	// Reject path/inode changes observed during acquisition rather than silently
	// admitting a participant on a detached lock file. Private paths are not an
	// adversarial filesystem sandbox; all managed code must preserve this inode.
	held, heldErr := l.Stat()
	named, namedErr := os.Lstat(name)
	if err = errors.Join(heldErr, namedErr, CheckNoSymlinks(name), ctx.Err()); err != nil {
		_ = l.Close()
		return nil, err
	}
	if !os.SameFile(before, held) || !os.SameFile(held, named) || !named.Mode().IsRegular() {
		_ = l.Close()
		return nil, fmt.Errorf("history protection lock identity changed")
	}
	var once sync.Once
	return func() { once.Do(func() { _ = l.Close() }) }, nil
}
