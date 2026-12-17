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

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalRemovalBarrierSurvivesRejectedPublication(t *testing.T) {
	for _, restore := range []bool{false, true} {
		for _, conflict := range []bool{false, true} {
			name := "removal remains/rejected"
			if restore {
				name = "external restore/rejected"
			}
			if conflict {
				name += "/conflict"
			}
			t.Run(name, func(t *testing.T) {
				base, rc, db := terminalDependencyFixture(t, false, false)
				for i := range 2 {
					db.Spec.Databases[i].AllowConnections = new(false)
				}
				require.NoError(t, base.Update(t.Context(), db))
				affectedName := db.Status.Databases[0].DatabaseRef.Name
				siblingName := db.Status.Databases[1].DatabaseRef.Name
				originalUID := db.Status.Databases[0].DatabaseUID
				actual := new(cnpgv1.Database)
				key := client.ObjectKey{Namespace: db.Namespace, Name: affectedName}
				require.NoError(t, base.Get(t.Context(), key, actual))
				actual.Spec.Ensure = cnpgv1.EnsureAbsent
				actual.Generation++
				require.NoError(t, base.Update(t.Context(), actual))
				actual.Status.Applied, actual.Status.ObservedGeneration = new(true), actual.Generation
				require.NoError(t, base.Status().Update(t.Context(), actual))
				writes := make(map[string]int)
				rejected, restored := false, false
				denied := errors.New("initial invalidation publication rejected")
				var statusErr error = denied
				if conflict {
					statusErr = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, denied)
				}
				tracked := interceptor.NewClient(base, interceptor.Funcs{
					Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*cnpgv1.Database); ok {
							t.Fatal("terminal recovery cannot create")
						}
						return next.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if provider, ok := obj.(*cnpgv1.Database); ok {
							writes[provider.Name]++
							previous := new(cnpgv1.Database)
							require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(provider), previous))
							provider.Generation = previous.Generation + 1
						}
						return next.Update(ctx, obj, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, next client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						current, ok := obj.(*platformApi.PostgresDatabase)
						if ok && sub == "status" && !rejected && current.Status.Databases[0].DatabaseUID == "" {
							require.False(t, current.Status.Databases[0].Ready)
							rejected = true
							persisted := new(platformApi.PostgresDatabase)
							require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(current), persisted))
							require.Equal(t, originalUID, persisted.Status.Databases[0].DatabaseUID)
							if restore {
								existing := new(cnpgv1.Database)
								require.NoError(t, base.Get(ctx, key, existing))
								require.Equal(t, cnpgv1.EnsureAbsent, existing.Spec.Ensure)
								existing.Spec.Ensure = cnpgv1.EnsurePresent
								existing.Generation++
								require.NoError(t, base.Update(ctx, existing))
								existing.Status.Applied, existing.Status.ObservedGeneration = new(true), existing.Generation
								require.NoError(t, base.Status().Update(ctx, existing))
								restored = true
							}
							return statusErr
						}
						return next.SubResource(sub).Update(ctx, obj, opts...)
					},
				})
				provisioner := &terminalInspectOnlyProvisioner{DatabaseProvisioner: dbcnpg.NewDatabaseProvisioner(tracked, rc.Scheme)}
				rc.Client, rc.APIReader, rc.ClusterReader = tracked, tracked, dbadapter.NewClusterReader(tracked)
				rc.DatabaseProvisioner = provisioner
				rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(tracked, tracked)
				result, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				t.Logf("restore=%t conflict=%t rejected=%t restored=%t affectedWrites=%d siblingWrites=%d persistedUID=%s persistedReady=%t result=%+v err=%v", restore, conflict, rejected, restored, writes[affectedName], writes[siblingName], db.Status.Databases[0].DatabaseUID, db.Status.Databases[0].Ready, result, err)
				require.True(t, rejected)
				require.Equal(t, restore, restored)
				if conflict {
					require.NoError(t, err)
					require.True(t, result.Requeue)
				} else {
					require.ErrorIs(t, err, denied)
				}
				require.Zero(t, provisioner.applyCalls)
				require.Zero(t, provisioner.observeCalls)
				require.Positive(t, writes[siblingName])
				require.Zero(t, writes[affectedName], "failed invalidation cannot authorize affected mutation in the same pass")
				require.Empty(t, db.Status.Databases[0].DatabaseUID, "later safety publication must retain the initially observed typed destruction despite external restoration")
				require.False(t, db.Status.Databases[0].Ready)
				if restore {
					_, retryErr := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
					require.NoError(t, retryErr)
					closed := new(cnpgv1.Database)
					require.NoError(t, base.Get(t.Context(), key, closed))
					require.False(t, *closed.Spec.AllowConnections, "a new pass may close the verified existing resource")
					closed.Status.Applied, closed.Status.ObservedGeneration = new(true), closed.Generation
					require.NoError(t, base.Status().Update(t.Context(), closed))
					require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
					_, retryErr = PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
					require.NoError(t, retryErr)
					require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
					require.Empty(t, db.Status.Databases[0].DatabaseUID)
					require.False(t, db.Status.Databases[0].Ready, "closure acknowledgement cannot restore invalid grant proof")
				}
			})
		}
	}
}
