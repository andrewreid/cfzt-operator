/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"cmp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TunnelRef identifies the CloudflareTunnel that publishes this exposure.
type TunnelRef struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// SourceRef identifies a same-namespace source object used for origin resolution.
//
// +kubebuilder:validation:XValidation:rule="has(self.apiVersion) && (self.kind == 'Service' ? self.apiVersion == 'v1' : self.apiVersion == 'gateway.networking.k8s.io/v1')",message="sourceRef.apiVersion must be v1 for Service and gateway.networking.k8s.io/v1 for Gateway, HTTPRoute, and TLSRoute"
type SourceRef struct {
	// +kubebuilder:validation:Optional
	ApiVersion string `json:"apiVersion,omitempty"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Service;Gateway;HTTPRoute;TLSRoute
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// SectionName selects a Gateway listener when using a routing mode.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	SectionName string `json:"sectionName,omitempty"`
}

const (
	// RoutingModeGateway sends requests through the selected Gateway listener.
	RoutingModeGateway = "Gateway"
	// RoutingModeBackend sends requests directly to a route backend.
	RoutingModeBackend = "Backend"
)

// OriginSpec describes the origin cloudflared should proxy to.
type OriginSpec struct {
	// RoutingMode selects how to resolve a Gateway API origin.
	// +kubebuilder:validation:Enum=Gateway;Backend
	// +optional
	RoutingMode string `json:"routingMode,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=http;https
	Protocol string `json:"protocol,omitempty"`

	// Host is a DNS hostname or bare IP address. Use no brackets around IPv6.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=254
	// +kubebuilder:validation:Pattern=`^([a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?)*\.?|[a-fA-F0-9.]*:[a-fA-F0-9.:]*:[a-fA-F0-9.]*)$`
	Host string `json:"host,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// +optional
	TLS *OriginTLS `json:"tls,omitempty"`

	// +optional
	HTTP *OriginHTTP `json:"http,omitempty"`

	// +optional
	Timeouts *OriginTimeouts `json:"timeouts,omitempty"`
}

// OriginTLS configures TLS for an HTTPS origin.
type OriginTLS struct {
	// ServerName is the DNS name to send as SNI and verify on the certificate.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?)*$`
	// +optional
	ServerName string `json:"serverName,omitempty"`

	// Verify controls certificate and hostname verification. Defaults to true.
	// +optional
	Verify *bool `json:"verify,omitempty"`

	// CABundleRef identifies the CA bundle used to verify the HTTPS origin.
	// +optional
	CABundleRef *CABundleRef `json:"caBundleRef,omitempty"`
}

// CABundleRef identifies a PEM CA bundle in a ConfigMap in the exposure's namespace.
type CABundleRef struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`

	// Key is the ConfigMap key containing the bundle. Defaults to ca.crt.
	// +kubebuilder:default=ca.crt
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	// +optional
	Key string `json:"key,omitempty"`
}

// OriginHTTP configures HTTP requests sent to the origin.
type OriginHTTP struct {
	// HostHeader overrides the HTTP Host header, with an optional port.
	// +kubebuilder:validation:MaxLength=260
	// +kubebuilder:validation:Pattern=`^([a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?)*\.?|\[[a-fA-F0-9.]*:[a-fA-F0-9.:]*:[a-fA-F0-9.]*\])(:[0-9]{1,5})?$`
	// +optional
	HostHeader string `json:"hostHeader,omitempty"`

	// HTTP2 enables HTTP/2 for an HTTPS origin.
	// +optional
	HTTP2 bool `json:"http2,omitempty"`
}

// OriginTimeouts configures connection and TLS handshake limits. A supplied
// timeout must be a whole number of seconds from 1 to 3600.
type OriginTimeouts struct {
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Connect *metav1.Duration `json:"connect,omitempty"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +optional
	TLSHandshake *metav1.Duration `json:"tlsHandshake,omitempty"`
}

