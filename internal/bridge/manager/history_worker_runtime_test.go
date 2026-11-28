package manager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/auth"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func protectedRuntimeFactory(m *Manager, runtime *fakeRuntime) workerFactory {
	return func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := store.OpenProtected(ctx, spec.Paths.Root, ownershipFor(m.options.ConfigFile, spec).Scope, m.domain, store.Options{})
		if err != nil {
			return nil, err
		}
		return &workerServices{store: s, runtime: runtime, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}, nil
	}
}

func TestProtectedWorkerStartWaitsBeforeRuntimeAndFactory(t *testing.T) {
	m, id, _, _ := fixture(t, nil)
	ctx := context.Background()
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	m.factory = func(context.Context, mountSpec) (*workerServices, error) { called = true; return nil, ErrUnavailable }
	release, err := platform.AcquireHistoryProtectionAt(ctx, m.domain, spec.Profile.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err = m.RunWorker(limited, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("worker bypassed account admission: %v", err)
	}
	if called {
		t.Fatal("factory ran while account publisher owned exclusion")
	}
	for _, path := range []string{spec.Paths.Root, m.runtimeLockPath(id)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("startup touched local ownership before account admission: %s %v", path, err)
		}
	}
}

func TestProtectedWorkerReadyBindsSourceAndReleasesStartupAdmission(t *testing.T) {
	m, id, runtime, _ := fixture(t, nil)
	ctx := context.Background()
	m.factory = protectedRuntimeFactory(m, runtime)
	// This checks startup ownership, independently of a legitimate background
	// history.Open holding shared admission during cold Git initialization.
	m.options.GitExecutable = filepath.Join(t.TempDir(), "unavailable-git")
	if _, err := m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	w := m.localWorker(id)
	w.mu.Lock()
	s := w.services.store
	w.mu.Unlock()
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := m.historyRootSnapshot(ctx, spec.Profile.IdentityHash)
	if err != nil || len(roots.Roots) != 1 || roots.Roots[0].State != "ready" || roots.Roots[0].Source != p.Source {
		t.Fatalf("worker ready without root handshake: %+v %v", roots, err)
	}
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	owned, release, err := platform.AdmitHistoryProtection(limited, m.domain, spec.Profile.IdentityHash, false)
	if err != nil {
		t.Fatal("startup owner leaked into running service", err)
	}
	defer release()
	req := historyOwnerSnapshotRequest(ownershipFor(m.options.ConfigFile, spec), roots.Instance, p.Source)
	if _, err = m.snapshotHistoryOwner(owned, ownershipFor(m.options.ConfigFile, spec), req); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err = s.EnsureEntry(ctx, "after-start.txt", model.KindFile); err != nil {
		t.Fatal("post-start save reused expired startup owner", err)
	}
}

func TestProtectedWorkerFailedInitialStartCanResumeSameUnexposedIntent(t *testing.T) {
	m, id, runtime, _ := fixture(t, nil)
	ctx := context.Background()
	m.factory = func(context.Context, mountSpec) (*workerServices, error) { return nil, ErrUnavailable }
	if err := m.RunWorker(ctx, id); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := m.historyRootSnapshot(ctx, spec.Profile.IdentityHash)
	if err != nil || len(roots.Roots) != 1 || roots.Roots[0].State != "pending" || !roots.Roots[0].InitialAbsent {
		t.Fatalf("failed first start lost initial absence: %+v %v", roots, err)
	}
	m.factory = protectedRuntimeFactory(m, runtime)
	if _, err = m.Start(ctx, id, true); err != nil {
		t.Fatal("unexposed new root could not resume", err)
	}
	roots, err = m.historyRootSnapshot(ctx, spec.Profile.IdentityHash)
	if err != nil || roots.Roots[0].State != "ready" {
		t.Fatal("retry did not handshake", roots, err)
	}
}

func TestProtectedWorkerRejectsLegacyFactoryWithoutExposingOrLeakingStore(t *testing.T) {
	m, id, _, _ := fixture(t, nil)
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := store.Open(spec.Paths.Root)
		if err != nil {
			return nil, err
		}
		if err = s.BindScope(ctx, ownershipFor(m.options.ConfigFile, spec).Scope); err != nil {
			s.Close()
			return nil, err
		}
		return &workerServices{store: s, runtime: &fakeRuntime{done: make(chan error)}}, nil
	}
	ctx := context.Background()
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := m.RunWorker(limited, id); !errors.Is(err, store.ErrHistoryProtectionRequired) {
		t.Fatalf("legacy writer exposed: %v", err)
	}
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(spec.Paths.Root, "ipc.json")); !os.IsNotExist(err) {
		t.Fatal("rejected legacy endpoint survived", err)
	}
	s, err := store.Open(spec.Paths.Root)
	if err != nil {
		t.Fatal("rejected factory retained Store lock", err)
	}
	s.Close()
	roots, err := m.historyRootSnapshot(ctx, spec.Profile.IdentityHash)
	if err != nil || roots.Roots[0].State != "pending" {
		t.Fatal("legacy Store falsely handshook", roots, err)
	}
}

func TestProtectedWorkerAliasCannotReplaceLiveRootEndpoint(t *testing.T) {
	m, id, _, _ := fixture(t, nil)
	ctx := context.Background()
	if _, err := m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(spec.Paths.Root, "ipc.json"))
	if err != nil {
		t.Fatal(err)
	}
	other, _, _, _ := fixture(t, nil)
	other.domain = m.domain
	c, err := m.LoadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an existing copied legacy config. Normal config.Save correctly
	// refuses sharing private roots, while Load/RunWorker can read old copies.
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(other.ConfigFile(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err = other.RunWorker(limited, id); !errors.Is(err, ErrPending) && !errors.Is(err, store.ErrLocked) {
		t.Fatalf("alias worker unexpectedly started: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(spec.Paths.Root, "ipc.json"))
	if err != nil || string(after) != string(before) {
		t.Fatal("failed alias startup replaced live authenticated endpoint", err)
	}
	if status, err := m.Status(ctx, id); err != nil || !status.Running {
		t.Fatal("original live worker lost control after alias attempt", status, err)
	}
}

func TestProtectedWorkerMissingIdentityStillRequiresLogin(t *testing.T) {
	m, id, _, _ := fixture(t, nil)
	if err := m.updateConfig(context.Background(), func(c *config.Config) error { c.Profiles[0].IdentityHash = ""; c.Profiles[0].AuthRef = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.RunWorker(context.Background(), id); !errors.Is(err, auth.ErrUserMissing) {
		t.Fatalf("unbound worker lost login-required classification: %v", err)
	}
}
