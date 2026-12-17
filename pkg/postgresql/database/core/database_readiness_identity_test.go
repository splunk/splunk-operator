/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type readinessInspectProvisioner struct {
	DatabaseProvisioner
	inspect func(dbtypes.ProvisionerTarget, []dbtypes.DatabaseIdentity)
}

func (p readinessInspectProvisioner) Inspect(ctx context.Context, target dbtypes.ProvisionerTarget, identities []dbtypes.DatabaseIdentity) (dbtypes.Observation, error) {
	p.inspect(target, identities)
	return p.DatabaseProvisioner.Inspect(ctx, target, identities)
}

type readinessGrantRepo struct {
	*stubDBRepo
	granted func()
}

func (r readinessGrantRepo) AssignRequiredPermissionsToRole(ctx context.Context, name string, roles ports.DatabaseRoleNames) error {
	if err := r.stubDBRepo.AssignRequiredPermissionsToRole(ctx, name, roles); err != nil {
		return err
	}
	r.granted()
	return nil
}

func TestProviderSwitchPreservesDatabaseIdentityUntilGreenBootstrap(t *testing.T) {
	definitions := []platformv1alpha1.DatabaseDefinition{{Name: "orders"}}
	blueRef := &corev1.LocalObjectReference{Name: "primary-primary-cnpg-orders"}
	greenRef := &corev1.LocalObjectReference{Name: "primary-green-cnpg-orders"}
	status := platformv1alpha1.PostgresDatabaseStatus{Phase: new(string(readyDBPhase)), ObservedGeneration: new(int64(2)),
		Databases: []platformv1alpha1.DatabaseInfo{{Name: "orders", Ready: true, DatabaseRef: blueRef, DatabaseUID: "blue-db-uid"}}}
	provider := &stubDatabaseProvisioner{
		inspect:     dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "orders", UID: "blue-db-uid", Found: true}}},
		applyResult: dbtypes.ApplyResult{Expected: []dbtypes.ExpectedDatabase{{Name: "orders", UID: "blue-db-uid", Generation: 1}}},
		observation: dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "orders", UID: "blue-db-uid", Found: true, Applied: true, ObservedGeneration: 1}}},
	}
	switched, inspected, granted := false, false, false
	publications, inspections := 0, 0
	rc, db := newDatabaseReadinessFlow(t, definitions, status, provider, func(published platformv1alpha1.PostgresDatabaseStatus) {
		if !switched {
			return
		}
		publications++
		require.Equal(t, int64(2), *published.ObservedGeneration)
		for _, row := range published.Databases {
			switch {
			case row.DatabaseRef != nil && row.DatabaseRef.Name == blueRef.Name:
				require.Equal(t, types.UID("blue-db-uid"), row.DatabaseUID)
				require.False(t, row.Ready, "the former provider cannot certify green readiness")
				require.NotNil(t, published.Phase)
				require.NotEqual(t, string(readyDBPhase), *published.Phase)
				ready := meta.FindStatusCondition(published.Conditions, string(readyCondition))
				require.NotNil(t, ready)
				require.Equal(t, metav1.ConditionFalse, ready.Status, "aggregate readiness must be withdrawn in the same publication")
				require.NotNil(t, published.LastTransitionTime, "a provider change starts one readiness cycle")
			case row.DatabaseRef != nil && row.DatabaseRef.Name == greenRef.Name:
				require.Equal(t, types.UID("green-db-uid"), row.DatabaseUID, "a provider reference cannot borrow the previous provider's UID")
				require.True(t, inspected)
				require.True(t, granted, "the new bootstrap receipt must follow successful green grants")
			default:
				t.Fatalf("lost the recorded database binding: %+v", row)
			}
		}
	})
	rc.DatabaseProvisioner = readinessInspectProvisioner{DatabaseProvisioner: provider, inspect: func(target dbtypes.ProvisionerTarget, identities []dbtypes.DatabaseIdentity) {
		if switched {
			inspections++
			inspected = true
			require.Equal(t, "green-cnpg", target.ProviderClusterName)
			require.Equal(t, []dbtypes.DatabaseIdentity{{Name: "orders", ResourceName: greenRef.Name}}, identities)
		}
	}}
	var grantErr error
	newRepo := func(_ context.Context, _, _, _ string) (ports.DBRepo, error) {
		return readinessGrantRepo{stubDBRepo: &stubDBRepo{execErr: grantErr}, granted: func() { granted = true }}, nil
	}
	run := func() error {
		t.Helper()
		inspected = false
		require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		_, err := PostgresDatabaseService(t.Context(), rc, db, newRepo)
		return err
	}
	for range 3 {
		require.NoError(t, run())
	}
	require.True(t, databaseReadyForGeneration(db))
	metrics := &captureMetricsRecorder{}
	rc.Metrics = metrics
	parent := new(platformv1alpha1.PostgresCluster)
	require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: db.Spec.ClusterRef.Name}, parent))
	green := &cnpgv1.Cluster{}
	require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: "primary-cnpg"}, green))
	green.Name, green.UID, green.ResourceVersion = "green-cnpg", "green-cluster-uid", ""
	green.Status.WriteService, green.Status.ReadService = "green-rw", "green-ro"
	require.NoError(t, rc.Client.Create(t.Context(), green))
	parent.Status.ProvisionerRef.Name, parent.Status.ProvisionerRef.UID = green.Name, green.UID
	require.NoError(t, rc.Client.Status().Update(t.Context(), parent))
	provider.inspect.Databases[0].UID = "green-db-uid"
	provider.applyResult.Expected[0].UID = "green-db-uid"
	provider.observation.Databases[0].UID, provider.observation.Databases[0].Applied = "green-db-uid", false
	switched, granted = true, false
	for range 3 {
		require.NoError(t, run())
	}
	require.Positive(t, publications)
	require.Equal(t, 3, inspections)
	require.False(t, granted)
	cycleStart := db.Status.LastTransitionTime.DeepCopy()
	provider.inspectErr = errors.New("green inspection unavailable")
	require.ErrorContains(t, run(), "green inspection unavailable")
	require.Equal(t, cycleStart, db.Status.LastTransitionTime)
	provider.inspectErr = nil
	provider.observation.Databases[0].Applied = true
	grantErr = errors.New("green grants unavailable")
	require.ErrorContains(t, run(), "granting RW privileges on database orders failed")
	require.False(t, granted)
	require.Equal(t, cycleStart, db.Status.LastTransitionTime)
	grantErr = nil
	for range 3 {
		require.NoError(t, run())
	}
	require.True(t, granted)
	require.True(t, db.Status.Databases[0].Ready)
	require.Equal(t, greenRef, db.Status.Databases[0].DatabaseRef)
	require.Equal(t, types.UID("green-db-uid"), db.Status.Databases[0].DatabaseUID)
	require.EqualValues(t, 2, db.Generation, "only parent authority changed")
	require.True(t, databaseReadyForGeneration(db))
	require.Len(t, metrics.provisioningDurations, 1, "record the provider readiness cycle only after successful persistence")
	publications = 0
	for range 3 {
		require.NoError(t, run())
	}
	require.Zero(t, publications, "a settled green binding must stop status churn")
	require.Len(t, metrics.provisioningDurations, 1)
}

