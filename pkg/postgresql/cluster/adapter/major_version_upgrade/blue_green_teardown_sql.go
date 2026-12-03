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
	"maps"
	"slices"
	"strings"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	pginfra "github.com/splunk/splunk-operator/pkg/postgresql/shared/infrastructure/postgres"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	teardownRoleSQL = `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)`
	// Attempt roles create nothing; DROP OWNED would delete foreign objects.
	teardownRoleOwnsSQL = `SELECT EXISTS (
  SELECT 1 FROM pg_catalog.pg_shdepend d JOIN pg_catalog.pg_roles r ON r.oid = d.refobjid
  WHERE r.rolname = $1 AND d.deptype = 'o'
    AND d.dbid IN (0, (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())))`
)

type environmentConnector func(ctx context.Context, cluster *cnpgv1.Cluster, host, database string) (pginfra.Conn, error)

// postgresTeardownSQL connects as blue's superuser.
type postgresTeardownSQL struct {
	client     client.Client
	connect    environmentConnector
	connectPod func(context.Context, *cnpgv1.Cluster, corev1.Pod, string) (pginfra.Conn, error)
}

func newPostgresTeardownSQL(c client.Client, logicalName string, owner *platformv1alpha1.PostgresCluster) *postgresTeardownSQL {
	v := newPostgresCandidateVerifier(c, logicalName, owner)
	s := &postgresTeardownSQL{client: c, connectPod: func(ctx context.Context, cluster *cnpgv1.Cluster, pod corev1.Pod, database string) (pginfra.Conn, error) {
		return connectTeardownInstance(ctx, c, owner, cluster, pod, database, v.connectCluster)
	}}
	s.connect = func(ctx context.Context, cluster *cnpgv1.Cluster, host, database string) (pginfra.Conn, error) {
		_, pods, err := retainedInstancePods(ctx, c, cluster)
		if err != nil {
			return nil, err
		}
		service, err := pgconninfo.ServiceFQDN(cluster.GetServiceReadWriteName(), cluster.Namespace)
		if err != nil {
			return nil, err
		}
		for _, pod := range pods {
			if host == service && pod.Name == cluster.Status.CurrentPrimary || host == pod.Status.PodIP {
				return s.connectPod(ctx, cluster, pod, database)
			}
		}
		return nil, fmt.Errorf("%w: teardown SQL has no owned instance for %q", mvutypes.ErrUpgradeFlowFailed, host)
	}
	return s
}

func connectTeardownInstance(ctx context.Context, c client.Client, owner *platformv1alpha1.PostgresCluster, cluster *cnpgv1.Cluster, target corev1.Pod, database string, connect environmentConnector) (pginfra.Conn, error) {
	if err := verifyTeardownInstance(ctx, c, owner, cluster, target); err != nil {
		return nil, err
	}
	conn, err := connect(ctx, cluster, target.Status.PodIP, database)
	if err != nil && !missingTeardownDatabase(err) {
		return nil, err
	}
	if identityErr := verifyTeardownInstance(ctx, c, owner, cluster, target); identityErr != nil {
		if conn != nil {
			identityErr = errors.Join(identityErr, conn.Close(ctx))
		}
		return nil, identityErr
	}
	return conn, err
}

// Check the caller's original snapshot, never resolve a replacement by its IP.
func verifyTeardownInstance(ctx context.Context, c client.Client, owner *platformv1alpha1.PostgresCluster, cluster *cnpgv1.Cluster, target corev1.Pod) error {
	liveCluster, livePod := &cnpgv1.Cluster{}, &corev1.Pod{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), liveCluster); err != nil {
		return err
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(&target), livePod); err != nil {
		return err
	}
	if target.UID == "" || target.Status.PodIP == "" || liveCluster.UID != cluster.UID || !finalizationOwns(owner, liveCluster) || livePod.UID != target.UID || !metav1.IsControlledBy(livePod, cluster) || livePod.Status.PodIP != target.Status.PodIP {
		return fmt.Errorf("%w: teardown SQL environment or instance was replaced", mvutypes.ErrUpgradeFlowFailed)
	}
	return nil
}

