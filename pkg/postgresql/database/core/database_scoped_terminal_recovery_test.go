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
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func scopedTerminalFixture() *platformApi.PostgresDatabase {
	db := verifiedServingDatabase()
	db.UID = "request-uid"
	db.Spec.ClusterRef.Name = "primary"
	db.Status.Databases[0].DatabaseRef.Name = cnpgDatabaseResourceName(db, "payments", "")
	db.Spec.Databases = append(db.Spec.Databases, platformApi.DatabaseDefinition{Name: "newdb", AllowConnections: new(false)}, platformApi.DatabaseDefinition{Name: "pending"})
	db.Status.Databases = append(db.Status.Databases, platformApi.DatabaseInfo{Name: "newdb", Message: "Waiting for initial application privileges"}, platformApi.DatabaseInfo{Name: "pending", Message: "Provider is still applying"})
	db.Status.Databases[0].Message = "Established database proof"
	db.Status.Databases[0].DatabaseUID = "established-uid"
	return db
}

func TestVerifiedSiblingPreservesMessageDuringScopedBootstrapWait(t *testing.T) {
	db := scopedTerminalFixture()
	before := *db.Status.Databases[0].DeepCopy()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db).Build()
	r := &databaseReconciliation{db: db, wasReady: true, rc: &ReconcileContext{Client: c, APIReader: c, Recorder: record.NewFakeRecorder(10)}}
	observed := databaseProvisioningResult{bootstrap: db.Spec.Databases[1:2], ready: map[string]bool{before.Name: true}}
	observed.reasons = databaseReadinessReasons(observed, observed.bootstrap)
	_, err, stop := r.waitForDatabaseBootstrap(t.Context(), observed, true)
	require.NoError(t, err)
	require.False(t, stop)
	require.Equal(t, before, db.Status.Databases[0], "revalidation must preserve an already-ready sibling and its informational message")
	require.False(t, db.Status.Databases[1].Ready)
	require.Equal(t, "Waiting for initial application privileges", db.Status.Databases[1].Message)
}

func TestScopedTerminalFailurePersistsTargetsWithProvenanceDespiteStatusFailure(t *testing.T) {
	for _, failure := range []string{"none", "rejected", "conflict"} {
		t.Run(failure, func(t *testing.T) {
			db := scopedTerminalFixture()
			original := *db.Status.Databases[0].DeepCopy()
			var statusErr error
			if failure == "rejected" {
				statusErr = errors.New("terminal status rejected")
			} else if failure == "conflict" {
				statusErr = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, errors.New("terminal status conflict"))
			}
			writes := 0
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "physical", Status: cnpgv1.ClusterStatus{WriteService: "provider-rw", ReadService: "provider-ro"}}).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					current := object.(*platformApi.PostgresDatabase)
					if name == "status" && meta.IsStatusConditionFalse(current.Status.Conditions, string(privilegesReady)) {
						writes++
						require.Equal(t, original, current.Status.Databases[0], "a scoped grant failure cannot invalidate the established sibling")
						require.False(t, current.Status.Databases[1].Ready)
						require.False(t, current.Status.Databases[2].Ready)
						require.Equal(t, "PrivilegesTerminalFailureScoped", meta.FindStatusCondition(current.Status.Conditions, string(privilegesReady)).Reason)
						if statusErr != nil {
							return statusErr
						}
					}
					return next.Status().Update(ctx, object, opts...)
				},
			}).Build()
			provisioner := new(stubDatabaseProvisioner)
			closer := stubClosureDependencies(db, provisioner)
			r := &databaseReconciliation{db: db, providerClusterName: "provider", databaseEnvironmentName: "primary", rc: &ReconcileContext{Client: c, APIReader: c, Recorder: record.NewFakeRecorder(10), DatabaseProvisioner: provisioner, DatabaseCloser: closer}}
			seedClosureServingFacts(t, r, provisioner)
			result, err, stop := r.handlePrivilegesError(t.Context(), ErrTerminal, db.Spec.Databases[1:2])
			require.True(t, stop)
			if failure == "rejected" {
				require.ErrorIs(t, err, statusErr)
			} else {
				require.NoError(t, err)
			}
			if failure == "conflict" {
				require.True(t, result.Requeue)
			}
			require.Equal(t, 1, writes)
			require.Len(t, closer.requests, 1, "requested closure remains independent of terminal status persistence")
			require.NotEmpty(t, closer.requests[0].Instance.UID)
			require.Empty(t, provisioner.desired)
			stored := new(platformApi.PostgresDatabase)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), stored))
			if statusErr != nil {
				require.Empty(t, stored.Status.ReconcileFailureType, "a rejected write must not persist scoped provenance")
			} else {
				require.True(t, hasCurrentReconcileFailure(stored))
			}
		})
	}
}

