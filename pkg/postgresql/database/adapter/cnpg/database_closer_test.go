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
package cnpg

import (
	"context"
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func closureFixture(t *testing.T) (client.WithWatch, *platformApi.PostgresDatabase, *cnpgv1.Database, dbtypes.ProvisionerTarget, dbtypes.CloseDatabase) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	db := &platformApi.PostgresDatabase{Name: "request", Namespace: "dbs", UID: "request-uid", Generation: 7, Spec: platformApi.PostgresDatabaseSpec{Databases: []platformApi.DatabaseDefinition{{Name: "payments", AllowConnections: new(false)}}}}
	provider := &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "provider-uid"}
	actual := &cnpgv1.Database{Name: "request-payments", Namespace: db.Namespace, UID: "instance", Generation: 4, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(db, platformApi.GroupVersion.WithKind("PostgresDatabase"))}, Spec: cnpgv1.DatabaseSpec{Name: "payments", Owner: "original-owner", ClusterRef: corev1.LocalObjectReference{Name: provider.Name}, AllowConnections: new(true), ReclaimPolicy: cnpgv1.DatabaseReclaimRetain, ConnectionLimit: new(37)}, Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 4}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db, actual).WithObjects(db, provider, actual).Build()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
	target := dbtypes.ProvisionerTarget{Namespace: db.Namespace, PostgresDatabaseName: db.Name, PostgresDatabaseUID: string(db.UID), ProviderClusterName: provider.Name}
	request := dbtypes.CloseDatabase{Instance: dbtypes.DatabaseInstance{Name: "payments", ResourceName: actual.Name, UID: string(actual.UID)}, ResourceVersion: actual.ResourceVersion, RequestGeneration: db.Generation, ProviderUID: string(provider.UID)}
	return c, db, actual, target, request
}

func TestDatabaseCloserPreservesFieldsAndWaitsForAcknowledgement(t *testing.T) {
	base, _, actual, target, request := closureFixture(t)
	before := actual.DeepCopy()
	c := interceptor.NewClient(base, interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		t.Fatal("closure cannot create")
		return nil
	}, Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		obj.SetGeneration(obj.GetGeneration() + 1)
		return next.Update(ctx, obj, opts...)
	}})
	closer := NewDatabaseCloser(c, c)
	result, err := closer.CloseExisting(t.Context(), target, request)
	require.NoError(t, err)
	require.True(t, result.Pending)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
	require.False(t, *actual.Spec.AllowConnections)
	want := before.Spec.DeepCopy()
	want.AllowConnections = new(false)
	require.Equal(t, *want, actual.Spec)
	require.Equal(t, before.OwnerReferences, actual.OwnerReferences)
	request.ResourceVersion = actual.ResourceVersion
	result, err = closer.CloseExisting(t.Context(), target, request)
	require.NoError(t, err)
	require.True(t, result.Pending, "unacknowledged spec false is not completion")
	actual.Status.Applied = new(true)
	actual.Status.ObservedGeneration = actual.Generation
	require.NoError(t, base.Status().Update(t.Context(), actual))
	request.ResourceVersion = actual.ResourceVersion
	result, err = closer.CloseExisting(t.Context(), target, request)
	require.NoError(t, err)
	require.False(t, result.Pending)
}