// StopReplication prevents retained green subscriptions from reconnecting,
// then terminates sessions using that attempt-only role. This includes copy
// workers that have not created or acquired their synchronization slot yet.
func (s *postgresTeardownSQL) StopReplication(ctx context.Context, source *cnpgv1.Cluster, role string, slots []string) error {
	return s.withConn(ctx, source, "", "postgres", func(conn pginfra.Conn) error {
		exists, err := roleExists(ctx, conn, role)
		if err != nil {
			return err
		}
		if exists {
			if _, err := conn.Exec(ctx, "ALTER ROLE "+pginfra.QuoteIdentifier(role)+" NOLOGIN"); err != nil {
				return err
			}
		}
		var foreign bool
		if err := queryOne(ctx, conn, &foreign, teardownForeignConsumerSQL, slots, role); err != nil {
			return err
		}
		if foreign {
			return fmt.Errorf("%w: attempt slot is used by another role", mvutypes.ErrUpgradeFlowFailed)
		}
		var stopped bool
		if err := queryOne(ctx, conn, &stopped, teardownStopConsumersSQL, role); err != nil {
			return err
		}
		if !stopped {
			return fmt.Errorf("%w: waiting for attempt replication consumers to stop", mvutypes.ErrUpgradeFlowPending)
		}
		var remaining int64
		if err := queryOne(ctx, conn, &remaining, teardownConsumerCountSQL, role); err != nil {
			return err
		}
		if remaining != 0 {
			return fmt.Errorf("%w: waiting for attempt replication sessions to exit", mvutypes.ErrUpgradeFlowPending)
		}
		return nil
	})
}

const teardownForeignConsumerSQL = `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_replication_slots s JOIN pg_catalog.pg_stat_activity a ON a.pid = s.active_pid WHERE s.slot_name = ANY($1::text[]) AND a.usename <> $2)`
const teardownStopConsumersSQL = `SELECT COALESCE(bool_and(pg_catalog.pg_terminate_backend(pid)), true) FROM pg_catalog.pg_stat_activity WHERE usename = $1 AND pid <> pg_catalog.pg_backend_pid()`
const teardownConsumerCountSQL = `SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE usename = $1 AND pid <> pg_catalog.pg_backend_pid()`

// Green is a dedicated, attempt-owned subscriber. Its system identifier,
// together with the frozen source database and pgoutput plugin, distinguishes
// its initial-copy slots from other subscribers and unrelated slot types.
const teardownSyncSlotsSQL = `SELECT slot_name FROM pg_catalog.pg_replication_slots WHERE slot_type = 'logical' AND plugin = 'pgoutput' AND database = ANY($1::text[]) AND slot_name ~ '^pg_[0-9]+_sync_[0-9]+_[0-9]+$'`

func sourceSlotNames(ctx context.Context, conn pginfra.Conn, inventory teardownSlotInventory, standby bool) ([]string, error) {
	names := slices.Clone(inventory.names)
	if len(inventory.databases) == 0 {
		return names, nil
	}
	syncSlots, err := queryStrings(ctx, conn, teardownSyncSlotsSQL, inventory.databases)
	if err != nil {
		return nil, err
	}
	if len(syncSlots) > 0 && inventory.systemID == "" {
		return nil, fmt.Errorf("%w: synchronization slots remain without a proved subscriber identity", mvutypes.ErrUpgradeFlowFailed)
	}
	for _, slot := range syncSlots {
		if standby && !inventory.subscriberKnown {
			return nil, fmt.Errorf("%w: standby table-copy slot %q has no verified live subscriber identity; keep it for PostgreSQL-owner inspection", mvutypes.ErrUpgradeFlowFailed, slot)
		}
		if slot[strings.LastIndexByte(slot, '_')+1:] == inventory.systemID {
			names = append(names, slot)
		}
	}
	return names, nil
}

// RemovePublications checks the frozen preflight inventory after every CR is
// gone, including SQL created before its first successful status write.
func (s *postgresTeardownSQL) RemovePublications(ctx context.Context, source *cnpgv1.Cluster, logicalName string, databases []string) error {
	for _, database := range databases {
		if err := s.withConn(ctx, source, "", database, func(conn pginfra.Conn) error {
			_, err := conn.Exec(ctx, "DROP PUBLICATION IF EXISTS "+pginfra.QuoteIdentifier(publicationName(logicalName, database)))
			return err
		}); err != nil && !missingTeardownDatabase(err) {
			return fmt.Errorf("removing attempt publication in %q: %w", database, err)
		}
	}
	return nil
}

// Only an unambiguous invalid-catalog response proves database absence. In
// particular, joined connection errors must not hide auth or network errors.
func missingTeardownDatabase(err error) bool {
	return allCutoverErrorLeaves(err, func(cause error) bool {
		pgErr, ok := cause.(interface{ SQLState() string })
		return ok && pgErr.SQLState() == "3D000"
	})
}

