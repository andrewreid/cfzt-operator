package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const profileHTTPSProtocol = "https"

var errInvalidProfile = errors.New("invalid exposure profile")

func profiledExposure(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return exposure.Spec.ProfileRef != nil
}

func boundExposureSource(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return nativeGatewaySource(exposure) || profiledExposure(exposure)
}

// applyExposureProfile applies profile settings to a source-resolved copy of an
// Exposure. The revision binds accepted routes and health evidence to the
// profile generation, even when the effective ingress rule is unchanged.
func applyExposureProfile(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, sourceHash string) (string, error) {
	if !profiledExposure(exposure) {
		return sourceHash, nil
	}
	profile, err := loadExposureProfile(ctx, reader, exposure)
	if err != nil {
		return "", err
	}
	if len(exposure.Spec.Routes) != 0 {
		if profile.Spec.RequireAccess {
			if err := validateRequiredProfileAccess(ctx, reader, exposure); err != nil {
				return "", err
			}
		}
		if err := applyRoutedExposureProfile(exposure, profile); err != nil {
			return "", err
		}
	} else if err := applySingleOriginProfile(ctx, reader, exposure, profile); err != nil {
		return "", err
	}
	exposure.Spec.Access.Authentication = profileAccessAuthentication(exposure, profile)
	revision := fmt.Sprintf("exposure-profile %q %q %d", sourceHash, profile.UID, profile.Generation)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(revision))), nil
}

func profileAccessAuthentication(exposure *cfztv1alpha1.CloudflareExposure, profile *cfztv1alpha1.CloudflareExposureProfile) *cfztv1alpha1.AccessAuthentication {
	if exposure.Spec.Access.Enabled && exposure.Spec.Access.Authentication == nil && profile.Spec.Access != nil {
		return profile.Spec.Access.Authentication.DeepCopy()
	}
	return exposure.Spec.Access.Authentication
}

func applySingleOriginProfile(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, profile *cfztv1alpha1.CloudflareExposureProfile) error {
	effectiveOrigin, err := mergeProfileOrigin(exposure.Spec.Origin, profile.Spec.Origin)
	if err != nil {
		return profileValidationError(err)
	}
	if profile.Spec.RequireAccess {
		if err := validateRequiredProfileAccess(ctx, reader, exposure); err != nil {
			return err
		}
	}
	check, err := profileHealthCheck(exposure, profile)
	if err != nil {
		return err
	}
	exposure.Spec.Origin = effectiveOrigin
	exposure.Spec.HealthCheck = check
	return nil
}

func applyRoutedExposureProfile(exposure *cfztv1alpha1.CloudflareExposure, profile *cfztv1alpha1.CloudflareExposureProfile) error {
	if exposure.Spec.Origin != nil {
		fallback, err := mergeProfileOrigin(exposure.Spec.Origin, profile.Spec.Origin)
		if err != nil {
			return profileValidationError(fmt.Errorf("fallback origin: %w", err))
		}
		check, err := mergeProfileHealthCheck(exposure.Spec.HealthCheck, profile)
		if err != nil {
			return profileValidationError(fmt.Errorf("fallback healthCheck: %w", err))
		}
		exposure.Spec.Origin, exposure.Spec.HealthCheck = fallback, check
	}
	for i := range exposure.Spec.Routes {
		route := &exposure.Spec.Routes[i]
		effective, err := mergeProfileOrigin(&route.Origin, profile.Spec.Origin)
		if err != nil {
			return profileValidationError(fmt.Errorf("route %q origin: %w", route.Name, err))
		}
		check, err := mergeProfileHealthCheck(route.HealthCheck, profile)
		if err != nil {
			return profileValidationError(fmt.Errorf("route %q healthCheck: %w", route.Name, err))
		}
		route.Origin, route.HealthCheck = *effective, check
	}
	if err := validateRoutedHealthChecks(exposure); err != nil {
		return profileValidationError(err)
	}
	return nil
}

// effectiveProfileHealth determines whether health work is configured. Route
// consumers must also resolve the source and profile together before using it.
func effectiveProfileHealth(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.HealthCheckSpec, error) {
	if !profiledExposure(exposure) {
		return exposure.Spec.HealthCheck, nil
	}
	profile, err := loadExposureProfile(ctx, reader, exposure)
	if err != nil {
		return nil, err
	}
	return profileHealthCheck(exposure, profile)
}

