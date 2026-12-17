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
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"testing"
)

func TestTerminalLateParentObservationWithdrawsReadiness(t *testing.T) {
	for _, event := range []string{"healthy", "missing", "transient", "unknown", "pending"} {
		t.Run(event, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			before := db.Status.DeepCopy()
			original, reads := rc.ClusterReader, 0
			denied := errors.New("late parent read failed")
			rc.ClusterReader = clusterReadinessReaderFunc(func(ctx context.Context, ns, name string) (dbclusterinfo.ResolvedClusterFacts, error) {
				reads++
				if reads == 2 && event == "unknown" {
					return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady}, nil
				}
				if reads == 2 && event == "transient" {
					return dbclusterinfo.ResolvedClusterFacts{}, denied
				}
				facts, err := original.Read(ctx, ns, name)
				if err == nil && reads == 1 && (event == "missing" || event == "pending") {
					parent := new(platformApi.PostgresCluster)
					require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, parent))
					if event == "pending" {
						parent.Status.Phase = new("Pending")
						require.NoError(t, base.Status().Update(ctx, parent))
					} else {
						parent.Finalizers = nil
						require.NoError(t, base.Update(ctx, parent))
						require.NoError(t, base.Delete(ctx, parent))
					}
				}
				return facts, err
			})
			_, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			if event == "transient" {
				require.ErrorIs(t, err, denied)
			} else {
				require.NoError(t, err)
			}
			require.GreaterOrEqual(t, reads, 2)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.Equal(t, before.Databases[1].DatabaseUID, db.Status.Databases[1].DatabaseUID)
			if event == "pending" {
				actual := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: before.Databases[0].DatabaseRef.Name}, actual))
				require.NotNil(t, actual.Spec.AllowConnections)
				require.False(t, *actual.Spec.AllowConnections, "a known provider still permits closure while the parent is pending")
			}
			require.Equal(t, event == "healthy", db.Status.Databases[1].Ready, "a later failed parent observation must withdraw serving readiness without revoking physical-provider proof")
		})
	}
}

func TestTerminalPhysicalFailureSettlesWhileParentPending(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	db.Spec.Databases[0].AllowConnections = new(false)
	require.NoError(t, base.Update(t.Context(), db))
	parent := new(platformApi.PostgresCluster)
	require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: db.Spec.ClusterRef.Name}, parent))
	parent.Status.Phase = new("Pending")
	require.NoError(t, base.Status().Update(t.Context(), parent))
	require.NoError(t, base.Delete(t.Context(), &cnpgv1.Cluster{Name: parent.Status.ProvisionerRef.Name, Namespace: db.Namespace}))
	writes := 0
	rc.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		writes++
		return next.SubResource(name).Update(ctx, obj, opts...)
	}})
	for pass := range 2 {
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		beforeWrites := writes
		_, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
		require.Error(t, err)
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		require.False(t, db.Status.Databases[1].Ready)
		require.Empty(t, db.Status.Databases[1].DatabaseUID)
		if pass == 1 {
			require.Equal(t, beforeWrites, writes, "repeated parent and provider failures publish one stable decision")
		}
	}
}
