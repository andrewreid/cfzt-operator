package cloudflare

import (
	"context"
	"slices"
)

const AccessDecisionBypass = "bypass"

// AccessPolicy is the package-local mirror of a Cloudflare Access reusable
// policy. It is intentionally decoupled from api/v1alpha1.AccessRule so
// controllers translate between the two; cloudflare-go types never leak past
// this package (D13 / AGENTS.md ## Cloudflare Rules).
type AccessPolicy struct {
	ID                           string
	Name                         string
	Decision                     string
	Include                      []AccessRule
	Exclude                      []AccessRule
	Require                      []AccessRule
	SessionDuration              string
	PurposeJustificationRequired bool
	PurposeJustificationPrompt   string
}

// AccessPolicyInput is the desired-state shape supplied by callers.
type AccessPolicyInput struct {
	Name                         string
	Decision                     string
	Include                      []AccessRule
	Exclude                      []AccessRule
	Require                      []AccessRule
	SessionDuration              string
	PurposeJustificationRequired bool
	PurposeJustificationPrompt   string
}

// AccessRule mirrors the discriminated-union shape of
// api/v1alpha1.AccessRule. Exactly one field must be set per value. This is
// NOT the same Go type as v1alpha1.AccessRule; controllers translate.
type AccessRule struct {
	Email          string
	EmailDomain    string
	IP             string
	Everyone       bool
	ServiceToken   string
	GeoCountryCode string
}

// ConditionalBypassRules checks the supported non-identity rules in a typed
// reusable policy. The coordinator also validates the full live rule shape.
func ConditionalBypassRules(include, exclude, require []AccessRule) bool {
	invalid := func(rule AccessRule) bool {
		if rule.Email != "" || rule.EmailDomain != "" || rule.ServiceToken != "" {
			return true
		}
		return (rule.IP != "" && (rule.GeoCountryCode != "" || rule.Everyone)) ||
			(rule.GeoCountryCode != "" && rule.Everyone) ||
			(rule.IP == "" && rule.GeoCountryCode == "" && !rule.Everyone)
	}
	if len(include) == 0 || slices.ContainsFunc(include, invalid) || slices.ContainsFunc(exclude, invalid) || slices.ContainsFunc(require, invalid) {
		return false
	}
	return len(exclude) != 0 || slices.ContainsFunc(require, func(rule AccessRule) bool { return !rule.Everyone }) ||
		!slices.ContainsFunc(include, func(rule AccessRule) bool { return rule.Everyone })
}

// AccessPolicies is the sub-interface for Cloudflare Access reusable policies.
// List does NOT support a server-side name filter; callers filter client-side.
// List and GetMetadata intentionally return metadata only, without rule bodies,
// so unsupported Cloudflare rule variants on unrelated policies do not block
// name and ownership checks. Use Get when rule equality matters.
type AccessPolicies interface {
	List(ctx context.Context) ([]AccessPolicy, error)
	GetMetadata(ctx context.Context, id string) (*AccessPolicy, error)
	Get(ctx context.Context, id string) (*AccessPolicy, error)
	Create(ctx context.Context, in AccessPolicyInput) (*AccessPolicy, error)
	Update(ctx context.Context, id string, in AccessPolicyInput) (*AccessPolicy, error)
	Delete(ctx context.Context, id string) error
}
