package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	cf "github.com/cloudflare/cloudflare-go/v4"
)

// IdentityProviderRef identifies an existing Cloudflare Access identity provider.
type IdentityProviderRef struct {
	Name string `json:",omitempty"`
	UUID string `json:",omitempty"`
}

type IdentityProviders interface {
	// Resolve returns one UUID per requested reference in the same order.
	Resolve(ctx context.Context, refs []IdentityProviderRef) ([]string, error)
}

const identityProvidersResolveOp = "IdentityProviders.Resolve"

var identityProviderID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func validIdentityProviderRefs(refs []IdentityProviderRef) bool {
	if len(refs) > 450 {
		return false
	}
	for _, ref := range refs {
		if ref.Name == "" {
			if !identityProviderID.MatchString(ref.UUID) {
				return false
			}
		} else if ref.UUID != "" || utf8.RuneCountInString(ref.Name) > 253 || strings.TrimSpace(ref.Name) != ref.Name ||
			strings.ContainsFunc(ref.Name, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
			return false
		}
	}
	return true
}

type identityProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func resolveIdentityProviders(refs []IdentityProviderRef, providers []identityProvider) ([]string, error) {
	ids := make([]string, len(refs))
	for i, ref := range refs {
		for _, provider := range providers {
			idMatches := ref.UUID != "" && strings.EqualFold(ref.UUID, provider.ID)
			nameMatches := ref.Name != "" && ref.Name == provider.Name
			if !idMatches && !nameMatches {
				continue
			}
			if ids[i] != "" {
				return nil, ErrConflict
			}
			if !identityProviderID.MatchString(provider.ID) {
				return nil, ErrUnavailable
			}
			ids[i] = strings.ToLower(provider.ID)
		}
		if ids[i] == "" {
			return nil, ErrNotFound
		}
	}
	return ids, nil
}

type coordinatorIdentityProviders struct{ client *coordinatorClient }

func (r coordinatorIdentityProviders) Resolve(ctx context.Context, refs []IdentityProviderRef) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	scope := scopeFromContext(ctx)
	if !validIdentityProviderRefs(refs) || (scope.Kind != scopeKindAccessPolicy && scope.Kind != scopeKindExposure) || scope.Cleanup {
		return nil, ErrInvalid
	}
	in := struct{ Refs []IdentityProviderRef }{Refs: refs}
	ids, err := coordinatorList[string](ctx, r.client, coordinatorRequest{Op: identityProvidersResolveOp, Input: in})
	if err != nil {
		return nil, err
	}
	if len(ids) != len(refs) {
		return nil, ErrUnavailable
	}
	for i, id := range ids {
		if !identityProviderID.MatchString(id) || (refs[i].UUID != "" && !strings.EqualFold(refs[i].UUID, id)) {
			return nil, ErrUnavailable
		}
		ids[i] = strings.ToLower(id)
	}
	return ids, nil
}

type realIdentityProviders struct{ client *RealClient }

func (r realIdentityProviders) Resolve(ctx context.Context, refs []IdentityProviderRef) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if !validIdentityProviderRefs(refs) {
		return nil, ErrInvalid
	}
	// The SDK's generated union doesn't cover every provider type. The list
	// endpoint is a single page, and name and ID are sufficient for resolution.
	path := "accounts/" + url.PathEscape(r.client.accountID) + "/access/identity_providers"
	var page struct {
		Result []identityProvider `json:"result"`
	}
	err := r.client.withRetry(ctx, func() error {
		page.Result = nil
		return r.client.api.Get(ctx, path, nil, &page)
	})
	if err != nil {
		return nil, identityProviderAPIError(ctx, err)
	}
	if page.Result == nil {
		return nil, ErrUnavailable
	}
	return resolveIdentityProviders(refs, page.Result)
}

func identityProviderAPIError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// SDK errors can contain a raw response, so return only the error category.
	if apiErr, ok := errors.AsType[*cf.Error](err); ok {
		switch apiErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return ErrForbidden
		case http.StatusNotFound:
			return ErrNotFound
		case http.StatusTooManyRequests:
			return ErrRateLimited
		}
	}
	return ErrUnavailable
}

type fakeIdentityProviders struct{ client *FakeClient }

func (r fakeIdentityProviders) Resolve(_ context.Context, refs []IdentityProviderRef) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if !validIdentityProviderRefs(refs) {
		return nil, ErrInvalid
	}
	r.client.mu.Lock()
	defer r.client.mu.Unlock()
	providers := make([]identityProvider, 0, len(r.client.identityProviders))
	for id, name := range r.client.identityProviders {
		providers = append(providers, identityProvider{ID: id, Name: name})
	}
	return resolveIdentityProviders(refs, providers)
}
