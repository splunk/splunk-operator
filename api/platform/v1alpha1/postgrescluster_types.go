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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// BootstrapFrom defines the source from which a PostgresCluster is bootstrapped via recovery.
// Exactly one of VolumeSnapshot or ObjectStorage must be set.
// +kubebuilder:validation:XValidation:rule="has(self.volumeSnapshot) != has(self.objectStorage)",message="exactly one of volumeSnapshot or objectStorage must be set"
type BootstrapFrom struct {
	// VolumeSnapshot restores from Kubernetes VolumeSnapshot resources.
	// Mutually exclusive with objectStorage.
	// +optional
	VolumeSnapshot *VolumeSnapshotSource `json:"volumeSnapshot,omitempty"`

	// ObjectStorage restores from an object storage backup (e.g. S3) managed by the
	// PostgresClusterClass. Bucket path and credentials are resolved from the class.
	// Mutually exclusive with volumeSnapshot.
	// +optional
	ObjectStorage *ObjectStorageSource `json:"objectStorage,omitempty"`

	// RecoveryTarget defines an optional point-in-time recovery (PITR) target.
	// When omitted, recovery replays all available WAL (recovery to latest).
	// For a volumeSnapshot source, setting recoveryTarget requires volumeSnapshot.walArchive
	// so WAL segments can be replayed past the snapshot point.
	// +optional
	RecoveryTarget *RecoveryTarget `json:"recoveryTarget,omitempty"`
}

// VolumeSnapshotSource identifies the VolumeSnapshot resources to use as the base backup.
type VolumeSnapshotSource struct {
	// Storage is the name of the VolumeSnapshot containing the PGDATA directory.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Storage string `json:"storage"`

	// WalStorage is the name of the VolumeSnapshot containing the pg_wal directory.
	// Required only when the source cluster had a separate WAL volume.
	// +optional
	// +kubebuilder:validation:MinLength=1
	WalStorage *string `json:"walStorage,omitempty"`

	// WalArchive identifies the object store WAL archive to replay WAL segments after the
	// snapshot. Bucket path and credentials are resolved from the class backup config.
	// Required when RecoveryTarget is set (PITR); optional for a plain snapshot restore.
	// +optional
	WalArchive *ObjectStorageSource `json:"walArchive,omitempty"`
}

// ObjectStorageSource identifies a backup in an object store managed by the PostgresClusterClass.
// Bucket path, credentials, and endpoint config are resolved from the class — not specified here.
type ObjectStorageSource struct {
	// ServerName is the identifier of the source cluster in the object store.
	// Must match the server name used when the backup was written.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ServerName string `json:"serverName"`
}

// RecoveryTargetType enumerates the kinds of point-in-time recovery target a user can request.
// +kubebuilder:validation:Enum=time;lsn;xid;name;immediate
type RecoveryTargetType string

const (
	// RecoveryTargetTime recovers up to a timestamp (RFC 3339), carried in RecoveryTarget.Value.
	RecoveryTargetTime RecoveryTargetType = "time"
	// RecoveryTargetLSN recovers up to a WAL log sequence number, carried in RecoveryTarget.Value.
	RecoveryTargetLSN RecoveryTargetType = "lsn"
	// RecoveryTargetXID recovers up to a transaction ID, carried in RecoveryTarget.Value.
	RecoveryTargetXID RecoveryTargetType = "xid"
	// RecoveryTargetName recovers to a named restore point (pg_create_restore_point), carried in
	// RecoveryTarget.Value.
	RecoveryTargetName RecoveryTargetType = "name"
	// RecoveryTargetImmediate ends recovery as soon as a consistent state is reached. It takes no
	// value — RecoveryTarget.Value must be empty for this type.
	RecoveryTargetImmediate RecoveryTargetType = "immediate"
)

// RecoveryTarget defines the point-in-time recovery target as a discriminated (type, value) pair.
// This mirrors PostgreSQL's own model — a single recovery_target_* is chosen — so the API cannot
// express two conflicting targets at once, and core can dispatch on a single Type field.
//   - type=time|lsn|xid|name require a non-empty value (the timestamp / LSN / XID / restore-point name).
//   - type=immediate takes no value; value must be empty.
//
// +kubebuilder:validation:XValidation:rule="self.type == 'immediate' ? !has(self.value) || size(self.value) == 0 : has(self.value) && size(self.value) > 0",message="value is required for target types time, lsn, xid, and name, and must be empty for type immediate"
type RecoveryTarget struct {
	// Type selects which kind of recovery target Value carries.
	// +kubebuilder:validation:Required
	Type RecoveryTargetType `json:"type"`

	// Value is the target's value, interpreted according to Type:
	// an RFC 3339 timestamp (time), a WAL LSN (lsn), a transaction ID (xid), or a restore-point name
	// (name). It must be empty when Type is immediate.
	// +optional
	Value string `json:"value,omitempty"`

	// Exclusive stops recovery just before the target rather than just after (default: false).
	// Ignored for type immediate.
	// +optional
	Exclusive *bool `json:"exclusive,omitempty"`
}

// PostgresClusterSpec defines the desired state of PostgresCluster.
// Validation rules: Class is immutable; Storage cannot decrease and
// PostgresVersion's major version cannot be downgraded once set, and neither
// can be removed once set. Instances can be raised, lowered, or cleared
// (clearing returns to the class default) subject to the scaling rules in
// scaling-out.md, which the admission webhook enforces against the merged
// effective instance count.
// +kubebuilder:validation:XValidation:rule="!has(self.postgresVersion) || self.postgresVersion.split('.')[0] in self.images.postgresql",message="the selected PostgreSQL major must have an image mapping"
// +kubebuilder:validation:XValidation:rule="!has(self.connectionPooler) || !has(self.connectionPooler.enabled) || !self.connectionPooler.enabled || has(self.images.pgbouncer)",message="images.pgbouncer is required when pooling is enabled"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.postgresVersion) || (has(self.postgresVersion) && int(self.postgresVersion.split('.')[0]) >= int(oldSelf.postgresVersion.split('.')[0]))",messageExpression="!has(self.postgresVersion) ? 'postgresVersion cannot be removed once set (was: ' + oldSelf.postgresVersion + ')' : 'postgresVersion major version cannot be downgraded (from: ' + oldSelf.postgresVersion + ', to: ' + self.postgresVersion + ')'"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.storage) || (has(self.storage) && quantity(self.storage).compareTo(quantity(oldSelf.storage)) >= 0)",messageExpression="!has(self.storage) ? 'storage cannot be removed once set (was: ' + string(oldSelf.storage) + ')' : 'storage size cannot be decreased (from: ' + string(oldSelf.storage) + ', to: ' + string(self.storage) + ')'"
// +kubebuilder:validation:XValidation:rule="(has(self.passwordConfig) == has(oldSelf.passwordConfig))",message="passwordConfig cannot be altered after creation"
// +kubebuilder:validation:XValidation:rule="!has(self.passwordConfig) || self.passwordConfig == oldSelf.passwordConfig",message="passwordConfig is immutable once set"

