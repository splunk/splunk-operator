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
	"fmt"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"strings"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalRemovalInvalidatesBootstrapUntilNewRequest(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	original := db.Status.DeepCopy()
	key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
	provider := new(cnpgv1.Database)
	require.NoError(t, base.Get(t.Context(), key, provider))
	probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(base, rc.Scheme)}
	rc.DatabaseProvisioner = probe
	run := func(ready bool) {
		t.Helper()
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
			t.Fatal("serving recovery cannot retry grants")
			return nil, nil
		})
		require.NoError(t, err)
		require.Equal(t, ready, db.Status.Databases[0].Ready)
		require.True(t, db.Status.Databases[1].Ready)
		require.False(t, db.Status.Databases[2].Ready)
		require.Empty(t, db.Status.Databases[0].DatabaseUID, "observed removal invalidates the old SQL bootstrap receipt")
		require.Equal(t, original.Databases[0].DatabaseRef, db.Status.Databases[0].DatabaseRef)
		require.Equal(t, meta.FindStatusCondition(original.Conditions, string(readyCondition)), meta.FindStatusCondition(db.Status.Conditions, string(readyCondition)))
		require.True(t, hasCurrentReconcileFailure(db))
	}
	// Fake clients require explicit generation bumps to model provider spec updates.
	provider.Spec.Ensure, provider.Generation = cnpgv1.EnsureAbsent, provider.Generation+1
	require.NoError(t, base.Update(t.Context(), provider))
	run(false)
	provider.Status.ObservedGeneration = provider.Generation
	require.NoError(t, base.Status().Update(t.Context(), provider))
	run(false) // Applied=true acknowledges removal, not serving readiness.
	require.NoError(t, base.Get(t.Context(), key, provider))
	provider.Spec.Ensure, provider.Generation = cnpgv1.EnsurePresent, provider.Generation+1
	require.NoError(t, base.Update(t.Context(), provider))
	run(false)
	provider.Status.ObservedGeneration = provider.Generation
	require.NoError(t, base.Status().Update(t.Context(), provider))
	run(false)
	settled := db.Status.DeepCopy()
	run(false)
	require.Equal(t, settled, &db.Status)
	require.Zero(t, probe.applyCalls)
	require.Zero(t, probe.observeCalls)

	db.Generation++
	db.Spec.Databases[0].ConnectionLimit = new(int32(25))
	require.NoError(t, base.Update(t.Context(), db))
	rc.DatabaseProvisioner = testDatabaseProvisioner(base, rc.Scheme)
	repository := new(stubDBRepo)
	for range 8 {
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return repository, nil })
		require.NoError(t, err)
		if databaseReadyForGeneration(db) {
			break
		}
	}
	require.True(t, databaseReadyForGeneration(db))
	require.Contains(t, repository.calls, "payments", "the new request must bootstrap the recreated database")
	require.NotContains(t, repository.calls, "archive", "the unrelated sibling's grant receipt remains valid")
	require.Equal(t, original.Databases[0].DatabaseUID, db.Status.Databases[0].DatabaseUID)
}

func TestTerminalRecoveryBlocksTerminatingAuthority(t *testing.T) {
	for _, failure := range []string{"parent deleting", "provider deleting", "provider missing"} {
		t.Run(failure, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			original := db.Status.DeepCopy()
			parent := new(platformApi.PostgresCluster)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Spec.ClusterRef.Name, Namespace: db.Namespace}, parent))
			provider := new(cnpgv1.Cluster)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: parent.Status.ProvisionerRef.Name, Namespace: db.Namespace}, provider))
			var deleting client.Object = provider
			if failure == "parent deleting" {
				deleting = parent
			}
			if failure != "provider missing" {
				deleting.SetFinalizers([]string{"example.com/hold"})
				require.NoError(t, base.Update(t.Context(), deleting))
			}
			require.NoError(t, base.Delete(t.Context(), deleting))
			db.Status.Databases[0].Ready = false
			require.NoError(t, base.Status().Update(t.Context(), db))
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(base, rc.Scheme)}
			rc.DatabaseProvisioner = probe
			for range 2 {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
					t.Fatal("terminating authority cannot authorize grants")
					return nil, nil
				})
				if failure == "parent deleting" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				for i, row := range db.Status.Databases {
					require.False(t, row.Ready)
					require.Equal(t, original.Databases[i].DatabaseRef, row.DatabaseRef)
					if failure == "parent deleting" {
						require.Equal(t, original.Databases[i].DatabaseUID, row.DatabaseUID)
					} else {
						require.Empty(t, row.DatabaseUID)
					}
				}
				require.True(t, hasCurrentReconcileFailure(db))
			}
			if failure == "provider missing" {
				provider.UID, provider.ResourceVersion = "recreated-physical-provider", ""
				require.NoError(t, base.Create(t.Context(), provider))
				parent.Status.ProvisionerRef.UID = provider.UID
				require.NoError(t, base.Status().Update(t.Context(), parent))
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
				require.NoError(t, err)
				for _, row := range db.Status.Databases {
					require.False(t, row.Ready, "a recreated physical provider cannot reuse old SQL-grant proof")
				}
			}
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}

