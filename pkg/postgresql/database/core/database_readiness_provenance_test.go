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
	"fmt"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"strings"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGenerationPublicationRequiresLogicalVerification(t *testing.T) {
	db := verifiedServingDatabase()
	db.Spec.ClusterRef = corev1.LocalObjectReference{Name: "primary"}
	db.Status.Databases = populateDatabaseStatusForEnvironment(db, "primary", true, true)
	db.Spec.Databases[0].ConnectionLimit = new(int32(1))
	db.Generation++
	scheme := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "primary", Namespace: db.Namespace}).Build()
	rc := &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10), ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) {
		return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: testResolvedClusterCard("primary", db.Namespace, "primary")}, nil
	})}
	r := &databaseReconciliation{db: db, rc: rc, wasReady: true}
	_, err, stop := r.observeProvider(t.Context())
	require.NoError(t, err)
	require.False(t, stop)
	require.NoError(t, persistDatabaseInfos(t.Context(), c, nil, db, true, "primary"))
	require.False(t, db.Status.Databases[0].Ready, "observing only parent/provider cannot make previous-generation logical readiness reusable")
}

func TestParentObservationCannotRefreshStaleReadyProvenance(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "current condition", true: "stale condition"}[stale], func(t *testing.T) {
			db := verifiedServingDatabase()
			db.Spec.ClusterRef = corev1.LocalObjectReference{Name: "primary"}
			db.Status.Databases = populateDatabaseStatusForEnvironment(db, "primary", true, true)
			if stale {
				meta.FindStatusCondition(db.Status.Conditions, string(readyCondition)).ObservedGeneration--
			}
			scheme := testScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "primary", Namespace: db.Namespace}).Build()
			rc := &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10), ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) {
				return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: testResolvedClusterCard("primary", db.Namespace, "primary")}, nil
			})}
			r := &databaseReconciliation{db: db, rc: rc, wasReady: true}
			_, err, stop := r.observeProvider(t.Context())
			require.NoError(t, err)
			require.False(t, stop)
			if db.Status.Databases[0].Ready != !stale {
				t.Errorf("first parent-only publication retained logical Ready=%t with stale condition=%t", db.Status.Databases[0].Ready, stale)
			}
			require.NoError(t, persistDatabaseInfos(t.Context(), c, nil, db, true, "primary"))
			require.Equal(t, !stale, db.Status.Databases[0].Ready, "credential publication must not reuse refreshed stale evidence")
		})
	}
}

