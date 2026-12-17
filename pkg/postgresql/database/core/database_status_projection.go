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
	"fmt"
	"slices"
	"time"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type databaseInfoPublication struct {
	environment string
	exists      bool
}

type databaseRowProjection struct {
	publication *databaseInfoPublication
	condition   conditionTypes
	readiness   databaseReadiness
	bootstrap   []platformApi.DatabaseDefinition
	uids        map[string]types.UID
	environment string
	finalReady  bool
}

// projectDatabaseRows owns readiness and grant-instance records for both modes.
func projectDatabaseRows(db *platformApi.PostgresDatabase, projection databaseRowProjection) (providerChanged bool) {
	if publication := projection.publication; publication != nil {
		currentPublication := hasCurrentDatabasePublication(db)
		previousByName := make(map[string]platformApi.DatabaseInfo, len(db.Status.Databases))
		for _, row := range db.Status.Databases {
			previousByName[row.Name] = row
		}
		db.Status.Databases = populateDatabaseStatusForEnvironment(db, publication.environment, false, publication.exists)
		for i := range db.Spec.Databases {
			row := &db.Status.Databases[i]
			previous := previousByName[row.Name]
			sameProvider := previous.DatabaseRef != nil && previous.DatabaseRef.Name == cnpgDatabaseResourceName(db, row.Name, publication.environment)
			providerChanged = providerChanged || !sameProvider
			// Reference and UID remain one receipt until successful grants.
			row.DatabaseRef, row.DatabaseUID = previous.DatabaseRef, previous.DatabaseUID
			row.Ready = publication.exists && currentPublication && sameProvider && previous.Ready
		}
	}
	if projection.finalReady {
		db.Status.Databases = populateDatabaseStatusForEnvironment(db, projection.environment, true, rolesExist)
	}
	readiness, conditionType := projection.readiness, projection.condition
	ready := meta.FindStatusCondition(db.Status.Conditions, string(readyCondition))
	generationChanged := db.Status.ObservedGeneration == nil || *db.Status.ObservedGeneration != db.Generation ||
		(ready != nil && ready.ObservedGeneration != db.Generation)
	active := make(map[string]bool, len(db.Spec.Databases))
	for _, database := range db.Spec.Databases {
		active[database.Name] = true
	}
	invalidNames := make(map[string]bool, len(projection.readiness.invalidateBootstrap))
	for _, instance := range projection.readiness.invalidateBootstrap {
		if active[instance.Name] {
			invalidNames[instance.Name] = true
		}
	}
	for i := range db.Status.Databases {
		row := &db.Status.Databases[i]
		if generationChanged || !active[row.Name] {
			row.Ready = false
		}
		if active[row.Name] && readiness.verified[row.Name] && !row.Ready {
			row.Ready, row.Message = true, ""
		}
		if failure, failed := readiness.failures[row.Name]; failed {
			row.Ready = false
			if conditionType != privilegesReady && failure != "" {
				row.Message = failure
			}
		}
		if invalidNames[row.Name] {
			row.Ready = false
			if _, failed := readiness.failures[row.Name]; !failed && conditionType != privilegesReady {
				row.Message = "Database removal invalidated initial application privileges"
			}
			if row.DatabaseUID != "" && slices.Contains(readiness.invalidateBootstrap, recordedBootstrapInstance(*row)) {
				row.DatabaseUID = ""
			}
		}
	}
	targets := make(map[string]bool, len(projection.bootstrap))
	for _, definition := range projection.bootstrap {
		targets[definition.Name] = true
	}
	for i := range db.Status.Databases {
		row := &db.Status.Databases[i]
		if targets[row.Name] && !invalidNames[row.Name] {
			row.DatabaseRef = &corev1.LocalObjectReference{Name: cnpgDatabaseResourceName(db, row.Name, projection.environment)}
			row.DatabaseUID = projection.uids[row.Name]
		}
	}
	return providerChanged
}

