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

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platform "github.com/splunk/splunk-operator/api/platform/v1alpha1"
)

// Share field definitions with v1alpha1 so both API versions use the same schema.
type (
	BootstrapFrom                                     = platform.BootstrapFrom
	VolumeSnapshotSource                              = platform.VolumeSnapshotSource
	ObjectStorageSource                               = platform.ObjectStorageSource
	RecoveryTargetType                                = platform.RecoveryTargetType
	RecoveryTarget                                    = platform.RecoveryTarget
	PostgresClusterSpec                               = platform.PostgresClusterSpec
	PostgresClusterTLS                                = platform.PostgresClusterTLS
	SuperuserPasswordConfig                           = platform.SuperuserPasswordConfig
	PostgresClusterMonitoring                         = platform.PostgresClusterMonitoring
	PostgresClusterResources                          = platform.PostgresClusterResources
	PostgresMajorUpgradeConfig                        = platform.PostgresMajorUpgradeConfig
	PostgresBlueGreenUpgradeConfig                    = platform.PostgresBlueGreenUpgradeConfig
	PostgresClusterFinalizationStatus                 = platform.PostgresClusterFinalizationStatus
	PostgresClusterStatus                             = platform.PostgresClusterStatus
	CustomMetricsStatus                               = platform.CustomMetricsStatus
	DatabaseCustomMetricsStatus                       = platform.DatabaseCustomMetricsStatus
	ManagedRolesStatus                                = platform.ManagedRolesStatus
	RoleOwnerReference                                = platform.RoleOwnerReference
	RoleConflict                                      = platform.RoleConflict
	ConnectionPoolerStatus                            = platform.ConnectionPoolerStatus
	BackupStatus                                      = platform.BackupStatus
	ObjectStoreBackupStatus                           = platform.ObjectStoreBackupStatus
	VolumeSnapshotBackupStatus                        = platform.VolumeSnapshotBackupStatus
	RestoreStatus                                     = platform.RestoreStatus
	RestoreSourceStatus                               = platform.RestoreSourceStatus
	RecoveryTargetStatus                              = platform.RecoveryTargetStatus
	RestoreCredentialSweepStatus                      = platform.RestoreCredentialSweepStatus
	PostgresMajorUpgradeStatus                        = platform.PostgresMajorUpgradeStatus
	PostgresBlueGreenReadinessStatus                  = platform.PostgresBlueGreenReadinessStatus
	BlueGreenPublisherStatus                          = platform.BlueGreenPublisherStatus
	PostgresBlueGreenUpgradeStatus                    = platform.PostgresBlueGreenUpgradeStatus
	BlueGreenEndpointProtocolStatus                   = platform.BlueGreenEndpointProtocolStatus
	BlueGreenEnvironmentStatus                        = platform.BlueGreenEnvironmentStatus
	BlueGreenCandidateEndpointsStatus                 = platform.BlueGreenCandidateEndpointsStatus
	BlueGreenDatabaseReplicationStatus                = platform.BlueGreenDatabaseReplicationStatus
	BlueGreenReplicaSlotStatus                        = platform.BlueGreenReplicaSlotStatus
	BlueGreenCredentialFingerprintStatus              = platform.BlueGreenCredentialFingerprintStatus
	BlueGreenGateStatus                               = platform.BlueGreenGateStatus
	BlueGreenGateConsumptionStatus                    = platform.BlueGreenGateConsumptionStatus
	BlueGreenCancellationStatus                       = platform.BlueGreenCancellationStatus
	BlueGreenEndpointPreparationStatus                = platform.BlueGreenEndpointPreparationStatus
	BlueGreenEndpointPreparationAcknowledgementStatus = platform.BlueGreenEndpointPreparationAcknowledgementStatus
	BlueGreenEndpointPublicationStatus                = platform.BlueGreenEndpointPublicationStatus
	BlueGreenEndpointPublicationAcknowledgementStatus = platform.BlueGreenEndpointPublicationAcknowledgementStatus
	BlueGreenSourcePreparationStatus                  = platform.BlueGreenSourcePreparationStatus
	BlueGreenCommitReceiptStatus                      = platform.BlueGreenCommitReceiptStatus
	BlueGreenCanonicalRecoveryStatus                  = platform.BlueGreenCanonicalRecoveryStatus
	BlueGreenSwitchoverStatus                         = platform.BlueGreenSwitchoverStatus
	BlueGreenCutoverAccessStatus                      = platform.BlueGreenCutoverAccessStatus
	BlueGreenSwitchoverWindow                         = platform.BlueGreenSwitchoverWindow
	BlueGreenControlIdentityStatus                    = platform.BlueGreenControlIdentityStatus
	BlueGreenRoleLoginStatus                          = platform.BlueGreenRoleLoginStatus
	BlueGreenSequenceSynchronizationStatus            = platform.BlueGreenSequenceSynchronizationStatus
	BlueGreenRecoverabilityStatus                     = platform.BlueGreenRecoverabilityStatus
	BlueGreenCompletionStatus                         = platform.BlueGreenCompletionStatus
	BlueGreenCleanupState                             = platform.BlueGreenCleanupState
	BlueGreenCleanupStatus                            = platform.BlueGreenCleanupStatus
	BlueGreenRetirementAcknowledgementStatus          = platform.BlueGreenRetirementAcknowledgementStatus
	UpgradeBackupNames                                = platform.UpgradeBackupNames
)

const (
	RecoveryTargetTime                 = platform.RecoveryTargetTime
	RecoveryTargetLSN                  = platform.RecoveryTargetLSN
	RecoveryTargetXID                  = platform.RecoveryTargetXID
	RecoveryTargetName                 = platform.RecoveryTargetName
	RecoveryTargetImmediate            = platform.RecoveryTargetImmediate
	MinimumBlueGreenSwitchoverTimeout  = platform.MinimumBlueGreenSwitchoverTimeout
	DefaultBlueGreenSwitchoverTimeout  = platform.DefaultBlueGreenSwitchoverTimeout
	MaximumBlueGreenSwitchoverTimeout  = platform.MaximumBlueGreenSwitchoverTimeout
	BlueGreenCleanupStateRetained      = platform.BlueGreenCleanupStateRetained
	BlueGreenCleanupStateCleaning      = platform.BlueGreenCleanupStateCleaning
	BlueGreenCleanupStateCleaned       = platform.BlueGreenCleanupStateCleaned
	BlueGreenCleanupStateCleanupFailed = platform.BlueGreenCleanupStateCleanupFailed
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:selectablefield:JSONPath=".spec.class"
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.class`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Instances",type=integer,JSONPath=`.status.instances`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyInstances`
// +kubebuilder:printcolumn:name="Primary",type=string,JSONPath=`.status.currentPrimary`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PostgresCluster is the Schema for the postgresclusters API.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 50",message="name must be 50 characters or fewer to accommodate derived resource names"
type PostgresCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   PostgresClusterSpec   `json:"spec"`
	Status PostgresClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PostgresClusterList contains a list of PostgresCluster.
type PostgresClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PostgresCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&PostgresCluster{}, &PostgresClusterList{})
}
