package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/platform"
)

const sharedAssetGrace = 24 * time.Hour
const sharedAssetBatch = 16

type legacyAssetCheckpoint struct {
	CatalogueHash string
	Heads         map[string]string
}

type legacyAssetFile struct {
	Path string
	Hash string
	Info os.FileInfo
}

// legacyAssetCatalogue runs under the history metadata lock. The expensive
// file hashes are computed later, outside that lock.
func (r *Repository) legacyAssetCatalogue(ctx context.Context) (legacyAssetCheckpoint, []*Repository, error) {
	var view legacyAssetCheckpoint
	cat, err := r.loadCatalogue()
	if err != nil || cat.Schema != 2 {
		return view, nil, errors.Join(ErrIntegrity, err)
	}
	raw, err := json.Marshal(cat)
	if err != nil {
		return view, nil, err
	}
	view = legacyAssetCheckpoint{CatalogueHash: maintenanceJSONHash(raw), Heads: map[string]string{}}
	epochs := append([]retiredEpoch{{Git: cat.Active}}, cat.Previous...)
	var repos []*Repository
	for _, epoch := range epochs {
		if _, exists := view.Heads[epoch.Git]; exists {
			return view, nil, ErrIntegrity
		}
		repo := cloneRepository(r)
		repo.gitDir = filepath.Join(r.dir, filepath.FromSlash(epoch.Git))
		exists, err := retirementPathExists(repo.gitDir, true)
		if err != nil || !exists {
			return view, nil, errors.Join(ErrIntegrity, err)
		}
		head, err := repo.head(ctx)
		if err != nil {
			return view, nil, err
		}
		view.Heads[epoch.Git] = head
		repos = append(repos, repo)
	}
	return view, repos, nil
}

func addLegacyAssetRefs(used map[string]bool, versions []Version) error {
	for _, v := range versions {
		for _, refs := range []map[string]Ref{v.Bodies, v.Media} {
			for _, ref := range refs {
				if ref.Asset == "" {
					continue
				}
				if !validHash(ref.Asset) || ref.Asset != ref.SHA256 || ref.Size < 0 {
					return ErrIntegrity
				}
				used[ref.Asset] = true
			}
		}
	}
	return nil
}

func (r *Repository) legacyAssetReferences(ctx context.Context) (view legacyAssetCheckpoint, used map[string]bool, err error) {
	used = make(map[string]bool)
	err = r.locked(ctx, func(ctx context.Context) error {
		checkpoint, repos, err := r.legacyAssetCatalogue(ctx)
		if err != nil {
			return err
		}
		view = checkpoint
		for _, repo := range repos {
			if err := repo.syncIndex(ctx); err != nil {
				return err
			}
			versions, err := repo.allVersions(ctx)
			if err != nil {
				return err
			}
			if err := addLegacyAssetRefs(used, versions); err != nil {
				return err
			}
		}
		rec, plan, err := r.readMaintenance()
		if errors.Is(err, os.ErrNotExist) && rec.Schema == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		return addLegacyAssetRefs(used, plan.Versions)
	})
	return
}

func legacyAssetFileMatches(ctx context.Context, candidate legacyAssetFile) (bool, error) {
	if err := platform.CheckNoSymlinks(candidate.Path); err != nil {
		return false, err
	}
	file, err := os.Open(candidate.Path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !sameLegacyAssetFile(candidate.Info, stat) {
		return false, err
	}
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx, file})
	if err != nil {
		return false, err
	}
	return n == stat.Size() && hex.EncodeToString(h.Sum(nil)) == candidate.Hash, nil
}

func sameLegacyAssetFile(before, after os.FileInfo) bool {
	return after.Mode().IsRegular() && before.Size() == after.Size() &&
		before.ModTime().Equal(after.ModTime()) && os.SameFile(before, after)
}

// ReclaimUnreferencedAssets retains every known epoch's legacy body and media
// refs, including upgrade backups and the unpublished maintenance plan.
func (r *Repository) ReclaimUnreferencedAssets(ctx context.Context, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	// Pending retirement may have isolated files whose catalogue state has not
	// yet converged. Finish its durable transaction first.
	retiring, err := retirementPathExists(filepath.Join(r.dir, retirementRecordName), false)
	if err != nil || retiring {
		return 0, err
	}
	dir := filepath.Join(r.dir, "objects")
	if err := platform.CheckNoSymlinks(dir); err != nil {
		return 0, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var old []legacyAssetFile
	for _, item := range files {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !validHash(item.Name()) || !item.Type().IsRegular() {
			continue
		}
		info, err := item.Info()
		if err != nil {
			return 0, err
		}
		if now.Sub(info.ModTime()) >= sharedAssetGrace {
			old = append(old, legacyAssetFile{Path: filepath.Join(dir, item.Name()), Hash: item.Name(), Info: info})
		}
	}
	if len(old) == 0 {
		return 0, nil
	}
	view, used, err := r.legacyAssetReferences(ctx)
	if err != nil {
		return 0, err
	}
	var verified []legacyAssetFile
	for _, candidate := range old {
		if used[candidate.Hash] {
			continue
		}
		ok, err := legacyAssetFileMatches(ctx, candidate)
		if err != nil {
			return 0, err
		}
		if ok {
			verified = append(verified, candidate)
		}
		if len(verified) == sharedAssetBatch {
			break
		}
	}
	if len(verified) == 0 {
		return 0, nil
	}

	return r.removeVerifiedLegacyAssets(ctx, dir, view, verified)
}

func (r *Repository) removeVerifiedLegacyAssets(ctx context.Context, dir string, view legacyAssetCheckpoint, verified []legacyAssetFile) (int, error) {
	removed := 0
	err := r.locked(ctx, func(ctx context.Context) error {
		current, _, err := r.legacyAssetCatalogue(ctx)
		if err != nil {
			return err
		}
		if current.CatalogueHash != view.CatalogueHash || !maps.Equal(view.Heads, current.Heads) {
			return ErrMaintenanceChanged
		}
		for _, candidate := range verified {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := platform.CheckNoSymlinks(candidate.Path); err != nil {
				return err
			}
			info, err := os.Lstat(candidate.Path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !sameLegacyAssetFile(candidate.Info, info) {
				continue
			}
			if err := os.Remove(candidate.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			} else if err == nil {
				removed++
			}
		}
		return platform.SyncDir(dir)
	})
	return removed, err
}
