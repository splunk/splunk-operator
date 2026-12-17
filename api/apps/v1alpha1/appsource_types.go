/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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
)

// +kubebuilder:validation:XValidation:rule="self.repo.matches('^https://[^[:space:]]+$')",message="git.repo must use https://"
// AppSourceGitSpec defines Git-specific AppSource settings.
type AppSourceGitSpec struct {
	// Repo is the repository URL to validate.
	// +required
	Repo string `json:"repo"`

	// Ref resolves in this order: exact full ref, branch name, then tag name.
	// For example, "refs/heads/main" resolves as an exact ref.
	// +optional
	// +kubebuilder:default="main"
	Ref string `json:"ref,omitempty"`
}

// AppSourceSplunkbaseSpec defines Splunkbase-specific AppSource settings.
type AppSourceSplunkbaseSpec struct {
	// Limit is the maximum number of apps to inspect from Splunkbase.
	// When omitted, it defaults to 10. Explicit values must be between 1 and 1000.
	// +optional
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	Limit *int32 `json:"limit,omitempty"`
}

// AppSourceS3Spec defines Amazon S3 object storage settings.
type AppSourceS3Spec struct {
	// Bucket is the bucket name that stores app packages.
	// +required
	// +kubebuilder:validation:MinLength=1
	Bucket string `json:"bucket"`

	// Region is the AWS region used for signing and, when Endpoint is unset,
	// for resolving the default AWS S3 endpoint. Required even when Endpoint
	// is set, since the request signature embeds the region regardless of
	// which host the request is sent to.
	// +required
	// +kubebuilder:validation:Pattern=`^[a-z]{2}(-[a-z]+)+-\d+$`
	Region string `json:"region"`

	// Endpoint optionally overrides the default AWS S3 endpoint for the given
	// Region. Leave unset to use AWS S3 directly.
	// An override must start with http:// or https:// and contain no whitespace.
	// +optional
	// +kubebuilder:validation:Pattern=`^(https?://[^[:space:]]+)?$`
	Endpoint string `json:"endpoint,omitempty"`

	// Path is the prefix under the bucket to scan for app packages.
	// +optional
	Path string `json:"path,omitempty"`
}

// AppSourceGCSSpec defines Google Cloud Storage settings.
type AppSourceGCSSpec struct {
	// Bucket is the bucket name that stores app packages.
	// +required
	// +kubebuilder:validation:MinLength=1
	Bucket string `json:"bucket"`

	// Endpoint optionally overrides the GCS service endpoint. When empty, the
	// controller uses the storage library default endpoint.
	// An override must start with http:// or https:// and contain no whitespace.
	// +optional
	// +kubebuilder:validation:Pattern=`^(https?://[^[:space:]]+)?$`
	Endpoint string `json:"endpoint,omitempty"`

	// Path is the prefix under the bucket to scan for app packages.
	// +optional
	Path string `json:"path,omitempty"`
}

// AppSourceAzureBlobSpec defines Azure Blob Storage settings.
type AppSourceAzureBlobSpec struct {
	// Container is the blob container that stores app packages.
	// +required
	// +kubebuilder:validation:MinLength=1
	Container string `json:"container"`

	// Endpoint is the Azure Blob Storage service endpoint. Required: unlike
	// AWS S3 or GCS, there is no default, account-independent Azure Blob
	// endpoint to fall back to.
	// +required
	// +kubebuilder:validation:Pattern=`^https://[^[:space:]]+$`
	Endpoint string `json:"endpoint"`

	// Path is the prefix under the container to scan for app packages.
	// +optional
	Path string `json:"path,omitempty"`
}

// AppSourceAuth references the secret used to authenticate an AppSource.
type AppSourceAuth struct {
	// SecretRef references the Kubernetes Secret containing source credentials.
	// +required
	SecretRef corev1.LocalObjectReference `json:"secretRef"`
}

