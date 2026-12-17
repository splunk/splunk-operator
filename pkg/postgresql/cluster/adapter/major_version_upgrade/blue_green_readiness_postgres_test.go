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
	"os"
	"strconv"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgtestfixture "github.com/splunk/splunk-operator/internal/testutil/postgres"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	readiness "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	majorupgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case"
	pgupgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case/pg_upgrade"
	clusterk8s "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/k8s"
	identityadapter "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/identity"
	pginfra "github.com/splunk/splunk-operator/pkg/postgresql/shared/infrastructure/postgres"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The fixture DSN must refer to disposable PostgreSQL 17. The test creates its
// own database and removes it even after a failed assertion. Kubernetes facts
// are simulated; every catalog inspection uses the production SQL inspector.
func TestReadinessMonitorDetectsAndRecoversFromSQLOnlyBlocker(t *testing.T) {
	parent, inspector, fixture, connections := nativeReadinessFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	monitor := readiness.NewMonitor(inspector, func() time.Time { return now })
	initialGeneration := parent.Generation
	specBefore := parent.Spec.DeepCopy()
	before := nativeReadinessSideEffects(t, fixture)

	observe := func(want string) *platformv1alpha1.PostgresBlueGreenReadinessStatus {
		t.Helper()
		result, delay := monitor.Observe(t.Context(), parent)
		require.NotNil(t, result, "a due observation must produce an advisory status")
		require.Equal(t, want, result.State, "reason=%s message=%s", result.Reason, result.Message)
		require.Equal(t, 15*time.Minute, delay)
		require.Equal(t, initialGeneration, parent.Generation)
		require.Equal(t, specBefore, &parent.Spec)
		require.Equal(t, connections.opened, connections.closed, "every real inspection connection must close")
		require.Zero(t, connections.mutations, "monitor must use only read-only SQL")
		parent.Status.BlueGreenReadiness = result
		return result
	}
	result := observe("Ready")
	require.Equal(t, "17", result.SourceVersion)
	require.Equal(t, "18", result.TargetVersion)
	require.Equal(t, before, nativeReadinessSideEffects(t, fixture))

	// Fixture-only mutation: the operator receives no Kubernetes edit or event.
	_, err := fixture.Exec(t.Context(), "CREATE TABLE public.readiness_blocker (id bigint)")
	require.NoError(t, err)
	queriesBefore := connections.queries
	now = now.Add(time.Minute)
	result, delay := monitor.Observe(t.Context(), parent)
	require.Nil(t, result, "an early event must not run SQL again")
	require.Equal(t, 14*time.Minute, delay)
	require.Equal(t, queriesBefore, connections.queries)
	now = now.Add(14 * time.Minute)
	blockedSnapshot := nativeReadinessSideEffects(t, fixture)
	result = observe("NotReady")
	require.Contains(t, result.Message, "relation without replica identity: public.readiness_blocker")
	require.Equal(t, blockedSnapshot, nativeReadinessSideEffects(t, fixture))

	_, err = fixture.Exec(t.Context(), "ALTER TABLE public.readiness_blocker ADD PRIMARY KEY (id)")
	require.NoError(t, err)
	now = now.Add(15 * time.Minute)
	fixedSnapshot := nativeReadinessSideEffects(t, fixture)
	observe("Ready")
	require.Equal(t, fixedSnapshot, nativeReadinessSideEffects(t, fixture))
}

func TestReadinessMonitorCancelsEstablishedPostgresQuery(t *testing.T) {
	parent, inspector, _, connections := nativeReadinessFixture(t)
	connections.stall = true
	monitor := readiness.NewMonitor(inspector, time.Now)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	result, _ := monitor.Observe(ctx, parent)
	require.NotNil(t, result)
	require.Equal(t, "Unknown", result.State)
	require.Less(t, time.Since(started), 5*time.Second)
	require.Positive(t, connections.opened, "cancellation must reach an established real PostgreSQL session")
	require.Equal(t, connections.opened, connections.closed)
	require.Zero(t, connections.mutations)
}

