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

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type cnpgDependencyFunc func(context.Context) error

func (f cnpgDependencyFunc) Check(ctx context.Context) error { return f(ctx) }

func TestCNPGOutagePreservesServingEvidence(t *testing.T) {
	for _, kind := range []string{"cluster", "database"} {
		for _, observed := range []int64{6, 7} {
			t.Run(fmt.Sprintf("%s/observed=%d", kind, observed), func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformApi.AddToScheme(scheme))
				started := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
				conditions := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "VerifiedServing", ObservedGeneration: observed}}
				var object client.Object = &platformApi.PostgresCluster{
					Name: "serving", Namespace: "test", Generation: 7,
					Status: platformApi.PostgresClusterStatus{Phase: new("Ready"), ObservedGeneration: new(observed), LastTransitionTime: &started, Conditions: conditions},
				}
				if kind == "database" {
					object = &platformApi.PostgresDatabase{
						Name: "serving", Namespace: "test", Generation: 7,
						Status: platformApi.PostgresDatabaseStatus{Phase: new("Ready"), ObservedGeneration: new(observed), LastTransitionTime: &started, Conditions: conditions},
					}
				}
				before := object.DeepCopyObject()
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(object).WithObjects(object).Build()
				result, blocked, err := checkCNPGDependency(t.Context(), c, cnpgDependencyFunc(func(context.Context) error { return fmt.Errorf("controller unavailable") }), client.ObjectKeyFromObject(object), object)
				require.NoError(t, err)
				require.True(t, blocked)
				require.Equal(t, cnpgDependencyRetry, result.RequeueAfter)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), object))
				switch stored := object.(type) {
				case *platformApi.PostgresCluster:
					require.Equal(t, "Ready", *stored.Status.Phase, "controller availability must not withdraw verified serving state")
					condition := meta.FindStatusCondition(stored.Status.Conditions, "CNPGAvailable")
					require.NotNil(t, condition)
					require.Equal(t, metav1.ConditionFalse, condition.Status)
					meta.RemoveStatusCondition(&stored.Status.Conditions, "CNPGAvailable")
					require.Equal(t, before.(*platformApi.PostgresCluster).Status, stored.Status)
				case *platformApi.PostgresDatabase:
					require.Equal(t, "Ready", *stored.Status.Phase, "controller availability must not withdraw verified serving state")
					condition := meta.FindStatusCondition(stored.Status.Conditions, "CNPGAvailable")
					require.NotNil(t, condition)
					require.Equal(t, metav1.ConditionFalse, condition.Status)
					meta.RemoveStatusCondition(&stored.Status.Conditions, "CNPGAvailable")
					require.Equal(t, before.(*platformApi.PostgresDatabase).Status, stored.Status)
				}
			})
		}
	}
}

func TestHealthyCNPGDoesNotScheduleConvergedResource(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	database := &platformApi.PostgresDatabase{
		Name: "failed", Namespace: "test", Generation: 7, Finalizers: []string{postgresDatabaseFinalizer},
		Spec: platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}},
		Status: platformApi.PostgresDatabaseStatus{
			Phase: new("Failed"), ObservedGeneration: new(int64(7)), ReconcileFailureType: "Privileges",
			Conditions: []metav1.Condition{{Type: "PrivilegesReady", Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailure", ObservedGeneration: 7}},
		},
	}
	parent := &platformApi.PostgresCluster{Name: "primary", Namespace: database.Namespace, Status: platformApi.PostgresClusterStatus{Phase: new("Ready")}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(database).WithObjects(database, parent, &cnpgv1.Cluster{Name: "primary", Namespace: database.Namespace}).Build()
	r := &PostgresDatabaseReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20), CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return nil })}
	for range 2 {
		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(database)})
		require.NoError(t, err)
		require.Zero(t, result, "healthy CNPG must not schedule a full reconcile for an unchanged terminal generation")
	}
}

