package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func removeRootJournal(t *testing.T, name string) {
	t.Helper()
	for _, suffix := range []string{"", ".origin", ".anchor", ".head", ".checkpoints", ".recovery"} {
		if err := os.RemoveAll(name + suffix); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHistoryRootLineageReceiptRequiresOriginalBoundSource(t *testing.T) {
	ctx := context.Background()
	m, owner, s := snapshotFixture(t)
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.registerHistoryRoot(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err = m.bindHistoryRoot(ctx, owner, p.Source); err != nil {
		t.Fatal(err)
	}
	if err = m.ensureHistoryRootSourceReceipt(ctx, owner, uuid.NewString()); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("receipt accepted a different original producer: %v", err)
	}
	if _, err = os.Stat(historyRootSourceReceiptPath(owner.Root)); !os.IsNotExist(err) {
		t.Fatal("wrong producer wrote original source receipt", err)
	}
}

func TestHistoryRootLineageMigratesRewoundOriginalSchemaTwo(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	c, err := m.registerHistoryRoot(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	removeRootJournal(t, name)
	removeRootJournal(t, m.historyRootLineagePath(owner.Scope.IdentityHash))
	c.Schema = 2
	first, err := publishHistoryRootCheckpoint(ctx, name, c, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = publishHistoryRootPair(name, c, first); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := os.ReadFile(name + ".origin")
	if err != nil {
		t.Fatal(err)
	}
	c.Revision++
	c.Roots[0].Source, c.Roots[0].State = uuid.NewString(), "ready"
	second, err := publishHistoryRootCheckpoint(ctx, name, c, first, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = publishHistoryRootPair(name, c, second); err != nil {
		t.Fatal(err)
	}
	latestOld, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, old, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name+".origin", origin, 0600); err != nil {
		t.Fatal(err)
	}
	want := c
	want.Schema = 3
	want.Revision++
	for i := 0; i < 2; i++ {
		got, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("schema2 rewind migration lost original head on read%d: %+v %v", i, got, err)
		}
	}
	j, err := loadHistoryRootJournal(ctx, name, owner.Scope.IdentityHash)
	if err != nil || len(j.Records) != 3 || !bytes.Equal(j.Records[j.Tip].LegacyCatalogue, latestOld) {
		t.Fatal("original latest schema2 bytes or prior chain lost", err)
	}
}

func TestHistoryRootLineageAllMetadataLossCannotReinitializeOriginalSources(t *testing.T) {
	for _, request := range []string{"original_root", "new_config_root"} {
		t.Run(request, func(t *testing.T) {
			ctx := context.Background()
			m, first := historyStoreOwner(t)
			second := first
			second.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "old-other", "mounts", string(first.Scope.MountID))
			second.VFSRoot = filepath.Join(second.Root, "vfs")
			owners := []ownership{first, second}
			databases := map[string][]byte{}
			for _, owner := range owners {
				s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
				if err != nil {
					t.Fatal(err)
				}
				e, err := s.EnsureEntry(ctx, "accepted.txt", model.KindFile)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader(owner.Root)); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(filepath.Join(owner.Root, "store.db"))
				if err != nil {
					t.Fatal(err)
				}
				databases[owner.Root] = raw
			}
			name := m.historyRootCataloguePath(first.Scope.IdentityHash)
			removeRootJournal(t, name)
			removeRootJournal(t, m.historyRootLineagePath(first.Scope.IdentityHash))
			target := first
			if request == "new_config_root" {
				target.ConfigFile = filepath.Join(filepath.Dir(first.ConfigFile), "new-config.json")
				target.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "new-state", "mounts", string(first.Scope.MountID))
				target.VFSRoot = filepath.Join(target.Root, "vfs")
			}
			if s, err := m.openHistoryStore(ctx, target, store.Options{}, true); !errors.Is(err, ErrHistoryProtectionSnapshot) {
				if s != nil {
					s.Close()
				}
				t.Fatalf("lost complete lineage reinitialized membership: %v", err)
			}
			if !historyRootMetadataAbsent(name) || !historyRootMetadataAbsent(m.historyRootLineagePath(first.Scope.IdentityHash)) {
				t.Fatal("unknown complete roster reset after original producer counterevidence")
			}
			for _, owner := range owners {
				raw, err := os.ReadFile(filepath.Join(owner.Root, "store.db"))
				if err != nil || !bytes.Equal(raw, databases[owner.Root]) {
					t.Fatal("refused startup modified original producer", err)
				}
			}
		})
	}
}

