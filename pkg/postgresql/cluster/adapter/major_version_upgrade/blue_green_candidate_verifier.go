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

package majorupgradeadapter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	clusterCnpg "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/cnpg"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	pginfra "github.com/splunk/splunk-operator/pkg/postgresql/shared/infrastructure/postgres"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type postgresCandidateVerifier struct {
	client      client.Client
	connect     postgresConnector
	logicalName string
	owner       *platformv1alpha1.PostgresCluster
	// connectEnvironment lets the cutover verifier retain the same replication
	// proof while using its restricted identity after remote postgres is fenced.
	connectEnvironment func(context.Context, *cnpgv1.Cluster, string, string) (pginfra.Conn, error)
}

func newPostgresCandidateVerifier(c client.Client, logicalName string, owner *platformv1alpha1.PostgresCluster) *postgresCandidateVerifier {
	return &postgresCandidateVerifier{client: c, connect: pginfra.ConnectVerified, logicalName: logicalName, owner: owner}
}

// VerifyAndGuard verifies the import before it adds any workflow-owned SQL.
// The target fingerprint is intentionally taken before guards are installed:
// those guards are an operator overlay, not imported customer schema.
func (v *postgresCandidateVerifier) VerifyAndGuard(ctx context.Context, target *cnpgv1.Cluster, databases []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if v == nil || v.client == nil || v.connect == nil || target == nil || status == nil {
		return fmt.Errorf("%w: green candidate verification wiring is incomplete", mvutypes.ErrUpgradeFlowFailed)
	}
	byDatabase := make(map[string]int, len(status.DatabaseReplication))
	for index, replication := range status.DatabaseReplication {
		byDatabase[replication.DatabaseName] = index
	}
	for _, database := range databases {
		index, found := byDatabase[database.name]
		if !found || status.DatabaseReplication[index].SourceSchemaFingerprint == nil || status.DatabaseReplication[index].SourceAccessPolicyFingerprint == nil {
			return fmt.Errorf("%w: green candidate has no frozen source receipt for database %q", mvutypes.ErrCandidateInvalid, database.name)
		}
		replication := &status.DatabaseReplication[index]
		guardsInstalled := replication.SchemaImported != nil && *replication.SchemaImported
		if guardsInstalled && (replication.TargetSchemaFingerprint == nil || replication.TargetAccessPolicyFingerprint == nil) {
			return fmt.Errorf("%w: green candidate has an incomplete guard installation receipt for database %q", mvutypes.ErrCandidateInvalid, database.name)
		}
		conn, err := v.connectTarget(ctx, target, database.name)
		if err != nil {
			return err
		}
		var schema, access string
		if err := queryOne(ctx, conn, &schema, schemaFingerprintSQL, candidateGuardTrigger, candidateGuardSchema, candidateGuardFunction); err != nil {
			conn.Close(ctx)
			return fmt.Errorf("fingerprinting green schema for %q: %w", database.name, err)
		}
		if err := queryOne(ctx, conn, &access, greenAccessFingerprintSQL, replicationRoleName(status.AttemptID)); err != nil {
			conn.Close(ctx)
			return fmt.Errorf("fingerprinting green access policy for %q: %w", database.name, err)
		}
		if schema != *replication.SourceSchemaFingerprint || access != *replication.SourceAccessPolicyFingerprint {
			conn.Close(ctx)
			return fmt.Errorf("%w: schema-only import for database %q does not match the frozen blue receipt", mvutypes.ErrCandidateInvalid, database.name)
		}
		if !guardsInstalled {
			// The SQL transaction may have committed before its status receipt was
			// saved. Existing guard objects must be verified, never replaced.
			present, err := candidateGuardArtifactsExist(ctx, conn)
			if err != nil {
				conn.Close(ctx)
				return fmt.Errorf("checking green DML guards for %q: %w", database.name, err)
			}
			if !present {
				if err := installCandidateDMLGuards(ctx, conn); err != nil {
					conn.Close(ctx)
					return fmt.Errorf("installing green DML guards for %q: %w", database.name, err)
				}
			}
		}
		if err := verifyCandidateDMLGuards(ctx, conn); err != nil {
			conn.Close(ctx)
			return fmt.Errorf("verifying green DML guards for %q: %w", database.name, err)
		}
		replication.TargetSchemaFingerprint = new(schema)
		replication.TargetAccessPolicyFingerprint = new(access)
		replication.SchemaImported = new(true)
		// Preserve each completed installation receipt if a later database
		// fails, so a retry verifies these guards instead of recreating them.
		if err := conn.Close(ctx); err != nil {
			return fmt.Errorf("closing green database connection for %q: %w", database.name, err)
		}
	}
	return nil
}