func TestCNPGBlockerPreservesResources(t *testing.T) {
	for _, kind := range []string{"cluster", "database"} {
		for _, deleting := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deleting=%t", kind, deleting), func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformApi.AddToScheme(scheme))
				require.NoError(t, corev1.AddToScheme(scheme))
				metadata := metav1.ObjectMeta{Name: "postgres", Namespace: "test", Finalizers: []string{"preserve-cleanup"}}
				if deleting {
					metadata.DeletionTimestamp = new(metav1.Now())
				}
				var object client.Object = &platformApi.PostgresCluster{ObjectMeta: metadata}
				if kind == "database" {
					object = &platformApi.PostgresDatabase{ObjectMeta: metadata}
				}
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "serving-secret", Namespace: "test"}, Data: map[string][]byte{"password": []byte("unchanged")}}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresCluster{}, &platformApi.PostgresDatabase{}).WithObjects(object, secret).Build()
				key := client.ObjectKeyFromObject(object)
				dependency := cnpgDependencyFunc(func(context.Context) error { return fmt.Errorf("CNPG unavailable: install or restore the controller") })
				var reconcile func(context.Context, ctrl.Request) (ctrl.Result, error)
				if kind == "cluster" {
					reconcile = (&PostgresClusterReconciler{Client: c, CNPGAvailability: dependency}).Reconcile
				} else {
					reconcile = (&PostgresDatabaseReconciler{Client: c, CNPGAvailability: dependency}).Reconcile
				}
				result, err := reconcile(t.Context(), ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				require.Equal(t, cnpgDependencyRetry, result.RequeueAfter)
				require.NoError(t, c.Get(t.Context(), key, object))
				before := object.DeepCopyObject()
				require.Equal(t, metadata.Finalizers, object.GetFinalizers())
				var conditions []metav1.Condition
				switch cr := object.(type) {
				case *platformApi.PostgresCluster:
					conditions = cr.Status.Conditions
				case *platformApi.PostgresDatabase:
					conditions = cr.Status.Conditions
				}
				ready := meta.FindStatusCondition(conditions, "CNPGAvailable")
				require.NotNil(t, ready)
				require.Equal(t, "CNPGUnavailable", ready.Reason)
				_, err = reconcile(t.Context(), ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key, object))
				require.Equal(t, before, object, "repeated dependency failures must not rewrite status")
				stored := &corev1.Secret{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(secret), stored))
				require.Equal(t, secret.Data, stored.Data)
				_, blocked, err := checkCNPGDependency(t.Context(), c, cnpgDependencyFunc(func(context.Context) error { return nil }), key, object)
				require.NoError(t, err)
				require.False(t, blocked, "a restored controller allows ordinary reconciliation to resume")
				require.NoError(t, c.Get(t.Context(), key, object))
				switch cr := object.(type) {
				case *platformApi.PostgresCluster:
					conditions = cr.Status.Conditions
				case *platformApi.PostgresDatabase:
					conditions = cr.Status.Conditions
				}
				for _, conditionType := range []string{"CNPGAvailable"} {
					condition := meta.FindStatusCondition(conditions, conditionType)
					require.NotNil(t, condition)
					require.Equal(t, metav1.ConditionTrue, condition.Status)
					require.Equal(t, "CNPGAvailable", condition.Reason)
				}
				before = object.DeepCopyObject()
				_, blocked, err = checkCNPGDependency(t.Context(), c, cnpgDependencyFunc(func(context.Context) error { return nil }), key, object)
				require.NoError(t, err)
				require.False(t, blocked)
				require.NoError(t, c.Get(t.Context(), key, object))
				require.Equal(t, before, object, "repeated healthy checks must not rewrite status")
			})
		}
	}
}