type PostgresClusterSpec struct {
	// This field is IMMUTABLE after creation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="class is immutable"
	Class string `json:"class"`

	// Storage overrides the storage size from ClusterClass.
	// Example: "5Gi"
	// +optional
	Storage *resource.Quantity `json:"storage,omitempty"`

	// Instances overrides the number of PostgreSQL instances from ClusterClass.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	Instances *int32 `json:"instances,omitempty"`

	// PostgresVersion is the PostgreSQL version (major or major.minor).
	// The major selects the pinned image in PostgresCluster.spec.images.postgresql.
	// +kubebuilder:validation:Pattern=`^(17|18)(\.[0-9]+)?$`
	// +optional
	PostgresVersion *string `json:"postgresVersion,omitempty"`

	// Images supplies customer-controlled images and namespaced registry credentials.
	// +kubebuilder:validation:Required
	Images *PostgresClusterImages `json:"images"`

	// Resources overrides CPU/memory resources from ClusterClass.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// PostgreSQLConfig overrides PostgreSQL engine parameters from ClusterClass.
	// Maps to postgresql.conf settings.
	// Example: {"shared_buffers": "128MB", "log_min_duration_statement": "500ms"}
	// +optional
	PostgreSQLConfig map[string]string `json:"postgresqlConfig,omitempty"`

	// PgHBA contains pg_hba.conf host-based authentication rules.
	// Defines client authentication and connection security (cluster-wide).
	// Example: ["hostssl all all 0.0.0.0/0 scram-sha-256"]
	// +optional
	PgHBA []string `json:"pgHBA,omitempty"`

	// ConnectionPooler controls whether PgBouncer connection pooling is deployed for this cluster.
	// Sub-fields override the matching values from the class-level connectionPooler config.
	// +optional
	ConnectionPooler *ConnectionPoolerEnableConfig `json:"connectionPooler,omitempty"`

	// ClusterDeletionPolicy controls the deletion behavior of the underlying CNPG Cluster when the PostgresCluster is deleted.
	// +kubebuilder:validation:Enum=Delete;Retain
	// +kubebuilder:default=Retain
	// +optional
	ClusterDeletionPolicy *string `json:"clusterDeletionPolicy,omitempty"`

	// Monitoring contains configuration for metrics exposure features.
	// +optional
	Monitoring *PostgresClusterMonitoring `json:"monitoring,omitempty"`

	// Backup overrides backup settings from ClusterClass.
	// Only generic fields (enabled, schedule) can be overridden.
	// +optional
	Backup *BackupConfig `json:"backup,omitempty"`

	// BootstrapFrom configures recovery-based bootstrapping from an existing backup.
	// When set, the cluster is initialized from the specified backup source instead of a fresh initdb.
	// This field is immutable after creation.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="bootstrapFrom is immutable"
	BootstrapFrom *BootstrapFrom `json:"bootstrapFrom,omitempty"`

	// External superuser secret configuration,
	// if non empty, external secret management is mandatory.
	// +optional
	PasswordConfig *SuperuserPasswordConfig `json:"passwordConfig,omitempty"`

	// PostgresMajorUpgradeConfig sets up the upgrade flow according to backup, version and strategy requirements.
	// +optional
	PostgresMajorUpgradeConfig *PostgresMajorUpgradeConfig `json:"postgresMajorUpgradeConfig,omitempty"`

	// TLS adds cluster-specific server DNS names to the class TLS policy.
	// +optional
	TLS *PostgresClusterTLS `json:"tls,omitempty"`
}

