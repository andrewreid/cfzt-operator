package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

var errIdentityProvidersUnresolved = errors.New("access identity providers unresolved")

var errIdentityProviderLookup = errors.New("resolve Access identity providers")

var messageIdentityProviderLookupDenied = "Cloudflare denied access to identity provider lookup: " + cloudflare.ErrForbidden.Error()

func identityProviderLookupDenied(err error) bool {
	return errors.Is(err, errIdentityProviderLookup) && errors.Is(err, cloudflare.ErrForbidden)
}

func validateAccessAuthentication(auth *cfztv1alpha1.AccessAuthentication) error {
	if auth == nil {
		return nil
	}
	if len(auth.AllowedIdPs) == 0 || len(auth.AllowedIdPs) > 50 {
		return errors.New("authentication.allowedIdPs must contain between 1 and 50 identity providers")
	}
	if auth.InstantAuth && len(auth.AllowedIdPs) != 1 {
		return errors.New("authentication.instantAuth requires exactly one allowedIdP")
	}
	seen := make(map[cfztv1alpha1.IdentityProviderRef]bool, len(auth.AllowedIdPs))
	for _, ref := range auth.AllowedIdPs {
		if (ref.Name == "") == (ref.UUID == "") {
			return errors.New("each allowedIdP requires exactly one name or UUID")
		}
		if ref.Name != "" && (strings.TrimSpace(ref.Name) != ref.Name || utf8.RuneCountInString(ref.Name) > 253 ||
			strings.ContainsFunc(ref.Name, func(r rune) bool { return r < ' ' || r == 127 })) {
			return errors.New("allowedIdP name must contain at most 253 characters and have no surrounding whitespace or control characters")
		}
		if ref.UUID != "" && !canonicalIdentityProviderID(ref.UUID) {
			return fmt.Errorf("allowedIdP UUID %q must be canonical", ref.UUID)
		}
		if seen[ref] {
			return errors.New("authentication.allowedIdPs contains a duplicate reference")
		}
		seen[ref] = true
	}
	return nil
}

func canonicalIdentityProviderID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value
}

