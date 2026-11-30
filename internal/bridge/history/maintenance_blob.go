package history

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/rclone/rclone/internal/bridge/platform"
)

const maintenanceChunkBytes = 4 << 20

type maintenanceCopy struct {
	Ref       int    `json:"ref"`
	Offset    int64  `json:"offset"`
	TailBytes int64  `json:"tail_bytes,omitempty"`
	TailHash  string `json:"tail_sha256,omitempty"`
}

func maintenanceVersionRefs(v Version) []Ref {
	all := make(map[Ref]bool)
	for _, refs := range []map[string]Ref{v.Bodies, v.Media} {
		for _, ref := range refs {
			all[ref] = true
		}
	}
	out := make([]Ref, 0, len(all))
	for ref := range all {
		out = append(out, ref)
	}
	slices.SortFunc(out, func(a, b Ref) int {
		if diff := cmp.Compare(a.OID, b.OID); diff != 0 {
			return diff
		}
		if diff := cmp.Compare(a.Asset, b.Asset); diff != 0 {
			return diff
		}
		if diff := cmp.Compare(a.SHA256, b.SHA256); diff != 0 {
			return diff
		}
		return cmp.Compare(a.Size, b.Size)
	})
	return out
}

func (c maintenanceCopy) valid(refs []Ref, count int64) bool {
	if c.Ref < 0 || c.Ref > len(refs) || c.Offset < 0 || count < c.Offset {
		return false
	}
	for _, ref := range refs[:c.Ref] {
		if ref.Size < 0 || ref.Size > count-c.Offset {
			return false
		}
		count -= ref.Size
	}
	if count != c.Offset {
		return false
	}
	if c.Offset == 0 {
		return c.TailBytes == 0 && c.TailHash == ""
	}
	return c.Ref < len(refs) && c.Offset <= refs[c.Ref].Size && c.TailBytes > 0 &&
		c.TailBytes <= c.Offset && c.TailBytes <= maintenanceChunkBytes && validHash(c.TailHash)
}

func (r *Repository) saveMaintenanceCopy(record *maintenanceRecord, progress maintenanceCopy, copied int64) error {
	if copied < 0 || record.Job.CopiedBytesInVersion > 1<<63-1-copied {
		return ErrLimit
	}
	next := *record
	next.Copy = &progress
	next.Job.CopiedBytesInVersion += copied
	if err := r.writeMaintenance(next); err != nil {
		return err
	}
	*record = next
	return nil
}

// Only the job's disconnected epoch owns the partial file. A crash can leave
// a suffix beyond the last fsynced checkpoint, which is never treated as copied.
func openMaintenanceSpool(name string, progress maintenanceCopy) (*os.File, error) {
	if err := platform.CheckNoSymlinks(name); err != nil {
		return nil, err
	}
	flags := os.O_RDWR
	if progress.Offset == 0 {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(name, flags, 0600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = errors.Join(ErrIntegrity, err)
		}
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = file.Close()
		}
	}()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() < progress.Offset {
		return nil, errors.Join(ErrIntegrity, err)
	}
	if err := platform.SecurePrivate(name, false); err != nil {
		return nil, err
	}
	if progress.TailBytes != 0 {
		last := io.NewSectionReader(file, progress.Offset-progress.TailBytes, progress.TailBytes)
		digest := sha256.New()
		n, err := io.Copy(digest, last)
		if err != nil || n != progress.TailBytes || hex.EncodeToString(digest.Sum(nil)) != progress.TailHash {
			return nil, errors.Join(ErrIntegrity, err)
		}
	}
	if stat.Size() != progress.Offset {
		if err := file.Truncate(progress.Offset); err != nil {
			return nil, err
		}
	}
	if _, err := file.Seek(progress.Offset, io.SeekStart); err != nil {
		return nil, err
	}
	ready = true
	return file, nil
}

