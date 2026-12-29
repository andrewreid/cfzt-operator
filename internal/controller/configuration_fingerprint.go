package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

// These types define the serialized v1 fingerprint. Keep the representation
// stable across releases so existing confirmations remain usable.
type fingerprintConfiguration struct {
	Hostname            string
	AccessEnabled       bool
	AccessApplications  []fingerprintAccessApplication
	OriginTLS           fingerprintOriginTLS
	Group               string
	LeaseSeconds        int32
	PromotionPolicy     cfztv1alpha1.PromotionPolicy
	ConfigurationPolicy string
	ReadinessGates      []fingerprintReadinessGate
	HealthAware         *fingerprintHealthAware `json:",omitempty"`
	Routes              *fingerprintRoutes      `json:",omitempty"`
}

type fingerprintAccessApplication struct {
	PrimaryDomain     string
	CoverageDomains   []string
	PolicyUUIDs       []string
	Public            bool                             `json:",omitempty"`
	BypassPolicyUUIDs []string                         `json:",omitempty"`
	Authentication    *cloudflare.AccessAuthentication `json:",omitempty"`
}

type fingerprintOriginTLS struct {
	Protocol string
	Verify   bool
	CustomCA bool
}

type fingerprintReadinessGate struct {
	APIVersion string
	Kind       string
	Condition  string
	Status     string
	MaxAge     time.Duration
	MaxDataAge time.Duration
}

type fingerprintHealthAware struct {
	HealthyFor          time.Duration
	UnhealthyFor        time.Duration
	Cooldown            time.Duration
	FailbackPolicy      string
	Path                string
	ExpectedStatusCodes []int32
	Interval            time.Duration
	Timeout             time.Duration
	FailureThreshold    int32
	SuccessThreshold    int32
}

type fingerprintRoutes struct {
	Fallback     *fingerprintPathOrigin
	Paths        []fingerprintPath
	HealthPolicy *fingerprintHealthPolicy
}

type fingerprintPath struct {
	Match               cfztv1alpha1.RouteMatch
	Origin              fingerprintPathOrigin
	RequiredForFailover bool
}

type fingerprintPathOrigin struct {
	TLS   fingerprintOriginTLS
	Probe *fingerprintProbe
}

type fingerprintProbe struct {
	Path                string
	ExpectedStatusCodes []int32
	Interval            time.Duration
	Timeout             time.Duration
	FailureThreshold    int32
	SuccessThreshold    int32
}

type fingerprintHealthPolicy struct {
	HealthyFor     time.Duration
	UnhealthyFor   time.Duration
	Cooldown       time.Duration
	FailbackPolicy string
}

func (r *CloudflareExposureReconciler) configurationFingerprint(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure) (string, error) {
	apps, err := r.desiredAccessApplications(ctx, cfClient, exposure)
	if err != nil {
		return "", err
	}
	return configurationFingerprintFor(exposure, apps)
}

// configurationFingerprintFor uses the effective origin and health check with
// the applications the primary will publish. Local profile identity is omitted.
func configurationFingerprintFor(exposure *cfztv1alpha1.CloudflareExposure, apps []desiredAccessApplication) (string, error) {
	failover := exposure.Spec.Failover
	hostname := normalizeFingerprintDomain(exposure.Spec.Hostname)
	if failover == nil || failover.Group == "" || hostname == "" || (exposure.Spec.Origin == nil && len(exposure.Spec.Routes) == 0) {
		return "", errors.New("configuration fingerprint requires a failover group, hostname and resolved origin")
	}
	accessApps, err := fingerprintApplications(exposure.Spec.Access.Enabled, apps)
	if err != nil {
		return "", err
	}
	config := fingerprintConfiguration{
		Hostname:            hostname,
		AccessEnabled:       exposure.Spec.Access.Enabled,
		AccessApplications:  accessApps,
		Group:               failover.Group,
		LeaseSeconds:        failoverLeaseSeconds(exposure),
		PromotionPolicy:     cmp.Or(failover.PromotionPolicy, cfztv1alpha1.PromotionAutomatic),
		ConfigurationPolicy: failover.EffectiveConfigurationPolicy(),
		ReadinessGates:      fingerprintGates(failover.ReadinessGates),
	}
	if len(exposure.Spec.Routes) == 0 {
		config.OriginTLS, err = fingerprintTLS(exposure.Spec.Origin)
		if err != nil {
			return "", err
		}
		config.HealthAware, err = fingerprintHealth(exposure.Spec.HealthCheck, failover)
	} else {
		config.Routes, err = fingerprintRoutedExposure(exposure)
	}
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("v1:%x", sha256.Sum256(encoded)), nil
}

