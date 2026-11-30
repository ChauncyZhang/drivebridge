package platform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

var ErrHistoryProtectionUpgrade = errors.New("history protection shared admission cannot be upgraded")
var ErrHistoryProtectionExpired = errors.New("history protection admission expired")
var ErrHistoryProtectionOrder = errors.New("history protection accounts must be acquired in ascending order")

type historyProtectionContextKey struct{}
type aiRepositoryProtectionContextKey struct{}
type historyProtectionAdmission struct {
	parent           *historyProtectionAdmission
	domain, identity string
	shared           bool
	mu               sync.Mutex
	open             bool
	refs             int
	release          func()
}

// CheckHistoryMaintenanceAdmission enforces the lock order for operations that
// own a maintenance checkpoint before taking an account or config guard.
func CheckHistoryMaintenanceAdmission(ctx context.Context) error {
	for _, key := range []any{historyProtectionContextKey{}, aiRepositoryProtectionContextKey{}} {
		owner, _ := ctx.Value(key).(*historyProtectionAdmission)
		for p := owner; p != nil; p = p.parent {
			p.mu.Lock()
			held := p.refs > 0
			p.mu.Unlock()
			if held {
				return ErrHistoryProtectionOrder
			}
		}
	}
	return ctx.Err()
}

// WithoutHistoryProtection preserves cancellation, deadlines and caller values,
// while preventing a long-lived service from retaining an operation's account
// ownership. Each later reference operation must acquire its own admission.
// This neither releases nor modifies the original owner's context or lock.
func WithoutHistoryProtection(ctx context.Context) context.Context {
	if ctx.Value(historyProtectionContextKey{}) == nil && ctx.Value(aiRepositoryProtectionContextKey{}) == nil {
		return ctx
	}
	ctx = context.WithValue(ctx, historyProtectionContextKey{}, (*historyProtectionAdmission)(nil))
	return context.WithValue(ctx, aiRepositoryProtectionContextKey{}, (*historyProtectionAdmission)(nil))
}

// AdmitHistoryProtection returns a process-local ownership context for nested
// operations, plus its release. An empty domain selects the same fixed OS-user
// domain as AcquireHistoryProtection. Acquire before all local locks. Derived
// contexts preserve this ownership; RPC callers must not serialize or manufacture
// it. A read-only snapshot RPC uses its own authenticated snapshot protocol.
//
// An existing exclusive owner may call shared or exclusive helpers without
// re-entering the OS lock. Shared-to-exclusive upgrades are rejected, so final
// publication must start outside the shared operation. An ended owner cannot
// admit further work. Already admitted children retain the OS lock until drained,
// including when the parent releases early; each release is concurrency-safe.
// New accounts in the same domain must be acquired in ascending identity order.
// Reusing an already owned ancestor does not acquire another OS lock.
func AdmitHistoryProtection(ctx context.Context, domain, identity string, shared bool) (context.Context, func(), error) {
	return admitFixedProtection(ctx, domain, identity, shared, historyProtectionContextKey{}, AcquireHistoryProtectionAt, true)
}

// Account admission precedes this config guard. Readonly snapshots reenter
// neither. Nested operations reuse ownership, including an exclusive ancestor.
func AdmitAIRepositoryProtection(ctx context.Context, domain, configID string, shared bool) (context.Context, func(), error) {
	return admitFixedProtection(ctx, domain, configID, shared, aiRepositoryProtectionContextKey{}, acquireAIRepositoryProtectionAt, false)
}

func admitFixedProtection(ctx context.Context, domain, identity string, shared bool, key any, acquire func(context.Context, string, string, bool) (func(), error), account bool) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if domain == "" {
		root, err := os.UserConfigDir()
		if err != nil {
			return nil, nil, err
		}
		domain = filepath.Join(root, "DriveBridge")
	}
	domain = filepath.Clean(domain)
	parent, _ := ctx.Value(key).(*historyProtectionAdmission)
	for p := parent; p != nil; p = p.parent {
		if p.domain != domain || p.identity != identity {
			continue
		}
		p.mu.Lock()
		if !p.open {
			p.mu.Unlock()
			return nil, nil, ErrHistoryProtectionExpired
		}
		if p.shared && !shared {
			p.mu.Unlock()
			return nil, nil, ErrHistoryProtectionUpgrade
		}
		p.refs++
		p.mu.Unlock()
		return ctx, p.releaseReference(false), nil
	}
	if account {
		for p, _ := ctx.Value(aiRepositoryProtectionContextKey{}).(*historyProtectionAdmission); p != nil; p = p.parent {
			p.mu.Lock()
			held := p.domain == domain && p.refs > 0
			p.mu.Unlock()
			if held {
				return nil, nil, ErrHistoryProtectionOrder
			}
		}
	}
	for p := parent; p != nil; p = p.parent {
		if p.domain != domain || p.identity <= identity {
			continue
		}
		p.mu.Lock()
		held := p.refs > 0
		p.mu.Unlock()
		if held {
			return nil, nil, ErrHistoryProtectionOrder
		}
	}
	release, err := acquire(ctx, domain, identity, shared)
	if err != nil {
		return nil, nil, err
	}
	owner := &historyProtectionAdmission{parent: parent, domain: domain, identity: identity, shared: shared, open: true, refs: 1, release: release}
	return context.WithValue(ctx, key, owner), owner.releaseReference(true), nil
}

func (p *historyProtectionAdmission) releaseReference(root bool) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if root {
				p.open = false
			}
			p.refs--
			var release func()
			if p.refs == 0 {
				release, p.release = p.release, nil
			}
			p.mu.Unlock()
			if release != nil {
				release()
			}
		})
	}
}
