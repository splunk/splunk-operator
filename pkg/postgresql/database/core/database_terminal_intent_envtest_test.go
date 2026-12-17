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
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	"os"
	"path/filepath"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

func TestTerminalClosureIntentWithRealGenerationConflict(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS for the local terminal-intent API-server regression")
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "crd", "bases", "platform.splunk.com_postgresdatabases.yaml"))
	require.NoError(t, err)
	crd := new(apiextensionsv1.CustomResourceDefinition)
	require.NoError(t, yaml.Unmarshal(data, crd))
	environment := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	scheme := testScheme(t)
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	for _, initial := range []bool{false, true} {
		for _, concurrent := range []string{"changed intent", "unchanged conflict", "unchanged rejected"} {
			t.Run(map[bool]string{false: "current", true: "initial"}[initial]+"/"+concurrent, func(t *testing.T) {
				ns := &corev1.Namespace{GenerateName: "terminal-intent-"}
				require.NoError(t, api.Create(t.Context(), ns))
				key := types.NamespacedName{Name: "primary", Namespace: ns.Name}
				objects := buildFreshDatabaseObjects(key, "payments")
				db := objects[0].(*platformApi.PostgresDatabase)
				db.UID, db.ResourceVersion, db.Generation = "", "", 0
				db.Spec.Databases[0].AllowConnections = new(false)
				require.NoError(t, api.Create(t.Context(), db))
				require.NotEmpty(t, db.UID)
				originalGeneration := db.Generation
				for _, object := range objects[1:] {
					switch object := object.(type) {
					case *platformApi.PostgresCluster:
						for role := range object.Status.ManagedRolesStatus.RoleOwners {
							object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: db.Name, UID: string(db.UID)}
						}
					case *cnpgv1.Database:
						object.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(db, platformApi.GroupVersion.WithKind("PostgresDatabase"))}
						object.Spec.AllowConnections = new(true)
					}
				}
				if !initial {
					db.Status.Phase = new(string(failedDBPhase))
					db.Status.ObservedGeneration = new(db.Generation)
					db.Status.ReconcileFailureType = reconcileFailurePrivileges
					for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
						meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionFalse, Reason: string(reasonPrivilegesTerminalFailure), Message: "terminal bootstrap failure", ObservedGeneration: db.Generation})
					}
					require.NoError(t, api.Status().Update(t.Context(), db))
				}
				base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresCluster{}, &cnpgv1.Database{}).WithObjects(objects[1:]...).Build()
				injected, conflicts, falseWrites, grants := false, 0, 0, 0
				c := interceptor.NewClient(base, interceptor.Funcs{
					Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
						if _, ok := object.(*platformApi.PostgresDatabase); ok {
							return api.Get(ctx, key, object, opts...)
						}
						return next.Get(ctx, key, object, opts...)
					},
					Update: func(ctx context.Context, next client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
						if _, ok := object.(*platformApi.PostgresDatabase); ok {
							return api.Update(ctx, object, opts...)
						}
						if database, ok := object.(*cnpgv1.Database); ok && database.Spec.AllowConnections != nil && !*database.Spec.AllowConnections {
							falseWrites++
						}
						return next.Update(ctx, object, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
						current, ok := object.(*platformApi.PostgresDatabase)
						if !ok {
							return next.SubResource(name).Update(ctx, object, opts...)
						}
						terminal := meta.FindStatusCondition(current.Status.Conditions, string(privilegesReady))
						cluster := meta.FindStatusCondition(current.Status.Conditions, string(clusterReady))
						if !injected && terminal != nil && isTerminalPrivilegesReason(terminal.Reason) && (initial || cluster != nil) {
							injected = true
							if concurrent == "unchanged rejected" {
								return errors.New("terminal status rejected")
							}
							latest := new(platformApi.PostgresDatabase)
							require.NoError(t, api.Get(ctx, key, latest))
							if concurrent == "changed intent" {
								latest.Spec.Databases[0].AllowConnections = new(true)
								require.NoError(t, api.Update(ctx, latest))
							} else {
								meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{Type: "ConcurrentObservation", Status: metav1.ConditionTrue, Reason: "IndependentWriter", ObservedGeneration: latest.Generation})
								require.NoError(t, api.Status().Update(ctx, latest))
							}
							require.NotEqual(t, current.ResourceVersion, latest.ResourceVersion)
							if concurrent == "changed intent" {
								require.Greater(t, latest.Generation, current.Generation, "the real API server must advance generation")
							} else {
								require.Equal(t, current.Generation, latest.Generation)
							}
							writeErr := api.SubResource(name).Update(ctx, object, opts...)
							require.True(t, apierrors.IsConflict(writeErr), "the stale real status write must return 409: %v", writeErr)
							conflicts++
							return writeErr
						}
						return api.SubResource(name).Update(ctx, object, opts...)
					},
				})
				rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
				terminalFactory := func(context.Context, string, string, string) (ports.DBRepo, error) {
					grants++
					return nil, ErrTerminal
				}
				for range 10 {
					require.NoError(t, api.Get(t.Context(), key, db))
					_, reconcileErr := PostgresDatabaseService(t.Context(), rc, db, terminalFactory)
					if injected {
						break
					}
					require.NoError(t, reconcileErr)
				}
				require.True(t, injected, "reach the intended terminal status interleaving")
				if concurrent != "unchanged rejected" {
					require.Equal(t, 1, conflicts)
				}
				if !initial {
					require.Zero(t, grants, "a current terminal generation cannot repeat SQL grants")
				}
				if concurrent == "changed intent" {
					require.Zero(t, falseWrites, "the older false intent must never be sent after the real generation-changing conflict")
					for range 6 {
						require.NoError(t, api.Get(t.Context(), key, db))
						_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return &stubDBRepo{}, nil })
						require.NoError(t, err)
						if databaseReadyForGeneration(db) {
							break
						}
					}
					require.Greater(t, db.Generation, originalGeneration)
					require.True(t, databaseReadyForGeneration(db), "re-entry handles the newer true intent")
					require.Zero(t, falseWrites)
				} else {
					require.Positive(t, falseWrites, "unchanged intent must still close despite an unrelated failed status publication")
				}
			})
		}
	}
}

