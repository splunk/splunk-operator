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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalClosureSurvivesReadinessStatusFailure(t *testing.T) {
	rejected := errors.New("readiness status rejected")
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresdatabases"}, "payments", errors.New("changed"))
	closureFailure := errors.New("closure rejected")
	for _, statusErr := range []error{nil, rejected, conflict} {
		name := "successful status"
		if statusErr != nil {
			name = statusErr.Error()
		}
		for _, closing := range []string{"closed", "pending", "failed"} {
			t.Run(name+"/"+closing, func(t *testing.T) {
				db := &platformApi.PostgresDatabase{
					Name: "payments", Namespace: "dbs", UID: "request-uid", Generation: 7,
					Spec: platformApi.PostgresDatabaseSpec{
						ClusterRef: corev1.LocalObjectReference{Name: "primary"},
						Databases:  []platformApi.DatabaseDefinition{{Name: "payments", AllowConnections: new(false)}},
					},
					Status: platformApi.PostgresDatabaseStatus{
						Phase: new("Failed"), ObservedGeneration: new(int64(7)), ReconcileFailureType: reconcileFailurePrivileges,
						Conditions: []metav1.Condition{{Type: string(privilegesReady), Status: metav1.ConditionFalse, Reason: string(reasonPrivilegesTerminalFailure), ObservedGeneration: 7}},
					},
				}
				c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "primary", Namespace: db.Namespace}).
					WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
						if name == "status" && statusErr != nil {
							return statusErr
						}
						return c.Status().Update(ctx, object, opts...)
					}}).Build()
				provisioner := &stubDatabaseProvisioner{applyResult: dbtypes.ApplyResult{Expected: []dbtypes.ExpectedDatabase{{Name: "payments", UID: "payments-provider", Generation: 3}}}}
				if closing == "closed" {
					provisioner.observation.Databases = []dbtypes.ObservedDatabase{{Name: "payments", UID: "payments-provider", Found: true, Applied: true, ObservedGeneration: 3}}
				}
				if closing == "failed" {
					provisioner.applyErr = closureFailure
				}
				closer := stubClosureDependencies(db, provisioner)
				closer.result.Pending = closing != "closed"
				closer.err = provisioner.applyErr
				facts := dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: testResolvedClusterCard("primary", "dbs", "primary")}
				r := &databaseReconciliation{db: db, rc: &ReconcileContext{
					Client: c, APIReader: c, Recorder: record.NewFakeRecorder(10), DatabaseProvisioner: provisioner, DatabaseCloser: closer,
					ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) { return facts, nil }),
				}}
				result, err, stop := r.recoverTerminalFailure(t.Context())
				require.True(t, stop)
				require.Len(t, closer.requests, 1, "the requested closure must be attempted even if readiness status publication fails")
				require.Equal(t, "payments", closer.requests[0].Instance.Name)
				require.Empty(t, provisioner.desired, "terminal execution cannot use general Apply")
				require.Equal(t, "Failed", *db.Status.Phase)
				require.Equal(t, reconcileFailurePrivileges, db.Status.ReconcileFailureType)
				if statusErr == rejected {
					require.ErrorIs(t, err, rejected)
				}
				if statusErr == conflict && closing != "failed" {
					require.True(t, result.Requeue || err != nil, "status conflict must remain retryable")
				}
				switch closing {
				case "failed":
					require.ErrorIs(t, err, closureFailure)
				case "pending":
					require.True(t, result.RequeueAfter > 0 || result.Requeue || err != nil, "pending closure remains retryable")
				case "closed":
					if statusErr == nil {
						require.NoError(t, err)
					}
				}
			})
		}
	}
}

func verifiedServingDatabase() *platformApi.PostgresDatabase {
	db := &platformApi.PostgresDatabase{Name: "payments", Namespace: "dbs", Generation: 7,
		Spec: platformApi.PostgresDatabaseSpec{Databases: []platformApi.DatabaseDefinition{{Name: "payments"}}},
		Status: platformApi.PostgresDatabaseStatus{Phase: new("Ready"), ObservedGeneration: new(int64(7)),
			Conditions: []metav1.Condition{{Type: string(readyCondition), Status: metav1.ConditionTrue, Reason: string(reasonDatabaseReady), Message: "All PostgresDatabase checks passed", ObservedGeneration: 7}}},
	}
	db.Status.Databases = populateDatabaseStatusForEnvironment(db, "primary", true, true)
	return db
}

func TestPositiveDatabaseObservationPreservesVerifiedServingState(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mutate      func(*platformApi.PostgresDatabase)
		observation metav1.ConditionStatus
		ready       bool
	}{
		{name: "verified", observation: metav1.ConditionTrue, ready: true},
		{name: "changed generation", mutate: func(d *platformApi.PostgresDatabase) { d.Generation++ }, observation: metav1.ConditionTrue},
		{name: "terminal recovery marker", mutate: func(d *platformApi.PostgresDatabase) { d.Status.ReconcileFailureType = reconcileFailurePrivileges }, observation: metav1.ConditionTrue},
		{name: "not previously ready", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Phase = new("Pending") }, observation: metav1.ConditionTrue},
		{name: "unknown readiness", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Conditions[0].Status = metav1.ConditionUnknown }, observation: metav1.ConditionTrue},
		{name: "stale ready condition", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Conditions[0].ObservedGeneration-- }, observation: metav1.ConditionTrue},
		{name: "deleting", mutate: func(d *platformApi.PostgresDatabase) { d.DeletionTimestamp = new(metav1.Now()) }, observation: metav1.ConditionTrue},
		{name: "actual blocker", observation: metav1.ConditionFalse},
		{name: "unknown observation", observation: metav1.ConditionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := verifiedServingDatabase()
			if tc.mutate != nil {
				tc.mutate(db)
			}
			applyStatus(db, clusterReady, tc.observation, reasonClusterAvailable, "cluster observation", provisioningDBPhase)
			require.Equal(t, tc.ready, *db.Status.Phase == string(readyDBPhase))
			require.Equal(t, tc.ready, meta.IsStatusConditionTrue(db.Status.Conditions, string(readyCondition)))
		})
	}
}

