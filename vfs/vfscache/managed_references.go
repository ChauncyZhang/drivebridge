package vfscache

import "context"

type managedReferenceAdmitter interface {
	AdmitHistoryReferences(context.Context) (context.Context, func(), error)
}

// Cache work owns its admission before item/archive locks. Service contexts
// remain unchanged; an owned context is passed only through the current work.
func (c *Cache) admitManagedReferences(ctx context.Context) (context.Context, func(), error) {
	if c.managed.Load() {
		if backend, ok := c.fremote.(managedReferenceAdmitter); ok {
			return backend.AdmitHistoryReferences(ctx)
		}
	}
	return ctx, func() {}, nil
}