func TestVerifiedSiblingRecoversDuringPartialProviderWait(t *testing.T) {
	key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
	scheme := testScheme(t)
	objects := buildFreshDatabaseObjects(key, "payments")
	for _, o := range objects {
		switch object := o.(type) {
		case *platformApi.PostgresDatabase:
			object.Spec.Databases = append(object.Spec.Databases, platformApi.DatabaseDefinition{Name: "slow"})
		case *platformApi.PostgresCluster:
			object.Status.ManagedRolesStatus.Reconciled = append(object.Status.ManagedRolesStatus.Reconciled, adminRoleName("slow"), rwRoleName("slow"))
			for _, role := range []string{adminRoleName("slow"), rwRoleName("slow")} {
				object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: key.Name, UID: "postgresdb-uid"}
			}
		case *cnpgv1.Database:
			slow := object.DeepCopy()
			slow.Name = strings.Replace(object.Name, "payments", "slow", 1)
			slow.Spec.Name = "slow"
			slow.Spec.Owner = adminRoleName("slow")
			slow.UID = "slow-uid"
			objects = append(objects, slow)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}, &platformApi.PostgresCluster{}, &cnpgv1.Database{}).WithObjects(objects...).Build()
	rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
	bootstrapCalls := make(map[string]int)
	bootstrap := func(_ context.Context, _ string, database string, _ string) (ports.DBRepo, error) {
		bootstrapCalls[database]++
		return &stubDBRepo{}, nil
	}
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
	parent := new(platformApi.PostgresCluster)
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "primary-cluster"}, parent))
	parent.Status.Phase = new("Pending")
	require.NoError(t, c.Status().Update(t.Context(), parent))
	require.NoError(t, c.Get(t.Context(), key, db))
	_, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
	require.NoError(t, err)
	require.False(t, db.Status.Databases[0].Ready)
	// A newly observed, provider-ready sibling has no bootstrap identity and
	// must not be promoted along with the previously verified database.
	db.Spec.Databases = append(db.Spec.Databases, platformApi.DatabaseDefinition{Name: "new"})
	db.Generation++
	require.NoError(t, c.Update(t.Context(), db))
	newProvider := new(cnpgv1.Database)
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: db.Status.Databases[0].DatabaseRef.Name}, newProvider))
	newProvider.Name = strings.Replace(newProvider.Name, "payments", "new", 1)
	newProvider.Spec.Name, newProvider.Spec.Owner = "new", adminRoleName("new")
	newProvider.UID, newProvider.ResourceVersion = "unbootstrapped-uid", ""
	require.NoError(t, c.Create(t.Context(), newProvider))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	parent.Status.ManagedRolesStatus.Reconciled = append(parent.Status.ManagedRolesStatus.Reconciled, adminRoleName("new"), rwRoleName("new"))
	for _, role := range []string{adminRoleName("new"), rwRoleName("new")} {
		parent.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: key.Name, UID: "postgresdb-uid"}
	}
	parent.Status.Phase = new("Ready")
	require.NoError(t, c.Status().Update(t.Context(), parent))
	slow := new(cnpgv1.Database)
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: db.Status.Databases[1].DatabaseRef.Name}, slow))
	slow.Status.Applied = new(false)
	require.NoError(t, c.Status().Update(t.Context(), slow))
	require.NoError(t, c.Get(t.Context(), key, db))
	_, err = PostgresDatabaseService(t.Context(), rc, db, bootstrap)
	require.NoError(t, err)
	require.False(t, meta.IsStatusConditionTrue(db.Status.Conditions, "Ready"))
	require.True(t, db.Status.Databases[0].Ready, "a previously bootstrapped sibling now verified healthy must recover independently of the pending database")
	require.False(t, db.Status.Databases[1].Ready)
	require.Len(t, db.Status.Databases, 3)
	require.False(t, db.Status.Databases[2].Ready, "provider convergence without privilege bootstrap is insufficient")
	require.Nil(t, db.Status.Databases[2].DatabaseRef)
	require.Zero(t, bootstrapCalls["new"], "the pending provider prevents this pass from bootstrapping the new database")
}

func TestObservedReplacementWithdrawsReadinessOnSiblingError(t *testing.T) {
	key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
	scheme := testScheme(t)
	objects := buildFreshDatabaseObjects(key, "payments")
	for _, o := range objects {
		switch object := o.(type) {
		case *platformApi.PostgresDatabase:
			object.Spec.Databases = append(object.Spec.Databases, platformApi.DatabaseDefinition{Name: "slow"})
		case *platformApi.PostgresCluster:
			object.Status.ManagedRolesStatus.Reconciled = append(object.Status.ManagedRolesStatus.Reconciled, adminRoleName("slow"), rwRoleName("slow"))
			for _, role := range []string{adminRoleName("slow"), rwRoleName("slow")} {
				object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: key.Name, UID: "postgresdb-uid"}
			}
		case *cnpgv1.Database:
			slow := object.DeepCopy()
			slow.Name = strings.Replace(object.Name, "payments", "slow", 1)
			slow.Spec.Name = "slow"
			slow.Spec.Owner = adminRoleName("slow")
			slow.UID = "slow-uid"
			objects = append(objects, slow)
		}
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}, &platformApi.PostgresCluster{}, &cnpgv1.Database{}).WithObjects(objects...).Build()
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
	paymentName, slowName := db.Status.Databases[0].DatabaseRef.Name, db.Status.Databases[1].DatabaseRef.Name
	reads := map[string]int{}
	replaceDone := false
	observeFailed := errors.New("sibling observation unavailable")
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*cnpgv1.Database); ok {
			reads[key.Name]++
			if key.Name == paymentName && reads[key.Name] == 2 {
				current := new(cnpgv1.Database)
				require.NoError(t, c.Get(ctx, key, current))
				require.NoError(t, c.Delete(ctx, current))
				current.ResourceVersion = ""
				current.UID = "new-provider-identity"
				require.NoError(t, c.Create(ctx, current))
				replaceDone = true
			}
			if key.Name == slowName && reads[key.Name] == 3 {
				return observeFailed
			}
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, scheme)
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
	require.NoError(t, c.Get(t.Context(), key, db))
	_, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
	require.ErrorIs(t, err, observeFailed)
	require.True(t, replaceDone)
	require.NoError(t, c.Get(t.Context(), key, db))
	require.False(t, db.Status.Databases[0].Ready, "observed replacement identity has not completed this owner's bootstrap and cannot retain old Ready on a sibling observation failure")
}