// carryTerminalFailureEvidence preserves a known failure when an earlier status
// write was rejected but a later safety publication is still possible.
func carryTerminalFailureEvidence(current, observed *platformApi.PostgresDatabase) {
	if current.UID != observed.UID || current.Generation != observed.Generation || !hasCurrentReconcileFailure(observed) {
		return
	}
	current.Status.ReconcileFailureType = observed.Status.ReconcileFailureType
	current.Status.Phase = new(string(failedDBPhase))
	current.Status.ObservedGeneration = new(current.Generation)
	failure := meta.FindStatusCondition(observed.Status.Conditions, string(privilegesReady))
	meta.SetStatusCondition(&current.Status.Conditions, *failure)
	blocked := make(map[string]string)
	for _, row := range observed.Status.Databases {
		if !row.Ready {
			blocked[row.Name] = row.Message
		}
	}
	projectDatabaseRows(current, databaseRowProjection{condition: privilegesReady, readiness: databaseReadiness{failures: blocked}})
}

func persistStatus(ctx context.Context, c client.Client, metrics ports.Recorder, db *platformApi.PostgresDatabase, wasReadyAtReconcileStart bool, conditionType conditionTypes, conditionStatus metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases, rowReasons ...map[string]string) error {
	readiness := databaseReadinessForStatus(db, conditionType, conditionStatus, reason, rowReasons...)
	return persistStatusWithDatabaseReadiness(ctx, c, metrics, db, wasReadyAtReconcileStart, conditionType, conditionStatus, reason, message, phase, readiness)
}

func databaseReadinessForStatus(db *platformApi.PostgresDatabase, condition conditionTypes, status metav1.ConditionStatus, reason conditionReasons, rowReasons ...map[string]string) databaseReadiness {
	if len(rowReasons) > 0 && (condition != privilegesReady || len(rowReasons[0]) > 0) {
		return databaseReadiness{failures: rowReasons[0]}
	}
	if status != metav1.ConditionTrue && databaseReadinessGloballyBlocked(condition, reason) {
		return databaseReadiness{failures: databaseFailureReasons(db, "")}
	}
	return databaseReadiness{}
}

type databaseReadiness struct {
	failures            map[string]string
	verified            map[string]bool
	invalidateBootstrap []dbtypes.DatabaseInstance
}

func databaseReadinessForProviderFailure(db *platformApi.PostgresDatabase, message string, destroyed bool) databaseReadiness {
	readiness := databaseReadiness{failures: databaseFailureReasons(db, message)}
	if destroyed {
		readiness.invalidateBootstrap = activeBootstrapReceipts(db)
	}
	return readiness
}

func activeBootstrapReceipts(db *platformApi.PostgresDatabase) []dbtypes.DatabaseInstance {
	var invalid []dbtypes.DatabaseInstance
	for _, definition := range db.Spec.Databases {
		for _, row := range db.Status.Databases {
			if row.Name == definition.Name && row.DatabaseUID != "" {
				invalid = append(invalid, recordedBootstrapInstance(row))
			}
		}
	}
	return invalid
}

func persistStatusWithDatabaseReadiness(ctx context.Context, c client.Client, metrics ports.Recorder, db *platformApi.PostgresDatabase, wasReadyAtReconcileStart bool, conditionType conditionTypes, conditionStatus metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases, readiness databaseReadiness) error {
	before := db.Status.DeepCopy()
	applyStatusWithDatabaseReadiness(db, conditionType, conditionStatus, reason, message, phase, readiness)
	beginReadinessCycle(db, before, wasReadyAtReconcileStart, conditionStatus, phase)
	if equality.Semantic.DeepEqual(*before, db.Status) {
		return nil
	}
	if metrics != nil {
		metrics.IncStatusTransition(ports.ControllerDatabase, string(conditionType), string(conditionStatus), string(reason))
	}
	return c.Status().Update(ctx, db)
}

// initializePendingPhase records that a newly observed PostgresDatabase has
// entered reconciliation without claiming that its desired generation is ready.
func initializePendingPhase(ctx context.Context, c client.Client, db *platformApi.PostgresDatabase) (bool, error) {
	if db.Status.Phase != nil {
		return false, nil
	}
	before := db.Status.DeepCopy()
	pending := string(pendingDBPhase)
	db.Status.Phase = &pending
	beginReadinessCycle(db, before, false, metav1.ConditionFalse, pendingDBPhase)
	// No sub-condition triggered this write, so pass ConditionTrue to have the reason
	// and message synthesized from the phase rather than forwarded from a caller.
	applyReadyCondition(db, pendingDBPhase, metav1.ConditionTrue, "", "")
	if err := c.Status().Update(ctx, db); err != nil {
		return false, err
	}
	return true, nil
}