func (v *postgresCandidateVerifier) connectTarget(ctx context.Context, target *cnpgv1.Cluster, database string) (pginfra.Conn, error) {
	host, err := pgconninfo.ServiceFQDN(target.GetServiceReadWriteName(), target.Namespace)
	if err != nil {
		return nil, fmt.Errorf("resolving green write Service: %w", err)
	}
	return v.connectCluster(ctx, target, host, database)
}

func (v *postgresCandidateVerifier) connectCluster(ctx context.Context, cluster *cnpgv1.Cluster, host, database string) (pginfra.Conn, error) {
	if cluster == nil {
		return nil, fmt.Errorf("%w: PostgreSQL Cluster is unavailable", mvutypes.ErrUpgradeFlowFailed)
	}
	if v.connectEnvironment != nil {
		return v.connectEnvironment(ctx, cluster, host, database)
	}
	secretName := cluster.GetSuperuserSecretName()
	if secretName == "" {
		return nil, fmt.Errorf("%w: PostgreSQL superuser Secret is unavailable", mvutypes.ErrUpgradeFlowFailed)
	}
	secret := &corev1.Secret{}
	if err := v.client.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: secretName}, secret); err != nil {
		return nil, fmt.Errorf("reading PostgreSQL superuser Secret: %w", err)
	}
	password := secret.Data[replicationSecretPasswordKey]
	if len(password) == 0 {
		return nil, fmt.Errorf("%w: PostgreSQL superuser Secret %q has no password", mvutypes.ErrUpgradeFlowFailed, secretName)
	}
	serverCA, err := clusterServerCA(ctx, v.client, cluster)
	if err != nil {
		return nil, err
	}
	serverName, err := pgconninfo.ServiceFQDN(cluster.GetServiceReadWriteName(), cluster.Namespace)
	if err != nil {
		return nil, fmt.Errorf("resolving PostgreSQL certificate service name: %w", err)
	}
	conn, err := v.connect(ctx, host, database, string(password), serverName, serverCA)
	if err != nil {
		return nil, fmt.Errorf("connecting to PostgreSQL database %q: %w", database, err)
	}
	return conn, nil
}

func clusterServerCA(ctx context.Context, reader client.Reader, cluster *cnpgv1.Cluster) ([]byte, error) {
	secretName := cluster.Status.Certificates.ServerCASecret
	if secretName == "" && cluster.Spec.Certificates != nil {
		secretName = cluster.Spec.Certificates.ServerCASecret
	}
	if secretName == "" {
		return nil, fmt.Errorf("%w: PostgreSQL server CA Secret is unavailable", mvutypes.ErrUpgradeFlowFailed)
	}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: secretName}, secret); err != nil {
		return nil, fmt.Errorf("reading PostgreSQL server CA Secret: %w", err)
	}
	serverCA := secret.Data["ca.crt"]
	if len(serverCA) == 0 {
		return nil, fmt.Errorf("%w: PostgreSQL server CA Secret %q has no ca.crt", mvutypes.ErrUpgradeFlowFailed, secretName)
	}
	return serverCA, nil
}

// VerifySourceBaseline reuses the read-only preflight inventory and compares
// its catalog receipts with the frozen source baseline. It never replays
// source preparation's role, publication, or slot-setting mutations.
func (v *postgresCandidateVerifier) VerifySourceBaseline(ctx context.Context, source *cnpgv1.Cluster, databases []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if v == nil || v.client == nil || v.connect == nil || source == nil || status == nil {
		return fmt.Errorf("%w: source baseline verification wiring is incomplete", mvutypes.ErrUpgradeFlowFailed)
	}
	preflight := &postgresSourcePreflight{client: v.client, connect: v.connect, logicalName: v.logicalName, owner: v.owner}
	checks, err := preflight.inspectPrepared(ctx, source, databases, status.AttemptID)
	if err != nil {
		return err
	}
	byDatabase := make(map[string]platformv1alpha1.BlueGreenDatabaseReplicationStatus, len(status.DatabaseReplication))
	for _, replication := range status.DatabaseReplication {
		byDatabase[replication.DatabaseName] = replication
	}
	for _, check := range checks {
		baseline, found := byDatabase[check.name]
		if !found || baseline.SourceSchemaFingerprint == nil || baseline.SourceAccessPolicyFingerprint == nil {
			return fmt.Errorf("%w: blue database %q has no frozen catalog receipt", mvutypes.ErrCandidateInvalid, check.name)
		}
		if check.schemaFingerprint != *baseline.SourceSchemaFingerprint || check.accessFingerprint != *baseline.SourceAccessPolicyFingerprint {
			return fmt.Errorf("%w: source schema or access policy for database %q changed after blue/green preflight", mvutypes.ErrCandidateInvalid, check.name)
		}
	}
	return nil
}

