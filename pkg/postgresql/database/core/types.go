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
package core

import (
	"errors"

	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbmetrics "github.com/splunk/splunk-operator/pkg/postgresql/database/core/custom_metrics"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/core/types/reconciliation"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcileContext bundles infrastructure dependencies injected by the controller.
type ReconcileContext struct {
	Client client.Client
	// APIReader bypasses the controller cache for physical identity and endpoint safety reads.
	APIReader                           client.Reader
	Scheme                              *runtime.Scheme
	Recorder                            record.EventRecorder
	Metrics                             ports.Recorder
	ClusterReader                       dbclusterinfo.ClusterReader
	DatabaseProvisioner                 DatabaseProvisioner
	DatabaseCloser                      DatabaseCloser
	EnvironmentRetirer                  EnvironmentRetirer
	NewCustomMetricsAcknowledgementRepo func(*platformv1alpha1.CustomMetricsStatus) dbmetrics.AcknowledgementRepository
}

type reconcileDBPhases string
type conditionTypes string
type conditionReasons string
type reconcileConflictCategory string

const (
	retryDelay                = reconciliationtypes.ReadinessRetryDelay
	clusterNotFoundRetryDelay = reconciliationtypes.ClusterNotFoundRetryDelay
	roleCleanupTimeout        = time.Minute * 30

	rolesExist  = true
	rolesAbsent = false

	deletionPolicyRetain string = "Retain"

	postgresDatabaseFinalizerName string = "postgresdatabases.platform.splunk.com/finalizer"
	annotationRetainedFrom        string = "platform.splunk.com/retained-from"
	annotationCredentialOwner     string = "platform.splunk.com/credential-owner"

	secretRoleAdmin   string = "admin"
	secretRoleRW      string = "rw"
	secretKeyPassword string = "password"
	secretKeyUsername string = "username"

	labelManagedBy  string = "app.kubernetes.io/managed-by"
	labelCNPGReload string = "cnpg.io/reload"

	// Password generation — no symbols for PostgreSQL connection string compatibility.
	passwordLength  = 32
	passwordDigits  = 8
	passwordSymbols = 0

	// Privileges failure handling.
	reconcileFailurePrivileges = "Privileges"

	// Privilege reconciliation log values.
	privilegeLogOutcomeSuccess string = "success"
	privilegeLogOutcomeFailure string = "failure"
	privilegeLogStageConnect   string = "connect"
	privilegeLogStageGrant     string = "grant"
	privilegeLogTerminal       string = "terminal"
	privilegeLogRetryable      string = "retryable"

	// DB reconcile phases
	readyDBPhase        reconcileDBPhases = "Ready"
	pendingDBPhase      reconcileDBPhases = "Pending"
	provisioningDBPhase reconcileDBPhases = reconcileDBPhases(reconciliationtypes.PhaseProvisioning)
	failedDBPhase       reconcileDBPhases = reconcileDBPhases(reconciliationtypes.PhaseFailed)
	deletingDBPhase     reconcileDBPhases = "Deleting"

	// condition types
	clusterReady       conditionTypes = "ClusterReady"
	rolesReady         conditionTypes = conditionTypes(reconciliationtypes.ConditionRolesReady)
	databasesReady     conditionTypes = "DatabasesReady"
	secretsReady       conditionTypes = "SecretsReady"
	configMapsReady    conditionTypes = "ConfigMapsReady"
	privilegesReady    conditionTypes = "PrivilegesReady"
	customMetricsReady conditionTypes = "CustomMetricsReady"
	readyCondition     conditionTypes = "Ready"

	// condition reasons
	reasonDatabaseReady                   conditionReasons = "AllChecksPassed"
	reasonClusterNotFound                 conditionReasons = "ClusterNotFound"
	reasonClusterProvisioning             conditionReasons = "ClusterProvisioning"
	reasonClusterRecovery                 conditionReasons = "ClusterRecovery"
	reasonClusterInfoFetchFailed          conditionReasons = "ClusterInfoFetchNotPossible"
	reasonClusterAvailable                conditionReasons = "ClusterAvailable"
	reasonDatabasesAvailable              conditionReasons = "DatabasesAvailable"
	reasonSecretsCreated                  conditionReasons = "SecretsCreated"
	reasonSecretsCreationFailed           conditionReasons = "SecretsCreationFailed"
	reasonManagedSecretMissing            conditionReasons = "ManagedSecretMissing"
	reasonManagedSecretOwnershipConflict  conditionReasons = "ManagedSecretOwnershipConflict"
	reasonExternalSecretMissing           conditionReasons = "ExternalSecretMissing"
	reasonExternalSecretInvalid           conditionReasons = "ExternalSecretInvalid"
	reasonExternalSecretMissingData       conditionReasons = "ExternalSecretMissingData"
	reasonExternalSecretMissingKeys       conditionReasons = "ExternalSecretMissingKeys"
	reasonExternalSecretMissingLabel      conditionReasons = "ExternalSecretMissingReloadLabel"
	reasonWaitingForCNPG                  conditionReasons = conditionReasons(reconciliationtypes.ReasonWaitingForCNPG)
	reasonRolesAvailable                  conditionReasons = conditionReasons(reconciliationtypes.ReasonRolesAvailable)
	reasonRoleConflict                    conditionReasons = conditionReasons(reconciliationtypes.ReasonRoleConflict)
	reasonRoleReconcileFailed             conditionReasons = conditionReasons(reconciliationtypes.ReasonRoleReconcileFailed)
	reasonRoleCleanupWaiting              conditionReasons = "RoleCleanupWaitingForCluster"
	reasonRoleCleanupBlocked              conditionReasons = "RoleCleanupBlocked"
	reasonConfigMapsCreationFailed        conditionReasons = "ConfigMapsCreationFailed"
	reasonConfigMapsCreated               conditionReasons = "ConfigMapsCreated"
	reasonDatabaseReconcileFailed         conditionReasons = "DatabaseReconcileFailed"
	reasonPrivilegesGranted               conditionReasons = "PrivilegesGranted"
	reasonPrivilegesGrantFailed           conditionReasons = "PrivilegesGrantFailed"
	reasonPrivilegesTerminalFailure       conditionReasons = "PrivilegesTerminalFailure"
	reasonPrivilegesTerminalFailureScoped conditionReasons = "PrivilegesTerminalFailureScoped"
	reasonCustomMetricsPending            conditionReasons = "CustomMetricsPending"
	reasonCustomMetricsFailed             conditionReasons = "CustomMetricsFailed"
	cnpgReasonRecovery                    conditionReasons = "CNPGClusterRecovery"

	// Per-database DatabaseInfo.Message strings.
	reasonCNPGDatabaseNotFound = "CNPG Database not found"
	reasonCNPGDatabaseApplying = "Waiting for CNPG to apply the database"

	// Role-gate condition/event message formats (postgresDB name, gate detail).
	msgFmtRoleConflict        = "Role conflict in PostgresDatabase %s: %s"
	msgFmtRoleReconcileFailed = "Role reconciliation failed for PostgresDatabase %s: %s"

	// Database-readiness condition/event message format (database count).
	msgFmtDatabasesReady = "All %d databases ready"

	conflictDeletion               reconcileConflictCategory = "deletion"
	conflictFinalizer              reconcileConflictCategory = "finalizer"
	conflictInitialPhase           reconcileConflictCategory = "initial_phase"
	conflictClusterStatus          reconcileConflictCategory = "cluster_status"
	conflictRoleConflictStatus     reconcileConflictCategory = "role_conflict_status"
	conflictSecretsReconcile       reconcileConflictCategory = "secrets_reconcile"
	conflictSecretsStatus          reconcileConflictCategory = "secrets_status"
	conflictConfigMapsReconcile    reconcileConflictCategory = "configmaps_reconcile"
	conflictConfigMapsStatus       reconcileConflictCategory = "configmaps_status"
	conflictRolesStatus            reconcileConflictCategory = "roles_status"
	conflictCNPGDatabasesReconcile reconcileConflictCategory = "cnpg_databases_reconcile"
	conflictDatabasesStatus        reconcileConflictCategory = "databases_status"
	conflictPrivilegesStatus       reconcileConflictCategory = "privileges_status"
	conflictCustomMetricsStatus    reconcileConflictCategory = "custom_metrics_status"
	conflictFinalStatus            reconcileConflictCategory = "final_status"
)

type clusterEndpoints = pgconninfo.Endpoints

// deletionPlan separates databases by their DeletionPolicy for the cleanup workflow.
type deletionPlan struct {
	retained []platformv1alpha1.DatabaseDefinition
	deleted  []platformv1alpha1.DatabaseDefinition
}

// ErrTerminal marks user-actionable errors where retrying the same spec is not expected to succeed.
var ErrTerminal = ports.ErrDBRepoTerminal

var errRoleCleanupPending = errors.New("waiting for managed role cleanup")