// AccessPolicyRef points at an existing Cloudflare Access policy.
type AccessPolicyRef struct {
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`
	UUID string `json:"uuid,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name,omitempty"`
}

func (r AccessPolicyRef) IsZero() bool {
	return r.UUID == "" && r.Name == ""
}

// IdentityProviderRef selects an existing identity provider in the Cloudflare account.
// +structType=atomic
// +kubebuilder:validation:XValidation:rule="has(self.name) != has(self.uuid)",message="identity provider reference requires exactly one of name or uuid"
type IdentityProviderRef struct {
	// Name is the exact display name of an identity provider in Cloudflare.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Name string `json:"name,omitempty"`

	// UUID is the canonical Cloudflare identity provider ID.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// +optional
	UUID string `json:"uuid,omitempty"`
}

// AccessAuthentication controls which identity providers an Access application offers.
// +kubebuilder:validation:XValidation:rule="!has(self.instantAuth) || !self.instantAuth || size(self.allowedIdPs) == 1",message="instantAuth requires exactly one allowedIdP"
type AccessAuthentication struct {
	// AllowedIdPs are the identity providers the application permits.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	// +listType=set
	// +required
	AllowedIdPs []IdentityProviderRef `json:"allowedIdPs"`

	// InstantAuth redirects directly to the only allowed identity provider.
	// +optional
	InstantAuth bool `json:"instantAuth,omitempty"`
}

// AccessApplicationPolicyBinding references one policy attached to an Access
// application. The policy ref shape stays shared with the legacy top-level
// access.policyRef field. Supply policy references in a policies list.
//
// +kubebuilder:validation:XValidation:rule="(has(self.policyRef.uuid) && size(self.policyRef.uuid) > 0) != (has(self.policyRef.name) && size(self.policyRef.name) > 0)",message="policyRef requires exactly one of uuid or name"
type AccessApplicationPolicyBinding struct {
	// +kubebuilder:validation:Required
	PolicyRef AccessPolicyRef `json:"policyRef"`

	// Bypass declares that the referenced policy must use Cloudflare's Bypass
	// decision. It is supported for routed hostname defaults and prefixes.
	// If verified, Cloudflare Access enforces the policy at the edge and
	// cloudflared does not require a JWT for routes using that application.
	// +optional
	Bypass bool `json:"bypass,omitempty"`
}

// AccessApplicationDomain is one canonical self-hosted domain target for an
// Access application.
//
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern=`^[^\s?#:]+(?:/[^\s?#:]*)?$`
type AccessApplicationDomain string

// AccessApplicationTarget describes one Cloudflare Access self-hosted
// application owned by a CloudflareExposure.
type AccessApplicationTarget struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Domains is the ordered list of self-hosted domain targets for this Access
	// application. The first entry is the Cloudflare primary domain.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +listType=atomic
	Domains []AccessApplicationDomain `json:"domains"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:XValidation:rule="self.all(binding, !has(binding.bypass) || !binding.bypass)",message="bypass is only supported in routed Access policies"
	Policies []AccessApplicationPolicyBinding `json:"policies"`

	// Authentication replaces the Exposure and profile defaults for this application.
	// +optional
	Authentication *AccessAuthentication `json:"authentication,omitempty"`
}

// AccessSpec controls Cloudflare Access protection.
type AccessSpec struct {
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// +kubebuilder:validation:Optional
	PolicyRef *AccessPolicyRef `json:"policyRef,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +listType=map
	// +listMapKey=name
	Applications []AccessApplicationTarget `json:"applications,omitempty"`

	// Policies are the hostname's default Access policy bindings for native routes.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +optional
	Policies []AccessApplicationPolicyBinding `json:"policies,omitempty"`

	// Authentication sets the default for Access applications on the hostname.
	// +optional
	Authentication *AccessAuthentication `json:"authentication,omitempty"`
}

// RouteMatch selects an absolute literal path. Prefix matches include a path
// and its descendants. An exact match selects only that path.
type RouteMatch struct {
	// PathPrefix matches on segment boundaries. The default origin handles
	// paths outside all routes.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._~-]+)+$`
	// +optional
	PathPrefix string `json:"pathPrefix,omitempty"`

	// ExactPath matches only the supplied path, including the root path "/".
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(/|(/[A-Za-z0-9._~-]+)+)$`
	// +optional
	ExactPath string `json:"exactPath,omitempty"`
}

// RouteAccessSpec overrides the inherited Access rules for a path prefix.
//
// +kubebuilder:validation:XValidation:rule="(has(self.public) && self.public) != (has(self.policies) || has(self.authentication))",message="route access requires either public: true or policies or authentication, and public routes cannot configure policies or authentication"
type RouteAccessSpec struct {
	// Public allows unauthenticated requests to this prefix.
	// +optional
	Public bool `json:"public,omitempty"`

	// Policies replace the inherited policy bindings for this prefix.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +optional
	Policies []AccessApplicationPolicyBinding `json:"policies,omitempty"`

	// Authentication replaces the Exposure and profile defaults for this prefix.
	// When policies are omitted, the application uses the enclosing policies.
	// +optional
	Authentication *AccessAuthentication `json:"authentication,omitempty"`
}

// ExposureRoute publishes requests for one path or path prefix to an origin.
//
// +kubebuilder:validation:XValidation:rule="!has(self.match.exactPath) || !has(self.access)",message="exactPath routes must inherit Access"
type ExposureRoute struct {
	// Name identifies this route across updates. The name "default" is reserved
	// for the fallback origin.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self != 'default'",message="route name default is reserved for the fallback origin"
	// +required
	Name string `json:"name"`

	// +required
	// +kubebuilder:validation:XValidation:rule="has(self.pathPrefix) != has(self.exactPath)",message="match requires exactly one of pathPrefix or exactPath"
	// +kubebuilder:validation:XValidation:rule="!has(self.pathPrefix) || !(self.pathPrefix.endsWith('/.') || self.pathPrefix.endsWith('/..') || self.pathPrefix.contains('/./') || self.pathPrefix.contains('/../'))",message="pathPrefix must not contain dot segments"
	// +kubebuilder:validation:XValidation:rule="!has(self.exactPath) || !(self.exactPath.endsWith('/.') || self.exactPath.endsWith('/..') || self.exactPath.contains('/./') || self.exactPath.contains('/../'))",message="exactPath must not contain dot segments"
	Match RouteMatch `json:"match"`

	// +required
	// +kubebuilder:validation:XValidation:rule="!has(self.routingMode) && has(self.protocol) && has(self.host) && has(self.port)",message="route origin requires protocol, host, and port and forbids routingMode"
	// +kubebuilder:validation:XValidation:rule="(has(self.protocol) && self.protocol == 'https') || (!has(self.tls) && (!has(self.http) || !has(self.http.http2) || !self.http.http2) && (!has(self.timeouts) || !has(self.timeouts.tlsHandshake)))",message="origin.tls, origin.http.http2, and origin.timeouts.tlsHandshake require HTTPS"
	// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.caBundleRef) || !has(self.tls.verify) || self.tls.verify",message="origin.tls.caBundleRef requires TLS verification"
	// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.serverName) || self.tls.serverName.matches('[a-zA-Z]')",message="origin.tls.serverName must be a DNS hostname"
	// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.caBundleRef) || !has(self.tls.caBundleRef.key) || (self.tls.caBundleRef.key != '.' && !self.tls.caBundleRef.key.startsWith('..'))",message="origin.tls.caBundleRef.key must be a valid ConfigMap key"
	// +kubebuilder:validation:XValidation:rule="!has(self.timeouts) || !has(self.timeouts.connect) || [duration(self.timeouts.connect)].all(d, d >= duration('1s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="origin.timeouts.connect must be a whole number of seconds between 1 and 3600"
	// +kubebuilder:validation:XValidation:rule="!has(self.timeouts) || !has(self.timeouts.tlsHandshake) || [duration(self.timeouts.tlsHandshake)].all(d, d >= duration('1s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="origin.timeouts.tlsHandshake must be a whole number of seconds between 1 and 3600"
	Origin OriginSpec `json:"origin"`

	// Access inherits the closest enclosing prefix's policy or the hostname
	// default when omitted.
	// +optional
	Access *RouteAccessSpec `json:"access,omitempty"`

	// HealthCheck overrides the probe default from the exposure profile.
	// +optional
	HealthCheck *HealthCheckSpec `json:"healthCheck,omitempty"`

	// RequiredForFailover includes this route's health check in failover
	// evaluation. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	RequiredForFailover *bool `json:"requiredForFailover,omitempty"`
}

// EffectiveRequiredForFailover applies the default to a route that has not
// passed through admission.
func (r ExposureRoute) EffectiveRequiredForFailover() bool {
	return r.RequiredForFailover == nil || *r.RequiredForFailover
}

// PromotionPolicy controls how a Standby is allowed to become Primary.
type PromotionPolicy string

const (
	// PromotionAutomatic is the default liveness-driven behaviour: a Standby
	// auto-acquires the lease on TTL expiry. Correct for stateless /
	// warm-replica services where the standby can serve the moment the
	// primary stops renewing.
	PromotionAutomatic PromotionPolicy = "Automatic"
	// PromotionManual suppresses every automatic acquire — on lease expiry
	// and on an absent day-1 lease alike. The only promotion trigger,
	// including the first election, is the cfzt.reid.ee/force-promote token.
	// For warm-infra/cold-app stateful services (e.g. an app scaled to 0 over
	// a CNPG replica) where failover must follow out-of-band recovery (DB
	// promotion, scale-up) and be a deliberate act, not a reaction to a
	// missed lease renewal.
	PromotionManual PromotionPolicy = "Manual"
	// PromotionHealthAware requires sustained connector-side health evidence
	// and matching configuration before a Standby can acquire the lease.
	PromotionHealthAware PromotionPolicy = "HealthAware"
)

const (
	// ConfigurationObserve reports the cross-site configuration comparison.
	ConfigurationObserve = "Observe"
	// ConfigurationRequireMatch enforces matching configuration on promotion.
	ConfigurationRequireMatch = "RequireMatch"
	// FailbackManual keeps the current primary when a preferred site recovers.
	FailbackManual = "Manual"
)

// FailoverSpec opts an Exposure into active-passive failover. Exposures with
// matching spec.failover.group and distinct site IDs share a hostname. The
// coordinator grants the primary site a lease to manage the shared CNAME and
// Access applications.
//
// +kubebuilder:validation:XValidation:rule="(has(self.promotionPolicy) && self.promotionPolicy == 'HealthAware') || (!has(self.priority) && !has(self.failback) && !has(self.cooldown) && !has(self.maintenance))",message="priority, failback, cooldown, and maintenance require promotionPolicy: HealthAware"
type FailoverSpec struct {
	// Group is the cross-cluster identity for this logical exposure. It is
	// an immutable RFC 1123 label of 3 to 63 characters.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Group string `json:"group"`

	// LeaseSeconds is the coordinator lease duration. The primary renews
	// after half the interval. Defaults to 60 seconds, with a range of 30 to 600.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=600
	LeaseSeconds int32 `json:"leaseSeconds,omitempty"`

	// PromotionPolicy controls how this site becomes primary. Automatic
	// (the default) acquires a lease when one is absent or expired. Manual
	// requires a fresh cfzt.reid.ee/force-promote annotation token for every
	// promotion, including the initial election. HealthAware uses sustained
	// health evidence to decide when to acquire or stop renewing a lease.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=Automatic;Manual;HealthAware
	// +kubebuilder:default=Automatic
	PromotionPolicy PromotionPolicy `json:"promotionPolicy,omitempty"`

	// ConfigurationPolicy controls whether promotion requires matching the
	// cross-site configuration recorded by the coordinator. HealthAware
	// always requires a match.
	// +kubebuilder:default=Observe
	// +kubebuilder:validation:Enum=Observe;RequireMatch
	// +optional
	ConfigurationPolicy string `json:"configurationPolicy,omitempty"`

	// ReadinessGates require current evidence from administrator-allowlisted
	// Kubernetes objects in the exposure's namespace before acquiring the lease.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	ReadinessGates []ReadinessGate `json:"readinessGates,omitempty"`

	// Priority prefers sites with higher values in HealthAware elections.
	// An omitted priority is zero.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	// +optional
	Priority int32 `json:"priority,omitempty"`

	// Health configures sustained health windows. For Automatic and Manual,
	// it enables local health promotion observations.
	// +optional
	Health *FailoverHealthSpec `json:"health,omitempty"`

	// Failback configures HealthAware recovery after a site loses the lease.
	// +optional
	Failback *FailbackSpec `json:"failback,omitempty"`

	// Cooldown is how long a site waits before it can acquire again after
	// draining. Defaults to 10 minutes when omitted.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('24h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="cooldown must be a whole number of seconds between 1 and 86400"
	// +optional
	Cooldown metav1.Duration `json:"cooldown,omitzero"`

	// Maintenance excludes this site from HealthAware elections.
	// +optional
	Maintenance bool `json:"maintenance,omitempty"`
}

// FailoverHealthSpec configures the hold after the probe thresholds are reached.
type FailoverHealthSpec struct {
	// HealthyFor is how long the origin must remain healthy before promotion.
	// +kubebuilder:default="30s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('24h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="healthyFor must be a whole number of seconds between 1 and 86400"
	// +optional
	HealthyFor metav1.Duration `json:"healthyFor,omitzero"`

	// UnhealthyFor is how long the origin must remain unhealthy before the primary stops renewing.
	// +kubebuilder:default="60s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('24h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="unhealthyFor must be a whole number of seconds between 1 and 86400"
	// +optional
	UnhealthyFor metav1.Duration `json:"unhealthyFor,omitzero"`
}

// FailbackSpec configures recovery of a previously active site.
type FailbackSpec struct {
	// Policy controls failback. Manual leaves a healthy incumbent in place.
	// +kubebuilder:default=Manual
	// +kubebuilder:validation:Enum=Manual
	// +optional
	Policy string `json:"policy,omitempty"`
}

// EffectiveConfigurationPolicy returns the comparison policy used for promotion.
func (s FailoverSpec) EffectiveConfigurationPolicy() string {
	if s.PromotionPolicy == PromotionHealthAware {
		return ConfigurationRequireMatch
	}
	return cmp.Or(s.ConfigurationPolicy, ConfigurationObserve)
}

// EffectiveHealthyFor returns the configured healthy hold or its default.
func (s FailoverSpec) EffectiveHealthyFor() time.Duration {
	const defaultHealthyFor = 30 * time.Second
	if s.Health == nil {
		return defaultHealthyFor
	}
	return cmp.Or(s.Health.HealthyFor.Duration, defaultHealthyFor)
}

// EffectiveUnhealthyFor returns the configured unhealthy hold or its default.
func (s FailoverSpec) EffectiveUnhealthyFor() time.Duration {
	const defaultUnhealthyFor = time.Minute
	if s.Health == nil {
		return defaultUnhealthyFor
	}
	return cmp.Or(s.Health.UnhealthyFor.Duration, defaultUnhealthyFor)
}

// EffectiveCooldown returns the configured failback cooldown or its default.
func (s FailoverSpec) EffectiveCooldown() time.Duration {
	return cmp.Or(s.Cooldown.Duration, 10*time.Minute)
}

// ReadinessGate names one condition on a same-namespace Kubernetes object.
type ReadinessGate struct {
	// APIVersion is the non-core API group and version of the referenced object.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=317
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*/[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self.indexOf('/') <= 253",message="apiVersion group must be at most 253 characters"
	APIVersion string `json:"apiVersion"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z0-9]*$`
	Kind string `json:"kind"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`
	Name string `json:"name"`

	// Condition is the exact type to match in status.conditions.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=316
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self.indexOf('/') <= 253",message="condition prefix must be at most 253 characters"
	Condition string `json:"condition"`

	// Status is the required condition status. Defaults to True.
	// +kubebuilder:default="True"
	// +kubebuilder:validation:Enum=True;False
	// +optional
	Status string `json:"status,omitempty"`

	// MaxAge bounds the age of the condition's probe or heartbeat timestamp.
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('24h'))",message="maxAge must be a duration between 1s and 24h"
	// +optional
	MaxAge metav1.Duration `json:"maxAge,omitzero"`

	// MaxDataAge, when set, also bounds the age of the condition's last
	// verified synchronization timestamp. The maximum is 720h (30 days).
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('720h'))",message="maxDataAge must be a duration between 1s and 720h"
	// +optional
	MaxDataAge *metav1.Duration `json:"maxDataAge,omitempty"`
}

// EffectiveMaxAge returns the configured assessment age limit or its default.
func (g ReadinessGate) EffectiveMaxAge() time.Duration {
	return cmp.Or(g.MaxAge.Duration, 5*time.Minute)
}

// CloudflareExposureSpec defines the desired state of CloudflareExposure.
//
// +kubebuilder:validation:XValidation:rule="(has(self.routes) && !has(self.origin)) || (has(self.sourceRef) && self.sourceRef.kind == 'Service') || (has(self.origin) && (has(self.origin.routingMode) || (has(self.origin.protocol) && has(self.origin.host) && has(self.origin.port))))",message="origin protocol, host, and port are required unless sourceRef.kind is Service or origin.routingMode is set"
// +kubebuilder:validation:XValidation:rule="!has(self.origin) || !has(self.origin.routingMode) || (has(self.sourceRef) && self.sourceRef.kind in ['Gateway', 'HTTPRoute', 'TLSRoute'])",message="origin.routingMode requires a Gateway, HTTPRoute, or TLSRoute sourceRef"
// +kubebuilder:validation:XValidation:rule="!has(self.sourceRef) || (!(self.sourceRef.kind in ['Gateway', 'TLSRoute']) && !has(self.sourceRef.sectionName)) || (has(self.origin) && has(self.origin.routingMode))",message="Gateway and TLSRoute sources and sourceRef.sectionName require origin.routingMode"
// +kubebuilder:validation:XValidation:rule="!has(self.origin) || !has(self.origin.routingMode) || self.origin.routingMode != 'Backend' || (has(self.sourceRef) && self.sourceRef.kind in ['HTTPRoute', 'TLSRoute'])",message="origin.routingMode Backend requires an HTTPRoute or TLSRoute sourceRef"
// +kubebuilder:validation:XValidation:rule="!has(self.sourceRef) || self.sourceRef.kind != 'TLSRoute' || (has(self.origin) && has(self.origin.protocol) && self.origin.protocol == 'https')",message="TLSRoute sources require origin.protocol https"
// +kubebuilder:validation:XValidation:rule="has(self.hostname) || (has(self.sourceRef) && self.sourceRef.kind in ['Gateway', 'HTTPRoute', 'TLSRoute'] && (!has(self.access) || !self.access.enabled))",message="hostname is required unless sourceRef references a Gateway API resource and access is disabled"
// +kubebuilder:validation:XValidation:rule="!has(self.origin) || !has(self.origin.routingMode) || !has(self.hostname) || !self.hostname.startsWith('*.')",message="origin.routingMode requires a concrete hostname"
// +kubebuilder:validation:XValidation:rule="has(self.routes) || !has(self.access) || !self.access.enabled || (has(self.hostname) && size(self.hostname) > 0 && has(self.access.applications) && size(self.access.applications) > 0)",message="access.enabled=true requires spec.hostname and access.applications[]"
// +kubebuilder:validation:XValidation:rule="!has(self.access) || !has(self.access.policyRef)",message="access.policyRef was removed in v1alpha1; use access.applications[]"
// +kubebuilder:validation:XValidation:rule="!has(self.access) || !self.access.enabled || !has(self.access.applications) || (has(self.hostname) && self.access.applications.all(app, app.domains.all(domain, domain == self.hostname || domain.startsWith(self.hostname + '/'))))",message="access.applications[].domains must equal spec.hostname or start with spec.hostname + \"/\""
// +kubebuilder:validation:XValidation:rule="has(oldSelf.hostname) ? (has(self.hostname) && self.hostname == oldSelf.hostname) : (!has(self.hostname) || (has(self.sourceRef) && self.sourceRef.kind in ['Gateway', 'HTTPRoute', 'TLSRoute']))",message="hostname is immutable except when initially derived from a Gateway API sourceRef"
// +kubebuilder:validation:XValidation:rule="self.tunnelRef.name == oldSelf.tunnelRef.name",message="tunnelRef.name is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.sourceRef) == has(oldSelf.sourceRef) && (!has(self.sourceRef) || self.sourceRef == oldSelf.sourceRef)",message="sourceRef is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.failover) == has(oldSelf.failover) && (!has(self.failover) || self.failover.group == oldSelf.failover.group)",message="failover membership is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.routes) == has(oldSelf.routes)",message="routes mode is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || (has(self.access) && self.access.enabled) == (has(oldSelf.access) && oldSelf.access.enabled)",message="access.enabled is immutable when routes are configured"
// +kubebuilder:validation:XValidation:rule="has(self.routes) || has(self.healthCheck) || has(self.profileRef) || !has(self.failover) || (!has(self.failover.health) && (!has(self.failover.promotionPolicy) || self.failover.promotionPolicy != 'HealthAware'))",message="HealthAware and failover.health require spec.healthCheck or spec.profileRef"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || !has(self.failover) || (!has(self.failover.health) && (!has(self.failover.promotionPolicy) || self.failover.promotionPolicy != 'HealthAware')) || has(self.origin) || self.routes.exists(route, !has(route.requiredForFailover) || route.requiredForFailover)",message="HealthAware and failover.health require at least one participating route or a fallback origin"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || !has(self.failover) || (!has(self.failover.health) && (!has(self.failover.promotionPolicy) || self.failover.promotionPolicy != 'HealthAware')) || has(self.profileRef) || ((!has(self.origin) || has(self.healthCheck)) && self.routes.all(route, (has(route.requiredForFailover) && !route.requiredForFailover) || has(route.healthCheck)))",message="HealthAware and failover.health require health checks for every participating route and the fallback origin, supplied inline or through spec.profileRef"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || !has(self.sourceRef)",message="routes and sourceRef are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || (has(self.hostname) && !self.hostname.startsWith('*.'))",message="routes require a concrete hostname"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || !has(self.healthCheck) || has(self.origin)",message="spec.healthCheck requires the fallback origin when routes are configured"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || !has(self.access) || !has(self.access.applications)",message="routes and access.applications are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!has(self.access) || !has(self.access.authentication) || self.access.enabled",message="access.authentication requires access.enabled=true"
// +kubebuilder:validation:XValidation:rule="!has(self.access) || !has(self.access.policies) || (has(self.routes) && self.access.enabled)",message="access.policies requires routes and access.enabled=true"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || !has(self.access) || !self.access.enabled || has(self.access.policies)",message="access.enabled=true requires access.policies when routes are configured"
// +kubebuilder:validation:XValidation:rule="!has(self.routes) || (has(self.access) && self.access.enabled) || self.routes.all(route, !has(route.access))",message="route access overrides require access.enabled=true"
type CloudflareExposureSpec struct {
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=120
	DisplayName string `json:"displayName,omitempty"`

	// Hostname is the public hostname published through the tunnel. It accepts a
	// multi-label RFC 1123 hostname or a single-leading-label wildcard
	// (e.g. "*.example.com"). Single-label values are rejected: at least two
	// non-wildcard labels must remain, and the wildcard may only be the leftmost
	// label (so "example.com" and "*.example.com" are valid, while "com", "*",
	// and "*.com" are rejected). Each label is at most 63 characters.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^(\*\.)?[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`
	Hostname string `json:"hostname,omitempty"`

	// +kubebuilder:validation:Required
	TunnelRef TunnelRef `json:"tunnelRef"`

	// +kubebuilder:validation:Optional
	SourceRef *SourceRef `json:"sourceRef,omitempty"`

	// ProfileRef names a CloudflareExposureProfile in this namespace.
	// +optional
	ProfileRef *ExposureProfileRef `json:"profileRef,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:XValidation:rule="!has(self.routingMode) || has(self.protocol)",message="origin.protocol is required with origin.routingMode"
	// +kubebuilder:validation:XValidation:rule="!has(self.routingMode) || self.routingMode != 'Backend' || has(self.host) == has(self.port)",message="origin.routingMode Backend requires both origin.host and origin.port when overriding the backend"
	// +kubebuilder:validation:XValidation:rule="(has(self.protocol) && self.protocol == 'https') || (!has(self.tls) && (!has(self.http) || !has(self.http.http2) || !self.http.http2) && (!has(self.timeouts) || !has(self.timeouts.tlsHandshake)))",message="origin.tls, origin.http.http2, and origin.timeouts.tlsHandshake require HTTPS"
	// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.caBundleRef) || !has(self.tls.verify) || self.tls.verify",message="origin.tls.caBundleRef requires TLS verification"
	// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.serverName) || self.tls.serverName.matches('[a-zA-Z]')",message="origin.tls.serverName must be a DNS hostname"
	// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.caBundleRef) || !has(self.tls.caBundleRef.key) || (self.tls.caBundleRef.key != '.' && !self.tls.caBundleRef.key.startsWith('..'))",message="origin.tls.caBundleRef.key must be a valid ConfigMap key"
	// +kubebuilder:validation:XValidation:rule="!has(self.timeouts) || !has(self.timeouts.connect) || [duration(self.timeouts.connect)].all(d, d >= duration('1s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="origin.timeouts.connect must be a whole number of seconds between 1 and 3600"
	// +kubebuilder:validation:XValidation:rule="!has(self.timeouts) || !has(self.timeouts.tlsHandshake) || [duration(self.timeouts.tlsHandshake)].all(d, d >= duration('1s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="origin.timeouts.tlsHandshake must be a whole number of seconds between 1 and 3600"
	Origin *OriginSpec `json:"origin,omitempty"`

	// Routes map URL paths to origins. Exact matches and longer matching
	// prefixes take precedence. Origin is the fallback when no route matches.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.map(route, has(route.match.pathPrefix) ? route.match.pathPrefix : (has(route.match.exactPath) ? route.match.exactPath : '')).all(path, self.exists_one(route, (has(route.match.pathPrefix) && route.match.pathPrefix == path) || (has(route.match.exactPath) && route.match.exactPath == path)))",message="route match paths must be unique"
	// +listType=map
	// +listMapKey=name
	// +optional
	Routes []ExposureRoute `json:"routes,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default={}
	Access AccessSpec `json:"access,omitempty"`

	// Failover configures shared ownership through the coordinator. Set group
	// membership when creating the Exposure.
	// +kubebuilder:validation:Optional
	Failover *FailoverSpec `json:"failover,omitempty"`

	// HealthCheck enables origin health observations from the tunnel's connectors.
	// +optional
	HealthCheck *HealthCheckSpec `json:"healthCheck,omitempty"`
}

