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
	dbcnpg "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	cnpginfra "github.com/splunk/splunk-operator/pkg/postgresql/database/infrastructure/cnpg"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func forbidTerminalGrants(t *testing.T) ports.NewDBRepoFunc {
	t.Helper()
	return func(context.Context, string, string, string) (ports.DBRepo, error) {
		t.Fatal("terminal observation must not grant privileges")
		return nil, nil
	}
}

func TestTerminalLateProviderInvalidationRetriesStatusFailure(t *testing.T) {
	for _, test := range []struct {
		name     string
		conflict bool
		read     int
	}{
		{name: "early guard rejected", read: 1},
		{name: "early guard conflict", read: 1, conflict: true},
		{name: "final guard rejected", read: 3},
		{name: "final guard conflict", read: 3, conflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			before := db.Status.DeepCopy()
			denied := errors.New("provider invalidation publication rejected")
			var statusErr error = denied
			if test.conflict {
				statusErr = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, denied)
			}
			reject, writes, publications := true, 0, 0
			tracked := interceptor.NewClient(base, interceptor.Funcs{
				Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						writes++
					}
					return next.Update(ctx, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					publications++
					if reject {
						return statusErr
					}
					return next.SubResource(name).Update(ctx, obj, opts...)
				},
			})
			reads := 0
			fresh := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := next.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if provider, ok := obj.(*cnpgv1.Cluster); ok {
					reads++
					if reads == test.read {
						provider.UID = "replacement"
					}
				}
				return nil
			}})
			rc.Client, rc.APIReader = tracked, fresh
			rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(tracked, fresh)
			run := func() error {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				facts, err := rc.ClusterReader.Read(t.Context(), db.Namespace, db.Spec.ClusterRef.Name)
				require.NoError(t, err)
				r := &databaseReconciliation{db: db, rc: rc, clusterFacts: facts}
				reads = 0
				_, err, _ = r.restoreClosedDatabaseState(t.Context())
				return err
			}
			require.ErrorIs(t, run(), statusErr)
			require.Equal(t, 1, publications, "partial results use one final safety publication")
			require.Zero(t, writes)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.Equal(t, before.Databases[0].DatabaseUID, db.Status.Databases[0].DatabaseUID, "a rejected write cannot appear durable")
			reject = false
			require.Error(t, run(), "provider destruction remains retryable after its status is recorded")
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			for i := range 2 {
				require.Empty(t, db.Status.Databases[i].DatabaseUID)
				require.False(t, db.Status.Databases[i].Ready)
			}
			require.True(t, hasCurrentReconcileFailure(db))
			require.Zero(t, writes)
		})
	}
}

