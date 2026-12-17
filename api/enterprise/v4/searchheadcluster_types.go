/*
Copyright (c) 2018-2022 Splunk Inc. All rights reserved.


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

package v4

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// default all fields to being optional
// +kubebuilder:validation:Optional

// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.
// Add custom validation using kubebuilder tags: https://book-v1.book.kubebuilder.io/beyond_basics/generating_crd.html
// see also https://book.kubebuilder.io/reference/markers/crd.html

const (
	// SearchHeadClusterPausedAnnotation is the annotation that pauses the reconciliation (triggers
	// an immediate requeue)
	SearchHeadClusterPausedAnnotation = "searchheadcluster.enterprise.splunk.com/paused"
)

// +kubebuilder:validation:XValidation:rule="!has(self.noahClusterRef) || ((!has(self.clusterManagerRef) || !has(self.clusterManagerRef.name) || self.clusterManagerRef.name == \"\") && (!has(self.clusterMasterRef) || !has(self.clusterMasterRef.name) || self.clusterMasterRef.name == \"\"))",message="noahClusterRef is mutually exclusive with clusterManagerRef and clusterMasterRef"
// +kubebuilder:validation:XValidation:rule="has(self.noahClusterRef) == has(oldSelf.noahClusterRef)",message="noahClusterRef cannot be added or removed after creation"
// +kubebuilder:validation:XValidation:rule="!has(self.noahClusterRef) || self.noahClusterRef.name == oldSelf.noahClusterRef.name",message="noahClusterRef.name is immutable once created"
// SearchHeadClusterSpec defines the desired state of a Splunk Enterprise search head cluster
type SearchHeadClusterSpec struct {
	CommonSplunkSpec `json:",inline"`

	// Number of search head pods; a search head cluster will be created if > 1
	// +optional
	// +kubebuilder:default=3
	Replicas int32 `json:"replicas,omitempty"`

	// NoahClusterRef selects the Noah configuration used by this SearchHeadCluster.
	// The referenced NoahCluster must be in the same namespace.
	// +optional
	// +kubebuilder:validation:XValidation:rule="has(self.name) && self.name != ''",message="noahClusterRef.name must not be empty"
	NoahClusterRef *corev1.LocalObjectReference `json:"noahClusterRef,omitempty"`

	// Splunk Enterprise App repository. Specifies remote App location and scope for Splunk App management
	AppFrameworkConfig AppFrameworkSpec `json:"appRepo,omitempty"`

	// Splunk Deployer resource spec
	DeployerResourceSpec corev1.ResourceRequirements `json:"deployerResourceSpec,omitempty"`

	// Splunk Deployer Node Affinity
	DeployerNodeAffinity *corev1.NodeAffinity `json:"deployerNodeAffinity,omitempty"`

	// Max seconds to wait for active searches to drain before forced recycle of a member during a rolling update.
	// Timeout begins when the operator first observes the member in ManualDetention. Changes take effect
	// immediately against the already-running timer. Defaults to 3600 (1 hour).
	// +optional
	DetentionTimeoutSeconds int32 `json:"detentionTimeoutSeconds,omitempty"`

	// PostgresDatabaseMounts mounts published database metadata and credentials
	// read-only under $SPLUNK_HOME/var/run/supervisor/postgresok. SearchHeadCluster
	// deployers do not receive these mounts. Consumers must reload updated files.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	// +listType=map
	// +listMapKey=name
	PostgresDatabaseMounts []PostgresDatabaseMountSpec `json:"postgresDatabaseMounts,omitempty"`
}

// NoahEnabled reports whether this spec selects Noah mode.
func (s *SearchHeadClusterSpec) NoahEnabled() bool {
	return s != nil && s.NoahClusterRef != nil
}

// MemberOperation names the lifecycle operation currently being performed on one search head
// cluster member, if any. Distinct from the member's own Status (which reports Splunk's view,
// e.g. "Up" or "ManualDetention") — CurrentOperation reports what SOK is doing about it.
type MemberOperation string

const (
	// MemberOperationDetaining: SOK has just told this member to enter manual detention and is
	// waiting for Splunk to confirm the member's Status has flipped to ManualDetention.
	MemberOperationDetaining MemberOperation = "Detaining"

	// MemberOperationDraining: the member has confirmed ManualDetention; SOK is waiting for its
	// active search count to reach zero (or for the detention timeout to expire).
	MemberOperationDraining MemberOperation = "Draining"

	// MemberOperationRemoving: drain finished (or timed out); SOK has asked the cluster to remove
	// this member from consensus, immediately before deleting its Pod. Scale-down only — a plain
	// rolling recycle goes straight from Draining to Recycling.
	MemberOperationRemoving MemberOperation = "Removing"

	// MemberOperationRecycling: the member's Pod has been (or is about to be) deleted so
	// Kubernetes can recreate it on the current revision; waiting for it to rejoin.
	MemberOperationRecycling MemberOperation = "Recycling"
)

// SearchHeadClusterMemberStatus is used to track the status of each search head cluster member
type SearchHeadClusterMemberStatus struct {
	// Name of the search head cluster member
	Name string `json:"name"`

	// Indicates the status of the member.
	Status string `json:"status"`

	// Flag that indicates if this member can run scheduled searches.
	Adhoc bool `json:"adhoc_searchhead"`

	// Indicates if this member is registered with the searchhead cluster captain.
	Registered bool `json:"is_registered"`

	// Number of currently running historical searches.
	ActiveHistoricalSearchCount int `json:"active_historical_search_count"`

	// Number of currently running realtime searches.
	ActiveRealtimeSearchCount int `json:"active_realtime_search_count"`

	// StatefulSet controller-revision-hash label of the pod — populated by updateStatus
	// so PrepareRecycle can detect when a replacement pod (new revision) enters ManualDetention.
	PodRevision string `json:"podRevision,omitempty"`

	// The lifecycle operation SOK is currently performing on this member, if any. Empty when the
	// member is Up on the current revision and nothing is being done to it.
	// +optional
	CurrentOperation MemberOperation `json:"currentOperation,omitempty"`

	// Unix timestamp when CurrentOperation last transitioned to its present value. Zero when
	// CurrentOperation is empty.
	// +optional
	OperationStartTimestamp int64 `json:"operationStartTimestamp,omitempty"`
}

// SearchHeadClusterStatus defines the observed state of a Splunk Enterprise search head cluster
type SearchHeadClusterStatus struct {
	// current phase of the search head cluster
	Phase Phase `json:"phase"`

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

	// current phase of the deployer
	DeployerPhase Phase `json:"deployerPhase"`

	// desired number of search head cluster members
	Replicas int32 `json:"replicas"`

	// current number of ready search head cluster members
	ReadyReplicas int32 `json:"readyReplicas"`

	// selector for pods, used by HorizontalPodAutoscaler
	Selector string `json:"selector"`

	// name or label of the search head captain
	Captain string `json:"captain"`

	// true if the search head cluster's captain is ready to service requests
	CaptainReady bool `json:"captainReady"`

	// true if the search head cluster has finished initialization
	Initialized bool `json:"initialized"`

	// true if the minimum number of search head cluster members have joined
	MinPeersJoined bool `json:"minPeersJoined"`

	// true if the search head cluster is in maintenance mode
	MaintenanceMode bool `json:"maintenanceMode"`

	// Unix timestamp from which the current Captain label has been observed
	// continuously (same label, ready) across reconciles. Resets whenever the
	// captain label changes or reports not-ready. A rolling update will not
	// recycle another member until this has held stable for a minimum
	// settle duration, so that recycling the captain and immediately
	// recycling the next member can never happen back-to-back with no
	// confirmation the newly elected captain actually held.
	CaptainStableSince int64 `json:"captainStableSince,omitempty"`

	// Indicates when the shc_secret has been changed for a peer
	ShcSecretChanged []bool `json:"shcSecretChangedFlag"`

	// Indicates when the admin password has been changed for a peer
	AdminSecretChanged []bool `json:"adminSecretChangedFlag"`

	// Holds secrets whose admin password has changed
	AdminPasswordChangedSecrets map[string]bool `json:"adminPasswordChangedSecrets"`

	// Indicates resource version of namespace scoped secret
	NamespaceSecretResourceVersion string `json:"namespace_scoped_secret_resource_version"`

	// status of each search head cluster member
	Members []SearchHeadClusterMemberStatus `json:"members"`

	// App Framework Context
	AppContext AppDeploymentContext `json:"appContext"`

	// Telemetry App installation flag
	TelAppInstalled bool `json:"telAppInstalled"`

	// Auxiliary message describing CR status
	Message string `json:"message"`

	UpgradePhase UpgradePhase `json:"upgradePhase"`

	UpgradeStartTimestamp int64 `json:"upgradeStartTimestamp"`

	UpgradeEndTimestamp int64 `json:"upgradeEndTimestamp"`

	// Timestamp when the operator first observed the current individual search head
	// cluster member in ManualDetention
	DetentionStartTimestamp int64 `json:"detentionStartTimestamp,omitempty"`

	// Name of the SHC member that is currently awaiting search drain
	DetainedMemberName string `json:"detainedMemberName,omitempty"`

	// StatefulSet controller-revision-hash of the pod that started the current detention episode.
	// Resets the timer when a replacement pod with a new revision enters ManualDetention.
	DetainedPodRevision string `json:"detainedPodRevision,omitempty"`

	// Tracks an in-progress attempt to transfer captaincy away from a member
	// about to be disrupted, before recycling or removing it.
	// +optional
	CaptainTransfer *CaptainTransferStatus `json:"captainTransfer,omitempty"`

	// Lifecycle stores the active or recently completed Noah SHC scale-in.
	// It is absent when no lifecycle operation is retained.
	// +optional
	Lifecycle *SearchHeadClusterLifecycleStatus `json:"lifecycle,omitempty"`
}

// CaptainTransferStatus tracks an in-progress attempt to hand captaincy away
// from a member about to be disrupted. It is only present on the status while
// a transfer is in progress.
type CaptainTransferStatus struct {
	// Unix timestamp in seconds when the first transfer attempt began for
	// MemberName's current disruption episode.
	// +optional
	StartTimestamp *int64 `json:"startTimestamp,omitempty"`

	// Name of the SHC member the operator is currently trying to transfer
	// captaincy away from.
	// +optional
	MemberName *string `json:"memberName,omitempty"`
}

// SearchHeadClusterLifecycleStatus records one restart-safe Noah SHC scale-in.
// It is controller-owned and also prevents a second disruptive member operation
// from starting before the current scale-in has completed.
type SearchHeadClusterLifecycleStatus struct {
	// Kind identifies the lifecycle operation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=ScaleIn
	Kind SearchHeadClusterLifecycleKind `json:"kind"`

	// Checkpoint is the durable progress point reached by the operation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Preparing;ActionPending;ScaleDownPending;Completed;Blocked
	Checkpoint SearchHeadClusterLifecycleCheckpoint `json:"checkpoint"`

	// Generation is the SearchHeadCluster generation that initiated the operation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`

	// Target identifies the exact StatefulSet and member affected by the operation.
	// +kubebuilder:validation:Required
	Target SearchHeadClusterLifecycleTarget `json:"target"`

	// PendingAction is durably recorded before the controller performs the action.
	// +optional
	PendingAction *SearchHeadClusterLifecyclePendingAction `json:"pendingAction,omitempty"`

	// Message explains why the operation is blocked, when applicable.
	// +optional
	Message string `json:"message,omitempty"`

	// StartedAt records when the operation was created.
	// +kubebuilder:validation:Required
	StartedAt metav1.Time `json:"startedAt"`

	// LastTransitionTime records the last checkpoint change.
	// +kubebuilder:validation:Required
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`

	// CompletedAt records when all scale-in postconditions became true.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// SearchHeadClusterLifecycleKind identifies an SHC lifecycle operation.
type SearchHeadClusterLifecycleKind string

const (
	SearchHeadClusterLifecycleScaleIn SearchHeadClusterLifecycleKind = "ScaleIn"
)

// SearchHeadClusterLifecycleCheckpoint identifies durable lifecycle progress.
type SearchHeadClusterLifecycleCheckpoint string

const (
	SearchHeadClusterLifecyclePreparing        SearchHeadClusterLifecycleCheckpoint = "Preparing"
	SearchHeadClusterLifecycleActionPending    SearchHeadClusterLifecycleCheckpoint = "ActionPending"
	SearchHeadClusterLifecycleScaleDownPending SearchHeadClusterLifecycleCheckpoint = "ScaleDownPending"
	SearchHeadClusterLifecycleCompleted        SearchHeadClusterLifecycleCheckpoint = "Completed"
	SearchHeadClusterLifecycleBlocked          SearchHeadClusterLifecycleCheckpoint = "Blocked"
)

// SearchHeadClusterLifecycleTarget fences the operation to one exact member
// and one scale-down step. RequestedReplicas preserves the user's request if
// it changes while this step is in progress.
type SearchHeadClusterLifecycleTarget struct {
	// UID of the StatefulSet incarnation whose member is being removed.
	// +kubebuilder:validation:Required
	StatefulSetUID k8stypes.UID `json:"statefulSetUID"`
	// Replica count before this one-member scale-in step.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	SourceReplicas int32 `json:"sourceReplicas"`
	// Replica count after this one-member scale-in step.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	TargetReplicas int32 `json:"targetReplicas"`
	// User-requested replica count when the lifecycle operation started.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	RequestedReplicas int32 `json:"requestedReplicas"`
	// Name of the search-head cluster member being removed.
	// +kubebuilder:validation:Required
	MemberName string `json:"memberName"`
	// Name of the Pod incarnation being removed.
	// +kubebuilder:validation:Required
	PodName string `json:"podName"`
	// UID of the Pod incarnation being removed.
	// +kubebuilder:validation:Required
	SourcePodUID k8stypes.UID `json:"sourcePodUID"`
	// PVC outcome captured for this scale-in operation.
	// +kubebuilder:validation:Required
	PVCDisposition SearchHeadClusterLifecyclePVCDisposition `json:"pvcDisposition"`
}

// SearchHeadClusterLifecyclePVCDisposition is captured when scale-in starts
// so a reconcile restart cannot change the chosen PVC outcome mid-operation.
// +kubebuilder:validation:Enum=Delete;Retain
type SearchHeadClusterLifecyclePVCDisposition string

const (
	SearchHeadClusterLifecyclePVCDelete SearchHeadClusterLifecyclePVCDisposition = "Delete"
	SearchHeadClusterLifecyclePVCRetain SearchHeadClusterLifecyclePVCDisposition = "Retain"
)

// SearchHeadClusterLifecyclePendingAction is the single side effect authorized
// by a persisted lifecycle checkpoint.
type SearchHeadClusterLifecyclePendingAction struct {
	// Type of the operation the controller is allowed to perform next.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=RemoveMember;WaitForMemberRemoval;SetReplicas
	Type SearchHeadClusterLifecycleActionType `json:"type"`
}

// SearchHeadClusterLifecycleActionType identifies an externally meaningful action.
type SearchHeadClusterLifecycleActionType string

const (
	SearchHeadClusterLifecycleRemoveMember         SearchHeadClusterLifecycleActionType = "RemoveMember"
	SearchHeadClusterLifecycleWaitForMemberRemoval SearchHeadClusterLifecycleActionType = "WaitForMemberRemoval"
	SearchHeadClusterLifecycleSetReplicas          SearchHeadClusterLifecycleActionType = "SetReplicas"
)

type UpgradePhase string

const (
	UpgradePhaseUpgrading UpgradePhase = "Upgrading"
	UpgradePhaseUpgraded  UpgradePhase = "Upgraded"
)

// SearchHeadCluster is the Schema for a Splunk Enterprise search head cluster
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:openapi-gen=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:path=searchheadclusters,scope=Namespaced,shortName=shc
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="Status of search head cluster"
// +kubebuilder:printcolumn:name="Deployer",type="string",JSONPath=".status.deployerPhase",description="Status of the deployer"
// +kubebuilder:printcolumn:name="Desired",type="integer",JSONPath=".status.replicas",description="Desired number of search head cluster members"
// +kubebuilder:printcolumn:name="Ready",type="integer",JSONPath=".status.readyReplicas",description="Current number of ready search head cluster members"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Age of search head cluster"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.message",description="Auxiliary message describing CR status"
// +kubebuilder:storageversion
// +kubebuilder:validation:XValidation:rule="(has(self.spec) ? self.spec.storageLayout : 'Separate') == (has(oldSelf.spec) ? oldSelf.spec.storageLayout : 'Separate')",message="storageLayout is immutable after creation"
type SearchHeadCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SearchHeadClusterSpec   `json:"spec,omitempty"`
	Status SearchHeadClusterStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// SearchHeadClusterList contains a list of SearchHeadCluster
type SearchHeadClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SearchHeadCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SearchHeadCluster{}, &SearchHeadClusterList{})
}
