package tunnelconfig

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	InvalidPathOrigin = "InvalidOrigin"
	InvalidPathCA     = "InvalidCA"
	PathPendingCA     = "PendingCA"
)

// PathOriginResult records CA resolution or why a route must be unavailable.
type PathOriginResult struct {
	CAHash string
	Reason string
}

// ExposurePlan is the ordered ingress and snapshot for a single routed Exposure.
type ExposurePlan struct {
	Ingress           []cloudflare.IngressRule
	Hash              string
	LastAppliedOrigin *cfztv1alpha1.OriginSpec
	CAHash            string
	FallbackReason    string
	PathOrigins       []cfztv1alpha1.PathOriginStatus
}

func (plan ExposurePlan) HasUnavailableOrigins() bool {
	return plan.FallbackReason != "" || slices.ContainsFunc(plan.PathOrigins, func(path cfztv1alpha1.PathOriginStatus) bool { return path.Reason != "" })
}

// WithAcceptedCAs prepares a withdrawal document while a workload rollout is
// pending. Origins requiring an unstaged digest retain a specific 503 match.
func (plan ExposurePlan) WithAcceptedCAs(accepted map[string]bool) ExposurePlan {
	plan.Ingress = slices.Clone(plan.Ingress)
	plan.PathOrigins = slices.Clone(plan.PathOrigins)
	for i, path := range plan.PathOrigins {
		if path.CAHash == "" || accepted[path.CAHash] {
			continue
		}
		rule := &plan.Ingress[i]
		rule.Service, rule.OriginRequest = cloudflare.UnavailableService, nil
		rule.AccessAppID, rule.AccessBypass = "", false
		path.CAHash, path.LastAppliedOrigin, path.Reason, path.Hash = "", nil, PathPendingCA, HashRule(*rule)
		path.AccessAppID, path.AccessBypass = "", false
		plan.PathOrigins[i] = path
	}
	if plan.CAHash != "" && !accepted[plan.CAHash] {
		last := len(plan.Ingress) - 1
		plan.Ingress[last] = unavailableHost(plan.Ingress[last].Hostname)
		plan.CAHash, plan.LastAppliedOrigin, plan.FallbackReason = "", nil, PathPendingCA
	}
	plan.Hash = hashPathPlan(plan)
	return plan
}

func (plan ExposurePlan) withAccessApps(applications map[string]string, bypass map[string]bool) ExposurePlan {
	plan.Ingress = slices.Clone(plan.Ingress)
	plan.PathOrigins = slices.Clone(plan.PathOrigins)
	for i, path := range plan.PathOrigins {
		if path.LastAppliedOrigin != nil {
			id, allowBypass := applications[path.Name], bypass[path.Name]
			plan.Ingress[i].AccessAppID, plan.Ingress[i].AccessBypass = id, allowBypass
			plan.PathOrigins[i].AccessAppID, plan.PathOrigins[i].AccessBypass = id, allowBypass
		}
	}
	if plan.LastAppliedOrigin != nil {
		fallback := &plan.Ingress[len(plan.Ingress)-1]
		fallback.AccessAppID, fallback.AccessBypass = applications["default"], bypass["default"]
	}
	return plan
}

func PathPlan(exposure *cfztv1alpha1.CloudflareExposure, fallback PathOriginResult, paths map[string]PathOriginResult) (ExposurePlan, error) {
	hostname := exposure.Spec.Hostname
	if !validPublicHostname(hostname) || strings.HasPrefix(hostname, "*.") || exposure.Spec.SourceRef != nil || len(exposure.Spec.Routes) > 8 {
		return ExposurePlan{}, fmt.Errorf("path routes require a concrete hostname, at most eight routes, and no source reference")
	}
	type pathRule struct {
		route   cfztv1alpha1.ExposureRoute
		literal string
		pattern string
	}
	ordered := make([]pathRule, 0, len(exposure.Spec.Routes))
	seenPaths, seenNames := make(map[string]bool), make(map[string]bool)
	for _, route := range exposure.Spec.Routes {
		literal, exact := route.Match.PathPrefix, route.Match.ExactPath != ""
		if exact {
			literal = route.Match.ExactPath
		}
		pattern := cloudflare.IngressPath(literal, exact)
		if pattern == "" || (exact && route.Match.PathPrefix != "") || seenPaths[literal] || route.Name == "" || route.Name == "default" || seenNames[route.Name] {
			return ExposurePlan{}, fmt.Errorf("invalid or duplicate path route %q", route.Name)
		}
		seenPaths[literal], seenNames[route.Name] = true, true
		ordered = append(ordered, pathRule{route: route, literal: literal, pattern: pattern})
	}
	slices.SortFunc(ordered, func(left, right pathRule) int {
		if len(left.literal) != len(right.literal) {
			return len(right.literal) - len(left.literal)
		}
		return strings.Compare(left.literal, right.literal)
	})

	plan := ExposurePlan{}
	for _, path := range ordered {
		rule, accepted, resolved := pathOriginRule(hostname, &path.route.Origin, paths[path.route.Name])
		rule.Path = path.pattern
		plan.Ingress = append(plan.Ingress, rule)
		plan.PathOrigins = append(plan.PathOrigins, cfztv1alpha1.PathOriginStatus{
			Name: path.route.Name, Match: path.route.Match, LastAppliedOrigin: accepted,
			Hash: HashRule(rule), CAHash: resolved.CAHash, Reason: resolved.Reason,
		})
	}
	rule, accepted, resolved := pathOriginRule(hostname, exposure.Spec.Origin, fallback)
	plan.Ingress = append(plan.Ingress, rule)
	plan.LastAppliedOrigin, plan.CAHash, plan.FallbackReason = accepted, resolved.CAHash, resolved.Reason
	plan.Hash = hashPathPlan(plan)
	return plan, nil
}

