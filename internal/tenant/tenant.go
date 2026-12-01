// Package tenant carries the authenticated tenant identity through request
// contexts.
//
// The X-Tenant-ID header is only a mirror for logs and observability: with
// auth disabled it is attacker-controlled, so budget, ledger, idempotency and
// rate-limit code must read the identity from the context instead.
package tenant

import "context"

// Anonymous is the single identity used for requests that were not
// authenticated, including deployments running with auth disabled. Accounting
// them under one shared bucket makes the open mode explicit instead of
// unlimited.
const Anonymous = "anonymous"

// Header is the wire header that mirrors the authenticated tenant for
// observability. It is never an authority for accounting or isolation.
const Header = "X-Tenant-ID"

type contextKey struct{}

// WithContext returns a copy of ctx carrying the authenticated tenant id.
func WithContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, contextKey{}, id)
}

// FromContext returns the authenticated tenant id, or "" when the request was
// not authenticated.
func FromContext(ctx context.Context) string {
	id, _ := ctx.Value(contextKey{}).(string)
	return id
}

// OrAnonymous returns the authenticated tenant id, falling back to Anonymous
// when the request has no authenticated identity.
func OrAnonymous(ctx context.Context) string {
	if id := FromContext(ctx); id != "" {
		return id
	}
	return Anonymous
}
