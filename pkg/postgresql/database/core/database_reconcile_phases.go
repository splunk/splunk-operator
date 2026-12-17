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
	"context"
	stderrors "errors"
	"fmt"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/logging"
	dbclusterreadiness "github.com/splunk/splunk-operator/pkg/postgresql/database/core/components/clusterreadiness"
	dbmetrics "github.com/splunk/splunk-operator/pkg/postgresql/database/core/custom_metrics"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/core/types/reconciliation"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	sharedreconcile "github.com/splunk/splunk-operator/pkg/postgresql/shared/reconcile"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// databaseReconciliation holds the observation shared by the ordered phases
// of a single reconcile. Each phase returns stop=true when it has handled the
// resource, including waits and terminal conditions.
type databaseReconciliation struct {
	rc                                    *ReconcileContext
	db                                    *platformv1alpha1.PostgresDatabase
	newDBRepo                             ports.NewDBRepoFunc
	wasReady                              bool
	retryAfterStaleReconcileFailure       bool
	previouslyProvisionedDatabases        map[string]struct{}
	clusterFacts                          dbclusterinfo.ResolvedClusterFacts
	providerClusterName                   string
	providerUID                           types.UID
	databaseEnvironmentName               string
	cnpgCluster                           *cnpgv1.Cluster
	endpoints                             clusterEndpoints
	provisioningResult                    databaseProvisioningResult
	awaitingPrivilegeBootstrap            bool
	finalizeClosedDatabaseAfterPrivileges bool
	privilegesMsg                         string
	databasesToGrant                      []platformv1alpha1.DatabaseDefinition
	lastTransitionTime                    time.Time
	completedReadinessCycle               bool
	statusBeforeReady                     *platformv1alpha1.PostgresDatabaseStatus
	databaseSnapshot                      databaseSnapshot
	bootstrapInvalidations                map[dbtypes.DatabaseInstance]struct{}
}

func (r *databaseReconciliation) updateStatus(ctx context.Context, conditionType conditionTypes, conditionStatus metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases, rowReasons ...map[string]string) error {
	readiness := r.withBootstrapInvalidations(databaseReadinessForStatus(r.db, conditionType, conditionStatus, reason, rowReasons...))
	return persistStatusWithDatabaseReadiness(ctx, r.rc.Client, r.rc.Metrics, r.db, r.wasReady, conditionType, conditionStatus, reason, message, phase, readiness)
}

func (r *databaseReconciliation) updateDatabaseStatus(ctx context.Context, reason conditionReasons, message string, phase reconcileDBPhases, observed databaseProvisioningResult) error {
	readiness := r.withBootstrapInvalidations(databaseReadiness{failures: observed.reasons, verified: observed.ready, invalidateBootstrap: observed.bootstrapInvalidations})
	return persistStatusWithDatabaseReadiness(ctx, r.rc.Client, r.rc.Metrics, r.db, r.wasReady, databasesReady, metav1.ConditionFalse, reason, message, phase, readiness)
}