func TestCNPGAvailabilityDoesNotChangeDomainConditions(t *testing.T) {
	for _, kind := range []string{"cluster", "database"} {
		for _, outageConditionType := range []string{"Ready", "ClusterReady"} {
			t.Run(kind+"/"+outageConditionType, func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformApi.AddToScheme(scheme))
				conditions := []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionFalse, Reason: "DomainFailure", Message: "preserved domain failure", ObservedGeneration: 7},
					{Type: "ClusterReady", Status: metav1.ConditionFalse, Reason: "ClusterProvisioning", Message: "preserved cluster state", ObservedGeneration: 7},
					{Type: "BackupReady", Status: metav1.ConditionFalse, Reason: "CNPGUnavailable", Message: "another condition owner", ObservedGeneration: 7},
				}
				outage := meta.FindStatusCondition(conditions, outageConditionType)
				outage.Reason, outage.Message = "CNPGUnavailable", "old outage"
				var object client.Object = &platformApi.PostgresCluster{
					Name: "primary", Namespace: "test", Generation: 7,
					Status: platformApi.PostgresClusterStatus{Phase: new("Failed"), Conditions: conditions},
				}
				if kind == "database" {
					object = &platformApi.PostgresDatabase{
						Name: "primary", Namespace: "test", Generation: 7,
						Status: platformApi.PostgresDatabaseStatus{Phase: new("Failed"), Conditions: conditions},
					}
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(object).WithObjects(object).Build()
				_, blocked, err := checkCNPGDependency(t.Context(), c, cnpgDependencyFunc(func(context.Context) error { return nil }), client.ObjectKeyFromObject(object), object)
				require.NoError(t, err)
				require.False(t, blocked)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), object))
				var storedConditions []metav1.Condition
				switch cr := object.(type) {
				case *platformApi.PostgresCluster:
					storedConditions = cr.Status.Conditions
					require.Equal(t, "Failed", *cr.Status.Phase)
				case *platformApi.PostgresDatabase:
					storedConditions = cr.Status.Conditions
					require.Equal(t, "Failed", *cr.Status.Phase)
				}
				for _, condition := range conditions {
					stored := meta.FindStatusCondition(storedConditions, condition.Type)
					require.NotNil(t, stored)
					require.Equal(t, condition, *stored)
				}
			})
		}
	}
}