// PostgresClusterTLS contains cluster-specific TLS settings.
type PostgresClusterTLS struct {
	// ServerAltDNSNames are additional DNS names included in a cert-manager server certificate.
	// +listType=set
	// +kubebuilder:validation:MaxItems=100
	// +optional
	ServerAltDNSNames []string `json:"serverAltDNSNames,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.superuserExternalSecretRef.name.size() > 0",message="superuserExternalSecretRef.name must not be empty"
type SuperuserPasswordConfig struct {
	// +kubebuilder:validation:Required
	SuperuserExternalSecretRef corev1.LocalObjectReference `json:"superuserExternalSecretRef"`
}

// PostgresClusterMonitoring overrides monitoring configuration options for PostgresClusterClass.
// Set a field to false to disable a metric target that is enabled in the class.
type PostgresClusterMonitoring struct {
	// PostgreSQLMetrics overrides whether PostgreSQL metrics scraping is enabled.
	// When unset, the class-level setting applies.
	// +optional
	PostgreSQLMetrics *bool `json:"postgresqlMetrics,omitempty"`

	// ConnectionPoolerMetrics overrides whether connection pooler metrics scraping is enabled.
	// When unset, the class-level setting applies.
	// +optional
	ConnectionPoolerMetrics *bool `json:"connectionPoolerMetrics,omitempty"`

	// Ordered cluster-scoped sources; selector optional fields are unsupported.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:XValidation:rule="self.all(x, has(x.name) && x.name.size() > 0)",message="name must not be empty"
	// +kubebuilder:validation:XValidation:rule="self.all(x, x.key.size() > 0)",message="key must not be empty"
	// +optional
	CustomQueriesConfigMap []corev1.ConfigMapKeySelector `json:"customQueriesConfigMap,omitempty"`
}

// PostgresClusterResources defines references to Kubernetes resources related to the PostgresCluster, such as ConfigMaps and Secrets.
type PostgresClusterResources struct {
	// ConfigMapRef references the ConfigMap with connection endpoints.
	// Contains: CLUSTER_ENDPOINTS, POOLER_ENDPOINTS (if connection pooler enabled)
	// +optional
	ConfigMapRef *corev1.LocalObjectReference `json:"configMapRef,omitempty"`

	// SuperUserSecretRef references the Secret containing the superuser credentials.
	// +optional
	SuperUserSecretRef *corev1.SecretKeySelector `json:"superUserSecretRef,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.strategy == 'blueGreen' || !has(self.blueGreen)",message="blueGreen may be configured only when strategy is blueGreen"
type PostgresMajorUpgradeConfig struct {
	// Allow permits the operator to execute a PostgreSQL major-version
	// upgrade when spec.postgresVersion crosses a major-version boundary.
	// +optional
	Allow *bool `json:"allow,omitempty"`

	// Strategy selects the major-upgrade implementation.
	// pgUpgrade is the existing in-place implementation. blueGreen prepares a
	// replacement environment only when it is explicitly selected.
	// +kubebuilder:validation:Enum=pgUpgrade;blueGreen
	// +kubebuilder:default=pgUpgrade
	// +optional
	Strategy *string `json:"strategy,omitempty"`

	// BlueGreen declares the gates for the blue/green major-upgrade strategy.
	// Omitting this object has the same effective values as its defaults: all
	// gates are false and switchoverTimeout is 60 seconds.
	// +optional
	BlueGreen *PostgresBlueGreenUpgradeConfig `json:"blueGreen,omitempty"`
}

// PostgresBlueGreenUpgradeConfig contains the user-controlled gates for an
// explicitly selected blue/green major upgrade.
type PostgresBlueGreenUpgradeConfig struct {
	// Switchover authorizes the production endpoint handoff after the candidate
	// is ready. Once consumed, a later false value does not reverse the attempt.
	// +kubebuilder:default=false
	// +optional
	Switchover *bool `json:"switchover,omitempty"`

	// Cleanup authorizes deletion of the retained non-authoritative environment
	// after the attempt reaches a safe terminal boundary.
	// +kubebuilder:default=false
	// +optional
	Cleanup *bool `json:"cleanup,omitempty"`

	// Cancel requests pre-commit abandonment of the active attempt.
	// +kubebuilder:default=false
	// +optional
	Cancel *bool `json:"cancel,omitempty"`

	// SwitchoverTimeout bounds the operator-controlled endpoint handoff. The
	// workflow latches the effective value when switchover begins, so later spec
	// changes affect only a later attempt.
	// +kubebuilder:default="60s"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('30s') && duration(self) <= duration('3600s')",message="switchoverTimeout must be between 30s and 3600s"
	// +optional
	SwitchoverTimeout *metav1.Duration `json:"switchoverTimeout,omitempty"`
}

const (
	MinimumBlueGreenSwitchoverTimeout = 30 * time.Second
	DefaultBlueGreenSwitchoverTimeout = 60 * time.Second
	MaximumBlueGreenSwitchoverTimeout = time.Hour
)

// EffectiveSwitchoverTimeout returns the configured timeout or the documented
// default when the optional blue/green block or its timeout is omitted.
func (c *PostgresBlueGreenUpgradeConfig) EffectiveSwitchoverTimeout() time.Duration {
	if c == nil || c.SwitchoverTimeout == nil {
		return DefaultBlueGreenSwitchoverTimeout
	}
	return c.SwitchoverTimeout.Duration
}

// PostgresClusterFinalizationStatus records controller-observed deletion authority.
type PostgresClusterFinalizationStatus struct {
	// Version identifies the finalization protocol.
	// +kubebuilder:validation:Minimum=1
	Version int `json:"version"`
	// ParentUID binds the evidence to this logical cluster.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	ParentUID types.UID `json:"parentUID"`
	// Policy is latched before resource mutation.
	// +kubebuilder:validation:Enum=Delete;Retain
	Policy string `json:"policy"`
	// Resources preserves exact identities after deletion or owner detachment.
	// +listType=atomic
	// +optional
	Resources []corev1.ObjectReference `json:"resources,omitempty"`
	// HistoryHash invalidates SQL evidence when attempt history changes.
	HistoryHash string `json:"historyHash"`
	// SQLDone records the policy-specific teardown checkpoint.
	// +optional
	SQLDone bool `json:"sqlDone,omitempty"`
	// SQLBlocked records a replication writer whose cleaned attempt cannot be re-proved.
	// +optional
	SQLBlocked bool `json:"sqlBlocked,omitempty"`
	// SQLWarning records an incomplete bounded Delete teardown attempt.
	// +optional
	SQLWarning bool `json:"sqlWarning,omitempty"`
	// DeleteCA records the class retention policy before it becomes unavailable.
	// +optional
	DeleteCA bool `json:"deleteCA,omitempty"`
	// CASecrets identifies positively verified copied CA Secrets.
	// +listType=atomic
	// +optional
	CASecrets []types.UID `json:"caSecrets,omitempty"`
}

// PostgresClusterStatus defines the observed state of PostgresCluster.
type PostgresClusterStatus struct {
	// BlueGreenReadiness is an expiring advisory observation for the next supported major.
	// It does not authorize an upgrade or change operational readiness.
	// +optional
	BlueGreenReadiness *PostgresBlueGreenReadinessStatus `json:"blueGreenReadiness,omitempty"`

	// Finalization contains protected inventory and deletion checkpoints.
	// +optional
	Finalization *PostgresClusterFinalizationStatus `json:"finalization,omitempty"`

	// Phase represents the current phase of the PostgresCluster.
	// Values: "Pending", "Provisioning", "Failed", "Ready", "Deleting"
	// +optional
	Phase *string `json:"phase,omitempty"`

	// Conditions represent the latest available observations of the PostgresCluster's state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastTransitionTime is the start time of the active time-to-Ready cycle.
	// It is cleared when the PostgresCluster successfully reaches Ready.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`

	// ProvisionerRef identifies the CNPG Cluster managing this PostgresCluster.
	// It is authoritative when present; an absent reference falls back to the matching cluster name.
	// Its UID, when present, prevents a reused name from being treated as the same provider.
	// +optional
	ProvisionerRef *corev1.ObjectReference `json:"provisionerRef,omitempty"`

	// ConnectionPoolerStatus contains the observed state of the connection pooler.
	// Only populated when connection pooler is enabled in the PostgresClusterClass.
	// +optional
	ConnectionPoolerStatus *ConnectionPoolerStatus `json:"connectionPoolerStatus,omitempty"`

	// ManagedRolesStatus tracks the reconciliation status of managed roles.
	// +optional
	ManagedRolesStatus *ManagedRolesStatus `json:"managedRolesStatus,omitempty"`

	// Per-database decisions consumed by database readiness gates.
	// +optional
	CustomMetricsStatus *CustomMetricsStatus `json:"customMetricsStatus,omitempty"`

	// Resources contains references to related Kubernetes resources like ConfigMaps and Secrets.
	// +optional
	Resources *PostgresClusterResources `json:"resources,omitempty"`

	// ObservedGeneration represents the .metadata.generation that the status was set based upon.
	// +optional
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`

	// BackupStatus contains the observed state of backup configuration.
	// +optional
	BackupStatus *BackupStatus `json:"backupStatus,omitempty"`

	// Restore contains the observed state of a recovery-bootstrapped cluster.
	// +optional
	Restore *RestoreStatus `json:"restore,omitempty"`

	// Instances is the declared instance count reported by the underlying
	// provisioner.
	// +optional
	Instances *int32 `json:"instances,omitempty"`

	// ReadyInstances is the number of instances reported as ready by the
	// underlying provisioner.
	// +optional
	ReadyInstances *int32 `json:"readyInstances,omitempty"`

	// CurrentPrimary is the name of the pod currently hosting the primary.
	// +optional
	CurrentPrimary *string `json:"currentPrimary,omitempty"`

	// PostgresMajorUpgradeStatus contains the information
	// about upgrade completion and any needed rollback/backup information
	// shall the upgrade be reverted manually.
	// It's a list to support a case of multi version upgrade.
	// +optional
	PostgresMajorUpgradeStatus []PostgresMajorUpgradeStatus `json:"postgresMajorUpgradeStatus,omitempty"`

	// BlueGreenCommitSequence is the highest committed endpoint sequence for
	// this cluster. It survives cleanup and pruning of individual attempts.
	// +kubebuilder:validation:Minimum=0
	// +optional
	BlueGreenCommitSequence int64 `json:"blueGreenCommitSequence,omitzero"`

	// CurrentPgVersion is the PostgreSQL major version currently running against
	// the data directory, as reported by CNPG (PGDataImageInfo.MajorVersion).
	// Written on every reconcile; used as the source-version baseline for the
	// major-version upgrade use case when no prior upgrade status entries exist.
	// +optional
	CurrentPgVersion string `json:"currentPgVersion,omitempty"`
}

// CustomMetricsStatus crosses the cluster-to-database acknowledgement boundary.
type CustomMetricsStatus struct {
	// +listType=map
	// +listMapKey=postgresDatabaseName
	// +listMapKey=postgresDatabaseUID
	// +listMapKey=databaseName
	// +optional
	DatabaseContributions []DatabaseCustomMetricsStatus `json:"databaseContributions,omitempty"`
}

type DatabaseCustomMetricsStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseName string `json:"postgresDatabaseName"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseUID string `json:"postgresDatabaseUID"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DesiredRevision string `json:"desiredRevision"`
	// +optional
	AppliedRevision string `json:"appliedRevision,omitempty"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=True;False;Unknown
	Status metav1.ConditionStatus `json:"status"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Reason string `json:"reason"`
	// +kubebuilder:validation:Required
	Message string `json:"message"`
}

// ManagedRolesStatus tracks the state of managed PostgreSQL roles.
type ManagedRolesStatus struct {
	// Reconciled contains roles that have been successfully created and are ready.
	// +optional
	Reconciled []string `json:"reconciled,omitempty"`

	// Pending contains roles that are being created but not yet ready.
	// +optional
	Pending []string `json:"pending,omitempty"`

	// Failed contains roles that failed to reconcile with error messages.
	// +optional
	Failed map[string]string `json:"failed,omitempty"`

	// RoleOwners is the durable incumbency map from role name to owning PostgresDatabase.
	// +optional
	RoleOwners map[string]RoleOwnerReference `json:"roleOwners,omitempty"`

	// Conflicts contains non-fatal role ownership conflicts detected while computing desired roles.
	// +optional
	Conflicts []RoleConflict `json:"conflicts,omitempty"`
}

// RoleOwnerReference identifies the PostgresDatabase that owns a managed role.
type RoleOwnerReference struct {
	// Name is the owning PostgresDatabase name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// UID is the owning PostgresDatabase UID.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	UID string `json:"uid"`
}

// RoleConflict records a role-level ownership conflict.
type RoleConflict struct {
	// Role is the contested PostgreSQL role name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Role string `json:"role"`

	// ClaimedBy is the incumbent or winner, when one exists.
	// +optional
	ClaimedBy *RoleOwnerReference `json:"claimedBy,omitempty"`

	// AttemptedBy is the PostgresDatabase whose claim was withheld.
	AttemptedBy RoleOwnerReference `json:"attemptedBy"`
}

// ConnectionPoolerStatus contains the observed state of the connection pooler.
type ConnectionPoolerStatus struct {
	// Enabled indicates whether pooler is active for this cluster.
	Enabled bool `json:"enabled"`

	// ReadWriteEnabled is true when the RW pooler resource is reconciled by the operator.
	// +optional
	ReadWriteEnabled bool `json:"readWriteEnabled,omitempty"`

	// ReadOnlyEnabled is true when the RO pooler resource is reconciled by the operator.
	// Independent consumers should mirror this gate before advertising RO pooler endpoints.
	// +optional
	ReadOnlyEnabled bool `json:"readOnlyEnabled,omitempty"`
}

// BackupStatus contains the observed state of backup configuration.
type BackupStatus struct {
	// VolumeSnapshot contains status for volume snapshot backups.
	// +optional
	VolumeSnapshot *VolumeSnapshotBackupStatus `json:"volumeSnapshot,omitempty"`

	// ObjectStore contains status for barman object storage backups.
	// +optional
	ObjectStore *ObjectStoreBackupStatus `json:"objectStore,omitempty"`
}

// ObjectStoreBackupStatus contains the observed state of barman object storage backups.
type ObjectStoreBackupStatus struct {
	// Enabled indicates whether object store backups are active.
	Enabled bool `json:"enabled"`

	// LastScheduleTime is when the last backup was scheduled.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// NextScheduleTime is the next scheduled backup time.
	// +optional
	NextScheduleTime *metav1.Time `json:"nextScheduleTime,omitempty"`
}

// VolumeSnapshotBackupStatus contains the observed state of volume snapshot backups.
type VolumeSnapshotBackupStatus struct {
	// Enabled indicates whether volume snapshot backups are active.
	Enabled bool `json:"enabled"`

	// LastScheduleTime is when the last backup was scheduled.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// NextScheduleTime is the next scheduled backup time.
	// +optional
	NextScheduleTime *metav1.Time `json:"nextScheduleTime,omitempty"`
}

// RestoreStatus contains the observed state of a recovery-bootstrapped cluster.
type RestoreStatus struct {
	// Source identifies the backup the cluster was restored from.
	// +optional
	Source RestoreSourceStatus `json:"source,omitempty"`

	// CredentialSweep tracks the post-recovery credential sweep.
	// +optional
	CredentialSweep RestoreCredentialSweepStatus `json:"credentialSweep,omitempty"`
}

// RestoreSourceStatus identifies the backup source used during recovery.
type RestoreSourceStatus struct {
	// VolumeSnapshot is the name of the VolumeSnapshot the cluster was restored from.
	// +optional
	VolumeSnapshot *string `json:"volumeSnapshot,omitempty"`

	// ObjectStorage is the server name of the object storage backup the cluster was restored from.
	// +optional
	ObjectStorage *string `json:"objectStorage,omitempty"`

	// RequestedRecoveryTarget echoes the point-in-time recovery target requested in spec.bootstrapFrom,
	// if any. It is derived from the desired spec, not observed from the provider, so it records what
	// the restore was asked to recover to (not a confirmation of where recovery actually stopped).
	// Nil for recovery to the latest available WAL.
	// +optional
	RequestedRecoveryTarget *RecoveryTargetStatus `json:"requestedRecoveryTarget,omitempty"`
}

// RecoveryTargetStatus is the structured echo of a requested recovery target, mirroring the
// spec RecoveryTarget shape so status consumers do not have to parse a formatted string.
type RecoveryTargetStatus struct {
	// Type is the kind of recovery target that was requested.
	Type RecoveryTargetType `json:"type"`

	// Value is the target's value (empty for type immediate).
	// +optional
	Value string `json:"value,omitempty"`

	// Exclusive reports whether recovery was requested to stop just before the target (true) rather
	// than just after (false/omitted).
	// +optional
	Exclusive *bool `json:"exclusive,omitempty"`
}

// RestoreCredentialSweepStatus tracks whether the post-recovery credential sweep has run.
type RestoreCredentialSweepStatus struct {
	// Completed is true once the credential sweep has run successfully.
	// +optional
	Completed bool `json:"completed,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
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

type PostgresMajorUpgradeStatus struct {
	Phase           *string            `json:"phase,omitempty"`
	Strategy        *string            `json:"strategy,omitempty"`
	SourcePgVersion *string            `json:"sourcePgVersion,omitempty"`
	TargetPgVersion *string            `json:"targetPgVersion,omitempty"`
	StartedAt       *metav1.Time       `json:"startedAt,omitempty"`
	CompletedAt     *metav1.Time       `json:"completedAt,omitempty"`
	Conditions      []metav1.Condition `json:"conditions,omitempty"`
	BackupStatus    *BackupStatus      `json:"backupStatus,omitempty"`
	// BackupNames holds the names of the CNPG Backup objects created as
	// rollback baselines for this upgrade hop. Use these to locate the
	// backup and any provider-specific references needed for manual recovery.
	// +optional
	BackupNames *UpgradeBackupNames `json:"backupNames,omitempty"`
	// BlueGreen contains the durable state for an attempt that selected the
	// blueGreen strategy. It is absent from existing pgUpgrade history entries.
	// +optional
	BlueGreen *PostgresBlueGreenUpgradeStatus `json:"blueGreen,omitempty"`
}

// PostgresBlueGreenUpgradeStatus is the durable inventory and recovery record
// for one blue/green major-upgrade attempt. The parent major-upgrade phase
// remains the strategy-neutral production-progress state.
type PostgresBlueGreenUpgradeStatus struct {
	// AttemptID identifies one durable blue/green execution for a source and
	// target PostgreSQL major-version pair.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	AttemptID string `json:"attemptID"`

	// SubscriptionCreationAuthorized is false for new attempts until a status
	// write authorizes creating subscriptions. Omission identifies legacy attempts.
	// +optional
	SubscriptionCreationAuthorized *bool `json:"subscriptionCreationAuthorized,omitempty"`

	// SubscriptionPublisher identifies the blue primary and timeline authorized
	// to seed this attempt's logical subscriptions. It is recorded together with
	// SubscriptionCreationAuthorized and is immutable for the attempt.
	// +optional
	SubscriptionPublisher *BlueGreenPublisherStatus `json:"subscriptionPublisher,omitempty"`

	// RearmedAt records that the controller observed allow=false after this
	// cleaned attempt. A later allow=true may start a new attempt for the same
	// source, target, and strategy only after this observation.
	// +optional
	RearmedAt *metav1.Time `json:"rearmedAt,omitempty"`

	// HistoryCompacted marks a cleaned attempt whose detailed cutover evidence
	// has been replaced by the durable history summary. It is set only when
	// the cluster status store compacts that attempt.
	// +optional
	HistoryCompacted bool `json:"historyCompacted,omitempty"`

	// RebuildRequired records why the operator can no longer prove that this
	// attempt's candidate, replication history, or frozen baseline is valid.
	// It is write-once and is never set after endpoint commit. A retry cannot
	// reuse the attempt; it must be cancelled, cleaned up, and replaced by a
	// new attempt.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	RebuildRequired *string `json:"rebuildRequired,omitempty"`

	// Blue is the source environment that is authoritative before endpoint
	// commit.
	// +optional
	Blue *BlueGreenEnvironmentStatus `json:"blue,omitempty"`

	// Green is the target-major candidate environment.
	// +optional
	Green *BlueGreenEnvironmentStatus `json:"green,omitempty"`

	// CandidateEndpoints are the green endpoints exposed for pre-switchover
	// validation only.
	// +optional
	CandidateEndpoints *BlueGreenCandidateEndpointsStatus `json:"candidateEndpoints,omitempty"`

	// DatabaseReplication records the schema-import and logical-replication
	// inventory for each managed database.
	// +listType=map
	// +listMapKey=postgresDatabaseName
	// +listMapKey=postgresDatabaseUID
	// +listMapKey=databaseName
	// +optional
	DatabaseReplication []BlueGreenDatabaseReplicationStatus `json:"databaseReplication,omitempty"`

	// CredentialFingerprints are content fingerprints for credentials frozen for
	// this attempt. They never expose Secret contents in status.
	// +listType=map
	// +listMapKey=secretName
	// +listMapKey=secretUID
	// +optional
	CredentialFingerprints []BlueGreenCredentialFingerprintStatus `json:"credentialFingerprints,omitempty"`

	// SourceConfigurationFingerprint is the normalized controller and CNPG
	// configuration baseline captured before publisher preparation. It contains
	// no Secret material and is rechecked by later blue/green stages.
	// +optional
	SourceConfigurationFingerprint *string `json:"sourceConfigurationFingerprint,omitempty"`

	// SourcePreparation is the write-once receipt for completed source-side
	// replication preparation. Later stages use it rather than inferred phase
	// conditions to avoid repeating source mutations.
	// +optional
	SourcePreparation *BlueGreenSourcePreparationStatus `json:"sourcePreparation,omitempty"`

	// Gates records the generation and time at which each user permission was
	// first consumed.
	// +optional
	Gates *BlueGreenGateStatus `json:"gates,omitempty"`

	// BlueGreenEndpointProtocolStatus is owned by the endpoint coordinator.
	BlueGreenEndpointProtocolStatus `json:",inline"`

	// Switchover records the latched timeout and the durable handoff milestones.
	// +optional
	Switchover *BlueGreenSwitchoverStatus `json:"switchover,omitempty"`

	// Recoverability records the verified target-major backup and WAL archive
	// baseline required before source cleanup.
	// +optional
	Recoverability *BlueGreenRecoverabilityStatus `json:"recoverability,omitempty"`

	// Completion records committed progress.
	// +optional
	Completion *BlueGreenCompletionStatus `json:"completion,omitempty"`

	// Cleanup progresses independently of production completion because a
	// retained environment is not a lossless rollback target.
	// +optional
	Cleanup *BlueGreenCleanupStatus `json:"cleanup,omitempty"`

	// Conditions describe whether a stage gate can be consumed. They do not
	// replace the user's desired gate values.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// BlueGreenEndpointProtocolStatus groups coordinator-owned status without changing
// the serialized field names. Runtime progress preserves this group as a unit.
type BlueGreenEndpointProtocolStatus struct {
	// EndpointPreparation records green-endpoint validation before canonical commit.
	// +optional
	EndpointPreparation *BlueGreenEndpointPreparationStatus `json:"endpointPreparation,omitempty"`

	// EndpointIntentRevision is monotonic for this attempt, including after
	// cancellation clears a pending preparation intent.
	// +optional
	// +kubebuilder:validation:Minimum=0
	EndpointIntentRevision int64 `json:"endpointIntentRevision,omitempty"`

	// EndpointPublication records database access ConfigMap publication after canonical commit.
	// +optional
	EndpointPublication *BlueGreenEndpointPublicationStatus `json:"endpointPublication,omitempty"`

	// CommitReceipt is monotonic evidence that the canonical cluster access
	// ConfigMap committed the green environment.
	// +optional
	CommitReceipt *BlueGreenCommitReceiptStatus `json:"commitReceipt,omitempty"`

	// CanonicalRecovery binds a recreated canonical ConfigMap to an existing
	// commit receipt. It never authorizes a first endpoint commit.
	// +optional
	CanonicalRecovery *BlueGreenCanonicalRecoveryStatus `json:"canonicalRecovery,omitempty"`
}

// BlueGreenEnvironmentStatus identifies one CNPG environment managed during a
// blue/green attempt.
type BlueGreenEnvironmentStatus struct {
	// Ref identifies the CNPG Cluster for this environment.
	// +kubebuilder:validation:Required
	Ref corev1.ObjectReference `json:"ref"`

	// AvailableAt is the time at which the environment's required topology was
	// last observed healthy.
	// +optional
	AvailableAt *metav1.Time `json:"availableAt,omitempty"`
}

// BlueGreenCandidateEndpointsStatus identifies green Services that may be used
// for pre-switchover validation while green is write guarded.
type BlueGreenCandidateEndpointsStatus struct {
	// DirectService identifies the candidate's direct CNPG Service.
	// +optional
	DirectService *corev1.ObjectReference `json:"directService,omitempty"`

	// PoolerService identifies the optional candidate Pooler Service.
	// +optional
	PoolerService *corev1.ObjectReference `json:"poolerService,omitempty"`
}

// BlueGreenPublisherStatus identifies the PostgreSQL publisher used by the attempt.
type BlueGreenPublisherStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Primary string `json:"primary"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	Timeline int `json:"timeline"`
}

// BlueGreenDatabaseReplicationStatus records the durable replication state of
// one PostgresDatabase database during an attempt.
type BlueGreenDatabaseReplicationStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseName string `json:"postgresDatabaseName"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseUID string `json:"postgresDatabaseUID"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// +optional
	SchemaImported *bool `json:"schemaImported,omitempty"`

	// +optional
	InitialCopyComplete *bool `json:"initialCopyComplete,omitempty"`

	// +optional
	SubscriptionHealthy *bool `json:"subscriptionHealthy,omitempty"`

	// +optional
	SlotHealthy *bool `json:"slotHealthy,omitempty"`

	// SourceSchemaFingerprint is the normalized source schema baseline captured
	// before import and rechecked at each immutable workflow boundary.
	// +optional
	SourceSchemaFingerprint *string `json:"sourceSchemaFingerprint,omitempty"`

	// TargetSchemaFingerprint is the normalized target schema baseline after
	// schema import and before the candidate can become ready.
	// +optional
	TargetSchemaFingerprint *string `json:"targetSchemaFingerprint,omitempty"`

	// SourceAccessPolicyFingerprint is the normalized source access-policy
	// baseline used to detect unsupported drift during the attempt.
	// +optional
	SourceAccessPolicyFingerprint *string `json:"sourceAccessPolicyFingerprint,omitempty"`

	// TargetAccessPolicyFingerprint is the target's verified access-policy
	// fingerprint after declared roles and credentials are reconciled.
	// +optional
	TargetAccessPolicyFingerprint *string `json:"targetAccessPolicyFingerprint,omitempty"`

	// ReplicaSlots records the validity of this database subscription's slot on
	// every eligible blue replica. A candidate cannot be ready while any entry
	// is missing or invalid.
	// +listType=map
	// +listMapKey=replicaName
	// +listMapKey=replicaUID
	// +listMapKey=slotName
	// +optional
	ReplicaSlots []BlueGreenReplicaSlotStatus `json:"replicaSlots,omitempty"`

	// Failure records the most recent database-specific reason the candidate
	// cannot advance.
	// +optional
	Failure *string `json:"failure,omitempty"`
}

// BlueGreenReplicaSlotStatus records one logical slot's durable health on an
// eligible blue replica for a managed database.
type BlueGreenReplicaSlotStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ReplicaName string `json:"replicaName"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ReplicaUID string `json:"replicaUID"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	SlotName string `json:"slotName"`

	// +optional
	Valid *bool `json:"valid,omitempty"`

	// +optional
	VerifiedAt *metav1.Time `json:"verifiedAt,omitempty"`

	// +optional
	Failure *string `json:"failure,omitempty"`
}

// BlueGreenCredentialFingerprintStatus records an opaque fingerprint for one
// credential Secret whose contents are frozen for a blue/green attempt.
type BlueGreenCredentialFingerprintStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	SecretUID string `json:"secretUID"`

	// Fingerprint is an opaque, normalized digest. It must not contain Secret
	// data or credentials.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Fingerprint string `json:"fingerprint"`

	// +optional
	CapturedAt *metav1.Time `json:"capturedAt,omitempty"`

	// +optional
	VerifiedAt *metav1.Time `json:"verifiedAt,omitempty"`
}

// BlueGreenGateStatus stores durable evidence that a desired gate was consumed
// by the workflow.
type BlueGreenGateStatus struct {
	// +optional
	Allow *BlueGreenGateConsumptionStatus `json:"allow,omitempty"`

	// +optional
	Switchover *BlueGreenGateConsumptionStatus `json:"switchover,omitempty"`

	// +optional
	Cleanup *BlueGreenGateConsumptionStatus `json:"cleanup,omitempty"`

	// Cancellation records both the request and the completed cancellation.
	// +optional
	Cancellation *BlueGreenCancellationStatus `json:"cancellation,omitempty"`
}

// BlueGreenGateConsumptionStatus records one irreversible gate consumption.
type BlueGreenGateConsumptionStatus struct {
	// Generation is the PostgresCluster generation that first authorized the
	// gate.
	Generation int64 `json:"generation"`

	// ConsumedAt is the time at which the workflow consumed the gate.
	// +optional
	ConsumedAt *metav1.Time `json:"consumedAt,omitempty"`
}

// BlueGreenCancellationStatus records an explicit pre-commit cancellation.
// Each step is write-once so an interrupted cancellation resumes at the first
// unrecorded step.
type BlueGreenCancellationStatus struct {
	// GreenReplicationRemovedAt proves actual subscriber SQL removal.
	// +optional
	GreenReplicationRemovedAt *metav1.Time `json:"greenReplicationRemovedAt,omitempty"`

	// GreenReplicationProofVersion identifies SQL proof recorded after CNPG
	// acknowledged its subscription writer. Zero identifies legacy receipts.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1
	// +optional
	GreenReplicationProofVersion int32 `json:"greenReplicationProofVersion,omitempty"`

	// RequestedAt latches the cancellation. Once recorded, the attempt cannot
	// resume preparation or switchover, even if the cancel gate is cleared.
	// +optional
	RequestedAt *metav1.Time `json:"requestedAt,omitempty"`

	// SourceAccessRestoredAt records verified blue endpoint publication and
	// blue application access.
	// +optional
	SourceAccessRestoredAt *metav1.Time `json:"sourceAccessRestoredAt,omitempty"`

	// ReplicationRemovedAt records verified removal of the attempt's logical
	// replication resources and source slots.
	// +optional
	ReplicationRemovedAt *metav1.Time `json:"replicationRemovedAt,omitempty"`

	// CredentialsRemovedAt records removal of the attempt's temporary roles and
	// credential Secrets.
	// +optional
	CredentialsRemovedAt *metav1.Time `json:"credentialsRemovedAt,omitempty"`

	// GreenFencedAt records verified application fencing of the retained green
	// candidate.
	// +optional
	GreenFencedAt *metav1.Time `json:"greenFencedAt,omitempty"`

	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// BlueGreenEndpointPreparationStatus records pre-commit green endpoint validation.
type BlueGreenEndpointPreparationStatus struct {
	Generation int64 `json:"generation"`

	// EndpointFingerprint binds the intent to the complete green routing payload.
	// +optional
	EndpointFingerprint *string `json:"endpointFingerprint,omitempty"`

	// Routing is the prepared non-sensitive endpoint payload. It allows a
	// previously committed canonical record to be repaired while green is down.
	// +kubebuilder:validation:MaxProperties=8
	// +optional
	Routing map[string]string `json:"routing,omitempty"`

	// AccessMetadata preserves only the canonical username and credential/CA
	// Secret selectors. It never contains credential values.
	// +kubebuilder:validation:MaxProperties=3
	// +optional
	AccessMetadata map[string]string `json:"accessMetadata,omitempty"`

	// +listType=map
	// +listMapKey=postgresDatabaseName
	// +listMapKey=postgresDatabaseUID
	// +listMapKey=databaseName
	// +optional
	Acknowledgements []BlueGreenEndpointPreparationAcknowledgementStatus `json:"acknowledgements,omitempty"`
}

type BlueGreenEndpointPreparationAcknowledgementStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseName string `json:"postgresDatabaseName"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseUID string `json:"postgresDatabaseUID"`

	// PostgresDatabaseGeneration invalidates a proof after a child spec change.
	// +optional
	// +kubebuilder:validation:Minimum=1
	PostgresDatabaseGeneration int64 `json:"postgresDatabaseGeneration,omitempty"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// +optional
	EndpointFingerprint *string `json:"endpointFingerprint,omitempty"`

	// +optional
	ValidatedAt *metav1.Time `json:"validatedAt,omitempty"`
}

// BlueGreenEndpointPublicationStatus records post-commit ConfigMap publication.
type BlueGreenEndpointPublicationStatus struct {
	Generation int64 `json:"generation"`

	// EndpointFingerprint is copied from the prepared green routing payload.
	// +optional
	EndpointFingerprint *string `json:"endpointFingerprint,omitempty"`

	// Acknowledgements records one post-commit ConfigMap publication per database.
	// +listType=map
	// +listMapKey=postgresDatabaseName
	// +listMapKey=postgresDatabaseUID
	// +listMapKey=databaseName
	// +optional
	Acknowledgements []BlueGreenEndpointPublicationAcknowledgementStatus `json:"acknowledgements,omitempty"`
}

// BlueGreenEndpointPublicationAcknowledgementStatus records one post-commit publication.
type BlueGreenEndpointPublicationAcknowledgementStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseName string `json:"postgresDatabaseName"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseUID string `json:"postgresDatabaseUID"`

	// PostgresDatabaseGeneration invalidates a proof after a child spec change.
	// +optional
	// +kubebuilder:validation:Minimum=1
	PostgresDatabaseGeneration int64 `json:"postgresDatabaseGeneration,omitempty"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// EndpointFingerprint is the published endpoint value.
	// +optional
	EndpointFingerprint *string `json:"endpointFingerprint,omitempty"`

	// +optional
	AcknowledgedAt *metav1.Time `json:"acknowledgedAt,omitempty"`
}

// BlueGreenSourcePreparationStatus records successful source-side replication
// preparation for one blue/green attempt.
type BlueGreenSourcePreparationStatus struct {
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// BlueGreenCommitReceiptStatus is monotonic evidence of the irreversible
// canonical endpoint commit.
type BlueGreenCommitReceiptStatus struct {
	// Sequence is incremented only when a later endpoint commit is observed.
	Sequence int64 `json:"sequence"`

	// +optional
	CommittedAt *metav1.Time `json:"committedAt,omitempty"`

	// CanonicalConfigMap identifies the externally observable commit record.
	// +optional
	CanonicalConfigMap *corev1.ObjectReference `json:"canonicalConfigMap,omitempty"`

	// Target identifies the environment made authoritative by the commit.
	// +optional
	Target *corev1.ObjectReference `json:"target,omitempty"`
}

// BlueGreenCanonicalRecoveryStatus proves an endpoint projection was recreated
// from the immutable payload of an already committed attempt.
type BlueGreenCanonicalRecoveryStatus struct {
	CommitSequence      int64                  `json:"commitSequence"`
	ConfigMap           corev1.ObjectReference `json:"configMap"`
	EndpointFingerprint string                 `json:"endpointFingerprint"`
	// +optional
	RecoveredAt *metav1.Time `json:"recoveredAt,omitempty"`
}

// BlueGreenSwitchoverStatus records the timeout policy and durable handoff
// milestones for one attempt.
type BlueGreenSwitchoverStatus struct {
	// BlueGreenCutoverAccessStatus is attempt-scoped and survives every retry.
	// Inlining preserves the existing v1alpha1 JSON representation.
	BlueGreenCutoverAccessStatus `json:",inline"`
	// BlueGreenSwitchoverWindow is replaced as a unit for each authorized retry.
	BlueGreenSwitchoverWindow `json:",inline"`
}

// BlueGreenCutoverAccessStatus owns immutable access recovery baselines and
// attempt-scoped guard removal, independently of any interruption window.
type BlueGreenCutoverAccessStatus struct {
	// ControlIdentity references the attempt-owned operator credential. Its
	// password is never included in status or application connection metadata.
	// +optional
	ControlIdentity *BlueGreenControlIdentityStatus `json:"controlIdentity,omitempty"`

	// OriginalHBA stores the source CNPG HBA rules before the operator adds its
	// temporary switchover fence. A pointer preserves an intentionally empty list.
	// +optional
	OriginalHBA *[]string `json:"originalHBA,omitempty"`

	// OriginalRoleLogins stores only login flags for managed application roles;
	// role names and flags are restored after the endpoint publication barrier.
	// +listType=map
	// +listMapKey=roleName
	// +optional
	OriginalRoleLogins []BlueGreenRoleLoginStatus `json:"originalRoleLogins,omitempty"`

	// GreenOriginalHBA records green's independent HBA baseline for opening it
	// after the publication barrier.
	// +optional
	GreenOriginalHBA *[]string `json:"greenOriginalHBA,omitempty"`

	// GreenOriginalRoleLogins records green's independent managed-role baseline.
	// +listType=map
	// +listMapKey=roleName
	// +optional
	GreenOriginalRoleLogins []BlueGreenRoleLoginStatus `json:"greenOriginalRoleLogins,omitempty"`

	// GreenConfigurationFingerprint freezes the full defaulted candidate spec
	// before control preparation or access overlays are applied.
	// +optional
	GreenConfigurationFingerprint *string `json:"greenConfigurationFingerprint,omitempty"`

	// GreenCredentialFingerprints also freezes candidate-specific credentials,
	// including a generated green superuser Secret distinct from blue's.
	// +listType=map
	// +listMapKey=secretName
	// +listMapKey=secretUID
	// +optional
	GreenCredentialFingerprints []BlueGreenCredentialFingerprintStatus `json:"greenCredentialFingerprints,omitempty"`

	// CandidateGuardsRemovedAt records guard removal while green was fenced.
	// +optional
	CandidateGuardsRemovedAt *metav1.Time `json:"candidateGuardsRemovedAt,omitempty"`

	// CandidateGuardsRemovalStartedAt authorizes idempotent guard removal behind
	// the verified green fence, including recovery after a lost SQL response.
	// +optional
	CandidateGuardsRemovalStartedAt *metav1.Time `json:"candidateGuardsRemovalStartedAt,omitempty"`
}

// BlueGreenSwitchoverWindow contains only interruption-scoped receipts. A retry
// retains the access baseline and replaces this entire value.
type BlueGreenSwitchoverWindow struct {
	// Sequence identifies a bounded interruption window within this attempt.
	// A later window requires verified blue restoration and a new retry request.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Sequence int64 `json:"sequence,omitempty"`

	// RetryRequestedAt is the explicit retry request consumed for this window.
	// +optional
	RetryRequestedAt *metav1.Time `json:"retryRequestedAt,omitempty"`

	// LatchedTimeout is the effective timeout copied from the spec when fencing
	// begins.
	// +optional
	LatchedTimeout *metav1.Duration `json:"latchedTimeout,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FenceAppliedAt records when the attempt-scoped access fence was applied
	// to both PostgreSQL environments.
	// +optional
	FenceAppliedAt *metav1.Time `json:"fenceAppliedAt,omitempty"`

	// FenceVerifiedAt records SQL and CNPG proof that application writes are
	// blocked while the operator control and replication identities remain usable.
	// +optional
	FenceVerifiedAt *metav1.Time `json:"fenceVerifiedAt,omitempty"`

	// DrainCompletedAt records completion of the bounded blue transaction drain
	// and termination of ordinary or unclassified sessions in both environments.
	// +optional
	DrainCompletedAt *metav1.Time `json:"drainCompletedAt,omitempty"`

	// BlueSessionsTerminatedAt records the post-publication removal of remaining
	// read-only sessions from the former production environment.
	// +optional
	BlueSessionsTerminatedAt *metav1.Time `json:"blueSessionsTerminatedAt,omitempty"`

	// GreenFenceRemovedAt records the verified opening of application access on
	// green after database endpoint publication completes.
	// +optional
	GreenFenceRemovedAt *metav1.Time `json:"greenFenceRemovedAt,omitempty"`

	// SourceFenceRestoredAt proves a failed pre-commit window restored blue's
	// declared and effective login/HBA state before a later retry may start.
	// +optional
	SourceFenceRestoredAt *metav1.Time `json:"sourceFenceRestoredAt,omitempty"`

	// FinalParityVerifiedAt records final LSN, sequence, fingerprint and slot
	// proof. These facts are verified again immediately before canonical commit.
	// +optional
	FinalParityVerifiedAt *metav1.Time `json:"finalParityVerifiedAt,omitempty"`

	// +optional
	DeadlineAt *metav1.Time `json:"deadlineAt,omitempty"`

	// TargetAvailableAt records verified target read/write availability after
	// the target fence has been removed.
	// +optional
	TargetAvailableAt *metav1.Time `json:"targetAvailableAt,omitempty"`

	// EndpointPublicationEventRef identifies the deterministic publication Event
	// created after Target Available. Retries adopt that same Event.
	// +optional
	EndpointPublicationEventRef *corev1.ObjectReference `json:"endpointPublicationEventRef,omitempty"`

	// +optional
	TimedOutAt *metav1.Time `json:"timedOutAt,omitempty"`

	// FinalBlueLSN is the source WAL position captured after blue is fenced.
	// Every subscription must apply through this value before endpoint commit.
	// +optional
	FinalBlueLSN *string `json:"finalBlueLSN,omitempty"`

	// SequenceSynchronization records completion and verification of sequence
	// state, which native logical table replication does not carry.
	// +optional
	SequenceSynchronization *BlueGreenSequenceSynchronizationStatus `json:"sequenceSynchronization,omitempty"`

	// +optional
	Failure *string `json:"failure,omitempty"`
}

// BlueGreenControlIdentityStatus identifies an operator-only control identity
// scoped to one blue/green attempt.
type BlueGreenControlIdentityStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	RoleName string `json:"roleName"`

	// SecretRef includes the UID of the owned credential, preventing adoption
	// of a replacement Secret with the same name.
	SecretRef corev1.ObjectReference `json:"secretRef"`

	// PreparedAt records verified least-privilege control access in blue and green.
	// +optional
	PreparedAt *metav1.Time `json:"preparedAt,omitempty"`
}

// BlueGreenRoleLoginStatus is the attempt's frozen login state for one
// PostgresDatabase-managed role.
type BlueGreenRoleLoginStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	RoleName string `json:"roleName"`

	Login bool `json:"login"`
}