func (r *databaseReconciliation) initialize(ctx context.Context) (ctrl.Result, error, bool) {
	postgresDB := r.db
	c := r.rc.Client
	logger := logging.FromContext(ctx)
	// Finalizer: cleanup on deletion, register on creation.
	if postgresDB.GetDeletionTimestamp() != nil {
		return r.deleteDatabase(ctx)
	}

	finalizerAdded := false
	// Add finalizer if not present.
	if !controllerutil.ContainsFinalizer(postgresDB, postgresDatabaseFinalizerName) {
		controllerutil.AddFinalizer(postgresDB, postgresDatabaseFinalizerName)
		if err := c.Update(ctx, postgresDB); err != nil {
			if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictFinalizer, "adding finalizer"); ok {
				return result, conflictErr, true
			}
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer: %w", err), true
		}
		logger.InfoContext(ctx, "finalizer added successfully")
		finalizerAdded = true
	}

	// A status-only update does not re-enqueue this resource, so initialize the
	// observable phase and explicitly schedule the normal reconciliation path.
	initialized, err := initializePendingPhase(ctx, c, postgresDB)
	if err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictInitialPhase, "initializing Pending phase"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, fmt.Errorf("failed to initialize PostgresDatabase phase: %w", err), true
	}
	if initialized {
		logger.InfoContext(ctx, "initialized PostgresDatabase phase", "phase", pendingDBPhase)
		return ctrl.Result{Requeue: true}, nil, true
	}
	if finalizerAdded {
		return ctrl.Result{}, nil, true
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) reconcileEndpoints(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	// Endpoint intents must run even while the parent is Configuring or this
	// database has an unrelated terminal reconcile failure. In particular, the
	// ordinary Ready gate and ConfigMap writer must never publish green merely
	// because provisionerRef has switched.
	if handled, result, err := reconcileEndpointProtocol(ctx, rc, postgresDB); handled {
		return result, err, true
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) publishMetricsParticipation(ctx context.Context) (ctrl.Result, error, bool) {
	postgresDB := r.db
	c := r.rc.Client
	_, err := persistCustomMetricsPublication(ctx, c, postgresDB)
	if err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictCustomMetricsStatus, "publishing custom metrics participation"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, fmt.Errorf("publishing custom metrics participation: %w", err), true
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) recoverTerminalFailure(ctx context.Context) (ctrl.Result, error, bool) {
	postgresDB := r.db
	currentReconcileFailure := hasCurrentReconcileFailure(postgresDB)

	// A terminal failure only blocks the generation that observed it. A stale
	// marker is kept until recovery succeeds because earlier status updates
	// persist the whole status object and may return before the failed phase.
	retryAfterStaleReconcileFailure := postgresDB.Status.ReconcileFailureType != "" && !currentReconcileFailure
	if currentReconcileFailure {
		// Refresh dependency conditions without invalidating the terminal identity
		// or retrying privileges. Ready reports that failure once the cluster recovers.
		result, err, _ := r.observeProvider(ctx)
		// Closing a requested database is independent of publishing the
		// readiness observation, including when that status write conflicts.
		closedResult, closedErr, _ := r.restoreClosedDatabaseState(ctx)
		return mergeDatabaseResults(result, closedResult), stderrors.Join(err, closedErr), true
	}
	previouslyProvisionedDatabases := existingDatabaseStatus(postgresDB)
	if retryAfterStaleReconcileFailure {
		// During stale terminal recovery the phase is still Failed, but status.databases
		// records previously provisioned databases whose credentials must not be regenerated.
		previouslyProvisionedDatabases = make(map[string]struct{}, len(postgresDB.Status.Databases))
		for _, database := range postgresDB.Status.Databases {
			previouslyProvisionedDatabases[database.Name] = struct{}{}
		}
	}

	r.retryAfterStaleReconcileFailure = retryAfterStaleReconcileFailure
	r.previouslyProvisionedDatabases = previouslyProvisionedDatabases
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) observeProvider(ctx context.Context) (ctrl.Result, error, bool) {
	decision := observeClusterReadiness(ctx, r.rc, r.db, r.wasReady)
	var servingReadiness databaseReadiness
	var servingErr error
	var publicationErr error
	if decision.Outcome.Mode() == reconciliationtypes.ModeConverged || decision.Facts.Cluster != nil && hasCurrentReconcileFailure(r.db) && requiresClosedDatabaseFinalization(r.db.Spec.Databases) {
		if bootstrapInvalid, err := r.readProvider(ctx, decision.Facts); err != nil {
			return r.providerObservationFailed(ctx, err, bootstrapInvalid)
		} else if hasCurrentReconcileFailure(r.db) && decision.Outcome.Mode() == reconciliationtypes.ModeConverged {
			servingReadiness, servingErr = r.observeTerminalServingDependencies(ctx)
		}
	}
	_, result, err, stop := publishClusterReadiness(ctx, r.rc, r.db, decision,
		func(conditionType conditionTypes, status metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases) error {
			if len(servingReadiness.failures) > 0 || len(servingReadiness.verified) > 0 || len(servingReadiness.invalidateBootstrap) > 0 {
				readiness := r.withBootstrapInvalidations(servingReadiness)
				publicationErr = persistStatusWithDatabaseReadiness(ctx, r.rc.Client, r.rc.Metrics, r.db, r.wasReady, conditionType, status, reason, message, phase, readiness)
			} else {
				publicationErr = r.updateStatus(ctx, conditionType, status, reason, message, phase)
			}
			return publicationErr
		})
	if servingErr != nil && err == nil {
		err = publicationErr
	}
	if err == nil && servingErr == nil && len(servingReadiness.failures) > 0 && result.RequeueAfter == 0 {
		result.RequeueAfter = retryDelay
	}
	return result, stderrors.Join(err, servingErr), stop || servingErr != nil
}

func (r *databaseReconciliation) readProvider(ctx context.Context, facts dbclusterinfo.ResolvedClusterFacts) (bootstrapInvalid bool, err error) {
	if facts.Cluster == nil {
		return false, fmt.Errorf("cluster readiness gate converged without cluster identity facts")
	}
	environment := facts.Cluster.Authoritative
	identity := environment.Identity
	provider := &cnpgv1.Cluster{}
	reader := r.rc.APIReader
	if reader == nil {
		reader = r.rc.Client
	}
	if err := reader.Get(ctx, types.NamespacedName{Name: identity.Name, Namespace: identity.Namespace}, provider); err != nil {
		return apierrors.IsNotFound(err), fmt.Errorf("failed to fetch CNPG Cluster %s: %w", identity.Name, err)
	}
	if identity.UID != "" && provider.UID != identity.UID {
		return true, fmt.Errorf("CNPG Cluster %s/%s UID %q does not match resolved provider identity UID %q", identity.Namespace, identity.Name, provider.UID, identity.UID)
	}
	if provider.DeletionTimestamp != nil {
		return true, fmt.Errorf("CNPG Cluster %s/%s is being deleted", identity.Namespace, identity.Name)
	}
	r.clusterFacts = facts
	r.providerClusterName = identity.Name
	r.databaseEnvironmentName = cnpgDatabaseEnvironmentName(environment)
	r.cnpgCluster = provider
	r.providerUID = provider.UID
	return false, nil
}

func (r *databaseReconciliation) providerObservationFailed(ctx context.Context, cause error, destroyed bool) (ctrl.Result, error, bool) {
	decision := dbclusterreadiness.Result{Outcome: reconciliationtypes.RetryableRequeue(string(clusterReady), string(reasonClusterInfoFetchFailed), cause.Error(), string(pendingDBPhase), cause)}
	readiness := r.withBootstrapInvalidations(databaseReadinessForProviderFailure(r.db, "", destroyed))
	_, result, err, stop := publishClusterReadiness(ctx, r.rc, r.db, decision,
		func(condition conditionTypes, status metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases) error {
			return persistStatusWithDatabaseReadiness(ctx, r.rc.Client, r.rc.Metrics, r.db, r.wasReady, condition, status, reason, message, phase, readiness)
		})
	return result, err, stop
}

func (r *databaseReconciliation) reconcileCredentials(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	c := r.rc.Client
	databaseEnvironmentName := r.databaseEnvironmentName
	previouslyProvisionedDatabases := r.previouslyProvisionedDatabases
	// Phase: CredentialProvisioning — secrets must exist before roles are patched.
	// CNPG rejects a PasswordSecretRef pointing at a missing secret.
	if err := reconcileRoleSecrets(ctx, c, rc.Scheme, postgresDB, previouslyProvisionedDatabases); err != nil {
		return r.handleCredentialError(ctx, err)
	}
	rc.emitOnConditionTransition(postgresDB, postgresDB.Status.Conditions, secretsReady, EventSecretsReady, fmt.Sprintf("All secrets provisioned for %d databases", len(postgresDB.Spec.Databases)))
	if err := r.updateStatus(ctx, secretsReady, metav1.ConditionTrue, reasonSecretsCreated,
		fmt.Sprintf("All secrets provisioned for %d databases", len(postgresDB.Spec.Databases)), provisioningDBPhase); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictSecretsStatus, "persisting secrets ready status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}
	// Publish credential-ready roles for cluster-side role reconciliation.
	if err := persistDatabaseInfos(ctx, c, rc.Metrics, postgresDB, rolesExist, databaseEnvironmentName); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictSecretsStatus, "publishing credential-ready role status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) reconcileConnectionMetadata(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	c := r.rc.Client
	clusterFacts := r.clusterFacts
	cnpgCluster := r.cnpgCluster
	// Phase: ConnectionMetadata — ConfigMaps carry connection info consumers need as soon
	// as databases are ready, so they are created alongside secrets.
	endpoints, err := resolveClusterEndpoints(clusterFacts.ConnectionPoolerStatus, cnpgCluster, postgresDB.Namespace)
	if err != nil {
		return r.handleEndpointResolutionFailure(ctx, err)
	}
	if err := reconcileRoleConfigMaps(ctx, c, rc.Scheme, postgresDB, endpoints); err != nil {
		return r.handleConfigMapFailure(ctx, err)
	}
	rc.emitOnConditionTransition(postgresDB, postgresDB.Status.Conditions, configMapsReady, EventConfigMapsReady, fmt.Sprintf("All ConfigMaps provisioned for %d databases", len(postgresDB.Spec.Databases)))
	if err := r.updateStatus(ctx, configMapsReady, metav1.ConditionTrue, reasonConfigMapsCreated,
		fmt.Sprintf("All ConfigMaps provisioned for %d databases", len(postgresDB.Spec.Databases)), provisioningDBPhase); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictConfigMapsStatus, "persisting configmaps ready status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}

	r.endpoints = endpoints
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) observeRoles(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	clusterFacts := r.clusterFacts
	switch gate := evaluateRoleGate(postgresDB, clusterFacts.ManagedRolesStatus); gate.State {
	case roleGateConflict:
		return r.waitForRoleConflict(ctx, gate)
	case roleGateFailed:
		return r.waitForRoleFailed(ctx, gate)
	case roleGatePending:
		return r.waitForRolePending(ctx, gate)
	}
	rc.emitOnConditionTransition(postgresDB, postgresDB.Status.Conditions, rolesReady, EventRolesReady, fmt.Sprintf("Roles reconciled: %d active", len(getDesiredRoles(postgresDB))))
	if err := r.updateStatus(ctx, rolesReady, metav1.ConditionTrue, reasonRolesAvailable,
		fmt.Sprintf("Roles reconciled: %d active", len(getDesiredRoles(postgresDB))), provisioningDBPhase); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictRolesStatus, "persisting roles ready status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) reconcileDatabases(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	providerClusterName := r.providerClusterName
	databaseEnvironmentName := r.databaseEnvironmentName
	// Phase: DatabaseProvisioning
	eligible, blocked, prepareErr := r.prepareDatabaseWrites(ctx, postgresDB, providerClusterName, databaseEnvironmentName, normalDatabaseMode)
	provisioningResult, err := reconcileObservedDatabaseProvisioning(ctx, rc.DatabaseProvisioner, postgresDB, providerClusterName, databaseEnvironmentName, r.databaseSnapshot.observation, eligible)
	for _, plan := range r.databaseSnapshot.plans {
		facts, decision := plan.facts, plan.decision
		if facts.roleFailure != "" || facts.credentialFailure != "" || facts.bundleFailure != "" {
			if provisioningResult.reasons == nil {
				provisioningResult.reasons = make(map[string]string)
			}
			provisioningResult.reasons[facts.definition.Name] = decision.reason
			delete(provisioningResult.ready, facts.definition.Name)
			provisioningResult.notReady = append(provisioningResult.notReady, facts.definition.Name)
		}
		err = stderrors.Join(err, facts.err)
	}
	if provisioningResult.reasons == nil {
		provisioningResult.reasons = make(map[string]string)
	}
	for name, reason := range blocked {
		provisioningResult.reasons[name] = reason
		provisioningResult.notReady = append(provisioningResult.notReady, name)
	}
	err = stderrors.Join(prepareErr, err)
	privilegeDatabases := privilegeReconciliationDatabases(postgresDB, provisioningResult.bootstrap, r.retryAfterStaleReconcileFailure)
	provisioningResult.reasons = databaseReadinessReasons(provisioningResult, privilegeDatabases)
	if err != nil {
		return r.handleDatabaseProvisioningError(ctx, provisioningResult, err)
	}
	if len(provisioningResult.adopted) > 0 {
		rc.emitNormal(postgresDB, EventResourcesAdopted, fmt.Sprintf("Adopted retained databases: %v", provisioningResult.adopted))
	}

	if len(provisioningResult.notReady) > 0 {
		return r.waitForDatabases(ctx, provisioningResult)
	}
	awaitingPrivilegeBootstrap := len(provisioningResult.bootstrap) > 0
	finalizeClosedDatabaseAfterPrivileges := requiresClosedDatabaseFinalization(provisioningResult.bootstrap)
	if result, err, stop := r.observeDatabaseBootstrap(ctx, provisioningResult, awaitingPrivilegeBootstrap, finalizeClosedDatabaseAfterPrivileges); stop {
		return result, err, true
	}

	r.provisioningResult = provisioningResult
	r.awaitingPrivilegeBootstrap = awaitingPrivilegeBootstrap
	r.finalizeClosedDatabaseAfterPrivileges = finalizeClosedDatabaseAfterPrivileges
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) reconcilePrivileges(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	newDBRepo := r.newDBRepo
	c := r.rc.Client
	endpoints := r.endpoints
	clusterFacts := r.clusterFacts
	retryAfterStaleReconcileFailure := r.retryAfterStaleReconcileFailure
	provisioningResult := r.provisioningResult
	// Phase: RWRolePrivileges
	// Skipped when no new databases are detected — ALTER DEFAULT PRIVILEGES covers tables
	// added by migrations on existing databases. Bootstrap grants target only new databases;
	// stale terminal recovery retains the previous all-database retry when no database is new.
	databaseCount := len(postgresDB.Spec.Databases)
	privilegesMsg := fmt.Sprintf("RW role privileges already current for all %d databases", databaseCount)
	databasesToGrant := privilegeReconciliationDatabases(postgresDB, provisioningResult.bootstrap, retryAfterStaleReconcileFailure)
	if len(databasesToGrant) > 0 || retryAfterStaleReconcileFailure {
		// Use the readiness snapshot of the cluster-owned SecretKeySelector (name + key).
		// The cluster created this reference when it provisioned the secret, which avoids
		// depending on CNPG's spec field and makes the key explicit.
		if clusterFacts.SuperUserSecretRef == nil {
			return ctrl.Result{}, fmt.Errorf("postgresCluster %s has no superuser secret ref in status", clusterFacts.Name), true
		}
		superSecretRef := clusterFacts.SuperUserSecretRef
		superSecret := &corev1.Secret{}
		if err := c.Get(ctx, types.NamespacedName{
			Name:      superSecretRef.Name,
			Namespace: postgresDB.Namespace,
		}, superSecret); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to fetch superuser secret %s: %w", superSecretRef.Name, err), true
		}
		pw, ok := superSecret.Data[superSecretRef.Key]
		if !ok {
			return ctrl.Result{}, fmt.Errorf("superuser secret %s missing %q key", superSecretRef.Name, superSecretRef.Key), true
		}

		privilegeTargets := privilegeTargetsForDatabases(databasesToGrant)

		if err := reconcileRWRolePrivileges(ctx, endpoints.RWHost, string(pw), privilegeTargets, newDBRepo); err != nil {
			return r.handlePrivilegesError(ctx, err, databasesToGrant)
		}
		if retryAfterStaleReconcileFailure {
			postgresDB.Status.ReconcileFailureType = ""
		}
		privilegesMsg = fmt.Sprintf("RW role privileges granted, count: %d", len(privilegeTargets))
		rc.emitOnConditionTransition(postgresDB, postgresDB.Status.Conditions, privilegesReady, EventPrivilegesReady, privilegesMsg)
	}
	r.privilegesMsg = privilegesMsg
	r.databasesToGrant = databasesToGrant
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) completeBootstrap(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	c := r.rc.Client
	awaitingPrivilegeBootstrap := r.awaitingPrivilegeBootstrap
	databasesToGrant := r.databasesToGrant
	databaseEnvironmentName := r.databaseEnvironmentName
	privilegesMsg := r.privilegesMsg
	finalizeClosedDatabaseAfterPrivileges := r.finalizeClosedDatabaseAfterPrivileges
	provisioningResult := r.provisioningResult
	// The remaining successful phases prepare one final status publication.
	r.statusBeforeReady = postgresDB.Status.DeepCopy()
	applyStatus(postgresDB, privilegesReady, metav1.ConditionTrue, reasonPrivilegesGranted, privilegesMsg, readyDBPhase)
	if finalizeClosedDatabaseAfterPrivileges {
		if err := persistDatabaseBootstrapCompletion(
			ctx, c, postgresDB, databasesToGrant, provisioningResult.databaseUIDs, databaseEnvironmentName,
		); err != nil {
			if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictPrivilegesStatus, "persisting database privilege bootstrap completion"); ok {
				return result, conflictErr, true
			}
			return ctrl.Result{}, fmt.Errorf("persisting database privilege bootstrap completion: %w", err), true
		}
		return ctrl.Result{RequeueAfter: retryDelay}, nil, true
	}
	recordDatabaseBootstrapCompletion(postgresDB, databasesToGrant, provisioningResult.databaseUIDs, databaseEnvironmentName)
	if awaitingPrivilegeBootstrap {
		message := fmt.Sprintf(msgFmtDatabasesReady, len(postgresDB.Spec.Databases))
		rc.emitOnConditionTransition(postgresDB, postgresDB.Status.Conditions, databasesReady, EventDatabasesReady, message)
		applyStatus(postgresDB, databasesReady, metav1.ConditionTrue, reasonDatabasesAvailable, message, provisioningDBPhase)
	}
	lastTransitionTime, completedReadinessCycle := completeReadinessCycle(postgresDB)

	r.lastTransitionTime = lastTransitionTime
	r.completedReadinessCycle = completedReadinessCycle
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) observeMetrics(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	databaseEnvironmentName := r.databaseEnvironmentName
	clusterFacts := r.clusterFacts
	metricsOutcome, err := reconcileCustomMetricsGate(ctx, rc, postgresDB, clusterFacts.CustomMetricsStatus)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling custom-metrics acknowledgement: %w", err), true
	}
	switch metricsOutcome.State {
	case dbmetrics.GateFailed:
		rc.emitWarnOnceBeforeWait(postgresDB, postgresDB.Status.Conditions, customMetricsReady, EventCustomMetricsFailed, metricsOutcome.Message)
		if err := persistCustomMetricsStatus(ctx, rc, postgresDB, metricsOutcome, metav1.ConditionFalse, failedDBPhase, databaseEnvironmentName); err != nil {
			if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictCustomMetricsStatus, "persisting custom metrics failure"); ok {
				return result, conflictErr, true
			}
			return ctrl.Result{}, err, true
		}
		return ctrl.Result{RequeueAfter: retryDelay}, nil, true
	case dbmetrics.GatePending:
		if err := persistCustomMetricsStatus(ctx, rc, postgresDB, metricsOutcome, metav1.ConditionUnknown, provisioningDBPhase, databaseEnvironmentName); err != nil {
			if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictCustomMetricsStatus, "persisting custom metrics pending status"); ok {
				return result, conflictErr, true
			}
			return ctrl.Result{}, err, true
		}
		return ctrl.Result{RequeueAfter: retryDelay}, nil, true
	default:
		rc.emitOnConditionTransition(postgresDB, postgresDB.Status.Conditions, customMetricsReady, EventCustomMetricsReady, metricsOutcome.Message)
		applyCustomMetricsStatus(rc, postgresDB, metricsOutcome, metav1.ConditionTrue, readyDBPhase, databaseEnvironmentName)
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) persistReady(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	c := r.rc.Client
	logger := logging.FromContext(ctx)
	wasReady := r.wasReady
	completedReadinessCycle := r.completedReadinessCycle
	databaseEnvironmentName := r.databaseEnvironmentName
	lastTransitionTime := r.lastTransitionTime
	if !wasReady {
		rc.emitNormal(postgresDB, EventPostgresDatabaseReady, fmt.Sprintf("PostgresDatabase %s is ready", postgresDB.Name))
	}
	projectDatabaseRows(postgresDB, databaseRowProjection{environment: databaseEnvironmentName, finalReady: true})
	postgresDB.Status.ObservedGeneration = &postgresDB.Generation

	if r.statusBeforeReady == nil || !equality.Semantic.DeepEqual(*r.statusBeforeReady, postgresDB.Status) {
		if err := c.Status().Update(ctx, postgresDB); err != nil {
			if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictFinalStatus, "persisting final status"); ok {
				return result, conflictErr, true
			}
			return ctrl.Result{}, fmt.Errorf("failed to persist final status: %w", err), true
		}
	}
	if completedReadinessCycle && rc.Metrics != nil {
		rc.Metrics.ObserveProvisioningDuration(
			ports.ControllerDatabase,
			time.Since(lastTransitionTime).Seconds(),
		)
	}

	logger.DebugContext(ctx, "PostgresDatabase reconciliation completed")
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) deleteDatabase(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	if err := handleDeletion(ctx, rc, postgresDB); err != nil {
		if stderrors.Is(err, errRoleCleanupPending) {
			return ctrl.Result{RequeueAfter: retryDelay}, nil, true
		}
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictDeletion, "handling deletion"); ok {
			return result, conflictErr, true
		}
		rc.emitWarning(postgresDB, EventCleanupFailed, fmt.Sprintf("cleanup failed for PostgresDatabase %s — check operator logs", postgresDB.Name))
		return ctrl.Result{}, fmt.Errorf("failed to clean up PostgresDatabase: %w", err), true
	}
	return ctrl.Result{}, nil, true
}

