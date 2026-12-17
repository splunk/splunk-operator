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

// Characterization tests for status-write behavior captured before the
// step-based pipeline refactor.

import (
	"context"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"slices"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// buildFreshDatabaseObjects returns enough objects for PostgresDatabaseService
// to converge a fresh database without test-side status bookkeeping.
func buildFreshDatabaseObjects(requestName types.NamespacedName, dbName string) []client.Object {
	postgresDB := &platformv1alpha1.PostgresDatabase{
		ObjectMeta: metav1.ObjectMeta{
			Name:       requestName.Name,
			Namespace:  requestName.Namespace,
			UID:        types.UID("postgresdb-uid"),
			Generation: 1,
			Finalizers: []string{postgresDatabaseFinalizerName},
		},
		Spec: platformv1alpha1.PostgresDatabaseSpec{
			ClusterRef: corev1.LocalObjectReference{Name: "primary-cluster"},
			Databases:  []platformv1alpha1.DatabaseDefinition{{Name: dbName}},
		},
	}

	roleOwners := map[string]platformv1alpha1.RoleOwnerReference{
		adminRoleName(dbName): {Name: postgresDB.Name, UID: string(postgresDB.UID)},
		rwRoleName(dbName):    {Name: postgresDB.Name, UID: string(postgresDB.UID)},
	}

	postgresCluster := &platformv1alpha1.PostgresCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "primary-cluster", Namespace: requestName.Namespace},
		Status: platformv1alpha1.PostgresClusterStatus{
			Phase: strPtr(string(dbclusterinfo.LifecycleReady)),
			ProvisionerRef: &corev1.ObjectReference{
				APIVersion: cnpgv1.SchemeGroupVersion.String(), Kind: "Cluster",
				Name: "primary-cnpg", Namespace: requestName.Namespace,
				UID: "cnpg-cluster-uid",
			},
			Resources: &platformv1alpha1.PostgresClusterResources{
				SuperUserSecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "primary-superuser"},
					Key:                  secretKeyPassword,
				},
			},
			ManagedRolesStatus: &platformv1alpha1.ManagedRolesStatus{
				Reconciled: []string{adminRoleName(dbName), rwRoleName(dbName)},
				RoleOwners: roleOwners,
			},
		},
	}

	cnpgCluster := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "primary-cnpg", Namespace: requestName.Namespace, UID: "cnpg-cluster-uid"},
		Status: cnpgv1.ClusterStatus{
			ManagedRolesStatus: cnpgv1.ManagedRoles{
				ByStatus: map[cnpgv1.RoleStatus][]string{cnpgv1.RoleStatusReconciled: {adminRoleName(dbName), rwRoleName(dbName)}},
			},
			WriteService: "primary-rw",
			ReadService:  "primary-ro",
		},
	}

	superSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "primary-superuser", Namespace: requestName.Namespace},
		Data:       map[string][]byte{secretKeyPassword: []byte(dbName)},
	}

	cnpgDatabase := &cnpgv1.Database{
		ObjectMeta: metav1.ObjectMeta{
			Name:       cnpgDatabaseResourceName(postgresDB, dbName, "primary-cnpg"),
			Namespace:  requestName.Namespace,
			UID:        types.UID("cnpg-database-uid"),
			Generation: 1,
		},
		Spec: cnpgv1.DatabaseSpec{
			ClusterRef: corev1.LocalObjectReference{Name: "primary-cnpg"},
			Name:       dbName,
			Owner:      adminRoleName(dbName),
		},
		Status: cnpgv1.DatabaseStatus{Applied: boolPtr(true), ObservedGeneration: 1},
	}

	return []client.Object{postgresDB, postgresCluster, cnpgCluster, superSecret, cnpgDatabase}
}

