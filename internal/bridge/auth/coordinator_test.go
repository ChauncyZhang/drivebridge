package auth

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/lib/larkcli"
)

func TestEnrollmentUnknownAppIDBlocksOtherManagedCalls(t *testing.T) {
	root := privateTemp(t)
	a, err := newCoordinatorAt(root)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newCoordinatorAt(root)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.WithEnrollmentLock(context.Background(), func() error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	called := false
	err = b.WithCredentialLocks(ctx, "app", "user", func() error { called = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("enrollment lock bypassed: %v %v", err, called)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := b.WithCredentialLocks(context.Background(), "app", "user", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
func TestSameAppUsersAndBrandShareCredentialDomain(t *testing.T) {
	root := privateTemp(t)
	a, _ := newCoordinatorAt(root)
	b, _ := newCoordinatorAt(root)
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.WithCredentialLocks(context.Background(), "app", "user1", func() error { close(held); <-release; return nil })
	}()
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.WithCredentialLocks(ctx, "app", "user2", func() error { t.Error("different user escaped AppID lock"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := b.WithCredentialLocks(context.Background(), "different-app", "user2", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
func TestDeferredCredentialRequestYieldsToWaitingOrdinaryWork(t *testing.T) {
	root := privateTemp(t)
	ordinary, err := newCoordinatorAt(root)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := newCoordinatorAt(root)
	if err != nil {
		t.Fatal(err)
	}
	// Hold the same marker as an ordinary request that is ready to claim its
	// app lock. This also tests the gap before that request is scheduled.
	const app = "ordinary-app"
	err = ordinary.lock(context.Background(), "foreground-app-"+key(app), true, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		deferred := larkcli.WithDeferredCredentialAccess(ctx)
		called := false
		err := recovery.WithCredentialLocks(deferred, app, "passive-user", func() error { called = true; return nil })
		if called || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("deferred request ran while an ordinary request was waiting", called, err)
		}
		return recovery.WithCredentialLocks(larkcli.WithDeferredCredentialAccess(context.Background()), "other-app", "other-user", func() error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := recovery.WithCredentialLocks(larkcli.WithDeferredCredentialAccess(context.Background()), app, "passive-user", func() error { return nil }); err != nil {
		t.Fatal("an expired wait blocked later recovery", err)
	}
}

func TestOrdinaryCredentialRequestRunsNextWithoutInterruptingTheHolder(t *testing.T) {
	root := privateTemp(t)
	holder, err := newCoordinatorAt(root)
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := newCoordinatorAt(root)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := newCoordinatorAt(root)
	if err != nil {
		t.Fatal(err)
	}
	const app = "shared-app"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	held := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- holder.WithCredentialLocks(ctx, app, "holder", func() error {
			close(held)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal("holder did not acquire credentials")
	}
	order := make(chan string, 2)
	done := make(chan error, 2)
	go func() {
		done <- ordinary.WithCredentialLocks(ctx, app, "ordinary", func() error { order <- "ordinary"; return nil })
	}()
	marker, err := privateLock(filepath.Join(root, "auth", "locks", "foreground-app-"+key(app)+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer marker.Close()
	for {
		available, err := marker.TryLock()
		if err != nil {
			t.Fatal(err)
		}
		if !available {
			break
		}
		if err := marker.Unlock(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("ordinary waiter never registered")
		case <-time.After(5 * time.Millisecond):
		}
	}
	go func() {
		done <- recovery.WithCredentialLocks(larkcli.WithDeferredCredentialAccess(ctx), app, "recovery", func() error { order <- "recovery"; return nil })
	}()
	select {
	case item := <-order:
		t.Fatal("request interrupted original owner", item)
	default:
	}
	close(release)
	for _, expected := range []string{"ordinary", "recovery"} {
		select {
		case got := <-order:
			if expected != got {
				t.Fatal("wrong credential order", got, expected)
			}
		case <-ctx.Done():
			t.Fatal("credential contender did not finish", expected)
		}
	}
	for _, result := range []<-chan error{holderDone, done, done} {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
}

func TestGlobalAuthDomainIndependentOfStateDir(t *testing.T) {
	got, err := DefaultDomain()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got) || filepath.Base(got) != "DriveBridge" {
		t.Fatal(got)
	}
}
