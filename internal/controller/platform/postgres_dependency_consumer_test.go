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
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	dbcore "github.com/splunk/splunk-operator/pkg/postgresql/database/core"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	configworkflow "github.com/splunk/splunk-operator/pkg/splunk/workflow/config"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type enterpriseConsumerRepository struct{}

func (enterpriseConsumerRepository) AssignRequiredPermissionsToRole(context.Context, string, ports.DatabaseRoleNames) error {
	return nil
}

func TestEnterpriseMountsTrackConcreteDatabaseFailures(t *testing.T) {
	for _, failure := range []string{"logical database", "database conflict", "unvalidated replacement", "terminating sibling", "provider missing", "provider replaced", "parent missing", "role failure", "credential loss", "credential loss and adoption conflict", "adoption conflict", "controller outage", "legacy terminal outage", "scoped terminal outage", "scoped terminal logical loss", "scoped terminal role loss", "scoped terminal failed role loss", "scoped terminal read recovery", "scoped terminal credential loss", "scoped terminal metadata loss", "scoped terminal healthy", "new generation", "partial recovery"} {
		t.Run(failure, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, platformApi.AddToScheme(scheme))
			require.NoError(t, cnpgv1.AddToScheme(scheme))
			db := &platformApi.PostgresDatabase{
				Name: "db", Namespace: "ns", UID: "database-owner", Generation: 1, Finalizers: []string{postgresDatabaseFinalizer},
				Spec: platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Databases: []platformApi.DatabaseDefinition{{Name: "app"}, {Name: "archive"}}},
			}
			parent := &platformApi.PostgresCluster{Name: "primary", Namespace: "ns", Generation: 1, Status: platformApi.PostgresClusterStatus{
				Phase: new("Ready"), ObservedGeneration: new(int64(1)),
				ProvisionerRef:     &corev1.ObjectReference{APIVersion: cnpgv1.SchemeGroupVersion.String(), Kind: "Cluster", Name: "primary", Namespace: "ns", UID: "original-provider"},
				Resources:          &platformApi.PostgresClusterResources{SuperUserSecretRef: &corev1.SecretKeySelector{Name: "superuser", Key: "password"}},
				ManagedRolesStatus: &platformApi.ManagedRolesStatus{RoleOwners: map[string]platformApi.RoleOwnerReference{}},
			}}
			provider := &cnpgv1.Cluster{Name: "primary", Namespace: "ns", UID: "original-provider", Status: cnpgv1.ClusterStatus{WriteService: "primary-rw", ReadService: "primary-ro", ReadyInstances: 2}}
			objects := []client.Object{db, parent, provider, spltest.NewPostgresDatabaseBundleFixture(t).CA, &corev1.Secret{Name: "superuser", Namespace: "ns", Data: map[string][]byte{"password": []byte("test-only-password")}}}
			for _, definition := range db.Spec.Databases {
				roles := dbcore.EffectiveRoleNames(definition)
				parent.Status.ManagedRolesStatus.Reconciled = append(parent.Status.ManagedRolesStatus.Reconciled, roles.Admin, roles.RW)
				for _, role := range []string{roles.Admin, roles.RW} {
					parent.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: db.Name, UID: string(db.UID)}
				}
				objects = append(objects, &cnpgv1.Database{Name: "db-" + definition.Name, Namespace: "ns", UID: types.UID("provider-" + definition.Name), Generation: 1,
					Spec:   cnpgv1.DatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Name: definition.Name, Owner: roles.Admin},
					Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 1},
				})
			}
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(db, parent, &cnpgv1.Database{}).WithObjects(objects...).Build()
			rc := &dbcore.ReconcileContext{Client: base, APIReader: base, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(base), DatabaseProvisioner: dbcnpg.NewDatabaseProvisioner(base, scheme), DatabaseCloser: dbcnpg.NewDatabaseCloser(base, base)}
			bootstrap := func(context.Context, string, string, string) (ports.DBRepo, error) {
				return enterpriseConsumerRepository{}, nil
			}
			key := client.ObjectKeyFromObject(db)
			for range 8 {
				require.NoError(t, base.Get(t.Context(), key, db))
				_, err := dbcore.PostgresDatabaseService(t.Context(), rc, db, bootstrap)
				require.NoError(t, err)
				if meta.IsStatusConditionTrue(db.Status.Conditions, "Ready") {
					break
				}
			}
			require.True(t, meta.IsStatusConditionTrue(db.Status.Conditions, "Ready"), "start from a genuinely converged producer")
			resolve := func(c client.Reader, name string) error {
				_, err := configworkflow.ResolvePostgresDatabaseMounts(t.Context(), c, "ns", []enterpriseApi.PostgresDatabaseMountSpec{{Name: "mount", PostgresDatabaseRef: corev1.LocalObjectReference{Name: "db"}, Database: name, IncludeAdmin: failure != "credential loss" && failure != "credential loss and adoption conflict" && failure != "adoption conflict" && failure != "scoped terminal credential loss"}})
				return err
			}
			require.NoError(t, resolve(base, "app"))
			require.NoError(t, resolve(base, "archive"))
			previous := db.Status.DeepCopy()
			rejectRecreation := false
			rejectAdoption := false
			adoptionAttempts := 0
			providerReads := 0
			replaced := false
			replacementRechecked := false
			reconcilePass := 0
			readFailure := errors.New("provider read temporarily unavailable")
			rejectServingRead := failure == "scoped terminal read recovery"
			var lastReconcileErr error
			var lastResult ctrl.Result
			switch failure {
			case "credential loss", "credential loss and adoption conflict", "adoption conflict":
				if failure != "adoption conflict" {
					require.NoError(t, base.Delete(t.Context(), &corev1.Secret{Name: db.Status.Databases[0].AdminUserSecretRef.Name, Namespace: db.Namespace}))
				}
				if failure != "credential loss" {
					secret := new(corev1.Secret)
					require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[0].RWUserSecretRef.Name, Namespace: db.Namespace}, secret))
					secret.OwnerReferences, secret.Annotations = nil, nil
					require.NoError(t, base.Update(t.Context(), secret))
					rejectAdoption = true
				}
			case "logical database", "database conflict", "terminating sibling":
				require.NoError(t, base.Delete(t.Context(), &cnpgv1.Database{Name: "db-app", Namespace: "ns"}))
				rejectRecreation = true
				if failure == "terminating sibling" {
					sibling := new(cnpgv1.Database)
					require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "db-archive"}, sibling))
					sibling.Finalizers = []string{"test/hold"}
					require.NoError(t, base.Update(t.Context(), sibling))
					require.NoError(t, base.Delete(t.Context(), sibling))
				}
			case "provider missing", "provider replaced":
				require.NoError(t, base.Delete(t.Context(), provider))
				if failure == "provider replaced" {
					provider.ResourceVersion = ""
					provider.UID = "replacement-provider"
					require.NoError(t, base.Create(t.Context(), provider))
				}
			case "parent missing":
				require.NoError(t, base.Delete(t.Context(), parent))
			case "partial recovery":
				parent.Status.Phase = new("Pending")
				require.NoError(t, base.Status().Update(t.Context(), parent))
			case "new generation":
				db.Generation++
				db.Spec.Databases[0].ConnectionLimit = new(int32(10))
				require.NoError(t, base.Update(t.Context(), db))
			case "legacy terminal outage", "scoped terminal outage", "scoped terminal logical loss", "scoped terminal role loss", "scoped terminal failed role loss", "scoped terminal read recovery", "scoped terminal credential loss", "scoped terminal metadata loss", "scoped terminal healthy":
				db.Status.Phase, db.Status.ReconcileFailureType = new("Failed"), "Privileges"
				terminalReason := "PrivilegesTerminalFailure"
				if failure != "legacy terminal outage" {
					terminalReason = "PrivilegesTerminalFailureScoped"
					db.Status.Databases[0].Ready = false
					// The failed initial grant has no completed-bootstrap proof.
					db.Status.Databases[0].DatabaseRef, db.Status.Databases[0].DatabaseUID = nil, ""
					previous = db.Status.DeepCopy()
				}
				meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: "PrivilegesReady", Status: metav1.ConditionFalse, Reason: terminalReason, Message: "persisted privilege failure", ObservedGeneration: db.Generation})
				meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: terminalReason, Message: "persisted privilege failure", ObservedGeneration: db.Generation})
				meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: "CNPGAvailable", Status: metav1.ConditionFalse, Reason: "CNPGUnavailable", Message: "controller paused", ObservedGeneration: db.Generation})
				if failure != "legacy terminal outage" {
					meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: "CNPGAvailable", Status: metav1.ConditionTrue, Reason: "CNPGAvailable", ObservedGeneration: db.Generation})
				}
				require.NoError(t, base.Status().Update(t.Context(), db))
				switch failure {
				case "scoped terminal logical loss":
					require.NoError(t, base.Delete(t.Context(), &cnpgv1.Database{Name: "db-archive", Namespace: db.Namespace}))
				case "scoped terminal role loss":
					require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
					parent.Status.ManagedRolesStatus.Failed = map[string]string{"archive_rw": "role rejected"}
					require.NoError(t, base.Status().Update(t.Context(), parent))
				case "scoped terminal failed role loss":
					require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
					delete(parent.Status.ManagedRolesStatus.RoleOwners, "app_rw")
					require.NoError(t, base.Status().Update(t.Context(), parent))
				case "scoped terminal credential loss":
					require.NoError(t, base.Delete(t.Context(), &corev1.Secret{Name: db.Status.Databases[1].AdminUserSecretRef.Name, Namespace: db.Namespace}))
				case "scoped terminal metadata loss":
					require.NoError(t, base.Delete(t.Context(), &corev1.ConfigMap{Name: db.Status.Databases[1].ConfigMapRef.Name, Namespace: db.Namespace}))
				}
			case "role failure":
				parent.Status.ManagedRolesStatus.Failed = map[string]string{"app_rw": "role rejected"}
				require.NoError(t, base.Status().Update(t.Context(), parent))
			}
			expectedReady := map[string]bool{"app": failure == "controller outage", "archive": failure == "controller outage" || failure == "logical database" || failure == "database conflict" || failure == "scoped terminal outage" || failure == "scoped terminal healthy" || failure == "scoped terminal failed role loss" || failure == "unvalidated replacement"}
			if failure == "adoption conflict" {
				expectedReady["app"], expectedReady["archive"] = true, true
			}
			negativePublications := 0
			recovering := false
			inspect := func(c client.Client, object client.Object) {
				observed, ok := object.(*platformApi.PostgresDatabase)
				if !ok || observed.Name != db.Name {
					return
				}
				if failure != "controller outage" && !meta.IsStatusConditionFalse(observed.Status.Conditions, "Ready") {
					return
				}
				negativePublications++
				for _, info := range observed.Status.Databases {
					wantReady := expectedReady[info.Name]
					if failure == "partial recovery" && recovering && info.Name == "archive" {
						// It may remain pending until this pass verifies it; the
						// final assertion requires its independent recovery.
						wantReady = info.Ready
					}
					require.Equal(t, wantReady, info.Ready, "logical readiness must be accurate in every negative publication")
					for _, before := range previous.Databases {
						if before.Name == info.Name {
							require.Equal(t, before.DatabaseRef, info.DatabaseRef)
							if failure == "provider missing" || failure == "provider replaced" {
								require.Empty(t, info.DatabaseUID, "confirmed physical loss revokes privilege proof in the same publication")
							} else {
								require.Equal(t, before.DatabaseUID, info.DatabaseUID)
							}
							require.Equal(t, before.RWUserSecretRef, info.RWUserSecretRef)
							require.Equal(t, before.AdminUserSecretRef, info.AdminUserSecretRef)
							require.Equal(t, before.ConfigMapRef, info.ConfigMapRef)
						}
					}
					err := resolve(c, info.Name)
					if wantReady {
						require.NoError(t, err, "known serving sibling remains mountable")
					} else {
						require.ErrorIs(t, err, configworkflow.ErrPostgresDatabasePending, "an unavailable database must not produce a fresh mount")
					}
				}
			}
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if _, ok := object.(*cnpgv1.Database); ok && rejectServingRead && key.Name == "db-archive" {
						return readFailure
					}
					if _, ok := object.(*cnpgv1.Database); ok && failure == "unvalidated replacement" && key.Name == "db-app" {
						if replaced && reconcilePass > 0 {
							replacementRechecked = true
						}
						providerReads++
						if providerReads == 3 {
							current := new(cnpgv1.Database)
							require.NoError(t, c.Get(ctx, key, current))
							require.NoError(t, c.Delete(ctx, current))
							current.ResourceVersion, current.UID = "", "unvalidated-instance"
							current.OwnerReferences = []metav1.OwnerReference{{APIVersion: platformApi.GroupVersion.String(), Kind: "PostgresDatabase", Name: "another-owner", UID: "another-owner-uid", Controller: new(true)}}
							require.NoError(t, c.Create(ctx, current))
							replaced = true
						}
					}
					return c.Get(ctx, key, object, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
					if secret, ok := object.(*corev1.Secret); ok && rejectAdoption && secret.Name == db.Status.Databases[0].RWUserSecretRef.Name {
						adoptionAttempts++
						return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, secret.Name, errors.New("concurrent credential adoption"))
					}
					if providerDB, ok := object.(*cnpgv1.Database); ok && failure == "new generation" && providerDB.Name == "db-app" {
						previous := new(cnpgv1.Database)
						if err := c.Get(ctx, client.ObjectKeyFromObject(providerDB), previous); err != nil {
							return err
						}
						// Fake clients do not implement the API server's CR generation bump.
						providerDB.Generation = previous.Generation + 1
						expectedReady["archive"] = true
					}
					return c.Update(ctx, object, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
					if providerDB, ok := object.(*cnpgv1.Database); ok && providerDB.Name == "db-app" && rejectRecreation {
						if failure == "database conflict" {
							return apierrors.NewConflict(schema.GroupResource{Group: "postgresql.cnpg.io", Resource: "databases"}, providerDB.Name, errors.New("changed"))
						}
						return errors.New("database recreation rejected")
					}
					return c.Create(ctx, object, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if err := c.SubResource(name).Update(ctx, object, opts...); err != nil {
						return err
					}
					if name == "status" {
						inspect(c, object)
					}
					return nil
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, name string, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if err := c.SubResource(name).Patch(ctx, object, patch, opts...); err != nil {
						return err
					}
					if name == "status" {
						inspect(c, object)
					}
					return nil
				},
			})
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), dbcnpg.NewDatabaseProvisioner(c, scheme)
			noBootstrap := func(context.Context, string, string, string) (ports.DBRepo, error) {
				t.Fatal("an unchanged generation must not repeat privilege bootstrap")
				return nil, nil
			}
			for pass := range 2 {
				reconcilePass = pass
				beforePublications := negativePublications
				if failure == "scoped terminal read recovery" && pass == 1 {
					rejectServingRead = false
					expectedReady["archive"] = true
				}
				if failure == "partial recovery" && pass == 1 {
					parent.Status.Phase = new("Ready")
					require.NoError(t, base.Status().Update(t.Context(), parent))
					pending := new(cnpgv1.Database)
					require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "db-app"}, pending))
					pending.Status.Applied = new(false)
					require.NoError(t, base.Status().Update(t.Context(), pending))
					recovering = true
					expectedReady["archive"] = true
				}
				if failure == "controller outage" || failure == "legacy terminal outage" || failure == "scoped terminal outage" {
					r := &PostgresDatabaseReconciler{Client: c, CNPGAvailability: cnpgDependencyFunc(func(context.Context) error { return errors.New("controller paused") })}
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
					require.NoError(t, err)
				} else {
					require.NoError(t, c.Get(t.Context(), key, db))
					lastResult, lastReconcileErr = dbcore.PostgresDatabaseService(t.Context(), rc, db, noBootstrap)
					if failure == "scoped terminal read recovery" {
						if pass == 0 {
							require.ErrorIs(t, lastReconcileErr, readFailure)
						} else {
							require.NoError(t, lastReconcileErr)
						}
					}
				}
				if (failure == "scoped terminal healthy" || failure == "scoped terminal failed role loss") && pass == 1 {
					require.Equal(t, beforePublications, negativePublications, "unchanged terminal serving state must not churn status")
				}
			}
			require.NoError(t, c.Get(t.Context(), key, db))
			for _, info := range db.Status.Databases {
				require.Equal(t, expectedReady[info.Name], info.Ready)
				if expectedReady[info.Name] {
					require.NoError(t, resolve(base, info.Name))
				} else {
					require.ErrorIs(t, resolve(base, info.Name), configworkflow.ErrPostgresDatabasePending)
				}
			}
			if failure == "unvalidated replacement" {
				require.True(t, replaced, "replace only after Inspect and ownership-validating Apply")
				require.True(t, replacementRechecked, "a subsequent pass must revalidate the replacement")
				require.NoError(t, lastReconcileErr)
				require.Positive(t, lastResult.RequeueAfter, "a foreign replacement remains blocked for a later observation")
				actual := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Namespace: db.Namespace, Name: "db-app"}, actual))
				require.EqualValues(t, "unvalidated-instance", actual.UID)
				require.EqualValues(t, "another-owner-uid", metav1.GetControllerOf(actual).UID)
			}
			if rejectAdoption {
				require.Positive(t, adoptionAttempts)
			}
			if failure == "adoption conflict" {
				require.NoError(t, resolve(base, "app"), "a metadata-only conflict preserves existing serving readiness")
			} else if failure != "scoped terminal healthy" && failure != "scoped terminal failed role loss" {
				require.Positive(t, negativePublications, "the failure publication must be exercised")
				if failure == "credential loss" || failure == "credential loss and adoption conflict" {
					require.ErrorIs(t, resolve(base, "app"), configworkflow.ErrPostgresDatabasePending)
				}
			}
		})
	}
}