func TestReadinessMonitorRejectsIncompleteCredentialsWithWorkingPostgres(t *testing.T) {
	parent, inspector, _, connections := nativeReadinessFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	monitor := readiness.NewMonitor(inspector, func() time.Time { return now })
	result, _ := monitor.Observe(t.Context(), parent)
	require.Equal(t, "Ready", result.State)
	parent.Status.BlueGreenReadiness = result
	original := inspector.client
	for _, missing := range []string{"references", "password"} {
		inspector.client = interceptor.NewClient(original.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if databases, ok := list.(*platformv1alpha1.PostgresDatabaseList); ok && missing == "references" {
					databases.Items[0].Status.Databases = nil
				}
				return nil
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if secret, ok := obj.(*corev1.Secret); ok && key.Name == "orders-admin" && missing == "password" {
					secret.Data = nil
				}
				return nil
			},
		})
		now = now.Add(15 * time.Minute)
		queries := connections.queries
		result, _ = monitor.Observe(t.Context(), parent)
		require.Equal(t, "Unknown", result.State, missing)
		require.Greater(t, connections.queries, queries, "real superuser inventory must still succeed")
		require.Equal(t, connections.opened, connections.closed)
		parent.Status.BlueGreenReadiness = result
	}
	inspector.client = original
	now = now.Add(15 * time.Minute)
	result, _ = monitor.Observe(t.Context(), parent)
	require.Equal(t, "Ready", result.State)
	require.Zero(t, connections.mutations)
}

type readinessBackupGate struct {
	calls int
	ready bool
	names []string
}

func (g *readinessBackupGate) CreateBackup(_ context.Context, intent mvutypes.Intent, name func(mvutypes.Intent) string) (*mvutypes.BackupInfo, error) {
	g.calls++
	g.names = append(g.names, name(intent))
	if !g.ready {
		return nil, nil
	}
	return &mvutypes.BackupInfo{BackupName: name(intent)}, nil
}

func TestReadinessReadyDoesNotBypassLaterLiveBackupOrSQLPreflight(t *testing.T) {
	parent, inspector, fixture, connections := nativeReadinessFixture(t)
	observation, _ := readiness.NewMonitor(inspector, time.Now).Observe(t.Context(), parent)
	require.Equal(t, "Ready", observation.State)
	parent.Status.BlueGreenReadiness = observation
	_, err := fixture.Exec(t.Context(), "CREATE TABLE public.later_upgrade_blocker (id bigint)")
	require.NoError(t, err)

	// Model a later user request after ordinary current-generation convergence.
	// The stale advisory receipt remains present and cannot authorize the work.
	request := parent.DeepCopy()
	request.Generation++
	request.Spec.PostgresVersion = new("18")
	request.Spec.PostgresMajorUpgradeConfig = &platformv1alpha1.PostgresMajorUpgradeConfig{Strategy: new("blueGreen"), Allow: new(true)}
	request.Status.ObservedGeneration = new(request.Generation)
	request.Status.Conditions[0].ObservedGeneration = request.Generation
	source := &cnpgv1.Cluster{}
	require.NoError(t, inspector.client.Get(t.Context(), client.ObjectKeyFromObject(parent), source))
	liveClient := fake.NewClientBuilder().WithScheme(inspector.client.Scheme()).WithObjects(request, source).WithStatusSubresource(request, source).Build()
	state, err := clusterk8s.NewClusterStateStore(liveClient, client.ObjectKeyFromObject(request))
	require.NoError(t, err)
	store := NewMajorUpgradeStateStore(state)
	preparer := NewBlueGreenPreparer(inspector.client, client.ObjectKeyFromObject(request), request, identityadapter.NewIdentityResolver(), BlueGreenPreflightPlan{
		TargetConfiguration: &platformv1alpha1.PostgresClusterSpec{Instances: new(int32(1)), Storage: new(resource.MustParse("10Gi")), PostgresVersion: new("18")},
		TargetImage:         string(request.Spec.Images.PostgreSQL["18"]), WALArchiveConfigured: true,
	})
	preparer.preflight = inspector.newPreflight(inspector.client, request)
	backup := &readinessBackupGate{}
	workflow := majorupgrade.NewMajorUpgradeUseCase(store, backup, nil, pgupgrade.NoopNotifier(), preparer, nil, nil)
	require.NoError(t, workflow.Prerequisites(t.Context()))
	queriesBeforeRequest := connections.queries
	report, err := workflow.Act(t.Context())
	require.NoError(t, err)
	require.Equal(t, string(mvutypes.Scheduled), report.Phase)
	report, err = workflow.Act(t.Context())
	require.NoError(t, err)
	require.True(t, report.Retry)
	require.Equal(t, 1, backup.calls, "live request must ask for its own backup despite advisory Ready")
	require.Equal(t, queriesBeforeRequest, connections.queries, "live preflight must wait for the fresh backup gate")
	require.NotEmpty(t, backup.names[0])
	backup.ready = true
	for range 4 {
		report, err = workflow.Act(t.Context())
		if report.Phase == string(mvutypes.Failed) {
			break
		}
		require.NoError(t, err)
	}
	require.True(t, err == nil || errors.Is(err, mvutypes.ErrUpgradeFlowFailed))
	require.Equal(t, string(mvutypes.Failed), report.Phase)
	require.Equal(t, mvutypes.ReasonSourcePrerequisiteFailed, report.Reason)
	require.Contains(t, report.Message, "relation without replica identity: public.later_upgrade_blocker")
	require.Greater(t, connections.queries, queriesBeforeRequest)
	require.Greater(t, backup.calls, 1)
	require.Equal(t, connections.opened, connections.closed)
	require.Zero(t, connections.mutations, "new blocker must stop live preparation before source mutation")
}

