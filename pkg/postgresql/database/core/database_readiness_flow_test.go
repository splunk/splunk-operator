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

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newDatabaseReadinessFlow(t *testing.T, definitions []platformv1alpha1.DatabaseDefinition, status platformv1alpha1.PostgresDatabaseStatus, provisioner DatabaseProvisioner, observe func(platformv1alpha1.PostgresDatabaseStatus)) (*ReconcileContext, *platformv1alpha1.PostgresDatabase) {
	t.Helper()
	objects := buildFreshDatabaseObjects(types.NamespacedName{Name: "primary", Namespace: "dbs"}, definitions[0].Name)
	db := objects[0].(*platformv1alpha1.PostgresDatabase)
	db.Generation = 2
	db.Spec.Databases = definitions
	db.Status = status
	parent := objects[1].(*platformv1alpha1.PostgresCluster)
	parent.Status.ManagedRolesStatus.Reconciled = getDesiredRoles(db)
	for _, role := range getDesiredRoles(db) {
		parent.Status.ManagedRolesStatus.RoleOwners[role] = platformv1alpha1.RoleOwnerReference{Name: db.Name, UID: string(db.UID)}
	}
	scheme := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db, parent).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if current, ok := obj.(*platformv1alpha1.PostgresDatabase); ok && name == "status" {
					observe(*current.Status.DeepCopy())
				}
				return next.Status().Update(ctx, obj, opts...)
			},
		}).Build()
	// Supply every existing credential before the checked full reconcile paths.
	require.NoError(t, reconcileRoleSecrets(t.Context(), c, scheme, db, nil))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
	return &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: provisioner, DatabaseCloser: new(stubDatabaseCloser)}, db
}

func TestHealthyCredentialRefreshPreservesIndependentRowProofs(t *testing.T) {
	definitions := []platformv1alpha1.DatabaseDefinition{{Name: "established"}, {Name: "unready"}, {Name: "newdb"}}
	status := platformv1alpha1.PostgresDatabaseStatus{Phase: new(string(provisioningDBPhase)), ObservedGeneration: new(int64(2)),
		Databases: []platformv1alpha1.DatabaseInfo{
			{Name: "established", Ready: true, Message: "existing ready proof", DatabaseRef: &corev1.LocalObjectReference{Name: "primary-primary-cnpg-established"}, DatabaseUID: "established-uid"},
			{Name: "unready", Message: "existing pending proof", DatabaseRef: &corev1.LocalObjectReference{Name: "primary-primary-cnpg-unready"}, DatabaseUID: "unready-uid"},
		},
	}
	expectEstablishedReady := true
	publications := 0
	rc, db := newDatabaseReadinessFlow(t, definitions, status, &stubDatabaseProvisioner{}, func(published platformv1alpha1.PostgresDatabaseStatus) {
		publications++
		for _, row := range published.Databases {
			switch row.Name {
			case "established":
				require.Equal(t, expectEstablishedReady, row.Ready)
				require.Equal(t, "existing ready proof", row.Message)
				require.Equal(t, types.UID("established-uid"), row.DatabaseUID)
			case "unready":
				require.False(t, row.Ready)
				require.Equal(t, "existing pending proof", row.Message)
				require.Equal(t, types.UID("unready-uid"), row.DatabaseUID)
			case "newdb":
				require.False(t, row.Ready, "credential availability cannot bootstrap a new row")
			}
		}
	})
	r := &databaseReconciliation{rc: rc, db: db, databaseEnvironmentName: "primary-cnpg", previouslyProvisionedDatabases: existingDatabaseStatus(db)}
	refresh := func() {
		t.Helper()
		for range 3 {
			require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			_, err, stop := r.reconcileCredentials(t.Context())
			require.NoError(t, err)
			require.False(t, stop)
		}
	}
	refresh()
	require.NotZero(t, publications)
	expectEstablishedReady = false
	db.Generation++
	db.Spec.Databases[0].ConnectionLimit = new(int32(12))
	require.NoError(t, rc.Client.Update(t.Context(), db))
	refresh() // Generation changes still invalidate existing row proof atomically.
	_, err, stop := r.providerObservationFailed(t.Context(), errors.New("provider unavailable"), false)
	require.Error(t, err)
	require.True(t, stop)
	refresh() // Healthy credentials cannot undo a global failure at this generation.
}