// BlueGreenSequenceSynchronizationStatus records durable final-parity evidence
// for the managed sequences omitted by native logical table replication.
type BlueGreenSequenceSynchronizationStatus struct {
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// +optional
	VerifiedAt *metav1.Time `json:"verifiedAt,omitempty"`

	// +optional
	Failure *string `json:"failure,omitempty"`
}

// BlueGreenRecoverabilityStatus records the target-major recovery evidence
// required before a retained source can be cleaned up.
type BlueGreenRecoverabilityStatus struct {
	// +optional
	TargetBackupName *string `json:"targetBackupName,omitempty"`

	// +optional
	BackupVerifiedAt *metav1.Time `json:"backupVerifiedAt,omitempty"`

	// +optional
	WALArchiveBaselineVerifiedAt *metav1.Time `json:"walArchiveBaselineVerifiedAt,omitempty"`
}

// BlueGreenCompletionStatus records write-once post-commit progress.
type BlueGreenCompletionStatus struct {
	// Source archive shutdown and restart.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// Source backup/WAL archiving stopped.
	// +optional
	SourceStoppedAt *metav1.Time `json:"sourceStoppedAt,omitempty"`

	// Replication removed on both sides.
	// +optional
	ReplicationRemovedAt *metav1.Time `json:"replicationRemovedAt,omitempty"`

	// Source attempt passwords disabled.
	// +optional
	SourceCredentialsRetiredAt *metav1.Time `json:"sourceCredentialsRetiredAt,omitempty"`

	// Temporary credential Secrets removed.
	// +optional
	CredentialsRemovedAt *metav1.Time `json:"credentialsRemovedAt,omitempty"`
}