func maintenanceInput(ctx context.Context, source *Repository, ref Ref, offset int64) (io.ReadCloser, error) {
	if ref.OID != "" {
		body, err := source.openGitBody(ctx, ref)
		if err != nil {
			return nil, err
		}
		// Git exposes the decoded stream for loose and packed objects. Skip
		// the confirmed prefix without recopying it to the candidate.
		if offset != 0 {
			if _, err := io.CopyN(io.Discard, body, offset); err != nil {
				_ = body.Close()
				return nil, errors.Join(ErrIntegrity, err)
			}
		}
		return body, nil
	}
	if !validHash(ref.Asset) || ref.Asset != ref.SHA256 {
		return nil, ErrIntegrity
	}
	name := filepath.Join(source.dir, "objects", ref.Asset)
	if err := platform.CheckNoSymlinks(name); err != nil {
		return nil, err
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() != ref.Size {
		_ = file.Close()
		return nil, errors.Join(ErrIntegrity, err)
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func (r *Repository) appendMaintenanceChunk(ctx context.Context, source *Repository, record *maintenanceRecord, name string, ref Ref, progress maintenanceCopy, length int64) error {
	file, err := openMaintenanceSpool(name, progress)
	if err != nil {
		return err
	}
	defer file.Close()
	input, err := maintenanceInput(ctx, source, ref, progress.Offset)
	if err != nil {
		return err
	}
	defer input.Close()
	digest := sha256.New()
	if _, err = io.CopyN(io.MultiWriter(file, digest), contextReader{ctx, input}, length); err != nil {
		return err
	}
	progress.Offset += length
	if progress.Offset == ref.Size {
		var extra [1]byte
		if n, err := io.ReadFull(input, extra[:]); n != 0 || err != io.EOF {
			return errors.Join(ErrIntegrity, err)
		}
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = platform.SyncDir(filepath.Dir(name)); err != nil {
		return err
	}
	progress.TailBytes = length
	if length != 0 {
		progress.TailHash = hex.EncodeToString(digest.Sum(nil))
	}
	return r.saveMaintenanceCopy(record, progress, length)
}

func verifyMaintenanceBlob(ctx context.Context, build *Repository, name string, ref Ref, progress maintenanceCopy) error {
	file, err := openMaintenanceSpool(name, progress)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	body := &verifiedBody{ctx: ctx, ReadCloser: file, hash: sha256.New(), want: ref.SHA256, size: ref.Size}
	if ref.OID == "" {
		_, err = io.Copy(io.Discard, body)
		return err
	}
	oid, err := build.blob(ctx, body)
	if err != nil {
		return err
	}
	if oid != ref.OID || !body.checked {
		return ErrIntegrity
	}
	return nil
}

func (r *Repository) copyMaintenanceVersion(ctx context.Context, build, source *Repository, record *maintenanceRecord, version Version, budget int64) (int64, bool, error) {
	refs := maintenanceVersionRefs(version)
	progress := maintenanceCopy{}
	if record.Copy != nil {
		progress = *record.Copy
	}
	name := filepath.Join(filepath.Dir(build.gitDir), "body-copy.part")
	var copied int64
	for progress.Ref < len(refs) {
		ref := refs[progress.Ref]
		if ref.Size < 0 || !validHash(ref.SHA256) || (ref.OID != "" && ref.Asset != "") {
			return copied, false, ErrIntegrity
		}
		length := min(budget-copied, int64(maintenanceChunkBytes), ref.Size-progress.Offset)
		if progress.Offset < ref.Size && length == 0 {
			return copied, false, nil
		}
		if length > 0 || ref.Size == 0 {
			if err := r.appendMaintenanceChunk(ctx, source, record, name, ref, progress, length); err != nil {
				return copied, false, err
			}
			progress = *record.Copy
			copied += length
		}
		if progress.Offset < ref.Size {
			return copied, false, nil
		}
		if ref.OID != "" {
			extra, err := addMaintenanceBytes(uint64(ref.Size), uint64(ref.Size)/500, 8<<10)
			if err != nil {
				return copied, false, err
			}
			if err := r.checkMaintenanceWriteSpace(ctx, record.Job.Storage, extra); err != nil {
				return copied, false, err
			}
		}
		if err := verifyMaintenanceBlob(ctx, build, name, ref, progress); err != nil {
			return copied, false, err
		}
		progress = maintenanceCopy{Ref: progress.Ref + 1}
		if err := r.saveMaintenanceCopy(record, progress, 0); err != nil {
			return copied, false, err
		}
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return copied, false, err
		}
	}
	return copied, true, nil
}