type nativeReadinessConnections struct {
	opened, closed, queries, mutations int
	stall                              bool
}

type nativeReadinessConn struct {
	livePreflightSQLConn
	record *nativeReadinessConnections
}

func (c *nativeReadinessConn) Query(ctx context.Context, sql string, args ...any) (pginfra.Rows, error) {
	c.record.queries++
	if c.record.stall {
		// Delay an established server query to exercise real cancellation through
		// the inspector's production context propagation and cursor handling.
		return c.Conn.Query(ctx, "SELECT pg_sleep(60)")
	}
	return c.Conn.Query(ctx, sql, args...)
}

func (c *nativeReadinessConn) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	c.record.mutations++
	return pgconn.CommandTag{}, fmt.Errorf("advisory monitor attempted SQL mutation")
}

func (c *nativeReadinessConn) Begin(context.Context) (pginfra.Tx, error) {
	c.record.mutations++
	return nil, fmt.Errorf("advisory monitor attempted transaction")
}

func (c *nativeReadinessConn) Close(ctx context.Context) error {
	c.record.closed++
	return c.Conn.Close(ctx)
}

func nativeReadinessFixture(t *testing.T) (*platformv1alpha1.PostgresCluster, *BlueGreenReadinessInspector, *pgx.Conn, *nativeReadinessConnections) {
	t.Helper()
	dsn := os.Getenv("SPLUNK_OPERATOR_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SPLUNK_OPERATOR_TEST_POSTGRES_DSN to disposable PostgreSQL 17")
	}
	base, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin, err := pgx.ConnectConfig(t.Context(), base)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	var version int
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int").Scan(&version))
	require.Equal(t, 17, version/10000, "this regression qualifies the supported 17 -> 18 observation")
	dbName := "cpi2342_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, dropErr := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
		require.NoError(t, dropErr)
	})
	_, err = admin.Exec(t.Context(), "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize())
	require.NoError(t, err)
	fixtureConfig := base.Copy()
	fixtureConfig.Database = dbName
	fixture, err := pgx.ConnectConfig(t.Context(), fixtureConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fixture.Close(context.Background()) })

	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "logical-owner", Generation: 7,
		Spec: platformv1alpha1.PostgresClusterSpec{Class: "readiness", Images: pgtestfixture.Images()},
		Status: platformv1alpha1.PostgresClusterStatus{Phase: new("Ready"), ObservedGeneration: new(int64(7)),
			Conditions:     []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 7}},
			ProvisionerRef: &corev1.ObjectReference{Name: "orders", Namespace: "default", UID: "provider"}},
	}
	source := &cnpgv1.Cluster{Name: "orders", Namespace: "default", UID: "provider",
		Spec: cnpgv1.ClusterSpec{Instances: 1, StorageConfiguration: cnpgv1.StorageConfiguration{Size: "10Gi"}},
		Status: cnpgv1.ClusterStatus{Phase: cnpgv1.PhaseHealthy, CurrentPrimary: "orders-1", Instances: 1, ReadyInstances: 1,
			InstancesStatus: map[cnpgv1.PodStatus][]string{cnpgv1.PodHealthy: {"orders-1"}},
			PGDataImageInfo: &cnpgv1.ImageInfo{MajorVersion: 17},
			Certificates:    cnpgv1.CertificatesStatus{ServerCASecret: "orders-ca"}},
	}
	class := &platformv1alpha1.PostgresClusterClass{Name: "readiness", Spec: platformv1alpha1.PostgresClusterClassSpec{Provisioner: "postgresql.cnpg.io",
		Config: &platformv1alpha1.PostgresClusterClassConfig{Instances: new(int32(1)), Storage: new(resource.MustParse("10Gi")), PostgresVersion: new("17"), Backup: &platformv1alpha1.BackupConfig{Enabled: new(true)}},
		CNPG:   &platformv1alpha1.CNPGConfig{Backup: &platformv1alpha1.CNPGBackupConfig{BarmanObjectStore: &platformv1alpha1.CNPGBarmanObjectStoreConfig{DestinationPath: "s3://fixture"}}}},
	}
	database := &platformv1alpha1.PostgresDatabase{Name: "orders-db", Namespace: parent.Namespace, UID: "database",
		Spec: platformv1alpha1.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: parent.Name}, Databases: []platformv1alpha1.DatabaseDefinition{{Name: dbName}}},
		Status: platformv1alpha1.PostgresDatabaseStatus{Databases: []platformv1alpha1.DatabaseInfo{{Name: dbName,
			AdminUserSecretRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "orders-admin"}, Key: "password"},
			RWUserSecretRef:    &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "orders-rw"}, Key: "password"}}}},
	}
	objects := []client.Object{parent, source, class, database,
		&corev1.Pod{Name: "orders-1", Namespace: parent.Namespace, Labels: map[string]string{cnpgClusterLabel: source.Name}},
		&corev1.Secret{Name: source.GetSuperuserSecretName(), Namespace: parent.Namespace, UID: "superuser", Data: map[string][]byte{"password": []byte("fixture")}},
		&corev1.Secret{Name: "orders-ca", Namespace: parent.Namespace, UID: "ca", Data: map[string][]byte{"ca.crt": []byte("fixture-ca")}},
		&corev1.Secret{Name: "orders-admin", Namespace: parent.Namespace, UID: "admin", Data: map[string][]byte{"password": []byte("fixture")}},
		&corev1.Secret{Name: "orders-rw", Namespace: parent.Namespace, UID: "rw", Data: map[string][]byte{"password": []byte("fixture")}},
	}
	connections := &nativeReadinessConnections{}
	denyMutation := func() error {
		connections.mutations++
		return fmt.Errorf("advisory monitor attempted Kubernetes mutation")
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return denyMutation()
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return denyMutation()
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return denyMutation()
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return denyMutation()
		},
		DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error {
			return denyMutation()
		},
		SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
			return denyMutation()
		},
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return denyMutation()
		},
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return denyMutation()
		},
	}).Build()
	inspector := NewBlueGreenReadinessInspector(c, identityadapter.NewIdentityResolver())
	inspector.newPreflight = func(reader client.Client, p *platformv1alpha1.PostgresCluster) sourcePreflight {
		preflight := newPostgresSourcePreflight(reader, p.Name, p)
		preflight.connect = func(ctx context.Context, _, db, _, _ string, _ []byte) (pginfra.Conn, error) {
			config := base.Copy()
			config.Database = db
			conn, err := pgx.ConnectConfig(ctx, config)
			if err != nil {
				return nil, err
			}
			connections.opened++
			return &nativeReadinessConn{livePreflightSQLConn: livePreflightSQLConn{conn}, record: connections}, nil
		}
		return preflight
	}
	return parent, inspector, fixture, connections
}

func nativeReadinessSideEffects(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	var snapshot string
	require.NoError(t, conn.QueryRow(t.Context(), `SELECT jsonb_build_object(
	  'roles', (SELECT jsonb_agg(rolname ORDER BY rolname) FROM pg_roles),
	  'slots', (SELECT jsonb_agg(slot_name ORDER BY slot_name) FROM pg_replication_slots),
	  'publications', (SELECT jsonb_agg(pubname ORDER BY pubname) FROM pg_publication),
	  'subscriptions', (SELECT jsonb_agg(subname ORDER BY subname) FROM pg_subscription),
	  'tables', (SELECT jsonb_agg(row(tablename, tableowner) ORDER BY tablename) FROM pg_tables WHERE schemaname='public'),
	  'wal_level', current_setting('wal_level'),
	  'hot_standby_feedback', current_setting('hot_standby_feedback'),
	  'sync_replication_slots', current_setting('sync_replication_slots')
	)::text`).Scan(&snapshot))
	return snapshot
}