func TestMixedDatabaseReadinessAcrossEveryPublicationAndGrantRecovery(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(map[bool]string{false: "retryable", true: "terminal"}[terminal], func(t *testing.T) {
			definitions := []platformv1alpha1.DatabaseDefinition{
				{Name: "established", AllowConnections: new(false)}, {Name: "unready"},
				{Name: "newdb", AllowConnections: new(false)}, {Name: "recreated"}, {Name: "waiting"},
			}
			status := platformv1alpha1.PostgresDatabaseStatus{Phase: new(string(provisioningDBPhase)), ObservedGeneration: new(int64(2))}
			provider := &stubDatabaseProvisioner{}
			for _, definition := range definitions {
				row := platformv1alpha1.DatabaseInfo{Name: definition.Name, Roles: []platformv1alpha1.DatabaseRoleInfo{{Name: definition.Name + "_rw", Exists: true}}}
				if definition.Name == "established" || definition.Name == "unready" || definition.Name == "recreated" {
					row.DatabaseRef = &corev1.LocalObjectReference{Name: "primary-primary-cnpg-" + definition.Name}
					row.DatabaseUID = types.UID(definition.Name + "-uid")
				}
				row.Ready = definition.Name == "established"
				if definition.Name == "unready" {
					row.Message = "provider rejected database configuration"
				}
				status.Databases = append(status.Databases, row)
				observation := dbtypes.ObservedDatabase{Name: definition.Name, UID: definition.Name + "-uid", Found: true, Applied: true, Owned: true, ObservedGeneration: 1}
				observation.ConnectionsClosed = definition.Name == "established"
				if definition.Name == "recreated" {
					observation.UID = "replacement-uid"
				}
				if definition.Name == "unready" || definition.Name == "waiting" {
					observation.Applied = false
					observation.Message = "provider rejected database configuration"
				}
				provider.inspect.Databases = append(provider.inspect.Databases, observation)
				provider.observation.Databases = append(provider.observation.Databases, observation)
				provider.applyResult.Expected = append(provider.applyResult.Expected, dbtypes.ExpectedDatabase{Name: definition.Name, UID: observation.UID, Generation: 1})
			}
			partialProvider := true
			generationEdited := false
			granted := make(map[string]bool)
			publications := 0
			rc, db := newDatabaseReadinessFlow(t, definitions, status, provider, func(published platformv1alpha1.PostgresDatabaseStatus) {
				publications++
				for _, row := range published.Databases {
					switch row.Name {
					case "established":
						if !generationEdited {
							require.True(t, row.Ready, "every healthy same-generation phase must preserve the established row")
						}
						require.Empty(t, row.Message)
						require.Equal(t, types.UID("established-uid"), row.DatabaseUID)
						require.Equal(t, "primary-primary-cnpg-established", row.DatabaseRef.Name)
					case "unready":
						if partialProvider {
							require.False(t, row.Ready, "an unaffected false row must stay false during healthy credential refresh")
							require.Equal(t, "provider rejected database configuration", row.Message)
						}
					default:
						if row.Ready {
							require.True(t, granted[row.Name], "provider convergence cannot replace missing or recreated bootstrap proof: %s", row.Name)
						}
						if partialProvider {
							require.False(t, row.Ready)
							if row.Name == "waiting" && row.Message != "" {
								require.Equal(t, "provider rejected database configuration", row.Message, "concrete provider failure takes precedence over bootstrap waiting")
							}
						}
					}
				}
			})
			var grantErr error = errors.New("grant unavailable")
			if terminal {
				grantErr = ErrTerminal
			}
			var attempted []string
			newRepo := func(_ context.Context, _, name, _ string) (ports.DBRepo, error) {
				attempted = append(attempted, name)
				require.NotEqual(t, "established", name, "an established closed database must not be contacted")
				if grantErr == nil {
					granted[name] = true // No publication occurs between connection and the successful stub grant.
				}
				return &stubDBRepo{execErr: grantErr}, nil
			}
			run := func() error {
				t.Helper()
				require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, newRepo)
				return err
			}
			for range 3 {
				require.NoError(t, run())
			}
			require.NotZero(t, publications)
			require.Empty(t, attempted, "a mixed provider wait must not run grants")
			partialProvider = false
			for i := range provider.observation.Databases {
				provider.observation.Databases[i].Applied = true
				provider.observation.Databases[i].Message = ""
			}
			for range 3 {
				err := run()
				if terminal {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
			require.NotEmpty(t, attempted)
			if terminal {
				generationEdited = true
				db.Generation++
				db.Spec.Databases[2].ConnectionLimit = new(int32(12))
				require.NoError(t, rc.Client.Update(t.Context(), db))
			}
			grantErr = nil
			for range 3 {
				require.NoError(t, run())
			}
			require.True(t, databaseReadyForGeneration(db))
			require.Empty(t, db.Status.ReconcileFailureType)
			for _, name := range []string{"newdb", "recreated", "waiting"} {
				require.True(t, granted[name])
			}
			publications = 0
			for range 3 {
				require.NoError(t, run())
			}
			require.Zero(t, publications, "successful recovery must settle back to zero writes")
		})
	}
}