func (r *databaseReconciliation) restoreClosedDatabaseState(ctx context.Context) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	if !requiresClosedDatabaseFinalization(postgresDB.Spec.Databases) {
		return ctrl.Result{}, nil, true
	}
	parent := observeClusterReadiness(ctx, rc, postgresDB, r.wasReady)
	publishParent := func() (ctrl.Result, error) {
		_, result, err, _ := publishClusterReadiness(ctx, rc, postgresDB, parent,
			func(condition conditionTypes, status metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases) error {
				return r.updateStatus(ctx, condition, status, reason, message, phase)
			})
		return result, err
	}
	if parent.Facts.Cluster == nil {
		result, err := publishParent()
		return result, err, true
	}
	if destroyed, err := r.readProvider(ctx, parent.Facts); err != nil {
		return r.providerObservationFailed(ctx, err, destroyed)
	}
	var parentResult ctrl.Result
	var parentErr error
	if parent.Outcome.Mode() != reconciliationtypes.ModeConverged {
		parentResult, parentErr = publishParent()
	}
	authoritative := parent.Facts.Cluster.Authoritative
	result, err := r.reconcileTerminalClosedState(ctx, authoritative.Identity.Name, cnpgDatabaseEnvironmentName(authoritative))
	return mergeDatabaseResults(parentResult, result), stderrors.Join(parentErr, err), true
}

