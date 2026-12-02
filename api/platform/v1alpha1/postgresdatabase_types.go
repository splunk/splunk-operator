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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

const PostgresDatabaseClusterRefNameField = "spec.clusterRef.name"

// PostgresDatabaseSpec defines the desired state of PostgresDatabase.
// +kubebuilder:validation:XValidation:rule="self.clusterRef == oldSelf.clusterRef",message="clusterRef is immutable"
// +kubebuilder:validation:XValidation:rule="self.clusterRef.name.size() > 0",message="clusterRef.name must not be empty"
type PostgresDatabaseSpec struct {
	// Reference to Postgres Cluster managed by postgresCluster controller
	// +kubebuilder:validation:Required
	ClusterRef corev1.LocalObjectReference `json:"clusterRef"`

	// Databases to provision on the target cluster.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	// +listType=map
	// +listMapKey=name
	Databases []DatabaseDefinition `json:"databases"`
}

type DatabaseMonitoring struct {
	// Ordered database-scoped sources; selector optional fields are unsupported.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:XValidation:rule="self.all(x, has(x.name) && x.name.size() > 0)",message="name must not be empty"
	// +kubebuilder:validation:XValidation:rule="self.all(x, x.key.size() > 0)",message="key must not be empty"
	// +optional
	CustomQueriesConfigMap []corev1.ConfigMapKeySelector `json:"customQueriesConfigMap,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="(has(self.passwordConfig) == has(oldSelf.passwordConfig))",message="passwordConfig cannot be altered after creation"
// +kubebuilder:validation:XValidation:rule="!has(self.passwordConfig) || self.passwordConfig == oldSelf.passwordConfig",message="passwordConfig is immutable once set"
// +kubebuilder:validation:XValidation:rule="has(self.template) == has(oldSelf.template) && (!has(self.template) || self.template == oldSelf.template)",message="template is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.encoding) == has(oldSelf.encoding) && (!has(self.encoding) || self.encoding == oldSelf.encoding)",message="encoding is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.locale) == has(oldSelf.locale) && (!has(self.locale) || self.locale == oldSelf.locale)",message="locale is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.localeProvider) == has(oldSelf.localeProvider) && (!has(self.localeProvider) || self.localeProvider == oldSelf.localeProvider)",message="localeProvider is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.localeCollate) == has(oldSelf.localeCollate) && (!has(self.localeCollate) || self.localeCollate == oldSelf.localeCollate)",message="localeCollate is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.localeCType) == has(oldSelf.localeCType) && (!has(self.localeCType) || self.localeCType == oldSelf.localeCType)",message="localeCType is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.icuLocale) == has(oldSelf.icuLocale) && (!has(self.icuLocale) || self.icuLocale == oldSelf.icuLocale)",message="icuLocale is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.icuRules) == has(oldSelf.icuRules) && (!has(self.icuRules) || self.icuRules == oldSelf.icuRules)",message="icuRules is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.builtinLocale) == has(oldSelf.builtinLocale) && (!has(self.builtinLocale) || self.builtinLocale == oldSelf.builtinLocale)",message="builtinLocale is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.collationVersion) == has(oldSelf.collationVersion) && (!has(self.collationVersion) || self.collationVersion == oldSelf.collationVersion)",message="collationVersion is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.builtinLocale) || self.localeProvider == 'builtin'",message="builtinLocale is only available when localeProvider is set to builtin"
// +kubebuilder:validation:XValidation:rule="!has(self.icuLocale) || self.localeProvider == 'icu'",message="icuLocale is only available when localeProvider is set to icu"
// +kubebuilder:validation:XValidation:rule="!has(self.icuRules) || self.localeProvider == 'icu'",message="icuRules is only available when localeProvider is set to icu"
// +kubebuilder:validation:XValidation:rule="!has(self.allowConnections) || self.allowConnections || !has(self.extensions) || self.extensions.size() == 0",message="extensions cannot be managed when allowConnections is false"
type DatabaseDefinition struct {
	// Name of the PostgreSQL database to create. It must start with a lowercase
	// letter, end with a lowercase letter or digit, and contain only lowercase
	// letters, digits, and internal hyphens (including repeated hyphens).
	// The -bg-<10 lowercase hex digits>- form is reserved for blue/green resources.
	// The name is preserved in PostgreSQL and derived Kubernetes resources.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('-bg-[0-9a-f]{10}-')",message="the -bg-<10 lowercase hex digits>- name form is reserved for blue/green resources"
	Name string `json:"name"`
	// AdminRoleName is the PostgreSQL role used as the database owner. When
	// omitted, it defaults to <name>_admin.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_$]{0,62}$`
	AdminRoleName string `json:"adminRoleName,omitempty"`
	// RWRoleName is the PostgreSQL role used by applications. When omitted, it
	// defaults to <name>_rw.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_$]{0,62}$`
	RWRoleName string `json:"rwRoleName,omitempty"`
	// Template is the PostgreSQL template used to create the database.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Template string `json:"template,omitempty"`
	// Encoding is the database character-set encoding selected at creation.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Encoding string `json:"encoding,omitempty"`
	// Locale sets the default collation order and character classification.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Locale string `json:"locale,omitempty"`
	// LocaleProvider selects the PostgreSQL locale provider. It is available
	// from PostgreSQL 16.
	// +optional
	// +kubebuilder:validation:MinLength=1
	LocaleProvider string `json:"localeProvider,omitempty"`
	// LocaleCollate maps to PostgreSQL LC_COLLATE.
	// +optional
	// +kubebuilder:validation:MinLength=1
	LocaleCollate string `json:"localeCollate,omitempty"`
	// LocaleCType maps to PostgreSQL LC_CTYPE.
	// +optional
	// +kubebuilder:validation:MinLength=1
	LocaleCType string `json:"localeCType,omitempty"`
	// ICULocale selects the ICU locale. It requires localeProvider=icu and is
	// available from PostgreSQL 15.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ICULocale string `json:"icuLocale,omitempty"`
	// ICURules provides additional ICU collation rules. It requires
	// localeProvider=icu and is available from PostgreSQL 16.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ICURules string `json:"icuRules,omitempty"`
	// BuiltinLocale selects the builtin locale. It requires
	// localeProvider=builtin and is available from PostgreSQL 17.
	// +optional
	// +kubebuilder:validation:MinLength=1
	BuiltinLocale string `json:"builtinLocale,omitempty"`
	// CollationVersion records the collation version selected at creation.
	// +optional
	// +kubebuilder:validation:MinLength=1
	CollationVersion string `json:"collationVersion,omitempty"`
	// IsTemplate controls whether PostgreSQL treats this database as a template.
	// +optional
	IsTemplate *bool `json:"isTemplate,omitempty"`
	// AllowConnections controls whether PostgreSQL accepts connections to this
	// database. SOK keeps a new database connectable until initial privileges
	// have been granted, then applies the requested value.
	// +optional
	AllowConnections *bool `json:"allowConnections,omitempty"`
	// ConnectionLimit is the maximum number of concurrent connections. -1 means
	// no limit.
	// +optional
	// +kubebuilder:validation:Minimum=-1
	ConnectionLimit *int32 `json:"connectionLimit,omitempty"`
	// Tablespace is the PostgreSQL tablespace associated with this database.
	// +optional
	Tablespace string `json:"tablespace,omitempty"`
	// PostgreSQL extensions to install in this database (e.g. "pg_trgm", "uuid-ossp").
	Extensions []string `json:"extensions,omitempty"`
	// DeletionPolicy controls what happens to the PostgreSQL database when this resource is deleted.
	// Delete removes the database; Retain leaves it in place.
	// +kubebuilder:validation:Enum=Delete;Retain
	// +kubebuilder:default=Delete
	DeletionPolicy string `json:"deletionPolicy,omitempty"`

	// External Admin and RW secret configuration,
	// if non empty, external secret management is mandatory.
	// +optional
	PasswordConfig *PasswordConfig `json:"passwordConfig,omitempty"`

	// +optional
	Monitoring *DatabaseMonitoring `json:"monitoring,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.externalAdminSecretRef.name.size() > 0",message="externalAdminSecretRef.name must not be empty"
// +kubebuilder:validation:XValidation:rule="self.externalRWSecretRef.name.size() > 0",message="externalRWSecretRef.name must not be empty"
// +kubebuilder:validation:XValidation:rule="self.externalAdminSecretRef.name != self.externalRWSecretRef.name",message="externalAdminSecretRef and externalRWSecretRef must reference different Secrets"
type PasswordConfig struct {
	// +kubebuilder:validation:Required
	ExternalAdminSecretRef corev1.LocalObjectReference `json:"externalAdminSecretRef"`
	// +kubebuilder:validation:Required
	ExternalRWSecretRef corev1.LocalObjectReference `json:"externalRWSecretRef"`
}

type DatabaseInfo struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	// +optional
	Message string `json:"message,omitempty"`
	// DatabaseRef identifies the CNPG Database after its initial SOK bootstrap
	// has completed. It remains present while later provider changes converge.
	// +optional
	DatabaseRef *corev1.LocalObjectReference `json:"databaseRef,omitempty"`
	// DatabaseUID identifies the exact provider Database that completed initial
	// bootstrap. A different UID requires bootstrap again.
	// +optional
	DatabaseUID        k8stypes.UID                 `json:"databaseUID,omitempty"`
	AdminUserSecretRef *corev1.SecretKeySelector    `json:"adminUserSecretRef,omitempty"`
	RWUserSecretRef    *corev1.SecretKeySelector    `json:"rwUserSecretRef,omitempty"`
	ConfigMapRef       *corev1.LocalObjectReference `json:"configMapRef,omitempty"`
	Roles              []DatabaseRoleInfo           `json:"roles,omitempty"`
}

// DatabaseCustomMetricsContribution is committed database-owned intent.
// Exists=false explicitly declares that the database does not participate.
type DatabaseCustomMetricsContribution struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// Digest used for cluster acknowledgement.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Revision string `json:"revision"`

	// False removes previously committed intent.
	// +kubebuilder:validation:Required
	Exists bool `json:"exists"`

	// +listType=atomic
	// +kubebuilder:validation:MaxItems=100
	// +optional
	CustomQueriesConfigMap []corev1.ConfigMapKeySelector `json:"customQueriesConfigMap,omitempty"`
}

// PostgresDatabaseCustomMetricsPublication is the current database-owned
// participation published for the PostgresCluster controller to consume.
type PostgresDatabaseCustomMetricsPublication struct {
	// ObservedGeneration identifies the PostgresDatabase spec generation used
	// to calculate Contributions.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration"`

	// Contributions contains one explicit participation decision per declared
	// database.
	// +kubebuilder:validation:Required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	Contributions []DatabaseCustomMetricsContribution `json:"contributions"`
}