func TestRemovedDatabaseReadinessConvergesAcrossEveryPublication(t *testing.T) {
	for _, staleReady := range []bool{false, true} {
		t.Run(map[bool]string{false: "cleanup row", true: "stale ready cleanup row"}[staleReady], func(t *testing.T) {
			roles := []platformv1alpha1.DatabaseRoleInfo{{Name: "retired_rw", SecretRef: &corev1.LocalObjectReference{Name: "retired-secret"}, Exists: false}}
			status := platformv1alpha1.PostgresDatabaseStatus{Phase: new(string(provisioningDBPhase)), ObservedGeneration: new(int64(2)),
				Databases: []platformv1alpha1.DatabaseInfo{
					{Name: "orders", DatabaseRef: &corev1.LocalObjectReference{Name: "primary-primary-cnpg-orders"}, DatabaseUID: "orders-uid"},
					{Name: "retired", Ready: staleReady, Roles: roles},
				}}
			provider := &stubDatabaseProvisioner{
				inspect:     dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "orders", UID: "orders-uid", Found: true}}},
				applyResult: dbtypes.ApplyResult{Expected: []dbtypes.ExpectedDatabase{{Name: "orders", UID: "orders-uid", Generation: 1}}},
				observation: dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "orders", UID: "orders-uid", Found: true, ObservedGeneration: 1}}},
			}
			publications := 0
			normalized := !staleReady
			rc, db := newDatabaseReadinessFlow(t, []platformv1alpha1.DatabaseDefinition{{Name: "orders"}}, status, provider, func(published platformv1alpha1.PostgresDatabaseStatus) {
				publications++
				require.Len(t, published.Databases, 2)
				row := published.Databases[1]
				require.Equal(t, "retired", row.Name)
				require.Equal(t, roles, row.Roles, "role-removal intent must survive every publication")
				if !row.Ready {
					normalized = true
				}
				if normalized {
					require.False(t, row.Ready, "an absent failure-map entry cannot promote a removed database")
				}
			})
			run := func() {
				t.Helper()
				require.NoError(t, rc.Client.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
					t.Fatal("an unchanged provider UID must retain completed bootstrap")
					return nil, nil
				})
				require.NoError(t, err)
				require.False(t, db.Status.Databases[1].Ready)
			}
			for range 3 {
				run()
			}
			require.True(t, normalized)
			require.Positive(t, publications)
			provider.observation.Databases[0].Applied = true
			for range 3 {
				run()
			}
			require.True(t, db.Status.Databases[0].Ready)
			publications = 0
			for range 3 {
				run()
			}
			require.Zero(t, publications, "cleanup rows must not toggle readiness on unchanged passes")
		})
	}
}