func mergeDatabaseResults(first, second ctrl.Result) ctrl.Result {
	first.Requeue = first.Requeue || second.Requeue
	if second.RequeueAfter > 0 && (first.RequeueAfter == 0 || second.RequeueAfter < first.RequeueAfter) {
		first.RequeueAfter = second.RequeueAfter
	}
	return first
}

func (r *databaseReconciliation) handleCredentialError(ctx context.Context, err error) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictSecretsReconcile, "reconciling user secrets"); ok {
		return result, conflictErr, true
	}

	// Both "missing" and "invalid/drift" share one typed carrier now; branch
	// on the embedded reason. chooseSecretError prefers a missing-reason leaf
	// across the joined admin/RW errors so a missing secret (hard failure)
	// still wins over a merely invalid one, regardless of ordering.
	if secretErr := chooseSecretError(err); secretErr != nil {
		return r.handleTypedCredentialError(ctx, secretErr, err)
	}

	rc.emitWarning(postgresDB, EventRoleSecretsFailed, fmt.Sprintf("failed to reconcile user secrets for PostgresDatabase %s — check operator logs", postgresDB.Name))
	if statusErr := r.updateStatus(ctx, secretsReady, metav1.ConditionFalse, reasonSecretsCreationFailed,
		fmt.Sprintf("Failed to reconcile user secrets: %v", err), provisioningDBPhase); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictSecretsStatus, "persisting secret failure status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist secrets status", "error", statusErr)
	}
	return ctrl.Result{}, err, true
}