func seedClosureServingFacts(t *testing.T, r *databaseReconciliation, provisioner *stubDatabaseProvisioner) {
	t.Helper()
	roles := &platformApi.ManagedRolesStatus{RoleOwners: make(map[string]platformApi.RoleOwnerReference)}
	rows := make(map[string]platformApi.DatabaseInfo, len(r.db.Status.Databases))
	for _, row := range r.db.Status.Databases {
		rows[row.Name] = row
	}
	provisioner.inspect.Databases = nil
	for _, definition := range r.db.Spec.Databases {
		row := rows[definition.Name]
		uid := string(row.DatabaseUID)
		if uid == "" {
			uid = "owned-" + definition.Name
		}
		provisioner.inspect.Databases = append(provisioner.inspect.Databases, dbtypes.ObservedDatabase{
			Name: definition.Name, ResourceName: cnpgDatabaseResourceName(r.db, definition.Name, r.databaseEnvironmentName),
			UID: uid, Found: true, Applied: true, IdentityValid: true, Owned: true, ConnectionsClosed: definition.AllowConnections != nil && !*definition.AllowConnections,
		})
		effective := EffectiveRoleNames(definition)
		admin, rw := ResolveSecretNames(r.db.Name, definition)
		for role, name := range map[string]string{effective.Admin: admin, effective.RW: rw} {
			roles.Reconciled = append(roles.Reconciled, role)
			roles.RoleOwners[role] = platformApi.RoleOwnerReference{Name: r.db.Name, UID: string(r.db.UID)}
			secret := buildPasswordSecret(r.db, name, role, "fixture-password")
			secret.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(r.db, platformApi.GroupVersion.WithKind("PostgresDatabase"))}
			if err := r.rc.Client.Create(t.Context(), secret); !apierrors.IsAlreadyExists(err) {
				require.NoError(t, err)
			}
		}
		if row.ConfigMapRef != nil {
			provider := new(cnpgv1.Cluster)
			require.NoError(t, r.rc.Client.Get(t.Context(), client.ObjectKey{Namespace: r.db.Namespace, Name: r.providerClusterName}, provider))
			r.cnpgCluster, r.providerUID = provider, provider.UID
			endpoints, err := resolveClusterEndpoints(r.clusterFacts.ConnectionPoolerStatus, provider, r.db.Namespace)
			require.NoError(t, err)
			data, _, err := buildDatabaseConfigMapDataForDatabase(definition, endpoints)
			require.NoError(t, err)
			config := &corev1.ConfigMap{Name: row.ConfigMapRef.Name, Namespace: r.db.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(r.db, platformApi.GroupVersion.WithKind("PostgresDatabase"))},
				Data:            data}
			if err := r.rc.Client.Create(t.Context(), config); !apierrors.IsAlreadyExists(err) {
				require.NoError(t, err)
			}
		}
	}
	r.clusterFacts.ManagedRolesStatus = roles
}

func TestTerminalFinalProviderGuardPreservesDestruction(t *testing.T) {
	for _, event := range []string{"unchanged", "missing", "replacement", "deleting", "transient"} {
		t.Run(event, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			before := db.Status.DeepCopy()
			reads, writes := 0, 0
			transient := errors.New("final provider read unavailable")
			fresh := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := next.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if provider, ok := obj.(*cnpgv1.Cluster); ok {
					reads++
					if reads == 3 {
						switch event {
						case "missing":
							return apierrors.NewNotFound(schema.GroupResource{Group: "postgresql.cnpg.io", Resource: "clusters"}, key.Name)
						case "replacement":
							provider.UID = "late-replacement"
						case "deleting":
							provider.DeletionTimestamp = new(metav1.Now())
						case "transient":
							return transient
						}
					}
				}
				return nil
			}})
			tracked := interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*cnpgv1.Database); ok {
					writes++
				}
				return next.Update(ctx, obj, opts...)
			}})
			rc.APIReader = fresh
			rc.DatabaseCloser = dbcnpg.NewDatabaseCloser(tracked, fresh)
			r := &databaseReconciliation{db: db, rc: rc}
			facts, readErr := rc.ClusterReader.Read(t.Context(), db.Namespace, db.Spec.ClusterRef.Name)
			require.NoError(t, readErr)
			r.clusterFacts = facts
			result, err, _ := r.restoreClosedDatabaseState(t.Context())
			require.Equal(t, 3, reads, "the injection must reach the adapter's final provider guard after both core observations")
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			destroyed := event == "missing" || event == "replacement" || event == "deleting"
			for i := range 2 {
				if destroyed {
					require.Empty(t, db.Status.Databases[i].DatabaseUID, "last-boundary destruction must revoke every dependent scoped receipt")
				} else {
					require.Equal(t, before.Databases[i].DatabaseUID, db.Status.Databases[i].DatabaseUID)
				}
				if event != "unchanged" {
					require.False(t, db.Status.Databases[i].Ready, "shared provider uncertainty blocks dependent serving readiness")
				}
			}
			require.True(t, hasCurrentReconcileFailure(db))
			if event == "unchanged" {
				require.NoError(t, err)
				require.Equal(t, 1, writes)
			} else {
				require.Zero(t, writes)
				require.True(t, err != nil || result.Requeue || result.RequeueAfter > 0)
			}
			if event == "transient" {
				require.ErrorIs(t, err, transient)
			}
		})
	}
}

