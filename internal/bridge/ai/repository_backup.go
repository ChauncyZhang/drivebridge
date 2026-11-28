package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/shirou/gopsutil/v4/disk"
	bolt "go.etcd.io/bbolt"
)

var ErrRepositorySpace = errors.New("insufficient free space for AI repository upgrade")

type repositoryBackupFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}
type repositoryBackupManifest struct {
	Observation    *RepositoryBootstrap            `json:"observation,omitempty"`
	SchemaVersion  int                             `json:"schema_version"`
	Source         string                          `json:"source"`
	ScopeHash      string                          `json:"scope_hash"`
	BeforeSchema   string                          `json:"before_schema"`
	BeforeRevision uint64                          `json:"before_revision"`
	CreatedAt      time.Time                       `json:"created_at"`
	Files          map[string]repositoryBackupFile `json:"files"`
}

func repositorySpacePolicy(ctx context.Context, dir string, size int64) error {
	u, err := disk.UsageWithContext(ctx, dir)
	if err != nil {
		return err
	}
	if size < 0 || uint64(size) > u.Free || u.Free-uint64(size) < 1<<30 {
		return ErrRepositorySpace
	}
	return nil
}

type repositoryBackupWriter struct {
	ctx    context.Context
	root   string
	policy func(context.Context, string, int64) error
	target io.Writer
	total  *int64
	last   error
}

func (w *repositoryBackupWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		w.last = err
		return 0, err
	}
	if err := w.policy(w.ctx, w.root, *w.total+int64(len(data))); err != nil {
		w.last = err
		return 0, err
	}
	n, err := w.target.Write(data)
	*w.total += int64(n)
	if err != nil {
		w.last = err
	}
	return n, err
}

type repositoryContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r repositoryContextReader) Read(b []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.reader.Read(b)
}

func (r *Repository) backupProtection(ctx context.Context, policy func(context.Context, string, int64) error) (rel, sha string, err error) {
	if policy == nil {
		policy = repositorySpacePolicy
	}
	files, err := os.ReadDir(filepath.Join(r.dir, "artifacts"))
	if os.IsNotExist(err) {
		files = nil
		err = nil
	}
	if err != nil {
		return "", "", err
	}
	var artifacts []string
	var estimate int64
	if info, e := os.Stat(filepath.Join(r.dir, "ai.db")); e != nil {
		return "", "", e
	} else {
		estimate = info.Size()
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), ".artifact-") {
			continue
		}
		if !repositoryHash(file.Name()) {
			return "", "", ErrEvidenceIntegrity
		}
		path := filepath.Join(r.dir, "artifacts", file.Name())
		if e := platform.CheckNoSymlinks(path); e != nil {
			return "", "", e
		}
		info, e := file.Info()
		if e != nil {
			return "", "", e
		}
		if !info.Mode().IsRegular() {
			return "", "", ErrEvidenceIntegrity
		}
		estimate += info.Size()
		artifacts = append(artifacts, file.Name())
	}
	if err = policy(ctx, r.dir, estimate); err != nil {
		return "", "", err
	}
	parent := filepath.Join(r.dir, "upgrades")
	if err = platform.EnsurePrivateDir(parent); err != nil {
		return "", "", err
	}
	destination := filepath.Join(parent, "protection-"+uuid.NewString())
	if err = os.Mkdir(destination, 0700); err != nil {
		return "", "", err
	}
	complete := false
	defer func() {
		if err != nil && !complete {
			_ = os.RemoveAll(destination)
		}
	}()
	manifest := repositoryBackupManifest{SchemaVersion: 1, Source: r.protection.source, ScopeHash: hashJSON(r.protection.scope), BeforeSchema: r.protection.upgrade.BeforeSchema, BeforeRevision: r.protection.upgrade.BeforeRevision, CreatedAt: time.Now().UTC(), Files: map[string]repositoryBackupFile{}}
	manifest.Observation = r.expectedBootstrap
	var total int64
	write := func(name string, body func(io.Writer) error) error {
		path := filepath.Join(destination, filepath.FromSlash(name))
		if e := platform.EnsurePrivateDir(filepath.Dir(path)); e != nil {
			return e
		}
		f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return e
		}
		h := sha256.New()
		before := total
		w := &repositoryBackupWriter{ctx: ctx, root: r.dir, policy: policy, target: io.MultiWriter(f, h), total: &total}
		e = body(w)
		if w.last != nil {
			e = errors.Join(e, w.last)
		}
		if e == nil {
			e = f.Sync()
		}
		e = errors.Join(e, f.Close())
		if e != nil {
			return e
		}
		manifest.Files[name] = repositoryBackupFile{SHA256: hex.EncodeToString(h.Sum(nil)), Size: total - before}
		return platform.SyncDir(filepath.Dir(path))
	}
	err = write("ai.db", func(w io.Writer) error { return r.db.View(func(tx *bolt.Tx) error { _, e := tx.WriteTo(w); return e }) })
	if err != nil {
		return "", "", err
	}
	for _, name := range artifacts {
		err = write("artifacts/"+name, func(w io.Writer) error {
			f, e := os.Open(filepath.Join(r.dir, "artifacts", name))
			if e != nil {
				return e
			}
			_, e = io.Copy(w, repositoryContextReader{ctx: ctx, reader: f})
			return errors.Join(e, f.Close())
		})
		if err != nil {
			return "", "", err
		}
		if manifest.Files["artifacts/"+name].SHA256 != name {
			return "", "", ErrEvidenceIntegrity
		}
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return "", "", err
	}
	f, err := os.OpenFile(filepath.Join(destination, "manifest.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", "", err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", "", err
	}
	if err = platform.SyncDir(destination); err != nil {
		return "", "", err
	}
	if err = platform.SyncDir(parent); err != nil {
		return "", "", err
	}
	complete = true
	relative, err := filepath.Rel(r.dir, filepath.Join(destination, "manifest.json"))
	if err != nil {
		return "", "", err
	}
	return filepath.ToSlash(relative), hashBytes(raw), nil
}

