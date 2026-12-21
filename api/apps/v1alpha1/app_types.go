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
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// AppPausedAnnotation is the annotation that pauses the reconciliation (triggers
	// an immediate requeue)
	AppPausedAnnotation = "apps.splunk.com/paused"

	// AppDuplicateOfAnnotation is set by the controller on an App that was
	// blocked as a duplicate of another App with the same targetRef and appID;
	// its value is the other App's name. While present, the App is not
	// installed, even after the other App is deleted. Remove it to re-evaluate.
	AppDuplicateOfAnnotation = "apps.splunk.com/duplicate-of"

	// AppFinalizer is added by the controller so it can uninstall the app from
	// the target before the App is deleted.
	AppFinalizer = "apps.splunk.com/app-cleanup"

	// AppUninstallRetryCountAnnotation is set by the controller during deletion
	// to the number of uninstall attempts remaining before the finalizer is
	// force-removed.
	AppUninstallRetryCountAnnotation = "apps.splunk.com/finalizer-retry-count"

	// AppUninstallNextRetryAtAnnotation is set by the controller during deletion
	// to the timestamp of the next uninstall attempt.
	AppUninstallNextRetryAtAnnotation = "apps.splunk.com/finalizer-next-retry-at"
)

// AppTargetRef defines the target environment the app should bind to.
type AppTargetRef struct {
	// +required
	// +kubebuilder:validation:Enum="Standalone"
	Kind string `json:"kind"`

	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// AppPackageSpec defines the package location within the source.
type AppPackageSpec struct {
	// Path is the package location for non-Splunkbase AppSources. It is omitted
	// for Splunkbase AppSources, where the provider resolves the package from
	// spec.appID and spec.version. An explicitly empty path is invalid.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self.endsWith('.tgz') || self.endsWith('.tar.gz') || self.endsWith('.spl')",message="spec.package.path must be a valid splunk app package (.tgz, .tar.gz, or .spl)"
	Path *string `json:"path,omitempty"`
}

// AppSourceRef defines the app source details.
type AppSourceRef struct {
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// AppSpec defines the desired state of App.
type AppSpec struct {
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.appID is immutable"
	AppID string `json:"appID"`

	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^(?P<major>0|[1-9]\d*)\.(?P<minor>0|[1-9]\d*)\.(?P<patch>0|[1-9]\d*)(?:-(?P<prerelease>(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+(?P<buildmetadata>[0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`
	Version string `json:"version"`

	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.targetRef is immutable"
	TargetRef AppTargetRef `json:"targetRef"`

	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.sourceRef is immutable"
	SourceRef AppSourceRef `json:"sourceRef"`

	// Package identifies the package within the source. Omit it for Splunkbase
	// AppSources, which resolve packages from appID and version.
	// +optional
	Package *AppPackageSpec `json:"package,omitempty"`
}

// Condition types for App
const (
	AppConditionReady           = "Ready"
	AppConditionTargetReady     = "TargetReady"
	AppConditionSourceReady     = "SourceReady"
	AppConditionArtifactDrift   = "ArtifactDrift"
	AppConditionPackageVerified = "PackageVerified"
	AppConditionTerminating     = "Terminating"
)

// Condition reasons for App
const (
	ReasonAppSourceNotFound             = "AppSourceNotFound"
	ReasonAppSourceNotReady             = "AppSourceNotReady"
	ReasonAppSourceReady                = "AppSourceReady"
	ReasonAppSourceTypeUnsupported      = "AppSourceTypeUnsupported"
	ReasonInvalidPackageReference       = "InvalidPackageReference"
	ReasonTargetNotFound                = "TargetNotFound"
	ReasonTargetResolved                = "TargetResolved"
	ReasonArtifactNotFound              = "ArtifactNotFound"
	ReasonArtifactThrottled             = "ArtifactThrottled"
	ReasonVerifyingPackage              = "VerifyingPackage"
	ReasonPackageVerificationInProgress = "PackageVerificationInProgress"
	ReasonPackageVerificationFailed     = "PackageVerificationFailed"
	ReasonPackageVerified               = "PackageVerified"
	ReasonInvalidDeployContext          = "InvalidDeployContext"
	ReasonChecksumChangedNoVersionBump  = "ChecksumChangedWithoutVersionBump"
	ReasonAppInstalled                  = "AppInstalled"
	ReasonAppInstallInProgress          = "AppInstallInProgress"
	ReasonAppInstallFailed              = "AppInstallFailed"
	ReasonWaitingForReplicas            = "WaitingForReplicas"
	ReasonDuplicateApp                  = "DuplicateApp"

	// Uninstallation Reasons
	ReasonUninstallPending             = "UninstallPending"
	ReasonUninstallSkipped             = "UninstallSkipped"
	ReasonUninstallUnsupported         = "UninstallUnsupported"
	ReasonUninstallComplete            = "UninstallComplete"
	ReasonUninstallTargetResolveFailed = "UninstallTargetResolveFailed"
	ReasonUninstallPodDiscoveryFailed  = "UninstallPodDiscoveryFailed"
	ReasonUninstallWaitingForPods      = "UninstallWaitingForPods"
	ReasonUninstallRetry               = "UninstallRetry"
	ReasonUninstallRetrying            = "UninstallRetrying"
	ReasonUninstallForced              = "UninstallForced"
)

// AppStatus defines the observed state of App.
type AppStatus struct {
	// InstalledVersion is the app version installed on target
	// +optional
	InstalledVersion string `json:"installedVersion,omitempty"`

	// DeployedVersion is the version associated with the artifact tracked in
	// AppDeploymentContext, including while installation is in progress.
	// +optional
	DeployedVersion string `json:"deployedVersion,omitempty"`

	// ResolvedArtifact tracks the resolved app package details
	// +optional
	ResolvedArtifact *ResolvedArtifact `json:"resolvedArtifact,omitempty"`

	// ObservedGeneration tracks the latest reconciled generation
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions represent the latest available observations of the app
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// AppDeploymentContext tracks the App Framework deployment state for this app.
	// +optional
	AppDeploymentContext *enterpriseApi.AppDeploymentContext `json:"appDeploymentContext,omitempty"`
}

// ResolvedArtifact defines resolved app artifact details.
type ResolvedArtifact struct {
	// Name is the base file name of the resolved artifact
	// +optional
	Name string `json:"name,omitempty"`

	// ResolvedPath is the resolved artifact path within the source
	// +optional
	ResolvedPath string `json:"resolvedPath,omitempty"`

	// Size is the size of the artifact in bytes
	// +optional
	Size int64 `json:"size,omitempty"`

	// ETag is the object ETag used to detect changes to the resolved artifact
	// +optional
	ETag string `json:"etag,omitempty"`

	// LastFetchedTime is the last time the artifact was fetched
	// +optional
	LastFetchedTime metav1.Time `json:"lastFetchedTime,omitempty"`
}

// +kubebuilder:metadata:annotations="splunk.com/feature-stage=Alpha",labels="splunk.com/feature-stage=alpha"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// App is the Schema for the apps API.
// +k8s:openapi-gen=true
// +kubebuilder:resource:path=apps,scope=Namespaced
// +kubebuilder:printcolumn:name="AppID",type="string",JSONPath=".spec.appID"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".spec.version"
// +kubebuilder:printcolumn:name="Target",type="string",JSONPath=".spec.targetRef.name"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Kind",type="string",JSONPath=".spec.targetRef.kind",priority=1
// +kubebuilder:printcolumn:name="Source",type="string",JSONPath=".spec.sourceRef.name",priority=1
// +kubebuilder:printcolumn:name="Artifact",type="string",JSONPath=".status.resolvedArtifact.resolvedPath",priority=1
// +kubebuilder:storageversion
type App struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	Spec   AppSpec   `json:"spec"`
	Status AppStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// AppList contains a list of App.
type AppList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []App `json:"items"`
}

func init() {
	SchemeBuilder.Register(&App{}, &AppList{})
}