func completeReadinessCycle(db *platformApi.PostgresDatabase) (time.Time, bool) {
	if db.Status.LastTransitionTime == nil {
		return time.Time{}, false
	}
	lastTransitionTime := db.Status.LastTransitionTime.Time
	db.Status.LastTransitionTime = nil
	return lastTransitionTime, true
}

func applyStatus(db *platformApi.PostgresDatabase, conditionType conditionTypes, conditionStatus metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases, rowReasons ...map[string]string) {
	applyStatusWithDatabaseReadiness(db, conditionType, conditionStatus, reason, message, phase, databaseReadinessForStatus(db, conditionType, conditionStatus, reason, rowReasons...))
}

func applyStatusWithDatabaseReadiness(db *platformApi.PostgresDatabase, conditionType conditionTypes, conditionStatus metav1.ConditionStatus, reason conditionReasons, message string, phase reconcileDBPhases, readiness databaseReadiness) {
	if phase == provisioningDBPhase && conditionStatus == metav1.ConditionTrue && databaseReadyForGeneration(db) {
		phase = readyDBPhase
	}
	terminalClusterStatus := conditionType == clusterReady && hasCurrentReconcileFailure(db)
	if terminalClusterStatus {
		phase = failedDBPhase
	}
	projectDatabaseRows(db, databaseRowProjection{condition: conditionType, readiness: readiness})
	meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{
		Type: string(conditionType), Status: conditionStatus, Reason: string(reason), Message: message, ObservedGeneration: db.Generation,
	})
	db.Status.Phase = new(string(phase))
	db.Status.ObservedGeneration = &db.Generation
	withdrawDatabaseReadiness(db, currentTerminalDatabaseFailures(db))
	if terminalClusterStatus && conditionStatus == metav1.ConditionTrue {
		failure := meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady))
		conditionStatus, reason, message = failure.Status, conditionReasons(failure.Reason), failure.Message
	}
	applyReadyCondition(db, phase, conditionStatus, reason, message)
}

// Global prerequisites invalidate every row, retaining its resource identities.
// Role/database waits publish their own per-database reasons instead: an
// established database can remain ready while another completes bootstrap.
func databaseReadinessGloballyBlocked(condition conditionTypes, reason conditionReasons) bool {
	switch condition {
	case clusterReady, secretsReady, configMapsReady, rolesReady, privilegesReady:
		return true
	case databasesReady:
		return reason == reasonDatabaseReconcileFailed
	default:
		return false
	}
}

// applyReadyCondition derives the aggregate Ready condition from the phase this
// write is transitioning to. Naively forwarding the triggering call's reason/message
// would self-contradict for the sub-checks that report ConditionTrue while the phase
// is still non-ready (e.g. clusterReady=True at provisioningDBPhase), so those are
// synthesized from the phase instead of forwarded.
func applyReadyCondition(db *platformApi.PostgresDatabase, phase reconcileDBPhases, status metav1.ConditionStatus, reason conditionReasons, message string) {
	readyStatus, readyReason, readyMessage := metav1.ConditionFalse, reason, message
	switch {
	case phase == readyDBPhase:
		readyStatus, readyReason, readyMessage = metav1.ConditionTrue, reasonDatabaseReady, "All PostgresDatabase checks passed"
	case status != metav1.ConditionFalse:
		readyReason, readyMessage = conditionReasons(phase), fmt.Sprintf("PostgresDatabase is in phase %s", phase)
	}
	meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{
		Type:               string(readyCondition),
		Status:             readyStatus,
		Reason:             string(readyReason),
		Message:            readyMessage,
		ObservedGeneration: db.Generation,
	})
}