// withConn owns the connection lifecycle, including close errors. An empty
// host targets the environment's read-write Service.
func (s *postgresTeardownSQL) withConn(ctx context.Context, cluster *cnpgv1.Cluster, host, database string, action func(pginfra.Conn) error) error {
	if host == "" {
		var err error
		if host, err = pgconninfo.ServiceFQDN(cluster.GetServiceReadWriteName(), cluster.Namespace); err != nil {
			return err
		}
	}
	conn, err := s.connect(ctx, cluster, host, database)
	if err != nil {
		return err
	}
	return withCutoverConn(ctx, conn, action)
}

func (s *postgresTeardownSQL) withPodConn(ctx context.Context, cluster *cnpgv1.Cluster, pod corev1.Pod, database string, action func(pginfra.Conn) error) error {
	conn, err := s.connectPod(ctx, cluster, pod, database)
	if err != nil {
		return err
	}
	return withCutoverConn(ctx, conn, action)
}

const teardownSourceSlotsSQL = `SELECT slot_name, COALESCE(database,''), slot_type, COALESCE(plugin,''), active, synced, temporary, failover
FROM pg_catalog.pg_replication_slots WHERE slot_name=ANY($1::text[]) ORDER BY slot_name`

const teardownPublisherStoppedSQL = `SELECT NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname=$1 AND rolcanlogin)
AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity WHERE usename=$1 AND pid<>pg_catalog.pg_backend_pid())`

// A slot-sync cycle holds its local virtual transaction from before reading
// the primary through applying that list. Drain transactions sampled AFTER
// primary cleanup before proving standby absence; a second scan alone races it.
const teardownSyncTransactionsSQL = `SELECT locks.virtualxid::text FROM pg_catalog.pg_locks locks JOIN pg_catalog.pg_stat_activity activity USING (pid)
WHERE locktype='virtualxid' AND mode='ExclusiveLock' AND granted AND pid<>pg_catalog.pg_backend_pid()
AND activity.backend_type='slotsync worker'`
const teardownSyncDrainedSQL = `SELECT NOT EXISTS (SELECT 1 FROM pg_catalog.pg_locks
WHERE locktype='virtualxid' AND mode='ExclusiveLock' AND granted AND virtualxid::text=ANY($1::text[]))`

func waitSourceSlotSync(ctx context.Context, conn pginfra.Conn) error {
	transactions, err := queryStrings(ctx, conn, teardownSyncTransactionsSQL)
	if err != nil || len(transactions) == 0 {
		return err
	}
	err = wait.PollUntilContextTimeout(ctx, 20*time.Millisecond, time.Second, true, func(ctx context.Context) (bool, error) {
		var drained bool
		err := queryOne(ctx, conn, &drained, teardownSyncDrainedSQL, transactions)
		return drained, err
	})
	if err != nil {
		return fmt.Errorf("%w: waiting for source slot synchronization: %w", mvutypes.ErrUpgradeFlowPending, err)
	}
	return nil
}

// Recheck identity and safety at the mutation, including a role change or WAL
// replay after observation. PostgreSQL also rejects active slots and
// synchronized slots on standbys.
const teardownDropSourceSlotSQL = `SELECT pg_catalog.pg_drop_replication_slot(slot_name)
FROM pg_catalog.pg_replication_slots WHERE slot_name=$1 AND database=$2 AND slot_type='logical' AND plugin='pgoutput'
AND ($3 OR $5) AND NOT active AND NOT temporary AND (NOT pg_catalog.pg_is_in_recovery() OR (NOT synced AND CASE WHEN $3 THEN $5 ELSE failover END))
AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname=$4 AND rolcanlogin)
AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity WHERE usename=$4 AND pid<>pg_catalog.pg_backend_pid())`

type teardownSourceSlot struct {
	name, database, kind, plugin        string
	active, synced, temporary, failover bool
}

