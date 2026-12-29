// Package cloudflare is the operator's boundary for coordinator operations.
package cloudflare

import (
	"context"
	"errors"
)

// ErrNotFound is returned when a requested resource does not exist.
var ErrNotFound = errors.New("cloudflare: resource not found")

// ErrUnsupportedAccessRule is returned when Cloudflare returns an Access rule
// variant outside the MVP rule set supported by this operator.
var ErrUnsupportedAccessRule = errors.New("cloudflare: unsupported access rule")

// ErrAccessPending is returned when the coordinator is waiting to confirm
// Access enforcement before publishing managed DNS or opening routed ingress.
var ErrAccessPending = errors.New("cloudflare: Access enforcement pending")

var (
	ErrConflict    = errors.New("cloudflare: resource conflict")
	ErrForbidden   = errors.New("cloudflare: operation forbidden")
	ErrInvalid     = errors.New("cloudflare: invalid request")
	ErrRateLimited = errors.New("cloudflare: rate limited")
	ErrUnavailable = errors.New("cloudflare: service unavailable")
)

const (
	scopeKindAccessPolicy = "AccessPolicy"
	scopeKindExposure     = "Exposure"
	scopeKindTunnel       = "Tunnel"
	scopeKindTunnelRoute  = "TunnelRoute"
)

// Scope identifies the Kubernetes resource authorizing a coordinator operation.
// Generation is the coordinator's failover epoch. ConfigurationFingerprint
// authorizes protected group publication. Cleanup scopes authorize deletion.
type Scope struct {
	Kind                     string
	UID                      string
	Hostname                 string `json:",omitempty"`
	Group                    string `json:",omitempty"`
	TunnelID                 string `json:",omitempty"`
	Generation               int64  `json:",omitempty"`
	ConfigurationFingerprint string `json:",omitempty"`
	Cleanup                  bool   `json:",omitempty"`
}

type scopeContextKey struct{}

// WithScope attaches operation scope to a reconciliation context.
func WithScope(ctx context.Context, scope Scope) context.Context {
	return context.WithValue(ctx, scopeContextKey{}, scope)
}

func scopeFromContext(ctx context.Context) Scope {
	scope, _ := ctx.Value(scopeContextKey{}).(Scope)
	return scope
}

// Client exposes the coordinator's typed operations.
type Client interface {
	Tunnels() Tunnels
	Configurations() Configurations
	AccessApplications() AccessApplications
	AccessTags() AccessTags
	AccessPolicies() AccessPolicies
	IdentityProviders() IdentityProviders
	TunnelRoutes() TunnelRoutes
	DNSRecords() DNSRecords
	Zones() Zones
	Failover() Failover
}

// CleanupPending deletes resources still bound to a scope whose reconciler
// never recorded the resource ID. It is a coordinator-only operation.
func CleanupPending(ctx context.Context, client Client) error {
	scope := scopeFromContext(ctx)
	var op string
	switch scope.Kind {
	case scopeKindTunnel:
		op = "Tunnels.CleanupPending"
	case scopeKindTunnelRoute:
		op = "TunnelRoutes.CleanupPending"
	case scopeKindAccessPolicy:
		op = "AccessPolicies.CleanupPending"
	default:
		return ErrInvalid
	}
	if scope.UID == "" {
		return ErrInvalid
	}
	cleaner, ok := client.(interface {
		cleanupPending(context.Context, string) error
	})
	if !ok {
		return ErrUnavailable
	}
	return cleaner.cleanupPending(ctx, op)
}