func loadExposureProfile(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.CloudflareExposureProfile, error) {
	key := client.ObjectKey{Namespace: exposure.Namespace, Name: exposure.Spec.ProfileRef.Name}
	if len(validation.IsDNS1123Subdomain(key.Name)) != 0 {
		return nil, profileValidationError(errors.New("profileRef.name must be a valid profile name"))
	}
	var profile cfztv1alpha1.CloudflareExposureProfile
	if err := reader.Get(ctx, key, &profile); err != nil {
		err = fmt.Errorf("read CloudflareExposureProfile %s: %w", key, err)
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
			err = profileValidationError(err)
		}
		return nil, err
	}
	if !profile.DeletionTimestamp.IsZero() {
		return nil, profileValidationError(fmt.Errorf("CloudflareExposureProfile %s is being deleted", key))
	}
	if err := validateExposureProfile(&profile); err != nil {
		return nil, fmt.Errorf("CloudflareExposureProfile %s: %w", key, err)
	}
	return &profile, nil
}

func validateExposureProfile(profile *cfztv1alpha1.CloudflareExposureProfile) error {
	spec := &profile.Spec
	if spec.Origin == nil && spec.HealthCheck == nil && spec.Access == nil && !spec.RequireAccess {
		return profileValidationError(errors.New("profile must configure at least one setting"))
	}
	if spec.Access != nil {
		if spec.Access.Authentication == nil {
			return profileValidationError(errors.New("profile access must configure authentication"))
		}
		if err := validateAccessAuthentication(spec.Access.Authentication); err != nil {
			return profileValidationError(err)
		}
	}
	if settings := spec.Origin; settings != nil {
		if settings.TLS == nil && settings.Timeouts == nil {
			return profileValidationError(errors.New("profile origin must configure TLS or timeouts"))
		}
		if tls := settings.TLS; tls != nil {
			if tls.Verify != nil && !*tls.Verify {
				return profileValidationError(errors.New("profile origin.tls.verify must be true"))
			}
			if err := origin.ValidateCABundleRef(tls.CABundleRef); err != nil {
				return profileValidationError(err)
			}
		}
		if timeouts := settings.Timeouts; timeouts != nil {
			if timeouts.Connect == nil && timeouts.TLSHandshake == nil {
				return profileValidationError(errors.New("profile origin.timeouts must configure at least one timeout"))
			}
			if err := origin.ValidateTimeouts(timeouts); err != nil {
				return profileValidationError(err)
			}
		}
	}
	if spec.HealthCheck != nil {
		check := cfztv1alpha1.HealthCheckSpec(*spec.HealthCheck).Effective()
		if err := health.ValidateCheck(check); err != nil {
			return profileValidationError(fmt.Errorf("profile healthCheck: %w", err))
		}
	}
	return nil
}

func mergeProfileOrigin(exposureOrigin *cfztv1alpha1.OriginSpec, settings *cfztv1alpha1.ExposureProfileOrigin) (*cfztv1alpha1.OriginSpec, error) {
	effective := exposureOrigin.DeepCopy()
	if effective == nil {
		return nil, errors.New("origin is required")
	}
	if settings != nil {
		if settings.TLS != nil {
			if err := applyProfileTLS(effective, settings.TLS); err != nil {
				return nil, err
			}
		}
		if settings.Timeouts != nil {
			if effective.Timeouts == nil {
				effective.Timeouts = &cfztv1alpha1.OriginTimeouts{}
			}
			if effective.Timeouts.Connect == nil {
				effective.Timeouts.Connect = settings.Timeouts.Connect.DeepCopy()
			}
			if effective.Timeouts.TLSHandshake == nil {
				effective.Timeouts.TLSHandshake = settings.Timeouts.TLSHandshake.DeepCopy()
			}
		}
	}
	if err := origin.Validate(effective); err != nil {
		return nil, err
	}
	return effective, nil
}

func applyProfileTLS(effective *cfztv1alpha1.OriginSpec, settings *cfztv1alpha1.ExposureProfileTLS) error {
	if effective.Protocol != profileHTTPSProtocol {
		return errors.New("profile origin.tls requires an HTTPS origin")
	}
	if effective.TLS == nil {
		effective.TLS = &cfztv1alpha1.OriginTLS{}
	}
	tls := effective.TLS
	if tls.Verify != nil && !*tls.Verify {
		return errors.New("profile origin.tls requires TLS verification")
	}
	verify := true
	tls.Verify = &verify
	if required := settings.CABundleRef; required != nil {
		if inline := tls.CABundleRef; inline != nil &&
			(inline.Name != required.Name || origin.CABundleKey(inline) != origin.CABundleKey(required)) {
			return errors.New("origin.tls.caBundleRef conflicts with the profile CA bundle reference")
		}
		tls.CABundleRef = required.DeepCopy()
	}
	return nil
}