func TestTerminalRemovalReceiptInvalidationRetries(t *testing.T) {
	for _, publication := range []string{"rejected", "conflict"} {
		t.Run(publication, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			uid := db.Status.Databases[0].DatabaseUID
			provider := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}, provider))
			provider.Spec.Ensure = cnpgv1.EnsureAbsent
			require.NoError(t, base.Update(t.Context(), provider))
			statusErr := errors.New("status rejected")
			var failure error = statusErr
			if publication == "conflict" {
				failure = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, statusErr)
			}
			reject, writes := true, 0
			c := interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
				writes++
				current := object.(*platformApi.PostgresDatabase)
				require.False(t, current.Status.Databases[0].Ready)
				require.Empty(t, current.Status.Databases[0].DatabaseUID, "negative readiness and receipt invalidation must be atomic")
				if reject {
					return failure
				}
				return next.SubResource(name).Update(ctx, object, opts...)
			}})
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, rc.Scheme)
			rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
			result, err := PostgresDatabaseService(t.Context(), rc, db, nil)
			if publication == "conflict" {
				require.NoError(t, err)
				require.True(t, result.Requeue)
			} else {
				require.ErrorIs(t, err, statusErr)
			}
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.Equal(t, uid, db.Status.Databases[0].DatabaseUID, "failed status writes have not revoked persisted proof")
			reject = false
			for range 2 {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
				require.NoError(t, err)
				require.Empty(t, db.Status.Databases[0].DatabaseUID)
				require.False(t, db.Status.Databases[0].Ready)
				require.True(t, hasCurrentReconcileFailure(db))
			}
			require.Equal(t, 2, writes, "the accepted invalidation settles")
		})
	}
}

func TestTerminalPhysicalIdentityUsesCurrentAPIObservation(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	uid := db.Status.Databases[0].DatabaseUID
	db.Status.Databases[0].Ready = false
	require.NoError(t, base.Status().Update(t.Context(), db))
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
		if _, physical := object.(*cnpgv1.Cluster); physical {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "clusters"}, key.Name)
		}
		return next.Get(ctx, key, object, opts...)
	}})
	rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, base, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, rc.Scheme)
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
	_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
	require.NoError(t, err)
	require.True(t, db.Status.Databases[0].Ready, "a stale cache miss cannot invalidate bootstrap proof")
	require.Equal(t, uid, db.Status.Databases[0].DatabaseUID)
}

