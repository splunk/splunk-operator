// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v1

import (
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

const (
	// KVServicePausedAnnotation is the annotation that pauses the reconciliation (triggers
	// an immediate requeue)
	KVServicePausedAnnotation = "kvservice.services.splunk.com/paused"
)

// KVServicePostgresSpec configures the Postgres resources used by KVService.
type KVServicePostgresSpec struct {
	// ClusterRef references the PostgresCluster in this namespace used to provision
	// databases for tenant namespaces that select this KVService.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="has(self.name) && self.name != ''",message="clusterRef.name must not be empty"
	ClusterRef corev1.LocalObjectReference `json:"clusterRef"`
}

// KVServiceSpec defines the desired state of KVService.
// +kubebuilder:validation:XValidation:rule="self.scheme != 'https' || (has(self.certs) && size(self.certs) > 0)",message="spec.certs must contain a serving certificate when spec.scheme is https"
type KVServiceSpec struct {
	// Common workload spec
	enterpriseApi.CommonWorkloadSpec `json:",inline"`

	// Scheme selects the listener protocol. HTTPS requires a serving certificate
	// in Certs. HTTP ignores Certs, including issuance, mounts and rotation watches.
	// The API defaults omitted values to HTTP before validating the required field.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=http;https
	// +kubebuilder:default=http
	Scheme string `json:"scheme"`

	// LivenessProbe overrides HTTP probe timings. Defaults are a 30-second delay,
	// a 1-second timeout, a 5-second period, and a failure threshold of 3.
	// +optional
	// +kubebuilder:default:={"timeoutSeconds":1,"periodSeconds":5,"failureThreshold":3}
	LivenessProbe *enterpriseApi.Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe overrides HTTP probe timings. Defaults are a 30-second delay,
	// a 1-second timeout, a 5-second period, and a failure threshold of 3.
	// +optional
	// +kubebuilder:default:={"timeoutSeconds":1,"periodSeconds":5,"failureThreshold":3}
	ReadinessProbe *enterpriseApi.Probe `json:"readinessProbe,omitempty"`

	// Replicas is the desired number of KVService pods. Defaults to 2 when omitted.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=2
	Replicas *int32 `json:"replicas,omitempty"`

	// Autoscaling configures an operator-managed HorizontalPodAutoscaler.
	// When omitted, replicas are managed directly through spec.replicas.
	// +optional
	Autoscaling *KVServiceAutoscalingSpec `json:"autoscaling,omitempty"`

	// Postgres configures the required PostgresCluster connection for KVService.
	// +kubebuilder:validation:Required
	Postgres KVServicePostgresSpec `json:"postgres"`
}

// KVServiceTenantReason identifies a tenant's last evaluated provisioning outcome.
type KVServiceTenantReason string

const (
	KVServiceTenantReady                 KVServiceTenantReason = "Ready"
	KVServiceTenantDatabasePending       KVServiceTenantReason = "DatabasePending"
	KVServiceTenantDatabaseConflict      KVServiceTenantReason = "DatabaseConflict"
	KVServiceTenantCredentialsPending    KVServiceTenantReason = "CredentialsPending"
	KVServiceTenantAuthenticationPending KVServiceTenantReason = "AuthenticationPending"
	KVServiceTenantAuthenticationInvalid KVServiceTenantReason = "AuthenticationInvalid"
	KVServiceTenantInvalidName           KVServiceTenantReason = "InvalidTenantName"
	KVServiceTenantDuplicate             KVServiceTenantReason = "DuplicateTenant"
)

// KVServiceTenantStatus reports one selected namespace independently of service readiness.
// Fields without omitempty retain explicit zero values in status.
type KVServiceTenantStatus struct {
	// +optional
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:Required
	Namespace string `json:"namespace"`
	// +optional
	Ready bool `json:"ready"`
	// +optional
	Reason KVServiceTenantReason `json:"reason"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	DatabaseName string `json:"databaseName,omitempty"`
}

// KVServiceAutoscalingSpec defines CPU- and memory-based horizontal autoscaling.
// The defaults bound KVService to two through ten replicas.
// +kubebuilder:validation:XValidation:rule="self.minReplicas <= self.maxReplicas",message="minReplicas must be less than or equal to maxReplicas"
type KVServiceAutoscalingSpec struct {
	// Minimum number of KVService pods.
	// +optional
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=2
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// Maximum number of KVService pods.
	// +optional
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=10
	MaxReplicas *int32 `json:"maxReplicas,omitempty"`

	// Target average CPU utilization percentage.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=60
	TargetAverageUtilizationCPU *int32 `json:"targetAverageUtilizationCPU,omitempty"`

	// Target average memory utilization percentage.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=60
	TargetAverageUtilizationMemory *int32 `json:"targetAverageUtilizationMemory,omitempty"`
}

// KVServiceStatus defines the observed state of KVService
type KVServiceStatus struct {
	// Tenants reports namespace discovery and provisioning independently of pod readiness.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	Tenants []KVServiceTenantStatus `json:"tenants,omitempty"`

	// current phase of the kvservice instances
	// +optional
	Phase enterpriseApi.Phase `json:"phase"`

	// ObservedGeneration is the most recent generation observed by the controller.
	// It corresponds to the metadata.generation which is updated on spec changes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions represent the latest available observations of the resource's state.
	// Conditions are: Ready, Progressing, Paused
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Replicas is the observed number of KVService pods,
	// exposed through the scale subresource.
	// +optional
	Replicas int32 `json:"replicas"`

	// current number of ready kvservice instances
	// +optional
	ReadyReplicas int32 `json:"readyReplicas"`

	// selector for pods, used by HorizontalPodAutoscaler
	// +optional
	Selector string `json:"selector"`

	// Resource Revision tracker
	// +optional
	ResourceRevMap map[string]string `json:"resourceRevMap"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// KVService is the Schema for the kvservices API
// +k8s:openapi-gen=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:path=kvservices,scope=Namespaced,shortName=kvs
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="Status of kvservice pods"
// +kubebuilder:printcolumn:name="Desired",type="integer",JSONPath=".status.replicas",description="Number of desired kvservice pods"
// +kubebuilder:printcolumn:name="Ready",type="integer",JSONPath=".status.readyReplicas",description="Current number of ready kvservice pods"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Age of kvservice resource"
// +kubebuilder:storageversion
type KVService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// +kubebuilder:validation:Required
	Spec KVServiceSpec `json:"spec"`
	// +optional
	Status KVServiceStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// KVServiceList contains a list of KVService
type KVServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KVService `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KVService{}, &KVServiceList{})
}

// GetCerts returns the certificate declarations used by the cert Secret watch.
func (cr *KVService) GetCerts() []enterpriseApi.CertSpec {
	if cr.Spec.Scheme != "https" {
		return nil
	}
	return cr.Spec.Certs
}
