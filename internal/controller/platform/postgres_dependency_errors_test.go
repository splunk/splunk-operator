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
)

func TestProviderFailureSurvivesStatusConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	db := &platformApi.PostgresDatabase{
		Name: "app", Namespace: "test", UID: "db", Generation: 7, Finalizers: []string{postgresDatabaseFinalizer},
		Spec: platformApi.PostgresDatabaseSpec{
			ClusterRef: corev1.LocalObjectReference{Name: "primary"},
			Databases:  []platformApi.DatabaseDefinition{{Name: "app"}},
		},
		Status: platformApi.PostgresDatabaseStatus{
			Phase: new("Ready"), ObservedGeneration: new(int64(7)),
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "DatabaseReady", ObservedGeneration: 7}},
		},
	}
	parent := &platformApi.PostgresCluster{Name: "primary", Namespace: "test", Status: platformApi.PostgresClusterStatus{Phase: new("Ready"), ProvisionerRef: &corev1.ObjectReference{Name: "primary-cnpg", Kind: "Cluster", APIVersion: cnpgv1.SchemeGroupVersion.String()}}}
	providerFailure := errors.New("provider lookup unavailable")
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresdatabases"}, db.Name, errors.New("changed"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db).WithObjects(db, parent).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cnpgv1.Cluster); ok {
				return providerFailure
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if name == "status" {
				if d, ok := obj.(*platformApi.PostgresDatabase); ok && meta.IsStatusConditionFalse(d.Status.Conditions, "Ready") {
					return conflict
				}
			}
			return c.SubResource(name).Update(ctx, obj, opts...)
		},
	}).Build()
	r := &PostgresDatabaseReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(30), CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return nil })}
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(db)})
	require.ErrorIs(t, err, providerFailure, "provider failure must survive independently failing status write; got result=%+v", result)
	require.ErrorIs(t, err, conflict)
}