func TestTerminalRoleChecksIsolateServingDatabases(t *testing.T) {
	for _, missing := range []string{"blocked", "payments", "archive", "shared"} {
		t.Run(missing, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			parent := new(platformApi.PostgresCluster)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Spec.ClusterRef.Name, Namespace: db.Namespace}, parent))
			originalRoles := parent.Status.ManagedRolesStatus.DeepCopy()
			if missing == "shared" {
				parent.Status.ManagedRolesStatus = nil
			} else {
				delete(parent.Status.ManagedRolesStatus.RoleOwners, rwRoleName(missing))
			}
			require.NoError(t, base.Status().Update(t.Context(), parent))
			writes := 0
			restored := false
			c := interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
				writes++
				current := object.(*platformApi.PostgresDatabase)
				require.Equal(t, restored || missing != "payments" && missing != "shared", current.Status.Databases[0].Ready)
				require.Equal(t, restored || missing != "archive" && missing != "shared", current.Status.Databases[1].Ready)
				require.False(t, current.Status.Databases[2].Ready)
				return next.SubResource(name).Update(ctx, object, opts...)
			}})
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(c, rc.Scheme)}
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), probe
			for range 2 {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
					t.Fatal("terminal generation cannot retry privilege grants")
					return nil, nil
				})
				require.NoError(t, err)
				require.Equal(t, missing != "payments" && missing != "shared", db.Status.Databases[0].Ready)
				require.Equal(t, missing != "archive" && missing != "shared", db.Status.Databases[1].Ready)
				require.True(t, hasCurrentReconcileFailure(db))
			}
			if missing == "blocked" {
				require.Zero(t, writes)
			} else {
				require.Equal(t, 1, writes, "the negative publication must settle")
			}
			parent.Status.ManagedRolesStatus = originalRoles
			require.NoError(t, base.Status().Update(t.Context(), parent))
			restored = true
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
			require.NoError(t, err)
			require.True(t, db.Status.Databases[0].Ready)
			require.True(t, db.Status.Databases[1].Ready)
			require.False(t, db.Status.Databases[2].Ready)
			require.True(t, hasCurrentReconcileFailure(db))
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}

func TestTerminalVerifiedSiblingsRecoverWithoutRetryingGrants(t *testing.T) {
	for _, failure := range []string{"provider read", "credential read", "configmap read", "provider applying"} {
		t.Run(failure, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			original := db.Status.DeepCopy()
			row := db.Status.Databases[0]
			admin, _ := ResolveSecretNames(db.Name, db.Spec.Databases[0])
			readErr := errors.New("temporary dependency read rejected")
			unavailable := true
			writes, laterReads := 0, 0
			if failure == "provider applying" {
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.DatabaseRef.Name, Namespace: db.Namespace}, provider))
				provider.Generation++
				require.NoError(t, base.Update(t.Context(), provider))
			}
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if _, ok := object.(*cnpgv1.Database); ok && key.Name == original.Databases[1].DatabaseRef.Name {
						laterReads++
					}
					if unavailable && (failure == "provider read" && key.Name == row.DatabaseRef.Name || failure == "credential read" && key.Name == admin || failure == "configmap read" && key.Name == row.ConfigMapRef.Name) {
						return readErr
					}
					return next.Get(ctx, key, object, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					current := object.(*platformApi.PostgresDatabase)
					require.Equal(t, !unavailable, current.Status.Databases[0].Ready, "publish only the currently verified serving state")
					require.True(t, current.Status.Databases[1].Ready, "a failed earlier read cannot invalidate the checked sibling")
					require.False(t, current.Status.Databases[2].Ready, "unbootstrapped terminal targets stay false")
					require.Equal(t, meta.FindStatusCondition(original.Conditions, string(readyCondition)), meta.FindStatusCondition(current.Status.Conditions, string(readyCondition)))
					for i, actual := range current.Status.Databases {
						want := original.Databases[i]
						want.Ready, want.Message = actual.Ready, actual.Message
						require.Equal(t, want, actual)
					}
					return next.SubResource(name).Update(ctx, object, opts...)
				},
			})
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(c, rc.Scheme)}
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), probe
			run := func() error {
				t.Helper()
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
					t.Fatal("readiness recovery cannot retry privilege grants")
					return nil, nil
				})
				require.True(t, hasCurrentReconcileFailure(db))
				return err
			}
			for range 2 {
				if failure == "provider applying" {
					require.NoError(t, run())
				} else {
					require.ErrorIs(t, run(), readErr, "transient reads remain retryable after the first negative publication")
				}
				require.False(t, db.Status.Databases[0].Ready)
				require.True(t, db.Status.Databases[1].Ready)
			}
			require.Equal(t, 2, laterReads, "observation must continue beyond the failed database")
			require.Equal(t, 1, writes)
			if failure == "provider applying" {
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.DatabaseRef.Name, Namespace: db.Namespace}, provider))
				provider.Status.ObservedGeneration = provider.Generation
				require.NoError(t, base.Status().Update(t.Context(), provider))
			}
			unavailable = false
			require.NoError(t, run())
			require.True(t, db.Status.Databases[0].Ready)
			require.Equal(t, 2, writes)
			require.NoError(t, run())
			require.Equal(t, 2, writes, "recovered terminal serving state must settle")
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}

