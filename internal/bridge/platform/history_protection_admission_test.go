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

func TestHistoryProtectionDetachedServiceCannotBorrowLiveOwner(t *testing.T) {
	domain := protectionTestDomain(t)
	owner, release := admitProtection(t, context.Background(), domain, "service-account", false)
	service := WithoutHistoryProtection(owner)
	wait, cancel := context.WithTimeout(service, 100*time.Millisecond)
	defer cancel()
	_, acquired, err := AdmitHistoryProtection(wait, domain, "service-account", true)
	if acquired != nil {
		acquired()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("service borrowed an operation's authority", err)
	}
	// Detaching a service neither closes nor modifies its original owner.
	_, child := admitProtection(t, owner, domain, "service-account", true)
	child()
	release()
	ctx, stop := context.WithTimeout(service, time.Second)
	defer stop()
	_, fresh := admitProtection(t, ctx, domain, "service-account", true)
	fresh()
}

func TestHistoryProtectionDetachedServicePreservesContextContract(t *testing.T) {
	type configKey struct{}
	domain := protectionTestDomain(t)
	deadline := time.Now().Add(3 * time.Second)
	base, cancel := context.WithDeadline(context.WithValue(context.Background(), configKey{}, "service-config"), deadline)
	defer cancel()
	owner, _ := admitProtection(t, base, domain, "service-account", true)
	service := WithoutHistoryProtection(owner)
	got, ok := service.Deadline()
	if !ok || !got.Equal(deadline) || service.Value(configKey{}) != "service-config" {
		t.Fatal("context contract changed", got, ok)
	}
	cancel()
	if !errors.Is(service.Err(), context.Canceled) {
		t.Fatal("service lost caller cancellation", service.Err())
	}
	if _, release, err := AdmitHistoryProtection(service, domain, "service-account", true); !errors.Is(err, context.Canceled) {
		if release != nil {
			release()
		}
		t.Fatal("canceled service admitted new work", err)
	}
}

func TestHistoryProtectionDetachedServiceDropsEntireOwnerChain(t *testing.T) {
	domainA, domainB := protectionTestDomain(t), protectionTestDomain(t)
	a, releaseA := admitProtection(t, context.Background(), domainA, "account-a", false)
	b, releaseB := admitProtection(t, a, domainB, "account-b", false)
	service := WithoutHistoryProtection(b)
	releaseB()
	releaseA()
	ctx, cancel := context.WithTimeout(service, time.Second)
	defer cancel()
	_, freshA := admitProtection(t, ctx, domainA, "account-a", true)
	freshA()
	_, freshB := admitProtection(t, ctx, domainB, "account-b", true)
	freshB()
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

func TestHistoryProtectionRejectsDescendingAccountAcquisition(t *testing.T) {
	domain := protectionTestDomain(t)
	b, releaseB := admitProtection(t, context.Background(), domain, "account-b", false)
	child, releaseA, err := AdmitHistoryProtection(b, domain, "account-a", true)
	if releaseA != nil {
		releaseA()
	}
	if err == nil || child != nil || releaseA != nil {
		t.Fatalf("descending acquisition can deadlock with an ascending coordinator: context=%v release=%v error=%v", child != nil, releaseA != nil, err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("lock order must refuse before waiting: %v", err)
	}
	requireProtectionBlocked(t, domain, "account-b", true)
	releaseB()
	a, finishA := admitProtection(t, context.Background(), domain, "account-a", false)
	b, finishB := admitProtection(t, a, domain, "account-b", false)
	_, finishNestedA := admitProtection(t, b, domain, "account-a", true)
	finishNestedA()
	finishB()
	finishA()
	acquireProtection(t, domain, "account-a", false)()
	acquireProtection(t, domain, "account-b", false)()
}