// beginReadinessCycle persists the start of a single time-to-Ready cycle. Initial
// provisioning starts at creation. Later cycles start for a new generation or a
// real readiness blocker. Routine successful Provisioning updates are written
// on every reconcile and do not start a cycle.
func beginReadinessCycle(db *platformApi.PostgresDatabase, before *platformApi.PostgresDatabaseStatus, wasReadyAtReconcileStart bool, conditionStatus metav1.ConditionStatus, phase reconcileDBPhases) {
	if phase == readyDBPhase || db.Status.LastTransitionTime != nil {
		return
	}

	if before.Phase == nil && before.ObservedGeneration == nil {
		lastTransitionTime := db.CreationTimestamp
		db.Status.LastTransitionTime = &lastTransitionTime
		return
	}

	wasReady := before.Phase != nil && *before.Phase == string(readyDBPhase)
	generationChanged := before.ObservedGeneration != nil && *before.ObservedGeneration != db.Generation
	readinessBlocked := conditionStatus == metav1.ConditionFalse || phase == pendingDBPhase || phase == failedDBPhase
	if generationChanged || ((wasReady || wasReadyAtReconcileStart) && readinessBlocked) {
		lastTransitionTime := metav1.Now()
		db.Status.LastTransitionTime = &lastTransitionTime
	}
}

func withdrawDatabaseReadiness(db *platformApi.PostgresDatabase, failures map[string]string) {
	for i := range db.Status.Databases {
		if reason, failed := failures[db.Status.Databases[i].Name]; failed {
			db.Status.Databases[i].Ready = false
			if reason != "" {
				db.Status.Databases[i].Message = reason
			}
		}
	}
}

func currentTerminalDatabaseFailures(db *platformApi.PostgresDatabase) map[string]string {
	if !hasCurrentReconcileFailure(db) {
		return nil
	}
	failure := meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady))
	if failure.Reason == string(reasonPrivilegesTerminalFailureScoped) {
		return nil
	}
	message := failure.Message
	if message == "" {
		message = failure.Reason
	}
	failures := make(map[string]string)
	for _, database := range db.Status.Databases {
		if database.Ready {
			failures[database.Name] = message
		}
	}
	return failures
}

func databaseFailureReasons(db *platformApi.PostgresDatabase, message string) map[string]string {
	failures := make(map[string]string, len(db.Spec.Databases)+len(db.Status.Databases))
	for _, database := range db.Status.Databases {
		failures[database.Name] = message
	}
	for _, database := range db.Spec.Databases {
		failures[database.Name] = message
	}
	return failures
}

func persistDatabaseInfos(ctx context.Context, c client.Client, metrics ports.Recorder, postgresDB *platformApi.PostgresDatabase, exists bool, providerClusterName string) error {
	before := postgresDB.Status.DeepCopy()
	providerChanged := projectDatabaseRows(postgresDB, databaseRowProjection{publication: &databaseInfoPublication{environment: providerClusterName, exists: exists}})
	if providerChanged && databaseReadyForGeneration(postgresDB) {
		return persistStatus(ctx, c, metrics, postgresDB, true, databasesReady, metav1.ConditionFalse,
			reasonWaitingForCNPG, "Waiting for database verification on the selected provider", provisioningDBPhase)
	}
	postgresDB.Status.ObservedGeneration = &postgresDB.Generation
	if equality.Semantic.DeepEqual(*before, postgresDB.Status) {
		return nil
	}
	return c.Status().Update(ctx, postgresDB)
}

func populateDatabaseStatus(postgresDB *platformApi.PostgresDatabase, flags ...bool) []platformApi.DatabaseInfo {
	return populateDatabaseStatusForEnvironment(postgresDB, "", flags...)
}

func populateDatabaseStatusForEnvironment(postgresDB *platformApi.PostgresDatabase, providerClusterName string, flags ...bool) []platformApi.DatabaseInfo {
	ready := true
	exists := true
	includeRoles := false
	if len(flags) > 0 {
		ready = flags[0]
		includeRoles = true
	}
	if len(flags) > 1 {
		exists = flags[1]
	}
	statuses := populateDatabaseStatusForDefinitionsForEnvironment(postgresDB, postgresDB.Spec.Databases, ready, exists, includeRoles, providerClusterName)
	if includeRoles {
		statuses = append(statuses, removedDatabaseTombstones(postgresDB)...)
	}
	return statuses
}