func TestTerminalRecoveryRequiresCurrentBootstrapReceipt(t *testing.T) {
	for _, missing := range []string{"none", "database ref", "database UID", "matching ref", "matching UID", "active definition", "scoped failure"} {
		t.Run(missing, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			row := &db.Status.Databases[0]
			row.Ready = false
			switch missing {
			case "database ref":
				row.DatabaseRef = nil
			case "database UID":
				row.DatabaseUID = ""
			case "matching ref":
				row.DatabaseRef.Name = "former-environment-payments"
			case "matching UID":
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.DatabaseRef.Name, Namespace: db.Namespace}, provider))
				require.NoError(t, base.Delete(t.Context(), provider))
				provider.UID, provider.ResourceVersion = "replacement-uid", ""
				require.NoError(t, base.Create(t.Context(), provider))
			case "active definition":
				db.Spec.Databases = db.Spec.Databases[1:]
				require.NoError(t, base.Update(t.Context(), db))
			case "scoped failure":
				for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
					failure := meta.FindStatusCondition(db.Status.Conditions, string(condition))
					failure.Reason = string(reasonPrivilegesTerminalFailure)
				}
			}
			require.NoError(t, base.Status().Update(t.Context(), db))
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(base, rc.Scheme)}
			rc.DatabaseProvisioner = probe
			for range 2 {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
				require.NoError(t, err)
				require.Equal(t, missing == "none", db.Status.Databases[0].Ready)
				require.False(t, db.Status.Databases[2].Ready)
				require.True(t, hasCurrentReconcileFailure(db))
				require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(db.Status.Conditions, string(readyCondition)).Status)
			}
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}

func TestRemovalReceiptMustBePersistedBeforeProviderWrite(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		for _, publication := range []string{"accepted", "rejected", "conflict", "once rejected", "once conflict"} {
			if !terminal && strings.HasPrefix(publication, "once ") {
				continue
			}
			t.Run(map[bool]string{false: "ordinary", true: "terminal"}[terminal]+"/"+publication, func(t *testing.T) {
				base, rc, db := terminalDependencyFixture(t, false, false)
				if !terminal {
					db.Status.ReconcileFailureType = ""
					db.Status.Phase = new(string(readyDBPhase))
					for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
						meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionTrue, Reason: "Available", ObservedGeneration: db.Generation})
					}
				}
				for i := range 2 {
					db.Spec.Databases[i].AllowConnections = new(false)
				}
				desiredStatus := db.Status.DeepCopy()
				require.NoError(t, base.Update(t.Context(), db))
				db.Status = *desiredStatus
				require.NoError(t, base.Status().Update(t.Context(), db))
				original := db.Status.DeepCopy()
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: original.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}, provider))
				provider.Spec.Ensure = cnpgv1.EnsureAbsent
				require.NoError(t, base.Update(t.Context(), provider))
				reject := publication != "accepted"
				statusErr := errors.New("invalidation rejected")
				var failure error = statusErr
				if publication == "conflict" || publication == "once conflict" {
					failure = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, statusErr)
				}
				unsafeWrites, affectedWrites, siblingWrites := 0, 0, 0
				c := interceptor.NewClient(base, interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						current := obj.(*platformApi.PostgresDatabase)
						if reject && current.Status.Databases[0].DatabaseUID == "" {
							if strings.HasPrefix(publication, "once ") {
								reject = false
							}
							return failure
						}
						return next.SubResource(name).Update(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if actual, ok := obj.(*cnpgv1.Database); ok {
							before := new(cnpgv1.Database)
							require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(actual), before))
							if actual.Name == original.Databases[0].DatabaseRef.Name && before.Spec.Ensure == cnpgv1.EnsureAbsent && actual.Spec.Ensure != cnpgv1.EnsureAbsent {
								affectedWrites++
								stored := new(platformApi.PostgresDatabase)
								require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(db), stored))
								if stored.Status.Databases[0].DatabaseUID != "" || stored.Status.Databases[0].Ready {
									unsafeWrites++
								}
							}
							if actual.Name == original.Databases[1].DatabaseRef.Name {
								siblingWrites++
							}
						}
						return next.Update(ctx, obj, opts...)
					}})
				rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, rc.Scheme)
				rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
				r := &databaseReconciliation{db: db, rc: rc, providerClusterName: "primary-cnpg", databaseEnvironmentName: "primary-cnpg"}
				if terminal {
					_, _, _ = r.recoverTerminalFailure(t.Context())
				} else {
					// Derive names from the same provider card used in the full service.
					_, err, stop := r.observeProvider(t.Context())
					require.NoError(t, err)
					require.False(t, stop)
					_, _, _ = r.reconcileDatabases(t.Context())
				}
				require.Zero(t, unsafeWrites, "provider writes must follow durable receipt invalidation")
				require.Positive(t, siblingWrites, "unrelated databases must keep reconciling")
				require.Zero(t, affectedWrites, "invalidation always defers the affected database until another pass")
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				if reject {
					require.Equal(t, original.Databases[0].DatabaseUID, db.Status.Databases[0].DatabaseUID)
				}
				if terminal {
					require.True(t, hasCurrentReconcileFailure(db), "a successful follow-up invalidation must preserve the terminal generation")
				}
				reject = false
				repository := new(stubDBRepo)
				for range 3 {
					require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
					_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return repository, nil })
					require.NoError(t, err)
				}
				require.Zero(t, unsafeWrites)
				if terminal {
					require.False(t, db.Status.Databases[0].Ready)
					require.Empty(t, db.Status.Databases[0].DatabaseUID)
					require.True(t, hasCurrentReconcileFailure(db))
					require.Empty(t, repository.calls)
				} else {
					require.Contains(t, repository.calls, "payments")
					require.NotContains(t, repository.calls, "archive")
				}
			})
		}
	}
}