func fingerprintRoutedExposure(exposure *cfztv1alpha1.CloudflareExposure) (*fingerprintRoutes, error) {
	if err := validateRoutedHealthChecks(exposure); err != nil {
		return nil, err
	}
	spec := &exposure.Spec
	config := fingerprintRoutes{Paths: make([]fingerprintPath, 0, len(spec.Routes))}
	if spec.Origin != nil {
		fallback, err := fingerprintRoutedOrigin(spec.Origin, spec.HealthCheck)
		if err != nil {
			return nil, err
		}
		config.Fallback = &fallback
	}
	for _, route := range spec.Routes {
		configured, err := fingerprintRoutedOrigin(&route.Origin, route.HealthCheck)
		if err != nil {
			return nil, err
		}
		required := route.EffectiveRequiredForFailover()
		config.Paths = append(config.Paths, fingerprintPath{Match: route.Match, Origin: configured, RequiredForFailover: required})
	}
	slices.SortFunc(config.Paths, func(a, b fingerprintPath) int {
		return cmp.Or(strings.Compare(a.Match.PathPrefix, b.Match.PathPrefix), strings.Compare(a.Match.ExactPath, b.Match.ExactPath))
	})
	if geographicHealthConfigured(exposure) {
		config.HealthPolicy = &fingerprintHealthPolicy{
			HealthyFor:   spec.Failover.EffectiveHealthyFor(),
			UnhealthyFor: spec.Failover.EffectiveUnhealthyFor(),
		}
		if healthAware(exposure) {
			config.HealthPolicy.Cooldown = spec.Failover.EffectiveCooldown()
			config.HealthPolicy.FailbackPolicy = fingerprintFailbackPolicy(spec.Failover)
		}
	}
	return &config, nil
}

func fingerprintRoutedOrigin(spec *cfztv1alpha1.OriginSpec, health *cfztv1alpha1.HealthCheckSpec) (fingerprintPathOrigin, error) {
	tls, err := fingerprintTLS(spec)
	if err != nil {
		return fingerprintPathOrigin{}, err
	}
	value := fingerprintPathOrigin{TLS: tls}
	if health != nil {
		check := health.Effective()
		value.Probe = &fingerprintProbe{
			Path:                check.HTTPGet.Path,
			ExpectedStatusCodes: slices.Sorted(slices.Values(check.HTTPGet.ExpectedStatusCodes)),
			Interval:            check.Interval.Duration,
			Timeout:             check.Timeout.Duration,
			FailureThreshold:    check.FailureThreshold,
			SuccessThreshold:    check.SuccessThreshold,
		}
	}
	return value, nil
}

func fingerprintHealth(healthCheck *cfztv1alpha1.HealthCheckSpec, failover *cfztv1alpha1.FailoverSpec) (*fingerprintHealthAware, error) {
	if failover.PromotionPolicy != cfztv1alpha1.PromotionHealthAware {
		return nil, nil
	}
	if healthCheck == nil {
		return nil, errors.New("HealthAware configuration fingerprint requires a health check")
	}
	check := healthCheck.Effective()
	return &fingerprintHealthAware{
		HealthyFor:          failover.EffectiveHealthyFor(),
		UnhealthyFor:        failover.EffectiveUnhealthyFor(),
		Cooldown:            failover.EffectiveCooldown(),
		FailbackPolicy:      fingerprintFailbackPolicy(failover),
		Path:                check.HTTPGet.Path,
		ExpectedStatusCodes: slices.Sorted(slices.Values(check.HTTPGet.ExpectedStatusCodes)),
		Interval:            check.Interval.Duration,
		Timeout:             check.Timeout.Duration,
		FailureThreshold:    check.FailureThreshold,
		SuccessThreshold:    check.SuccessThreshold,
	}, nil
}

