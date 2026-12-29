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

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ExposureProfileRef identifies a cluster-scoped CloudflareExposureProfile by name.
type ExposureProfileRef struct {
	// +required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// CloudflareExposureProfileSpec configures shared defaults and requirements.
// +kubebuilder:validation:XValidation:rule="has(self.origin) || has(self.healthCheck) || has(self.access) || (has(self.requireAccess) && self.requireAccess)",message="spec must configure origin, healthCheck, access, or requireAccess: true"
type CloudflareExposureProfileSpec struct {
	// Origin configures defaults and TLS requirements for the resolved origin.
	// +optional
	Origin *ExposureProfileOrigin `json:"origin,omitempty"`

	// HealthCheck is used when the exposure omits spec.healthCheck.
	// +optional
	HealthCheck *ExposureProfileHealthCheck `json:"healthCheck,omitempty"`

	// RequireAccess requires the exposure to enable Access and configure an
	// application covering the bare hostname with at least one policy.
	// +optional
	RequireAccess bool `json:"requireAccess,omitempty"`

	// Access provides defaults for Exposures that enable Access.
	// +optional
	Access *ExposureProfileAccess `json:"access,omitempty"`
}

// ExposureProfileAccess sets defaults for Cloudflare Access applications.
type ExposureProfileAccess struct {
	// Authentication configures the default identity providers for Access applications.
	// +required
	Authentication *AccessAuthentication `json:"authentication"`
}

// ExposureProfileOrigin configures shared origin settings.
// +kubebuilder:validation:XValidation:rule="has(self.tls) || has(self.timeouts)",message="origin must configure tls or timeouts"
type ExposureProfileOrigin struct {
	// TLS requires a verified HTTPS origin when present.
	// +optional
	TLS *ExposureProfileTLS `json:"tls,omitempty"`

	// Timeouts are defaults for fields the exposure does not set.
	// +optional
	// +kubebuilder:validation:XValidation:rule="has(self.connect) || has(self.tlsHandshake)",message="timeouts must configure connect or tlsHandshake"
	// +kubebuilder:validation:XValidation:rule="!has(self.connect) || [duration(self.connect)].all(d, d >= duration('1s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="connect must be a whole number of seconds between 1 and 3600"
	// +kubebuilder:validation:XValidation:rule="!has(self.tlsHandshake) || [duration(self.tlsHandshake)].all(d, d >= duration('1s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="tlsHandshake must be a whole number of seconds between 1 and 3600"
	Timeouts *OriginTimeouts `json:"timeouts,omitempty"`
}

// ExposureProfileTLS requires verified HTTPS for the resolved origin.
// +kubebuilder:validation:XValidation:rule="!has(self.verify) || self.verify",message="tls.verify must be true"
// +kubebuilder:validation:XValidation:rule="!has(self.caBundleRef) || !has(self.caBundleRef.key) || (self.caBundleRef.key != '.' && !self.caBundleRef.key.startsWith('..'))",message="tls.caBundleRef.key must be a valid ConfigMap key"
type ExposureProfileTLS struct {
	// Verify defaults to true and cannot be disabled.
	// +optional
	// +kubebuilder:default=true
	Verify *bool `json:"verify,omitempty"`

	// CABundleRef requires each consuming exposure to verify its origin using
	// the named ConfigMap and key in the exposure's namespace.
	// +optional
	CABundleRef *CABundleRef `json:"caBundleRef,omitempty"`
}

// CloudflareExposureProfileStatus records whether the profile's own configuration is valid.
type CloudflareExposureProfileStatus struct {
	// Conditions includes Ready and Progressing.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=cfep
// +kubebuilder:printcolumn:name=Ready,type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name=Age,type=date,JSONPath=`.metadata.creationTimestamp`

// CloudflareExposureProfile shares defaults and requirements across exposures in the cluster.
type CloudflareExposureProfile struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec CloudflareExposureProfileSpec `json:"spec"`
	// +optional
	Status CloudflareExposureProfileStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// CloudflareExposureProfileList contains a list of CloudflareExposureProfile objects.
type CloudflareExposureProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []CloudflareExposureProfile `json:"items"`
}

func init() {
	register(&CloudflareExposureProfile{}, &CloudflareExposureProfileList{})
}