func TestCredentialPublicationPreservesOnlyMatchingProviderProof(t *testing.T) {
	for _, name := range []string{"same ready", "same unready", "changed provider", "nil reference", "empty reference", "new generation"} {
		t.Run(name, func(t *testing.T) {
			row := platformv1alpha1.DatabaseInfo{Name: "orders", Ready: name != "same unready", Message: "recorded proof", DatabaseRef: &corev1.LocalObjectReference{Name: "primary-primary-cnpg-orders"}, DatabaseUID: "recorded-uid"}
			environment := "primary-cnpg"
			generation := int64(2)
			switch name {
			case "changed provider":
				environment = "green-cnpg"
			case "nil reference":
				row.DatabaseRef, row.DatabaseUID = nil, ""
			case "empty reference":
				row.DatabaseRef, row.DatabaseUID = &corev1.LocalObjectReference{}, ""
			case "new generation":
				generation = 1
			}
			status := platformv1alpha1.PostgresDatabaseStatus{Phase: new(string(provisioningDBPhase)), ObservedGeneration: &generation, Databases: []platformv1alpha1.DatabaseInfo{row},
				Conditions: []metav1.Condition{{Type: string(readyCondition), Status: metav1.ConditionFalse, Reason: string(provisioningDBPhase), ObservedGeneration: generation}},
			}
			rc, db := newDatabaseReadinessFlow(t, []platformv1alpha1.DatabaseDefinition{{Name: "orders"}}, status, &stubDatabaseProvisioner{}, func(platformv1alpha1.PostgresDatabaseStatus) {})
			require.NoError(t, persistDatabaseInfos(t.Context(), rc.Client, nil, db, rolesExist, environment))
			require.Equal(t, row.DatabaseRef, db.Status.Databases[0].DatabaseRef, "credentials cannot create or retarget a bootstrap receipt")
			require.Equal(t, row.DatabaseUID, db.Status.Databases[0].DatabaseUID)
			require.Equal(t, name == "same ready", db.Status.Databases[0].Ready)
			require.Equal(t, row.Message, db.Status.Databases[0].Message)
		})
	}
}