func TestCNPGRecoveryRetiresOutageConditionsBeforeEndpointFences(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		for _, stage := range []string{"preparation", "commit receipt", "publication", "target available"} {
			t.Run(fmt.Sprintf("terminal=%t/%s", terminal, stage), func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformApi.AddToScheme(scheme))
				require.NoError(t, cnpgv1.AddToScheme(scheme))
				require.NoError(t, corev1.AddToScheme(scheme))
				database := &platformApi.PostgresDatabase{
					Name: "orders", Namespace: "test", UID: "database-uid", Generation: 7,
					Finalizers: []string{postgresDatabaseFinalizer},
					Spec:       platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Databases: []platformApi.DatabaseDefinition{{Name: "payments"}}},
					Status: platformApi.PostgresDatabaseStatus{
						Phase: new("Ready"), ObservedGeneration: new(int64(7)),
						Conditions: []metav1.Condition{
							{Type: "Ready", Status: metav1.ConditionTrue, Reason: "AllChecksPassed", ObservedGeneration: 7},
							{Type: "ClusterReady", Status: metav1.ConditionTrue, Reason: "ClusterAvailable", ObservedGeneration: 7},
						},
					},
				}
				privilegesFailure := metav1.Condition{Type: "PrivilegesReady", Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailure", Message: "original terminal failure", ObservedGeneration: 7}
				if terminal {
					database.Status.Phase = new("Failed")
					database.Status.ReconcileFailureType = "Privileges"
					database.Status.Conditions = append(database.Status.Conditions, privilegesFailure)
					ready := meta.FindStatusCondition(database.Status.Conditions, "Ready")
					ready.Status, ready.Reason, ready.Message = privilegesFailure.Status, privilegesFailure.Reason, privilegesFailure.Message
				}
				bg := &platformApi.PostgresBlueGreenUpgradeStatus{
					AttemptID: "attempt", EndpointIntentRevision: 1,
					Blue:  &platformApi.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue", UID: "blue-uid"}},
					Green: &platformApi.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "green", UID: "green-uid"}},
				}
				wantError := ""
				switch stage {
				case "preparation", "publication":
					bg.EndpointPreparation = &platformApi.BlueGreenEndpointPreparationStatus{
						Generation: 1, EndpointFingerprint: new("fingerprint"),
						Acknowledgements: []platformApi.BlueGreenEndpointPreparationAcknowledgementStatus{{PostgresDatabaseName: database.Name, PostgresDatabaseUID: string(database.UID), PostgresDatabaseGeneration: 7, DatabaseName: "payments"}},
					}
					wantError = "green CNPG Cluster is not the expected healthy candidate"
					if stage == "publication" {
						bg.CommitReceipt = &platformApi.BlueGreenCommitReceiptStatus{Sequence: 1}
						bg.EndpointPublication = &platformApi.BlueGreenEndpointPublicationStatus{
							Generation: 1, EndpointFingerprint: new("fingerprint"),
							Acknowledgements: []platformApi.BlueGreenEndpointPublicationAcknowledgementStatus{{PostgresDatabaseName: database.Name, PostgresDatabaseUID: string(database.UID), PostgresDatabaseGeneration: 7, DatabaseName: "payments"}},
						}
						wantError = "canonical endpoint commit status is incomplete"
					}
				case "commit receipt":
					bg.CommitReceipt = &platformApi.BlueGreenCommitReceiptStatus{Sequence: 1}
				case "target available":
					bg.Switchover = &platformApi.BlueGreenSwitchoverStatus{TargetAvailableAt: new(metav1.Now())}
				}
				parent := &platformApi.PostgresCluster{
					Name: "primary", Namespace: database.Namespace,
					Status: platformApi.PostgresClusterStatus{Phase: new("Configuring"), PostgresMajorUpgradeStatus: []platformApi.PostgresMajorUpgradeStatus{{BlueGreen: bg}}},
				}
				green := &cnpgv1.Cluster{Name: "green", Namespace: database.Namespace, UID: "green-uid"}
				secret := &corev1.Secret{Name: "serving-secret", Namespace: database.Namespace, Data: map[string][]byte{"password": []byte("unchanged")}}
				configMap := &corev1.ConfigMap{Name: "orders-payments-config", Namespace: database.Namespace, Data: map[string]string{"host": "blue"}}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(database, parent).WithObjects(database, parent, green, secret, configMap).Build()
				for _, object := range []client.Object{secret, configMap, parent, green} {
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), object))
				}
				run := func(available bool) *platformApi.PostgresDatabase {
					t.Helper()
					reconciler := &PostgresDatabaseReconciler{
						Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10),
						CNPGAvailability: cnpgDependencyFunc(func(context.Context) error {
							if !available {
								return fmt.Errorf("CNPG unavailable")
							}
							return nil
						}),
					}
					result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(database)})
					if available && wantError != "" {
						require.ErrorContains(t, err, wantError, "endpoint validation must remain fenced")
					} else {
						require.NoError(t, err)
						require.Positive(t, result.RequeueAfter, "endpoint fences must keep waiting")
					}
					stored := new(platformApi.PostgresDatabase)
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(database), stored))
					require.Equal(t, database.Finalizers, stored.Finalizers)
					require.Equal(t, database.Status.ObservedGeneration, stored.Status.ObservedGeneration)
					require.Equal(t, database.Status.ReconcileFailureType, stored.Status.ReconcileFailureType)
					if terminal {
						require.Equal(t, "Failed", *stored.Status.Phase)
						require.Equal(t, privilegesFailure, *meta.FindStatusCondition(stored.Status.Conditions, "PrivilegesReady"))
					}
					return stored
				}
				outage := run(false)
				require.Equal(t, "CNPGUnavailable", meta.FindStatusCondition(outage.Status.Conditions, "CNPGAvailable").Reason)
				restored := run(true)
				for _, conditionType := range []string{"CNPGAvailable"} {
					condition := meta.FindStatusCondition(restored.Status.Conditions, conditionType)
					require.NotNil(t, condition)
					require.Equal(t, metav1.ConditionTrue, condition.Status)
					require.Equal(t, "CNPGAvailable", condition.Reason)
				}
				for range 2 {
					require.Equal(t, restored, run(true), "healthy probes during endpoint fencing must not rewrite status")
				}
				for _, object := range []client.Object{secret, configMap, parent, green} {
					stored := object.DeepCopyObject().(client.Object)
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), stored))
					require.Equal(t, object, stored, "dependency recovery must preserve serving resources and endpoint intent")
				}
			})
		}
	}
}