// VerifyReplication proves both halves of CNPG's native logical replication:
// the subscriber has completed its consistent copy and keeps applying, and
// the named source slot is valid on each healthy source instance.
func (v *postgresCandidateVerifier) VerifyReplication(ctx context.Context, source, target *cnpgv1.Cluster, databases []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	if v == nil || v.client == nil || v.connect == nil || source == nil || target == nil || status == nil {
		return false, fmt.Errorf("%w: logical replication verification wiring is incomplete", mvutypes.ErrUpgradeFlowFailed)
	}
	// Candidate Ready must retain source HA, not merely prove the slot on the
	// surviving primary while an intended failover target is unavailable.
	if !sourceReadyForFailover(source) {
		for i := range status.DatabaseReplication {
			status.DatabaseReplication[i].SlotHealthy = new(false)
			status.DatabaseReplication[i].ReplicaSlots = nil
		}
		return false, nil
	}
	// Blue remains writable and feedback is asynchronous (normally up to ten
	// seconds). Allow one bounded window to cover a fixed sample, rather than
	// publishing Upgrading every time a new sample gets ahead of feedback.
	observationCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ready, err := v.waitForReplication(observationCtx, source, target, databases, status)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if observationCtx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
		return false, nil
	}
	return ready, err
}

func (v *postgresCandidateVerifier) waitForReplication(ctx context.Context, source, target *cnpgv1.Cluster, databases []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	// Validate live instance identities before opening SQL connections. A
	// missing or unhealthy pod must not wait behind a stalled WAL sample.
	if healthy, _, err := v.healthySourcePods(ctx, source); err != nil || len(healthy) == 0 {
		return false, err
	}
	sourceLSN, err := v.sourceWALPosition(ctx, source)
	if err != nil {
		return false, err
	}
	var ready bool
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var lagging bool
		var err error
		ready, lagging, err = v.observeReplication(ctx, source, target, databases, status, sourceLSN)
		// Startup waits and unhealthy prerequisites return promptly, leaving
		// controller workers available for other clusters and cancellation.
		return ready || !lagging, err
	})
	return ready, err
}

func (v *postgresCandidateVerifier) observeReplication(ctx context.Context, source, target *cnpgv1.Cluster, databases []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, sourceLSN string) (bool, bool, error) {
	healthy, pods, err := v.healthySourcePods(ctx, source)
	if err != nil || len(healthy) == 0 {
		return false, false, err
	}
	byDatabase := make(map[string]int, len(status.DatabaseReplication))
	for index, replication := range status.DatabaseReplication {
		byDatabase[replication.DatabaseName] = index
	}
	ready := true
	prerequisitesReady := true
	for _, database := range databases {
		index, found := byDatabase[database.name]
		if !found {
			return false, false, fmt.Errorf("%w: no candidate replication status for database %q", mvutypes.ErrUpgradeFlowFailed, database.name)
		}
		subscription, err := v.observeSubscription(ctx, target, &status.DatabaseReplication[index], sourceLSN, status.AttemptID)
		if err != nil {
			return false, false, err
		}
		slots, slotsHealthy, slotsReady, err := v.observeSlots(ctx, source, &status.DatabaseReplication[index], sourceLSN, healthy, pods, status.AttemptID)
		if err != nil {
			return false, false, err
		}
		status.DatabaseReplication[index].SubscriptionHealthy = new(subscription.running && subscription.caughtUp)
		status.DatabaseReplication[index].InitialCopyComplete = new(subscription.copyComplete)
		status.DatabaseReplication[index].SlotHealthy = new(slotsReady)
		status.DatabaseReplication[index].ReplicaSlots = slots
		prerequisitesReady = prerequisitesReady && subscription.running && subscription.copyComplete && slotsHealthy
		ready = ready && subscription.running && subscription.caughtUp && subscription.copyComplete && slotsReady
	}
	if ready {
		inventoryReady, err := v.verifySourceSlotInventory(ctx, source, databases, status.AttemptID)
		if err != nil {
			return false, false, err
		}
		return inventoryReady, false, nil
	}
	return false, prerequisitesReady, nil
}