// RemoveSourceSlots verifies every addressable owned instance, including a
// demoted primary omitted from healthy status. A local standby slot is not a
// synchronized copy: cancellation must retire it itself after publisher shutdown.
func (s *postgresTeardownSQL) RemoveSourceSlots(ctx context.Context, source *cnpgv1.Cluster, inventory teardownSlotInventory) (bool, error) {
	if len(inventory.names) == 0 && len(inventory.databases) == 0 {
		return true, nil
	}
	names, pods, err := retainedInstancePods(ctx, s.client, source)
	if err != nil {
		return false, err
	}
	_, removeErr := s.sourceSlotPass(ctx, source, names, pods, inventory, true)
	primaries, checkErr := s.sourceSlotPass(ctx, source, names, pods, inventory, false)
	if primaries != 1 {
		checkErr = errors.Join(checkErr, fmt.Errorf("%w: source slot retirement requires one observed primary; found %d", mvutypes.ErrUpgradeFlowPending, primaries))
	}
	_, current, rosterErr := retainedInstancePods(ctx, s.client, source)
	if rosterErr == nil && !maps.EqualFunc(pods, current, func(before, after corev1.Pod) bool {
		return before.UID == after.UID && before.Status.PodIP == after.Status.PodIP
	}) {
		rosterErr = fmt.Errorf("%w: source instance inventory changed during slot retirement; inspect the current instances again", mvutypes.ErrUpgradeFlowPending)
	}
	err = errors.Join(removeErr, checkErr, rosterErr)
	return err == nil, err
}

// The second pass runs after every primary mutation and discovers copy slots again.
func (s *postgresTeardownSQL) sourceSlotPass(ctx context.Context, source *cnpgv1.Cluster, names []string, pods map[string]corev1.Pod, inventory teardownSlotInventory, remove bool) (int, error) {
	primaries := 0
	var blocked []error
	for _, name := range names {
		pod := pods[name]
		err := s.withPodConn(ctx, source, pod, "postgres", func(conn pginfra.Conn) error {
			var standby bool
			if err := queryOne(ctx, conn, &standby, `SELECT pg_catalog.pg_is_in_recovery()`); err != nil {
				return err
			}
			if !standby {
				primaries++
			}
			if remove {
				return removeInstanceSourceSlots(ctx, conn, inventory, standby)
			}
			return sourceSlotsAbsent(ctx, conn, inventory, standby)
		})
		if err != nil {
			blocked = append(blocked, fmt.Errorf("source instance %q: %w", name, err))
		}
	}
	return primaries, errors.Join(blocked...)
}