func TestStaleTerminalGrantRetryKeepsEveryTargetUnreadyUntilSuccessfulRetry(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(map[bool]string{false: "retryable", true: "terminal"}[terminal], func(t *testing.T) {
			definitions := []platformv1alpha1.DatabaseDefinition{{Name: "payments"}, {Name: "analytics"}}
			status := platformv1alpha1.PostgresDatabaseStatus{
				Phase: new(string(failedDBPhase)), ObservedGeneration: new(int64(1)), ReconcileFailureType: reconcileFailurePrivileges,
				Conditions: []metav1.Condition{{Type: string(privilegesReady), Status: metav1.ConditionFalse, Reason: string(reasonPrivilegesTerminalFailure), ObservedGeneration: 1}},
			}
			provider := &stubDatabaseProvisioner{}
			for _, definition := range definitions {
				status.Databases = append(status.Databases, platformv1alpha1.DatabaseInfo{Name: definition.Name,
					DatabaseRef: &corev1.LocalObjectReference{Name: "primary-primary-cnpg-" + definition.Name}, DatabaseUID: types.UID(definition.Name + "-uid"),
					Roles: []platformv1alpha1.DatabaseRoleInfo{{Name: definition.Name + "_rw", Exists: true}},
				})
				observation := dbtypes.ObservedDatabase{Name: definition.Name, UID: definition.Name + "-uid", Found: true, Applied: true, ObservedGeneration: 1}
				provider.inspect.Databases = append(provider.inspect.Databases, observation)
				provider.observation.Databases = append(provider.observation.Databases, observation)
				provider.applyResult.Expected = append(provider.applyResult.Expected, dbtypes.ExpectedDatabase{Name: definition.Name, UID: observation.UID, Generation: 1})
			}
			success := false
			granted := make(map[string]bool)
			publications := 0
			rc, db := newDatabaseReadinessFlow(t, definitions, status, provider, func(published platformv1alpha1.PostgresDatabaseStatus) {
				publications++
				for _, row := range published.Databases {
					if row.Ready {
						require.True(t, granted[row.Name], "every pre-grant and failure publication must retain the unresolved all-target retry blocker")
					}
					require.Equal(t, types.UID(row.Name+"-uid"), row.DatabaseUID)
					require.Equal(t, "primary-primary-cnpg-"+row.Name, row.DatabaseRef.Name)
				}
			})
			var attempted []string
			newRepo := func(_ context.Context, _, name, _ string) (ports.DBRepo, error) {
				attempted = append(attempted, name)
				if success {
					granted[name] = true // The returned stub grant succeeds without any intervening publication.
					return &stubDBRepo{}, nil
				}
				if terminal {
					return &stubDBRepo{execErr: ErrTerminal}, nil
				}
				return &stubDBRepo{execErr: errors.New("grant unavailable")}, nil
			}
			run := func() error {
				t.Helper()
				require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, newRepo)
				return err
			}
			for range 3 {
				err := run()
				if terminal {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
			require.NotZero(t, publications)
			require.Contains(t, attempted, "payments")
			require.Contains(t, attempted, "analytics")
			if terminal {
				db.Generation++
				db.Spec.Databases[0].ConnectionLimit = new(int32(12))
				require.NoError(t, rc.Client.Update(t.Context(), db))
			}
			success = true
			attempted = nil
			require.NoError(t, run())
			require.Equal(t, []string{"payments", "analytics"}, attempted, "stale terminal recovery retains the deliberate all-database retry")
			require.True(t, databaseReadyForGeneration(db))
			require.Empty(t, db.Status.ReconcileFailureType)
			require.NoError(t, run()) // Settle the successful-grant message to the steady-state message.
			publications = 0
			for range 3 {
				require.NoError(t, run())
			}
			require.Zero(t, publications)
		})
	}
}
