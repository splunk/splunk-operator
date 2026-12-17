// Copyright (c) 2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package core

import (
	"context"
	"strings"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestBootstrapValidatesServingArtifactsWithoutReceipt(t *testing.T) {
	for _, flow := range []string{"initial bootstrap", "provider replacement"} {
		for _, kind := range []string{"configmap", "managed admin", "managed rw", "external admin", "external rw"} {
			t.Run(flow+"/"+kind, func(t *testing.T) {
				key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
				objects := buildFreshDatabaseObjects(key, "payments")
				if strings.HasPrefix(kind, "external") {
					objects[0].(*platformApi.PostgresDatabase).Spec.Databases[0].PasswordConfig = &platformApi.PasswordConfig{
						ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "external-admin"},
						ExternalRWSecretRef:    corev1.LocalObjectReference{Name: "external-rw"},
					}
					for name, role := range map[string]string{"external-admin": adminRoleName("payments"), "external-rw": rwRoleName("payments")} {
						objects = append(objects, &corev1.Secret{Name: name, Namespace: key.Namespace, Labels: map[string]string{labelCNPGReload: "true"}, Data: map[string][]byte{secretKeyUsername: []byte(role), secretKeyPassword: []byte("fixture-password")}})
					}
				}
				if flow == "initial bootstrap" {
					for _, object := range objects {
						if database, ok := object.(*cnpgv1.Database); ok {
							database.Status.Applied = new(false)
						}
					}
				}
				blocked, publications := false, 0
				scheme := testScheme(t)
				c := fake.NewClientBuilder().WithScheme(scheme).
					WithStatusSubresource(&platformApi.PostgresDatabase{}, &platformApi.PostgresCluster{}, &cnpgv1.Database{}).
					WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
						if database, ok := object.(*platformApi.PostgresDatabase); ok && name == "status" && blocked {
							publications++
							require.False(t, database.Status.Databases[0].Ready, "every publication must reject the terminating serving artifact")
							require.False(t, meta.IsStatusConditionTrue(database.Status.Conditions, string(readyCondition)))
							require.Empty(t, database.Status.Databases[0].DatabaseUID)
						}
						return next.SubResource(name).Update(ctx, object, opts...)
					},
				}).Build()
				rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
				repo := new(stubDBRepo)
				db := new(platformApi.PostgresDatabase)
				run := func() (time.Duration, error) {
					t.Helper()
					require.NoError(t, c.Get(t.Context(), key, db))
					result, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return repo, nil })
					require.NoError(t, c.Get(t.Context(), key, db))
					return result.RequeueAfter, err
				}
				converge := func() {
					t.Helper()
					for range 8 {
						_, err := run()
						require.NoError(t, err)
						if databaseReadyForGeneration(db) {
							break
						}
					}
					require.True(t, databaseReadyForGeneration(db))
				}
				if flow == "provider replacement" {
					converge()
					require.Equal(t, []string{"payments"}, repo.calls)
					provider := new(cnpgv1.Cluster)
					providerKey := client.ObjectKey{Namespace: key.Namespace, Name: "primary-cnpg"}
					require.NoError(t, c.Get(t.Context(), providerKey, provider))
					require.NoError(t, c.Delete(t.Context(), provider))
					_, err := run()
					require.Error(t, err)
					require.False(t, db.Status.Databases[0].Ready)
					require.Empty(t, db.Status.Databases[0].DatabaseUID, "observe real physical-provider loss before recovery")
					provider.UID, provider.ResourceVersion = "replacement-provider-uid", ""
					require.NoError(t, c.Create(t.Context(), provider))
					parent := new(platformApi.PostgresCluster)
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "primary-cluster"}, parent))
					parent.Status.ProvisionerRef.UID = provider.UID
					require.NoError(t, c.Status().Update(t.Context(), parent))
				} else {
					for range 2 {
						_, err := run()
						require.NoError(t, err)
					}
					require.Empty(t, repo.calls)
					logical := new(cnpgv1.Database)
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: cnpgDatabaseResourceName(db, "payments", "primary-cnpg")}, logical))
					logical.Status.Applied = new(true)
					require.NoError(t, c.Status().Update(t.Context(), logical))
				}
				row := db.Status.Databases[0]
				var artifact client.Object = &corev1.Secret{Name: row.RWUserSecretRef.Name, Namespace: key.Namespace}
				if kind == "configmap" {
					artifact = &corev1.ConfigMap{Name: row.ConfigMapRef.Name, Namespace: key.Namespace}
				} else if strings.HasSuffix(kind, "admin") {
					artifact.SetName(row.AdminUserSecretRef.Name)
				}
				artifactKey := client.ObjectKeyFromObject(artifact)
				require.NoError(t, c.Get(t.Context(), artifactKey, artifact))
				saved := artifact.DeepCopyObject().(client.Object)
				artifact.SetFinalizers([]string{"test.example/hold-serving-artifact"})
				require.NoError(t, c.Update(t.Context(), artifact))
				require.NoError(t, c.Delete(t.Context(), artifact))
				require.NoError(t, c.Get(t.Context(), artifactKey, artifact))
				require.NotNil(t, artifact.GetDeletionTimestamp())
				blocked = true
				grants := len(repo.calls)
				for range 2 {
					delay, err := run()
					require.NoError(t, err)
					require.Positive(t, delay)
					require.LessOrEqual(t, delay, 30*time.Second)
					require.False(t, db.Status.Databases[0].Ready)
					require.Empty(t, db.Status.Databases[0].DatabaseUID)
					require.Contains(t, db.Status.Databases[0].Message, "being deleted")
					require.Len(t, repo.calls, grants, "dependency checks must precede bootstrap grants")
				}
				require.Positive(t, publications)
				blocked = false
				require.NoError(t, c.Get(t.Context(), artifactKey, artifact))
				artifact.SetFinalizers(nil)
				require.NoError(t, c.Update(t.Context(), artifact))
				require.True(t, apierrors.IsNotFound(c.Get(t.Context(), artifactKey, artifact)))
				saved.SetResourceVersion("")
				saved.SetUID("")
				require.NoError(t, c.Create(t.Context(), saved))
				converge()
				require.Len(t, repo.calls, grants+1)
				require.Equal(t, types.UID("cnpg-database-uid"), db.Status.Databases[0].DatabaseUID, "the logical database instance deliberately stays unchanged")
				for range 2 {
					_, err := run()
					require.NoError(t, err)
					require.True(t, databaseReadyForGeneration(db))
					require.Len(t, repo.calls, grants+1, "healthy re-entry must not repeat grants")
				}
			})
		}
	}
}

