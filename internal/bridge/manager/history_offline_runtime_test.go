package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/auth"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestProtectedOfflineStatusReadsOriginalQueuedWork(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.EnsureEntry(ctx, "offline.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("original offline queue")); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	status, err := m.Status(ctx, o.Scope.MountID)
	if err != nil || status.Running || status.Queued != 1 || status.CloudState != "queued" {
		t.Fatalf("protected offline status lost original queue: %+v %v", status, err)
	}
}

func TestProtectedOfflineStatusRefusesLostKnownMetadata(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(o.Root); err != nil {
		t.Fatal(err)
	}
	if status, err := m.Status(ctx, o.Scope.MountID); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("lost metadata reported stopped/healthy: %+v %v", status, err)
	}
	if _, err = os.Stat(o.Root); !os.IsNotExist(err) {
		t.Fatal("status initialized missing historical root", err)
	}
}

func TestProtectedOfflineAdmissionPrecedesRuntimeLock(t *testing.T) {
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
	done := make(chan error, 1)
	go func() { _, err := m.Status(limited, o.Scope.MountID); done <- err }()
	// A waiter for the account lock must not already own runtime.lock.
	time.Sleep(30 * time.Millisecond)
	lock, err := privateLock(m.runtimeLockPath(o.Scope.MountID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ok, err := lock.TryLock()
	if err != nil || !ok {
		t.Fatalf("account waiter owns runtime lock: %v %v", ok, err)
	}
	lock.Unlock()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("offline call crossed account exclusion: %v", err)
	}
}

func TestProtectedOfflineStatusUnknownUnstartedMountDoesNotCreateStore(t *testing.T) {
	m, o := historyStoreOwner(t)
	status, err := m.Status(context.Background(), o.Scope.MountID)
	if err != nil || status.Running || status.CloudState != "stopped" {
		t.Fatalf("unstarted mapping changed semantics: %+v %v", status, err)
	}
	if _, err = os.Stat(filepath.Join(o.Root, "store.db")); !os.IsNotExist(err) {
		t.Fatal("status created unstarted Store", err)
	}
}

func TestProtectedOfflineCallbackUsesInheritedOwner(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	limited, cancel := context.WithTimeout(owned, time.Second)
	defer cancel()
	called := false
	err = m.withStore(limited, o.Scope.MountID, "/owned-offline", nil, nil, func(ctx context.Context, s *store.Store) error {
		called = true
		e, err := s.EnsureEntry(ctx, "owned-callback.txt", model.KindFile)
		if err != nil {
			return err
		}
		_, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("callback uses exact owner"))
		return err
	})
	if err != nil || !called {
		t.Fatalf("offline callback lost inherited account owner: called=%v %v", called, err)
	}
}

func TestProtectedOfflineCallbackReceivesNewlyAdmittedOwner(t *testing.T) {
	m, o := historyStoreOwner(t)
	s, err := m.openHistoryStore(context.Background(), o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	// The one-second bound covers the operation under test, not initial
	// creation of its independent durable ownership evidence.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = m.withStore(ctx, o.Scope.MountID, "/new-owned-offline", nil, nil, func(ctx context.Context, s *store.Store) error {
		_, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
		if release != nil {
			release()
		}
		if !errors.Is(err, platform.ErrHistoryProtectionUpgrade) {
			return errors.New("callback did not inherit the operation's new shared owner")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProtectedRemovalWaitsBeforeIntentOrHistoricalCleanup(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "configured", true: "interrupted_cleanup"}[interrupted], func(t *testing.T) {
			m, o := historyStoreOwner(t)
			ctx := context.Background()
			spec, err := m.spec(ctx, o.Scope.MountID)
			if err != nil {
				t.Fatal(err)
			}
			if interrupted {
				s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
				if err != nil {
					t.Fatal(err)
				}
				s.Close()
				if err = atomicJSON(m.removalPath(o.Scope.MountID), removalRecord{Schema: 1, Mount: o.Scope.MountID, Owners: []ownership{o}, Cache: spec.Paths.Cache, Mountpoint: spec.Mount.Mountpoint}); err != nil {
					t.Fatal(err)
				}
				if err = m.updateConfig(ctx, func(c *config.Config) error { c.Mounts = nil; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			release, err := platform.AcquireHistoryProtectionAt(ctx, m.domain, o.Scope.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if err = m.DeleteMount(limited, o.Scope.MountID); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("removal crossed account exclusion: %v", err)
			}
			if _, err = os.Stat(m.ConfigFile() + ".desktop.lock"); !os.IsNotExist(err) {
				t.Fatal("waiting removal touched desktop lock before account admission", err)
			}
			if interrupted {
				if _, err = os.Stat(filepath.Join(o.Root, "store.db")); err != nil {
					t.Fatal("historical cleanup ran before admission", err)
				}
			} else {
				if _, err = m.ResolveMount(ctx, string(o.Scope.MountID)); err != nil {
					t.Fatal("waiting removal changed configuration", err)
				}
			}
		})
	}
}

func TestProtectedOfflineUpgradeRetainsInstallationOwnershipProof(t *testing.T) {
	m, o := historyStoreOwner(t)
	installationGates(m)
	ctx := context.Background()
	s, err := store.Open(o.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(ctx, o.Scope); err != nil {
		t.Fatal(err)
	}
	e, err := s.EnsureEntry(ctx, "before-upgrade.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("pending before offline upgrade")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if status, err := m.Status(ctx, o.Scope.MountID); err != nil || status.Queued != 1 {
		t.Fatal("offline upgrade lost pending source", status, err)
	}
	called := false
	if err = m.WithInstallationLease(ctx, func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("verified offline root became unaccounted at install: called=%v %v", called, err)
	}
}

func TestProtectedOfflineUnboundProfileOnlyTreatsUnknownEmptyRootAsStopped(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(map[bool]string{false: "initial_no_data", true: "known_missing_source"}[known], func(t *testing.T) {
			m, o := historyStoreOwner(t)
			ctx := context.Background()
			if known {
				s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
				if err != nil {
					t.Fatal(err)
				}
				s.Close()
				if err = os.RemoveAll(o.Root); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.updateConfig(ctx, func(c *config.Config) error { c.Profiles[0].IdentityHash = ""; c.Profiles[0].AuthRef = ""; return nil }); err != nil {
				t.Fatal(err)
			}
			status, err := m.Status(ctx, o.Scope.MountID)
			if known {
				if !errors.Is(err, auth.ErrUserMissing) {
					t.Fatalf("unbound historical source falsely treated empty: %+v %v", status, err)
				}
			} else {
				if err != nil || status.Running || status.CloudState != "stopped" {
					t.Fatalf("initial empty mapping lost stopped semantics: %+v %v", status, err)
				}
			}
			if _, err = os.Stat(o.Root); !os.IsNotExist(err) {
				t.Fatal("unbound status created or opened state", err)
			}
		})
	}
}