func readSourceSlots(ctx context.Context, conn pginfra.Conn, names []string) ([]teardownSourceSlot, error) {
	rows, err := conn.Query(ctx, teardownSourceSlotsSQL, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var slots []teardownSourceSlot
	for rows.Next() {
		var slot teardownSourceSlot
		if err := rows.Scan(&slot.name, &slot.database, &slot.kind, &slot.plugin, &slot.active, &slot.synced, &slot.temporary, &slot.failover); err != nil {
			return nil, err
		}
		slots = append(slots, slot)
	}
	return slots, rows.Err()
}

func removeInstanceSourceSlots(ctx context.Context, conn pginfra.Conn, inventory teardownSlotInventory, standby bool) error {
	names, err := sourceSlotNames(ctx, conn, inventory, standby)
	if err != nil {
		return err
	}
	slots, err := readSourceSlots(ctx, conn, names)
	if err != nil {
		return err
	}
	for _, slot := range slots {
		if err := removeSourceSlot(ctx, conn, inventory, slot, standby); err != nil {
			return err
		}
	}
	return nil // The final pass verifies absence after every primary was cleaned.
}

func removeSourceSlot(ctx context.Context, conn pginfra.Conn, inventory teardownSlotInventory, slot teardownSourceSlot, standby bool) error {
	index := slices.Index(inventory.names, slot.name)
	copySlot := index < 0
	validDatabase := slices.Contains(inventory.databases, slot.database)
	if !copySlot {
		validDatabase = index < len(inventory.databases) && inventory.databases[index] == slot.database
	}
	if slot.kind != "logical" || slot.plugin != "pgoutput" || !validDatabase || inventory.role == "" {
		return fmt.Errorf("%w: slot %q in database %q differs from the recorded replication inventory", mvutypes.ErrUpgradeFlowFailed, slot.name, slot.database)
	}
	if !copySlot && !inventory.attemptScoped {
		return fmt.Errorf("%w: legacy slot %q has no attempt identity; have the PostgreSQL owner verify and retire only this obsolete slot, then cancellation resumes", mvutypes.ErrUpgradeFlowFailed, slot.name)
	}
	if slot.active || slot.temporary || standby && (slot.synced || !slot.failover && !copySlot) {
		return nil
	}
	var stopped bool
	if err := queryOne(ctx, conn, &stopped, teardownPublisherStoppedSQL, inventory.role); err != nil {
		return err
	}
	if !stopped {
		return fmt.Errorf("%w: slot %q in database %q is waiting for publisher %q LOGIN disable and session shutdown to be observed", mvutypes.ErrUpgradeFlowPending, slot.name, slot.database, inventory.role)
	}
	owned := inventory.attemptScoped
	if copySlot {
		owned = inventory.subscriberKnown
	}
	if _, err := conn.Exec(ctx, teardownDropSourceSlotSQL, slot.name, slot.database, copySlot, inventory.role, owned); err != nil {
		return fmt.Errorf("dropping slot %q in database %q: %w", slot.name, slot.database, err)
	}
	return nil
}

func sourceSlotsAbsent(ctx context.Context, conn pginfra.Conn, inventory teardownSlotInventory, standby bool) error {
	if standby {
		if err := waitSourceSlotSync(ctx, conn); err != nil {
			return err
		}
	}
	names, err := sourceSlotNames(ctx, conn, inventory, standby)
	if err != nil {
		return err
	}
	remaining, err := readSourceSlots(ctx, conn, names)
	if err != nil {
		return err
	}
	if len(remaining) > 0 {
		slot := remaining[0]
		return fmt.Errorf("%w: slot %q in database %q remains (standby=%t active=%t synced=%t temporary=%t failover=%t); waiting for safe retirement or PostgreSQL slot synchronization", mvutypes.ErrUpgradeFlowPending,
			slot.name, slot.database, standby, slot.active, slot.synced, slot.temporary, slot.failover)
	}
	return nil
}

// DropAttemptRoles drops the control helpers and reserved schema, revokes the
// roles' privileges in every database, then drops the roles.
func (s *postgresTeardownSQL) DropAttemptRoles(ctx context.Context, cluster *cnpgv1.Cluster, databases, roles []string) error {
	names := append([]string{"postgres"}, databases...)
	slices.Sort(names)
	for _, database := range slices.Compact(names) {
		if err := s.withConn(ctx, cluster, "", database, func(conn pginfra.Conn) error {
			return revokeInDatabase(ctx, conn, roles)
		}); err != nil {
			if missingTeardownDatabase(err) {
				continue
			}
			return fmt.Errorf("removing attempt roles in %q: %w", database, err)
		}
	}
	return s.withConn(ctx, cluster, "", "postgres", func(conn pginfra.Conn) error {
		for _, role := range roles {
			exists, err := roleExists(ctx, conn, role)
			if err != nil {
				return err
			}
			if !exists {
				continue
			}
			if _, err := conn.Exec(ctx, "DROP ROLE "+pginfra.QuoteIdentifier(role)); err != nil {
				return fmt.Errorf("dropping attempt role %q: %w", role, err)
			}
		}
		return nil
	})
}

// revokeInDatabase drops the control helpers and the attempt roles'
// privileges. RESTRICT fails closed on objects the workflow did not create.
func revokeInDatabase(ctx context.Context, conn pginfra.Conn, roles []string) error {
	schema := pginfra.QuoteIdentifier(candidateGuardSchema)
	for _, helper := range cutoverHelpers(cutoverIdentity{}, "") {
		if _, err := conn.Exec(ctx, "DROP FUNCTION IF EXISTS "+schema+"."+pginfra.QuoteIdentifier(helper.name)+"()"); err != nil {
			return err
		}
	}
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" RESTRICT"); err != nil {
		return err
	}
	for _, role := range roles {
		exists, err := roleExists(ctx, conn, role)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		var owns bool
		if err := queryOne(ctx, conn, &owns, teardownRoleOwnsSQL, role); err != nil {
			return err
		}
		if owns {
			return fmt.Errorf("%w: attempt role %q owns objects the workflow did not create", mvutypes.ErrUpgradeFlowFailed, role)
		}
		if _, err := conn.Exec(ctx, "DROP OWNED BY "+pginfra.QuoteIdentifier(role)); err != nil {
			return err
		}
	}
	return nil
}

// DatabaseExists distinguishes confirmed absence from a failed connection to
// a database whose publication controller cannot finish its apply operation.
func (s *postgresTeardownSQL) DatabaseExists(ctx context.Context, source *cnpgv1.Cluster, database string) (bool, error) {
	var exists bool
	err := s.withConn(ctx, source, "", "postgres", func(conn pginfra.Conn) error {
		return queryOne(ctx, conn, &exists, teardownDatabaseExistsSQL, database)
	})
	return exists, err
}

const teardownDatabaseExistsSQL = `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_database WHERE datname = $1)`

func roleExists(ctx context.Context, conn pginfra.Conn, role string) (bool, error) {
	var exists bool
	err := queryOne(ctx, conn, &exists, teardownRoleSQL, role)
	return exists, err
}
