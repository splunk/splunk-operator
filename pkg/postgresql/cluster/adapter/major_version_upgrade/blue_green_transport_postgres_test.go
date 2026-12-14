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
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	pginfra "github.com/splunk/splunk-operator/pkg/postgresql/shared/infrastructure/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const transportAcknowledged = "1=ack-1,2=ack-2,3=ack-3"

// Explicit opt-ins own disposable containers and never use existing databases.
func TestBlueGreenTransportPolicyAgainstPostgres(t *testing.T) {
	sourceImage := os.Getenv("SPLUNK_OPERATOR_TEST_REPLICATION_SOURCE_IMAGE")
	targetImage := os.Getenv("SPLUNK_OPERATOR_TEST_REPLICATION_TARGET_IMAGE")
	if sourceImage == "" || targetImage == "" {
		t.Skip("set SPLUNK_OPERATOR_TEST_REPLICATION_SOURCE_IMAGE and SPLUNK_OPERATOR_TEST_REPLICATION_TARGET_IMAGE to cached PostgreSQL 17/18 images")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	blue, green := transportPostgresPair(t, ctx, sourceImage, targetImage)
	t.Run("cancelled short lag remains reusable", func(t *testing.T) {
		f := newTransportScenario(t, ctx, blue, green)
		release := f.lockGreen()
		f.write(2)
		// Bound this blocked observation below the transport timeout. A
		// cancelled observation cannot certify readiness or require a rebuild;
		// releasing the short lock must still let this candidate be reused.
		check, stop := context.WithTimeout(ctx, 250*time.Millisecond)
		ready, err := f.verify(check)
		stop()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.False(t, ready, "lag must block readiness")
		f.write(3)
		release()
		f.finish(transportAcknowledged, false)
	})
	t.Run("one verification catches up while blue keeps receiving writes", func(t *testing.T) {
		f := newTransportScenario(t, ctx, blue, green)
		release := f.lockGreen()
		f.write(2)
		// Discard setup observations before starting the single call under test.
		for len(f.lagObserved) > 0 {
			<-f.lagObserved
		}
		check, stop := context.WithTimeout(ctx, 20*time.Second)
		type result struct {
			ready bool
			err   error
		}
		finished := make(chan result, 1)
		var workers sync.WaitGroup
		workers.Go(func() {
			ready, err := f.verify(check)
			finished <- result{ready: ready, err: err}
		})
		defer func() {
			stop()
			workers.Wait() // join before fixture cleanup, even on assertion failure
		}()
		select {
		case <-f.lagObserved:
		case outcome := <-finished:
			t.Fatalf("verification returned before the blocked row caught up: %+v", outcome)
		case <-check.Done():
			t.Fatal(check.Err())
		}
		f.write(3) // acknowledged after the fixed WAL sample
		release()
		want := []string{"1=ack-1", "2=ack-2", "3=ack-3"}
		writes := time.NewTicker(100 * time.Millisecond)
		defer writes.Stop()
		for {
			select {
			case outcome := <-finished:
				require.NoError(t, outcome.err)
				require.True(t, outcome.ready, "the same call must wait out ordinary feedback lag")
				expected := strings.Join(want, ",")
				require.Equal(t, expected, f.contents(ctx, f.blue))
				f.awaitContents(expected)
				f.assertGuarded()
				return
			case <-writes.C:
				id := len(want) + 1
				f.write(id)
				want = append(want, fmt.Sprintf("%d=ack-%d", id, id))
			case <-check.Done():
				t.Fatal(check.Err())
			}
		}
	})
	t.Run("sender timeout", func(t *testing.T) {
		f := newTransportScenario(t, ctx, blue, green)
		sender := f.sender()
		release := f.lockGreen()
		f.write(2)
		transportPoll(t, ctx, func(poll context.Context) bool {
			logs, err := transportDocker(poll, "logs", blue.id)
			require.NoError(t, err)
			for _, line := range strings.Split(logs, "\n") {
				if strings.Contains(line, fmt.Sprintf("[%d]", sender)) && strings.Contains(line, "terminating walsender process due to replication timeout") {
					t.Logf("original sender timeout: %s", line)
					return true
				}
			}
			return false
		})
		f.write(3)
		release()
		f.awaitReplacement(sender)
		f.finish(transportAcknowledged, true)
	})
	t.Run("publisher reconnect", func(t *testing.T) {
		f := newTransportScenario(t, ctx, blue, green)
		sender := f.sender()
		f.write(2)
		var terminated bool
		require.NoError(t, f.blue.QueryRow(ctx, "SELECT pg_terminate_backend($1)", sender).Scan(&terminated))
		require.True(t, terminated)
		f.write(3)
		f.awaitReplacement(sender)
		f.finish(transportAcknowledged, true)
	})
	t.Run("apply conflict", func(t *testing.T) {
		f := newTransportScenario(t, ctx, blue, green)
		// Privileged fault injection bypasses, but never removes, the guard.
		_, err := f.green.Exec(ctx, "SET session_replication_role=replica; INSERT INTO public.orders VALUES (2,'injected-conflict'); RESET session_replication_role")
		require.NoError(t, err)
		f.write(2, 3)
		transportPoll(t, ctx, func(poll context.Context) bool {
			var conflicts int64
			require.NoError(t, f.green.QueryRow(poll, "SELECT confl_insert_exists FROM pg_catalog.pg_stat_subscription_stats WHERE subname=$1", f.sub).Scan(&conflicts))
			return conflicts > 0
		})
		f.finish("1=ack-1,2=injected-conflict", true)
	})
}

// Poll synchronously: callbacks can use require and cannot outlive cleanup.
func transportPoll(t *testing.T, ctx context.Context, check func(context.Context) bool) {
	t.Helper()
	poll, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for !check(poll) {
		select {
		case <-poll.Done():
			require.NoError(t, poll.Err(), "transport observation deadline")
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type transportScenario struct {
	t           *testing.T
	ctx         context.Context
	blue, green *pgx.Conn
	sub         string
	verify      func(context.Context) (bool, error)
	lagObserved chan struct{}
}

func newTransportScenario(t *testing.T, ctx context.Context, blue, green transportPostgres) *transportScenario {
	t.Helper()
	database := fmt.Sprintf("bg_transport_%d", time.Now().UnixNano())
	const attempt = "s2-transport-test"
	connect := func(server transportPostgres) *pgx.Conn {
		admin, err := server.connect(ctx, "postgres")
		require.NoError(t, err)
		_, err = admin.Exec(ctx, "CREATE DATABASE "+pginfra.QuoteIdentifier(database))
		require.NoError(t, admin.Close(ctx))
		require.NoError(t, err)
		conn, err := server.connect(ctx, database)
		require.NoError(t, err)
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			assert.NoError(t, conn.Close(cleanup))
		})
		_, err = conn.Exec(ctx, "CREATE TABLE public.orders (id integer PRIMARY KEY, payload text NOT NULL)")
		require.NoError(t, err)
		return conn
	}
	f := &transportScenario{t: t, ctx: ctx, blue: connect(blue), green: connect(green), sub: subscriptionName("orders", database)}
	pub := publicationName("orders", database)
	_, err := f.blue.Exec(ctx, "CREATE PUBLICATION "+pginfra.QuoteIdentifier(pub)+" FOR TABLE public.orders")
	require.NoError(t, err)
	connection := "host=blue user=postgres dbname=" + database + " application_name=" + f.sub
	_, err = f.green.Exec(ctx, "CREATE SUBSCRIPTION "+pginfra.QuoteIdentifier(f.sub)+" CONNECTION "+quoteSQLStringLiteral(connection)+" PUBLICATION "+pginfra.QuoteIdentifier(pub)+" WITH (failover=true, slot_name="+quoteSQLStringLiteral(attemptReplicationSlotName("orders", database, attempt))+")")
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		_, err := f.green.Exec(cleanup, "DROP SUBSCRIPTION "+pginfra.QuoteIdentifier(f.sub))
		assert.NoError(t, err)
	})
	require.NoError(t, installCandidateDMLGuards(ctx, livePreflightSQLConn{Conn: f.green}))
	f.lagObserved = make(chan struct{}, 1)
	f.verify = transportReplicationVerifier(t, blue, green, database, attempt, f.lagObserved)
	f.write(1)
	f.awaitContents("1=ack-1")
	transportPoll(t, ctx, func(poll context.Context) bool {
		ready, err := f.verify(poll)
		require.NoError(t, err)
		return ready
	})
	return f
}