// ExposureCloudflareStatus records Cloudflare-side resources for one exposure.
type ExposureCloudflareStatus struct {
	// +listType=map
	// +listMapKey=name
	// +optional
	AccessApplications []ExposureAccessApplicationStatus `json:"accessApplications,omitempty"`

	// RoutesAccessHash identifies the last observed Access configuration for native routes.
	// +optional
	RoutesAccessHash string `json:"routesAccessHash,omitempty"`

	// RoutesAccessReady reports whether the desired native route Access configuration is ready.
	// +optional
	RoutesAccessReady bool `json:"routesAccessReady,omitempty"`

	// RoutesAccessObservedGeneration is the exposure generation whose route Access was verified.
	// +optional
	RoutesAccessObservedGeneration int64 `json:"routesAccessObservedGeneration,omitempty"`

	// RoutesAccessRouteHash binds verification to the accepted logical route and profile revision.
	// +optional
	RoutesAccessRouteHash string `json:"routesAccessRouteHash,omitempty"`

	// RoutesAccessTunnelID is the tunnel whose ingress publication was verified.
	// +optional
	RoutesAccessTunnelID string `json:"routesAccessTunnelId,omitempty"`

	// RoutesAccessLeaseGeneration is the failover acquisition generation whose Access was verified.
	// +optional
	RoutesAccessLeaseGeneration int64 `json:"routesAccessLeaseGeneration,omitempty"`

	PublicHostnameRouteHash string `json:"publicHostnameRouteHash,omitempty"`
	DnsRecordId             string `json:"dnsRecordId,omitempty"`
}

