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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HealthCheckSpec configures periodic origin probes from Ready connectors.
//
// +kubebuilder:validation:XValidation:rule="duration(self.timeout) <= duration(self.interval)",message="timeout must not exceed interval"
type HealthCheckSpec struct {
	// HTTPGet checks that the origin returns one of the expected status codes.
	// +required
	HTTPGet HTTPGetHealthCheck `json:"httpGet"`

	// Interval is the time between probe rounds, in whole seconds from 5s to 1h.
	// +kubebuilder:default="15s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('5s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="interval must be a whole number of seconds between 5s and 1h"
	// +optional
	Interval metav1.Duration `json:"interval,omitzero"`

	// Timeout bounds a probe round, in whole seconds from 1s to 30s.
	// +kubebuilder:default="5s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('30s') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="timeout must be a whole number of seconds between 1s and 30s"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitzero"`

	// FailureThreshold is the number of consecutive failed rounds required to report an unhealthy origin.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`

	// SuccessThreshold is the number of consecutive successful rounds required to report a healthy origin.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
}

// ExposureProfileHealthCheck configures defaults for periodic origin probes.
// It matches HealthCheckSpec and defaults the HTTP GET method when omitted.
//
// +kubebuilder:validation:XValidation:rule="duration(self.timeout) <= duration(self.interval)",message="timeout must not exceed interval"
type ExposureProfileHealthCheck struct {
	// HTTPGet checks that the origin returns one of the expected status codes.
	// +kubebuilder:default={}
	// +optional
	HTTPGet HTTPGetHealthCheck `json:"httpGet,omitzero"`

	// Interval is the time between probe rounds, in whole seconds from 5s to 1h.
	// +kubebuilder:default="15s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('5s') && d <= duration('1h') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="interval must be a whole number of seconds between 5s and 1h"
	// +optional
	Interval metav1.Duration `json:"interval,omitzero"`

	// Timeout bounds a probe round, in whole seconds from 1s to 30s.
	// +kubebuilder:default="5s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="[duration(self)].all(d, d >= duration('1s') && d <= duration('30s') && (d - duration('1ns')).getSeconds() < d.getSeconds())",message="timeout must be a whole number of seconds between 1s and 30s"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitzero"`

	// FailureThreshold is the number of consecutive failed rounds required to report an unhealthy origin.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`

	// SuccessThreshold is the number of consecutive successful rounds required to report a healthy origin.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
}

// HTTPGetHealthCheck describes a direct HTTP GET to the configured origin.
type HTTPGetHealthCheck struct {
	// Path is an absolute URL path without an authority, query string or fragment.
	// +kubebuilder:default="/"
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^(/|/(?:[A-Za-z0-9._~!$&'()*+,;=:@-]|%[0-9A-Fa-f]{2})(?:[A-Za-z0-9._~!$&'()*+,;=:@/-]|%[0-9A-Fa-f]{2})*)$`
	// +optional
	Path string `json:"path,omitempty"`

	// ExpectedStatusCodes is the set of HTTP status codes that count as success.
	// +kubebuilder:default={200}
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Minimum=100
	// +kubebuilder:validation:items:Maximum=599
	// +listType=set
	// +optional
	ExpectedStatusCodes []int32 `json:"expectedStatusCodes,omitzero"`
}

// Effective applies defaults to a typed value that did not pass through admission.
func (s HealthCheckSpec) Effective() HealthCheckSpec {
	if s.HTTPGet.Path == "" {
		s.HTTPGet.Path = "/"
	}
	if s.HTTPGet.ExpectedStatusCodes == nil {
		s.HTTPGet.ExpectedStatusCodes = []int32{200}
	}
	if s.Interval.Duration == 0 {
		s.Interval.Duration = 15 * time.Second
	}
	if s.Timeout.Duration == 0 {
		s.Timeout.Duration = 5 * time.Second
	}
	if s.FailureThreshold == 0 {
		s.FailureThreshold = 3
	}
	if s.SuccessThreshold == 0 {
		s.SuccessThreshold = 3
	}
	return s
}

// HealthCheckStatus records the latest connector-side evidence for an accepted route.
type HealthCheckStatus struct {
	ObservedGeneration   int64        `json:"observedGeneration,omitempty"`
	RouteHash            string       `json:"routeHash,omitempty"`
	LastProbeTime        *metav1.Time `json:"lastProbeTime,omitempty"`
	ConsecutiveSuccesses int32        `json:"consecutiveSuccesses,omitempty"`
	ConsecutiveFailures  int32        `json:"consecutiveFailures,omitempty"`
	ReadyConnectors      int32        `json:"readyConnectors,omitempty"`
	RespondingConnectors int32        `json:"respondingConnectors,omitempty"`
	HealthyConnectors    int32        `json:"healthyConnectors,omitempty"`
	TLSExpiryTime        *metav1.Time `json:"tlsExpiryTime,omitempty"`
	DurationMillis       int64        `json:"durationMillis,omitempty"`

	// AssessmentTime records the most recent geographic health assessment.
	AssessmentTime *metav1.Time `json:"assessmentTime,omitempty"`
	// HealthySince is the start of the current continuous healthy hold.
	HealthySince *metav1.Time `json:"healthySince,omitempty"`
	// UnhealthySince is the start of the current continuous unhealthy hold.
	UnhealthySince *metav1.Time `json:"unhealthySince,omitempty"`
}
