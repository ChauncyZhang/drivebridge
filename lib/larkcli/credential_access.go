package larkcli

import "context"

type deferredCredentialAccessKey struct{}

// WithDeferredCredentialAccess marks background requests that may wait behind
// already queued interactive or upload work for the same CLI AppID.
func WithDeferredCredentialAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferredCredentialAccessKey{}, true)
}

// DeferredCredentialAccess reports the scheduling hint. It does not change
// permissions, credentials, or the catch-up policy for an admitted write.
func DeferredCredentialAccess(ctx context.Context) bool {
	deferred, _ := ctx.Value(deferredCredentialAccessKey{}).(bool)
	return deferred
}
