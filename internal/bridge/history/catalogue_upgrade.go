package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type catalogueBackupHead struct {
	Git  string
	Head string
}

type catalogueBackup struct {
	Schema   int
	Profile  model.ProfileID
	Identity string
	Before   []byte
	Absent   bool
	SHA256   string
	Heads    []catalogueBackupHead
	At       time.Time
}

// Called only inside history.lock, after the account ledger has been checked.
// The floor, exact v1 backup and protected Git heads commit in ONE catalogue
// replacement. The separate backup file is a recoverable mirror of that commit.
func (r *Repository) migrateCatalogue(ctx context.Context) error {
	c, err := r.loadCatalogue()
	if err != nil {
		return err
	}
	backupPath := filepath.Join(r.dir, "catalogue-v1-backup.json")
	if err = platform.CheckNoSymlinks(backupPath); err != nil {
		return err
	}
	if c.Schema == 1 {
		if _, err = os.Stat(backupPath); err == nil {
			return ErrIntegrity
		} else if !os.IsNotExist(err) {
			return err
		}
		path := filepath.Join(r.dir, "active.json")
		before, err := os.ReadFile(path)
		absent := os.IsNotExist(err)
		if err != nil && !absent {
			return err
		}
		hash := sha256.Sum256(before)
		backup := catalogueBackup{Schema: 1, Profile: r.profile, Identity: r.identity, Before: before, Absent: absent, SHA256: hex.EncodeToString(hash[:]), At: time.Now().UTC()}
		for _, epoch := range append([]retiredEpoch{{Git: c.Active}}, c.Previous...) {
			gitDir := filepath.Join(r.dir, filepath.FromSlash(epoch.Git))
			if err = platform.CheckNoSymlinks(gitDir); err != nil {
				return err
			}
			if _, err = os.Stat(gitDir); err != nil {
				return err
			}
			old := cloneRepository(r)
			old.gitDir = gitDir
			head, err := old.head(ctx)
			if err != nil {
				return err
			}
			if head != "" {
				if _, err = old.git(ctx, nil, "fsck", "--no-reflogs", "--full"); err != nil {
					return err
				}
				backup.Heads = append(backup.Heads, catalogueBackupHead{Git: epoch.Git, Head: head})
				c.UpgradeBackups = append(c.UpgradeBackups, epoch.Git)
			}
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		c.Schema, c.UpgradeBackup = 2, &backup
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if err = writePrivate(path, raw); err != nil {
			return err
		}
	}
	return r.mirrorCatalogueBackup(c.UpgradeBackup, backupPath)
}

func (r *Repository) mirrorCatalogueBackup(backup *catalogueBackup, path string) error {
	raw, err := json.Marshal(backup)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() > 8<<20 {
			return ErrIntegrity
		}
		prior, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(prior) == string(raw) {
			return nil
		}
		hash := sha256.Sum256(prior)
		saved := filepath.Join(r.dir, "catalogue-v1-backup.previous-"+hex.EncodeToString(hash[:])+".json")
		if err = platform.CheckNoSymlinks(saved); err != nil {
			return err
		}
		existing, readErr := os.ReadFile(saved)
		if readErr == nil && string(existing) != string(prior) {
			return ErrIntegrity
		}
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		if os.IsNotExist(readErr) {
			if err = writePrivate(saved, prior); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return writePrivate(path, raw)
}

func (r *Repository) validCatalogueBackup(c catalogue) bool {
	b := c.UpgradeBackup
	if b == nil || b.Schema != 1 || b.Profile != r.profile || b.Identity != r.identity || b.At.IsZero() || b.Absent && len(b.Before) != 0 || !b.Absent && len(b.Before) == 0 || len(c.UpgradeBackups) != len(b.Heads) {
		return false
	}
	hash := sha256.Sum256(b.Before)
	if b.SHA256 != hex.EncodeToString(hash[:]) {
		return false
	}
	for i, head := range b.Heads {
		decoded, err := hex.DecodeString(head.Head)
		if err != nil || len(decoded) != 20 && len(decoded) != 32 || hex.EncodeToString(decoded) != head.Head || c.UpgradeBackups[i] != head.Git {
			return false
		}
	}
	return true
}