func (f *transportScenario) write(ids ...int) {
	f.t.Helper()
	for _, id := range ids {
		_, err := f.blue.Exec(f.ctx, "INSERT INTO public.orders VALUES ($1,$2)", id, fmt.Sprintf("ack-%d", id))
		require.NoError(f.t, err, "blue must remain writable through the injected failure")
		f.t.Logf("blue acknowledged id=%d payload=ack-%d at %s", id, id, time.Now().UTC().Format(time.RFC3339Nano))
	}
}

func (f *transportScenario) contents(ctx context.Context, conn *pgx.Conn) string {
	f.t.Helper()
	var result string
	require.NoError(f.t, conn.QueryRow(ctx, "SELECT COALESCE(string_agg(id::text || '=' || payload, ',' ORDER BY id), '') FROM public.orders").Scan(&result))
	return result
}

func (f *transportScenario) awaitContents(want string) {
	f.t.Helper()
	transportPoll(f.t, f.ctx, func(poll context.Context) bool { return f.contents(poll, f.green) == want })
}

func (f *transportScenario) lockGreen() func() {
	f.t.Helper()
	tx, err := f.green.Begin(f.ctx)
	require.NoError(f.t, err)
	f.t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), 5*time.Second)
		defer cancel()
		err := tx.Rollback(cleanup)
		if !errors.Is(err, pgx.ErrTxClosed) {
			assert.NoError(f.t, err)
		}
	})
	_, err = tx.Exec(f.ctx, "LOCK TABLE public.orders IN ACCESS EXCLUSIVE MODE")
	require.NoError(f.t, err)
	return func() { require.NoError(f.t, tx.Commit(f.ctx)) }
}