func sourceReadyForFailover(source *cnpgv1.Cluster) bool {
	return clusterCnpg.ClusterReady(source) && source.Status.Instances == source.Spec.Instances &&
		len(source.Status.InstancesStatus[cnpgv1.PodHealthy]) == source.Spec.Instances &&
		slices.Contains(source.Status.InstancesStatus[cnpgv1.PodHealthy], source.Status.CurrentPrimary)
}

func (v *postgresCandidateVerifier) sourceWALPosition(ctx context.Context, source *cnpgv1.Cluster) (string, error) {
	host, err := pgconninfo.ServiceFQDN(source.GetServiceReadWriteName(), source.Namespace)
	if err != nil {
		return "", fmt.Errorf("resolving blue write Service for replication catch-up: %w", err)
	}
	conn, err := v.connectCluster(ctx, source, host, "postgres")
	if err != nil {
		return "", fmt.Errorf("connecting to blue for replication catch-up: %w", err)
	}
	defer conn.Close(ctx)
	var position string
	if err := queryOne(ctx, conn, &position, `SELECT pg_current_wal_lsn()::text`); err != nil {
		return "", fmt.Errorf("sampling blue WAL position: %w", err)
	}
	return position, nil
}

// verifySourceSlotInventory runs only after initial copy, when PostgreSQL has
// normally removed table-synchronization slots. A lingering sync slot keeps
// the candidate pending; any other extra logical slot breaks the inventory.
func (v *postgresCandidateVerifier) verifySourceSlotInventory(ctx context.Context, source *cnpgv1.Cluster, databases []declaredDatabase, attempt string) (bool, error) {
	host, err := pgconninfo.ServiceFQDN(source.GetServiceReadWriteName(), source.Namespace)
	if err != nil {
		return false, fmt.Errorf("resolving blue write Service for slot inventory: %w", err)
	}
	conn, err := v.connectCluster(ctx, source, host, "postgres")
	if err != nil {
		return false, fmt.Errorf("connecting to blue maintenance database for slot inventory: %w", err)
	}
	actual, queryErr := queryStrings(ctx, conn, `SELECT slot_name || '/' || database FROM pg_replication_slots WHERE slot_type = 'logical' ORDER BY 1`)
	closeErr := conn.Close(ctx)
	if queryErr != nil {
		return false, fmt.Errorf("listing blue logical slots: %w", queryErr)
	}
	if closeErr != nil {
		return false, fmt.Errorf("closing blue maintenance connection for slot inventory: %w", closeErr)
	}
	expected := make(map[string]struct{}, len(databases))
	for _, database := range databases {
		expected[attemptReplicationSlotName(v.logicalName, database.name, attempt)+"/"+database.name] = struct{}{}
	}
	pendingSyncSlot := false
	for _, slot := range actual {
		if _, ok := expected[slot]; ok {
			delete(expected, slot)
			continue
		}
		name, _, _ := strings.Cut(slot, "/")
		if strings.HasPrefix(name, "pg_") && strings.Contains(name, "_sync_") {
			pendingSyncSlot = true
			continue
		}
		return false, fmt.Errorf("%w: blue logical-slot inventory changed after preflight", mvutypes.ErrCandidateInvalid)
	}
	return len(expected) == 0 && !pendingSyncSlot, nil
}

func (v *postgresCandidateVerifier) healthySourcePods(ctx context.Context, source *cnpgv1.Cluster) ([]string, map[string]corev1.Pod, error) {
	return healthyInstancePods(ctx, v.client, source)
}

type replicationIntegrityFailure struct {
	reason string
}

func (e *replicationIntegrityFailure) Error() string { return e.reason }

func (*replicationIntegrityFailure) Unwrap() error { return mvutypes.ErrCandidateInvalid }