func (r *databaseReconciliation) handleTypedCredentialError(ctx context.Context, secretErr *secretReconcileError, err error) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	if secretErr.reason == reasonExternalSecretMissing {
		return r.handleMissingExternalSecret(ctx, err)
	}

	// Use err.Error() (not secretErr.message) so a combined admin+RW
	// failure surfaces both causes rather than just the first match.
	if isManagedSecretDriftReason(secretErr.reason) {
		rc.emitWarnOnConditionReasonTransition(
			postgresDB,
			postgresDB.Status.Conditions,
			secretsReady,
			secretErr.reason,
			EventRolesSecretsDriftDetected,
			err.Error(),
		)
	} else {
		rc.emitWarning(postgresDB, EventRolesSecretsDriftDetected, err.Error())
	}
	if statusErr := r.updateStatus(ctx, secretsReady, metav1.ConditionFalse, secretErr.reason,
		err.Error(), provisioningDBPhase); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictSecretsStatus, "persisting secret drift status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist secret drift status", "error", statusErr)
	}
	return ctrl.Result{RequeueAfter: retryDelay}, nil, true
}

func (r *databaseReconciliation) handleMissingExternalSecret(ctx context.Context, err error) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	rc.emitWarning(postgresDB, EventRoleSecretsFailed, fmt.Sprintf("external secret(s) are missing for PostgresDatabase %s — check operator logs", postgresDB.Name))
	if statusErr := r.updateStatus(ctx, secretsReady, metav1.ConditionFalse, reasonExternalSecretMissing,
		fmt.Sprintf("external secret(s) are missing: %v", err), failedDBPhase); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictSecretsStatus, "persisting secret failure status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist secrets status", "error", statusErr)
		return ctrl.Result{}, statusErr, true
	}
	// missing external secret == terminal
	// recovery is driven by the external-Secret watch predicate.
	return ctrl.Result{}, reconcile.TerminalError(err), true
}

