package manager

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/auth"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func historyGuardReference(t *testing.T, m *Manager, o ownership) auth.Reference {
	t.Helper()
	spec, err := m.spec(context.Background(), o.Scope.MountID)
	if err != nil {
		t.Fatal(err)
	}
	return auth.Reference{ConfigID: hashPath(o.ConfigFile), ConfigFile: o.ConfigFile, ProfileID: o.Scope.ProfileID, AuthRef: spec.Profile.AuthRef, IdentityHash: o.Scope.IdentityHash}
}

func TestProtectedCredentialGuardReadsCurrentProtocolAndReleasesOwners(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	release, err := m.Acquire(ctx, "", []auth.Reference{historyGuardReference(t, m, o)})
	if err != nil {
		t.Fatal("guard rejected valid protected Store", err)
	}
	if probe, err := store.OpenProtected(ctx, o.Root, o.Scope, m.domain, store.Options{}); !errors.Is(err, store.ErrLocked) {
		if probe != nil {
			probe.Close()
		}
		t.Fatal("guard failed to own original Store", err)
	}
	release()
	probe, err := store.OpenProtected(ctx, o.Root, o.Scope, m.domain, store.Options{})
	if err != nil {
		t.Fatal("guard leaked Store ownership", err)
	}
	probe.Close()
}

func TestProtectedCredentialGuardWaitsBeforeRuntimeOwnership(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	release, err := platform.AcquireHistoryProtectionAt(ctx, m.domain, o.Scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	ref := historyGuardReference(t, m, o)
	if unlock, err := m.Acquire(limited, "", []auth.Reference{ref}); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, auth.ErrReferencesBusy) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("guard bypassed account exclusion: %v", err)
	}
	lock, err := privateLock(m.runtimeLockPath(o.Scope.MountID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if ok, err := lock.TryLock(); err != nil || !ok {
		t.Fatal("guard leaked runtime owner", ok, err)
	}
}

func TestProtectedCredentialGuardRefusesMissingKnownStore(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err = os.RemoveAll(o.Root); err != nil {
		t.Fatal(err)
	}
	if release, err := m.Acquire(ctx, "", []auth.Reference{historyGuardReference(t, m, o)}); !errors.Is(err, auth.ErrReferencesBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("lost historical Store skipped: %v", err)
	}
}
