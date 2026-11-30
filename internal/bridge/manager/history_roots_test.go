package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func TestHistoryRootsPersistAcrossConfigsAndNeverRebindSource(t *testing.T) {
	m, o, s := snapshotFixture(t)
	ctx := context.Background()
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.registerHistoryRoot(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision != 1 || len(first.Roots) != 1 || first.Roots[0].Source != "" || first.Roots[0].State != "pending" {
		t.Fatalf("initial handshake missing: %+v", first)
	}
	ready, err := m.bindHistoryRoot(ctx, o, p.Source)
	if err != nil {
		t.Fatal(err)
	}
	if ready.Revision <= first.Revision || ready.Roots[0].Source != p.Source || ready.Roots[0].State != "ready" {
		t.Fatalf("source binding missing: %+v", ready)
	}
	other, _, _, _ := fixture(t, nil)
	other.domain = m.domain
	loaded, err := other.historyRootSnapshot(ctx, o.Scope.IdentityHash)
	if err != nil || !reflect.DeepEqual(loaded, ready) {
		t.Fatalf("config-local root list: %+v %v", loaded, err)
	}
	again, err := other.registerHistoryRoot(ctx, o)
	if err != nil || !reflect.DeepEqual(again, ready) {
		t.Fatalf("registration reset handshake: %+v %v", again, err)
	}
	if _, err = other.bindHistoryRoot(ctx, o, uuid.NewString()); !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatalf("original source rebound: %v", err)
	}
	after, err := m.historyRootSnapshot(ctx, o.Scope.IdentityHash)
	if err != nil || !reflect.DeepEqual(after, ready) {
		t.Fatalf("failed bind changed revision: %+v %v", after, err)
	}
}