func (f *transportScenario) sender() int {
	f.t.Helper()
	var sender int
	require.NoError(f.t, f.blue.QueryRow(f.ctx, "SELECT pid FROM pg_stat_replication WHERE application_name=$1", f.sub).Scan(&sender))
	return sender
}

func (f *transportScenario) awaitReplacement(original int) {
	f.t.Helper()
	transportPoll(f.t, f.ctx, func(poll context.Context) bool {
		var replacement bool
		require.NoError(f.t, f.blue.QueryRow(poll, "SELECT EXISTS (SELECT 1 FROM pg_stat_replication WHERE application_name=$1 AND pid<>$2)", f.sub, original).Scan(&replacement))
		return replacement
	})
	f.t.Logf("original sender=%d replacement sender=%d", original, f.sender())
}

func (f *transportScenario) finish(wantGreen string, rebuild bool) {
	f.t.Helper()
	assert.Equal(f.t, transportAcknowledged, f.contents(f.ctx, f.blue))
	f.awaitContents(wantGreen)
	if rebuild {
		transportPoll(f.t, f.ctx, func(poll context.Context) bool {
			var count int64
			require.NoError(f.t, queryOne(poll, livePreflightSQLConn{Conn: f.green}, &count, subscriptionApplyErrorsSQL, f.sub))
			return count > 0
		})
		_, err := f.verify(f.ctx)
		require.ErrorIs(f.t, err, mvutypes.ErrCandidateInvalid)
		require.ErrorContains(f.t, err, "apply errors without enough detail to prove replication continuity", "slot/inventory failures cannot substitute for apply-error evidence")
		report := mvutypes.ReportFromError(err)
		assert.Equal(f.t, mvutypes.ReasonCandidateRebuildRequired, report.Reason)
		assert.False(f.t, report.Retry)
		f.t.Logf("operator outcome: %s; %v", report.Reason, err)
	} else {
		transportPoll(f.t, f.ctx, func(poll context.Context) bool {
			ready, err := f.verify(poll)
			require.NoError(f.t, err)
			return ready
		})
	}
	f.assertGuarded()
	assert.Equal(f.t, transportAcknowledged, f.contents(f.ctx, f.blue))
}

