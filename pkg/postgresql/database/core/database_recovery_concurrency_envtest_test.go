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
	"os"
	"path/filepath"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// The provider CRDs here exercise Kubernetes UID/generation/resource-version
// concurrency. They do not claim validation of the full CNPG schema or SQL.
func recoveryProviderCRD(kind, plural string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{Name: plural + ".postgresql.cnpg.io", Spec: apiextensionsv1.CustomResourceDefinitionSpec{
		Group: "postgresql.cnpg.io", Scope: apiextensionsv1.NamespaceScoped, Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, Plural: plural},
		Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", XPreserveUnknownFields: new(true)}, "status": {Type: "object", XPreserveUnknownFields: new(true)}}}}, Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}}}},
	}}
}

func TestTerminalClosureChecksEachActualWriteWithAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS for local concurrency envtest")
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "crd", "bases", "platform.splunk.com_postgresdatabases.yaml"))
	require.NoError(t, err)
	requestCRD := new(apiextensionsv1.CustomResourceDefinition)
	require.NoError(t, yaml.Unmarshal(data, requestCRD))
	environment := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{requestCRD, recoveryProviderCRD("Cluster", "clusters"), recoveryProviderCRD("Database", "databases")}}
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	api, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	for _, concurrent := range []string{"unchanged", "new intent", "replacement", "resource version"} {
		t.Run(concurrent, func(t *testing.T) {
			ns := &corev1.Namespace{GenerateName: "closure-siblings-"}
			require.NoError(t, api.Create(t.Context(), ns))
			db := &platformApi.PostgresDatabase{Name: "request", Namespace: ns.Name, Spec: platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Databases: []platformApi.DatabaseDefinition{{Name: "payments", AllowConnections: new(false)}, {Name: "archive", AllowConnections: new(false)}}}}
			require.NoError(t, api.Create(t.Context(), db))
			provider := &cnpgv1.Cluster{Name: "provider", Namespace: ns.Name}
			require.NoError(t, api.Create(t.Context(), provider))
			var databases []*cnpgv1.Database
			for _, definition := range db.Spec.Databases {
				actual := &cnpgv1.Database{Name: cnpgDatabaseResourceName(db, definition.Name, "provider"), Namespace: ns.Name, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(db, platformApi.GroupVersion.WithKind("PostgresDatabase"))}, Spec: cnpgv1.DatabaseSpec{Name: definition.Name, ClusterRef: corev1.LocalObjectReference{Name: provider.Name}, AllowConnections: new(true)}}
				require.NoError(t, api.Create(t.Context(), actual))
				actual.Status.Applied = new(true)
				actual.Status.ObservedGeneration = actual.Generation
				require.NoError(t, api.Status().Update(t.Context(), actual))
				databases = append(databases, actual)
			}
			firstGeneration := db.Generation
			writes := make(map[string]int)
			c := interceptor.NewClient(api, interceptor.Funcs{Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				actual, ok := obj.(*cnpgv1.Database)
				if !ok {
					return next.Update(ctx, obj, opts...)
				}
				writes[actual.Name]++
				if err := next.Update(ctx, obj, opts...); err != nil {
					return err
				}
				if actual.Name == databases[0].Name {
					switch concurrent {
					case "new intent":
						latest := new(platformApi.PostgresDatabase)
						require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(db), latest))
						latest.Spec.Databases[1].AllowConnections = new(true)
						require.NoError(t, api.Update(ctx, latest))
						require.Greater(t, latest.Generation, firstGeneration)
					case "replacement":
						later := new(cnpgv1.Database)
						require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(databases[1]), later))
						oldUID := later.UID
						require.NoError(t, api.Delete(ctx, later))
						later.ResourceVersion = ""
						later.UID = ""
						require.NoError(t, api.Create(ctx, later))
						require.NotEqual(t, oldUID, later.UID)
					case "resource version":
						later := new(cnpgv1.Database)
						require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(databases[1]), later))
						later.Labels = map[string]string{"concurrent": "writer"}
						require.NoError(t, api.Update(ctx, later))
					}
				}
				return nil
			}})
			rc := &ReconcileContext{Client: c, APIReader: c, Scheme: testScheme(t), Recorder: record.NewFakeRecorder(50), DatabaseProvisioner: testDatabaseProvisioner(c, testScheme(t)), DatabaseCloser: dbcnpg.NewDatabaseCloser(c, c)}
			r := &databaseReconciliation{db: db, rc: rc}
			result, err := r.reconcileTerminalClosedState(t.Context(), provider.Name, "provider")
			if concurrent == "new intent" {
				require.True(t, apierrors.IsConflict(err), "the attempted partial safety publication must retain its real status conflict")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, writes[databases[0].Name])
			if concurrent == "unchanged" {
				require.Equal(t, 1, writes[databases[1].Name])
			} else {
				require.Zero(t, writes[databases[1].Name])
			}
			require.True(t, result.Requeue || result.RequeueAfter > 0 || err != nil, "unacknowledged closure or stale intent needs another observation")
			first := new(cnpgv1.Database)
			require.NoError(t, api.Get(t.Context(), client.ObjectKeyFromObject(databases[0]), first))
			require.False(t, *first.Spec.AllowConnections)
			require.Greater(t, first.Generation, databases[0].Generation)
			require.Less(t, first.Status.ObservedGeneration, first.Generation)
		})
	}
}
