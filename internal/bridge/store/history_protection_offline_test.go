package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

// Includes bytes, mode and mtime, so a read cannot silently migrate, initialize,
// repair an index, rotate the instance, or create a backup/lock file.
func protectionDiskState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) && path == dir {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		value := info.Mode().String() + "/" + info.ModTime().UTC().Format(time.RFC3339Nano)
		if !d.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				// LockFileEx prevents reading the locked byte on Windows. Keep
				// observing the original lock's metadata, never release its owner
				// merely to hash this test fixture.
				if runtime.GOOS == "windows" && filepath.Base(path) == "worker.lock" && info.Size() == 0 && errors.Is(err, syscall.Errno(33)) {
					out[rel] = value + "/locked-empty"
					return nil
				}
				return err
			}
			h := sha256.Sum256(raw)
			value += "/" + hex.EncodeToString(h[:])
		}
		out[rel] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOfflineHistorySnapshotIsReadOnlyUnderExclusiveProtection(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	e := entry(t, s, "offline.txt")
	_, _ = stage(t, s, e, "accepted pending body")
	req := protectionRequest(dir, sc)
	want, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ExpectedInstance, req.ExpectedSource = want.Instance, want.Protection.Source
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	before := protectionDiskState(t, dir)
	owned, release, err := platform.AdmitHistoryProtection(ctx, domain, sc.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	readCtx, cancel := context.WithTimeout(owned, time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		got, err := ReadHistoryProtectionSnapshot(readCtx, dir, sc, req)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("read%d changed snapshot: %+v %v want %+v", i, got, err, want)
		}
	}
	if after := protectionDiskState(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("offline snapshot changed durable state")
	}
}

func TestOfflineHistorySnapshotCannotReadAnOwnedStore(t *testing.T) {
	s, dir, sc, _ := protectionFixture(t)
	req := protectionRequest(dir, sc)
	snap, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ExpectedSource = snap.Protection.Source
	before := protectionDiskState(t, dir)
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err = ReadHistoryProtectionSnapshot(limited, dir, sc, req); !errors.Is(err, ErrLocked) {
		t.Fatalf("live owner bypassed: %v", err)
	}
	if !reflect.DeepEqual(before, protectionDiskState(t, dir)) {
		t.Fatal("owned Store changed")
	}
}

func TestOfflineHistorySnapshotDoesNotInitializeMissingState(t *testing.T) {
	for _, damage := range []string{"root", "database", "zero_database", "worker_lock"} {
		t.Run(damage, func(t *testing.T) {
			s, dir, sc, _ := protectionFixture(t)
			req := protectionRequest(dir, sc)
			snap, err := s.HistoryProtectionSnapshot(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			req.ExpectedSource = snap.Protection.Source
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "root":
				err = os.RemoveAll(dir)
			case "database":
				err = os.Remove(filepath.Join(dir, "store.db"))
			case "zero_database":
				err = os.WriteFile(filepath.Join(dir, "store.db"), nil, 0600)
			case "worker_lock":
				err = os.Remove(filepath.Join(dir, "worker.lock"))
			}
			if err != nil {
				t.Fatal(err)
			}
			before := protectionDiskState(t, dir)
			if _, err = ReadHistoryProtectionSnapshot(ctx, dir, sc, req); err == nil {
				t.Fatal("missing known state accepted")
			}
			if !reflect.DeepEqual(before, protectionDiskState(t, dir)) {
				t.Fatal("missing state initialized")
			}
		})
	}
}

func TestOfflineHistorySnapshotRejectsLegacyWithoutMigrating(t *testing.T) {
	s, dir, sc := openTest(t)
	req := protectionRequest(dir, sc)
	p, err := s.HistoryProtection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req.ExpectedSource = p.Source
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	before := protectionDiskState(t, dir)
	if _, err = ReadHistoryProtectionSnapshot(ctx, dir, sc, req); !errors.Is(err, ErrHistoryProtectionRequired) {
		t.Fatalf("legacy floor accepted/migrated: %v", err)
	}
	if !reflect.DeepEqual(before, protectionDiskState(t, dir)) {
		t.Fatal("legacy snapshot mutated state")
	}
}

func TestHistorySnapshotChecksExpectedSourceAndIncarnation(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	req := protectionRequest(dir, sc)
	first, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ExpectedSource = uuid.NewString()
	if _, err = s.HistoryProtectionSnapshot(ctx, req); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("wrong source accepted live: %v", err)
	}
	req.ExpectedSource, req.ExpectedInstance = first.Protection.Source, first.Instance
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if _, err = fresh.HistoryProtectionSnapshot(ctx, req); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("old incarnation accepted live: %v", err)
	}
	if err = fresh.Close(); err != nil {
		t.Fatal(err)
	}
	before := protectionDiskState(t, dir)
	if _, err = ReadHistoryProtectionSnapshot(ctx, dir, sc, req); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("old incarnation accepted offline: %v", err)
	}
	req.ExpectedInstance = ""
	req.ExpectedSource = uuid.NewString()
	if _, err = ReadHistoryProtectionSnapshot(ctx, dir, sc, req); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("wrong source accepted offline: %v", err)
	}
	if !reflect.DeepEqual(before, protectionDiskState(t, dir)) {
		t.Fatal("rejected snapshot mutated state")
	}
}

func TestOfflineHistorySnapshotRejectsBrokenProtocolWithoutRepair(t *testing.T) {
	for _, damage := range []string{"seal", "source", "floor", "bucket", "event"} {
		t.Run(damage, func(t *testing.T) {
			s, dir, sc, _ := protectionFixture(t)
			e := entry(t, s, "damaged.txt")
			_, _ = stage(t, s, e, "accepted original")
			req := protectionRequest(dir, sc)
			want, err := s.HistoryProtectionSnapshot(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			req.ExpectedSource = want.Protection.Source
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := bolt.Open(filepath.Join(dir, "store.db"), 0600, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bolt.Tx) error {
				switch damage {
				case "seal":
					return tx.Bucket([]byte("meta")).Put([]byte("history_protection_upgrade"), []byte("{}"))
				case "source":
					return tx.Bucket([]byte("meta")).Put([]byte("history_source"), []byte("invalid"))
				case "floor":
					return tx.Bucket([]byte("meta")).Put([]byte("schema_version"), []byte("5"))
				case "bucket":
					return tx.DeleteBucket([]byte("history_events"))
				case "event":
					return tx.Bucket([]byte("history_events")).Put(historyKey(1), []byte("{"))
				}
				return nil
			})
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			before := protectionDiskState(t, dir)
			if got, err := ReadHistoryProtectionSnapshot(ctx, dir, sc, req); err == nil || got.Revision != 0 {
				t.Fatalf("broken protocol accepted: %+v %v", got, err)
			}
			if !reflect.DeepEqual(before, protectionDiskState(t, dir)) {
				t.Fatal("broken state repaired during snapshot")
			}
		})
	}
}
