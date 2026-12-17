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

	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalRemovalBarrierSurvivesExternalRestoration(t *testing.T) {
	for _, restore := range []bool{false, true} {
		name := "removal remains"
		if restore {
			name = "externally restored after durable invalidation"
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
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: affectedName}, actual))
			actual.Spec.Ensure = cnpgv1.EnsureAbsent
			actual.Generation++
			require.NoError(t, base.Update(t.Context(), actual))
			actual.Status.Applied, actual.Status.ObservedGeneration = new(true), actual.Generation
			require.NoError(t, base.Status().Update(t.Context(), actual))
			writes := make(map[string]int)
			creates, invalidations := 0, 0
			restored := false
			tracked := interceptor.NewClient(base, interceptor.Funcs{
				Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						creates++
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
					if err := next.SubResource(sub).Update(ctx, obj, opts...); err != nil {
						return err
					}
					current, ok := obj.(*platformApi.PostgresDatabase)
					if !ok || sub != "status" {
						return nil
					}
					for _, row := range current.Status.Databases {
						if row.Name != "payments" || row.DatabaseUID != "" || row.Ready {
							continue
						}
						persisted := new(platformApi.PostgresDatabase)
						require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(current), persisted))
						require.Empty(t, persisted.Status.Databases[0].DatabaseUID)
						require.False(t, persisted.Status.Databases[0].Ready)
						invalidations++
						if restore && !restored {
							existing := new(cnpgv1.Database)
							require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: db.Namespace, Name: affectedName}, existing))
							require.Equal(t, originalUID, existing.UID)
							require.Equal(t, cnpgv1.EnsureAbsent, existing.Spec.Ensure)
							existing.Spec.Ensure = cnpgv1.EnsurePresent
							existing.Generation++
							require.NoError(t, base.Update(ctx, existing))
							existing.Status.Applied, existing.Status.ObservedGeneration = new(true), existing.Generation
							require.NoError(t, base.Status().Update(ctx, existing))
							restored = true
						}
					}
					return nil
				},
			})
			provisioner := &terminalInspectOnlyProvisioner{DatabaseProvisioner: dbcnpg.NewDatabaseProvisioner(tracked, rc.Scheme)}
			rc.Client, rc.APIReader, rc.ClusterReader = tracked, tracked, dbadapter.NewClusterReader(tracked)
			rc.DatabaseProvisioner = provisioner
			rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(tracked, tracked)
			result, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			t.Logf("restore=%t invalidations=%d restored=%t affectedWrites=%d siblingWrites=%d result=%+v err=%v", restore, invalidations, restored, writes[affectedName], writes[siblingName], result, err)
			require.NoError(t, err)
			require.Positive(t, invalidations, "matching removal must publish coherent durable invalidation")
			require.Equal(t, restore, restored)
			require.Zero(t, creates)
			require.Zero(t, provisioner.applyCalls)
			require.Zero(t, provisioner.observeCalls)
			require.Positive(t, writes[siblingName], "an unaffected verified sibling remains eligible for requested closure")
			require.Zero(t, writes[affectedName], "matching invalidation must block affected mutation for the entire pass even after external EnsurePresent restoration")
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.Empty(t, db.Status.Databases[0].DatabaseUID)
			require.False(t, db.Status.Databases[0].Ready)
		})
	}
}

func TestPassInvalidationRetainsOriginalReceiptIdentity(t *testing.T) {
	for _, changed := range []string{"matching", "missing reference", "new uid", "new resource", "cleared", "removed"} {
		t.Run(changed, func(t *testing.T) {
			_, _, db := terminalDependencyFixture(t, false, false)
			if changed == "missing reference" {
				db.Status.Databases[0].DatabaseRef = nil
			}
			r := new(databaseReconciliation)
			evidence := recordedBootstrapInstance(db.Status.Databases[0])
			r.withBootstrapInvalidations(databaseReadiness{invalidateBootstrap: []dbtypes.DatabaseInstance{evidence}})
			current := db.DeepCopy()
			switch changed {
			case "new uid":
				current.Status.Databases[0].DatabaseUID = "new-bootstrap-uid"
			case "new resource":
				current.Status.Databases[0].DatabaseRef.Name = "new-provider-resource"
			case "cleared":
				current.Status.Databases[0].DatabaseUID = ""
			case "removed":
				current.Spec.Databases = current.Spec.Databases[1:]
			}
			expectedUID := current.Status.Databases[0].DatabaseUID
			readiness := r.withBootstrapInvalidations(databaseReadiness{verified: map[string]bool{"payments": true}})
			require.Equal(t, []dbtypes.DatabaseInstance{evidence}, readiness.invalidateBootstrap, "the pass retains the observed identity independently of later status changes")
			projectDatabaseRows(current, databaseRowProjection{readiness: readiness})
			require.False(t, current.Status.Databases[0].Ready)
			if changed == "matching" || changed == "missing reference" {
				require.Empty(t, current.Status.Databases[0].DatabaseUID)
			} else {
				require.Equal(t, expectedUID, current.Status.Databases[0].DatabaseUID)
			}
			fresh := new(databaseReconciliation)
			next := fresh.withBootstrapInvalidations(databaseReadiness{})
			require.Empty(t, next.invalidateBootstrap)
			require.Empty(t, next.failures, "a fresh service pass does not inherit in-memory barriers")
		})
	}
}

// An observation belongs to the instance it read even when status advances
// before its first publication, and a rejected write must retain that barrier.
func TestObservedInvalidationPreservesNewerReceiptAfterRejectedPublication(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	evidence := recordedBootstrapInstance(db.Status.Databases[0])
	db.Status.Databases[0].DatabaseUID = "newer-bootstrap-uid"
	require.NoError(t, base.Status().Update(t.Context(), db))
	rejected := errors.New("status publication rejected")
	reject := true
	tracked := interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if sub == "status" && reject {
			return rejected
		}
		return next.SubResource(sub).Update(ctx, obj, opts...)
	}})
	rc.Client = tracked
	r := &databaseReconciliation{db: db, rc: rc}
	require.ErrorIs(t, r.persistDatabaseSafety(t.Context(), db, databaseReadiness{invalidateBootstrap: []dbtypes.DatabaseInstance{evidence}}), rejected)
	reject = false
	require.NoError(t, r.updateStatus(t.Context(), clusterReady, metav1.ConditionTrue, reasonClusterAvailable, "Provider verified", provisioningDBPhase))
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
	require.False(t, db.Status.Databases[0].Ready, "the same-name pass barrier survives failed publication")
	require.EqualValues(t, "newer-bootstrap-uid", db.Status.Databases[0].DatabaseUID, "the old observation must not revoke a newer grant receipt")
}