// ExposureAccessApplicationStatus records one reconciled Access application for
// a CloudflareExposure.
type ExposureAccessApplicationStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// +kubebuilder:validation:Optional
	AppID string `json:"appId,omitempty"`

	// +kubebuilder:validation:Optional
	CanonicalDomainHash string `json:"canonicalDomainHash,omitempty"`

	// +kubebuilder:validation:Optional
	PolicyHash string `json:"policyHash,omitempty"`

	// AuthenticationManaged records that this application ID has had its
	// identity provider settings managed by the Exposure.
	// +optional
	AuthenticationManaged bool `json:"authenticationManaged,omitempty"`
}

// ExposureFailoverStatus records the last observed coordinator lease state.
// Empty when spec.failover is unset.
type ExposureFailoverStatus struct {
	// Role is this site's current failover role.
	// +kubebuilder:validation:Enum=Unknown;Standby;Primary
	Role string `json:"role,omitempty"`

	// SiteID is this operator process's --site-id, recorded on every
	// status write so external operators can correlate role + identity.
	SiteID string `json:"siteId,omitempty"`

	// LeaseOwner is the site-id last observed holding the lease (may be
	// this site or a peer).
	LeaseOwner string `json:"leaseOwner,omitempty"`

	// LeaseExpiresAt is the lease expiry reported by the coordinator.
	LeaseExpiresAt *metav1.Time `json:"leaseExpiresAt,omitempty"`

	// LeaseRenewedAt is the last successful renewal by this site as
	// Primary; empty on Standby.
	LeaseRenewedAt *metav1.Time `json:"leaseRenewedAt,omitempty"`

	// LastRoleTransitionAt records the most recent Role change observed
	// by this site.
	LastRoleTransitionAt *metav1.Time `json:"lastRoleTransitionAt,omitempty"`

	// ObservedPrimaryTunnelID is the Cloudflare tunnel ID the current
	// primary registered with the coordinator.
	ObservedPrimaryTunnelID string `json:"observedPrimaryTunnelId,omitempty"`

	// LastForcePromoteToken is the most recent cfzt.reid.ee/force-promote
	// annotation value the coordinator honored for this site. The
	// coordinator deduplicates force-promote tokens per site.
	LastForcePromoteToken string `json:"lastForcePromoteToken,omitempty"`

	// HealthDecision is the last observed HealthAware promotion decision.
	HealthDecision string `json:"healthDecision,omitempty"`

	// CooldownUntil is the earliest time this site can acquire after draining.
	CooldownUntil *metav1.Time `json:"cooldownUntil,omitempty"`
}