func (r *databaseReconciliation) handleEndpointResolutionFailure(ctx context.Context, err error) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictConfigMapsReconcile, "resolving configmap endpoints"); ok {
		return result, conflictErr, true
	}
	rc.emitWarning(postgresDB, EventAccessConfigFailed, fmt.Sprintf("failed to resolve ConfigMap endpoints for PostgresDatabase %s — check operator logs", postgresDB.Name))
	if statusErr := r.updateStatus(ctx, configMapsReady, metav1.ConditionFalse, reasonConfigMapsCreationFailed,
		fmt.Sprintf("Failed to resolve ConfigMap endpoints: %v", err), provisioningDBPhase); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictConfigMapsStatus, "persisting configmaps endpoint failure status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist configmaps endpoint failure status", "error", statusErr)
	}
	return ctrl.Result{}, err, true
}

func (r *databaseReconciliation) handleConfigMapFailure(ctx context.Context, err error) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictConfigMapsReconcile, "reconciling configmaps"); ok {
		return result, conflictErr, true
	}
	rc.emitWarning(postgresDB, EventAccessConfigFailed, fmt.Sprintf("failed to reconcile ConfigMaps for PostgresDatabase %s — check operator logs", postgresDB.Name))
	if statusErr := r.updateStatus(ctx, configMapsReady, metav1.ConditionFalse, reasonConfigMapsCreationFailed,
		fmt.Sprintf("Failed to reconcile ConfigMaps: %v", err), provisioningDBPhase); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictConfigMapsStatus, "persisting configmaps failure status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist configmaps status", "error", statusErr)
	}
	return ctrl.Result{}, err, true
}