func TestTerminalClosureRechecksIntentAfterPreparation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS for the preparation/closure API-server regression")
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "crd", "bases", "platform.splunk.com_postgresdatabases.yaml"))
	require.NoError(t, err)
	crd := new(apiextensionsv1.CustomResourceDefinition)
	require.NoError(t, yaml.Unmarshal(data, crd))
	environment := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	api, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	for _, change := range []string{"changed intent", "unchanged conflict", "unchanged accepted", "deleting", "second read fails"} {
		t.Run(change, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			db.Spec.Databases[1].AllowConnections = new(false)
			status := db.Status.DeepCopy()
			db.UID, db.ResourceVersion, db.Generation = "", "", 0
			// The API namespace matches the prebuilt provider/credential fixture.
			fixtureNS := &corev1.Namespace{Name: db.Namespace}
			if err := api.Create(t.Context(), fixtureNS); err != nil {
				require.True(t, apierrors.IsAlreadyExists(err))
			}
			db.Finalizers = append(db.Finalizers, "example.com/hold")
			require.NoError(t, api.Create(t.Context(), db))
			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
				defer cancel()
				latest := new(platformApi.PostgresDatabase)
				err := api.Get(cleanupCtx, client.ObjectKeyFromObject(db), latest)
				if apierrors.IsNotFound(err) {
					return
				}
				require.NoError(t, err)
				latest.Finalizers = nil
				require.NoError(t, api.Update(cleanupCtx, latest))
				err = api.Delete(cleanupCtx, latest)
				if !apierrors.IsNotFound(err) {
					require.NoError(t, err)
				}
			})
			db.Status = *status
			db.Status.ObservedGeneration = new(db.Generation)
			for i := range db.Status.Conditions {
				db.Status.Conditions[i].ObservedGeneration = db.Generation
			}
			require.NoError(t, api.Status().Update(t.Context(), db))
			for _, row := range db.Status.Databases {
				if row.DatabaseRef != nil {
					provider := new(cnpgv1.Database)
					require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.DatabaseRef.Name, Namespace: db.Namespace}, provider))
					provider.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(db, platformApi.GroupVersion.WithKind("PostgresDatabase"))}
					if row.Name == "payments" {
						provider.Spec.Ensure = cnpgv1.EnsureAbsent
					}
					require.NoError(t, base.Update(t.Context(), provider))
				}
			}
			key := client.ObjectKeyFromObject(db)
			injected, conflicts, writes, reads := false, 0, 0, 0
			readErr := errors.New("uncached post-preparation read failed")
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, next client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformApi.PostgresDatabase); ok {
						reads++
						if change == "second read fails" && reads > 1 {
							return readErr
						}
						return api.Get(ctx, k, obj, opts...)
					}
					return next.Get(ctx, k, obj, opts...)
				},
				Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						writes++
					}
					return next.Update(ctx, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					current, ok := obj.(*platformApi.PostgresDatabase)
					if !ok {
						return next.SubResource(name).Update(ctx, obj, opts...)
					}
					if !injected && current.Status.Databases[0].DatabaseUID == "" {
						injected = true
						latest := new(platformApi.PostgresDatabase)
						require.NoError(t, api.Get(ctx, key, latest))
						switch change {
						case "changed intent":
							latest.Spec.Databases[1].AllowConnections = new(true)
							require.NoError(t, api.Update(ctx, latest))
						case "unchanged conflict":
							meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{Type: "IndependentObservation", Status: metav1.ConditionTrue, Reason: "ConcurrentWriter", ObservedGeneration: latest.Generation})
							require.NoError(t, api.Status().Update(ctx, latest))
						case "deleting":
							require.NoError(t, api.Delete(ctx, latest))
						}
					}
					writeErr := api.Status().Update(ctx, obj, opts...)
					if apierrors.IsConflict(writeErr) {
						conflicts++
					}
					return writeErr
				},
			})
			rc.Client, rc.APIReader, rc.DatabaseProvisioner = c, c, testDatabaseProvisioner(c, rc.Scheme)
			rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
			r := &databaseReconciliation{db: db, rc: rc}
			_, closureErr := r.reconcileTerminalClosedState(t.Context(), "primary-cnpg", "primary-cnpg")
			require.True(t, injected, "reach the preparation status write")
			if change == "changed intent" || change == "deleting" || change == "second read fails" {
				require.Zero(t, writes, "no old closure may reach CNPG after preparation changes intent or makes it unverifiable")
			} else {
				require.Positive(t, writes, "unchanged intent must still close unrelated databases")
			}
			if change == "changed intent" || change == "unchanged conflict" || change == "deleting" {
				require.Positive(t, conflicts)
				require.True(t, apierrors.IsConflict(closureErr))
			}
			if change == "second read fails" {
				require.ErrorIs(t, closureErr, readErr)
			}
		})
	}
}