// +kubebuilder:validation:XValidation:rule="self.type != 's3' || has(self.s3)",message="s3 configuration is required when type is s3"
// +kubebuilder:validation:XValidation:rule="self.type != 'git' || has(self.git)",message="git configuration is required when type is git"
// +kubebuilder:validation:XValidation:rule="self.type != 'gcs' || has(self.gcs)",message="gcs configuration is required when type is gcs"
// +kubebuilder:validation:XValidation:rule="self.type != 'azureBlob' || has(self.azureBlob)",message="azure blob configuration is required when type is azureBlob"
// +kubebuilder:validation:XValidation:rule="self.type != 'splunkbase' || has(self.splunkbase)",message="splunkbase configuration is required when type is splunkbase"
// +kubebuilder:validation:XValidation:rule="self.type != 's3' || has(self.auth)",message="auth is required when type is s3"
// +kubebuilder:validation:XValidation:rule="self.type != 'azureBlob' || has(self.auth)",message="auth is required when type is azureBlob"
// +kubebuilder:validation:XValidation:rule="self.type != 'gcs' || has(self.auth)",message="auth is required when type is gcs"
// +kubebuilder:validation:XValidation:rule="self.type != 'splunkbase' || has(self.auth)",message="auth is required when type is splunkbase"
// +kubebuilder:validation:XValidation:rule="!has(self.auth) || size(self.auth.secretRef.name) > 0",message="auth.secretRef.name must not be empty when auth is set"
// +kubebuilder:validation:XValidation:rule="[has(self.s3), has(self.git), has(self.gcs), has(self.azureBlob), has(self.splunkbase)].filter(x, x == true).size() == 1",message="exactly one of s3, splunkbase, git, gcs, or azureBlob must be specified"
// AppSourceSpec defines the desired state of an AppSource.
type AppSourceSpec struct {
	// Type selects the AppSource backend.
	// Valid values are "git", "s3", "gcs", "azureBlob", and "splunkbase".
	// +kubebuilder:validation:Enum="git";"s3";"gcs";"azureBlob";"splunkbase"
	// +required
	Type string `json:"type"`

	// S3 configures an Amazon S3 object storage source.
	// +optional
	S3 *AppSourceS3Spec `json:"s3,omitempty"`

	// Git configures a Git repository source.
	// +optional
	Git *AppSourceGitSpec `json:"git,omitempty"`

	// GCS configures a Google Cloud Storage source.
	// +optional
	GCS *AppSourceGCSSpec `json:"gcs,omitempty"`

	// AzureBlob configures an Azure Blob Storage source.
	// +optional
	AzureBlob *AppSourceAzureBlobSpec `json:"azureBlob,omitempty"`

	// SplunkBase configures a Splunkbase source.
	// +optional
	SplunkBase *AppSourceSplunkbaseSpec `json:"splunkbase,omitempty"`

	// Auth references credentials for source types that require authentication.
	// +optional
	Auth *AppSourceAuth `json:"auth,omitempty"`
}

// AppSourceStatus defines the observed state of AppSource.
type AppSourceStatus struct {
	// Conditions represent the current state of the AppSource.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the most recent generation observed for this AppSource.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastPolledTime is the last time the AppSource was polled.
	// +optional
	LastPolledTime *metav1.Time `json:"lastPolledTime,omitempty"`
}

const (
	// AppSourceConditionReady indicates that the AppSource is ready.
	AppSourceConditionReady = "Ready"
	// AppSourceConditionSecretValid indicates that the secret is valid.
	AppSourceConditionSecretValid = "SecretValid"
	// AppSourceConditionBackendAccessible indicates that the backend is accessible.
	AppSourceConditionBackendAccessible = "BackendAccessible"
)

// Condition reasons for AppSource
const (
	ReasonAppSourceSecretOptional       = "SecretOptional"
	ReasonAppSourceSecretNotFound       = "SecretNotFound"
	ReasonAppSourceSecretReadFailed     = "SecretReadFailed"
	ReasonAppSourceSecretDataMissing    = "SecretDataMissing"
	ReasonAppSourceSecretValid          = "SecretValid"
	ReasonAppSourceProviderCreateFailed = "ProviderCreateFailed"
	ReasonAppSourceBackendCheckFailed   = "BackendCheckFailed"
	ReasonAppSourceBackendReachable     = "BackendReachable"
	ReasonAppSourceStatusIncomplete     = "StatusIncomplete"
	ReasonAppSourceAvailable            = "Available"
)

// +kubebuilder:metadata:annotations="splunk.com/feature-stage=Alpha",labels="splunk.com/feature-stage=alpha"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason"
// +kubebuilder:printcolumn:name="Backend",type="string",JSONPath=`.status.conditions[?(@.type=="BackendAccessible")].status`,priority=1
// +kubebuilder:printcolumn:name="Secret",type="string",JSONPath=`.status.conditions[?(@.type=="SecretValid")].status`,priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=`.metadata.creationTimestamp`
// AppSource is the Schema for the appsources API.
type AppSource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AppSourceSpec   `json:"spec"`
	Status AppSourceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AppSourceList contains a list of AppSource.
type AppSourceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AppSource `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AppSource{}, &AppSourceList{})
}