func (r *databaseReconciliation) waitForRoleConflict(ctx context.Context, gate roleGateDecision) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	conflictMsg := fmt.Sprintf(msgFmtRoleConflict, postgresDB.Name, gate.Message)
	rc.emitWarnOnceBeforeWait(postgresDB, postgresDB.Status.Conditions, rolesReady, EventRoleConflict, conflictMsg)
	if statusErr := r.updateStatus(ctx, rolesReady, metav1.ConditionFalse, reasonRoleConflict, conflictMsg, failedDBPhase, roleGateReasons(postgresDB, gate)); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictRoleConflictStatus, "persisting role conflict status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist role conflict status", "error", statusErr)
		return ctrl.Result{}, statusErr, true
	}
	return ctrl.Result{RequeueAfter: retryDelay}, nil, true
}

func (r *databaseReconciliation) waitForRoleFailed(ctx context.Context, gate roleGateDecision) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	failedMsg := fmt.Sprintf(msgFmtRoleReconcileFailed, postgresDB.Name, gate.Message)
	rc.emitWarnOnceBeforeWait(postgresDB, postgresDB.Status.Conditions, rolesReady, EventRoleReconcileFailed, failedMsg)
	if statusErr := r.updateStatus(ctx, rolesReady, metav1.ConditionFalse, reasonRoleReconcileFailed, failedMsg, failedDBPhase, roleGateReasons(postgresDB, gate)); statusErr != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictRolesStatus, "persisting role reconcile failed status"); ok {
			return result, conflictErr, true
		}
		logger.ErrorContext(ctx, "failed to persist role reconcile failed status", "error", statusErr)
		return ctrl.Result{}, statusErr, true
	}
	return ctrl.Result{RequeueAfter: retryDelay}, nil, true
}

func (r *databaseReconciliation) waitForRolePending(ctx context.Context, gate roleGateDecision) (ctrl.Result, error, bool) {
	postgresDB := r.db
	if err := r.updateStatus(ctx, rolesReady, metav1.ConditionFalse, reasonWaitingForCNPG, gate.Message, provisioningDBPhase, roleGateReasons(postgresDB, gate)); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictRolesStatus, "persisting roles pending status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}

	return ctrl.Result{RequeueAfter: retryDelay}, nil, true
}

func (r *databaseReconciliation) handleDatabaseProvisioningError(ctx context.Context, observed databaseProvisioningResult, err error) (ctrl.Result, error, bool) {
	postgresDB := r.db
	if len(observed.reasons) == 0 && len(observed.ready) == 0 {
		observed.reasons = databaseFailureReasons(postgresDB, "")
	}
	r.rc.emitWarning(postgresDB, EventDatabasesReconcileFailed, fmt.Sprintf("failed to reconcile databases for PostgresDatabase %s — check operator logs", postgresDB.Name))
	statusErr := r.updateDatabaseStatus(ctx, reasonDatabaseReconcileFailed,
		fmt.Sprintf("Failed to reconcile databases: %v", err), failedDBPhase, observed)
	if statusErr != nil {
		return ctrl.Result{}, stderrors.Join(err, statusErr), true
	}
	if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictCNPGDatabasesReconcile, "reconciling CNPG databases"); ok {
		return result, conflictErr, true
	}
	return ctrl.Result{}, err, true
}

func (r *databaseReconciliation) waitForDatabases(ctx context.Context, provisioningResult databaseProvisioningResult) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	rc.emitOnceBeforeWait(postgresDB, postgresDB.Status.Conditions, databasesReady, EventDatabaseReconciliationStarted, fmt.Sprintf("Reconciling %d databases, waiting for readiness", len(postgresDB.Spec.Databases)))
	if err := r.updateDatabaseStatus(ctx, reasonWaitingForCNPG,
		fmt.Sprintf("Waiting for databases to be ready: %v", provisioningResult.notReady), provisioningDBPhase, provisioningResult); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictDatabasesStatus, "persisting databases pending status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}

	return ctrl.Result{RequeueAfter: retryDelay}, nil, true
}