func TestCNPGBlockerDoesNotPollDeletedRequests(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	dependency := cnpgDependencyFunc(func(context.Context) error { t.Fatal("must not check deleted requests"); return nil })
	result, err := (&PostgresClusterReconciler{Client: c, CNPGAvailability: dependency}).Reconcile(t.Context(), ctrl.Request{})
	require.NoError(t, err)
	require.Zero(t, result)
}

func TestCNPGBlockerPreservesCurrentTerminalFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	privilegesFailure := metav1.Condition{
		Type: "PrivilegesReady", Status: metav1.ConditionFalse,
		Reason: "PrivilegesTerminalFailure", Message: "existing terminal failure", ObservedGeneration: 7,
	}
	database := &platformApi.PostgresDatabase{
		ObjectMeta: metav1.ObjectMeta{Name: "failed", Namespace: "test", Generation: 7},
		Status: platformApi.PostgresDatabaseStatus{
			Phase: new("Failed"), ObservedGeneration: new(int64(7)),
			ReconcileFailureType: "Privileges", Conditions: []metav1.Condition{privilegesFailure},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(database).WithObjects(database).Build()
	dependency := cnpgDependencyFunc(func(context.Context) error { return fmt.Errorf("CNPG unavailable") })
	result, err := (&PostgresDatabaseReconciler{Client: c, CNPGAvailability: dependency}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(database)})
	require.NoError(t, err)
	require.Equal(t, cnpgDependencyRetry, result.RequeueAfter)
	stored := new(platformApi.PostgresDatabase)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(database), stored))
	require.NotNil(t, stored.Status.Phase)
	require.Equal(t, *database.Status.Phase, *stored.Status.Phase, "terminal failure detection requires Failed to survive a backend outage")
	require.Equal(t, database.Status.ObservedGeneration, stored.Status.ObservedGeneration)
	require.Equal(t, database.Status.ReconcileFailureType, stored.Status.ReconcileFailureType)
	require.Equal(t, privilegesFailure, *meta.FindStatusCondition(stored.Status.Conditions, "PrivilegesReady"))
	require.Equal(t, "CNPGUnavailable", meta.FindStatusCondition(stored.Status.Conditions, "CNPGAvailable").Reason)
}

