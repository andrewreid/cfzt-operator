package tunnelconfig

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const CatchAllService = "http_status:404"

type Route struct {
	ExposureUID       types.UID
	Namespace         string
	Name              string
	Hostname          string
	Hash              string
	SourceHash        string
	LastAppliedOrigin *cfztv1alpha1.OriginSpec
	CAHash            string
	FallbackReason    string
	PathOrigins       []cfztv1alpha1.PathOriginStatus
	AccessBlocked     bool
	RoutesAccessHash  string
	AccessAppID       string
	AccessBypass      bool
}

type Result struct {
	Config cloudflare.TunnelConfiguration
	Routes []Route
}

type PlanOptions struct {
	CAHashes     map[types.UID]string
	SourceHashes map[types.UID]string
	Invalid      map[types.UID]bool
	Withdrawn    map[types.UID]bool
	PathPlans    map[types.UID]ExposurePlan
	PathAccess   map[types.UID]PathAccess
}

// PathAccess distinguishes the desired path snapshot from the ingress that
// may serve traffic while the Access controller reconciles authorization.
type PathAccess struct {
	Blocked           bool
	Hash              string
	ApplicationIDs    map[string]string
	ApplicationBypass map[string]bool
}

type HostnameConflictError struct {
	Hostnames []string
}

func (e *HostnameConflictError) Error() string {
	return fmt.Sprintf("hostname conflict: %v", e.Hostnames)
}