func fingerprintFailbackPolicy(spec *cfztv1alpha1.FailoverSpec) string {
	if spec.Failback != nil {
		return cmp.Or(spec.Failback.Policy, cfztv1alpha1.FailbackManual)
	}
	return cfztv1alpha1.FailbackManual
}

func fingerprintApplications(enabled bool, apps []desiredAccessApplication) ([]fingerprintAccessApplication, error) {
	if !enabled {
		return nil, nil
	}
	if len(apps) == 0 {
		return nil, errors.New("configuration fingerprint requires resolved Access applications")
	}
	canonical := make([]fingerprintAccessApplication, 0, len(apps))
	for _, app := range apps {
		primary := accessApplicationPrimaryDomain(app.input.Domains)
		if primary == "" || len(app.canonicalDomains) == 0 || (len(app.input.PolicyUUIDs) == 0 && !app.input.Public) {
			return nil, errors.New("configuration fingerprint requires resolved Access domains and policies")
		}
		coverage := make([]string, 0, len(app.canonicalDomains))
		for _, domain := range app.canonicalDomains {
			coverage = append(coverage, normalizeFingerprintDomain(domain))
		}
		slices.Sort(coverage)
		canonical = append(canonical, fingerprintAccessApplication{
			// Publication sends the first target as the primary domain.
			PrimaryDomain:     normalizeFingerprintDomain(primary),
			CoverageDomains:   coverage,
			PolicyUUIDs:       app.input.PolicyUUIDs,
			Public:            app.input.Public,
			BypassPolicyUUIDs: app.bypassPolicyUUIDs,
			Authentication:    app.input.Authentication,
		})
	}
	// Validated applications cannot share coverage, so the primary domains
	// are unique. Sort by them to remove cosmetic name and list order.
	slices.SortFunc(canonical, func(a, b fingerprintAccessApplication) int {
		return strings.Compare(a.PrimaryDomain, b.PrimaryDomain)
	})
	return canonical, nil
}

func normalizeFingerprintDomain(domain string) string {
	host, _, _ := strings.Cut(domain, "/")
	return strings.TrimSuffix(strings.ToLower(host), ".") + domain[len(host):]
}

func fingerprintTLS(originSpec *cfztv1alpha1.OriginSpec) (fingerprintOriginTLS, error) {
	switch originSpec.Protocol {
	case origin.DefaultProtocol:
		return fingerprintOriginTLS{Protocol: originSpec.Protocol}, nil
	case "https":
		tls := originSpec.TLS
		return fingerprintOriginTLS{
			Protocol: originSpec.Protocol,
			Verify:   tls == nil || tls.Verify == nil || *tls.Verify,
			CustomCA: tls != nil && tls.CABundleRef != nil,
		}, nil
	default:
		return fingerprintOriginTLS{}, errors.New("configuration fingerprint requires a resolved origin protocol")
	}
}

func fingerprintGates(gates []cfztv1alpha1.ReadinessGate) []fingerprintReadinessGate {
	if len(gates) == 0 {
		return nil
	}
	canonical := make([]fingerprintReadinessGate, 0, len(gates))
	for _, gate := range gates {
		entry := fingerprintReadinessGate{
			APIVersion: gate.APIVersion,
			Kind:       gate.Kind,
			Condition:  gate.Condition,
			Status:     cmp.Or(gate.Status, string(metav1.ConditionTrue)),
			MaxAge:     gate.EffectiveMaxAge(),
		}
		if gate.MaxDataAge != nil {
			entry.MaxDataAge = gate.MaxDataAge.Duration
		}
		canonical = append(canonical, entry)
	}
	slices.SortFunc(canonical, func(a, b fingerprintReadinessGate) int {
		return cmp.Or(
			strings.Compare(a.APIVersion, b.APIVersion),
			strings.Compare(a.Kind, b.Kind),
			strings.Compare(a.Condition, b.Condition),
			strings.Compare(a.Status, b.Status),
			cmp.Compare(a.MaxAge, b.MaxAge),
			cmp.Compare(a.MaxDataAge, b.MaxDataAge),
		)
	})
	return canonical
}
