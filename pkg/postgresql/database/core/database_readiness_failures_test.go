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
	"errors"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"strings"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestLogicalDatabaseFailurePublishesReadinessAtomically(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "rejected", true: "conflict"}[conflict], func(t *testing.T) {
			key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
			scheme := testScheme(t)
			objects := buildFreshDatabaseObjects(key, "payments")
			for _, o := range objects {
				switch object := o.(type) {
				case *platformApi.PostgresDatabase:
					object.Spec.Databases = append(object.Spec.Databases, platformApi.DatabaseDefinition{Name: "healthy"})
				case *platformApi.PostgresCluster:
					object.Status.ManagedRolesStatus.Reconciled = append(object.Status.ManagedRolesStatus.Reconciled, adminRoleName("healthy"), rwRoleName("healthy"))
					for _, role := range []string{adminRoleName("healthy"), rwRoleName("healthy")} {
						object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: key.Name, UID: "postgresdb-uid"}
					}
				case *cnpgv1.Database:
					healthy := object.DeepCopy()
					healthy.Name = strings.Replace(object.Name, "payments", "healthy", 1)
					healthy.Spec.Name = "healthy"
					healthy.Spec.Owner = adminRoleName("healthy")
					healthy.UID = "healthy-uid"
					objects = append(objects, healthy)
				}
			}
			denied := errors.New("database recreation rejected")
			var failure error = denied
			if conflict {
				failure = apierrors.NewConflict(schema.GroupResource{Group: "postgresql.cnpg.io", Resource: "databases"}, "payments", denied)
			}
			failCreate := false
			publications := 0
			var original platformApi.PostgresDatabaseStatus
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
					if db, ok := object.(*cnpgv1.Database); ok && db.Spec.Name == "payments" && failCreate {
						return failure
					}
					return c.Create(ctx, object, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if db, ok := object.(*platformApi.PostgresDatabase); ok && name == "status" && failCreate && meta.IsStatusConditionFalse(db.Status.Conditions, string(databasesReady)) {
						publications++
						require.False(t, db.Status.Databases[0].Ready, "the SAME publication must withdraw the failed row")
						require.True(t, db.Status.Databases[1].Ready, "a verified unaffected sibling must remain serving across retries")
						require.Equal(t, original.Databases[0].DatabaseRef, db.Status.Databases[0].DatabaseRef)
						require.Equal(t, original.Databases[0].DatabaseUID, db.Status.Databases[0].DatabaseUID)
					}
					return c.SubResource(name).Update(ctx, object, opts...)
				},
			}).Build()
			rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
			bootstrap := func(context.Context, string, string, string) (ports.DBRepo, error) { return &stubDBRepo{}, nil }
			db := new(platformApi.PostgresDatabase)
			for range 8 {
				require.NoError(t, c.Get(t.Context(), key, db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
				require.NoError(t, err)
				if meta.IsStatusConditionTrue(db.Status.Conditions, "Ready") {
					break
				}
			}
			require.True(t, meta.IsStatusConditionTrue(db.Status.Conditions, "Ready"))
			require.Len(t, db.Status.Databases, 2)
			require.True(t, db.Status.Databases[0].Ready)
			require.True(t, db.Status.Databases[1].Ready)
			original = *db.Status.DeepCopy()
			provider := &cnpgv1.Database{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: key.Namespace}
			require.NoError(t, c.Delete(t.Context(), provider))
			failCreate = true
			for range 2 {
				require.NoError(t, c.Get(t.Context(), key, db))
				result, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
				if conflict {
					require.True(t, result.Requeue || err != nil)
				} else {
					require.ErrorIs(t, err, denied)
				}
				require.NoError(t, c.Get(t.Context(), key, db))
				require.False(t, db.Status.Databases[0].Ready)
				require.True(t, db.Status.Databases[1].Ready)
			}
			require.Positive(t, publications, "even a provider conflict must publish known missing-row evidence")
		})
	}
}