func TestTerminalServingRequiresCurrentProviderOwnership(t *testing.T) {
	for _, ownership := range []string{"owned", "owned Retain policy", "ownerless", "retained"} {
		t.Run(ownership, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			actual := new(cnpgv1.Database)
			key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
			require.NoError(t, base.Get(t.Context(), key, actual))
			originalOwners := append([]metav1.OwnerReference(nil), actual.OwnerReferences...)
			eligible := ownership == "owned" || ownership == "owned Retain policy"
			if ownership == "owned Retain policy" {
				db.Spec.Databases[0].DeletionPolicy = "Retain"
				require.NoError(t, base.Update(t.Context(), db))
			}
			if !eligible {
				actual.OwnerReferences = nil
				if ownership == "retained" {
					actual.Annotations = map[string]string{cnpginfra.AnnotationRetainedFrom: db.Name}
				}
				require.NoError(t, base.Update(t.Context(), actual))
			}
			_, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			require.NoError(t, err)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.Equal(t, eligible, db.Status.Databases[0].Ready)
			require.True(t, db.Status.Databases[1].Ready, "unrelated owned sibling remains serving")
			require.True(t, hasCurrentReconcileFailure(db))
			if !eligible {
				require.NotEmpty(t, db.Status.Databases[0].Message)
				actual.OwnerReferences = originalOwners
				delete(actual.Annotations, cnpginfra.AnnotationRetainedFrom)
				require.NoError(t, base.Update(t.Context(), actual))
				_, err = PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
				require.NoError(t, err)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				require.True(t, db.Status.Databases[0].Ready, "restored valid ownership can recover observation without grants")
			}
		})
	}
}

func TestTerminalPreparationPublishesFreshServingFailures(t *testing.T) {
	for _, failure := range []string{"healthy", "credential missing", "bundle missing", "credential read error", "database missing", "database terminating", "database foreign"} {
		t.Run(failure, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			actual := new(cnpgv1.Database)
			key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
			require.NoError(t, base.Get(t.Context(), key, actual))
			actual.Spec.AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), actual))
			actual.Status.Applied, actual.Status.ObservedGeneration = new(true), actual.Generation
			require.NoError(t, base.Status().Update(t.Context(), actual))
			_, rw := ResolveSecretNames(db.Name, db.Spec.Databases[0])
			inspections := 0
			denied := errors.New("new credential observation unavailable")
			rc.Client = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, name client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && name.Name == rw && inspections >= 2 && failure == "credential read error" {
					return denied
				}
				return next.Get(ctx, name, obj, opts...)
			}})
			rc.DatabaseProvisioner = readinessInspectProvisioner{DatabaseProvisioner: rc.DatabaseProvisioner, inspect: func(dbtypes.ProvisionerTarget, []dbtypes.DatabaseIdentity) {
				inspections++
				if inspections != 2 {
					return
				}
				switch failure {
				case "credential missing":
					require.NoError(t, base.Delete(t.Context(), &corev1.Secret{Name: rw, Namespace: db.Namespace}))
				case "bundle missing":
					require.NoError(t, base.Delete(t.Context(), &corev1.ConfigMap{Name: db.Status.Databases[0].ConfigMapRef.Name, Namespace: db.Namespace}))
				case "database missing":
					require.NoError(t, base.Delete(t.Context(), actual))
				case "database terminating":
					actual.Finalizers = []string{"test.example/hold"}
					require.NoError(t, base.Update(t.Context(), actual))
					require.NoError(t, base.Delete(t.Context(), actual))
				case "database foreign":
					actual.OwnerReferences[0].UID = "foreign-owner"
					require.NoError(t, base.Update(t.Context(), actual))
				}
			}}
			result, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
			if failure == "credential read error" {
				require.ErrorIs(t, err, denied)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 2, inspections)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.Equal(t, failure == "healthy", db.Status.Databases[0].Ready, "new shared facts must reach the final publication")
			require.True(t, db.Status.Databases[1].Ready)
			require.True(t, hasCurrentReconcileFailure(db))
			if failure != "healthy" {
				require.True(t, err != nil || result.Requeue || result.RequeueAfter > 0, "fresh serving failures need a retry path")
			}
		})
	}
}