const subscriptionApplyErrorsSQL = `SELECT COALESCE((SELECT stats.apply_error_count FROM pg_catalog.pg_stat_subscription_stats stats
  JOIN pg_catalog.pg_subscription sub ON sub.oid = stats.subid WHERE sub.subname = $1), 0)`

func (v *postgresCandidateVerifier) subscriptionState(ctx context.Context, target *cnpgv1.Cluster, replication *platformv1alpha1.BlueGreenDatabaseReplicationStatus, sourceLSN, attempt string) (bool, bool, error) {
	state, err := v.observeSubscription(ctx, target, replication, sourceLSN, attempt)
	return state.running && state.caughtUp, state.copyComplete, err
}

type subscriptionObservation struct {
	running      bool
	caughtUp     bool
	copyComplete bool
}

func (v *postgresCandidateVerifier) observeSubscription(ctx context.Context, target *cnpgv1.Cluster, replication *platformv1alpha1.BlueGreenDatabaseReplicationStatus, sourceLSN, attempt string) (subscriptionObservation, error) {
	database := replication.DatabaseName
	conn, err := v.connectTarget(ctx, target, database)
	if err != nil {
		return subscriptionObservation{}, err
	}
	defer conn.Close(ctx)
	name := subscriptionName(v.logicalName, database)
	slotName := attemptReplicationSlotName(v.logicalName, database, attempt)
	// 0: no live worker; 1: live but behind; 2: live and caught up.
	var progress int64
	if err := queryOne(ctx, conn, &progress, `SELECT COALESCE(MAX(
  CASE WHEN worker.latest_end_lsn >= $3::pg_lsn THEN 2 ELSE 1 END), 0)
  FROM pg_subscription sub
  JOIN pg_stat_subscription worker ON worker.subid = sub.oid
  WHERE sub.subname = $1 AND sub.subenabled AND sub.subfailover AND sub.subslotname = $2
    AND worker.relid IS NULL AND worker.pid IS NOT NULL
`, name, slotName, sourceLSN); err != nil {
		return subscriptionObservation{}, fmt.Errorf("checking green subscription %q: %w", name, err)
	}
	// PostgreSQL exposes an aggregate count, without the error kind. Neither
	// a conflict nor a worker disconnect can be proved harmless from it.
	var applyErrors int64
	if err := queryOne(ctx, conn, &applyErrors, subscriptionApplyErrorsSQL, name); err != nil {
		return subscriptionObservation{}, fmt.Errorf("checking green subscription %q apply errors: %w", name, err)
	}
	if applyErrors > 0 {
		failure := &replicationIntegrityFailure{
			reason: fmt.Sprintf("green subscription %q reported %d apply errors without enough detail to prove replication continuity", name, applyErrors),
		}
		replication.Failure = new(failure.Error())
		replication.SubscriptionHealthy = new(false)
		return subscriptionObservation{}, failure
	}
	var copyComplete bool
	if err := queryOne(ctx, conn, &copyComplete, `SELECT NOT EXISTS (
  SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE c.relkind = 'r' AND c.relpersistence = 'p'
    AND n.nspname NOT IN ('pg_catalog', 'information_schema')
    AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname <> $2
    AND NOT EXISTS (
      SELECT 1 FROM pg_subscription_rel rel JOIN pg_subscription sub ON sub.oid = rel.srsubid
      WHERE sub.subname = $1 AND rel.srrelid = c.oid AND rel.srsubstate = 'r'
    )
)`, name, candidateGuardSchema); err != nil {
		return subscriptionObservation{}, fmt.Errorf("checking initial copy for green subscription %q: %w", name, err)
	}
	return subscriptionObservation{running: progress > 0, caughtUp: progress == 2, copyComplete: copyComplete}, nil
}

func (v *postgresCandidateVerifier) slotState(ctx context.Context, source *cnpgv1.Cluster, replication *platformv1alpha1.BlueGreenDatabaseReplicationStatus, sourceLSN string, healthy []string, pods map[string]corev1.Pod, attempt string) ([]platformv1alpha1.BlueGreenReplicaSlotStatus, bool, error) {
	slots, _, ready, err := v.observeSlots(ctx, source, replication, sourceLSN, healthy, pods, attempt)
	return slots, ready, err
}

