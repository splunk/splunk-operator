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

package controller

import (
	"context"
	"fmt"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCNPGStatusFailureDoesNotPreventClosure(t *testing.T) {
	for _, test := range []struct {
		name              string
		conflict, missing bool
	}{
		{name: "rejected status"},
		{name: "conflicting status", conflict: true},
		{name: "rejected status with missing database", missing: true},
		{name: "conflicting status with missing database", conflict: true, missing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, platformApi.AddToScheme(scheme))
			require.NoError(t, cnpgv1.AddToScheme(scheme))
			database := &platformApi.PostgresDatabase{
				Name: "failed", Namespace: "test", UID: "database-uid", Generation: 7, Finalizers: []string{postgresDatabaseFinalizer},
				Spec: platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Databases: []platformApi.DatabaseDefinition{{Name: "payments", AllowConnections: new(false)}}},
				Status: platformApi.PostgresDatabaseStatus{Phase: new("Failed"), ObservedGeneration: new(int64(7)), ReconcileFailureType: "Privileges", Conditions: []metav1.Condition{
					{Type: "PrivilegesReady", Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailure", ObservedGeneration: 7},
					{Type: "CNPGAvailable", Status: metav1.ConditionFalse, Reason: "CNPGUnavailable", ObservedGeneration: 7},
				}},
			}
			parent := &platformApi.PostgresCluster{Name: "primary", Namespace: "test", Status: platformApi.PostgresClusterStatus{Phase: new("Ready"), ProvisionerRef: &corev1.ObjectReference{Name: "primary", UID: "provider-uid", Kind: "Cluster", APIVersion: cnpgv1.SchemeGroupVersion.String()}}}
			rejected := fmt.Errorf("health status rejected")
			var statusErr error = rejected
			if test.conflict {
				statusErr = apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresdatabases"}, database.Name, rejected)
			}
			patches, creates, updates := 0, 0, 0
			objects := []client.Object{database, parent, &cnpgv1.Cluster{Name: "primary", Namespace: "test", UID: "provider-uid"}}
			existing := closureDatabaseFixture(database)
			if !test.missing {
				objects = append(objects, existing)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(database).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, next client.WithWatch, object client.Object, opts ...client.CreateOption) error {
					if _, ok := object.(*cnpgv1.Database); ok {
						creates++
					}
					return next.Create(ctx, object, opts...)
				},
				Update: func(ctx context.Context, next client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					if _, ok := object.(*cnpgv1.Database); ok {
						updates++
					}
					return next.Update(ctx, object, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, name string, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if name == "status" {
						patches++
						return statusErr
					}
					return c.SubResource(name).Patch(ctx, object, patch, opts...)
				},
			}).Build()
			r := &PostgresDatabaseReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20), CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return nil })}
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(database)})
			require.Positive(t, patches, "the rejected dependency publication must be exercised")
			if test.conflict {
				require.NoError(t, err)
				require.True(t, result.Requeue)
			} else {
				require.ErrorIs(t, err, rejected)
			}
			var providers cnpgv1.DatabaseList
			require.NoError(t, c.List(t.Context(), &providers))
			require.Zero(t, creates, "terminal recovery cannot create a missing database")
			if test.missing {
				require.Empty(t, providers.Items)
				require.Zero(t, updates)
				return
			}
			require.Positive(t, updates, "a failed dependency status write cannot suppress an authorized close")
			require.Len(t, providers.Items, 1)
			require.Equal(t, existing.UID, providers.Items[0].UID)
			require.Equal(t, existing.OwnerReferences, providers.Items[0].OwnerReferences)
			require.NotNil(t, providers.Items[0].Spec.AllowConnections)
			require.False(t, *providers.Items[0].Spec.AllowConnections)
		})
	}
}

func TestTerminalClosureConflictPreservesReadinessError(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	database := &platformApi.PostgresDatabase{
		Name: "failed", Namespace: "test", UID: "database-uid", Generation: 7, Finalizers: []string{postgresDatabaseFinalizer},
		Spec: platformApi.PostgresDatabaseSpec{
			ClusterRef: corev1.LocalObjectReference{Name: "primary"},
			Databases:  []platformApi.DatabaseDefinition{{Name: "payments", AllowConnections: new(false)}},
		},
		Status: platformApi.PostgresDatabaseStatus{
			Phase: new("Failed"), ObservedGeneration: new(int64(7)), ReconcileFailureType: "Privileges",
			Conditions: []metav1.Condition{{Type: "PrivilegesReady", Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailure", ObservedGeneration: 7}},
		},
	}
	parent := &platformApi.PostgresCluster{Name: "primary", Namespace: "test", Status: platformApi.PostgresClusterStatus{Phase: new("Ready"), ProvisionerRef: &corev1.ObjectReference{Name: "primary", UID: "provider-uid", Kind: "Cluster", APIVersion: cnpgv1.SchemeGroupVersion.String()}}}
	rejected := fmt.Errorf("readiness status rejected")
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "postgresql.cnpg.io", Resource: "databases"}, "payments", fmt.Errorf("changed"))
	closureAttempts, creates := 0, 0
	existing := closureDatabaseFixture(database)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(database).WithObjects(database, parent, existing, &cnpgv1.Cluster{Name: "primary", Namespace: "test", UID: "provider-uid"}).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
			if db, ok := object.(*platformApi.PostgresDatabase); ok && name == "status" {
				for _, condition := range db.Status.Conditions {
					if condition.Type == "ClusterReady" {
						return rejected
					}
				}
			}
			return c.SubResource(name).Update(ctx, object, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			if _, ok := object.(*cnpgv1.Database); ok {
				creates++
			}
			return c.Create(ctx, object, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			if requested, ok := object.(*cnpgv1.Database); ok {
				require.Equal(t, existing.UID, requested.UID)
				require.Equal(t, existing.OwnerReferences, requested.OwnerReferences)
				require.NotNil(t, requested.Spec.AllowConnections)
				require.False(t, *requested.Spec.AllowConnections)
				closureAttempts++
				return conflict
			}
			return c.Update(ctx, object, opts...)
		},
	}).Build()
	r := &PostgresDatabaseReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20), CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return nil })}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(database)})
	require.Positive(t, closureAttempts, "must reach the injected closure conflict")
	require.Zero(t, creates)
	require.ErrorIs(t, err, rejected, "status rejection must remain visible when a separate closure update conflicts")
	require.ErrorIs(t, err, conflict)
}

func closureDatabaseFixture(owner *platformApi.PostgresDatabase) *cnpgv1.Database {
	return &cnpgv1.Database{
		Name: "failed-payments", Namespace: owner.Namespace, UID: "payments-uid", Generation: 1,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, platformApi.GroupVersion.WithKind("PostgresDatabase"))},
		Spec:            cnpgv1.DatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: owner.Spec.ClusterRef.Name}, Name: "payments", AllowConnections: new(true)},
	}
}