func validateRequiredProfileAccess(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) error {
	if !exposure.Spec.Access.Enabled || exposure.Spec.Hostname == "" {
		return profileValidationError(errors.New("profile requires Access enabled with an explicit hostname"))
	}
	if len(exposure.Spec.Routes) != 0 {
		if hasAccessBypass(exposure.Spec.Access.Policies) {
			return profileValidationError(errors.New("profile requires Access without Bypass in the default policies"))
		}
		for _, route := range exposure.Spec.Routes {
			if route.Access != nil && (route.Access.Public || hasAccessBypass(route.Access.Policies)) {
				return profileValidationError(fmt.Errorf("profile requires Access for route %q", route.Name))
			}
		}
		if len(exposure.Spec.Access.Policies) == 0 {
			return profileValidationError(errors.New("profile requires a default Access policy"))
		}
	} else {
		hasBareApplication := false
		for _, app := range exposure.Spec.Access.Applications {
			if len(app.Policies) == 0 {
				return profileValidationError(fmt.Errorf("profile requires at least one policy in Access application %q", app.Name))
			}
			hasBareApplication = hasBareApplication || slices.Contains(app.Domains, cfztv1alpha1.AccessApplicationDomain(exposure.Spec.Hostname))
			for _, policy := range app.Policies {
				ref := policy.PolicyRef
				if (ref.Name != "") == (ref.UUID != "") {
					return profileValidationError(errors.New("profile requires exactly one policy name or UUID in each Access binding"))
				}
			}
		}
		if !hasBareApplication {
			return profileValidationError(errors.New("profile requires an Access application with the bare hostname and at least one policy"))
		}
	}

	// Resolve the same domains and policy references used for publication.
	resolver := &CloudflareExposureReconciler{APIReader: reader}
	_, err := resolver.desiredAccessPolicyApplications(ctx, exposure)
	if errors.Is(err, errHostnameConflict) || errors.Is(err, errAccessApplicationsUnsupported) ||
		errors.Is(err, errPolicyNotFound) || errors.Is(err, errPolicyNotReady) {
		return profileValidationError(err)
	}
	return err
}

func profileHealthCheck(exposure *cfztv1alpha1.CloudflareExposure, profile *cfztv1alpha1.CloudflareExposureProfile) (*cfztv1alpha1.HealthCheckSpec, error) {
	check, err := mergeProfileHealthCheck(exposure.Spec.HealthCheck, profile)
	if err != nil {
		return nil, profileValidationError(fmt.Errorf("exposure healthCheck: %w", err))
	}
	if check == nil && geographicHealthConfigured(exposure) {
		return nil, profileValidationError(errors.New("HealthAware and failover.health require an effective health check"))
	}
	return check, nil
}

func mergeProfileHealthCheck(inline *cfztv1alpha1.HealthCheckSpec, profile *cfztv1alpha1.CloudflareExposureProfile) (*cfztv1alpha1.HealthCheckSpec, error) {
	if inline != nil {
		check := inline.DeepCopy().Effective()
		if err := health.ValidateCheck(check); err != nil {
			return nil, err
		}
		return &check, nil
	}
	if profile.Spec.HealthCheck != nil {
		inherited := cfztv1alpha1.HealthCheckSpec(*profile.Spec.HealthCheck)
		check := inherited.DeepCopy().Effective()
		return &check, nil
	}
	return nil, nil
}

// resolveExposureCA loads the CA once for a source- and profile-resolved
// Exposure. An invalid CA on a profiled route must invalidate that route.
func resolveExposureCA(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) (string, []byte, error) {
	hash, bundle, err := origin.ResolveCA(ctx, reader, exposure)
	if profiledExposure(exposure) {
		err = classifyProfileCAError(err)
	}
	return hash, bundle, err
}

func classifyProfileCAError(err error) error {
	if errors.Is(err, origin.ErrInvalidOrigin) || apierrors.IsForbidden(err) {
		return profileValidationError(err)
	}
	return err
}

func profileValidationError(err error) error {
	if errors.Is(err, origin.ErrInvalidOrigin) {
		return fmt.Errorf("%w: %w", errInvalidProfile, err)
	}
	return fmt.Errorf("%w: %w: %w", errInvalidProfile, origin.ErrInvalidOrigin, err)
}