func verifyRepositoryUpgrade(ctx context.Context, dir string, scope RepositoryScope, u repositoryUpgrade) error {
	return verifyRepositorySnapshot(ctx, dir, scope, u, false)
}

func verifyRepositorySnapshot(ctx context.Context, dir string, scope RepositoryScope, u repositoryUpgrade, protected bool) error {
	if u.SchemaVersion != 1 || !repositoryUUID(u.Source) || u.ScopeHash != hashJSON(scope) || u.At.IsZero() {
		return ErrEvidenceIntegrity
	}
	if u.OriginalAbsent {
		if u.BeforeSchema != "" || u.Manifest != "" || u.ManifestSHA256 != "" {
			return ErrEvidenceIntegrity
		}
		return ctx.Err()
	}
	if u.BeforeSchema != "1" && u.BeforeSchema != "2" && !(protected && (u.BeforeSchema == "3" || u.BeforeSchema == "4")) {
		return ErrEvidenceIntegrity
	}
	parts := strings.Split(u.Manifest, "/")
	if len(parts) != 3 || parts[0] != "upgrades" || parts[2] != "manifest.json" || !strings.HasPrefix(parts[1], "protection-") || !repositoryUUID(strings.TrimPrefix(parts[1], "protection-")) || !repositoryHash(u.ManifestSHA256) {
		return ErrEvidenceIntegrity
	}
	manifestPath := filepath.Join(dir, filepath.FromSlash(u.Manifest))
	if err := platform.CheckNoSymlinks(manifestPath); err != nil {
		return err
	}
	info, err := os.Stat(manifestPath)
	if err != nil {
		return errors.Join(ErrEvidenceIntegrity, err)
	}
	if !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return ErrEvidenceIntegrity
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var m repositoryBackupManifest
	if hashBytes(raw) != u.ManifestSHA256 || json.Unmarshal(raw, &m) != nil || m.SchemaVersion != 1 || m.Source != u.Source || m.ScopeHash != u.ScopeHash || m.BeforeSchema != u.BeforeSchema || m.BeforeRevision != u.BeforeRevision || m.CreatedAt.IsZero() || len(m.Files) == 0 {
		return ErrEvidenceIntegrity
	}
	if _, ok := m.Files["ai.db"]; !ok {
		return ErrEvidenceIntegrity
	}
	if u.ObservationSHA256 != "" {
		if !repositoryHash(u.ObservationSHA256) || m.Observation == nil || hashJSON(m.Observation) != u.ObservationSHA256 || !repositoryHash(m.Observation.FileIdentity) || !ValidRepositoryBootstrap(expectedBootstrapRequest(scope.ConfigID, *m.Observation), *m.Observation) || m.Observation.Floor != u.BeforeSchema || m.Observation.Revision != u.BeforeRevision || m.Observation.Source != "" && m.Observation.Source != u.Source {
			return ErrEvidenceIntegrity
		}
	} else if m.Observation != nil {
		return ErrEvidenceIntegrity
	}
	backup := filepath.Dir(manifestPath)
	for name, want := range m.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !repositoryHash(want.SHA256) || want.Size < 0 {
			return ErrEvidenceIntegrity
		}
		if name != "ai.db" {
			pieces := strings.Split(name, "/")
			if len(pieces) != 2 || pieces[0] != "artifacts" || pieces[1] != want.SHA256 {
				return ErrEvidenceIntegrity
			}
		}
		path := filepath.Join(backup, filepath.FromSlash(name))
		if err := platform.CheckNoSymlinks(path); err != nil {
			return err
		}
		f, e := os.Open(path)
		if e != nil {
			return errors.Join(ErrEvidenceIntegrity, e)
		}
		info, e := f.Stat()
		if e == nil && (!info.Mode().IsRegular() || info.Size() != want.Size) {
			e = ErrEvidenceIntegrity
		}
		h := sha256.New()
		if e == nil {
			_, e = io.Copy(h, repositoryContextReader{ctx: ctx, reader: f})
		}
		e = errors.Join(e, f.Close())
		if e != nil {
			return e
		}
		if hex.EncodeToString(h.Sum(nil)) != want.SHA256 {
			return ErrEvidenceIntegrity
		}
	}
	db, err := bolt.Open(filepath.Join(backup, "ai.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: 100 * time.Millisecond})
	if err != nil {
		return errors.Join(ErrEvidenceIntegrity, err)
	}
	defer db.Close()
	return db.View(func(tx *bolt.Tx) error {
		if uint64(tx.ID()) != u.BeforeRevision {
			return ErrEvidenceIntegrity
		}
		meta := tx.Bucket([]byte("meta"))
		if meta == nil || string(meta.Get([]byte("schema_version"))) != u.BeforeSchema {
			return ErrEvidenceIntegrity
		}
		if m.Observation != nil {
			actual, _, err := bootstrapHeaderTx(ctx, tx, expectedBootstrapRequest(scope.ConfigID, *m.Observation))
			if err != nil {
				return errors.Join(ErrEvidenceIntegrity, err)
			}
			actual.FileIdentity = m.Observation.FileIdentity
			if hashJSON(actual) != hashJSON(m.Observation) {
				return ErrEvidenceIntegrity
			}
		}
		return nil
	})
}
