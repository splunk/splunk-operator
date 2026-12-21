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
	PostgresClusterClassSpec           = platform.PostgresClusterClassSpec
	PostgresClusterClassTLS            = platform.PostgresClusterClassTLS
	PostgresCertificateMode            = platform.PostgresCertificateMode
	PostgresCertificateRetentionPolicy = platform.PostgresCertificateRetentionPolicy
	CertificateIssuerReference         = platform.CertificateIssuerReference
	PostgresCertificateConfig          = platform.PostgresCertificateConfig
	PostgresClusterClassConfig         = platform.PostgresClusterClassConfig
	ConnectionPoolerEnableConfig       = platform.ConnectionPoolerEnableConfig
	ConnectionPoolerMode               = platform.ConnectionPoolerMode
	ConnectionPoolerConfig             = platform.ConnectionPoolerConfig
	CNPGConfig                         = platform.CNPGConfig
	CNPGAffinityConfig                 = platform.CNPGAffinityConfig
	BackupConfig                       = platform.BackupConfig
	CNPGBackupConfig                   = platform.CNPGBackupConfig
	CNPGBarmanObjectStoreConfig        = platform.CNPGBarmanObjectStoreConfig
	CNPGBarmanS3Credentials            = platform.CNPGBarmanS3Credentials
	CNPGBarmanWALConfig                = platform.CNPGBarmanWALConfig
	CNPGVolumeSnapshotConfig           = platform.CNPGVolumeSnapshotConfig
	PostgresClusterClassStatus         = platform.PostgresClusterClassStatus
	PostgresMonitoringClassConfig      = platform.PostgresMonitoringClassConfig
	MetricsClassConfig                 = platform.MetricsClassConfig
)

const (
	PostgresCertificateModeCNPGDefault       = platform.PostgresCertificateModeCNPGDefault
	PostgresCertificateModeCertManager       = platform.PostgresCertificateModeCertManager
	PostgresCertificateRetentionPolicyRetain = platform.PostgresCertificateRetentionPolicyRetain
	PostgresCertificateRetentionPolicyDelete = platform.PostgresCertificateRetentionPolicyDelete
	ConnectionPoolerModeSession              = platform.ConnectionPoolerModeSession
	ConnectionPoolerModeTransaction          = platform.ConnectionPoolerModeTransaction
	ConnectionPoolerModeStatement            = platform.ConnectionPoolerModeStatement
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Provisioner",type=string,JSONPath=`.spec.provisioner`
// +kubebuilder:printcolumn:name="Instances",type=integer,JSONPath=`.spec.config.instances`
// +kubebuilder:printcolumn:name="Storage",type=string,JSONPath=`.spec.config.storage`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.config.postgresVersion`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PostgresClusterClass is the Schema for the postgresclusterclasses API.
// PostgresClusterClass defines a reusable template and policy for postgres cluster provisioning.
type PostgresClusterClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   PostgresClusterClassSpec   `json:"spec"`
	Status PostgresClusterClassStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PostgresClusterClassList contains a list of PostgresClusterClass.
type PostgresClusterClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PostgresClusterClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(&PostgresClusterClass{}, &PostgresClusterClassList{})
}
