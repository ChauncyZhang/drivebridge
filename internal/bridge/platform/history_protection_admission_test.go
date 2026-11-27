package platform

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// These exercise actual lock ownership. Reacquiring an OS lock inside an
// exclusive admission deadlocks; trusting a released context loses protection.
func admitProtection(t *testing.T, ctx context.Context, domain, identity string, shared bool) (context.Context, func()) {
	t.Helper()
	admitted, release, err := AdmitHistoryProtection(ctx, domain, identity, shared)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return admitted, release
}
func TestHistoryProtectionNestedExclusiveOwnerDoesNotReenterOSLock(t *testing.T) {
	domain := protectionTestDomain(t)
	outer, release := admitProtection(t, context.Background(), domain, "account-a", false)
	ctx, cancel := context.WithTimeout(outer, 100*time.Millisecond)
	defer cancel()
	inner, a := admitProtection(t, ctx, domain, "account-a", true)
	_, b := admitProtection(t, inner, domain, "account-a", false)
	a()
	b()
	requireProtectionBlocked(t, domain, "account-a", true)
	release()
	acquireProtection(t, domain, "account-a", false)()
}
func TestHistoryProtectionSharedAdmissionRejectsUpgrade(t *testing.T) {
	domain := protectionTestDomain(t)
	outer, release := admitProtection(t, context.Background(), domain, "account-a", true)
	ctx, cancel := context.WithTimeout(outer, time.Second)
	defer cancel()
	child, unlock, err := AdmitHistoryProtection(ctx, domain, "account-a", false)
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, ErrHistoryProtectionUpgrade) || child != nil || unlock != nil {
		t.Fatalf("shared upgrade: context=%v release=%v err=%v", child != nil, unlock != nil, err)
	}
	release()
	acquireProtection(t, domain, "account-a", false)()
}
func TestHistoryProtectionNestedOperationsRetainParentLockUntilFinished(t *testing.T) {
	domain := protectionTestDomain(t)
	outer, release := admitProtection(t, context.Background(), domain, "account-a", false)
	child, finish := admitProtection(t, outer, domain, "account-a", true)
	release()
	release()
	requireProtectionBlocked(t, domain, "account-a", true)
	// The enclosing operation has finished: stale contexts may not admit more
	// writes, even while a previously admitted child is still draining.
	next, unlock, err := AdmitHistoryProtection(child, domain, "account-a", true)
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, ErrHistoryProtectionExpired) || next != nil || unlock != nil {
		t.Fatalf("expired admission: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); finish() }()
	}
	wg.Wait()
	acquireProtection(t, domain, "account-a", false)()
	_, unlock, err = AdmitHistoryProtection(outer, domain, "account-a", true)
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, ErrHistoryProtectionExpired) {
		t.Fatalf("released owner resurrected: %v", err)
	}
}
func TestHistoryProtectionContextDoesNotAuthorizeAnotherScope(t *testing.T) {
	domain := protectionTestDomain(t)
	other := filepath.Join(domain, "another-user-domain")
	outer, release := admitProtection(t, context.Background(), domain, "account-a", false)
	second, b := admitProtection(t, outer, domain, "account-b", false)
	third, c := admitProtection(t, second, other, "account-a", false)
	requireProtectionBlocked(t, domain, "account-b", true)
	requireProtectionBlocked(t, other, "account-a", true)
	// Find the matching ancestor, rather than treating the latest scope as proof.
	ctx, cancel := context.WithTimeout(third, 100*time.Millisecond)
	defer cancel()
	_, d := admitProtection(t, ctx, domain, "account-a", true)
	d()
	c()
	b()
	release()
	acquireProtection(t, domain, "account-a", false)()
	acquireProtection(t, domain, "account-b", false)()
	acquireProtection(t, other, "account-a", false)()
}
func TestHistoryProtectionCanceledContextCannotReuseAdmission(t *testing.T) {
	domain := protectionTestDomain(t)
	outer, release := admitProtection(t, context.Background(), domain, "account-a", false)
	ctx, cancel := context.WithCancel(outer)
	cancel()
	child, unlock, err := AdmitHistoryProtection(ctx, domain, "account-a", true)
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, context.Canceled) || child != nil || unlock != nil {
		t.Fatalf("canceled reuse: %v", err)
	}
	requireProtectionBlocked(t, domain, "account-a", true)
	release()
	acquireProtection(t, domain, "account-a", false)()
}
