package manager

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/vfs"
)

type cleanBodyStore interface {
	GC(context.Context, store.GCOptions) (store.GCResult, error)
	CleanCacheCandidates(context.Context) ([]store.CacheCandidate, error)
	EvictCleanEntry(context.Context, model.EntryID, uint64, ...time.Time) (bool, error)
}
type cleanBodyVFS interface {
	ManagedCacheBytes() int64
	TryExternalUpdate(context.Context, string, func() (fs.Object, error)) error
}
type bodyCacheSweepResult struct {
	EvictedEntries          int
	BytesBefore, BytesAfter int64
	OverBudget              bool
}

type cleanCacheAdmission func(context.Context) (context.Context, func(), error)

func (m *Manager) prepareCleanCacheAdmission(ctx context.Context, spec mountSpec) (cleanCacheAdmission, error) {
	target := historyMaintenanceTarget{Profile: spec.Profile.ID, Identity: spec.Profile.IdentityHash,
		StateDir: filepath.Dir(filepath.Dir(spec.Paths.Root))}
	projection, err := m.prepareHistoryAIProjection(ctx, target)
	if err != nil {
		return nil, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	return func(ctx context.Context) (context.Context, func(), error) {
		owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, target.Identity, false)
		if err != nil {
			return nil, nil, err
		}
		if err := m.recheckHistoryAIProjection(owned, projection); err != nil {
			release()
			return nil, nil, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		return store.WithCacheHistoryReferences(owned, projection.references, projection.artifacts), release, nil
	}, nil
}

func (m *Manager) admitCleanCache(ctx context.Context, spec mountSpec) (context.Context, func(), error) {
	admit, err := m.prepareCleanCacheAdmission(ctx, spec)
	if err != nil {
		return nil, nil, err
	}
	return admit(ctx)
}

// sweepCleanBodies releases only reconstructible, idle clean bodies. Both durable
// Store blobs and fetched VFS data count toward the soft quota. The Store owns
// graph protection and prepared-blob grace; the VFS owns open/dirty reservations.
// publish must return the current local object without performing cloud I/O.
// Run this independently from metadata indexing and the upload engine: neither
// a slow directory listing nor cache collection should block the other workers.
func sweepCleanBodies(ctx context.Context, s cleanBodyStore, v cleanBodyVFS, publish func(context.Context, string) (fs.Object, error), maxAge time.Duration, budget int64, now time.Time, admit cleanCacheAdmission) (result bodyCacheSweepResult, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	if s == nil || v == nil || publish == nil || maxAge < 0 || budget <= 0 {
		return result, errors.New("invalid body cache sweep options")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	withReferences := func(run func(context.Context) error) error {
		if admit == nil {
			return run(ctx)
		}
		owned, release, err := admit(ctx)
		if err != nil {
			return err
		}
		defer release()
		return run(owned)
	}
	measure := func() (int64, error) {
		if e := ctx.Err(); e != nil {
			return 0, e
		}
		var gc store.GCResult
		e := withReferences(func(owned context.Context) (err error) {
			gc, err = s.GC(owned, store.GCOptions{Now: now, CleanBudgetBytes: budget})
			return err
		})
		if e != nil {
			return 0, e
		}
		return gc.RetainedBytes + v.ManagedCacheBytes(), nil
	}
	total, err := measure()
	if err != nil {
		return result, err
	}
	result.BytesBefore, result.BytesAfter = total, total
	result.OverBudget = total > budget
	var candidates []store.CacheCandidate
	err = withReferences(func(owned context.Context) (err error) {
		candidates, err = s.CleanCacheCandidates(owned)
		return err
	})
	if err != nil {
		return result, err
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if !a.AccessedAt.Equal(b.AccessedAt) {
			return a.AccessedAt.Before(b.AccessedAt)
		}
		if a.Remote != b.Remote {
			return a.Remote < b.Remote
		}
		return a.EntryID < b.EntryID
	})
	for _, candidate := range candidates {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		expired := maxAge > 0 && !candidate.AccessedAt.IsZero() && now.Sub(candidate.AccessedAt) > maxAge
		if !expired && total <= budget {
			continue
		}
		// Bytes is deliberately not an eligibility filter: a shared body may free
		// nothing until the final eligible entry releases its reference.
		evicted := false
		var evictionErr error
		updateErr := withReferences(func(owned context.Context) error {
			return v.TryExternalUpdate(owned, candidate.Remote, func() (fs.Object, error) {
				evicted, evictionErr = s.EvictCleanEntry(owned, candidate.EntryID, candidate.Generation, candidate.AccessedAt)
				if evictionErr != nil && !evicted {
					return nil, evictionErr
				}
				// Eviction may commit before cancellation or a later blob-unlink error.
				// Finish publishing that placeholder to the reserved live inode regardless.
				// A failed CAS also republishes the current object without discarding it.
				return publish(context.WithoutCancel(owned), candidate.Remote)
			})
		})
		if evicted {
			result.EvictedEntries++
		}
		if errors.Is(updateErr, vfs.ErrExternalUpdateBusy) && !evicted {
			continue
		}
		if updateErr != nil {
			return result, errors.Join(updateErr, evictionErr)
		}
		if err = ctx.Err(); err != nil {
			return result, errors.Join(err, evictionErr)
		}
		total, err = measure()
		if err != nil {
			return result, errors.Join(err, evictionErr)
		}
		result.BytesAfter = total
		result.OverBudget = total > budget
		if evictionErr != nil {
			return result, evictionErr
		}
	}
	return result, nil
}

var _ cleanBodyStore = (*store.Store)(nil)
var _ cleanBodyVFS = (*vfs.VFS)(nil)
