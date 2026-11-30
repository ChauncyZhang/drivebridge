package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

func protectionFixture(t *testing.T) (*Store, string, Scope, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "mount")
	domain := filepath.Join(root, "global")
	sc := testScope()
	s, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir, sc, domain
}
func protectionRequest(dir string, sc Scope) model.HistoryProtectionRequest {
	raw, _ := json.Marshal(sc)
	h := sha256.Sum256(raw)
	return model.HistoryProtectionRequest{ProfileID: sc.ProfileID, MountID: sc.MountID, IdentityHash: sc.IdentityHash, Root: dir, ScopeHash: hex.EncodeToString(h[:]), Fence: uuid.NewString()}
}

func TestProtectedStoreChecksExpectedSourceBeforeAnyUpgradeWrite(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	req := protectionRequest(dir, sc)
	before, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := OpenProtected(ctx, dir, sc, domain, Options{ExpectedHistorySource: uuid.NewString()})
	if wrong != nil {
		wrong.Close()
	}
	if !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("unrelated producer upgraded/opened: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(dir, "store.db"))
	if err != nil || string(after) != string(original) {
		t.Fatal("rejected producer changed DB", err)
	}
	matched, err := OpenProtected(ctx, dir, sc, domain, Options{ExpectedHistorySource: before.Protection.Source})
	if err != nil {
		t.Fatal(err)
	}
	defer matched.Close()
	if got, err := matched.HistoryProtection(ctx); err != nil || got.Source != before.Protection.Source {
		t.Fatal("matched producer changed source", got, err)
	}
}

func TestLegacyStoreOpenCannotIgnoreExpectedHistorySource(t *testing.T) {
	s, dir, _ := openTest(t)
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	opened, err := OpenWithOptions(dir, Options{ExpectedHistorySource: p.Source})
	if opened != nil {
		opened.Close()
	}
	if !errors.Is(err, ErrHistoryProtectionRequired) {
		t.Fatalf("legacy open silently ignored protected source expectation: %v", err)
	}
}

func TestProtectedStoreRefusesChangedProducerSourceBeforeAcceptance(t *testing.T) {
	s, _, _, _ := protectionFixture(t)
	e := entry(t, s, "source-seal.txt")
	e, _ = stage(t, s, e, "original accepted")
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("meta")).Put([]byte("history_source"), []byte(uuid.NewString()))
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("must not be accepted")); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("source changed under open producer: %v", err)
	}
	after, err := s.Entry(ctx, e.ID)
	if err != nil || after.Generation != e.Generation || after.Local != e.Local {
		t.Fatal("source mismatch accepted new generation", after, err)
	}
}
func protectionSchema(t *testing.T, dir string) string {
	t.Helper()
	db, err := bolt.Open(filepath.Join(dir, "store.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err = db.View(func(tx *bolt.Tx) error {
		v = string(tx.Bucket([]byte("meta")).Get([]byte("schema_version")))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return v
}
func upgradeRecord(t *testing.T, s *Store) protectionUpgradeRecord {
	t.Helper()
	var record protectionUpgradeRecord
	if err := s.db.View(func(tx *bolt.Tx) error { return get(tx, "meta", "history_protection_upgrade", &record) }); err != nil {
		t.Fatal(err)
	}
	return record
}
func TestProtectedStoreBacksUpOriginalDataAndMaintainsReaderFloor(t *testing.T) {
	legacy, dir, sc := openTest(t)
	e := entry(t, legacy, "original.txt")
	e, j := stage(t, legacy, e, "accepted original")
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	domain := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-domain")
	s, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if scope, err := s.Scope(ctx); err != nil || scope != sc {
		t.Fatalf("scope changed: %+v %v", scope, err)
	}
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != j.ID || read(t, s, e.Local) != "accepted original" {
		t.Fatal("accepted work lost", pending, err)
	}
	record := upgradeRecord(t, s)
	if record.OriginalAbsent || record.BeforeSchema != 2 || record.Manifest == "" || record.BeforeRevision == 0 {
		t.Fatalf("missing original backup: %+v", record)
	}
	manifestPath := filepath.Join(dir, filepath.FromSlash(record.Manifest))
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(raw)
	if record.ManifestSHA256 != hex.EncodeToString(h[:]) {
		t.Fatal("backup manifest not sealed")
	}
	var manifest AIUpgradeManifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Dir(manifestPath)
	body, err := os.ReadFile(filepath.Join(backup, "blobs", string(e.Local)))
	if err != nil || string(body) != "accepted original" {
		t.Fatalf("backup body %q %v", body, err)
	}
	if protectionSchema(t, backup) != "2" {
		t.Fatal("backup was made after reader floor changed")
	}
	if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("new accepted")); err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(ctx, sc); err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(ctx); err != nil {
		t.Fatal("protected original Store validator rejected current data", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if protectionSchema(t, dir) != "6" {
		t.Fatal("later writes lowered reader floor")
	}
	if old, err := Open(dir); err == nil {
		old.Close()
		t.Fatal("unprotected API reopened protected data")
	}
}
func TestProtectedStoreNewRootAndScopePreflight(t *testing.T) {
	t.Run("new-root-absence", func(t *testing.T) {
		s, _, _, _ := protectionFixture(t)
		r := upgradeRecord(t, s)
		if !r.OriginalAbsent || r.Manifest != "" {
			t.Fatalf("invented old data: %+v", r)
		}
	})
	t.Run("wait-before-creating-root", func(t *testing.T) {
		root, _ := filepath.EvalSymlinks(t.TempDir())
		dir := filepath.Join(root, "new")
		domain := filepath.Join(root, "global")
		sc := testScope()
		release, err := platform.AcquireHistoryProtectionAt(ctx, domain, sc.IdentityHash, false)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		blocked, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		s, err := OpenProtected(blocked, dir, sc, domain, Options{})
		if s != nil {
			s.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("open did not wait", err)
		}
		if _, err = os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatal("root changed before admission", err)
		}
	})
	for _, field := range []string{"identity", "profile", "mount", "remote", "folder"} {
		t.Run("wrong-"+field, func(t *testing.T) {
			old, dir, sc := openTest(t)
			old.Close()
			bad := sc
			switch field {
			case "identity":
				bad.IdentityHash = "another"
			case "profile":
				bad.ProfileID = model.ProfileID(uuid.NewString())
			case "mount":
				bad.MountID = model.MountID(uuid.NewString())
			case "remote":
				bad.RemoteID = model.RemoteID(uuid.NewString())
			case "folder":
				bad.FolderToken = "other-root"
			}
			s, err := OpenProtected(ctx, dir, bad, filepath.Join(filepath.Dir(dir), uuid.NewString()), Options{})
			if s != nil {
				s.Close()
			}
			if !errors.Is(err, model.ErrIdentityChanged) {
				t.Fatalf("foreign scope: %v", err)
			}
			if protectionSchema(t, dir) != "2" {
				t.Fatal("foreign scope changed floor")
			}
			if _, err = os.Stat(filepath.Join(dir, "upgrades")); !os.IsNotExist(err) {
				t.Fatal("backup made before scope validation", err)
			}
		})
	}
}
func TestProtectedStoreSnapshotIsReadOnlyBoundAndMonotonic(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	e := entry(t, s, "data.txt")
	_, j := stage(t, s, e, "pending")
	req := protectionRequest(dir, sc)
	before, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if before.SchemaVersion != 1 || before.Revision == 0 || before.Instance == "" || before.Root != dir || before.ScopeHash != req.ScopeHash || before.Fence != req.Fence || before.ProfileID != sc.ProfileID || before.MountID != sc.MountID || before.IdentityHash != sc.IdentityHash || len(before.Protection.Versions) == 0 {
		t.Fatalf("unbound snapshot %+v", before)
	}
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, sc.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	again, err := s.HistoryProtectionSnapshot(readCtx, req)
	cancel()
	release()
	if err != nil || again.Revision != before.Revision || again.Instance != before.Instance {
		t.Fatal("snapshot re-entered writer admission or mutated db", again, err)
	}
	rejected := errors.New("rollback")
	if err = s.update(ctx, func(tx *bolt.Tx) error {
		if err := tx.Bucket([]byte("meta")).Put([]byte("rollback-probe"), []byte("not accepted")); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	after, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil || after.Revision != before.Revision {
		t.Fatal("rollback advanced accepted revision", after, err)
	}
	if _, _, err = s.Prepare(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	after, err = s.HistoryProtectionSnapshot(ctx, req)
	if err != nil || after.Revision <= before.Revision {
		t.Fatal("original direct transaction not fenced by revision", after, err)
	}
	oldInstance := after.Instance
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	req.ExpectedInstance = oldInstance
	if _, err = s.HistoryProtectionSnapshot(ctx, req); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatal("stale instance accepted", err)
	}
	req.ExpectedInstance = ""
	fresh, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil || fresh.Instance == oldInstance || fresh.Revision <= after.Revision {
		t.Fatal("restart lost revision/instance fence", fresh, err)
	}
}
func TestProtectedStoreRejectsForeignSnapshotRequests(t *testing.T) {
	s, dir, sc, _ := protectionFixture(t)
	base := protectionRequest(dir, sc)
	for _, field := range []string{"profile", "mount", "identity", "root", "scope", "fence"} {
		t.Run(field, func(t *testing.T) {
			req := base
			switch field {
			case "profile":
				req.ProfileID = model.ProfileID(uuid.NewString())
			case "mount":
				req.MountID = model.MountID(uuid.NewString())
			case "identity":
				req.IdentityHash = "other"
			case "root":
				req.Root = filepath.Join(dir, "other")
			case "scope":
				req.ScopeHash = strings.Repeat("a", 64)
			case "fence":
				req.Fence = "not-a-fence"
			}
			if _, err := s.HistoryProtectionSnapshot(ctx, req); err == nil {
				t.Fatal("foreign/invalid snapshot request accepted")
			}
		})
	}
	old, oldDir, oldScope := openTest(t)
	if _, err := old.HistoryProtectionSnapshot(ctx, protectionRequest(oldDir, oldScope)); !errors.Is(err, ErrHistoryProtectionRequired) {
		t.Fatal("legacy store claimed protection protocol", err)
	}
}
func TestProtectedStoreAllTransactionEntrypointsWaitBeforeStoreLock(t *testing.T) {
	for _, op := range []string{"stage", "prepare", "gc", "evict", "failure-index", "bind", "ai-backup"} {
		t.Run(op, func(t *testing.T) {
			s, dir, sc, domain := protectionFixture(t)
			e := entry(t, s, "file.txt")
			_, j := stage(t, s, e, "pending")
			before, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(dir, sc))
			if err != nil {
				t.Fatal(err)
			}
			release, err := platform.AcquireHistoryProtectionAt(ctx, domain, sc.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			blocked, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			run := func() error {
				switch op {
				case "stage":
					_, _, err := s.Stage(blocked, e.ID, nil, strings.NewReader("new"))
					return err
				case "prepare":
					_, _, err := s.Prepare(blocked, j.ID)
					return err
				case "gc":
					_, err := s.GC(blocked, GCOptions{})
					return err
				case "evict":
					_, err := s.EvictCleanEntry(blocked, e.ID, e.Generation)
					return err
				case "failure-index":
					_, err := s.AIFailuresPage(blocked, model.AIFailurePageRequest{MountID: sc.MountID, Limit: 10})
					return err
				case "bind":
					return s.BindScope(blocked, sc)
				case "ai-backup":
					return s.EnsureAIUpgradeBackup(blocked)
				}
				panic(op)
			}
			done := make(chan error, 1)
			go func() { done <- run() }()
			finished := false
			defer func() {
				cancel()
				if !finished {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("mutation did not drain")
					}
				}
			}()
			for i := 0; i < 5; i++ {
				select {
				case err := <-done:
					finished = true
					t.Fatalf("%s bypassed held coordinator: %v", op, err)
				case <-time.After(20 * time.Millisecond):
				}
				// Check while the producer is actually pending, not after its timeout.
				check, cancelCheck := context.WithTimeout(ctx, 100*time.Millisecond)
				now, err := s.HistoryProtectionSnapshot(check, protectionRequest(dir, sc))
				cancelCheck()
				if err != nil || now.Revision != before.Revision {
					t.Fatal("waiting mutation held Store lock or committed", now, err)
				}
			}
			select {
			case err := <-done:
				finished = true
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s crossed coordinator: %v", op, err)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked operation did not honor deadline")
			}

		})
	}
}

type protectionFaultIO struct{ nativeIO }

func (protectionFaultIO) SyncFile(*os.File) error { return errors.New("injected backup sync failure") }
func TestProtectedStoreBackupFailureDoesNotCommitFloor(t *testing.T) {
	s, dir, sc := openTest(t)
	e := entry(t, s, "data.txt")
	_, _ = stage(t, s, e, "original")
	s.Close()
	_, err := OpenProtected(ctx, dir, sc, filepath.Join(filepath.Dir(dir), uuid.NewString()), Options{IO: protectionFaultIO{}})
	if err == nil {
		t.Fatal("backup failure accepted")
	}
	if protectionSchema(t, dir) != "2" {
		t.Fatal("floor committed without durable backup")
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err = reopened.BindScope(ctx, sc); err != nil {
		t.Fatal(err)
	}
	pending, err := reopened.Pending(ctx)
	if err != nil || len(pending) != 1 || read(t, reopened, pending[0].Local) != "original" {
		t.Fatal("original work changed", err)
	}
}
func TestProtectedStoreUnknownSchemaNeverCreatesBackupOrMutatesDB(t *testing.T) {
	s, dir, sc := openTest(t)
	if err := s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("meta")).Put([]byte("schema_version"), []byte("777")) }); err != nil {
		t.Fatal(err)
	}
	s.Close()
	before, err := os.ReadFile(filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := OpenProtected(ctx, dir, sc, filepath.Join(filepath.Dir(dir), uuid.NewString()), Options{}); err == nil {
		p.Close()
		t.Fatal("unknown schema accepted")
	}
	after, err := os.ReadFile(filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	a, b := sha256.Sum256(before), sha256.Sum256(after)
	if a != b {
		t.Fatal("unknown DB was changed")
	}
	if _, err = os.Stat(filepath.Join(dir, "upgrades")); !os.IsNotExist(err) {
		t.Fatal("unknown data backed up as accepted scope", err)
	}
}
func TestProtectedStoreRestartRejectsDamagedOrMissingBackup(t *testing.T) {
	for _, variant := range []string{"missing-manifest", "damaged-manifest", "missing-body", "damaged-body"} {
		t.Run(variant, func(t *testing.T) {
			old, dir, sc := openTest(t)
			e := entry(t, old, "data.txt")
			e, _ = stage(t, old, e, "original")
			old.Close()
			domain := filepath.Join(filepath.Dir(dir), uuid.NewString())
			s, err := OpenProtected(ctx, dir, sc, domain, Options{})
			if err != nil {
				t.Fatal(err)
			}
			record := upgradeRecord(t, s)
			s.Close()
			manifest := filepath.Join(dir, filepath.FromSlash(record.Manifest))
			body := filepath.Join(filepath.Dir(manifest), "blobs", string(e.Local))
			switch variant {
			case "missing-manifest":
				err = os.Remove(manifest)
			case "damaged-manifest":
				err = os.WriteFile(manifest, []byte("corrupted manifest"), 0600)
			case "missing-body":
				err = os.Remove(body)
			case "damaged-body":
				err = os.WriteFile(body, []byte("corrupt!"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if next, err := OpenProtected(ctx, dir, sc, domain, Options{}); err == nil {
				next.Close()
				t.Fatal("damaged baseline backup accepted")
			}
			if protectionSchema(t, dir) != "6" {
				t.Fatal("damaged backup caused a downgrade")
			}
		})
	}
}
func TestProtectedStoreAIBaselineBackupRemainsSelfContained(t *testing.T) {
	old, dir, sc := openTest(t)
	e := entry(t, old, "original.txt")
	e, _ = stage(t, old, e, "before protocol")
	old.Close()
	domain := filepath.Join(filepath.Dir(dir), uuid.NewString())
	s, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("before AI")); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(filepath.Dir(dir), uuid.NewString())
	if _, err = s.BackupAIUpgrade(ctx, dest); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-unavailable"); err != nil {
		t.Fatal(err)
	}
	// Reopen only the self-contained copy, with no access to the original root.
	copy, err := OpenProtected(ctx, dest, sc, domain, Options{})
	if err != nil {
		t.Fatal("AI backup depends on external protected-baseline files", err)
	}
	defer copy.Close()
	current, err := copy.Entry(ctx, e.ID)
	if err != nil || read(t, copy, current.Local) != "before AI" {
		t.Fatal("AI backup lost current accepted bytes", err)
	}
}

func TestProtectedStoreBackupHonorsSpaceAdmissionBeforeFloor(t *testing.T) {
	s, dir, sc := openTest(t)
	e := entry(t, s, "file.txt")
	_, _ = stage(t, s, e, "original")
	s.Close()
	next, err := OpenProtected(ctx, dir, sc, filepath.Join(filepath.Dir(dir), uuid.NewString()), Options{SpacePolicy: func(context.Context, string, int64) error { return ErrSpace }})
	if next != nil {
		next.Close()
	}
	if !errors.Is(err, ErrSpace) {
		t.Fatalf("backup ignored storage admission: %v", err)
	}
	if protectionSchema(t, dir) != "2" {
		t.Fatal("storage rejection changed original protocol")
	}
}
func TestProtectedStoreEarlySnapshotCannotHideLaterAcceptedReference(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	e := entry(t, s, "file.txt")
	e, _ = stage(t, s, e, "first")
	req := protectionRequest(dir, sc)
	early, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	e, _ = stage(t, s, e, "later accepted")
	later, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil || later.Instance != early.Instance || later.Revision <= early.Revision {
		t.Fatal("new reference did not invalidate early snapshot", later, err)
	}
	events, err := s.HistoryEvents(ctx, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	latest := events[len(events)-1]
	if latest.Bodies["local"] != e.Local {
		t.Fatal("independent original event does not identify new content")
	}
	contains := func(p model.HistoryProtection, id string) bool {
		for _, v := range p.Versions {
			if v == id {
				return true
			}
		}
		return false
	}
	if contains(early.Protection, latest.ID) || !contains(later.Protection, latest.ID) {
		t.Fatal("late accepted reference absent from later snapshot")
	}
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, sc.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	blocked, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, _, err = s.Stage(blocked, e.ID, nil, strings.NewReader("not yet admitted"))
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("reference crossed publication barrier", err)
	}
	stable, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil || stable.Revision != later.Revision {
		t.Fatal("failed admission changed original snapshot", stable, err)
	}
	release()
	_, _ = stage(t, s, e, "admitted after publication")
	resumed, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil || resumed.Revision <= stable.Revision {
		t.Fatal("writer did not resume with new original revision", resumed, err)
	}
}

func TestProtectedStoreRejectsRewoundFloorWithCommittedSeal(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	e := entry(t, s, "file.txt")
	_, _ = stage(t, s, e, "accepted")
	s.Close()
	db, err := bolt.Open(filepath.Join(dir, "store.db"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Corruption injection only: this is not claimed as old-source provenance.
	err = db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("meta")).Put([]byte("schema_version"), []byte("5")) })
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	next, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if next != nil {
		next.Close()
	}
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("committed seal silently overwritten after floor rewind: %v", err)
	}
	if _, err = os.Stat(filepath.Join(dir, "upgrades")); !os.IsNotExist(err) {
		t.Fatal("rewound record created a replacement baseline", err)
	}
}

func TestProtectedStoreMigrationPreservesAcceptedAIReceiptCancelAndUnknownJob(t *testing.T) {
	old, dir, sc := openTest(t)
	en, err := old.EnsureEntry(ctx, "new-document.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	en, original := stage(t, old, en, "# original\n")
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := old.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	if err != nil || string(bundle) != codec.Ref().ID {
		t.Fatal("invalid codec fixture", err)
	}
	if err = old.PinAIBundle(ctx, "task:migration", codec.Ref()); err != nil {
		t.Fatal(err)
	}
	desired, err := old.PutBlob(ctx, strings.NewReader("# original\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	expected := model.AIExpected{Target: model.AITarget{MountID: sc.MountID, EntryID: en.ID, JobID: original.ID}, Generation: en.Generation, IdentityDigest: sc.IdentityHash, InputHash: string(en.Local), Bundle: codec.Ref(), PolicyRevision: 1}
	validation := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: desired, CandidateHash: string(desired), Expected: expected, Phase: "pre_create", ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if err = old.SaveAIValidation(ctx, validation); err != nil {
		t.Fatal(err)
	}
	if err = old.SetAIPolicy(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	apply := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: string(desired), Expected: expected}
	receipt, err := old.StageAI(ctx, model.AIStageRequest{Apply: apply, Bundle: codec.Ref()})
	if err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, _, err = old.Prepare(bounded, receipt.JobID); err != nil {
		t.Fatal(err)
	}
	if err = old.MarkUnknown(ctx, receipt.JobID); err != nil {
		t.Fatal(err)
	}
	if err = old.CancelAIRequest(ctx, receipt.RequestID); err != nil {
		t.Fatal(err)
	}
	var oldBackup string
	if err = old.view(ctx, func(tx *bolt.Tx) error {
		oldBackup = string(tx.Bucket([]byte("meta")).Get([]byte("ai_upgrade_backup")))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old.Close()
	domain := filepath.Join(filepath.Dir(dir), uuid.NewString())
	next, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if r := upgradeRecord(t, next); r.BeforeSchema != 5 {
		t.Fatal("AI schema not captured before migration", r)
	}
	got, err := next.AIReceipt(ctx, receipt.RequestID)
	if err != nil || got != receipt {
		t.Fatal("accepted receipt changed", got, err)
	}
	request, canceled, err := next.AIJobRequest(ctx, receipt.JobID)
	if err != nil || request != receipt.RequestID || !canceled {
		t.Fatal("cancel/request binding lost", request, canceled, err)
	}
	job, err := next.Job(ctx, receipt.JobID)
	if err != nil || job.State != model.StatusAwaitingVerification || job.Generation != receipt.Generation || job.Local != desired || job.Bundle != codec.Ref() {
		t.Fatal("unknown original job changed or replayed", job, err)
	}
	if _, _, err = next.Prepare(ctx, receipt.JobID); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("unknown mutation became replayable", err)
	}
	input, err := next.AIOriginalInput(ctx, receipt.RequestID)
	if err != nil || input != en.Local || read(t, next, input) != "# original\n" {
		t.Fatal("compensation preimage lost", err)
	}
	pinned, err := next.AIBundle(ctx, "job:"+string(receipt.JobID))
	if err != nil || pinned != codec.Ref() {
		t.Fatal("accepted codec pin lost", pinned, err)
	}
	if err = next.view(ctx, func(tx *bolt.Tx) error {
		if string(tx.Bucket([]byte("meta")).Get([]byte("ai_upgrade_backup"))) != oldBackup {
			return ErrIntegrity
		}
		return nil
	}); err != nil {
		t.Fatal("prior AI backup marker overwritten", err)
	}
}

func TestProtectedStoreSnapshotRejectsMissingProtocolMetadataWithoutPanic(t *testing.T) {
	s, dir, sc, _ := protectionFixture(t)
	if err := s.db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("meta")) }); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("damaged protocol metadata panicked instead of refusing snapshot: %v", p)
		}
	}()
	if _, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(dir, sc)); !errors.Is(err, ErrIntegrity) {
		t.Fatal("damaged protocol metadata accepted", err)
	}
}