func TestHistoryRootLineageMirrorFailurePrecedesPrimaryPublication(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	c, err := m.registerHistoryRoot(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	before, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	j, err := loadHistoryRootJournal(ctx, name, owner.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	var damaged string
	_, err = m.withHistoryRoots(ctx, owner.Scope.IdentityHash, false, func(next *historyRootCatalogue) (bool, error) {
		next.Roots[0].Source, next.Roots[0].State = uuid.NewString(), "ready"
		prepared := *next
		prepared.Revision++
		raw, e := json.Marshal(historyRootCheckpoint{Schema: 1, Previous: j.Tip, Catalogue: prepared})
		if e != nil {
			return false, e
		}
		hash := historyRootDigest(append(raw, '\n'))
		damaged = filepath.Join(m.historyRootLineagePath(owner.Scope.IdentityHash)+".checkpoints", hash+".json")
		if e = os.Mkdir(damaged, 0700); e != nil {
			return false, e
		}
		return true, nil
	})
	if err == nil {
		t.Fatal("failed durable mirror published primary")
	}
	after, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("mirror failure changed primary catalogue", err)
	}
	if err = os.Remove(damaged); err != nil {
		t.Fatal(err)
	}
	afterCatalogue, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
	if err != nil || !reflect.DeepEqual(afterCatalogue, c) {
		t.Fatal("failed mirror altered original intent", err)
	}
}

func TestHistoryRootLineageCopyRechecksOriginalGenesis(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	if _, err := m.registerHistoryRoot(ctx, owner); err != nil {
		t.Fatal(err)
	}
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	j, err := loadHistoryRootJournal(ctx, name, owner.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	var anchor historyRootWitness
	if _, err = readHistoryRootJSON(name+".anchor", &anchor); err != nil {
		t.Fatal(err)
	}
	anchor.Instance = uuid.NewString()
	if err = atomicJSON(name+".anchor", anchor); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(m.domain, "fixture-copy", "roots.json")
	if err = copyHistoryRootJournal(ctx, name, target, j); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("copied genesis no longer belonging to original chain: %v", err)
	}
	if _, err = os.Stat(target + ".head"); !os.IsNotExist(err) {
		t.Fatal("foreign genesis published a ready head", err)
	}
}

func TestHistoryRootLineageCopyRechecksOriginalHead(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	if _, err := m.registerHistoryRoot(ctx, owner); err != nil {
		t.Fatal(err)
	}
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	j, err := loadHistoryRootJournal(ctx, name, owner.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	var head historyRootWitness
	if _, err = readHistoryRootJSON(name+".head", &head); err != nil {
		t.Fatal(err)
	}
	head.Instance = uuid.NewString()
	if err = atomicJSON(name+".head", head); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(m.domain, "fixture-copy", "roots.json")
	if err = copyHistoryRootJournal(ctx, name, target, j); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("copied head no longer belonging to original chain: %v", err)
	}
	if _, err = os.Stat(target + ".head"); !os.IsNotExist(err) {
		t.Fatal("foreign head published a ready copy", err)
	}
}

func TestHistoryRootLineageRejectsDamagedProducerReceipts(t *testing.T) {
	for _, field := range []string{"source", "instance", "genesis", "scope", "unknown_schema"} {
		t.Run(field, func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			r, _, err := readHistoryRootSourceReceipt(owner)
			if err != nil {
				t.Fatal(err)
			}
			switch field {
			case "source":
				r.Source = uuid.NewString()
			case "instance":
				r.Instance = uuid.NewString()
			case "genesis":
				r.Genesis = strings.Repeat("b", 64)
			case "scope":
				r.Scope.FolderToken = "another-scope"
			case "unknown_schema":
				r.Schema = 91
			}
			path := historyRootSourceReceiptPath(owner.Root)
			if err = atomicJSON(path, r); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if s, err = m.openHistoryStore(ctx, owner, store.Options{}, true); !errors.Is(err, ErrHistoryProtectionSnapshot) {
				if s != nil {
					s.Close()
				}
				t.Fatalf("damaged original receipt accepted: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("original damaged receipt was rewritten", err)
			}
		})
	}
}

func TestHistoryRootLineageRewoundMirrorCannotForgetOriginalRecordedOwner(t *testing.T) {
	ctx := context.Background()
	m, first := historyStoreOwner(t)
	name := m.historyRootCataloguePath(first.Scope.IdentityHash)
	mirror := m.historyRootLineagePath(first.Scope.IdentityHash)
	s, err := m.openHistoryStore(ctx, first, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	old, err := loadHistoryRootJournal(ctx, mirror, first.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	oldHead, err := os.ReadFile(mirror + ".head")
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "old-second", "mounts", string(first.Scope.MountID))
	second.VFSRoot = filepath.Join(second.Root, "vfs")
	s, err = m.openHistoryStore(ctx, second, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.EnsureEntry(ctx, "accepted-second.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("original later producer")); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	current, err := loadHistoryRootJournal(ctx, mirror, first.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	for hash := range current.Records {
		if _, ok := old.Records[hash]; !ok {
			if err = os.Remove(filepath.Join(mirror+".checkpoints", hash+".json")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = os.WriteFile(mirror+".head", oldHead, 0600); err != nil {
		t.Fatal(err)
	}
	removeRootJournal(t, name)
	if got, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("rewound mirror forgot original recorded producer: %+v %v", got, err)
	}
	if !historyRootMetadataAbsent(name) {
		t.Fatal("incomplete original coverage republished primary")
	}
}

func TestHistoryRootLineageEnrollsOriginalLegacyOwnerBeforeClaimingCoverage(t *testing.T) {
	ctx := context.Background()
	m, first := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, first, store.Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	legacy := first
	legacy.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "original-legacy", "mounts", string(first.Scope.MountID))
	legacy.VFSRoot = filepath.Join(legacy.Root, "vfs")
	if err = m.recordOwnership(legacy); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(legacy.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(ctx, legacy.Scope); err != nil {
		t.Fatal(err)
	}
	e, err := s.EnsureEntry(ctx, "legacy.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader("accepted original legacy owner"))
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
	c, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash)
	if err != nil || len(c.Roots) != 2 {
		t.Fatalf("original recorded legacy owner omitted from membership: %+v %v", c, err)
	}
	found := false
	for _, r := range c.Roots {
		if r.Owner == legacy {
			found = true
			if r.Source != "" || r.State != "pending" || r.InitialAbsent {
				t.Fatalf("unowned legacy source guessed or missing DB allowed: %+v", r)
			}
		}
	}
	if !found {
		t.Fatal("original legacy owner missing")
	}
	s, err = m.openHistoryStore(ctx, legacy, store.Options{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	after, err := s.HistoryProtection(ctx)
	if err != nil || after.Source != p.Source {
		t.Fatal("legacy source reset during real handshake", after, err)
	}
	jobs, err := s.Pending(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatal("original legacy accepted job changed", jobs, err)
	}
}