func TestCredentialPublicationRetainsOnlyVerifiedDatabaseReadiness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*platformApi.PostgresDatabase)
		ready  bool
	}{
		{name: "verified", ready: true},
		{name: "verified partial failure", mutate: func(d *platformApi.PostgresDatabase) {
			d.Status.Phase = new("Failed")
			d.Status.Conditions[0].Status = metav1.ConditionFalse
		}, ready: true},
		{name: "negative publication without phase", mutate: func(d *platformApi.PostgresDatabase) {
			d.Status.Phase = nil
			d.Status.Conditions[0].Status = metav1.ConditionFalse
		}},
		{name: "negative publication with unknown phase", mutate: func(d *platformApi.PostgresDatabase) {
			d.Status.Phase = new("Unrecognized")
			d.Status.Conditions[0].Status = metav1.ConditionFalse
		}},
		{name: "negative publication with Ready phase", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Conditions[0].Status = metav1.ConditionFalse }},
		{name: "changed generation", mutate: func(d *platformApi.PostgresDatabase) { d.Generation++ }},
		{name: "terminal recovery marker", mutate: func(d *platformApi.PostgresDatabase) { d.Status.ReconcileFailureType = reconcileFailurePrivileges }},
		{name: "not previously ready", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Phase = new("Pending") }},
		{name: "unknown aggregate readiness", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Conditions[0].Status = metav1.ConditionUnknown }},
		{name: "stale ready condition", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Conditions[0].ObservedGeneration-- }},
		{name: "informational row message", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Databases[0].Message = "recorded ready proof" }, ready: true},
		{name: "reported database failure", mutate: func(d *platformApi.PostgresDatabase) {
			d.Status.Databases[0].Ready = false
			d.Status.Databases[0].Message = "database is unavailable"
		}},
		{name: "not ready row", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Databases[0].Ready = false }},
		{name: "incomplete row", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Databases[0].DatabaseRef = nil }},
		{name: "missing row", mutate: func(d *platformApi.PostgresDatabase) { d.Status.Databases = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := verifiedServingDatabase()
			if tc.mutate != nil {
				tc.mutate(db)
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).Build()
			require.NoError(t, persistDatabaseInfos(t.Context(), c, nil, db, true, "primary"))
			require.Len(t, db.Status.Databases, 1)
			require.Equal(t, tc.ready, db.Status.Databases[0].Ready)
		})
	}
}

func TestCredentialPublicationDoesNotPromoteOtherDatabaseRows(t *testing.T) {
	db := verifiedServingDatabase()
	db.Spec.Databases = append(db.Spec.Databases, platformApi.DatabaseDefinition{Name: "not-ready"}, platformApi.DatabaseDefinition{Name: "new"})
	db.Status.Databases = append(db.Status.Databases, platformApi.DatabaseInfo{Name: "not-ready", DatabaseRef: &corev1.LocalObjectReference{Name: "not-ready"}})
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).Build()
	require.NoError(t, persistDatabaseInfos(t.Context(), c, nil, db, true, "primary"))
	require.Len(t, db.Status.Databases, 3)
	require.True(t, db.Status.Databases[0].Ready)
	require.False(t, db.Status.Databases[1].Ready)
	require.False(t, db.Status.Databases[2].Ready)
}

func TestProviderFailureWithdrawsVerifiedDatabaseReadiness(t *testing.T) {
	for _, failure := range []string{"missing", "replaced", "read failed"} {
		t.Run(failure, func(t *testing.T) {
			key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
			scheme := testScheme(t)
			objects := buildFreshDatabaseObjects(key, "payments")
			for _, object := range objects {
				switch o := object.(type) {
				case *platformApi.PostgresCluster:
					o.Status.ProvisionerRef.UID = "original-provider"
				case *cnpgv1.Cluster:
					o.UID = "original-provider"
				}
			}
			readFailure := errors.New("provider read failed")
			failRead := false
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if _, ok := object.(*cnpgv1.Cluster); ok && failRead {
						return readFailure
					}
					return c.Get(ctx, key, object, opts...)
				}}).Build()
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
			provider := &cnpgv1.Cluster{Name: "primary-cnpg", Namespace: key.Namespace}
			switch failure {
			case "missing", "replaced":
				require.NoError(t, c.Delete(t.Context(), provider))
				if failure == "replaced" {
					provider.UID = "replacement-provider"
					require.NoError(t, c.Create(t.Context(), provider))
				}
			case "read failed":
				failRead = true
			}
			require.NoError(t, c.Get(t.Context(), key, db))
			_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
				t.Fatal("provider failure must stop before privilege bootstrap")
				return nil, nil
			})
			require.Error(t, err)
			if failure == "read failed" {
				require.ErrorIs(t, err, readFailure)
			}
			require.NoError(t, c.Get(t.Context(), key, db))
			require.True(t, meta.IsStatusConditionFalse(db.Status.Conditions, "Ready"), "actual provider failure must withdraw readiness even when its SOK parent remains Ready")
			require.Equal(t, "Pending", *db.Status.Phase)
			condition := meta.FindStatusCondition(db.Status.Conditions, string(clusterReady))
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, string(reasonClusterInfoFetchFailed), condition.Reason)
		})
	}
}