func TestHistoryRootsRetainHistoricalAndArchivedMembers(t *testing.T) {
	m, o, s := snapshotFixture(t)
	p, err := s.HistoryProtection(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.registerHistoryRoot(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	old, err := m.bindHistoryRoot(context.Background(), o, p.Source)
	if err != nil {
		t.Fatal(err)
	}
	changed := o
	changed.Root = filepath.Join(filepath.Dir(filepath.Dir(o.Root)), "changed-state", "mounts", string(o.Scope.MountID))
	changed.VFSRoot = filepath.Join(changed.Root, "vfs")
	current, err := m.registerHistoryRoot(context.Background(), changed)
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Roots) != 2 || current.Revision <= old.Revision {
		t.Fatalf("state move erased old root: %+v", current)
	}
	// Losing all metadata in a known root is not permission to reset its source
	// or forget it when the current mount/config is removed or archived.
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(o.Root); err != nil {
		t.Fatal(err)
	}
	current, err = m.registerHistoryRoot(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, root := range current.Roots {
		if root.Owner == o {
			found = true
			if root.Source != p.Source || root.State != "ready" {
				t.Fatalf("known missing root reset: %+v", root)
			}
		}
	}
	if !found {
		t.Fatal("historical missing root disappeared")
	}
}

func TestHistoryRootsSerializeBeforeRegistryLocks(t *testing.T) {
	m, o, _ := snapshotFixture(t)
	ctx := context.Background()
	if _, err := m.registerHistoryRoot(ctx, o); err != nil {
		t.Fatal(err)
	}
	owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	writer, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() { defer close(finished); _, err := m.bindHistoryRoot(writer, o, uuid.NewString()); done <- err }()
	defer func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("registry writer failed to drain")
		}
	}()
	select {
	case err := <-done:
		t.Fatalf("root change crossed account exclusion: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	limited, stop := context.WithTimeout(owned, time.Second)
	defer stop()
	stable, err := m.historyRootSnapshot(limited, o.Scope.IdentityHash)
	if err != nil || stable.Revision != 1 {
		t.Fatalf("waiting writer held registry lock: %+v %v", stable, err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("root change did not resume")
	}
}

func TestHistoryRootsRejectConflictingAliasesAndDuplicateSource(t *testing.T) {
	m, o, _ := snapshotFixture(t)
	ctx := context.Background()
	source := uuid.NewString()
	if _, err := m.registerHistoryRoot(ctx, o); err != nil {
		t.Fatal(err)
	}
	ready, err := m.bindHistoryRoot(ctx, o, source)
	if err != nil {
		t.Fatal(err)
	}
	alias := o
	alias.ConfigFile = filepath.Join(filepath.Dir(o.ConfigFile), "alias.json")
	if _, err = m.registerHistoryRoot(ctx, alias); err != nil {
		t.Fatal(err)
	}
	if _, err = m.bindHistoryRoot(ctx, alias, source); err != nil {
		t.Fatal(err)
	}
	bad := alias
	bad.Scope.FolderToken = "another-root"
	if _, err = m.registerHistoryRoot(ctx, bad); !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatalf("physical root changed scope: %v", err)
	}
	different := o
	different.Scope.MountID = model.MountID(uuid.NewString())
	different.Root = filepath.Join(filepath.Dir(o.Root), string(different.Scope.MountID))
	different.VFSRoot = filepath.Join(different.Root, "vfs")
	if _, err = m.registerHistoryRoot(ctx, different); err != nil {
		t.Fatal(err)
	}
	if _, err = m.bindHistoryRoot(ctx, different, source); !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatalf("source cloned to other root: %v", err)
	}
	if ready.Roots[0].Source != source {
		t.Fatal("earlier snapshot mutated in place")
	}
}

func TestHistoryRootsMissingOrCorruptCatalogueIsNotEmptySuccess(t *testing.T) {
	m, o, _ := snapshotFixture(t)
	ctx := context.Background()
	if _, err := m.historyRootSnapshot(ctx, o.Scope.IdentityHash); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("unknown root inventory accepted: %v", err)
	}
	if _, err := m.registerHistoryRoot(ctx, o); err != nil {
		t.Fatal(err)
	}
	path := m.historyRootCataloguePath(o.Scope.IdentityHash)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.registerHistoryRoot(ctx, o); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("corrupt root list recreated: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != "{" {
		t.Fatal("corrupt catalogue rewritten", err)
	}
	if err = os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.historyRootSnapshot(ctx, o.Scope.IdentityHash); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryRootsMissingKnownCatalogueCannotResetMembership(t *testing.T) {
	for _, missing := range []string{"catalogue", "origin"} {
		t.Run(missing, func(t *testing.T) {
			m, o, _ := snapshotFixture(t)
			ctx := context.Background()
			if _, err := m.registerHistoryRoot(ctx, o); err != nil {
				t.Fatal(err)
			}
			path := m.historyRootCataloguePath(o.Scope.IdentityHash)
			removed := path
			if missing == "origin" {
				removed += ".origin"
			}
			if err := os.Remove(removed); err != nil {
				t.Fatal(err)
			}
			if _, err := m.registerHistoryRoot(ctx, o); !errors.Is(err, ErrHistoryProtectionSnapshot) {
				t.Fatalf("known membership reset after %s loss: %v", missing, err)
			}
			if _, err := os.Stat(removed); !os.IsNotExist(err) {
				t.Fatalf("missing %s recreated: %v", missing, err)
			}
		})
	}
}

func TestHistoryRootsRejectCorruptedAliasSource(t *testing.T) {
	m, o, _ := snapshotFixture(t)
	ctx := context.Background()
	if _, err := m.registerHistoryRoot(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, err := m.bindHistoryRoot(ctx, o, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	alias := o
	alias.ConfigFile = filepath.Join(filepath.Dir(o.ConfigFile), "alias.json")
	c, err := m.registerHistoryRoot(ctx, alias)
	if err != nil {
		t.Fatal(err)
	}
	for i := range c.Roots {
		if c.Roots[i].Owner == alias {
			c.Roots[i].State, c.Roots[i].Source = "ready", uuid.NewString()
		}
	}
	path := m.historyRootCataloguePath(o.Scope.IdentityHash)
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.historyRootSnapshot(ctx, o.Scope.IdentityHash); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("two original sources for one root accepted: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(raw) {
		t.Fatal("corrupted membership rewritten", err)
	}
}

func TestHistoryRootsConcurrentRegistrationPreservesEveryRevision(t *testing.T) {
	m, o, _ := snapshotFixture(t)
	other, _, _, _ := fixture(t, nil)
	other.domain = m.domain
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	want := map[string]string{}
	var wg sync.WaitGroup
	failures := make(chan error, 6)
	for i := 0; i < 6; i++ {
		owner := o
		owner.Scope.MountID = model.MountID(uuid.NewString())
		owner.Root = filepath.Join(filepath.Dir(o.Root), string(owner.Scope.MountID))
		owner.VFSRoot = filepath.Join(owner.Root, "vfs")
		source := uuid.NewString()
		want[owner.Root] = source
		registrar := m
		if i%2 == 1 {
			registrar = other
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			register, stopRegister := context.WithTimeout(ctx, 5*time.Second)
			_, err := registrar.registerHistoryRoot(register, owner)
			stopRegister()
			if err != nil {
				failures <- fmt.Errorf("register original history root: %w", err)
				return
			}
			bind, stopBind := context.WithTimeout(ctx, 5*time.Second)
			defer stopBind()
			if _, err := registrar.bindHistoryRoot(bind, owner, source); err != nil {
				failures <- fmt.Errorf("bind registered history root: %w", err)
			}
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	// The writes have finished. The verification read has its own lifetime.
	cancel()
	verify, stopVerify := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopVerify()
	c, err := other.historyRootSnapshot(verify, o.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Roots) != 6 || c.Revision != 12 {
		t.Fatalf("concurrent registration lost updates: %+v", c)
	}
	for _, root := range c.Roots {
		if root.State != "ready" || root.Source != want[root.Owner.Root] {
			t.Fatalf("wrong original member binding: %+v", root)
		}
	}
}

func TestHistoryRootsBlockedFirstRegistrationDoesNotPublishRoster(t *testing.T) {
	m, o, _ := snapshotFixture(t)
	release, err := platform.AcquireHistoryProtectionAt(context.Background(), m.domain, o.Scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err = m.registerHistoryRoot(ctx, o); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("root appeared before admission: %v", err)
	}
	name := m.historyRootCataloguePath(o.Scope.IdentityHash)
	for _, path := range []string{name, name + ".origin", name + ".lock"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("root catalogue touched before admission: %s %v", path, err)
		}
	}
}