func (v *postgresCandidateVerifier) observeSlots(ctx context.Context, source *cnpgv1.Cluster, replication *platformv1alpha1.BlueGreenDatabaseReplicationStatus, sourceLSN string, healthy []string, pods map[string]corev1.Pod, attempt string) ([]platformv1alpha1.BlueGreenReplicaSlotStatus, bool, bool, error) {
	database := replication.DatabaseName
	slotName := attemptReplicationSlotName(v.logicalName, database, attempt)
	result := make([]platformv1alpha1.BlueGreenReplicaSlotStatus, 0, len(healthy))
	standbySlots := make([]string, 0, max(len(healthy)-1, 0))
	for _, instance := range healthy {
		if instance == source.Status.CurrentPrimary {
			continue
		}
		slot := source.GetSlotNameFromInstanceName(instance)
		if slot == "" {
			return result, false, false, fmt.Errorf("%w: source HA replication slots are not enabled", mvutypes.ErrUpgradeFlowPending)
		}
		standbySlots = append(standbySlots, slot)
	}
	ready := true
	slotsHealthy := true
	for _, instance := range healthy {
		pod := pods[instance]
		state, settingsReady, err := v.observeReplicaSlot(ctx, source, pod, database, slotName, sourceLSN, standbySlots)
		replica := platformv1alpha1.BlueGreenReplicaSlotStatus{
			ReplicaName: instance, ReplicaUID: string(pod.UID), SlotName: slotName, VerifiedAt: new(metav1.Now()),
		}
		// A successfully scanned invalidation survives a late cursor or
		// connection error. A failed scan returns no slot observation.
		if state.invalidation != "" && state.invalidation != "missing" {
			failure := &replicationIntegrityFailure{
				reason: fmt.Sprintf("blue logical slot %q on %q is invalidated: %s", slotName, instance, state.invalidation),
			}
			replication.Failure = new(failure.Error())
			replication.SlotHealthy = new(false)
			replica.Valid, replica.Failure = new(false), replication.Failure
			replication.ReplicaSlots = append(result, replica)
			return replication.ReplicaSlots, false, false, failure
		}
		if err != nil {
			return result, false, false, err
		}
		valid := settingsReady && logicalSlotReady(state, instance == source.Status.CurrentPrimary)
		replica.Valid = new(valid)
		if !valid {
			replica.Failure = new(replicaSlotFailure(settingsReady, instance == source.Status.CurrentPrimary))
		}
		result = append(result, replica)
		ready = ready && valid
		slotsHealthy = slotsHealthy && settingsReady && logicalSlotHealthy(state, instance == source.Status.CurrentPrimary)
	}
	return result, slotsHealthy, ready, nil
}

func (v *postgresCandidateVerifier) observeReplicaSlot(ctx context.Context, source *cnpgv1.Cluster, pod corev1.Pod, database, slotName, sourceLSN string, standbySlots []string) (logicalSlotObservation, bool, error) {
	var state logicalSlotObservation
	conn, err := v.connectCluster(ctx, source, pod.Status.PodIP, database)
	if err != nil {
		return state, false, fmt.Errorf("connecting to blue instance %q: %w", pod.Name, err)
	}
	var settingsReady bool
	err = withCutoverConn(ctx, conn, func(conn pginfra.Conn) error {
		settingsReady, err = sourceLogicalSlotSettingsReady(ctx, conn, standbySlots)
		if err == nil {
			state, err = logicalSlotState(ctx, conn, slotName, sourceLSN)
		}
		return err
	})
	if err != nil {
		return state, false, fmt.Errorf("checking blue logical slot %q on %q: %w", slotName, pod.Name, err)
	}
	return state, settingsReady, nil
}

func replicaSlotFailure(settingsReady, primary bool) string {
	if !settingsReady {
		return "source logical-slot synchronization settings have not converged"
	}
	if primary {
		return "primary logical slot is not active, caught up, and failover-enabled"
	}
	return "logical slot is not yet synchronized and caught up on the standby"
}

func sourceLogicalSlotSettingsReady(ctx context.Context, conn pginfra.Conn, standbySlots []string) (bool, error) {
	var ready bool
	err := queryOne(ctx, conn, &ready, `SELECT current_setting('hot_standby_feedback')::boolean
  AND current_setting('sync_replication_slots')::boolean
  AND NOT EXISTS (SELECT 1 FROM pg_settings
    WHERE name IN ('hot_standby_feedback', 'sync_replication_slots', 'synchronized_standby_slots') AND pending_restart)
  AND (pg_is_in_recovery() OR NOT EXISTS (
    SELECT 1 FROM unnest($1::text[]) required(slot_name)
    WHERE NOT (slot_name = ANY (regexp_split_to_array(current_setting('synchronized_standby_slots'), '\s*,\s*')))
  ))`, standbySlots)
	return ready, err
}

