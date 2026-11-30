package vfscache

import (
	"context"

	"github.com/rclone/rclone/fs"
)

type managedReferenceAdmitter interface {
	AdmitHistoryReferences(context.Context) (context.Context, func(), error)
}

// Cache work owns its admission before item/archive locks. Service contexts
// remain unchanged; an owned context is passed only through the current work.
func (c *Cache) admitManagedReferences(ctx context.Context) (context.Context, func(), error) {
	if c.managed.Load() {
		return admitManagedReferenceContext(ctx, c.fremote)
	}
	return ctx, func() {}, nil
}

func admitManagedReferenceContext(ctx context.Context, remote fs.Fs) (context.Context, func(), error) {
	if backend, ok := remote.(managedReferenceAdmitter); ok {
		return backend.AdmitHistoryReferences(ctx)
	}
	return ctx, func() {}, nil
}