func TestCNPGRecoveryRestoresCurrentTerminalFailure(t *testing.T) {
	for _, parentPhaseOnRecovery := range []string{"Ready", "Pending", "Missing"} {
		t.Run(parentPhaseOnRecovery, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, platformApi.AddToScheme(scheme))
			require.NoError(t, cnpgv1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			privilegesFailure := metav1.Condition{
				Type: "PrivilegesReady", Status: metav1.ConditionFalse,
				Reason: "PrivilegesTerminalFailure", Message: "existing terminal failure", ObservedGeneration: 7,
				LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second)),
			}
			database := &platformApi.PostgresDatabase{
				Name: "failed", Namespace: "test", Generation: 7,
				Finalizers: []string{postgresDatabaseFinalizer},
				Spec: platformApi.PostgresDatabaseSpec{
					ClusterRef: corev1.LocalObjectReference{Name: "primary"},
					Databases:  []platformApi.DatabaseDefinition{{Name: "payments"}},
				},
				Status: platformApi.PostgresDatabaseStatus{
					Phase: new("Failed"), ObservedGeneration: new(int64(7)), ReconcileFailureType: "Privileges",
					Conditions: []metav1.Condition{privilegesFailure},
				},
			}
			ready := privilegesFailure
			ready.Type = "Ready"
			database.Status.Conditions = append(database.Status.Conditions, ready, metav1.Condition{
				Type: "ClusterReady", Status: metav1.ConditionTrue, Reason: "ClusterAvailable",
				Message: "Cluster is operational", ObservedGeneration: 7, LastTransitionTime: metav1.Now(),
			})
			parent := &platformApi.PostgresCluster{
				Name: "primary", Namespace: database.Namespace,
				Status: platformApi.PostgresClusterStatus{Phase: new("Ready")},
			}
			secret := &corev1.Secret{Name: "serving-secret", Namespace: database.Namespace, Data: map[string][]byte{"password": []byte("unchanged")}}
			configMap := &corev1.ConfigMap{Name: "serving-config", Namespace: database.Namespace, Data: map[string]string{"host": "unchanged"}}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(database, parent).WithObjects(database, parent, secret, configMap, &cnpgv1.Cluster{Name: "primary", Namespace: database.Namespace}).Build()
			key := client.ObjectKeyFromObject(database)
			run := func(available bool) *platformApi.PostgresDatabase {
				t.Helper()
				// Every pass uses a new reconciler, including the first pass after
				// recovery, so restoration must work from persisted state alone.
				reconciler := &PostgresDatabaseReconciler{
					Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20),
					CNPGAvailability: cnpgDependencyFunc(func(context.Context) error {
						if !available {
							return fmt.Errorf("CNPG unavailable")
						}
						return nil
					}),
				}
				result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				if !available {
					require.Equal(t, cnpgDependencyRetry, result.RequeueAfter)
				}
				stored := new(platformApi.PostgresDatabase)
				require.NoError(t, c.Get(t.Context(), key, stored))
				require.NotNil(t, stored.Status.Phase)
				require.Equal(t, *database.Status.Phase, *stored.Status.Phase)
				require.Equal(t, database.Status.ObservedGeneration, stored.Status.ObservedGeneration)
				require.Equal(t, database.Status.ReconcileFailureType, stored.Status.ReconcileFailureType)
				require.Equal(t, privilegesFailure, *meta.FindStatusCondition(stored.Status.Conditions, "PrivilegesReady"))
				require.Equal(t, database.Finalizers, stored.Finalizers)
				return stored
			}
			for range 2 {
				outage := run(false)
				for _, conditionType := range []string{"CNPGAvailable"} {
					condition := meta.FindStatusCondition(outage.Status.Conditions, conditionType)
					require.NotNil(t, condition)
					require.Equal(t, metav1.ConditionFalse, condition.Status)
					require.Equal(t, "CNPGUnavailable", condition.Reason)
				}
				require.Equal(t, outage, run(false), "repeated outages must not rewrite status")
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
				if parentPhaseOnRecovery == "Missing" {
					require.NoError(t, c.Delete(t.Context(), parent))
				} else {
					parent.Status.Phase = new(parentPhaseOnRecovery)
					require.NoError(t, c.Status().Update(t.Context(), parent))
				}
				restored := run(true)
				clusterReady := meta.FindStatusCondition(restored.Status.Conditions, "ClusterReady")
				require.NotNil(t, clusterReady)
				if parentPhaseOnRecovery != "Ready" {
					wantReason := "ClusterProvisioning"
					if parentPhaseOnRecovery == "Missing" {
						wantReason = "ClusterNotFound"
					}
					require.Equal(t, metav1.ConditionFalse, clusterReady.Status)
					require.Equal(t, wantReason, clusterReady.Reason)
					require.Equal(t, wantReason, meta.FindStatusCondition(restored.Status.Conditions, "Ready").Reason)
					require.Equal(t, restored, run(true), "waiting for the parent must not rewrite status")
					if parentPhaseOnRecovery == "Missing" {
						parent = &platformApi.PostgresCluster{
							Name: "primary", Namespace: database.Namespace,
							Status: platformApi.PostgresClusterStatus{Phase: new("Ready")},
						}
						require.NoError(t, c.Create(t.Context(), parent))
					} else {
						parent.Status.Phase = new("Ready")
						require.NoError(t, c.Status().Update(t.Context(), parent))
					}
					restored = run(true)
					clusterReady = meta.FindStatusCondition(restored.Status.Conditions, "ClusterReady")
				}
				require.Equal(t, metav1.ConditionTrue, clusterReady.Status)
				require.Equal(t, "ClusterAvailable", clusterReady.Reason)
				require.Equal(t, int64(7), clusterReady.ObservedGeneration)
				restoredReady := meta.FindStatusCondition(restored.Status.Conditions, "Ready")
				require.NotNil(t, restoredReady)
				require.Equal(t, metav1.ConditionFalse, restoredReady.Status)
				require.Equal(t, privilegesFailure.Reason, restoredReady.Reason)
				require.Equal(t, privilegesFailure.Message, restoredReady.Message)
				require.Equal(t, int64(7), restoredReady.ObservedGeneration)
				require.Equal(t, restored, run(true), "recovered terminal failures must not rewrite status or resume provisioning")
			}
			storedSecret := new(corev1.Secret)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(secret), storedSecret))
			require.Equal(t, secret.Data, storedSecret.Data)
			storedConfigMap := new(corev1.ConfigMap)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(configMap), storedConfigMap))
			require.Equal(t, configMap.Data, storedConfigMap.Data)
		})
	}
}