func (r *databaseReconciliation) waitForDatabaseBootstrap(ctx context.Context, provisioningResult databaseProvisioningResult, finalizeClosedDatabaseAfterPrivileges bool) (ctrl.Result, error, bool) {
	message := "Waiting for initial application privileges"
	if finalizeClosedDatabaseAfterPrivileges {
		message += " before applying the final database connection policy"
	}
	if err := r.updateDatabaseStatus(ctx, reasonWaitingForCNPG, message, provisioningDBPhase, provisioningResult); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictDatabasesStatus, "persisting database bootstrap status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}

	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) markDatabasesReady(ctx context.Context, observed databaseProvisioningResult) (ctrl.Result, error, bool) {
	r.rc.emitOnConditionTransition(r.db, r.db.Status.Conditions, databasesReady, EventDatabasesReady, fmt.Sprintf(msgFmtDatabasesReady, len(r.db.Spec.Databases)))
	readiness := r.withBootstrapInvalidations(databaseReadiness{failures: observed.reasons, verified: observed.ready})
	if err := persistStatusWithDatabaseReadiness(ctx, r.rc.Client, r.rc.Metrics, r.db, r.wasReady, databasesReady, metav1.ConditionTrue, reasonDatabasesAvailable,
		fmt.Sprintf(msgFmtDatabasesReady, len(r.db.Spec.Databases)), provisioningDBPhase, readiness); err != nil {
		if result, conflictErr, ok := requeueOnConflict(ctx, err, conflictDatabasesStatus, "persisting databases ready status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, err, true
	}
	return ctrl.Result{}, nil, false
}

func (r *databaseReconciliation) observeDatabaseBootstrap(ctx context.Context, provisioningResult databaseProvisioningResult, awaiting, finalizeClosed bool) (ctrl.Result, error, bool) {
	if awaiting {
		return r.waitForDatabaseBootstrap(ctx, provisioningResult, finalizeClosed)
	}
	return r.markDatabasesReady(ctx, provisioningResult)
}

func (r *databaseReconciliation) handlePrivilegesError(ctx context.Context, err error, databasesToGrant []platformv1alpha1.DatabaseDefinition) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	logger := logging.FromContext(ctx)
	if failureType, ok := terminalFailureType(err); ok {
		upsertFailureState(postgresDB, failureType)
		logger.ErrorContext(ctx, "RW role privileges grant failed terminally", "error_category", "terminal")
		return r.handleTerminalPrivilegesError(ctx, err, databasesToGrant)
	}

	msg := "Failed to grant RW role privileges. Will retry automatically; check operator logs for details."
	eventMsg := fmt.Sprintf("failed to grant RW role privileges for PostgresDatabase %s — check operator logs", postgresDB.Name)
	rc.emitWarning(postgresDB, EventPrivilegesGrantFailed, eventMsg)
	if statusErr := r.updateStatus(ctx, privilegesReady, metav1.ConditionFalse, reasonPrivilegesGrantFailed,
		msg, provisioningDBPhase, bootstrapDatabaseReasons(databasesToGrant)); statusErr != nil {
		wrappedStatusErr := fmt.Errorf("failed to persist privileges status: %w", statusErr)
		if result, conflictErr, ok := requeueOnConflict(ctx, statusErr, conflictPrivilegesStatus,
			"persisting privileges failure status"); ok {
			return result, conflictErr, true
		}
		return ctrl.Result{}, stderrors.Join(err, wrappedStatusErr), true
	}
	return ctrl.Result{}, err, true
}

func (r *databaseReconciliation) handleTerminalPrivilegesError(ctx context.Context, err error, databasesToGrant []platformv1alpha1.DatabaseDefinition) (ctrl.Result, error, bool) {
	rc := r.rc
	postgresDB := r.db
	providerClusterName := r.providerClusterName
	databaseEnvironmentName := r.databaseEnvironmentName
	msg := "Failed to grant RW role privileges. Manual intervention required: " +
		"fix the PostgresDatabase spec or referenced configuration, then redeploy with a spec change."
	eventMsg := fmt.Sprintf("Failed to grant RW role privileges for PostgresDatabase %s. Manual intervention required: "+
		"fix the PostgresDatabase spec or referenced configuration, then redeploy with a spec change. "+
		"Check operator logs for details.", postgresDB.Name)
	rc.emitWarning(postgresDB, EventPrivilegesGrantFailed, eventMsg)
	statusErr := r.updateStatus(ctx, privilegesReady, metav1.ConditionFalse, terminalPrivilegesFailureReason(postgresDB, databasesToGrant), msg, failedDBPhase, bootstrapDatabaseReasons(databasesToGrant))
	closeResult, closeErr := r.reconcileTerminalClosedState(ctx, providerClusterName, databaseEnvironmentName)
	if statusErr != nil {
		persistenceErr := fmt.Errorf("failed to persist terminal privileges status: %w", statusErr)
		combined := stderrors.Join(persistenceErr, closeErr)
		if sharedreconcile.IsPureConflict(combined) {
			return ctrl.Result{Requeue: true}, nil, true
		}
		return ctrl.Result{}, stderrors.Join(err, combined), true
	}
	if closeErr != nil {
		return ctrl.Result{}, closeErr, true
	}
	return closeResult, nil, true
}

func privilegeTargetsForDatabases(databasesToGrant []platformv1alpha1.DatabaseDefinition) []databasePrivilegeTarget {
	privilegeTargets := make([]databasePrivilegeTarget, 0, len(databasesToGrant))
	for _, dbSpec := range databasesToGrant {
		privilegeTargets = append(privilegeTargets, databasePrivilegeTarget{
			Database: dbSpec.Name,
			Roles:    EffectiveRoleNames(dbSpec),
		})
	}

	return privilegeTargets
}

func isTerminalPrivilegesReason(reason string) bool {
	return reason == string(reasonPrivilegesTerminalFailure) || reason == string(reasonPrivilegesTerminalFailureScoped)
}

func terminalPrivilegesFailureReason(db *platformv1alpha1.PostgresDatabase, targets []platformv1alpha1.DatabaseDefinition) conditionReasons {
	active := make(map[string]bool, len(db.Spec.Databases))
	for _, database := range db.Spec.Databases {
		active[database.Name] = true
	}
	attempted := make(map[string]bool, len(targets))
	for _, database := range targets {
		if !active[database.Name] {
			return reasonPrivilegesTerminalFailure
		}
		attempted[database.Name] = true
	}
	if len(attempted) > 0 && len(attempted) < len(active) {
		return reasonPrivilegesTerminalFailureScoped
	}
	return reasonPrivilegesTerminalFailure
}