// Resolve the union of the applications' references. A shared default needs
// one lookup even when it is inherited by multiple applications.
func resolveAccessAuthentication(ctx context.Context, cfClient cloudflare.Client, apps []desiredAccessApplication) error {
	var refs []cloudflare.IdentityProviderRef
	index := make(map[cfztv1alpha1.IdentityProviderRef]int)
	for _, app := range apps {
		if app.spec.Authentication == nil {
			continue
		}
		for _, ref := range app.spec.Authentication.AllowedIdPs {
			if _, exists := index[ref]; !exists {
				index[ref] = len(refs)
				refs = append(refs, cloudflare.IdentityProviderRef{Name: ref.Name, UUID: ref.UUID})
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}

	if cfClient == nil {
		return fmt.Errorf("%w: no Cloudflare identity provider client", errIdentityProvidersUnresolved)
	}
	ids, err := cfClient.IdentityProviders().Resolve(ctx, refs)
	if err != nil {
		if errors.Is(err, cloudflare.ErrNotFound) || errors.Is(err, cloudflare.ErrConflict) || errors.Is(err, cloudflare.ErrInvalid) {
			return fmt.Errorf("%w: %w", errIdentityProvidersUnresolved, err)
		}
		return fmt.Errorf("%w: %w", errIdentityProviderLookup, err)
	}
	if len(ids) != len(refs) {
		return fmt.Errorf("%w: Cloudflare returned incomplete identity provider results", errIdentityProvidersUnresolved)
	}
	for i, id := range ids {
		if !canonicalIdentityProviderID(id) || (refs[i].UUID != "" && refs[i].UUID != id) {
			return fmt.Errorf("%w: Cloudflare returned an invalid identity provider ID", errIdentityProvidersUnresolved)
		}
	}

	for i := range apps {
		auth := apps[i].spec.Authentication
		if auth == nil {
			continue
		}
		allowed := make([]string, 0, len(auth.AllowedIdPs))
		for _, ref := range auth.AllowedIdPs {
			allowed = append(allowed, ids[index[ref]])
		}
		slices.Sort(allowed)
		for j := 1; j < len(allowed); j++ {
			if allowed[j-1] == allowed[j] {
				return fmt.Errorf("%w: application %q references the same identity provider more than once", errIdentityProvidersUnresolved, apps[i].spec.Name)
			}
		}
		apps[i].input.Authentication = &cloudflare.AccessAuthentication{AllowedIdPs: allowed, InstantAuth: auth.InstantAuth}
	}
	return nil
}

func expectedAccessAuthentication(input cloudflare.AccessApplicationInput) *cloudflare.AccessAuthentication {
	if input.Authentication == nil && input.UpdateAuthentication {
		return &cloudflare.AccessAuthentication{AllowedIdPs: []string{}}
	}
	return input.Authentication
}

func accessAuthenticationMatches(live, want *cloudflare.AccessAuthentication) bool {
	if want == nil {
		return true
	}
	if live == nil {
		return len(want.AllowedIdPs) == 0 && !want.InstantAuth
	}
	return live.InstantAuth == want.InstantAuth && sameStringSet(live.AllowedIdPs, want.AllowedIdPs)
}

func hasManagedApplicationAuthentication(desired []desiredAccessApplication, status []cfztv1alpha1.ExposureAccessApplicationStatus) bool {
	return slices.ContainsFunc(desired, func(app desiredAccessApplication) bool {
		return app.input.Authentication != nil || app.input.UpdateAuthentication
	}) || slices.ContainsFunc(status, func(app cfztv1alpha1.ExposureAccessApplicationStatus) bool {
		return app.AuthenticationManaged
	})
}

func (r *CloudflareExposureReconciler) verifyAccessAuthenticationInputs(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, desired []desiredAccessApplication) error {
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return err
	}
	reader := r.exposureReader()
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return err
	}
	if currentTunnel.UID != tunnel.UID || currentTunnel.Generation != tunnel.Generation ||
		currentTunnel.Status.TunnelId != tunnel.Status.TunnelId || !currentTunnel.DeletionTimestamp.IsZero() ||
		credentialsRefFromTunnel(&currentTunnel) != credentialsRefFromTunnel(tunnel) {
		return errPromotionInputsChanged
	}
	if profiledExposure(current) {
		profile, err := loadExposureProfile(ctx, reader, current)
		if err != nil {
			return err
		}
		current.Spec.Access.Authentication = profileAccessAuthentication(current, profile)
	}
	latest, err := r.desiredAccessApplications(ctx, cfClient, current)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(latest, desired, func(a, b desiredAccessApplication) bool {
		return a.spec.Name == b.spec.Name && (a.input.Authentication == nil) == (b.input.Authentication == nil) &&
			accessAuthenticationMatches(a.input.Authentication, b.input.Authentication)
	}) {
		return errPromotionInputsChanged
	}
	return nil
}

// Removing an explicit setting restores the defaults for the same previously
// managed application ID. Legacy applications may have external restrictions.
func applyManagedAuthentication(desired []desiredAccessApplication, owned []ownedAccessApplication, status []cfztv1alpha1.ExposureAccessApplicationStatus, routed bool) {
	managed := make(map[string]bool)
	for _, app := range status {
		managed[app.AppID] = app.AuthenticationManaged
	}
	byName := make(map[string]string, len(owned))
	byCoverage := make(map[string]string, len(owned))
	for _, app := range owned {
		managed[app.app.ID] = managed[app.app.ID] || app.app.AuthenticationManaged
		byName[app.app.Name] = app.app.ID
		byCoverage[accessApplicationCoverageKey(app.canonicalDomains)] = app.app.ID
	}
	for i := range desired {
		want := &desired[i]
		id := byName[want.input.Name]
		if routed || id == "" {
			id = byCoverage[accessApplicationCoverageKey(want.canonicalDomains)]
		}
		// A public transition has its own semantics. Explicitly remove any
		// restriction we managed when changing the policy to public.
		want.input.UpdateAuthentication = want.input.Authentication == nil && managed[id]
	}
}

func retainManagedAuthentication(observed, previous []cfztv1alpha1.ExposureAccessApplicationStatus) []cfztv1alpha1.ExposureAccessApplicationStatus {
	for _, app := range previous {
		if app.AuthenticationManaged && !slices.ContainsFunc(observed, func(current cfztv1alpha1.ExposureAccessApplicationStatus) bool {
			return current.Name == app.Name || current.AppID == app.AppID
		}) {
			observed = append(observed, app)
		}
	}
	return observed
}