func TestProtectedStoreMutationsRefuseMissingProtocolSeal(t *testing.T) {
	for _, op := range []string{"stage", "prepare", "gc", "evict", "failure-index", "bind", "ai-backup"} {
		t.Run(op, func(t *testing.T) {
			s, _, sc, _ := protectionFixture(t)
			e := entry(t, s, "file.txt")
			_, j := stage(t, s, e, "accepted")
			if err := s.db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("meta")) }); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s panicked on damaged protocol instead of refusing: %v", op, p)
				}
			}()
			var err error
			switch op {
			case "stage":
				_, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("new"))
			case "prepare":
				_, _, err = s.Prepare(ctx, j.ID)
			case "gc":
				_, err = s.GC(ctx, GCOptions{})
			case "evict":
				_, err = s.EvictCleanEntry(ctx, e.ID, e.Generation)
			case "failure-index":
				_, err = s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, Limit: 10})
			case "bind":
				err = s.BindScope(ctx, sc)
			case "ai-backup":
				err = s.EnsureAIUpgradeBackup(ctx)
			}
			if !errors.Is(err, ErrIntegrity) {
				t.Fatalf("%s did not refuse missing committed seal: %v", op, err)
			}
		})
	}
}

func TestProtectedStoreMissingDatabaseWithDurableFootprintIsNotANewRoot(t *testing.T) {
	for _, variant := range []string{"accepted-blobs", "metadata-backup"} {
		t.Run(variant, func(t *testing.T) {
			old, dir, sc := openTest(t)
			var local model.BlobID
			if variant == "accepted-blobs" {
				e := entry(t, old, "data.txt")
				e, _ = stage(t, old, e, "accepted original")
				local = e.Local
			} else {
				entry(t, old, "metadata-only.txt")
				if err := old.EnsureAIUpgradeBackup(ctx); err != nil {
					t.Fatal(err)
				}
			}
			old.Close()
			if err := os.Remove(filepath.Join(dir, "store.db")); err != nil {
				t.Fatal(err)
			}
			next, err := OpenProtected(ctx, dir, sc, filepath.Join(filepath.Dir(dir), uuid.NewString()), Options{})
			if next != nil {
				next.Close()
			}
			if !errors.Is(err, ErrIntegrity) {
				t.Fatalf("missing original database silently adopted as new: %v", err)
			}
			if _, err = os.Lstat(filepath.Join(dir, "store.db")); !os.IsNotExist(err) {
				t.Fatal("created replacement metadata over original data footprint", err)
			}
			if local != "" {
				body, err := os.ReadFile(filepath.Join(dir, "blobs", string(local)))
				if err != nil || string(body) != "accepted original" {
					t.Fatal("original bytes changed", err)
				}
			}
		})
	}
}

func TestProtectedStoreEmptyDatabaseWithDurableBlobsIsNotInitialized(t *testing.T) {
	for _, api := range []string{"protected", "legacy"} {
		t.Run(api, func(t *testing.T) {
			old, dir, sc := openTest(t)
			e := entry(t, old, "accepted.txt")
			_, _ = stage(t, old, e, "accepted original")
			old.Close()
			if err := os.Truncate(filepath.Join(dir, "store.db"), 0); err != nil {
				t.Fatal(err)
			}
			var next *Store
			var err error
			if api == "protected" {
				next, err = OpenProtected(ctx, dir, sc, filepath.Join(filepath.Dir(dir), uuid.NewString()), Options{})
			} else {
				next, err = Open(dir)
			}
			if next != nil {
				next.Close()
			}
			if !errors.Is(err, ErrIntegrity) {
				t.Fatalf("empty original db initialized as new: %v", err)
			}
			info, err := os.Stat(filepath.Join(dir, "store.db"))
			if err != nil || info.Size() != 0 {
				t.Fatal("rewrote damaged database before preserving evidence", err)
			}
		})
	}
}
