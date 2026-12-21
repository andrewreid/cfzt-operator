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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	FailoverOperationSwitchover = "Switchover"

	FailoverRequestPending        = "Pending"
	FailoverRequestAwaitingTarget = "AwaitingTarget"
	FailoverRequestVerifying      = "Verifying"
	FailoverRequestSucceeded      = "Succeeded"
	FailoverRequestFailed         = "Failed"
	FailoverRequestTimedOut       = "TimedOut"
	FailoverRequestUncertain      = "Uncertain"
	FailoverRequestCancelled      = "Cancelled"
)

// CloudflareFailoverRequestSpec identifies a single planned failover operation.
// +kubebuilder:validation:XValidation:rule="self.exposureRef == oldSelf.exposureRef && self.operation == oldSelf.operation && self.targetSite == oldSelf.targetSite && duration(self.timeout) == duration(oldSelf.timeout)",message="spec is immutable"
type CloudflareFailoverRequestSpec struct {
	// ExposureRef names the current primary CloudflareExposure in this namespace.
	// +kubebuilder:validation:XValidation:rule="has(self.name) && size(self.name) > 0",message="exposureRef.name is required"
	// +required
	ExposureRef corev1.LocalObjectReference `json:"exposureRef"`

	// Operation is the requested failover operation.
	// +kubebuilder:validation:Enum=Switchover
	// +required
	Operation string `json:"operation"`

	// TargetSite is the coordinator site ID of the intended new primary.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`
	// +required
	TargetSite string `json:"targetSite"`

	// Timeout bounds the operation from creation, in whole seconds from 30s to 1h.
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('30s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="timeout must be a whole number of seconds between 30s and 1h"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitzero"`
}

// EffectiveTimeout returns the requested timeout or its default.
func (s CloudflareFailoverRequestSpec) EffectiveTimeout() time.Duration {
	return cmp.Or(s.Timeout.Duration, 5*time.Minute)
}

// CloudflareFailoverRequestStatus records the bound source, transfer, and verification outcome.
type CloudflareFailoverRequestStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is the current stage or terminal outcome of the operation.
	// +kubebuilder:validation:Enum=Pending;AwaitingTarget;Verifying;Succeeded;Failed;TimedOut;Uncertain;Cancelled
	// +optional
	Phase  string `json:"phase,omitempty"`
	Reason string `json:"reason,omitempty"`

	SourceSite       string `json:"sourceSite,omitempty"`
	ExposureUID      string `json:"exposureUID,omitempty"`
	Group            string `json:"group,omitempty"`
	Hostname         string `json:"hostname,omitempty"`
	SourceTunnelName string `json:"sourceTunnelName,omitempty"`
	SourceTunnelID   string `json:"sourceTunnelID,omitempty"`

	// SourceGeneration is the coordinator lease generation bound to this request.
	SourceGeneration         int64  `json:"sourceGeneration,omitempty"`
	ConfigurationFingerprint string `json:"configurationFingerprint,omitempty"`
	TargetTunnelID           string `json:"targetTunnelID,omitempty"`

	// TargetGeneration is the coordinator lease generation assigned by the handoff.
	TargetGeneration int64 `json:"targetGeneration,omitempty"`

	Deadline    *metav1.Time `json:"deadline,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// Conditions includes Ready, which reports whether the destination was verified.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cfr
// +kubebuilder:printcolumn:name=Exposure,type=string,JSONPath=`.spec.exposureRef.name`
// +kubebuilder:printcolumn:name=Target,type=string,JSONPath=`.spec.targetSite`
// +kubebuilder:printcolumn:name=Phase,type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name=Ready,type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name=Age,type=date,JSONPath=`.metadata.creationTimestamp`

// CloudflareFailoverRequest authorizes a planned switchover from the current primary.
type CloudflareFailoverRequest struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec CloudflareFailoverRequestSpec `json:"spec"`

	// +optional
	Status CloudflareFailoverRequestStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// CloudflareFailoverRequestList contains a list of CloudflareFailoverRequest objects.
type CloudflareFailoverRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []CloudflareFailoverRequest `json:"items"`
}

func init() {
	register(&CloudflareFailoverRequest{}, &CloudflareFailoverRequestList{})
}
