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
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// This uses a real backing replacement rather than a transient fabricated
// reader result. The parent adopts the replacement after the first safety
// publication is attempted, while the service is still in the same pass.
func TestTerminalProviderBarrierSurvivesAuthorityAdvancement(t *testing.T) {
	for _, publication := range []string{"unchanged", "accepted", "rejected", "conflict"} {
		t.Run(publication, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			parent := new(platformApi.PostgresCluster)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Spec.ClusterRef.Name, Namespace: db.Namespace}, parent))
			physical := new(cnpgv1.Cluster)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: parent.Status.ProvisionerRef.Name, Namespace: db.Namespace}, physical))
			if publication != "unchanged" {
				require.NoError(t, base.Delete(t.Context(), physical))
				physical.UID, physical.ResourceVersion = "replacement-physical-provider", ""
				require.NoError(t, base.Create(t.Context(), physical))
			}
			writes, failurePublications := 0, 0
			advanced := false
			denied := errors.New("first publication rejected")
			tracked := interceptor.NewClient(base, interceptor.Funcs{
				Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						t.Fatal("terminal creation is forbidden")
					}
					return next.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						writes++
					}
					return next.Update(ctx, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					request, ok := obj.(*platformApi.PostgresDatabase)
					failure := ok && name == "status" && publication != "unchanged" && meta.IsStatusConditionFalse(request.Status.Conditions, string(clusterReady))
					if failure && !advanced {
						failurePublications++
						for i := range 2 {
							require.Empty(t, request.Status.Databases[i].DatabaseUID, "first observation really revokes both receipts")
							require.False(t, request.Status.Databases[i].Ready)
						}
						// This is an ordinary status update by the parent owner. No
						// logical Database UID or ownership changes in the fixture.
						parent.Status.ProvisionerRef.UID = physical.UID
						require.NoError(t, base.Status().Update(ctx, parent))
						advanced = true
						if publication == "rejected" {
							return denied
						}
						if publication == "conflict" {
							return apierrors.NewConflict(schema.GroupResource{Group: "platform.splunk.com", Resource: "postgresdatabases"}, db.Name, denied)
						}
					}
					return next.SubResource(name).Update(ctx, obj, opts...)
				},
			})
			rc.Client, rc.APIReader = tracked, tracked
			rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(tracked, tracked)
			result, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			persisted := new(platformApi.PostgresDatabase)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), persisted))
			actual := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}, actual))
			t.Logf("publication=%s advanced=%t failure_publications=%d database_writes=%d closed=%t archive_ready=%t archive_uid=%s result=%+v error=%v", publication, advanced, failurePublications, writes, actual.Spec.AllowConnections != nil && !*actual.Spec.AllowConnections, persisted.Status.Databases[1].Ready, persisted.Status.Databases[1].DatabaseUID, result, err)
			if publication == "unchanged" {
				require.NoError(t, err)
				require.Equal(t, 1, writes, "unchanged healthy control must still close")
				return
			}
			require.True(t, advanced)
			require.Equal(t, 1, failurePublications)
			firstPassWrites := writes
			if publication == "rejected" || publication == "conflict" {
				_, nextErr := PostgresDatabaseService(t.Context(), rc, persisted, forbidTerminalGrants(t))
				require.NoError(t, nextErr)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), persisted))
				t.Logf("reentry publication=%s archive_ready=%t archive_uid=%s", publication, persisted.Status.Databases[1].Ready, persisted.Status.Databases[1].DatabaseUID)
				if persisted.Status.Databases[1].DatabaseUID != "" {
					t.Errorf("observed physical destruction receipt survived rejected invalidation and later publication: %s", persisted.Status.Databases[1].DatabaseUID)
				}
			}
			require.Zero(t, firstPassWrites, "observed destructive invalidation blocks affected databases for the rest of this service pass")
			require.True(t, actual.Spec.AllowConnections == nil || *actual.Spec.AllowConnections, "the blocked database stays open, including its default-open state")
		})
	}
}
