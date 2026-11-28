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
type historyProtectionAdmission struct {
	parent           *historyProtectionAdmission
	domain, identity string
	shared           bool
	mu               sync.Mutex
	open             bool
	refs             int
	release          func()
}

// WithoutHistoryProtection preserves cancellation, deadlines and caller values,
// while preventing a long-lived service from retaining an operation's account
// ownership. Each later reference operation must acquire its own admission.
// This neither releases nor modifies the original owner's context or lock.
func WithoutHistoryProtection(ctx context.Context) context.Context {
	if ctx.Value(historyProtectionContextKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, historyProtectionContextKey{}, (*historyProtectionAdmission)(nil))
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
	parent, _ := ctx.Value(historyProtectionContextKey{}).(*historyProtectionAdmission)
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
	release, err := AcquireHistoryProtectionAt(ctx, domain, identity, shared)
	if err != nil {
		return nil, nil, err
	}
	owner := &historyProtectionAdmission{parent: parent, domain: domain, identity: identity, shared: shared, open: true, refs: 1, release: release}
	return context.WithValue(ctx, historyProtectionContextKey{}, owner), owner.releaseReference(true), nil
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
