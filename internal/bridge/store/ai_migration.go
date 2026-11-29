package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

type AIUpgradeManifest struct {
	SchemaVersion int               `json:"schema_version"`
	CreatedAt     time.Time         `json:"created_at"`
	Files         map[string]string `json:"files"`
}

// BackupAIUpgrade creates a never-overwritten, self-contained recovery point.
// The owning worker invokes it once under its lifecycle/quiescence admission,
// before enabling versioned AI writes, never from foreground save/fsync.
func (s *Store) BackupAIUpgrade(ctx context.Context, destination string) (manifest AIUpgradeManifest, err error) {
	ctx, admission, err := s.AdmitHistoryReferences(ctx)
	if err != nil {
		return manifest, err
	}
	defer admission()
	if !filepath.IsAbs(destination) {
		return manifest, fmt.Errorf("absolute backup destination required")
	}
	if err = platform.CheckNoSymlinks(destination); err != nil {
		return
	}
	if err = platform.EnsurePrivateDir(filepath.Dir(destination)); err != nil {
		return
	}
	if err = os.Mkdir(destination, 0700); err != nil {
		return
	}
	// This call owns the newly created directory; incomplete copies cannot
	// accumulate across lifecycle retries.
	defer func() {
		if err != nil {
			_ = os.RemoveAll(destination)
		}
	}()
	// Missing manifest denotes an interrupted backup. Never reuse the directory.
	if err = platform.SecurePrivate(destination, true); err != nil {
		return
	}
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	if !s.bound {
		return manifest, ErrUnbound
	}
	if s.closed {
		return manifest, bolt.ErrDatabaseNotOpen
	}
	manifest = AIUpgradeManifest{SchemaVersion: 1, CreatedAt: time.Now().UTC(), Files: map[string]string{}}
	var backupWritten int64
	var backupWriteErr error
	write := func(rel string, copyBody func(io.Writer) error) error {
		if er := ctx.Err(); er != nil {
			return er
		}
		path := filepath.Join(destination, rel)
		if er := platform.EnsurePrivateDir(filepath.Dir(path)); er != nil {
			return er
		}
		f, er := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if er != nil {
			return er
		}
		h := sha256.New()
		er = copyBody(aiBackupSpaceWriter{ctx: ctx, store: s, writer: io.MultiWriter(f, h), written: &backupWritten, failure: &backupWriteErr})
		er = errors.Join(er, backupWriteErr)
		if er == nil {
			er = s.io.SyncFile(f)
		}
		closeErr := f.Close()
		if er == nil {
			er = closeErr
		}
		if er == nil {
			er = s.io.SyncDir(filepath.Dir(path))
			if er == nil {
				manifest.Files[filepath.ToSlash(rel)] = hex.EncodeToString(h.Sum(nil))
			}
		}
		return er
	}
	snapshot, beginErr := s.db.Begin(false)
	if beginErr != nil {
		return manifest, beginErr
	}
	defer snapshot.Rollback()

	if s.protection != nil && s.protection.upgrade.SchemaVersion != 0 {
		if err = s.checkProtectionTx(snapshot); err != nil {
			return manifest, err
		}
	}
	var protectedAnchor *protectionUpgradeRecord
	if meta := snapshot.Bucket([]byte("meta")); meta != nil && protectedStoreSchema(string(meta.Get([]byte("schema_version")))) {
		protectedAnchor = &protectionUpgradeRecord{}
		if err = get(snapshot, "meta", "history_protection_upgrade", protectedAnchor); err != nil {
			return manifest, err
		}
	}
	var files []os.DirEntry
	files, err = os.ReadDir(filepath.Join(s.dir, "blobs"))
	if err != nil {
		return
	}
	// The database copy and blob set describe the same instant. Immutable blobs
	// are leased against GC, allowing ordinary saves while large bodies copy.
	var leased []model.BlobID
	for _, entry := range files {
		if blobName.MatchString(entry.Name()) {
			id := model.BlobID(entry.Name())
			s.leases[id]++
			leased = append(leased, id)
		}
	}
	locked = false
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, id := range leased {
			s.leases[id]--
			if s.leases[id] == 0 {
				delete(s.leases, id)
			}
		}
	}()
	err = write("store.db", func(w io.Writer) error {
		_, er := snapshot.WriteTo(w)
		closeErr := snapshot.Rollback()
		if er != nil {
			return er
		}
		return closeErr
	})
	if err != nil {
		return
	}
	for _, entry := range files {
		if !blobName.MatchString(entry.Name()) {
			continue
		}
		if err = platform.CheckNoSymlinks(filepath.Join(s.dir, "blobs", entry.Name())); err != nil {
			return
		}
		err = write(filepath.Join("blobs", entry.Name()), func(w io.Writer) error {
			f, er := os.Open(filepath.Join(s.dir, "blobs", entry.Name()))
			if er != nil {
				return er
			}
			defer f.Close()
			_, er = io.Copy(w, aiBackupReader{ctx, f})
			return er
		})
		if err != nil {
			return
		}
		if manifest.Files["blobs/"+entry.Name()] != entry.Name() {
			return manifest, ErrIntegrity
		}
	}
	if err = copyProtectionAnchor(ctx, s, protectedAnchor, write); err != nil {
		return manifest, err
	}
	var data []byte
	data, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return
	}
	f, er := os.OpenFile(filepath.Join(destination, "manifest.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if er != nil {
		return manifest, er
	}
	_, err = f.Write(data)
	if err == nil {
		err = s.io.SyncFile(f)
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = s.io.SyncDir(destination)
	}
	if err == nil {
		err = s.io.SyncDir(filepath.Dir(destination))
	}
	return
}

type aiBackupReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r aiBackupReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// EnsureAIUpgradeBackup runs only in background/lifecycle AI admission. It is
// never invoked by the Store's ordinary foreground staging transaction.
func (s *Store) EnsureAIUpgradeBackup(ctx context.Context) error {
	ctx, admission, err := s.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer admission()
	s.aiMigrationMu.Lock()
	defer s.aiMigrationMu.Unlock()
	var done string
	if err := s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		done = string(tx.Bucket([]byte("meta")).Get([]byte("ai_upgrade_backup")))
		return nil
	}); err != nil {
		return err
	}
	if done != "" {
		return nil
	}
	destination := filepath.Join(s.dir, "upgrades", "ai-"+uuid.NewString())
	if _, err := s.BackupAIUpgrade(ctx, destination); err != nil {
		return err
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("meta")).Put([]byte("ai_upgrade_backup"), []byte(destination))
	})
}

// Count all backup output, including its database and immutable pre6 anchor,
// against storage admission. A rejected copy never becomes an upgrade receipt.
type aiBackupSpaceWriter struct {
	ctx     context.Context
	store   *Store
	writer  io.Writer
	written *int64
	failure *error
}

func (w aiBackupSpaceWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		*w.failure = err
		return 0, err
	}
	policy := w.store.space
	if policy == nil {
		policy = defaultSpacePolicy
	}
	if err := policy(w.ctx, w.store.dir, *w.written+int64(len(p))); err != nil {
		*w.failure = err
		return 0, err
	}
	n, err := w.writer.Write(p)
	*w.written += int64(n)
	if err != nil {
		*w.failure = err
	}
	return n, err
}