// removedDatabaseTombstones re-publishes an Exists:false tombstone for any database that
// was previously reported in status but has since been removed from Spec.Databases while
// the PostgresDatabase itself is not being deleted (e.g. a spec edit, not a CR deletion).
// Without this, the role simply disappears from status with no drop signal, and
// computeDesiredRoles (pkg/postgresql/cluster/core/managed_roles_model.go) has no explicit
// drop to observe, so it keeps treating the role as still owned forever. This mirrors the
// tombstoning cleanupManagedRoles performs for a full CR deletion.
func removedDatabaseTombstones(postgresDB *platformApi.PostgresDatabase) []platformApi.DatabaseInfo {
	inSpec := make(map[string]struct{}, len(postgresDB.Spec.Databases))
	for _, dbSpec := range postgresDB.Spec.Databases {
		inSpec[dbSpec.Name] = struct{}{}
	}
	var tombstones []platformApi.DatabaseInfo
	for _, existing := range postgresDB.Status.Databases {
		if _, ok := inSpec[existing.Name]; ok {
			continue
		}
		if len(existing.Roles) == 0 {
			continue
		}
		tombstone := platformApi.DatabaseInfo{Name: existing.Name}
		for _, role := range existing.Roles {
			tombstone.Roles = append(tombstone.Roles, platformApi.DatabaseRoleInfo{
				Name:      role.Name,
				SecretRef: role.SecretRef,
				Exists:    false,
			})
		}
		tombstones = append(tombstones, tombstone)
	}
	return tombstones
}

func populateDatabaseStatusForDefinitions(postgresDB *platformApi.PostgresDatabase, definitions []platformApi.DatabaseDefinition, ready bool, exists bool, includeRoles ...bool) []platformApi.DatabaseInfo {
	publishRoles := true
	if len(includeRoles) > 0 {
		publishRoles = includeRoles[0]
	}
	return populateDatabaseStatusForDefinitionsForEnvironment(postgresDB, definitions, ready, exists, publishRoles, "")
}

func populateDatabaseStatusForDefinitionsForEnvironment(
	postgresDB *platformApi.PostgresDatabase,
	definitions []platformApi.DatabaseDefinition,
	ready bool,
	exists bool,
	publishRoles bool,
	providerClusterName string,
) []platformApi.DatabaseInfo {
	existingProvisioned := make(map[string]bool, len(postgresDB.Status.Databases))
	existingMessage := make(map[string]string, len(postgresDB.Status.Databases))
	existingUID := make(map[string]types.UID, len(postgresDB.Status.Databases))
	for _, existing := range postgresDB.Status.Databases {
		if databaseProvisioned(existing) {
			existingProvisioned[existing.Name] = true
		}
		existingMessage[existing.Name] = existing.Message
		existingUID[existing.Name] = existing.DatabaseUID
	}
	databases := make([]platformApi.DatabaseInfo, 0, len(definitions))
	for _, dbSpec := range definitions {
		adminSecretName, rwSecretName := ResolveSecretNames(postgresDB.Name, dbSpec)
		roles := EffectiveRoleNames(dbSpec)
		info := platformApi.DatabaseInfo{
			Name:               dbSpec.Name,
			Ready:              ready,
			AdminUserSecretRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: adminSecretName}, Key: secretKeyPassword},
			RWUserSecretRef:    &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: rwSecretName}, Key: secretKeyPassword},
			ConfigMapRef:       &corev1.LocalObjectReference{Name: configMapName(postgresDB.Name, dbSpec.Name)},
		}
		// DatabaseRef is the sticky bootstrap marker. Ready alone is transient and must not
		// decide whether one-time privileges need to run again.
		if ready || (exists && existingProvisioned[dbSpec.Name]) {
			info.DatabaseRef = &corev1.LocalObjectReference{Name: cnpgDatabaseResourceName(postgresDB, dbSpec.Name, providerClusterName)}
			info.DatabaseUID = existingUID[dbSpec.Name]
		}
		// Readiness publication owns setting and clearing an existing not-ready message.
		if !info.Ready {
			info.Message = existingMessage[dbSpec.Name]
		}
		if publishRoles {
			info.Roles = []platformApi.DatabaseRoleInfo{
				{Name: roles.Admin, SecretRef: &corev1.LocalObjectReference{Name: adminSecretName}, Exists: exists},
				{Name: roles.RW, SecretRef: &corev1.LocalObjectReference{Name: rwSecretName}, Exists: exists},
			}
		}
		databases = append(databases, info)
	}
	return databases
}

