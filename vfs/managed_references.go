package vfs

import "context"

// Managed reference producers enter their account barrier before reserving VFS
// paths or cache generations. Ownership belongs to one operation, never to an
// open handle or the VFS service lifetime. Ordinary backends keep their path.
type managedReferenceAdmitter interface {
	AdmitHistoryReferences(context.Context) (context.Context, func(), error)
}

func (v *VFS) admitManagedReferences(ctx context.Context) (context.Context, func(), error) {
	if v.ManagedSyncEnabled() {
		if backend, ok := v.f.(managedReferenceAdmitter); ok {
			return backend.AdmitHistoryReferences(ctx)
		}
	}
	return ctx, func() {}, nil
}
