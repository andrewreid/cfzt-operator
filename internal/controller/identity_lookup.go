package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

type identityLookupResult struct {
	ids       []string
	refreshAt time.Time
}

type identityLookupCacheKey struct {
	uid      types.UID
	hostname string
	refs     string
}

type identityLookupResults map[identityLookupCacheKey]identityLookupResult

type identityLookupKey struct{}
type freshIdentityLookupKey struct{}

func withFreshIdentityLookups(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshIdentityLookupKey{}, true)
}

type identityLookups struct {
	previous  *identityLookupResults
	current   identityLookupResults
	now       func() time.Time
	site      string
	usedPrior bool
}

func withIdentityLookups(ctx context.Context, previous *identityLookupResults, now func() time.Time, site string) context.Context {
	for key, result := range *previous {
		if !now().Before(result.refreshAt) {
			delete(*previous, key)
		}
	}
	return context.WithValue(ctx, identityLookupKey{}, &identityLookups{
		previous: previous, current: make(identityLookupResults), now: now, site: site,
	})
}

var errRefreshIdentityProviders = errors.New("refresh identity provider references before coordinator reconciliation")

func requireFreshIdentityLookups(ctx context.Context) error {
	lookups, _ := ctx.Value(identityLookupKey{}).(*identityLookups)
	if lookups != nil && lookups.usedPrior {
		clear(*lookups.previous)
		return errRefreshIdentityProviders
	}
	return nil
}

func resolveIdentityReferences(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, refs []cloudflare.IdentityProviderRef) ([]string, error) {
	lookups, _ := ctx.Value(identityLookupKey{}).(*identityLookups)
	if lookups == nil {
		return cfClient.IdentityProviders().Resolve(ctx, refs)
	}
	encoded, _ := json.Marshal(refs)
	key := identityLookupCacheKey{uid: exposure.UID, hostname: exposure.Spec.Hostname, refs: string(encoded)}
	if fresh, _ := ctx.Value(freshIdentityLookupKey{}).(bool); !fresh {
		if result, ok := lookups.current[key]; ok {
			cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheIdentityProvidersResolve, exposureScopeKind, lookups.site)
			return slices.Clone(result.ids), nil
		}
		if result, ok := (*lookups.previous)[key]; ok {
			lookups.usedPrior = true
			cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheIdentityProvidersResolve, exposureScopeKind, lookups.site)
			return slices.Clone(result.ids), nil
		}
	}

	cloudflare.RecordCoordinatorCacheMiss(cloudflare.CoordinatorCacheIdentityProvidersResolve, exposureScopeKind, lookups.site)
	ids, err := cfClient.IdentityProviders().Resolve(ctx, refs)
	if err != nil || len(ids) != len(refs) || !validateIdentityReferences(ids, refs) {
		clear(*lookups.previous)
		clear(lookups.current)
		return ids, err
	}
	result := identityLookupResult{ids: slices.Clone(ids), refreshAt: lookups.now().Add(publicationRefreshInterval)}
	lookups.current[key] = result
	if *lookups.previous == nil {
		*lookups.previous = make(identityLookupResults)
	}
	(*lookups.previous)[key] = result
	return ids, nil
}

func validateIdentityReferences(ids []string, refs []cloudflare.IdentityProviderRef) bool {
	for i, id := range ids {
		if !canonicalIdentityProviderID(id) || (refs[i].UUID != "" && refs[i].UUID != id) {
			return false
		}
	}
	return true
}

// A tunnel can validate multiple Exposures. Drop lookups when their
// Exposure leaves the tunnel or deletes, as well as on the time limit.
func forgetUntrackedIdentityLookups(ctx context.Context, exposures []cfztv1alpha1.CloudflareExposure) {
	lookups, _ := ctx.Value(identityLookupKey{}).(*identityLookups)
	if lookups == nil || len(*lookups.previous) == 0 {
		return
	}
	active := make(map[types.UID]bool, len(exposures))
	for i := range exposures {
		exposure := &exposures[i]
		active[exposure.UID] = exposure.DeletionTimestamp.IsZero() && protectedPathExposure(exposure)
	}
	for key := range *lookups.previous {
		if !active[key.uid] {
			delete(*lookups.previous, key)
		}
	}
}