// Build builds the document without previous status or resolved CA bundles.
// It reports invalid or conflicting routes instead of producing a partial plan.
func Build(exposures []cfztv1alpha1.CloudflareExposure) (*Result, error) {
	ordered, counts := orderedExposures(exposures)
	var conflicts []string
	for hostname, count := range counts {
		if count > 1 {
			conflicts = append(conflicts, hostname)
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, &HostnameConflictError{Hostnames: conflicts}
	}

	result := &Result{}
	for _, exposure := range ordered {
		if len(exposure.Spec.Routes) != 0 {
			plan, err := PathPlan(&exposure, PathOriginResult{}, nil)
			if err != nil {
				return nil, fmt.Errorf("exposure %s/%s: %w", exposure.Namespace, exposure.Name, err)
			}
			if plan.HasUnavailableOrigins() {
				return nil, fmt.Errorf("exposure %s/%s: invalid or unresolved path origin", exposure.Namespace, exposure.Name)
			}
			result.addPathPlan(exposure, plan, "", PathAccess{Blocked: exposure.Spec.Access.Enabled})
			continue
		}
		rule, err := Rule(exposure.Spec.Hostname, exposure.Spec.Origin, "")
		if err != nil {
			return nil, fmt.Errorf("exposure %s/%s: %w", exposure.Namespace, exposure.Name, err)
		}
		result.add(exposure, rule, exposure.Spec.Origin, "", "")
	}
	result.Config.Ingress = append(result.Config.Ingress, cloudflare.IngressRule{Service: CatchAllService})
	return result, nil
}

// Plan keeps serving previously accepted routes when a current exposure cannot
// be published, while allowing unrelated routes to change. A previous route
// can only be replayed for the same exposure and public hostname. Withdrawn
// exposures cannot replay an accepted route and retain wildcard protection.
func Plan(exposures []cfztv1alpha1.CloudflareExposure, previous []cfztv1alpha1.RouteStatus, options PlanOptions) (*Result, error) {
	type identity struct {
		uid                       types.UID
		namespace, name, hostname string
	}
	prior := make(map[identity][]cfztv1alpha1.RouteStatus, len(previous))
	for _, route := range previous {
		if route.ExposureUid == "" {
			continue
		}
		key := identity{route.ExposureUid, route.Namespace, route.Name, route.Hostname}
		prior[key] = append(prior[key], route)
	}

	ordered, counts := orderedExposures(exposures)
	replayed := make(map[string]identity)
	blocked := make(map[string]struct{})
	result := &Result{}
	for _, exposure := range exposures {
		if options.Withdrawn[exposure.UID] && exposure.Spec.Hostname != "" {
			blocked[exposure.Spec.Hostname] = struct{}{}
		}
	}
	for _, exposure := range ordered {
		if options.Withdrawn[exposure.UID] {
			continue
		}
		hostname := exposure.Spec.Hostname
		caHash := options.CAHashes[exposure.UID]
		rule, err := Rule(hostname, exposure.Spec.Origin, caHash)
		if counts[hostname] == 1 && !options.Invalid[exposure.UID] {
			if len(exposure.Spec.Routes) > 0 {
				plan, ok := options.PathPlans[exposure.UID]
				if !ok {
					plan, err = PathPlan(&exposure, PathOriginResult{CAHash: caHash}, nil)
					if err != nil {
						blocked[hostname] = struct{}{}
						continue
					}
				}
				access, ok := options.PathAccess[exposure.UID]
				if !ok {
					access.Blocked = exposure.Spec.Access.Enabled
				}
				result.addPathPlan(exposure, plan, options.SourceHashes[exposure.UID], access)
				continue
			}
			if err == nil {
				result.add(exposure, rule, exposure.Spec.Origin, caHash, options.SourceHashes[exposure.UID])
				continue
			}
		}

		key := identity{exposure.UID, exposure.Namespace, exposure.Name, hostname}
		matches := prior[key]
		if len(matches) == 0 {
			blocked[hostname] = struct{}{}
			continue
		}
		if owner, exists := replayed[hostname]; exists {
			if owner != key {
				return nil, fmt.Errorf("multiple accepted routes for hostname %q", hostname)
			}
			continue
		}
		if len(matches) != 1 {
			return nil, fmt.Errorf("multiple accepted routes for %s/%s at %q", exposure.Namespace, exposure.Name, hostname)
		}
		old := matches[0]
		if len(old.PathOrigins) > 0 {
			plan, err := restorePathPlan(old)
			if err != nil {
				return nil, err
			}
			access := PathAccess{Blocked: old.AccessBlocked, Hash: old.RoutesAccessHash}
			if current, ok := options.PathAccess[exposure.UID]; ok {
				if current.Blocked || current.Hash != access.Hash {
					access = PathAccess{Blocked: true, Hash: current.Hash}
				} else if !access.Blocked {
					access = current
				}
			}
			replayed[hostname] = key
			result.addPathPlan(exposure, plan, old.SourceHash, access)
			continue
		}
		acceptedOrigin := old.LastAppliedOrigin
		if acceptedOrigin != nil {
			rule, err = Rule(hostname, acceptedOrigin, old.CAHash)
		} else if old.CAHash == caHash {
			// A legacy route can be recreated when its current origin still
			// produces the exact hash recorded by the last successful write.
			acceptedOrigin = exposure.Spec.Origin
		}
		if acceptedOrigin == nil || err != nil || HashRule(rule) != old.Hash {
			// A full document replacement would drop or change a serving route
			// when its previous origin is missing or cannot be verified.
			return nil, fmt.Errorf("cannot reconstruct the accepted route for %s/%s at %q", exposure.Namespace, exposure.Name, hostname)
		}
		replayed[hostname] = key
		result.add(exposure, rule, acceptedOrigin, old.CAHash, old.SourceHash)
	}
	result.guardBlockedHostnames(blocked)
	result.Config.Ingress = append(result.Config.Ingress, cloudflare.IngressRule{Service: CatchAllService})
	return result, nil
}

func (r *Result) addPathPlan(exposure cfztv1alpha1.CloudflareExposure, plan ExposurePlan, sourceHash string, access PathAccess) {
	if access.Blocked {
		plan = plan.withAccessApps(nil, nil)
		r.Config.Ingress = append(r.Config.Ingress, unavailableHost(exposure.Spec.Hostname))
	} else {
		if access.ApplicationIDs != nil || access.ApplicationBypass != nil {
			plan = plan.withAccessApps(access.ApplicationIDs, access.ApplicationBypass)
		}
		r.Config.Ingress = append(r.Config.Ingress, plan.Ingress...)
	}
	fallback := plan.Ingress[len(plan.Ingress)-1]
	r.Routes = append(r.Routes, Route{
		ExposureUID: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name, Hostname: exposure.Spec.Hostname,
		Hash: plan.Hash, SourceHash: sourceHash, LastAppliedOrigin: plan.LastAppliedOrigin, CAHash: plan.CAHash,
		FallbackReason: plan.FallbackReason, PathOrigins: plan.PathOrigins, AccessBlocked: access.Blocked, RoutesAccessHash: access.Hash,
		AccessAppID: fallback.AccessAppID, AccessBypass: fallback.AccessBypass,
	})
}

func (r *Result) add(exposure cfztv1alpha1.CloudflareExposure, rule cloudflare.IngressRule, acceptedOrigin *cfztv1alpha1.OriginSpec, caHash, sourceHash string) {
	r.Config.Ingress = append(r.Config.Ingress, rule)
	r.Routes = append(r.Routes, Route{
		ExposureUID:       exposure.UID,
		Namespace:         exposure.Namespace,
		Name:              exposure.Name,
		Hostname:          rule.Hostname,
		Hash:              HashRule(rule),
		SourceHash:        sourceHash,
		LastAppliedOrigin: acceptedOrigin.DeepCopy(),
		CAHash:            caHash,
	})
}

func (r *Result) guardBlockedHostnames(blocked map[string]struct{}) {
	if len(blocked) == 0 {
		return
	}
	accepted := make(map[string]struct{}, len(r.Routes))
	for _, route := range r.Routes {
		accepted[route.Hostname] = struct{}{}
	}
	for hostname := range blocked {
		if _, exists := accepted[hostname]; exists || !validPublicHostname(hostname) {
			continue
		}
		// Cloudflared matches wildcard rules by suffix across any number of
		// labels. Guard both concrete hosts and narrower wildcards that would
		// otherwise reach an accepted wildcard's origin.
		for suffix := strings.TrimPrefix(hostname, "*."); ; {
			_, parent, found := strings.Cut(suffix, ".")
			if !found {
				break
			}
			if _, exists := accepted["*."+parent]; exists {
				r.Config.Ingress = append(r.Config.Ingress, cloudflare.IngressRule{
					Hostname: hostname,
					Service:  cloudflare.UnavailableService,
				})
				break
			}
			suffix = parent
		}
	}
	slices.SortStableFunc(r.Config.Ingress, func(left, right cloudflare.IngressRule) int {
		return compareHostnames(left.Hostname, right.Hostname)
	})
}

func orderedExposures(exposures []cfztv1alpha1.CloudflareExposure) ([]cfztv1alpha1.CloudflareExposure, map[string]int) {
	ordered := make([]cfztv1alpha1.CloudflareExposure, 0, len(exposures))
	counts := make(map[string]int, len(exposures))
	for _, exposure := range exposures {
		if exposure.Spec.Hostname == "" || !exposure.DeletionTimestamp.IsZero() {
			continue
		}
		ordered = append(ordered, exposure)
		counts[exposure.Spec.Hostname]++
	}

	sort.Slice(ordered, func(i, j int) bool {
		left, right := ordered[i], ordered[j]
		if order := compareHostnames(left.Spec.Hostname, right.Spec.Hostname); order != 0 {
			return order < 0
		}
		if left.Namespace != right.Namespace {
			return left.Namespace < right.Namespace
		}
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return left.UID < right.UID
	})
	return ordered, counts
}

// Cloudflared uses the first matching rule. Sort by label count and then put
// concrete hosts before wildcard hosts of the same depth.
func compareHostnames(left, right string) int {
	if li, ri := strings.Count(left, "."), strings.Count(right, "."); li != ri {
		return ri - li
	}
	if lw, rw := strings.HasPrefix(left, "*."), strings.HasPrefix(right, "*."); lw != rw {
		if lw {
			return 1
		}
		return -1
	}
	return strings.Compare(left, right)
}

func validPublicHostname(hostname string) bool {
	dnsName := strings.TrimPrefix(hostname, "*.")
	if len(hostname) > validation.DNS1123SubdomainMaxLength || !strings.Contains(dnsName, ".") {
		return false
	}
	for label := range strings.SplitSeq(dnsName, ".") {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return true
}

// Rule translates a validated origin and its optional CA digest into ingress.
func Rule(hostname string, o *cfztv1alpha1.OriginSpec, caHash string) (cloudflare.IngressRule, error) {
	if !validPublicHostname(hostname) {
		return cloudflare.IngressRule{}, fmt.Errorf("invalid public hostname %q", hostname)
	}
	if err := origin.Validate(o); err != nil {
		return cloudflare.IngressRule{}, err
	}

	request := cloudflare.OriginRequest{}
	if tls := o.TLS; tls != nil {
		request.OriginServerName = tls.ServerName
		request.NoTLSVerify = tls.Verify != nil && !*tls.Verify
		if tls.CABundleRef != nil {
			if !validCAHash(caHash) {
				return cloudflare.IngressRule{}, fmt.Errorf("origin TLS requires a resolved CA bundle digest")
			}
			request.CAPool = "/etc/cfzt/ca/" + caHash + ".pem"
		}
	}
	if caHash != "" && request.CAPool == "" {
		return cloudflare.IngressRule{}, fmt.Errorf("origin CA bundle digest requires a TLS CA bundle reference")
	}
	if http := o.HTTP; http != nil {
		request.HTTPHostHeader = http.HostHeader
		request.HTTP2Origin = http.HTTP2
	}
	if timeouts := o.Timeouts; timeouts != nil {
		if timeouts.Connect != nil {
			request.ConnectTimeout = int64(timeouts.Connect.Duration / time.Second)
		}
		if timeouts.TLSHandshake != nil {
			request.TLSTimeout = int64(timeouts.TLSHandshake.Duration / time.Second)
		}
	}

	rule := cloudflare.IngressRule{
		Hostname: hostname,
		Service:  o.Protocol + "://" + net.JoinHostPort(o.Host, strconv.Itoa(int(o.Port))),
	}
	if request != (cloudflare.OriginRequest{}) {
		rule.OriginRequest = &request
	}
	return rule, nil
}

func validCAHash(hash string) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	for _, digit := range hash {
		if !strings.ContainsRune("0123456789abcdef", digit) {
			return false
		}
	}
	return true
}

func HashRule(rule cloudflare.IngressRule) string {
	request := rule.OriginRequest
	if request != nil && *request == (cloudflare.OriginRequest{}) {
		request = nil
	}
	canonical := struct {
		Hostname      string                    `json:"hostname,omitempty"`
		Path          string                    `json:"path,omitempty"`
		Service       string                    `json:"service"`
		OriginRequest *cloudflare.OriginRequest `json:"originRequest,omitempty"`
	}{
		Hostname:      rule.Hostname,
		Path:          rule.Path,
		Service:       rule.Service,
		OriginRequest: request,
	}
	// The hash input contains only strings, booleans and integers.
	data, _ := json.Marshal(canonical)
	return hashJSON(data)
}

func hashJSON(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("sha256:%x", sum)
}