func TestTerminalManagedSecretRepairHasBoundedReadOnlyRetry(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	admin, _ := ResolveSecretNames(db.Name, db.Spec.Databases[0])
	secret := new(corev1.Secret)
	require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: admin, Namespace: db.Namespace}, secret))
	require.NoError(t, base.Delete(t.Context(), secret))
	probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: rc.DatabaseProvisioner}
	rc.DatabaseProvisioner = probe
	run := func() time.Duration {
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		result, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
			t.Fatal("read-only retry cannot grant privileges")
			return nil, nil
		})
		require.NoError(t, err)
		require.True(t, hasCurrentReconcileFailure(db))
		return result.RequeueAfter
	}
	for range 2 {
		delay := run()
		require.Positive(t, delay)
		require.LessOrEqual(t, delay, 30*time.Second)
		require.False(t, db.Status.Databases[0].Ready)
	}
	secret.ResourceVersion, secret.UID, secret.OwnerReferences = "", "", nil
	require.NoError(t, base.Create(t.Context(), secret))
	require.Zero(t, run(), "healthy terminal resources do not poll")
	require.True(t, db.Status.Databases[0].Ready)
	require.Zero(t, probe.applyCalls)
	require.Zero(t, probe.observeCalls)
}

func TestRemovalObservedDuringApplyCannotEraseGrantProof(t *testing.T) {
	for _, removalCount := range []int{1, 2} {
		t.Run(fmt.Sprintf("removed=%d", removalCount), func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Status.Databases[2].DatabaseRef = &corev1.LocalObjectReference{Name: cnpgDatabaseResourceName(db, "blocked", "primary-cnpg")}
			db.Status.Databases[2].DatabaseUID = "blocked-uid"
			db.Status.Databases[2].Ready = true
			db.Status.ReconcileFailureType = ""
			db.Status.Phase = new(string(readyDBPhase))
			for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
				meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionTrue, Reason: "Available", ObservedGeneration: db.Generation})
			}
			require.NoError(t, base.Status().Update(t.Context(), db))
			key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
			removed, firstPass := false, true
			checkedWrites := 0
			rc.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if removed && firstPass {
					published := obj.(*platformApi.PostgresDatabase)
					checkedWrites++
					for i := range removalCount {
						require.False(t, published.Status.Databases[i].Ready, "no intermediate status publication may retain removed database readiness")
						require.Empty(t, published.Status.Databases[i].DatabaseUID, "observed removal must revoke grants in the SAME publication")
					}
					require.True(t, published.Status.Databases[2].Ready)
				}
				return next.SubResource(name).Update(ctx, obj, opts...)
			}})
			rc.DatabaseProvisioner = beforeDatabaseApply{DatabaseProvisioner: rc.DatabaseProvisioner, before: func() {
				if removed {
					return
				}
				removed = true
				for i := range removalCount {
					provider := new(cnpgv1.Database)
					require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[i].DatabaseRef.Name, Namespace: db.Namespace}, provider))
					provider.Spec.Ensure = cnpgv1.EnsureAbsent
					require.NoError(t, base.Update(t.Context(), provider))
				}
			}}
			repository := new(stubDBRepo)
			run := func() error {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return repository, nil })
				return err
			}
			require.ErrorContains(t, run(), "durable bootstrap invalidation")
			require.Positive(t, checkedWrites)
			firstPass = false
			provider := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), key, provider))
			require.Equal(t, cnpgv1.EnsureAbsent, provider.Spec.Ensure)
			require.Empty(t, repository.calls)
			for i := range removalCount {
				require.False(t, db.Status.Databases[i].Ready, "every removed database must lose readiness in the same publication")
			}
			require.True(t, db.Status.Databases[2].Ready, "independent database still converges")
			for i := range removalCount {
				repaired := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[i].DatabaseRef.Name, Namespace: db.Namespace}, repaired))
				repaired.Spec.Ensure = cnpgv1.EnsurePresent
				repaired.Generation++
				require.NoError(t, base.Update(t.Context(), repaired))
				repaired.Status.Applied = new(true)
				repaired.Status.ObservedGeneration = repaired.Generation
				require.NoError(t, base.Status().Update(t.Context(), repaired))
			}
			for range 3 {
				require.NoError(t, run())
			}
			require.Contains(t, repository.calls, "payments")
			if removalCount == 1 {
				require.NotContains(t, repository.calls, "archive")
			} else {
				require.Contains(t, repository.calls, "archive")
			}
			require.NotContains(t, repository.calls, "blocked")
			require.True(t, db.Status.Databases[0].Ready)
		})
	}
}