func (f *transportScenario) assertGuarded() {
	f.t.Helper()
	require.NoError(f.t, verifyCandidateDMLGuards(f.ctx, livePreflightSQLConn{Conn: f.green}))
	_, err := f.green.Exec(f.ctx, "INSERT INTO public.orders VALUES (-1,'ordinary-green-write')")
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(f.t, ok)
	assert.Equal(f.t, "P0001", pgErr.Code, "green must remain guarded")
}

func transportReplicationVerifier(t *testing.T, blue, green transportPostgres, database, attempt string, lagObserved chan<- struct{}) func(context.Context) (bool, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	source := &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "test", UID: "blue-uid"},
		Spec: cnpgv1.ClusterSpec{Instances: 1}, Status: cnpgv1.ClusterStatus{Phase: cnpgv1.PhaseHealthy, Instances: 1, ReadyInstances: 1, CurrentPrimary: "blue-1", InstancesStatus: map[cnpgv1.PodStatus][]string{cnpgv1.PodHealthy: {"blue-1"}}}}
	target := &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "green", Namespace: "test"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "blue-1", Namespace: "test", UID: "pod-uid", Labels: map[string]string{"cnpg.io/cluster": "blue"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(source, cnpgv1.SchemeGroupVersion.WithKind("Cluster"))}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	v := &postgresCandidateVerifier{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build(), connect: pginfra.ConnectVerified, logicalName: "orders"}
	v.connectEnvironment = func(ctx context.Context, cluster *cnpgv1.Cluster, _, db string) (pginfra.Conn, error) {
		server := green
		if cluster.Name == source.Name {
			server = blue
		}
		conn, err := server.connect(ctx, db)
		return transportObservationConn{Conn: livePreflightSQLConn{Conn: conn}, lagObserved: lagObserved}, err
	}
	status := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: attempt, DatabaseReplication: []platformv1alpha1.BlueGreenDatabaseReplicationStatus{{DatabaseName: database}}}
	return func(ctx context.Context) (bool, error) {
		return v.VerifyReplication(ctx, source, target, []declaredDatabase{{name: database}}, status)
	}
}

// Observe real SQL progress without changing its result or replication timing.
type transportObservationConn struct {
	pginfra.Conn
	lagObserved chan<- struct{}
}

func (c transportObservationConn) Query(ctx context.Context, sql string, args ...any) (pginfra.Rows, error) {
	rows, err := c.Conn.Query(ctx, sql, args...)
	if err != nil || !strings.Contains(sql, "CASE WHEN worker.latest_end_lsn") {
		return rows, err
	}
	return transportObservationRows{Rows: rows, lagObserved: c.lagObserved}, nil
}

type transportObservationRows struct {
	pginfra.Rows
	lagObserved chan<- struct{}
}

func (r transportObservationRows) Scan(dest ...any) error {
	if err := r.Rows.Scan(dest...); err != nil {
		return err
	}
	if *dest[0].(*int64) == 1 {
		select {
		case r.lagObserved <- struct{}{}:
		default:
		}
	}
	return nil
}

type transportPostgres struct {
	config     *pgx.ConnConfig
	id, marker string
	major      int
}

