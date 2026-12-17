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

// PostgresBlueGreenReadinessStatus reports only the shared read-only prerequisites.
// Missing, expired or input-mismatched evidence must be treated as Unknown.
type PostgresBlueGreenReadinessStatus struct {
	// State is the result of the completed observation, subject to expiry and receipts.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Ready;NotReady;Unknown
	State string `json:"state"`
	// SourceVersion is the observed authoritative PostgreSQL major.
	// +optional
	SourceVersion string `json:"sourceVersion,omitempty"`
	// TargetVersion is the next operator-supported major, independent of image mappings.
	// +optional
	TargetVersion string `json:"targetVersion,omitempty"`
	// LastCheckedAt is the last completed attempt, including unavailable observations.
	// Input invalidation does not advance this timestamp.
	// +optional
	LastCheckedAt *metav1.Time `json:"lastCheckedAt,omitempty"`
	// ValidUntil is the expiry of this observation and can precede the next due attempt.
	// +optional
	ValidUntil *metav1.Time `json:"validUntil,omitempty"`
	// ObservedGeneration is the parent generation inspected.
	// +optional
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`
	// ObservedProvisionerUID binds the observation to the actual provider inspected.
	// +optional
	ObservedProvisionerUID string `json:"observedProvisionerUID,omitempty"`
	// Reason is a stable, safe explanation of the observation.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Reason string `json:"reason,omitempty"`
	// Message is a bounded explanation and never includes raw transport errors or credentials.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`
}