func TestTerminalApplyRemovalRevokesReceiptBeforeExternalRestore(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	db.Spec.Databases[0].AllowConnections = new(false)
	require.NoError(t, base.Update(t.Context(), db))
	key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
	removed := false
	rc.DatabaseCloser = beforeDatabaseClose{DatabaseCloser: rc.DatabaseCloser, before: func() {
		if removed {
			return
		}
		removed = true
		provider := new(cnpgv1.Database)
		require.NoError(t, base.Get(t.Context(), key, provider))
		provider.Spec.Ensure = cnpgv1.EnsureAbsent
		require.NoError(t, base.Update(t.Context(), provider))
	}}
	original := db.Status.DeepCopy()
	publications := 0
	rc.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if removed {
			publications++
			actual := obj.(*platformApi.PostgresDatabase)
			require.False(t, actual.Status.Databases[0].Ready)
			require.Empty(t, actual.Status.Databases[0].DatabaseUID)
			require.True(t, actual.Status.Databases[1].Ready)
			require.True(t, hasCurrentReconcileFailure(actual))
		}
		return next.SubResource(name).Update(ctx, obj, opts...)
	}})
	run := func() error {
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
			t.Fatal("unchanged terminal generation cannot retry SQL grants")
			return nil, nil
		})
		return err
	}
	require.NoError(t, run())
	require.Positive(t, publications, "late removal must publish its invalidation before returning")
	provider := new(cnpgv1.Database)
	require.NoError(t, base.Get(t.Context(), key, provider))
	require.Equal(t, cnpgv1.EnsureAbsent, provider.Spec.Ensure)
	provider.Spec.Ensure = cnpgv1.EnsurePresent
	provider.Generation++
	require.NoError(t, base.Update(t.Context(), provider))
	provider.Status.Applied = new(true)
	provider.Status.ObservedGeneration = provider.Generation
	require.NoError(t, base.Status().Update(t.Context(), provider))
	for range 3 {
		require.NoError(t, run())
	}
	require.False(t, db.Status.Databases[0].Ready)
	require.Empty(t, db.Status.Databases[0].DatabaseUID)
	require.Equal(t, meta.FindStatusCondition(original.Conditions, string(privilegesReady)), meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady)))
}