func TestTerminalServingRejectsTerminatingArtifacts(t *testing.T) {
	for _, kind := range []string{"configmap", "managed admin", "managed rw", "external admin", "external rw"} {
		t.Run(kind, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, strings.HasPrefix(kind, "external"), false)
			original := db.Status.DeepCopy()
			row := db.Status.Databases[1]
			var artifact client.Object
			switch {
			case kind == "configmap":
				artifact = &corev1.ConfigMap{Name: row.ConfigMapRef.Name, Namespace: db.Namespace}
			case strings.HasSuffix(kind, "admin"):
				artifact = &corev1.Secret{Name: row.AdminUserSecretRef.Name, Namespace: db.Namespace}
			default:
				artifact = &corev1.Secret{Name: row.RWUserSecretRef.Name, Namespace: db.Namespace}
			}
			key := client.ObjectKeyFromObject(artifact)
			require.NoError(t, base.Get(t.Context(), key, artifact))
			saved := artifact.DeepCopyObject().(client.Object)
			artifact.SetFinalizers([]string{"test.example/hold-serving-artifact"})
			require.NoError(t, base.Update(t.Context(), artifact))
			require.NoError(t, base.Delete(t.Context(), artifact))
			require.NoError(t, base.Get(t.Context(), key, artifact))
			require.NotNil(t, artifact.GetDeletionTimestamp(), "the artifact must really be terminating while still readable")

			healthy, publications := false, 0
			forbidMutation := func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				t.Fatal("terminal observation must not repair terminating artifacts")
				return nil
			}
			tracked := interceptor.NewClient(base, interceptor.Funcs{
				Update: forbidMutation,
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Fatal("terminal observation must not recreate terminating artifacts")
					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("terminal observation must not delete serving artifacts")
					return nil
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					t.Fatal("terminal observation must not patch serving artifacts")
					return nil
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if current, ok := object.(*platformApi.PostgresDatabase); ok && name == "status" {
						publications++
						require.Equal(t, healthy, current.Status.Databases[1].Ready, "every publication must reflect the observed artifact state")
						require.Equal(t, original.Databases[0], current.Status.Databases[0], "unrelated serving sibling remains available")
						require.Equal(t, row.DatabaseUID, current.Status.Databases[1].DatabaseUID)
						require.Equal(t, row.DatabaseRef, current.Status.Databases[1].DatabaseRef)
						require.False(t, current.Status.Databases[2].Ready)
						require.Equal(t, original.ReconcileFailureType, current.Status.ReconcileFailureType)
					}
					return next.SubResource(name).Update(ctx, object, opts...)
				},
			})
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: rc.DatabaseProvisioner}
			rc.Client, rc.APIReader, rc.DatabaseProvisioner = tracked, tracked, probe
			run := func() {
				t.Helper()
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				result, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
				require.NoError(t, err)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				require.Equal(t, healthy, db.Status.Databases[1].Ready)
				require.Equal(t, row.DatabaseUID, db.Status.Databases[1].DatabaseUID)
				require.True(t, hasCurrentReconcileFailure(db))
				require.Equal(t, *original.Phase, *db.Status.Phase)
				if healthy {
					require.Zero(t, result.RequeueAfter)
				} else {
					require.Positive(t, result.RequeueAfter)
					require.LessOrEqual(t, result.RequeueAfter, 30*time.Second)
				}
			}
			run()
			require.Positive(t, publications)
			first := publications
			run()
			require.Equal(t, first, publications, "repeated deletion observation must settle")

			require.NoError(t, base.Get(t.Context(), key, artifact))
			require.NotNil(t, artifact.GetDeletionTimestamp())
			artifact.SetFinalizers(nil)
			require.NoError(t, base.Update(t.Context(), artifact))
			require.True(t, apierrors.IsNotFound(base.Get(t.Context(), key, artifact)))
			saved.SetResourceVersion("")
			saved.SetUID("")
			require.NoError(t, base.Create(t.Context(), saved))
			healthy = true
			run()
			require.Greater(t, publications, first, "external replacement must recover the existing serving row")
			recovered := publications
			run()
			require.Equal(t, recovered, publications)
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}
