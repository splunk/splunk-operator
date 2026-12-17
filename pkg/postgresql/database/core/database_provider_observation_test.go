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

	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalProviderChangesBetweenObservations(t *testing.T) {
	for _, event := range []string{"unchanged", "missing", "replacement", "deleting", "transient"} {
		t.Run(event, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			before := db.Status.DeepCopy()
			denied := errors.New("early provider read failed")
			reads, writes, changed := 0, 0, false
			tracked := interceptor.NewClient(base, interceptor.Funcs{
				Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						t.Fatal("terminal recovery cannot create a database")
					}
					return next.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						writes++
					}
					return next.Update(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					_, physical := obj.(*cnpgv1.Cluster)
					if physical {
						reads++
					}
					if physical && reads == 2 && event == "transient" {
						return denied
					}
					if err := next.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					provider, physical := obj.(*cnpgv1.Cluster)
					if physical && reads == 1 && (event == "missing" || event == "replacement" || event == "deleting") {
						// The first authoritative read legitimately observed the old
						// provider. Mutate backing state only after that read, before
						// restoration's later guard obtains a fresh observation.
						current := provider.DeepCopy()
						if event == "deleting" {
							current.Finalizers = []string{"test.example/hold"}
							require.NoError(t, base.Update(ctx, current))
						}
						require.NoError(t, base.Delete(ctx, current))
						if event == "replacement" {
							current.ResourceVersion, current.UID = "", "replacement-physical-provider"
							require.NoError(t, base.Create(ctx, current))
						}
						changed = true
					}
					return nil
				}})
			rc.Client, rc.APIReader = tracked, tracked
			rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(tracked, tracked)
			_, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			require.GreaterOrEqual(t, reads, 2, "the service must reach the early restoration guard after its first provider observation")
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.True(t, hasCurrentScopedTerminalFailure(db))
			t.Logf("event=%s physical_reads=%d persisted_archive_ready=%t persisted_archive_uid=%s", event, reads, db.Status.Databases[1].Ready, db.Status.Databases[1].DatabaseUID)
			if event == "unchanged" {
				require.NoError(t, err)
				require.Positive(t, writes, "an unchanged verified provider still permits the requested close")
				require.True(t, db.Status.Databases[1].Ready)
				require.Equal(t, before.Databases[1].DatabaseUID, db.Status.Databases[1].DatabaseUID)
			} else {
				require.Error(t, err)
				require.Zero(t, writes, "a failed provider observation cannot authorize database mutations")
				if event == "transient" {
					require.ErrorIs(t, err, denied)
					require.Equal(t, before.Databases[1].DatabaseUID, db.Status.Databases[1].DatabaseUID, "unreadability alone does not revoke receipts")
				} else {
					require.True(t, changed)
					require.Empty(t, db.Status.Databases[1].DatabaseUID, "an actual provider destruction observed after the first healthy snapshot must revoke every dependent receipt")
				}
				require.False(t, db.Status.Databases[1].Ready, "later provider failure must withdraw sibling serving readiness")
			}
		})
	}
}

func TestTerminalClosureUsesFreshProviderObservation(t *testing.T) {
	for _, cacheFailure := range []string{"missing", "replacement", "transient"} {
		t.Run(cacheFailure, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			before := db.Status.DeepCopy()
			cached := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if provider, ok := obj.(*cnpgv1.Cluster); ok {
					switch cacheFailure {
					case "missing":
						return apierrors.NewNotFound(schema.GroupResource{Resource: "clusters"}, key.Name)
					case "transient":
						return errors.New("cache read failed")
					case "replacement":
						if err := next.Get(ctx, key, provider, opts...); err != nil {
							return err
						}
						provider.UID = "stale-cache-provider"
						return nil
					}
				}
				return next.Get(ctx, key, obj, opts...)
			}})
			rc.Client, rc.APIReader, rc.ClusterReader = cached, base, dbadapter.NewClusterReader(cached)
			rc.DatabaseProvisioner = dbcnpg.NewDatabaseProvisioner(cached, rc.Scheme)
			rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(cached, base)
			_, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			require.NoError(t, err)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.True(t, hasCurrentScopedTerminalFailure(db))
			require.True(t, db.Status.Databases[1].Ready)
			require.Equal(t, before.Databases[1].DatabaseUID, db.Status.Databases[1].DatabaseUID)
			actual := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: before.Databases[0].DatabaseRef.Name}, actual))
			require.NotNil(t, actual.Spec.AllowConnections)
			require.False(t, *actual.Spec.AllowConnections, "a stale cache cannot prevent an independently authorized closure")
		})
	}
}
