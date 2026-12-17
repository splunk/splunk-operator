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
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	clustercore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core"
	identityadapter "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/identity"
	sharedreconcile "github.com/splunk/splunk-operator/pkg/postgresql/shared/reconcile"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestCNPGPublicationFailureRetriesBeforeTerminalSecretPolicy(t *testing.T) {
	for _, failure := range []string{"none", "conflict", "rejected"} {
		t.Run(failure, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, platformApi.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, cnpgv1.AddToScheme(scheme))
			db := &platformApi.PostgresDatabase{
				Name: "app", Namespace: "test", UID: "db", Generation: 7, Finalizers: []string{postgresDatabaseFinalizer},
				Spec: platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Databases: []platformApi.DatabaseDefinition{{Name: "app", PasswordConfig: &platformApi.PasswordConfig{ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "missing-admin"}, ExternalRWSecretRef: corev1.LocalObjectReference{Name: "missing-rw"}}}}},
				Status: platformApi.PostgresDatabaseStatus{Phase: new("Ready"), ObservedGeneration: new(int64(7)), Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "DatabaseReady", ObservedGeneration: 7},
					{Type: "CNPGAvailable", Status: metav1.ConditionFalse, Reason: "CNPGUnavailable", ObservedGeneration: 7},
				}},
			}
			parent := &platformApi.PostgresCluster{Name: "primary", Namespace: "test", Status: platformApi.PostgresClusterStatus{Phase: new("Ready"), ProvisionerRef: &corev1.ObjectReference{Name: "primary-cnpg", Kind: "Cluster", APIVersion: cnpgv1.SchemeGroupVersion.String()}}}
			provider := &cnpgv1.Cluster{Name: "primary-cnpg", Namespace: "test"}
			rejected := errors.New("availability publication rejected")
			var publicationErr error
			switch failure {
			case "conflict":
				publicationErr = apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresdatabases"}, db.Name, errors.New("changed"))
			case "rejected":
				publicationErr = rejected
			}
			failPublication := publicationErr != nil
			patches := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db).WithObjects(db, parent, provider).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, name string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if name == "status" {
						patches++
						if failPublication {
							return publicationErr
						}
					}
					return c.SubResource(name).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &PostgresDatabaseReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return nil })}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(db)}
			result, err := r.Reconcile(t.Context(), request)
			require.Positive(t, patches)
			stored := new(platformApi.PostgresDatabase)
			require.NoError(t, c.Get(t.Context(), request.NamespacedName, stored))
			secretCondition := meta.FindStatusCondition(stored.Status.Conditions, "SecretsReady")
			require.NotNil(t, secretCondition)
			require.Contains(t, secretCondition.Message, "missing-admin", "the independent terminal diagnosis remains published")
			if failure == "none" {
				require.True(t, errors.Is(err, reconcile.TerminalError(nil)))
				require.Zero(t, result)
			} else {
				require.False(t, errors.Is(err, reconcile.TerminalError(nil)), "a failed availability publication must remain retryable")
				require.True(t, err != nil || result.Requeue || result.RequeueAfter > 0, "controller-runtime must receive a retryable outcome")
				if failure == "rejected" {
					require.ErrorIs(t, err, rejected)
				}
				require.True(t, meta.IsStatusConditionFalse(stored.Status.Conditions, "CNPGAvailable"))
				failPublication = false
				result, err = r.Reconcile(t.Context(), request)
				require.True(t, errors.Is(err, reconcile.TerminalError(nil)), "after publication succeeds, the missing Secret retains its normal terminal policy")
				require.Zero(t, result)
				require.NoError(t, c.Get(t.Context(), request.NamespacedName, stored))
			}
			require.True(t, meta.IsStatusConditionTrue(stored.Status.Conditions, "CNPGAvailable"))
		})
	}
}

