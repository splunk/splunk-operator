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
	"strings"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPhysicalProviderLossInvalidatesNormalBootstrapReceipts(t *testing.T) {
	for _, loss := range []string{"missing", "uid mismatch", "deleting", "transient read"} {
		for _, publication := range []string{"accepted", "rejected", "conflict"} {
			t.Run(loss+"/"+publication, func(t *testing.T) {
				key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
				scheme := testScheme(t)
				objects := buildFreshDatabaseObjects(key, "payments")
				for _, object := range objects {
					switch object := object.(type) {
					case *platformApi.PostgresDatabase:
						object.Spec.Databases = append(object.Spec.Databases, platformApi.DatabaseDefinition{Name: "healthy"})
					case *platformApi.PostgresCluster:
						for _, role := range []string{adminRoleName("healthy"), rwRoleName("healthy")} {
							object.Status.ManagedRolesStatus.Reconciled = append(object.Status.ManagedRolesStatus.Reconciled, role)
							object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: key.Name, UID: "postgresdb-uid"}
						}
					case *cnpgv1.Database:
						sibling := object.DeepCopy()
						sibling.Name = strings.Replace(object.Name, "payments", "healthy", 1)
						sibling.UID, sibling.Spec.Name, sibling.Spec.Owner = "healthy-uid", "healthy", adminRoleName("healthy")
						objects = append(objects, sibling)
					}
				}
				repo := new(stubDBRepo)
				newRepo := func(context.Context, string, string, string) (ports.DBRepo, error) { return repo, nil }
				unavailable, restored := false, false
				destroyed := loss != "transient read"
				var providerReadErr, statusErr error
				negativeWrites := 0
				var original platformApi.PostgresDatabaseStatus
				c := fake.NewClientBuilder().WithScheme(scheme).
					WithStatusSubresource(&platformApi.PostgresDatabase{}, &platformApi.PostgresCluster{}).
					WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
						if _, provider := object.(*cnpgv1.Cluster); provider && providerReadErr != nil {
							return providerReadErr
						}
						return next.Get(ctx, key, object, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
						if db, ok := object.(*platformApi.PostgresDatabase); ok && name == "status" {
							if unavailable {
								negativeWrites++
								require.False(t, meta.IsStatusConditionTrue(db.Status.Conditions, string(clusterReady)))
								for i, row := range db.Status.Databases {
									require.False(t, row.Ready, "every negative publication must withdraw all dependent rows")
									require.Equal(t, original.Databases[i].DatabaseRef, row.DatabaseRef)
									if destroyed {
										require.Empty(t, row.DatabaseUID, "confirmed physical loss must atomically revoke every active grant receipt")
									} else {
										require.Equal(t, original.Databases[i].DatabaseUID, row.DatabaseUID, "unknown provider state must retain grant proof")
									}
								}
								if statusErr != nil {
									return statusErr
								}
							}
							if restored {
								for _, row := range db.Status.Databases {
									if row.Ready {
										expected := 1
										if destroyed {
											expected = 2
										}
										count := 0
										for _, granted := range repo.calls {
											if granted == row.Name {
												count++
											}
										}
										require.Equal(t, expected, count, "fresh grants must precede any Ready publication after confirmed loss")
									}
								}
							}
						}
						return next.SubResource(name).Update(ctx, object, opts...)
					},
				}).Build()
				rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
				db := new(platformApi.PostgresDatabase)
				converge := func() {
					t.Helper()
					for range 8 {
						require.NoError(t, c.Get(t.Context(), key, db))
						_, err := PostgresDatabaseService(t.Context(), rc, db, newRepo)
						require.NoError(t, err)
						require.NoError(t, c.Get(t.Context(), key, db))
						if databaseReadyForGeneration(db) {
							break
						}
					}
					require.True(t, databaseReadyForGeneration(db))
				}
				converge()
				require.ElementsMatch(t, []string{"payments", "healthy"}, repo.calls)
				original = *db.Status.DeepCopy()
				for _, row := range original.Databases {
					require.True(t, row.Ready)
					require.NotEmpty(t, row.DatabaseUID)
				}
				provider := new(cnpgv1.Cluster)
				providerKey := client.ObjectKey{Namespace: key.Namespace, Name: "primary-cnpg"}
				require.NoError(t, c.Get(t.Context(), providerKey, provider))
				switch loss {
				case "missing", "uid mismatch":
					require.NoError(t, c.Delete(t.Context(), provider))
					if loss == "uid mismatch" {
						replacement := provider.DeepCopy()
						replacement.UID, replacement.ResourceVersion = "replacement-provider-uid", ""
						require.NoError(t, c.Create(t.Context(), replacement))
					}
				case "deleting":
					provider.Finalizers = []string{"test.example/provider-protection"}
					require.NoError(t, c.Update(t.Context(), provider))
					require.NoError(t, c.Delete(t.Context(), provider))
				case "transient read":
					providerReadErr = errors.New("provider API temporarily unreadable")
				}
				if publication == "rejected" {
					statusErr = errors.New("provider invalidation status rejected")
				} else if publication == "conflict" {
					statusErr = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, key.Name, errors.New("provider invalidation conflict"))
				}
				unavailable = true
				_, err := PostgresDatabaseService(t.Context(), rc, db, newRepo)
				require.Error(t, err)
				if statusErr != nil {
					require.ErrorIs(t, err, statusErr, "retain the independent status failure for retry")
				}
				require.Positive(t, negativeWrites)
				require.Len(t, repo.calls, 2, "provider failure must not issue SQL grants, including after rejected persistence")
				require.NoError(t, c.Get(t.Context(), key, db))
				if statusErr != nil {
					require.Equal(t, original.Databases, db.Status.Databases, "rejected writes cannot establish durable invalidation")
				}
				statusErr = nil
				for range 2 {
					_, err = PostgresDatabaseService(t.Context(), rc, db, newRepo)
					require.Error(t, err)
					require.NoError(t, c.Get(t.Context(), key, db))
					for i, row := range db.Status.Databases {
						require.False(t, row.Ready)
						if destroyed {
							require.Empty(t, row.DatabaseUID, "receipt invalidation must survive reload/re-entry")
						} else {
							require.Equal(t, original.Databases[i].DatabaseUID, row.DatabaseUID)
						}
					}
				}
				unavailable = false
				providerReadErr = nil
				if loss == "deleting" {
					terminating := new(cnpgv1.Cluster)
					require.NoError(t, c.Get(t.Context(), providerKey, terminating))
					terminating.Finalizers = nil
					require.NoError(t, c.Update(t.Context(), terminating))
				} else if loss == "uid mismatch" {
					require.NoError(t, c.Delete(t.Context(), &cnpgv1.Cluster{Name: provider.Name, Namespace: provider.Namespace}))
				}
				if destroyed {
					provider.UID, provider.ResourceVersion, provider.Finalizers = "restored-provider-uid", "", nil
					require.NoError(t, c.Create(t.Context(), provider))
					parent := new(platformApi.PostgresCluster)
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "primary-cluster"}, parent))
					parent.Status.ProvisionerRef.UID = provider.UID
					require.NoError(t, c.Status().Update(t.Context(), parent))
				}
				restored = true
				converge()
				for i, row := range db.Status.Databases {
					require.True(t, row.Ready)
					require.Equal(t, original.Databases[i].DatabaseUID, row.DatabaseUID, "the logical CNPG Database instance deliberately never changed")
				}
				expected := []string{"payments", "healthy"}
				if destroyed {
					expected = append(expected, "payments", "healthy")
				}
				require.ElementsMatch(t, expected, repo.calls, "only confirmed provider destruction requires repeated grants")
			})
		}
	}
}