func TestCNPGBlockerReadinessCycle(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	active := metav1.NewTime(created.Add(30 * time.Minute))
	for _, kind := range []string{"cluster", "database"} {
		for _, test := range []struct {
			name              string
			phase             *string
			started           *metav1.Time
			deleting          bool
			initial           bool
			generationChanged bool
			noCycle           bool
		}{
			{name: "initial", initial: true},
			{name: "ready", phase: new("Ready"), noCycle: true},
			{name: "active", phase: new("Pending"), started: &active},
			{name: "new generation", phase: new("Pending"), generationChanged: true, noCycle: true},
			{name: "unchanged pending", phase: new("Pending"), noCycle: true},
			{name: "failed", phase: new("Failed"), noCycle: true},
			{name: "deleting", phase: new("Deleting"), deleting: true, noCycle: true},
		} {
			t.Run(kind+"/"+test.name, func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformApi.AddToScheme(scheme))
				metadata := metav1.ObjectMeta{Name: "cycle", Namespace: "test", CreationTimestamp: created, Generation: 7, Finalizers: []string{"preserve-cleanup"}}
				if test.deleting {
					metadata.DeletionTimestamp = new(metav1.Now())
				}
				var observed *int64
				if !test.initial {
					observed = new(int64(7))
				}
				if test.generationChanged {
					observed = new(int64(6))
				}
				var object client.Object
				if kind == "cluster" {
					object = &platformApi.PostgresCluster{ObjectMeta: metadata, Status: platformApi.PostgresClusterStatus{Phase: test.phase, ObservedGeneration: observed, LastTransitionTime: test.started}}
				} else {
					object = &platformApi.PostgresDatabase{ObjectMeta: metadata, Status: platformApi.PostgresDatabaseStatus{Phase: test.phase, ObservedGeneration: observed, LastTransitionTime: test.started}}
				}
				cycle := func() *metav1.Time {
					if cluster, ok := object.(*platformApi.PostgresCluster); ok {
						return cluster.Status.LastTransitionTime
					}
					return object.(*platformApi.PostgresDatabase).Status.LastTransitionTime
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(object).WithObjects(object).Build()
				key := client.ObjectKeyFromObject(object)
				dependency := cnpgDependencyFunc(func(context.Context) error { return fmt.Errorf("CNPG unavailable") })
				_, blocked, err := checkCNPGDependency(t.Context(), c, dependency, key, object)
				require.NoError(t, err)
				require.True(t, blocked)
				require.NoError(t, c.Get(t.Context(), key, object))
				if test.noCycle {
					require.Nil(t, cycle())
					return
				}
				require.NotNil(t, cycle(), "a dependency outage must keep time-to-Ready measurable")
				if test.initial {
					require.True(t, created.Equal(cycle()), "initial provisioning starts at creation")
				} else if test.started != nil {
					require.True(t, test.started.Equal(cycle()), "an active cycle must not restart")
				} else {
					require.WithinDuration(t, time.Now(), cycle().Time, 5*time.Second)
				}
				first := cycle().DeepCopy()
				version := object.GetResourceVersion()
				_, _, err = checkCNPGDependency(t.Context(), c, dependency, key, object)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key, object))
				require.Equal(t, first, cycle())
				require.Equal(t, version, object.GetResourceVersion(), "repeated blockers must not rewrite the cycle")
			})
		}
	}
}