func (s transportPostgres) connect(ctx context.Context, database string) (*pgx.Conn, error) {
	config := s.config.Copy()
	config.Database = database
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	var marker, sender, receiver, feedback, retry string
	var version int
	err = conn.QueryRow(ctx, "SELECT current_setting('cluster_name'),current_setting('server_version_num')::int,current_setting('wal_sender_timeout'),current_setting('wal_receiver_timeout'),current_setting('wal_receiver_status_interval'),current_setting('wal_retrieve_retry_interval')").Scan(&marker, &version, &sender, &receiver, &feedback, &retry)
	if err == nil && (marker != s.marker || version/10000 != s.major || sender != "5s" || receiver != "5s" || feedback != "10s" || retry != "5s") {
		err = fmt.Errorf("unexpected SQL server: marker=%q major=%d timers=%s/%s/%s/%s; expected marker=%q PostgreSQL %d with 5s/5s/10s/5s", marker, version/10000, sender, receiver, feedback, retry, s.marker, s.major)
	}
	if err != nil {
		_ = conn.Close(ctx)
		return nil, err
	}
	return conn, nil
}

func transportDocker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if len(args) > 0 && args[0] == "create" {
		out, err := cmd.Output()
		if failure, ok := errors.AsType[*exec.ExitError](err); ok {
			out = append(out, failure.Stderr...)
		}
		return strings.TrimSpace(string(out)), err
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func transportPostgresPair(t *testing.T, ctx context.Context, images ...string) (transportPostgres, transportPostgres) {
	t.Helper()
	docker := func(args ...string) string {
		t.Helper()
		out, err := transportDocker(ctx, args...)
		require.NoError(t, err, "local Docker fixture: %s", out)
		return out
	}
	networkName := fmt.Sprintf("bg-transport-%d", time.Now().UnixNano())
	network := docker("network", "create", "--label", "splunk-operator.test=transport-policy", networkName)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer stop()
		out, err := transportDocker(cleanup, "network", "rm", network)
		assert.NoError(t, err, "network removal: %s", out)
	})
	servers := make([]transportPostgres, 2)
	for i, side := range []string{"blue", "green"} {
		name := networkName + "-" + side
		id := docker("create", "--pull=never", "--name", name, "--label", "splunk-operator.test=transport-policy", "--network", network, "--network-alias", side,
			"--cpus=0.75", "--memory=512m", "--pids-limit=128", "--publish", "127.0.0.1::5432", "--env", "POSTGRES_HOST_AUTH_METHOD=trust", images[i],
			"-c", "cluster_name="+name, "-c", "log_line_prefix=[%p] ", "-c", "wal_level=logical", "-c", "max_replication_slots=16", "-c", "max_wal_senders=8", "-c", "hot_standby_feedback=on", "-c", "sync_replication_slots=on",
			"-c", "wal_sender_timeout=5s", "-c", "wal_receiver_timeout=5s", "-c", "wal_receiver_status_interval=10s", "-c", "wal_retrieve_retry_interval=5s")
		// Only a successful create authorizes removal of this exact ID.
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer stop()
			out, err := transportDocker(cleanup, "rm", "--force", "--volumes", id)
			assert.NoError(t, err, "container removal: %s", out)
		})
		t.Cleanup(func() {
			if !t.Failed() {
				return
			}
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			out, err := transportDocker(cleanup, "logs", "--tail", "45", id)
			t.Logf("%s PostgreSQL log (collection error: %v):\n%s", side, err, out)
		})
		docker("start", id)
		host, port, err := net.SplitHostPort(docker("port", id, "5432/tcp"))
		require.NoError(t, err)
		config, err := pgx.ParseConfig("host=" + host + " port=" + port + " user=postgres dbname=postgres sslmode=disable connect_timeout=1")
		require.NoError(t, err)
		servers[i] = transportPostgres{config: config, id: id, marker: name, major: 17 + i}
		transportPoll(t, ctx, func(poll context.Context) bool {
			conn, err := servers[i].connect(poll, "postgres")
			if err != nil {
				var connecting *pgconn.ConnectError
				require.ErrorAs(t, err, &connecting, "a connected but unexpected server must fail before any writes")
				return false
			}
			require.NoError(t, conn.Close(poll))
			return true
		})
		t.Logf("%s image=%s container=%s verified marker=%s PostgreSQL=%d timers=5s/5s/10s/5s", side, images[i], id, name, 17+i)
	}
	return servers[0], servers[1]
}