func TestCredentialFailureWithAdoptionConflictWithdrawsReadiness(t *testing.T) {
	for _, test := range []struct {
		name     string
		missing  bool
		conflict bool
	}{
		{name: "missing and conflict", missing: true, conflict: true},
		{name: "missing only", missing: true},
		{name: "conflict only", conflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
			scheme := testScheme(t)
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}).WithObjects(buildFreshDatabaseObjects(key, "payments")...).Build()
			rc := &ReconcileContext{Client: base, APIReader: base, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(base), DatabaseProvisioner: testDatabaseProvisioner(base, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(base, base)}
			bootstrap := func(context.Context, string, string, string) (ports.DBRepo, error) { return &stubDBRepo{}, nil }
			db := new(platformApi.PostgresDatabase)
			for range 8 {
				require.NoError(t, base.Get(t.Context(), key, db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
				require.NoError(t, err)
				if meta.IsStatusConditionTrue(db.Status.Conditions, "Ready") {
					break
				}
			}
			require.True(t, meta.IsStatusConditionTrue(db.Status.Conditions, "Ready"))
			original := db.Status.Databases[0]
			require.True(t, original.Ready)
			admin, rw := ResolveSecretNames(db.Name, db.Spec.Databases[0])
			if test.missing {
				require.NoError(t, base.Delete(t.Context(), &corev1.Secret{Name: admin, Namespace: key.Namespace}))
			}
			secret := new(corev1.Secret)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: rw, Namespace: key.Namespace}, secret))
			secret.OwnerReferences, secret.Annotations = nil, nil
			require.NoError(t, base.Update(t.Context(), secret))
			conflict := apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, rw, errors.New("concurrent adoption"))
			conflicts, negativePublications := 0, 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					if secret, ok := object.(*corev1.Secret); ok && secret.Name == rw && test.conflict {
						conflicts++
						return conflict
					}
					return c.Update(ctx, object, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if db, ok := object.(*platformApi.PostgresDatabase); ok && name == "status" && meta.IsStatusConditionFalse(db.Status.Conditions, string(secretsReady)) {
						negativePublications++
						require.False(t, db.Status.Databases[0].Ready, "credential failure must withdraw readiness in the SAME publication")
						require.Equal(t, original.DatabaseRef, db.Status.Databases[0].DatabaseRef)
						require.Equal(t, original.DatabaseUID, db.Status.Databases[0].DatabaseUID)
					}
					return c.SubResource(name).Update(ctx, object, opts...)
				},
			})
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, scheme)
			rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
			for range 2 {
				require.NoError(t, c.Get(t.Context(), key, db))
				result, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
				require.NoError(t, err)
				require.True(t, result.Requeue || result.RequeueAfter > 0)
				require.NoError(t, c.Get(t.Context(), key, db))
				require.Equal(t, !test.missing, db.Status.Databases[0].Ready)
			}
			if test.conflict {
				require.Positive(t, conflicts)
			}
			if test.missing {
				require.Positive(t, negativePublications)
				condition := meta.FindStatusCondition(db.Status.Conditions, string(secretsReady))
				require.Equal(t, string(reasonManagedSecretMissing), condition.Reason)
				require.Contains(t, condition.Message, admin)
				if test.conflict {
					require.Contains(t, condition.Message, conflict.Error(), "retain both independent diagnostics")
				}
			} else {
				require.Zero(t, negativePublications, "a pure ownership-update conflict supplies no negative credential evidence")
			}
		})
	}
}

func TestProviderFailurePublishesOneStableDecision(t *testing.T) {
	for _, failure := range []string{"missing", "uid mismatch"} {
		for _, terminal := range []bool{false, true} {
			t.Run(failure+map[bool]string{false: "/normal", true: "/terminal"}[terminal], func(t *testing.T) {
				db := verifiedServingDatabase()
				if terminal {
					db.Status.Phase = new("Failed")
					db.Status.ReconcileFailureType = reconcileFailurePrivileges
					db.Status.Conditions = append(db.Status.Conditions, metav1.Condition{Type: string(privilegesReady), Status: metav1.ConditionFalse, Reason: string(reasonPrivilegesTerminalFailure), ObservedGeneration: db.Generation})
					db.Status.Conditions[0].Status = metav1.ConditionFalse
				}
				scheme := testScheme(t)
				writes := 0
				providerInvalid := true
				provider := &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "wrong"}
				objects := []client.Object{db}
				if failure == "uid mismatch" {
					objects = append(objects, provider)
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if name == "status" {
						writes++
						observed := object.(*platformApi.PostgresDatabase)
						if providerInvalid {
							require.False(t, meta.IsStatusConditionTrue(observed.Status.Conditions, string(clusterReady)), "never publish success before provider identity validation")
						}
						for _, row := range observed.Status.Databases {
							require.False(t, row.Ready)
						}
					}
					return c.SubResource(name).Update(ctx, object, opts...)
				}}).Build()
				events := record.NewFakeRecorder(100)
				card := testResolvedClusterCard("primary", db.Namespace, "provider")
				card.Authoritative.Identity.UID = "expected"
				rc := &ReconcileContext{Client: c, Scheme: scheme, Recorder: events, ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) {
					return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: card}, nil
				})}
				run := func() {
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
					r := &databaseReconciliation{db: db, rc: rc, wasReady: !terminal}
					if terminal {
						_, err, stop := r.recoverTerminalFailure(t.Context())
						require.True(t, stop)
						require.Error(t, err)
					} else {
						_, err, stop := r.observeProvider(t.Context())
						require.True(t, stop)
						require.Error(t, err)
					}
				}
				run()
				require.Equal(t, 1, writes)
				run()
				require.Equal(t, 1, writes, "unchanged failures must not cause another status write")
				func() {
					for {
						select {
						case event := <-events.Events:
							require.NotContains(t, event, EventClusterValidated)
						default:
							return
						}
					}
				}()
				if failure == "uid mismatch" {
					require.NoError(t, c.Delete(t.Context(), provider))
				}
				require.NoError(t, c.Create(t.Context(), &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "expected"}))
				providerInvalid = false
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				r := &databaseReconciliation{db: db, rc: rc}
				if terminal {
					_, err, stop := r.recoverTerminalFailure(t.Context())
					require.True(t, stop)
					require.NoError(t, err)
					require.Equal(t, "Failed", *db.Status.Phase)
					require.Equal(t, reconcileFailurePrivileges, db.Status.ReconcileFailureType)
				} else {
					_, err, stop := r.observeProvider(t.Context())
					require.False(t, stop)
					require.NoError(t, err)
				}
				require.True(t, meta.IsStatusConditionTrue(db.Status.Conditions, string(clusterReady)))
				require.Equal(t, 2, writes)
				select {
				case event := <-events.Events:
					require.Contains(t, event, EventClusterValidated)
				default:
					t.Fatal("restoration must publish the real validation transition")
				}
			})
		}
	}
}