type logicalSlotObservation struct {
	active          bool
	confirmed       bool
	failover        bool
	synced          bool
	temporary       bool
	positionCovered bool
	invalidation    string
}

func logicalSlotReady(state logicalSlotObservation, primary bool) bool {
	return state.positionCovered && logicalSlotHealthy(state, primary)
}

func logicalSlotHealthy(state logicalSlotObservation, primary bool) bool {
	if state.invalidation != "" || !state.confirmed || !state.failover || state.temporary {
		return false
	}
	if primary {
		return state.active
	}
	return state.synced
}

func logicalSlotState(ctx context.Context, conn pginfra.Conn, slotName, sourceLSN string) (logicalSlotObservation, error) {
	// On blue's primary, confirmed_flush_lsn is the subscriber's acknowledged
	// position. On a standby, the slot must be synchronized and replay must
	// cover that position without trailing the slot's confirmed LSN.
	rows, err := conn.Query(ctx, `SELECT active, confirmed_flush_lsn IS NOT NULL,
  COALESCE(invalidation_reason, ''), failover, synced, temporary,
  CASE WHEN pg_is_in_recovery() THEN
    COALESCE(pg_last_wal_replay_lsn() >= $2::pg_lsn AND confirmed_flush_lsn <= pg_last_wal_replay_lsn(), false)
  ELSE COALESCE(confirmed_flush_lsn >= $2::pg_lsn, false) END
FROM pg_replication_slots WHERE slot_name = $1 AND slot_type = 'logical'`, slotName, sourceLSN)
	if err != nil {
		return logicalSlotObservation{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return logicalSlotObservation{}, err
		}
		return logicalSlotObservation{invalidation: "missing"}, nil
	}
	var state logicalSlotObservation
	if err := rows.Scan(&state.active, &state.confirmed, &state.invalidation, &state.failover, &state.synced, &state.temporary, &state.positionCovered); err != nil {
		return logicalSlotObservation{}, err
	}
	if rows.Next() {
		return logicalSlotObservation{}, fmt.Errorf("unexpected multiple logical-slot rows for %q", slotName)
	}
	return state, rows.Err()
}

const candidateGuardBody = `
BEGIN
  BEGIN
    IF pg_catalog.pg_replication_origin_session_is_setup() THEN
      RETURN NULL;
    END IF;
  EXCEPTION WHEN insufficient_privilege THEN
    -- An ordinary caller must reach the candidate-write rejection below.
    NULL;
  END;
  RAISE EXCEPTION 'ordinary writes are disabled while this blue/green candidate is synchronizing';
END;
`

func candidateGuardArtifactsExist(ctx context.Context, conn pginfra.Conn) (bool, error) {
	var present bool
	err := queryOne(ctx, conn, &present, `SELECT EXISTS (
  SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1
) OR EXISTS (
  SELECT 1 FROM pg_catalog.pg_trigger WHERE tgname = $2 AND NOT tgisinternal
)`, candidateGuardSchema, candidateGuardTrigger)
	return present, err
}

