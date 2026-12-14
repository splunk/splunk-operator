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
	"testing"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGlobalReadinessFailuresWithdrawRowsInEveryPublication(t *testing.T) {
	for _, test := range []struct {
		name string
		fail func(*databaseReconciliation, context.Context, error) (ctrl.Result, error, bool)
	}{
		{"provider", (*databaseReconciliation).providerObservationFailed},
		{"endpoints", (*databaseReconciliation).handleEndpointResolutionFailure},
		{"configmap", (*databaseReconciliation).handleConfigMapFailure},
		{"provisioning", (*databaseReconciliation).handleDatabaseProvisioningError},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := &platformv1alpha1.PostgresDatabase{
				Name: "payments", Namespace: "dbs", Generation: 3,
				Status: platformv1alpha1.PostgresDatabaseStatus{
					Phase: new(string(readyDBPhase)), ObservedGeneration: new(int64(3)),
					Databases: []platformv1alpha1.DatabaseInfo{{Name: "payments", Ready: true,
						DatabaseRef: &corev1.LocalObjectReference{Name: "payments-db"}, DatabaseUID: "database-uid",
						ConfigMapRef:    &corev1.LocalObjectReference{Name: "payments-config"},
						RWUserSecretRef: &corev1.SecretKeySelector{Name: "payments-rw", Key: "password"},
					}},
				},
			}
			var published []platformv1alpha1.PostgresDatabaseStatus
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, next client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if current, ok := obj.(*platformv1alpha1.PostgresDatabase); ok && subresource == "status" {
							published = append(published, *current.Status.DeepCopy())
						}
						return next.Status().Update(ctx, obj, opts...)
					},
				}).Build()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			rows := db.Status.DeepCopy().Databases
			rows[0].Ready = false
			r := &databaseReconciliation{db: db, wasReady: true, rc: &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10)}}
			cause := errors.New("prerequisite unavailable")
			_, err, stop := test.fail(r, t.Context(), cause)
			require.ErrorIs(t, err, cause)
			require.True(t, stop)
			require.NotEmpty(t, published)
			for _, status := range published {
				require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(status.Conditions, string(readyCondition)).Status)
				require.Equal(t, rows, status.Databases, "invalidate readiness without discarding references or bootstrap identity")
			}
		})
	}
}

