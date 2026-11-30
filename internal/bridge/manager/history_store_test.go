package manager

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func historyStoreOwner(t *testing.T) (*Manager, ownership) {
	t.Helper()
	m, id, _, _ := fixture(t, nil)
	spec, err := m.spec(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m, ownershipFor(m.options.ConfigFile, spec)
}

func TestHistoryStoreOpenHandshakesBeforeReturningAndPreservesSource(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.historyRootSnapshot(ctx, o.Scope.IdentityHash)
	if err != nil || len(c.Roots) != 1 || c.Roots[0].State != "ready" || c.Roots[0].Source != p.Source || !c.Roots[0].InitialAbsent {
		t.Fatalf("Store exposed without original handshake: %+v %v", c, err)
	}
	e, err := s.EnsureEntry(ctx, "accepted.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	e, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader("accepted before restart"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	after, err := s.HistoryProtection(ctx)
	if err != nil || after.Source != p.Source {
		t.Fatal("original producer source changed", after, err)
	}
	jobs, err := s.Pending(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatal("accepted queue lost", jobs, err)
	}
	body, err := s.ReadBlob(ctx, e.Local)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(raw) != "accepted before restart" {
		t.Fatal("accepted body changed", string(raw), err)
	}
}

func TestHistoryStoreOpenUpgradesOriginalLegacyProducer(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := store.Open(o.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(ctx, o.Scope); err != nil {
		t.Fatal(err)
	}
	e, err := s.EnsureEntry(ctx, "legacy.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader("original legacy queue"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = m.openHistoryStore(ctx, o, store.Options{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := m.historyRootSnapshot(ctx, o.Scope.IdentityHash)
	if err != nil || c.Roots[0].InitialAbsent || c.Roots[0].Source != p.Source {
		t.Fatal("legacy source adopted incorrectly", c, err)
	}
	jobs, err := s.Pending(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatal("legacy queue lost", jobs, err)
	}
	if _, err = store.Open(o.Root); !errors.Is(err, store.ErrLocked) {
		t.Fatal("worker ownership not retained", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if old, err := store.Open(o.Root); err == nil {
		old.Close()
		t.Fatal("legacy writer reopened upgraded producer")
	}
}

func TestHistoryStoreOpenNeverRecreatesReadyMetadataOnlyRoot(t *testing.T) {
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
	for _, create := range []bool{false, true} {
		if reopened, err := m.openHistoryStore(ctx, o, store.Options{}, create); !errors.Is(err, ErrHistoryProtectionSnapshot) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("known root recreated, create=%v: %v", create, err)
		}
		if _, err := os.Stat(o.Root); !os.IsNotExist(err) {
			t.Fatalf("known absent root touched: %v", err)
		}
	}
}

func TestHistoryStoreOpenKeepsOriginalPendingAbsenceMeaning(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "new_initial_intent", true: "lost_existing_pending"}[existing], func(t *testing.T) {
			m, o := historyStoreOwner(t)
			ctx := context.Background()
			if existing {
				s, err := store.Open(o.Root)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.BindScope(ctx, o.Scope); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			c, err := m.registerHistoryRoot(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			if c.Roots[0].InitialAbsent == existing {
				t.Fatal("initial DB absence not recorded")
			}
			if existing {
				if err = os.RemoveAll(o.Root); err != nil {
					t.Fatal(err)
				}
			}
			s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
			if existing {
				if s != nil {
					s.Close()
				}
				if !errors.Is(err, ErrHistoryProtectionSnapshot) {
					t.Fatalf("lost pending legacy producer initialized: %v", err)
				}
				if _, err = os.Stat(o.Root); !os.IsNotExist(err) {
					t.Fatal("missing historical root touched", err)
				}
			} else {
				if err != nil {
					t.Fatal("new unexposed intent cannot resume", err)
				}
				s.Close()
			}
		})
	}
}

func TestHistoryStoreOpenRefusesMissingHistoricalOwnerBeforeRegistration(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	spec, err := m.spec(ctx, o.Scope.MountID)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.recordOwner(spec); err != nil {
		t.Fatal(err)
	}
	if s, err := m.openHistoryStore(ctx, o, store.Options{}, true); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("known old owner initialized after metadata loss: %v", err)
	}
	if _, err = os.Stat(filepath.Join(o.Root, "store.db")); !os.IsNotExist(err) {
		t.Fatal("missing historical DB initialized", err)
	}
}

func TestHistoryStoreOpenClosesProducerWhenSourceHandshakeIsRejected(t *testing.T) {
	m, o := historyStoreOwner(t)
	ctx := context.Background()
	s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	other := o
	other.Root = filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(o.Root))), "clone-state", "mounts", string(o.Scope.MountID))
	other.VFSRoot = filepath.Join(other.Root, "vfs")
	if err = os.CopyFS(other.Root, os.DirFS(o.Root)); err != nil {
		t.Fatal(err)
	}
	rejected, err := m.openHistoryStore(ctx, other, store.Options{}, false)
	if rejected != nil || !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("duplicate source accepted: %v %v", rejected, err)
	}
	probe, err := store.OpenProtected(ctx, other.Root, other.Scope, m.domain, store.Options{})
	if err != nil {
		t.Fatal("failed handshake leaked original Store owner", err)
	}
	probe.Close()
}