// PromotionStatus records the evidence used to evaluate promotion eligibility.
type PromotionStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ConfigurationFingerprint represents the effective local configuration.
	ConfigurationFingerprint string `json:"configurationFingerprint,omitempty"`

	// ConfigurationMatch records the coordinator's comparison against the
	// configuration confirmed by the primary.
	// +kubebuilder:validation:Enum=True;False;Unknown
	// +optional
	ConfigurationMatch  metav1.ConditionStatus `json:"configurationMatch,omitempty"`
	ConfigurationReason string                 `json:"configurationReason,omitempty"`
	EvaluatedAt         *metav1.Time           `json:"evaluatedAt,omitempty"`

	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=index
	// +optional
	ReadinessGates []ReadinessGateStatus `json:"readinessGates,omitempty"`
}

// ReadinessGateStatus records the evaluation of one configured gate.
type ReadinessGateStatus struct {
	// Index is the zero-based position of the gate in spec.failover.readinessGates.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=7
	// +required
	Index int32 `json:"index"`

	// Status is True when the evidence satisfies the gate's requirements.
	// +kubebuilder:validation:Enum=True;False;Unknown
	// +required
	Status metav1.ConditionStatus `json:"status"`
	Reason string                 `json:"reason,omitempty"`

	// ObservedAt is the condition's probe or heartbeat time.
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`

	// LastVerifiedTime is the condition's last verified synchronization time.
	LastVerifiedTime *metav1.Time `json:"lastVerifiedTime,omitempty"`
}

// CloudflareExposureStatus defines the observed state of CloudflareExposure.
type CloudflareExposureStatus struct {
	Cloudflare ExposureCloudflareStatus `json:"cloudflare,omitempty"`

	// Failover is this site's last observation of the coordinator lease.
	// Empty when spec.failover is unset.
	Failover ExposureFailoverStatus `json:"failover,omitempty"`

	// Promotion records the last promotion evaluation, when failover is configured.
	// +optional
	Promotion *PromotionStatus `json:"promotion,omitempty"`

	// HealthCheck records the last origin health observation, when enabled.
	// +optional
	HealthCheck *HealthCheckStatus `json:"healthCheck,omitempty"`

	// RouteHealth records the latest health evidence for each monitored route.
	// The fallback origin, when monitored, is named "default".
	// +kubebuilder:validation:MaxItems=9
	// +listType=map
	// +listMapKey=name
	// +optional
	RouteHealth []RouteHealthStatus `json:"routeHealth,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RouteHealthStatus records one native route's latest health evidence.
type RouteHealthStatus struct {
	// +required
	Name string `json:"name"`

	// +required
	HealthCheck HealthCheckStatus `json:"healthCheck"`

	// Status indicates whether the available probe evidence is healthy.
	// +kubebuilder:validation:Enum=True;False;Unknown
	// +optional
	Status metav1.ConditionStatus `json:"status,omitempty"`

	// Reason identifies the latest health assessment.
	// +optional
	Reason string `json:"reason,omitempty"`

	// ExpiresAt is the freshness deadline for this route's last probe.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cfe
// +kubebuilder:printcolumn:name=Hostname,type=string,JSONPath=`.spec.hostname`
// +kubebuilder:printcolumn:name=Tunnel,type=string,JSONPath=`.spec.tunnelRef.name`
// +kubebuilder:printcolumn:name=Access,type=boolean,JSONPath=`.spec.access.enabled`
// +kubebuilder:printcolumn:name=Role,type=string,JSONPath=`.status.failover.role`
// +kubebuilder:printcolumn:name=Ready,type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name=Age,type=date,JSONPath=`.metadata.creationTimestamp`

// CloudflareExposure is the Schema for the cloudflareexposures API.
type CloudflareExposure struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec CloudflareExposureSpec `json:"spec"`

	// +optional
	Status CloudflareExposureStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// CloudflareExposureList contains a list of CloudflareExposure.
type CloudflareExposureList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []CloudflareExposure `json:"items"`
}

func init() {
	register(&CloudflareExposure{}, &CloudflareExposureList{})
}