func TestSteadyStateReconcilePreservesEveryPublishedReadyStatus(t *testing.T) {
	scheme := testScheme(t)
	ctx := t.Context()
	requestName := types.NamespacedName{Name: "primary", Namespace: "dbs"}
	dbName := "payments"

	statusWrites := 0
	var published []platformv1alpha1.PostgresDatabaseStatus
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&platformv1alpha1.PostgresDatabase{}, &platformv1alpha1.PostgresCluster{}).
		WithObjects(buildFreshDatabaseObjects(requestName, dbName)...).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if subResourceName == "status" {
					if db, ok := obj.(*platformv1alpha1.PostgresDatabase); ok {
						statusWrites++
						published = append(published, *db.Status.DeepCopy())
					}
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	newDBRepo := func(_ context.Context, _, _, _ string) (ports.DBRepo, error) { return &stubDBRepo{}, nil }
	metrics := &captureMetricsRecorder{}
	rc := &ReconcileContext{
		Client:              c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(20),
		Metrics:             metrics,
		ClusterReader:       dbadapter.NewClusterReader(c),
		DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c),
	}

	// Settle first; this test pins only the steady-state pass below.
	settled := &platformv1alpha1.PostgresDatabase{}
	for range 8 {
		require.NoError(t, c.Get(ctx, requestName, settled))
		before := settled.Status.DeepCopy()
		_, err := PostgresDatabaseService(ctx, rc, settled, newDBRepo)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, requestName, settled))
		if settled.Status.Phase != nil && *settled.Status.Phase == string(readyDBPhase) && equality.Semantic.DeepEqual(*before, settled.Status) {
			break
		}
	}
	require.NoError(t, c.Get(ctx, requestName, settled))
	require.NotNil(t, settled.Status.Phase)
	require.Equal(t, string(readyDBPhase), *settled.Status.Phase, "must reach Ready before the steady-state pass under test")

	statusWrites = 0
	published = nil
	metrics.provisioningDurations = nil
	readyBefore := *meta.FindStatusCondition(settled.Status.Conditions, string(readyCondition))
	for range 3 {
		require.NoError(t, c.Get(ctx, requestName, settled))
		result, err := PostgresDatabaseService(ctx, rc, settled, newDBRepo)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)
	}
	for _, status := range published {
		require.Equal(t, new(string(readyDBPhase)), status.Phase, "pollers must never observe routine Provisioning writes")
		require.Equal(t, &readyBefore, meta.FindStatusCondition(status.Conditions, string(readyCondition)),
			"watches must retain the aggregate Ready condition and its transition time")
		for _, database := range status.Databases {
			require.True(t, database.Ready, "credential publication must preserve completed database readiness")
		}
	}
	require.Zero(t, statusWrites, "unchanged healthy status must not generate API writes")
	require.Empty(t, metrics.provisioningDurations,
		"a steady-state pass that was already Ready must not start a new readiness cycle, "+
			"so no provisioning-duration observation is recorded")

	// A real spec edit must never attach the new generation to the old row proof,
	// including the first successful provider check before database observation.
	previousRows := settled.Status.DeepCopy().Databases
	settled.Generation++
	settled.Spec.Databases[0].ConnectionLimit = new(int32(12))
	require.NoError(t, c.Update(ctx, settled))
	published = nil
	_, err := PostgresDatabaseService(ctx, rc, settled, newDBRepo)
	require.NoError(t, err)
	require.NotEmpty(t, published)
	advancedGeneration := false
	for _, status := range published {
		if status.ObservedGeneration == nil || *status.ObservedGeneration != settled.Generation {
			continue // Participation publication keeps the old readiness generation.
		}
		if !advancedGeneration {
			advancedGeneration = true
			expected := slices.Clone(previousRows)
			for i := range expected {
				expected[i].Ready = false
			}
			require.Equal(t, expected, status.Databases, "generation advancement must atomically withdraw old rows and retain bootstrap receipts")
		}
		for _, database := range status.Databases {
			if !database.Ready {
				continue
			}
			for _, prerequisite := range []conditionTypes{clusterReady, secretsReady, configMapsReady, rolesReady, databasesReady} {
				condition := meta.FindStatusCondition(status.Conditions, string(prerequisite))
				require.NotNil(t, condition)
				require.Equal(t, settled.Generation, condition.ObservedGeneration, "ready rows require current database observation")
				require.Equal(t, metav1.ConditionTrue, condition.Status)
			}
		}
	}
	require.True(t, advancedGeneration)
	require.NoError(t, c.Get(ctx, requestName, settled))
	require.True(t, databaseReadyForGeneration(settled), "the edited database must recover to Ready")
	require.Equal(t, previousRows, settled.Status.Databases, "revalidating a spec edit retains resource identities and completed bootstrap")
	published = nil
	for range 3 {
		require.NoError(t, c.Get(ctx, requestName, settled))
		_, err := PostgresDatabaseService(ctx, rc, settled, newDBRepo)
		require.NoError(t, err)
	}
	require.Empty(t, published, "settled same-generation reconciliation must return to zero writes")

	// A Ready logical parent cannot hide loss of its authoritative provider.
	provider := new(cnpgv1.Cluster)
	providerKey := client.ObjectKey{Namespace: requestName.Namespace, Name: "primary-cnpg"}
	require.NoError(t, c.Get(ctx, providerKey, provider))
	parent := new(platformv1alpha1.PostgresCluster)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: requestName.Namespace, Name: "primary-cluster"}, parent))
	for _, loss := range []string{"missing", "replaced"} {
		t.Run(loss, func(t *testing.T) {
			if loss == "missing" {
				require.NoError(t, c.Delete(ctx, provider))
			} else {
				parent.Status.ProvisionerRef.UID = "different-provider-uid"
				require.NoError(t, c.Status().Update(ctx, parent))
			}
			published = nil
			for attempt := range 3 {
				require.NoError(t, c.Get(ctx, requestName, settled))
				if attempt == 1 {
					settled.Generation++
					settled.Spec.Databases[0].Extensions = []string{"pgcrypto"}
					require.NoError(t, c.Update(ctx, settled))
				}
				before := settled.Status.DeepCopy()
				_, err := PostgresDatabaseService(ctx, rc, settled, newDBRepo)
				require.Error(t, err)
				require.NoError(t, c.Get(ctx, requestName, settled))
				require.Equal(t, new(string(pendingDBPhase)), settled.Status.Phase)
				require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(settled.Status.Conditions, string(readyCondition)).Status)
				for _, database := range settled.Status.Databases {
					require.False(t, database.Ready, "provider loss must withdraw row readiness even after a generation change")
				}
				for i := range before.Databases {
					before.Databases[i].Ready = false
					before.Databases[i].DatabaseUID = ""
				}
				require.Equal(t, before.Databases, settled.Status.Databases, "confirmed physical provider loss must preserve cleanup references and revoke bootstrap UIDs")
			}
			for _, status := range published {
				require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(status.Conditions, string(clusterReady)).Status,
					"provider failure must never publish a transient positive parent condition")
				for _, database := range status.Databases {
					require.False(t, database.Ready, "every failure write must withdraw row readiness")
				}
			}

			if loss == "missing" {
				provider.ResourceVersion = ""
				require.NoError(t, c.Create(ctx, provider))
			} else {
				parent.Status.ProvisionerRef.UID = ""
				require.NoError(t, c.Status().Update(ctx, parent))
			}
			_, err := PostgresDatabaseService(ctx, rc, settled, newDBRepo)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, requestName, settled))
			require.Equal(t, new(string(readyDBPhase)), settled.Status.Phase)
			require.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(settled.Status.Conditions, string(readyCondition)).Status)
		})
	}
}