// DatabaseRoleInfo is the committed credential-ready role surface published by
// the PostgresDatabase controller for the PostgresCluster controller to consume.
// +kubebuilder:validation:XValidation:rule="!self.exists || (has(self.secretRef) && self.secretRef.name.size() > 0)",message="secretRef.name is required when exists is true"
type DatabaseRoleInfo struct {
	// Name is an opaque PostgreSQL role name.
	Name string `json:"name"`

	// SecretRef references the Secret containing the role password. CNPG reads its
	// conventional password key, so only the Secret name crosses this boundary.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`

	// Exists declares whether this role should exist. false is an explicit drop signal.
	Exists bool `json:"exists"`
}

// PostgresDatabaseEndpointAcknowledgementStatus is a child-owned proof for one
// endpoint intent. The parent aggregates it; the child never writes parent status.
type PostgresDatabaseEndpointAcknowledgementStatus struct {
	// AttemptID identifies the active blue/green attempt.
	// +kubebuilder:validation:MinLength=1
	AttemptID string `json:"attemptID"`

	// IntentGeneration is the parent's monotonic endpoint-intent revision.
	// +kubebuilder:validation:Minimum=1
	IntentGeneration int64 `json:"intentGeneration"`

	// ObservedDatabaseGeneration is the child spec generation validated for this intent.
	// +kubebuilder:validation:Minimum=1
	ObservedDatabaseGeneration int64 `json:"observedDatabaseGeneration"`

	// GreenClusterUID binds the proof to the exact candidate CNPG Cluster.
	GreenClusterUID k8stypes.UID `json:"greenClusterUID"`

	// Databases contains one proof per declared database.
	// +listType=map
	// +listMapKey=databaseName
	// +optional
	Databases []DatabaseEndpointAcknowledgementStatus `json:"databases,omitempty"`
}