func TestScopedTerminalFailureSurvivesReloadOutageAndProviderLoss(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		for _, loss := range []string{"missing", "uid mismatch"} {
			for _, publication := range []string{"accepted", "rejected", "conflict"} {
				t.Run(map[bool]string{false: "legacy", true: "scoped"}[scoped]+"/"+loss+"/"+publication, func(t *testing.T) {
					db := scopedTerminalFixture()
					db.Status.Databases[0].DatabaseRef.Name = cnpgDatabaseResourceName(db, "payments", "provider")
					db.Status.Phase = new(string(failedDBPhase))
					db.Status.ReconcileFailureType = reconcileFailurePrivileges
					reason := reasonPrivilegesTerminalFailure
					if scoped {
						reason = reasonPrivilegesTerminalFailureScoped
					}
					for _, condition := range []conditionTypes{privilegesReady, readyCondition} {
						meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionFalse, Reason: string(reason), Message: "Initial application privileges failed", ObservedGeneration: db.Generation})
					}
					original := *db.Status.Databases[0].DeepCopy()
					provider := &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "expected", Status: cnpgv1.ClusterStatus{WriteService: "provider-rw", ReadService: "provider-ro"}}
					roles := &platformApi.ManagedRolesStatus{RoleOwners: make(map[string]platformApi.RoleOwnerReference)}
					for _, role := range getDesiredRoles(db) {
						roles.Reconciled = append(roles.Reconciled, role)
						roles.RoleOwners[role] = platformApi.RoleOwnerReference{Name: db.Name, UID: string(db.UID)}
					}
					bundles := []client.Object{db, provider}
					admin, rw := ResolveSecretNames(db.Name, db.Spec.Databases[0])
					owner := *metav1.NewControllerRef(db, platformApi.GroupVersion.WithKind("PostgresDatabase"))
					for role, name := range map[string]string{adminRoleName("payments"): admin, rwRoleName("payments"): rw} {
						bundles = append(bundles, &corev1.Secret{Name: name, Namespace: db.Namespace, OwnerReferences: []metav1.OwnerReference{owner}, Data: map[string][]byte{secretKeyUsername: []byte(role), secretKeyPassword: []byte("fixture-password")}})
					}
					endpoints, endpointErr := resolveClusterEndpoints(nil, provider, db.Namespace)
					require.NoError(t, endpointErr)
					data, _, dataErr := buildDatabaseConfigMapDataForDatabase(db.Spec.Databases[0], endpoints)
					require.NoError(t, dataErr)
					bundles = append(bundles, &corev1.ConfigMap{Name: db.Status.Databases[0].ConfigMapRef.Name, Namespace: db.Namespace, OwnerReferences: []metav1.OwnerReference{owner}, Data: data})
					writes, failedWrites, reads := 0, 0, 0
					receiptsInvalid := false
					var statusErr error
					c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(bundles...).WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
						writes++
						current := object.(*platformApi.PostgresDatabase)
						if meta.IsStatusConditionFalse(current.Status.Conditions, string(clusterReady)) {
							for _, row := range current.Status.Databases {
								require.False(t, row.Ready, "global provider loss overrides scoped preservation in the SAME publication")
							}
							if statusErr != nil {
								failedWrites++
								return statusErr
							}
						}
						return next.Status().Update(ctx, object, opts...)
					}}).Build()
					card := testResolvedClusterCard("primary", db.Namespace, "provider")
					card.Authoritative.Identity.UID = provider.UID
					provisioner := &stubDatabaseProvisioner{inspect: dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "payments", UID: string(db.Status.Databases[0].DatabaseUID), Found: true, Applied: true, Owned: true}}}}
					closer := stubClosureDependencies(db, provisioner)
					rc := &ReconcileContext{Client: c, APIReader: c, Recorder: record.NewFakeRecorder(50), DatabaseProvisioner: provisioner, DatabaseCloser: closer, ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) {
						reads++
						return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: card, ManagedRolesStatus: roles}, nil
					})}
					run := func(expectError bool, ready bool) error {
						t.Helper()
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
						r := &databaseReconciliation{db: db, rc: rc}
						_, err, stop := r.recoverTerminalFailure(t.Context())
						require.True(t, stop, "both terminal reasons retain the current-generation short circuit")
						if expectError {
							require.Error(t, err)
						} else {
							require.NoError(t, err)
						}
						require.Equal(t, ready, db.Status.Databases[0].Ready)
						require.Equal(t, original.DatabaseRef, db.Status.Databases[0].DatabaseRef)
						if receiptsInvalid {
							require.Empty(t, db.Status.Databases[0].DatabaseUID)
						} else {
							require.Equal(t, original.DatabaseUID, db.Status.Databases[0].DatabaseUID)
						}
						require.False(t, db.Status.Databases[1].Ready)
						require.False(t, db.Status.Databases[2].Ready)
						require.True(t, hasCurrentReconcileFailure(db))
						return err
					}
					run(false, scoped)
					settledWrites := writes
					run(false, scoped)
					require.Equal(t, settledWrites, writes, "terminal reload settles without repeated writes")
					for range 2 {
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
						require.NoError(t, ReportCNPGAvailability(t.Context(), c, db, errors.New("controller unavailable")))
						require.Equal(t, scoped, db.Status.Databases[0].Ready, "controller-only outage honors explicit terminal provenance")
					}
					require.NoError(t, c.Delete(t.Context(), provider))
					if loss == "uid mismatch" {
						require.NoError(t, c.Create(t.Context(), &cnpgv1.Cluster{Name: provider.Name, Namespace: provider.Namespace, UID: "replacement"}))
					}
					if publication == "rejected" {
						statusErr = errors.New("provider status rejected")
					} else if publication == "conflict" {
						statusErr = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, errors.New("provider status conflict"))
					}
					closer.requests = nil
					receiptsInvalid = true
					beforeReads := reads
					err := run(true, false)
					require.GreaterOrEqual(t, reads-beforeReads, 2, "closure must independently read authoritative identity despite readiness errors")
					require.Empty(t, closer.requests, "the closure UID guard must reject an absent or replaced physical provider")
					if statusErr != nil {
						require.Positive(t, failedWrites)
						require.ErrorIs(t, err, statusErr, "keep the independent publication failure retryable")
						stored := new(platformApi.PostgresDatabase)
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), stored))
						require.Equal(t, original.DatabaseUID, stored.Status.Databases[0].DatabaseUID, "a rejected write is not durable invalidation")
					}
					statusErr = nil
					run(true, false)
					settledWrites = writes
					run(true, false)
					require.Equal(t, settledWrites, writes, "the accepted repeated negative must not churn status")
					if loss == "uid mismatch" {
						require.NoError(t, c.Delete(t.Context(), &cnpgv1.Cluster{Name: provider.Name, Namespace: provider.Namespace}))
					}
					provider.ResourceVersion = ""
					require.NoError(t, c.Create(t.Context(), provider))
					run(false, false)
					require.NotEmpty(t, closer.requests, "restoring identity resumes the independent requested closure")
				})
			}
		}
	}
}