func TestCNPGDependencyRetryPrecedence(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, "app", errors.New("changed"))
	publicationFailure := errors.New("publication rejected")
	businessFailure := errors.New("database observation failed")
	terminal := reconcile.TerminalError(errors.New("external Secret missing"))
	for _, tc := range []struct {
		name                   string
		publication, core      error
		terminal, conflictOnly bool
	}{
		{name: "terminal alone", core: terminal, terminal: true},
		{name: "conflict and terminal", publication: conflict, core: terminal, conflictOnly: true},
		{name: "failure and terminal", publication: publicationFailure, core: terminal},
		{name: "mixed nonterminal", publication: conflict, core: errors.Join(businessFailure, conflict)},
		{name: "pure conflict", publication: conflict, core: errors.Join(conflict), conflictOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := combineCNPGDependencyError(tc.publication, tc.core)
			require.Equal(t, tc.terminal, errors.Is(err, reconcile.TerminalError(nil)))
			require.Equal(t, tc.conflictOnly, sharedreconcile.IsPureConflict(err))
			if tc.publication != nil {
				require.ErrorIs(t, err, tc.publication)
			}
			if tc.core != nil {
				require.Contains(t, err.Error(), tc.core.Error())
			}
			if errors.Is(tc.core, businessFailure) {
				require.ErrorIs(t, err, businessFailure)
			}
		})
	}
}

func TestClusterCNPGPublicationFailureRetriesBeforeTerminalSecretPolicy(t *testing.T) {
	for _, failure := range []string{"none", "conflict", "rejected"} {
		t.Run(failure, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, platformApi.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, cnpgv1.AddToScheme(scheme))
			class := newClassFixture("retry-class")
			cluster := newClassClusterFixture("test", "primary", class.Name)
			cluster.UID, cluster.Generation = "cluster-owner", 1
			cluster.Finalizers = []string{clustercore.PostgresClusterFinalizerName}
			cluster.Spec.PasswordConfig = &platformApi.SuperuserPasswordConfig{SuperuserExternalSecretRef: corev1.LocalObjectReference{Name: "missing-superuser"}}
			cluster.Status = platformApi.PostgresClusterStatus{Phase: new("Ready"), ObservedGeneration: new(int64(1)), Conditions: []metav1.Condition{{Type: "CNPGAvailable", Status: metav1.ConditionFalse, Reason: "CNPGUnavailable", ObservedGeneration: 1}}}
			rejected := errors.New("cluster availability publication rejected")
			var publicationErr error
			switch failure {
			case "conflict":
				publicationErr = apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresclusters"}, cluster.Name, errors.New("changed"))
			case "rejected":
				publicationErr = rejected
			}
			failPublication := publicationErr != nil
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, class).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, name string, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if name == "status" && failPublication {
						return publicationErr
					}
					return c.SubResource(name).Patch(ctx, object, patch, opts...)
				},
			}).Build()
			r := &PostgresClusterReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), IdentityResolver: identityadapter.NewIdentityResolver(), CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return nil })}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
			result, err := r.Reconcile(t.Context(), request)
			if failure != "none" {
				require.False(t, errors.Is(err, reconcile.TerminalError(nil)))
				require.True(t, err != nil || result.Requeue || result.RequeueAfter > 0)
				if failure == "rejected" {
					require.ErrorIs(t, err, rejected)
				}
				failPublication = false
				result, err = r.Reconcile(t.Context(), request)
			}
			require.True(t, errors.Is(err, reconcile.TerminalError(nil)), "after health publication, missing Secret remains terminal: %v", err)
			require.Zero(t, result)
			stored := new(platformApi.PostgresCluster)
			require.NoError(t, c.Get(t.Context(), request.NamespacedName, stored))
			require.True(t, meta.IsStatusConditionTrue(stored.Status.Conditions, "CNPGAvailable"))
			require.True(t, meta.IsStatusConditionFalse(stored.Status.Conditions, "SecretsReady"))
		})
	}
}