// DatabaseEndpointAcknowledgementStatus records validated or published routing
// data for one database access ConfigMap.
type DatabaseEndpointAcknowledgementStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// EndpointFingerprint covers the complete routing payload, including port.
	// +kubebuilder:validation:MinLength=1
	EndpointFingerprint string `json:"endpointFingerprint"`

	// ConfigMapUID is present after publication and read-back verification.
	// +optional
	ConfigMapUID k8stypes.UID `json:"configMapUID,omitempty"`

	// ConfigMapResourceVersion is diagnostic evidence of the verified read.
	// +optional
	ConfigMapResourceVersion string `json:"configMapResourceVersion,omitempty"`

	// +optional
	AcknowledgedAt *metav1.Time `json:"acknowledgedAt,omitempty"`
}

// PostgresDatabaseEnvironmentRetirementStatus binds child proofs to one retirement request.
type PostgresDatabaseEnvironmentRetirementStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	ParentUID k8stypes.UID `json:"parentUID"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	AttemptID string `json:"attemptID"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	RetirementGeneration int64 `json:"retirementGeneration"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	ObservedDatabaseGeneration int64 `json:"observedDatabaseGeneration"`

	// EnvironmentRef identifies the retired CNPG Cluster.
	// +kubebuilder:validation:Required
	EnvironmentRef corev1.ObjectReference `json:"environmentRef"`

	// Databases includes removed definitions from the parent's frozen inventory.
	// +listType=map
	// +listMapKey=databaseName
	// +optional
	Databases []DatabaseEnvironmentRetirementStatus `json:"databases,omitempty"`
}

// DatabaseEnvironmentRetirementStatus records verified provider declaration absence.
type DatabaseEnvironmentRetirementStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// Resources identifies the declarations verified absent.
	// +listType=atomic
	// +optional
	Resources []corev1.ObjectReference `json:"resources,omitempty"`

	// +optional
	AcknowledgedAt *metav1.Time `json:"acknowledgedAt,omitempty"`
}

// PostgresDatabaseStatus defines the observed state of PostgresDatabase.
type PostgresDatabaseStatus struct {
	// +optional
	Phase *string `json:"phase,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// LastTransitionTime is the start time of the active time-to-Ready cycle.
	// It is cleared when the PostgresDatabase successfully reaches Ready.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`

	// +optional
	Databases []DatabaseInfo `json:"databases,omitempty"`
	// CustomMetricsPublication is committed intent consumed by the
	// PostgresCluster controller. Nil or a stale observed generation means the
	// current participation has not been published yet.
	// +optional
	CustomMetricsPublication *PostgresDatabaseCustomMetricsPublication `json:"customMetricsPublication,omitempty"`
	// EndpointPreparation acknowledges green endpoint validation without changing
	// application-facing database ConfigMaps.
	// +optional
	EndpointPreparation *PostgresDatabaseEndpointAcknowledgementStatus `json:"endpointPreparation,omitempty"`
	// EndpointPublication acknowledges verified post-commit ConfigMap publication.
	// +optional
	EndpointPublication *PostgresDatabaseEndpointAcknowledgementStatus `json:"endpointPublication,omitempty"`
	// EnvironmentRetirement acknowledges removal from a non-authoritative environment.
	// +optional
	EnvironmentRetirement *PostgresDatabaseEnvironmentRetirementStatus `json:"environmentRetirement,omitempty"`
	// ObservedGeneration represents the .metadata.generation that the status was set based upon.
	// +optional
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`
	// ReconcileFailureType tracks the terminal condition that caused the controller to transition to a failure state.
	// +optional
	// +kubebuilder:validation:Enum=Privileges
	ReconcileFailureType string `json:"reconcileFailureType,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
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