// BlueGreenCleanupState is the independent retained-environment cleanup
// lifecycle.
type BlueGreenCleanupState string

const (
	BlueGreenCleanupStateRetained      BlueGreenCleanupState = "Retained"
	BlueGreenCleanupStateCleaning      BlueGreenCleanupState = "Cleaning"
	BlueGreenCleanupStateCleaned       BlueGreenCleanupState = "Cleaned"
	BlueGreenCleanupStateCleanupFailed BlueGreenCleanupState = "CleanupFailed"
)

// BlueGreenCleanupStatus records the independent retained-environment cleanup
// lifecycle.
type BlueGreenCleanupStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Retained;Cleaning;Cleaned;CleanupFailed
	State BlueGreenCleanupState `json:"state"`

	// EnvironmentRef identifies the exact environment being retired.
	// +optional
	EnvironmentRef *corev1.ObjectReference `json:"environmentRef,omitempty"`

	// RetiredResources preserves parent-owned roots across asynchronous deletion.
	// +listType=atomic
	// +optional
	RetiredResources []corev1.ObjectReference `json:"retiredResources,omitempty"`

	// RetirementGeneration identifies the database-controller retirement barrier
	// for this cleanup attempt.
	// +optional
	RetirementGeneration *int64 `json:"retirementGeneration,omitempty"`

	// RetirementAcknowledgements records one acknowledgement from every
	// PostgresDatabase controller after it has removed its
	// environment-specific resources for this generation.
	// +listType=map
	// +listMapKey=postgresDatabaseName
	// +listMapKey=postgresDatabaseUID
	// +listMapKey=databaseName
	// +optional
	RetirementAcknowledgements []BlueGreenRetirementAcknowledgementStatus `json:"retirementAcknowledgements,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// +optional
	Failure *string `json:"failure,omitempty"`
}

// BlueGreenRetirementAcknowledgementStatus records completion of the
// database-controller half of the environment-retirement barrier.
type BlueGreenRetirementAcknowledgementStatus struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseName string `json:"postgresDatabaseName"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PostgresDatabaseUID string `json:"postgresDatabaseUID"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DatabaseName string `json:"databaseName"`

	// PostgresDatabaseGeneration invalidates proofs after child spec changes.
	// +optional
	// +kubebuilder:validation:Minimum=1
	PostgresDatabaseGeneration int64 `json:"postgresDatabaseGeneration,omitempty"`

	// Resources freezes the provider Database identities for this row.
	// +listType=atomic
	// +optional
	Resources []corev1.ObjectReference `json:"resources,omitempty"`

	// PostgresDatabaseAbsentAt is parent-observed absence of a deleted child.
	// +optional
	PostgresDatabaseAbsentAt *metav1.Time `json:"postgresDatabaseAbsentAt,omitempty"`

	// +optional
	AcknowledgedAt *metav1.Time `json:"acknowledgedAt,omitempty"`
}

// UpgradeBackupNames records the CNPG Backup object names created at each
// gate of a major-version upgrade hop.
type UpgradeBackupNames struct {
	// PreUpgrade is the backup taken before the pg_upgrade run.
	// +optional
	PreUpgrade *string `json:"preUpgrade,omitempty"`
	// PostUpgrade is the backup taken after the upgraded cluster is verified.
	// +optional
	PostUpgrade *string `json:"postUpgrade,omitempty"`
}

func init() {
	SchemeBuilder.Register(&PostgresCluster{}, &PostgresClusterList{})
}