func TestPrivilegeFailuresPublishOnlyAttemptedRowsAtomically(t *testing.T) {
	for _, test := range []struct {
		name     string
		terminal bool
		all      bool
		unscoped bool
	}{
		{name: "retryable bootstrap"},
		{name: "terminal bootstrap", terminal: true},
		{name: "retryable stale terminal fallback", all: true},
		{name: "terminal stale terminal fallback", all: true, terminal: true},
		{name: "retryable unknown scope", unscoped: true},
		{name: "terminal unknown scope", unscoped: true, terminal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := &platformv1alpha1.PostgresDatabase{
				Name: "payments", Namespace: "dbs", Generation: 3,
				Spec: platformv1alpha1.PostgresDatabaseSpec{Databases: []platformv1alpha1.DatabaseDefinition{
					{Name: "established", AllowConnections: new(false)},
					{Name: "unready"},
					{Name: "newdb", AllowConnections: new(false)},
				}},
				Status: platformv1alpha1.PostgresDatabaseStatus{
					Phase: new(string(readyDBPhase)), ObservedGeneration: new(int64(3)),
				},
			}
			for _, definition := range db.Spec.Databases {
				db.Status.Databases = append(db.Status.Databases, platformv1alpha1.DatabaseInfo{
					Name: definition.Name, Ready: definition.Name != "unready", Message: definition.Name + " prior message",
					DatabaseRef: &corev1.LocalObjectReference{Name: definition.Name + "-database"}, DatabaseUID: "provider-" + types.UID(definition.Name),
					ConfigMapRef:    &corev1.LocalObjectReference{Name: definition.Name + "-config"},
					RWUserSecretRef: &corev1.SecretKeySelector{Name: definition.Name + "-rw", Key: "password"},
					Roles:           []platformv1alpha1.DatabaseRoleInfo{{Name: definition.Name + "_rw", Exists: true}},
				})
			}
			before := db.Status.DeepCopy()
			var published []platformv1alpha1.PostgresDatabaseStatus
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).
				WithObjects(db, &corev1.Secret{Name: "superuser", Namespace: db.Namespace, Data: map[string][]byte{"password": []byte("secret")}}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if current, ok := obj.(*platformv1alpha1.PostgresDatabase); ok && name == "status" {
							published = append(published, *current.Status.DeepCopy())
						}
						return next.Status().Update(ctx, obj, opts...)
					},
				}).Build()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			grantErr := errors.New("grant unavailable")
			if test.terminal {
				grantErr = ErrTerminal
			}
			var attempted []string
			provisioner := &stubDatabaseProvisioner{}
			r := &databaseReconciliation{
				db: db, wasReady: true, retryAfterStaleReconcileFailure: test.all,
				rc:           &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10), DatabaseProvisioner: provisioner},
				clusterFacts: dbclusterinfo.ResolvedClusterFacts{SuperUserSecretRef: &corev1.SecretKeySelector{Name: "superuser", Key: "password"}},
				newDBRepo: func(_ context.Context, _, name, _ string) (ports.DBRepo, error) {
					attempted = append(attempted, name)
					return &stubDBRepo{execErr: grantErr}, nil
				},
			}
			if !test.all {
				r.provisioningResult.bootstrap = db.Spec.Databases[2:]
			}
			var err error
			var stop bool
			if test.unscoped {
				_, err, stop = r.handlePrivilegesError(t.Context(), grantErr, nil)
			} else {
				_, err, stop = r.reconcilePrivileges(t.Context())
				if test.all {
					require.Equal(t, []string{"established", "unready", "newdb"}, attempted)
				} else {
					require.Equal(t, []string{"newdb"}, attempted, "established closed databases must not be contacted during new-database bootstrap")
				}
			}
			require.True(t, stop)
			if test.terminal {
				require.NoError(t, err)
				require.Equal(t, reconcileFailurePrivileges, db.Status.ReconcileFailureType)
				require.Len(t, provisioner.desired, 2)
				for _, desired := range provisioner.desired {
					require.Equal(t, new(false), desired.Mutable.AllowConnections, "terminal failure restores the requested closed state")
				}
			} else {
				require.Error(t, err)
			}
			require.Len(t, published, 1, "the condition and scoped row failure must share one publication")
			failure := meta.FindStatusCondition(published[0].Conditions, string(privilegesReady))
			require.NotNil(t, failure)
			require.Equal(t, metav1.ConditionFalse, failure.Status)
			require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(published[0].Conditions, string(readyCondition)).Status)
			for i := range before.Databases {
				if test.all || test.unscoped || before.Databases[i].Name == "newdb" {
					before.Databases[i].Ready = false
				}
			}
			require.Equal(t, before.Databases, published[0].Databases, "unaffected readiness/messages and every reference, UID and bootstrap receipt must survive")
		})
	}
}

func TestPartialDatabaseWaitPublishesAffectedRowsWithTheCondition(t *testing.T) {
	db := &platformv1alpha1.PostgresDatabase{Name: "payments", Namespace: "dbs", Generation: 3,
		Spec: platformv1alpha1.PostgresDatabaseSpec{Databases: []platformv1alpha1.DatabaseDefinition{{Name: "payments"}, {Name: "analytics"}}},
		Status: platformv1alpha1.PostgresDatabaseStatus{Phase: new(string(readyDBPhase)), ObservedGeneration: new(int64(3)),
			Databases: []platformv1alpha1.DatabaseInfo{
				{Name: "payments", Ready: true, DatabaseUID: "payments-uid"},
				{Name: "analytics", Ready: true, DatabaseUID: "analytics-uid"},
			},
		},
	}
	var published []platformv1alpha1.PostgresDatabaseStatus
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if current, ok := obj.(*platformv1alpha1.PostgresDatabase); ok && name == "status" {
					published = append(published, *current.Status.DeepCopy())
				}
				return next.Status().Update(ctx, obj, opts...)
			},
		}).Build()
	r := &databaseReconciliation{db: db, wasReady: true, rc: &ReconcileContext{Client: c, Recorder: record.NewFakeRecorder(10)}}
	for _, waiting := range []string{"analytics", "payments"} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		published = nil
		_, err, stop := r.waitForDatabases(t.Context(), databaseProvisioningResult{
			// Keep the aggregate message unchanged on the second pass: only the
			// row proof changes, and must still be persisted atomically.
			notReady: []string{"provider"}, reasons: map[string]string{waiting: "Waiting for CNPG"},
		})
		require.NoError(t, err)
		require.True(t, stop)
		require.Len(t, published, 1, "conditions and row readiness must share one publication")
		require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(published[0].Conditions, string(readyCondition)).Status)
		for _, row := range published[0].Databases {
			require.Equal(t, row.Name != waiting, row.Ready, "unaffected databases retain readiness")
			require.EqualValues(t, row.Name+"-uid", row.DatabaseUID)
		}
	}
}