func TestDatabaseCloserExtensionStateMatrix(t *testing.T) {
	for _, connections := range []string{"default", "open", "closed"} {
		for _, extensions := range []string{"none", "present", "removing", "removed"} {
			t.Run(connections+"/"+extensions, func(t *testing.T) {
				base, _, actual, target, request := closureFixture(t)
				switch connections {
				case "default":
					actual.Spec.AllowConnections = nil
				case "closed":
					actual.Spec.AllowConnections = new(false)
				}
				if extensions != "none" {
					ensure := cnpgv1.EnsurePresent
					if extensions != "present" {
						ensure = cnpgv1.EnsureAbsent
					}
					actual.Spec.Extensions = []cnpgv1.ExtensionSpec{{DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "pg_trgm", Ensure: ensure}}}
				}
				require.NoError(t, base.Update(t.Context(), actual))
				if extensions == "removing" {
					actual.Status.ObservedGeneration = actual.Generation - 1
					actual.Status.Applied = new(false)
					require.NoError(t, base.Status().Update(t.Context(), actual))
				}
				request.ResourceVersion = actual.ResourceVersion
				before := actual.DeepCopy()
				result, err := NewDatabaseCloser(base, base).CloseExisting(t.Context(), target, request)
				require.NoError(t, err)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
				if connections == "closed" {
					require.False(t, *actual.Spec.AllowConnections)
					require.Equal(t, before.Spec.Extensions, actual.Spec.Extensions, "terminal closure defers cleanup requiring reopening")
					require.Equal(t, extensions == "removing", result.Pending)
				} else if extensions == "present" || extensions == "removing" {
					require.True(t, *actual.Spec.AllowConnections)
					require.Equal(t, cnpgv1.EnsureAbsent, actual.Spec.Extensions[0].Ensure)
					require.True(t, result.Pending)
				} else {
					require.False(t, *actual.Spec.AllowConnections)
					require.Empty(t, actual.Spec.Extensions)
				}
			})
		}
	}
}

func TestDatabaseCloserRefusesUnverifiedResources(t *testing.T) {
	for _, change := range []string{"missing", "ownerless", "retained", "foreign", "replacement", "version", "removal", "terminating", "new request", "provider replaced", "provider unknown"} {
		t.Run(change, func(t *testing.T) {
			base, db, actual, target, request := closureFixture(t)
			switch change {
			case "missing":
				require.NoError(t, base.Delete(t.Context(), actual))
			case "ownerless", "retained":
				actual.OwnerReferences = nil
				if change == "retained" {
					actual.Annotations = map[string]string{"platform.splunk.com/retained-from": db.Name}
				}
				require.NoError(t, base.Update(t.Context(), actual))
				request.ResourceVersion = actual.ResourceVersion
			case "foreign":
				actual.OwnerReferences[0].UID = "foreign"
				require.NoError(t, base.Update(t.Context(), actual))
				request.ResourceVersion = actual.ResourceVersion
			case "replacement":
				request.Instance.UID = "old-instance"
			case "version":
				request.ResourceVersion = "stale"
			case "removal":
				actual.Spec.Ensure = cnpgv1.EnsureAbsent
				require.NoError(t, base.Update(t.Context(), actual))
				request.ResourceVersion = actual.ResourceVersion
			case "terminating":
				actual.Finalizers = []string{"example.com/hold"}
				require.NoError(t, base.Update(t.Context(), actual))
				require.NoError(t, base.Delete(t.Context(), actual))
				request.ResourceVersion = actual.ResourceVersion
			case "new request":
				db.Generation++
				db.Spec.Databases[0].AllowConnections = new(true)
				require.NoError(t, base.Update(t.Context(), db))
			case "provider replaced":
				request.ProviderUID = "old-provider"
			case "provider unknown":
				request.ProviderUID = ""
			}
			writes := 0
			c := interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return next.Update(ctx, obj, opts...)
			}, Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				t.Fatal("closure cannot create")
				return nil
			}})
			result, err := NewDatabaseCloser(c, c).CloseExisting(t.Context(), target, request)
			if change == "provider replaced" || change == "provider unknown" {
				unavailable, ok := errors.AsType[*dbtypes.ProviderObservationError](err)
				require.True(t, ok)
				require.Equal(t, change == "provider replaced", unavailable.Destroyed, "unverified identity alone is not destruction evidence")
			} else {
				require.NoError(t, err)
			}
			require.True(t, result.Pending)
			require.Zero(t, writes)
			if change == "removal" {
				require.Len(t, result.BootstrapInvalidations, 1)
			}
		})
	}
}
