package cloudflare

import (
	"context"
	"slices"
	"strings"
)

// AccessAuthentication holds the resolved Cloudflare identity provider allowlist.
type AccessAuthentication struct {
	AllowedIdPs []string
	InstantAuth bool
}

type AccessApplication struct {
	ID             string
	Name           string
	Domain         string
	Domains        []string
	PolicyUUIDs    []string
	Tags           []string
	Public         bool                  `json:",omitempty"`
	Authentication *AccessAuthentication `json:",omitempty"`
	// AuthenticationManaged records that this application's authentication was set by the operator.
	AuthenticationManaged bool `json:",omitempty"`
}

type AccessApplicationInput struct {
	Name           string
	Domains        []string
	PolicyUUIDs    []string
	Tags           []string
	Public         bool                  `json:",omitempty"`
	Authentication *AccessAuthentication `json:",omitempty"`
	// UpdateAuthentication explicitly restores the account's defaults when Authentication is nil.
	UpdateAuthentication bool `json:"-"`
}

type AccessApplicationExpectation struct {
	ID                string
	Domains           []string
	PolicyUUIDs       []string
	Public            bool                  `json:",omitempty"`
	BypassPolicyUUIDs []string              `json:",omitempty"`
	Authentication    *AccessAuthentication `json:",omitempty"`
}

type AccessApplicationVerification struct {
	Applications  []AccessApplicationExpectation
	RecheckBypass bool `json:",omitempty"`
}

// AccessApplicationAuthenticationExpectation constrains an application during DNS publication.
type AccessApplicationAuthenticationExpectation struct {
	ID             string
	Authentication *AccessAuthentication
}

func validAccessAuthentication(auth *AccessAuthentication, allowDefault bool) bool {
	if auth == nil {
		return allowDefault
	}
	if len(auth.AllowedIdPs) == 0 {
		return allowDefault && !auth.InstantAuth
	}
	if len(auth.AllowedIdPs) > 50 || auth.InstantAuth && len(auth.AllowedIdPs) != 1 {
		return false
	}
	seen := make(map[string]bool, len(auth.AllowedIdPs))
	for _, id := range auth.AllowedIdPs {
		key := strings.ToLower(id)
		if !identityProviderID.MatchString(id) || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func observedAccessAuthentication(ids []string, instantAuth bool) *AccessAuthentication {
	if len(ids) == 0 && !instantAuth {
		return nil
	}
	ids = slices.Clone(ids)
	for i, id := range ids {
		ids[i] = strings.ToLower(id)
	}
	return &AccessAuthentication{AllowedIdPs: ids, InstantAuth: instantAuth}
}

func defaultAccessAuthentication() *AccessAuthentication {
	return &AccessAuthentication{AllowedIdPs: []string{}}
}

func matchesAccessAuthentication(live, wanted *AccessAuthentication) bool {
	if wanted == nil {
		return true
	}
	if live == nil {
		return len(wanted.AllowedIdPs) == 0 && !wanted.InstantAuth
	}
	if live.InstantAuth != wanted.InstantAuth || len(live.AllowedIdPs) != len(wanted.AllowedIdPs) {
		return false
	}
	a, b := slices.Clone(live.AllowedIdPs), slices.Clone(wanted.AllowedIdPs)
	for i := range a {
		a[i], b[i] = strings.ToLower(a[i]), strings.ToLower(b[i])
	}
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

type AccessApplications interface {
	// TracksAuthenticationOwnership reports whether an authenticated write
	// establishes a durable marker visible on a subsequent list.
	TracksAuthenticationOwnership() bool
	List(ctx context.Context, domain string) ([]AccessApplication, error)
	Create(ctx context.Context, in AccessApplicationInput) (*AccessApplication, error)
	Update(ctx context.Context, id string, in AccessApplicationInput) (*AccessApplication, error)
	Delete(ctx context.Context, id string) error
	Verify(ctx context.Context, in AccessApplicationVerification) error
}

func accessApplicationMatchesHostname(app AccessApplication, hostname string) bool {
	if hostname == "" {
		return true
	}
	if accessApplicationDomainMatchesHostname(app.Domain, hostname) {
		return true
	}
	for _, domain := range app.Domains {
		if accessApplicationDomainMatchesHostname(domain, hostname) {
			return true
		}
	}
	return false
}

func accessApplicationDomainMatchesHostname(domain, hostname string) bool {
	return domain == hostname || strings.HasPrefix(domain, hostname+"/")
}

func accessApplicationInputDomains(in AccessApplicationInput) []string {
	return append([]string(nil), in.Domains...)
}

func accessApplicationInputPolicyUUIDs(in AccessApplicationInput) []string {
	return append([]string(nil), in.PolicyUUIDs...)
}

func accessApplicationPrimaryDomain(domains []string) string {
	if len(domains) == 0 {
		return ""
	}
	return domains[0]
}