func TestCharacterization_CurrentTerminalFailureWritesNoStatus(t *testing.T) {
	scheme := testScheme(t)
	ctx := t.Context()
	requestName := types.NamespacedName{Name: "primary", Namespace: "dbs"}

	postgresDB := &platformv1alpha1.PostgresDatabase{
		ObjectMeta: metav1.ObjectMeta{
			Name:       requestName.Name,
			Namespace:  requestName.Namespace,
			UID:        types.UID("postgresdb-uid"),
			Generation: 5,
			Finalizers: []string{postgresDatabaseFinalizerName},
		},
		Spec: platformv1alpha1.PostgresDatabaseSpec{
			ClusterRef: corev1.LocalObjectReference{Name: "primary-cluster"},
			Databases:  []platformv1alpha1.DatabaseDefinition{{Name: "payments"}},
		},
		Status: platformv1alpha1.PostgresDatabaseStatus{
			Phase:                strPtr(string(failedDBPhase)),
			ObservedGeneration:   int64Ptr(5),
			ReconcileFailureType: reconcileFailurePrivileges,
			Conditions: []metav1.Condition{
				{
					Type:               string(privilegesReady),
					Status:             metav1.ConditionFalse,
					Reason:             string(reasonPrivilegesTerminalFailure),
					Message:            "Failed to grant RW role privileges. Manual intervention required.",
					ObservedGeneration: 5,
				},
			},
		},
	}

	statusWrites := 0
	parent := &platformv1alpha1.PostgresCluster{
		Name: postgresDB.Spec.ClusterRef.Name, Namespace: postgresDB.Namespace,
		Status: platformv1alpha1.PostgresClusterStatus{Phase: new("Ready")},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&platformv1alpha1.PostgresDatabase{}).
		WithObjects(postgresDB, parent, &cnpgv1.Cluster{Name: parent.Name, Namespace: parent.Namespace}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if subResourceName == "status" {
					statusWrites++
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10), ClusterReader: dbadapter.NewClusterReader(c)}
	newDBRepo := func(_ context.Context, _, _, _ string) (ports.DBRepo, error) { return &stubDBRepo{}, nil }

	// The first pass may publish custom metrics and restore readiness conditions;
	// the repeated pass below is the sticky failure path under test.
	before := &platformv1alpha1.PostgresDatabase{}
	require.NoError(t, c.Get(ctx, requestName, before))
	result, err := PostgresDatabaseService(ctx, rc, before, newDBRepo)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)

	statusWrites = 0
	current := &platformv1alpha1.PostgresDatabase{}
	require.NoError(t, c.Get(ctx, requestName, current))
	result, err = PostgresDatabaseService(ctx, rc, current, newDBRepo)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	require.Zero(t, statusWrites, "the sticky current-terminal-failure short-circuit must not write status at all once custom-metrics publication has converged")
}
