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
	PostgresDatabaseSpec                          = platform.PostgresDatabaseSpec
	DatabaseMonitoring                            = platform.DatabaseMonitoring
	DatabaseDefinition                            = platform.DatabaseDefinition
	PasswordConfig                                = platform.PasswordConfig
	DatabaseInfo                                  = platform.DatabaseInfo
	DatabaseCustomMetricsContribution             = platform.DatabaseCustomMetricsContribution
	PostgresDatabaseCustomMetricsPublication      = platform.PostgresDatabaseCustomMetricsPublication
	DatabaseRoleInfo                              = platform.DatabaseRoleInfo
	PostgresDatabaseEndpointAcknowledgementStatus = platform.PostgresDatabaseEndpointAcknowledgementStatus
	DatabaseEndpointAcknowledgementStatus         = platform.DatabaseEndpointAcknowledgementStatus
	PostgresDatabaseEnvironmentRetirementStatus   = platform.PostgresDatabaseEnvironmentRetirementStatus
	DatabaseEnvironmentRetirementStatus           = platform.DatabaseEnvironmentRetirementStatus
	PostgresDatabaseStatus                        = platform.PostgresDatabaseStatus
)

const (
	PostgresDatabaseClusterRefNameField = platform.PostgresDatabaseClusterRefNameField
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.clusterRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PostgresDatabase is the Schema for the postgresdatabases API.
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 50",message="name must be 50 characters or fewer to accommodate derived resource names"
type PostgresDatabase struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PostgresDatabaseSpec   `json:"spec,omitempty"`
	Status PostgresDatabaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PostgresDatabaseList contains a list of PostgresDatabase.
type PostgresDatabaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PostgresDatabase `json:"items"`
}

func init() {
	SchemeBuilder.Register(&PostgresDatabase{}, &PostgresDatabaseList{})
}