func TestPartialApplyObservesSuccessfulPrefix(t *testing.T) {
	for _, nextGeneration := range []int64{1, 2} {
		t.Run(fmt.Sprint(nextGeneration), func(t *testing.T) {
			db := verifiedServingDatabase()
			db.Spec.Databases = append(db.Spec.Databases, platformApi.DatabaseDefinition{Name: "healthy"})
			db.Status.Databases = populateDatabaseStatusForEnvironment(db, "primary", true, true)
			for i := range db.Status.Databases {
				db.Status.Databases[i].DatabaseUID = types.UID("uid-" + db.Status.Databases[i].Name)
			}
			failure := errors.New("second database rejected")
			p := &stubDatabaseProvisioner{
				inspect: dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{
					{Name: "payments", UID: "uid-payments", Found: true, Applied: true, ObservedGeneration: 1},
					{Name: "healthy", UID: "uid-healthy", Found: true, Applied: true, ObservedGeneration: 1},
				}},
				applyResult: dbtypes.ApplyResult{Expected: []dbtypes.ExpectedDatabase{{Name: "payments", UID: "uid-payments", Generation: nextGeneration}}},
				applyErr:    &dbtypes.DatabaseOperationError{Database: "healthy", Err: failure},
				observation: dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "payments", UID: "uid-payments", Found: true, Applied: nextGeneration == 1, ObservedGeneration: 1}}},
			}
			current, inspectErr := p.Inspect(t.Context(), databaseProvisionerTarget(db, "primary"), databaseIdentities(db, "primary"))
			require.NoError(t, inspectErr)
			result, err := reconcileObservedDatabaseProvisioning(t.Context(), p, db, "primary", "primary", current, db.Spec.Databases)
			require.ErrorIs(t, err, failure)
			require.Contains(t, result.reasons, "healthy")
			if nextGeneration == 2 {
				require.Contains(t, result.reasons, "payments", "an earlier successful Apply changed generation before the later failure; it is no longer verified ready")
			} else {
				require.NotContains(t, result.reasons, "payments", "unchanged acknowledged prefix remains verified")
			}
		})
	}
}
func TestFirstTerminalStatusFailureStillCloses(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprint(conflict), func(t *testing.T) {
			key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
			scheme := testScheme(t)
			objects := buildFreshDatabaseObjects(key, "payments")
			for _, object := range objects {
				if db, ok := object.(*platformApi.PostgresDatabase); ok {
					db.Spec.Databases[0].AllowConnections = new(false)
				}
			}
			statusRejected := error(errors.New("terminal status rejected"))
			if conflict {
				statusRejected = apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresdatabases"}, "primary", statusRejected)
			}
			failedStatusCalls := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}, &cnpgv1.Database{}).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if db, ok := obj.(*platformApi.PostgresDatabase); ok && name == "status" {
					if condition := meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady)); condition != nil && isTerminalPrivilegesReason(condition.Reason) {
						failedStatusCalls++
						return statusRejected
					}
				}
				return c.SubResource(name).Update(ctx, obj, opts...)
			}}).Build()
			rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
			factory := func(context.Context, string, string, string) (ports.DBRepo, error) {
				return nil, errors.Join(ErrTerminal, errors.New("auth failed"))
			}
			db := new(platformApi.PostgresDatabase)
			for range 8 {
				require.NoError(t, c.Get(t.Context(), key, db))
				result, err := PostgresDatabaseService(t.Context(), rc, db, factory)
				if failedStatusCalls > 0 {
					if conflict {
						require.True(t, result.Requeue || err != nil)
					} else {
						require.ErrorIs(t, err, statusRejected)
					}
					break
				}
				require.NoError(t, err)
			}
			require.Positive(t, failedStatusCalls)
			provider := new(cnpgv1.Database)
			require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: cnpgDatabaseResourceName(db, "payments", "primary-cnpg"), Namespace: key.Namespace}, provider))
			require.NotNil(t, provider.Spec.AllowConnections)
			require.False(t, *provider.Spec.AllowConnections, "the first terminal failure must still request closure when terminal status cannot be persisted")
		})
	}
}
func TestObservedReplacementRequiresBootstrap(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		for _, closed := range []bool{false, true} {
			t.Run(fmt.Sprintf("closed=%t/replaced=%t", closed, replaced), func(t *testing.T) {
				key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
				scheme := testScheme(t)
				objects := buildFreshDatabaseObjects(key, "payments")
				for _, o := range objects {
					switch object := o.(type) {
					case *platformApi.PostgresDatabase:
						if closed {
							object.Spec.Databases[0].AllowConnections = new(false)
						}
						object.Spec.Databases = append(object.Spec.Databases, platformApi.DatabaseDefinition{Name: "slow"})
					case *platformApi.PostgresCluster:
						object.Status.ManagedRolesStatus.Reconciled = append(object.Status.ManagedRolesStatus.Reconciled, adminRoleName("slow"), rwRoleName("slow"))
						for _, role := range []string{adminRoleName("slow"), rwRoleName("slow")} {
							object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: key.Name, UID: "postgresdb-uid"}
						}
					case *cnpgv1.Database:
						slow := object.DeepCopy()
						slow.Name = strings.Replace(object.Name, "payments", "slow", 1)
						slow.Spec.Name = "slow"
						slow.Spec.Owner = adminRoleName("slow")
						slow.UID = "slow-uid"
						objects = append(objects, slow)
					}
				}
				base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}, &platformApi.PostgresCluster{}, &cnpgv1.Database{}).WithObjects(objects...).Build()
				rc := &ReconcileContext{Client: base, APIReader: base, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(base), DatabaseProvisioner: testDatabaseProvisioner(base, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(base, base)}
				bootstrapCalls := 0
				bootstrap := func(context.Context, string, string, string) (ports.DBRepo, error) {
					bootstrapCalls++
					return &stubDBRepo{}, nil
				}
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
				bootstrapCalls = 0
				paymentName := db.Status.Databases[0].DatabaseRef.Name

				replaceDone := false
				c := base
				rc.DatabaseProvisioner = beforeDatabaseApply{DatabaseProvisioner: testDatabaseProvisioner(c, scheme), before: func() {
					if !replaced || replaceDone {
						return
					}
					current := new(cnpgv1.Database)
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: paymentName, Namespace: db.Namespace}, current))
					require.NoError(t, c.Delete(t.Context(), current))
					current.ResourceVersion, current.UID = "", "new-provider-identity"
					require.NoError(t, c.Create(t.Context(), current))
					replaceDone = true
				}}
				require.NoError(t, c.Get(t.Context(), key, db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, bootstrap)
				require.NoError(t, err)
				require.Equal(t, replaced, replaceDone)
				if !replaced {
					require.Zero(t, bootstrapCalls, "a stable provider identity must not repeat initial grants")
					require.True(t, db.Status.Databases[0].Ready)
					return
				}
				if closed {
					require.Zero(t, bootstrapCalls, "a replacement applied closed must not receive SQL bootstrap before the next open request is observed")
					require.False(t, db.Status.Databases[0].Ready)
					for range 5 {
						provider := new(cnpgv1.Database)
						require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: paymentName}, provider))
						provider.Status.Applied = new(true)
						provider.Status.ObservedGeneration = provider.Generation
						require.NoError(t, base.Status().Update(t.Context(), provider))
						require.NoError(t, base.Get(t.Context(), key, db))
						_, err = PostgresDatabaseService(t.Context(), rc, db, func(ctx context.Context, host, name, password string) (ports.DBRepo, error) {
							require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: paymentName}, provider))
							require.NotNil(t, provider.Spec.AllowConnections)
							require.True(t, *provider.Spec.AllowConnections, "replacement must be open during initial grants")
							bootstrapCalls++
							return &stubDBRepo{}, nil
						})
						require.NoError(t, err)
						if bootstrapCalls > 0 {
							break
						}
					}
				}
				require.Greater(t, bootstrapCalls, 0, "a newly observed provider UID must receive initial privileges before success publication")
			})
		}
	}
}

type beforeDatabaseApply struct {
	DatabaseProvisioner
	before func()
}

func (p beforeDatabaseApply) Apply(ctx context.Context, target dbtypes.ProvisionerTarget, desired []dbtypes.DesiredDatabase) (dbtypes.ApplyResult, error) {
	p.before()
	return p.DatabaseProvisioner.Apply(ctx, target, desired)
}