func installCandidateDMLGuards(ctx context.Context, conn pginfra.Conn) error {
	tables, err := candidateTables(ctx, conn)
	if err != nil {
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	guardSchema := pginfra.QuoteIdentifier(candidateGuardSchema)
	guardFunction := pginfra.QuoteIdentifier(candidateGuardFunction)
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+guardSchema); err != nil {
		return err
	}
	functionSQL := fmt.Sprintf("CREATE FUNCTION %s.%s() RETURNS trigger LANGUAGE plpgsql AS $guard$%s$guard$", guardSchema, guardFunction, candidateGuardBody)
	if _, err := tx.Exec(ctx, functionSQL); err != nil {
		return err
	}
	for _, table := range tables {
		triggerSQL := fmt.Sprintf("CREATE TRIGGER %s BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON %s.%s FOR EACH STATEMENT EXECUTE FUNCTION %s.%s()",
			pginfra.QuoteIdentifier(candidateGuardTrigger), pginfra.QuoteIdentifier(table.schema), pginfra.QuoteIdentifier(table.name), guardSchema, guardFunction)
		if _, err := tx.Exec(ctx, triggerSQL); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Once the installation receipt is persisted, reconciliation must only read
// guards. Repairing a missing guard would hide any ordinary write made while
// it was absent, which logical replication cannot detect.
func verifyCandidateDMLGuards(ctx context.Context, conn pginfra.Conn) error {
	var functionValid bool
	if err := queryOne(ctx, conn, &functionValid, `SELECT COALESCE((
  SELECT language.lanname = 'plpgsql' AND function.prokind = 'f'
    AND function.prorettype = 'pg_catalog.trigger'::regtype
    AND function.pronargs = 0 AND NOT function.prosecdef
    AND function.proconfig IS NULL AND function.prosrc = $3
  FROM pg_catalog.pg_proc function
  JOIN pg_catalog.pg_namespace schema ON schema.oid = function.pronamespace
  JOIN pg_catalog.pg_language language ON language.oid = function.prolang
  WHERE schema.nspname = $1 AND function.proname = $2 AND function.pronargs = 0
), false)`, candidateGuardSchema, candidateGuardFunction, candidateGuardBody); err != nil {
		return err
	}
	if !functionValid {
		return fmt.Errorf("%w: green DML guard function is missing or changed", mvutypes.ErrCandidateInvalid)
	}
	tables, err := candidateTables(ctx, conn)
	if err != nil {
		return err
	}
	for _, table := range tables {
		installed, err := candidateGuardInstalled(ctx, conn, table.schema, table.name)
		if err != nil {
			return err
		}
		if !installed {
			return fmt.Errorf("%w: green DML guard on %s.%s is missing", mvutypes.ErrCandidateInvalid, table.schema, table.name)
		}
	}
	return nil
}

type candidateTable struct{ schema, name string }

func candidateTables(ctx context.Context, conn pginfra.Conn) ([]candidateTable, error) {
	rows, err := conn.Query(ctx, `SELECT n.nspname, c.relname
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%'
  AND n.nspname <> $1
ORDER BY n.nspname, c.relname`, candidateGuardSchema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []candidateTable
	for rows.Next() {
		var table candidateTable
		if err := rows.Scan(&table.schema, &table.name); err != nil {
			return nil, err
		}
		tables = append(tables, table)
	}
	return tables, rows.Err()
}

func candidateGuardInstalled(ctx context.Context, conn pginfra.Conn, schema, table string) (bool, error) {
	var state string
	err := queryOne(ctx, conn, &state, `WITH named AS (
  SELECT trigger.tgtype, trigger.tgenabled, trigger.tgqual, trigger.tgattr, trigger.tgnargs,
         function_schema.nspname AS function_schema, function.proname AS function_name
  FROM pg_catalog.pg_trigger trigger
  JOIN pg_catalog.pg_class relation ON relation.oid = trigger.tgrelid
  JOIN pg_catalog.pg_namespace relation_schema ON relation_schema.oid = relation.relnamespace
  JOIN pg_catalog.pg_proc function ON function.oid = trigger.tgfoid
  JOIN pg_catalog.pg_namespace function_schema ON function_schema.oid = function.pronamespace
  WHERE NOT trigger.tgisinternal
    AND relation_schema.nspname = $1 AND relation.relname = $2
    AND trigger.tgname = $3
)
SELECT CASE
  WHEN NOT EXISTS (SELECT 1 FROM named) THEN 'missing'
  WHEN EXISTS (SELECT 1 FROM named WHERE tgtype = 62 AND tgenabled IN ('O', 'A')
    AND tgqual IS NULL AND pg_catalog.cardinality(tgattr) = 0 AND tgnargs = 0
    AND function_schema = $4 AND function_name = $5) THEN 'valid'
  ELSE 'invalid'
END`, schema, table, candidateGuardTrigger, candidateGuardSchema, candidateGuardFunction)
	if err != nil {
		return false, err
	}
	if state == "invalid" {
		return false, fmt.Errorf("%w: candidate DML guard on %s.%s was altered or disabled", mvutypes.ErrCandidateInvalid, schema, table)
	}
	if state != "valid" && state != "missing" {
		return false, fmt.Errorf("%w: unexpected candidate DML guard state %q on %s.%s", mvutypes.ErrCandidateInvalid, state, schema, table)
	}
	return state == "valid", nil
}
