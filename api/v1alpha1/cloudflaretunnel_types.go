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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// CredentialsSecretKeys selects the account ID and the coordinator site token
// from the referenced Secret.
type CredentialsSecretKeys struct {
	// +kubebuilder:validation:Optional
	// +kubebuilder:default="accountId"
	// +kubebuilder:validation:MaxLength=253
	AccountId string `json:"accountId,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default="coordinatorToken"
	// +kubebuilder:validation:MaxLength=253
	CoordinatorToken string `json:"coordinatorToken,omitempty"`
}

// CredentialsSecretRef identifies the Secret holding coordinator credentials in
// the cloudflared namespace.
type CredentialsSecretRef struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default={}
	Keys CredentialsSecretKeys `json:"keys,omitempty"`
}

// DnsSpec controls DNS management behaviour.
type DnsSpec struct {
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=true
	Manage bool `json:"manage"`
}

// CloudflaredSpec controls the cloudflared DaemonSet deployed by the operator.
//
// +kubebuilder:validation:XValidation:rule="!has(self.image) || !self.image.endsWith(':latest')",message="cloudflared.image must not use the :latest tag"
type CloudflaredSpec struct {
	// +kubebuilder:validation:Optional
	// +kubebuilder:default="cfzt-system"
	// +kubebuilder:validation:MaxLength=253
	Namespace string `json:"namespace,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+(:[a-zA-Z0-9._-]+)?$`
	Image string `json:"image,omitempty"`

	// +kubebuilder:validation:Optional
	HostNetwork bool `json:"hostNetwork,omitempty"`

	// +kubebuilder:validation:Optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// +kubebuilder:validation:Optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// +kubebuilder:validation:Optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// +kubebuilder:validation:Optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
}

// CloudflareTunnelSpec defines the desired state of CloudflareTunnel.
//
// +kubebuilder:validation:XValidation:rule="self.tunnelName == oldSelf.tunnelName",message="tunnelName is immutable"
type CloudflareTunnelSpec struct {
	// +kubebuilder:validation:Required
	CredentialsSecretRef CredentialsSecretRef `json:"credentialsSecretRef"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=106
	TunnelName string `json:"tunnelName"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default={}
	Dns DnsSpec `json:"dns,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default={}
	Cloudflared CloudflaredSpec `json:"cloudflared,omitempty"`
}

// TokenSecretRef holds the name of the Secret that stores the tunnel token.
type TokenSecretRef struct {
	Name string `json:"name"`
}

// RouteStatus records the last-written ingress configuration for one CloudflareExposure.
type RouteStatus struct {
	ExposureUid   types.UID   `json:"exposureUid"`
	Namespace     string      `json:"namespace"`
	Name          string      `json:"name"`
	Hostname      string      `json:"hostname"`
	Hash          string      `json:"hash"`
	LastWrittenAt metav1.Time `json:"lastWrittenAt"`

	// SourceHash binds health evidence to the Gateway API dependencies and the
	// exposure profile's UID and generation, when present. It is a lowercase
	// SHA-256 hex digest independent of the ingress rule hash.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +optional
	SourceHash string `json:"sourceHash,omitempty"`

	// LastAppliedOrigin records the resolved origin used by the last successful ingress write.
	// +optional
	LastAppliedOrigin *OriginSpec `json:"lastAppliedOrigin,omitempty"`

	// CAHash is the lowercase SHA-256 hex digest of the CA bundle bytes used for this rule.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +optional
	CAHash string `json:"caHash,omitempty"`

	// PathOrigins records the accepted origin and request path for each native route.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	// +optional
	PathOrigins []PathOriginStatus `json:"pathOrigins,omitempty"`

	// FallbackReason records why the fallback origin is unavailable.
	// +optional
	FallbackReason string `json:"fallbackReason,omitempty"`

	// AccessBlocked indicates that ingress returns 503 pending Access verification.
	// +optional
	AccessBlocked bool `json:"accessBlocked,omitempty"`

	// RoutesAccessHash identifies the intended Access configuration at the ingress write.
	// +optional
	RoutesAccessHash string `json:"routesAccessHash,omitempty"`

	// AccessAppID identifies the verified application for the fallback rule.
	// +optional
	AccessAppID string `json:"accessAppId,omitempty"`

	// AccessBypass indicates that the verified application has an explicit
	// Bypass binding and cloudflared omits JWT validation for the fallback.
	// +optional
	AccessBypass bool `json:"accessBypass,omitempty"`
}

// PathOriginStatus records the last accepted native route.
type PathOriginStatus struct {
	// +required
	Name string `json:"name"`

	// +required
	Match RouteMatch `json:"match"`

	// Hash identifies the ingress configuration for this path.
	// +optional
	Hash string `json:"hash,omitempty"`

	// CAHash is the SHA-256 hex digest of the CA bundle bytes for this path.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +optional
	CAHash string `json:"caHash,omitempty"`

	// AccessAppID identifies the verified application for this path rule.
	// +optional
	AccessAppID string `json:"accessAppId,omitempty"`

	// AccessBypass indicates that the verified application has an explicit
	// Bypass binding and cloudflared omits JWT validation for this path.
	// +optional
	AccessBypass bool `json:"accessBypass,omitempty"`

	// LastAppliedOrigin is the origin resolved at the last successful ingress write.
	// +optional
	LastAppliedOrigin *OriginSpec `json:"lastAppliedOrigin,omitempty"`

	// Reason records why this route's origin is unavailable.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// CloudflareTunnelStatus defines the observed state of CloudflareTunnel.
type CloudflareTunnelStatus struct {
	TunnelId       string         `json:"tunnelId,omitempty"`
	TokenSecretRef TokenSecretRef `json:"tokenSecretRef,omitempty"`
	DnsMode        string         `json:"dnsMode,omitempty"`
	// +optional
	IngressDocHash string        `json:"ingressDocHash,omitempty"`
	Routes         []RouteStatus `json:"routes,omitempty"`

	// IngressObservedGeneration is the tunnel generation of the verified ingress document.
	// +optional
	IngressObservedGeneration int64 `json:"ingressObservedGeneration,omitempty"`

	// PendingIngressDocHash marks an ingress configuration write awaiting confirmation.
	// +optional
	PendingIngressDocHash string `json:"pendingIngressDocHash,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=cft
// +kubebuilder:printcolumn:name=Tunnel,type=string,JSONPath=`.spec.tunnelName`
// +kubebuilder:printcolumn:name=TunnelID,type=string,JSONPath=`.status.tunnelId`
// +kubebuilder:printcolumn:name=Ready,type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name=Age,type=date,JSONPath=`.metadata.creationTimestamp`

// CloudflareTunnel is the Schema for the cloudflaretunnels API.
type CloudflareTunnel struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec CloudflareTunnelSpec `json:"spec"`

	// +optional
	Status CloudflareTunnelStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// CloudflareTunnelList contains a list of CloudflareTunnel.
type CloudflareTunnelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []CloudflareTunnel `json:"items"`
}

func init() {
	register(&CloudflareTunnel{}, &CloudflareTunnelList{})
}