// databaseProvisioned reports whether a status entry completed its initial bootstrap.
// DatabaseRef stays present across later not-ready provider changes.
// Entries with no role status are legacy credential-only rows and count as provisioned.
func databaseProvisioned(dbInfo platformApi.DatabaseInfo) bool {
	return dbInfo.DatabaseRef != nil || len(dbInfo.Roles) == 0
}

// roleGateReasons maps each spec database to a not-ready message for a role-gate
// failure. The database owning the offending role gets the specific gate message;
// the rest are reported as blocked by it, since the gate fails the CR as a whole.
func roleGateReasons(postgresDB *platformApi.PostgresDatabase, gate roleGateDecision) map[string]string {
	blamed := databaseForRole(postgresDB, gate.Role)
	reasons := make(map[string]string, len(postgresDB.Spec.Databases))
	for _, dbSpec := range postgresDB.Spec.Databases {
		if dbSpec.Name == blamed {
			reasons[dbSpec.Name] = gate.Message
		} else if blamed != "" {
			reasons[dbSpec.Name] = fmt.Sprintf("blocked by role gate on database %q", blamed)
		} else {
			reasons[dbSpec.Name] = gate.Message
		}
	}
	return reasons
}

// databaseForRole resolves a managed role name back to its spec database, or "" if none matches.
func databaseForRole(postgresDB *platformApi.PostgresDatabase, role string) string {
	for _, dbSpec := range postgresDB.Spec.Databases {
		roles := EffectiveRoleNames(dbSpec)
		if role == roles.Admin || role == roles.RW {
			return dbSpec.Name
		}
	}
	return ""
}

// Naming helpers — single source of truth shared by creation and status wiring.

func hasCurrentReconcileFailure(db *platformApi.PostgresDatabase) bool {
	if db.Status.Phase == nil || *db.Status.Phase != string(failedDBPhase) {
		return false
	}
	if db.Status.ObservedGeneration == nil || *db.Status.ObservedGeneration != db.Generation {
		return false
	}

	switch db.Status.ReconcileFailureType {
	case reconcileFailurePrivileges:
		condition := meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady))
		return condition != nil &&
			condition.Status == metav1.ConditionFalse &&
			isTerminalPrivilegesReason(condition.Reason) &&
			condition.ObservedGeneration == db.Generation
	default:
		return false
	}
}

// persistDatabaseBootstrapCompletion records successful grants before a
// requested closed state is applied on the next reconciliation.
func persistDatabaseBootstrapCompletion(
	ctx context.Context,
	c client.Client,
	postgresDB *platformApi.PostgresDatabase,
	bootstrapped []platformApi.DatabaseDefinition,
	databaseUIDs map[string]types.UID,
	environmentName string,
) error {
	before := postgresDB.Status.DeepCopy()
	applyStatus(
		postgresDB,
		databasesReady,
		metav1.ConditionFalse,
		reasonWaitingForCNPG,
		"Waiting for CNPG to apply the final database connection policy",
		provisioningDBPhase,
	)
	recordDatabaseBootstrapCompletion(postgresDB, bootstrapped, databaseUIDs, environmentName)
	pending := make(map[string]string)
	for _, definition := range bootstrapped {
		if definition.AllowConnections != nil && !*definition.AllowConnections {
			pending[definition.Name] = reasonCNPGDatabaseApplying
		}
	}
	projectDatabaseRows(postgresDB, databaseRowProjection{readiness: databaseReadiness{failures: pending}})
	postgresDB.Status.ObservedGeneration = &postgresDB.Generation
	if equality.Semantic.DeepEqual(*before, postgresDB.Status) {
		return nil
	}
	return c.Status().Update(ctx, postgresDB)
}

func recordDatabaseBootstrapCompletion(
	postgresDB *platformApi.PostgresDatabase,
	bootstrapped []platformApi.DatabaseDefinition,
	databaseUIDs map[string]types.UID,
	environmentName string,
) {
	projectDatabaseRows(postgresDB, databaseRowProjection{bootstrap: bootstrapped, uids: databaseUIDs, environment: environmentName})
}