func pathOriginRule(hostname string, spec *cfztv1alpha1.OriginSpec, resolved PathOriginResult) (cloudflare.IngressRule, *cfztv1alpha1.OriginSpec, PathOriginResult) {
	if resolved.Reason != "" {
		return unavailableHost(hostname), nil, PathOriginResult{Reason: resolved.Reason}
	}
	if spec == nil {
		return cloudflare.IngressRule{Hostname: hostname, Service: CatchAllService}, nil, PathOriginResult{}
	}
	rule, err := Rule(hostname, spec, resolved.CAHash)
	if err != nil {
		return unavailableHost(hostname), nil, PathOriginResult{Reason: InvalidPathOrigin}
	}
	return rule, spec.DeepCopy(), resolved
}

func unavailableHost(hostname string) cloudflare.IngressRule {
	return cloudflare.IngressRule{Hostname: hostname, Service: cloudflare.UnavailableService}
}

func hashPathPlan(plan ExposurePlan) string {
	type pathHash struct{ Name, Hash string }
	canonical := struct {
		Paths    []pathHash
		Fallback string
	}{Fallback: HashRule(plan.Ingress[len(plan.Ingress)-1])}
	for _, path := range plan.PathOrigins {
		canonical.Paths = append(canonical.Paths, pathHash{Name: path.Name, Hash: path.Hash})
	}
	data, _ := json.Marshal(canonical)
	return hashJSON(data)
}

func restorePathPlan(status cfztv1alpha1.RouteStatus) (ExposurePlan, error) {
	exposure := &cfztv1alpha1.CloudflareExposure{Spec: cfztv1alpha1.CloudflareExposureSpec{
		Hostname: status.Hostname, Origin: status.LastAppliedOrigin,
	}}
	resolved := make(map[string]PathOriginResult, len(status.PathOrigins))
	for _, path := range status.PathOrigins {
		exposureRoute := cfztv1alpha1.ExposureRoute{Name: path.Name, Match: path.Match}
		if path.LastAppliedOrigin != nil {
			exposureRoute.Origin = *path.LastAppliedOrigin
		}
		exposure.Spec.Routes = append(exposure.Spec.Routes, exposureRoute)
		resolved[path.Name] = PathOriginResult{CAHash: path.CAHash, Reason: path.Reason}
	}
	plan, err := PathPlan(exposure, PathOriginResult{CAHash: status.CAHash, Reason: status.FallbackReason}, resolved)
	if err != nil || plan.Hash != status.Hash {
		return ExposurePlan{}, fmt.Errorf("cannot reconstruct the accepted path routes for %s/%s at %q", status.Namespace, status.Name, status.Hostname)
	}
	appIDs := make(map[string]string, len(status.PathOrigins)+1)
	appBypass := make(map[string]bool, len(status.PathOrigins)+1)
	if status.AccessBypass && (status.AccessAppID == "" || status.LastAppliedOrigin == nil) {
		return ExposurePlan{}, fmt.Errorf("cannot reconstruct the accepted Access Bypass for %s/%s at %q", status.Namespace, status.Name, status.Hostname)
	}
	appIDs["default"] = status.AccessAppID
	appBypass["default"] = status.AccessBypass
	for _, path := range status.PathOrigins {
		if path.AccessBypass && (path.AccessAppID == "" || path.LastAppliedOrigin == nil) {
			return ExposurePlan{}, fmt.Errorf("cannot reconstruct the accepted Access Bypass for %s/%s path %q", status.Namespace, status.Name, path.Name)
		}
		appIDs[path.Name] = path.AccessAppID
		appBypass[path.Name] = path.AccessBypass
	}
	return plan.withAccessApps(appIDs, appBypass), nil
}