func TestScopedFailureNeverPromotesAnotherDatabase(t *testing.T) {
	db := verifiedServingDatabase()
	db.Spec.Databases = append(db.Spec.Databases, platformApi.DatabaseDefinition{Name: "not-ready"})
	db.Status.Databases = append(db.Status.Databases, platformApi.DatabaseInfo{Name: "not-ready", Ready: false})
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).Build()
	r := &databaseReconciliation{db: db, rc: &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10)}}
	_, err, _ := r.waitForDatabases(t.Context(), databaseProvisioningResult{reasons: map[string]string{"payments": "missing"}, notReady: []string{"payments"}})
	require.NoError(t, err)
	require.False(t, db.Status.Databases[0].Ready)
	require.False(t, db.Status.Databases[1].Ready, "failure publication cannot promote an unverified sibling")
}

func TestMissingEndpointParentWithdrawsLogicalReadiness(t *testing.T) {
	db := verifiedServingDatabase()
	db.Spec.ClusterRef = corev1.LocalObjectReference{Name: "missing"}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).Build()
	_, _, err := waitForMissingEndpointParent(t.Context(), &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10)}, db)
	require.NoError(t, err)
	require.False(t, db.Status.Databases[0].Ready)
	require.NotNil(t, db.Status.Databases[0].DatabaseRef)
}

func TestTerminalReentryWithdrawsLegacyLogicalReadiness(t *testing.T) {
	db := verifiedServingDatabase()
	db.Status.Phase = new("Failed")
	db.Status.ReconcileFailureType = reconcileFailurePrivileges
	db.Status.Conditions[0].Status = metav1.ConditionFalse
	db.Status.Conditions = append(db.Status.Conditions, metav1.Condition{Type: string(privilegesReady), Status: metav1.ConditionFalse, Reason: string(reasonPrivilegesTerminalFailure), Message: "Privilege bootstrap failed", ObservedGeneration: db.Generation})
	original := db.Status.Databases[0].DeepCopy()
	writes := 0
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace}).WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if name == "status" {
			writes++
			d := object.(*platformApi.PostgresDatabase)
			require.False(t, d.Status.Databases[0].Ready, "persisted terminal evidence must repair legacy serving rows in its next status write")
			require.Equal(t, original.DatabaseRef, d.Status.Databases[0].DatabaseRef)
			require.Equal(t, original.DatabaseUID, d.Status.Databases[0].DatabaseUID)
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}}).Build()
	rc := &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10), ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) {
		return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: testResolvedClusterCard("primary", db.Namespace, "provider")}, nil
	})}
	for range 2 {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		r := &databaseReconciliation{db: db, rc: rc}
		_, err, stop := r.recoverTerminalFailure(t.Context())
		require.True(t, stop)
		require.NoError(t, err)
		require.False(t, db.Status.Databases[0].Ready)
		require.Equal(t, "Failed", *db.Status.Phase)
		require.Equal(t, reconcileFailurePrivileges, db.Status.ReconcileFailureType)
	}
	require.Equal(t, 1, writes, "terminal repair must be idempotent")
}
