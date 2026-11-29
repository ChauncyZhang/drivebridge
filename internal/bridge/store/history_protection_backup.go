package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

func validProtectionManifestPath(path string) bool {
	parts := strings.Split(path, "/")
	return len(parts) == 3 && parts[0] == "upgrades" && strings.HasPrefix(parts[1], "protection-") && canonicalUUID(strings.TrimPrefix(parts[1], "protection-")) && parts[2] == "manifest.json"
}
func protectionBackupManifest(dir string, r protectionUpgradeRecord) (AIUpgradeManifest, error) {
	var manifest AIUpgradeManifest
	if !validProtectionManifestPath(r.Manifest) || !blobName.MatchString(r.ManifestSHA256) {
		return manifest, ErrIntegrity
	}
	name := filepath.Join(dir, filepath.FromSlash(r.Manifest))
	if err := platform.CheckNoSymlinks(name); err != nil {
		return manifest, err
	}
	info, err := os.Stat(name)
	if err != nil {
		return manifest, errors.Join(ErrIntegrity, err)
	}
	if !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return manifest, ErrIntegrity
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return manifest, err
	}
	h := sha256.Sum256(raw)
	if hex.EncodeToString(h[:]) != r.ManifestSHA256 || json.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 1 || manifest.CreatedAt.IsZero() || len(manifest.Files) == 0 {
		return manifest, ErrIntegrity
	}
	if !blobName.MatchString(manifest.Files["store.db"]) {
		return manifest, ErrIntegrity
	}
	for name, hash := range manifest.Files {
		if !blobName.MatchString(hash) {
			return manifest, ErrIntegrity
		}
		if name == "store.db" {
			continue
		}
		parts := strings.Split(name, "/")
		if len(parts) != 2 || parts[0] != "blobs" || !blobName.MatchString(parts[1]) || parts[1] != hash {
			return manifest, ErrIntegrity
		}
	}
	return manifest, nil
}
func verifyProtectionUpgrade(ctx context.Context, dir string, scope Scope, r protectionUpgradeRecord) error {
	if err := validateProtectionRecord(r, scope); err != nil {
		return err
	}
	if r.OriginalAbsent {
		if r.BeforeSchema != 0 || r.Manifest != "" || r.ManifestSHA256 != "" {
			return ErrIntegrity
		}
		return ctx.Err()
	}
	manifest, err := protectionBackupManifest(dir, r)
	if err != nil {
		return err
	}
	backup := filepath.Dir(filepath.Join(dir, filepath.FromSlash(r.Manifest)))
	for name, want := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(backup, filepath.FromSlash(name))
		if err := platform.CheckNoSymlinks(path); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return errors.Join(ErrIntegrity, err)
		}
		info, err := f.Stat()
		if err == nil && !info.Mode().IsRegular() {
			err = ErrIntegrity
		}
		h := sha256.New()
		if err == nil {
			_, err = io.Copy(h, aiBackupReader{ctx, f})
		}
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != want {
			return ErrIntegrity
		}
	}
	db, err := bolt.Open(filepath.Join(backup, "store.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return errors.Join(ErrIntegrity, err)
	}
	defer db.Close()
	return db.View(func(tx *bolt.Tx) error {
		if uint64(tx.ID()) != r.BeforeRevision {
			return ErrIntegrity
		}
		m := tx.Bucket([]byte("meta"))
		if m == nil {
			if r.BeforeSchema != 0 {
				return ErrIntegrity
			}
			return validateProtectionScopeTx(tx, scope)
		}
		if string(m.Get([]byte("schema_version"))) != strconv.Itoa(r.BeforeSchema) {
			return ErrIntegrity
		}
		if err := validateProtectionScopeTx(tx, scope); err != nil {
			return err
		}
		refs, err := legacyAIReferenceAuditTx(ctx, tx, backup)
		if err != nil {
			return err
		}
		if legacyAIReferencesHash(refs) != r.LegacyAIReferencesSHA256 {
			return ErrIntegrity
		}
		return nil
	})
}

// A later AI snapshot may itself be schema6. Copy its one immutable pre6 anchor
// at the original relative path, so restoring the AI snapshot never depends on
// files outside the self-contained recovery point. Anchors are always pre6;
// this cannot recursively copy a chain of newer AI/protocol snapshots.
func copyProtectionAnchor(ctx context.Context, s *Store, r *protectionUpgradeRecord, write func(string, func(io.Writer) error) error) error {
	if r == nil {
		return nil
	}
	if r.SchemaVersion != 1 || r.BeforeSchema < 0 || r.BeforeSchema >= 6 || r.BeforeRevision == 0 || r.ScopeHash != protectionScopeHash(s.scope) || r.At.IsZero() {
		return ErrIntegrity
	}
	if r.OriginalAbsent {
		if r.BeforeSchema != 0 || r.Manifest != "" || r.ManifestSHA256 != "" {
			return ErrIntegrity
		}
		return nil
	}
	manifest, err := protectionBackupManifest(s.dir, *r)
	if err != nil {
		return err
	}
	relative := filepath.ToSlash(filepath.Dir(r.Manifest))
	files := make(map[string]string, len(manifest.Files)+1)
	for name, hash := range manifest.Files {
		files[relative+"/"+name] = hash
	}
	files[r.Manifest] = r.ManifestSHA256
	for name, want := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := write(name, func(w io.Writer) error {
			path := filepath.Join(s.dir, filepath.FromSlash(name))
			if err := platform.CheckNoSymlinks(path); err != nil {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			info, err := f.Stat()
			if err == nil && !info.Mode().IsRegular() {
				err = ErrIntegrity
			}
			h := sha256.New()
			if err == nil {
				_, err = io.Copy(io.MultiWriter(w, h), aiBackupReader{ctx, f})
			}
			err = errors.Join(err, f.Close())
			if err == nil && hex.EncodeToString(h.Sum(nil)) != want {
				return ErrIntegrity
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func validateProtectionRecord(r protectionUpgradeRecord, scope Scope) error {
	if r.SchemaVersion != 1 || r.BeforeSchema < 0 || r.BeforeSchema >= 6 || r.BeforeRevision == 0 || r.ScopeHash != protectionScopeHash(scope) || r.At.IsZero() {
		return ErrIntegrity
	}
	if r.OriginalAbsent {
		if r.BeforeSchema != 0 || r.Manifest != "" || r.ManifestSHA256 != "" || r.LegacyAIReferencesSHA256 != "" {
			return ErrIntegrity
		}
		return nil
	}
	if !validProtectionManifestPath(r.Manifest) || !blobName.MatchString(r.ManifestSHA256) {
		return ErrIntegrity
	}
	if r.LegacyAIReferencesSHA256 != "" && (!blobName.MatchString(r.LegacyAIReferencesSHA256) || r.BeforeSchema == 0) {
		return ErrIntegrity
	}
	return nil
}
