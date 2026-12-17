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
	"strings"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type terminalInspectOnlyProvisioner struct {
	DatabaseProvisioner
	inspectCalls, applyCalls, observeCalls int
}

func (p *terminalInspectOnlyProvisioner) Inspect(ctx context.Context, target dbtypes.ProvisionerTarget, identities []dbtypes.DatabaseIdentity) (dbtypes.Observation, error) {
	p.inspectCalls++
	return p.DatabaseProvisioner.Inspect(ctx, target, identities)
}

func (p *terminalInspectOnlyProvisioner) Apply(context.Context, dbtypes.ProvisionerTarget, []dbtypes.DesiredDatabase) (dbtypes.ApplyResult, error) {
	p.applyCalls++
	return dbtypes.ApplyResult{}, errors.New("forbidden terminal Apply")
}

func (p *terminalInspectOnlyProvisioner) Observe(context.Context, dbtypes.ProvisionerTarget, []dbtypes.ExpectedDatabase) (dbtypes.Observation, error) {
	p.observeCalls++
	return dbtypes.Observation{}, errors.New("forbidden terminal Observe")
}

func terminalDependencyFixture(t *testing.T, external, closed bool) (client.WithWatch, *ReconcileContext, *platformApi.PostgresDatabase) {
	t.Helper()
	key := types.NamespacedName{Name: "primary", Namespace: "dbs"}
	objects := buildFreshDatabaseObjects(key, "payments")
	db := objects[0].(*platformApi.PostgresDatabase)
	db.Spec.Databases = append(db.Spec.Databases, platformApi.DatabaseDefinition{Name: "archive"}, platformApi.DatabaseDefinition{Name: "blocked"})
	if closed {
		db.Spec.Databases[2].AllowConnections = new(false)
	}
	for _, object := range objects {
		switch object := object.(type) {
		case *platformApi.PostgresCluster:
			for _, name := range []string{"archive", "blocked"} {
				for _, role := range []string{adminRoleName(name), rwRoleName(name)} {
					object.Status.ManagedRolesStatus.Reconciled = append(object.Status.ManagedRolesStatus.Reconciled, role)
					object.Status.ManagedRolesStatus.RoleOwners[role] = platformApi.RoleOwnerReference{Name: db.Name, UID: string(db.UID)}
				}
			}
		case *cnpgv1.Database:
			for _, name := range []string{"archive", "blocked"} {
				sibling := object.DeepCopy()
				sibling.Name = strings.Replace(object.Name, "payments", name, 1)
				sibling.Spec.Name, sibling.Spec.Owner, sibling.UID = name, adminRoleName(name), types.UID(name+"-uid")
				objects = append(objects, sibling)
			}
		}
	}
	if external {
		db.Spec.Databases[1].PasswordConfig = &platformApi.PasswordConfig{
			ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "external-admin"},
			ExternalRWSecretRef:    corev1.LocalObjectReference{Name: "external-rw"},
		}
		for role, name := range map[string]string{adminRoleName("archive"): "external-admin", rwRoleName("archive"): "external-rw"} {
			objects = append(objects, &corev1.Secret{Name: name, Namespace: db.Namespace, Labels: map[string]string{labelCNPGReload: "true"}, Data: map[string][]byte{secretKeyUsername: []byte(role), secretKeyPassword: []byte("fixture-password")}})
		}
	}
	scheme := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformApi.PostgresDatabase{}, &platformApi.PostgresCluster{}, &cnpgv1.Database{}).WithObjects(objects...).Build()
	rc := &ReconcileContext{Client: c, APIReader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(100), ClusterReader: dbadapter.NewClusterReader(c), DatabaseProvisioner: testDatabaseProvisioner(c, scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c)}
	for range 8 {
		require.NoError(t, c.Get(t.Context(), key, db))
		_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return &stubDBRepo{}, nil })
		require.NoError(t, err)
		if databaseReadyForGeneration(db) {
			break
		}
	}
	require.True(t, databaseReadyForGeneration(db))
	db.Status.Phase = new(string(failedDBPhase))
	db.Status.ReconcileFailureType = reconcileFailurePrivileges
	db.Status.Databases[2].Ready = false
	db.Status.Databases[2].DatabaseRef, db.Status.Databases[2].DatabaseUID = nil, ""
	for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
		meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionFalse, Reason: string(reasonPrivilegesTerminalFailureScoped), Message: "Initial application privileges failed", ObservedGeneration: db.Generation})
	}
	require.NoError(t, c.Status().Update(t.Context(), db))
	return c, rc, db
}

func TestTerminalServingDependenciesWithdrawReadinessWithoutMutation(t *testing.T) {
	for _, failure := range []string{"healthy", "logical missing", "logical replaced", "logical terminating", "logical unapplied", "logical read error", "nil provisioner", "role failed", "role pending", "managed admin missing", "managed rw missing", "managed foreign owner", "managed read error", "managed adoptable", "managed empty data", "external healthy", "external missing", "external invalid", "configmap missing", "configmap read error", "configmap foreign owner"} {
		t.Run(failure, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, strings.HasPrefix(failure, "external"), false)
			original := db.Status.DeepCopy()
			row := db.Status.Databases[1]
			admin, rw := ResolveSecretNames(db.Name, db.Spec.Databases[1])
			readFailure := errors.New("terminal dependency read failed")
			allBlocked := failure == "nil provisioner"
			healthy := failure == "healthy" || failure == "managed adoptable" || failure == "managed empty data" || failure == "external healthy"
			switch failure {
			case "logical missing":
				require.NoError(t, base.Delete(t.Context(), &cnpgv1.Database{Name: row.DatabaseRef.Name, Namespace: db.Namespace}))
			case "logical replaced", "logical terminating", "logical unapplied":
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.DatabaseRef.Name, Namespace: db.Namespace}, provider))
				if failure == "logical replaced" {
					require.NoError(t, base.Delete(t.Context(), provider))
					provider.UID, provider.ResourceVersion = "replacement-uid", ""
					require.NoError(t, base.Create(t.Context(), provider))
				} else if failure == "logical terminating" {
					provider.Finalizers = []string{"example.com/keep"}
					require.NoError(t, base.Update(t.Context(), provider))
					require.NoError(t, base.Delete(t.Context(), provider))
				} else {
					provider.Status.Applied = new(false)
					require.NoError(t, base.Status().Update(t.Context(), provider))
				}
			case "role failed", "role pending":
				parent := new(platformApi.PostgresCluster)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Spec.ClusterRef.Name, Namespace: db.Namespace}, parent))
				if failure == "role failed" {
					parent.Status.ManagedRolesStatus.Failed = map[string]string{rwRoleName("archive"): "role rejected"}
				} else {
					delete(parent.Status.ManagedRolesStatus.RoleOwners, rwRoleName("archive"))
				}
				require.NoError(t, base.Status().Update(t.Context(), parent))
			case "managed admin missing", "external missing":
				require.NoError(t, base.Delete(t.Context(), &corev1.Secret{Name: admin, Namespace: db.Namespace}))
			case "managed rw missing":
				require.NoError(t, base.Delete(t.Context(), &corev1.Secret{Name: rw, Namespace: db.Namespace}))
			case "managed foreign owner", "managed adoptable", "managed empty data", "external invalid":
				secret := new(corev1.Secret)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: admin, Namespace: db.Namespace}, secret))
				switch failure {
				case "managed foreign owner":
					secret.OwnerReferences[0].Name, secret.OwnerReferences[0].UID = "foreign", "foreign-uid"
				case "managed adoptable":
					secret.OwnerReferences, secret.Annotations = nil, nil
				case "managed empty data":
					secret.Data = nil
				case "external invalid":
					secret.Labels = nil
				}
				require.NoError(t, base.Update(t.Context(), secret))
			case "configmap missing":
				require.NoError(t, base.Delete(t.Context(), &corev1.ConfigMap{Name: row.ConfigMapRef.Name, Namespace: db.Namespace}))
			case "configmap foreign owner":
				config := new(corev1.ConfigMap)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.ConfigMapRef.Name, Namespace: db.Namespace}, config))
				config.OwnerReferences[0].Name, config.OwnerReferences[0].UID = "foreign", "foreign-uid"
				require.NoError(t, base.Update(t.Context(), config))
			}
			writes := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if failure == "logical read error" && key.Name == row.DatabaseRef.Name || failure == "managed read error" && key.Name == admin || failure == "configmap read error" && key.Name == row.ConfigMapRef.Name {
						return readFailure
					}
					return next.Get(ctx, key, object, opts...)
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Fatal("terminal observation cannot create resources")
					return nil
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					t.Fatal("terminal observation cannot update resources")
					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("terminal observation cannot delete resources")
					return nil
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					t.Fatal("terminal observation cannot patch resources")
					return nil
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					current := object.(*platformApi.PostgresDatabase)
					for i, actual := range current.Status.Databases {
						want := original.Databases[i]
						want.Ready, want.Message = actual.Ready, actual.Message
						require.Equal(t, want, actual, "retain every bootstrap and consumer identity")
					}
					require.Equal(t, healthy, current.Status.Databases[1].Ready, "negative facts must withdraw the affected row in the SAME publication")
					require.Equal(t, !allBlocked, current.Status.Databases[0].Ready)
					require.False(t, current.Status.Databases[2].Ready)
					require.Equal(t, meta.FindStatusCondition(original.Conditions, string(readyCondition)), meta.FindStatusCondition(current.Status.Conditions, string(readyCondition)), "keep the sticky terminal summary")
					return next.SubResource(name).Update(ctx, object, opts...)
				},
			})
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(c, rc.Scheme)}
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), probe
			if failure == "nil provisioner" {
				rc.DatabaseProvisioner = nil
			}
			for range 2 {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
					t.Fatal("terminal observation cannot retry SQL grants")
					return nil, nil
				})
				if strings.HasSuffix(failure, "read error") {
					require.ErrorIs(t, err, readFailure)
				} else if failure == "nil provisioner" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, healthy, db.Status.Databases[1].Ready)
				require.Equal(t, !allBlocked, db.Status.Databases[0].Ready)
				require.True(t, hasCurrentReconcileFailure(db))
			}
			if healthy {
				require.Zero(t, writes)
			} else {
				require.Equal(t, 1, writes, "accepted terminal negatives settle without repeated publications")
			}
			if failure == "logical unapplied" {
				healthy = true
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: row.DatabaseRef.Name, Namespace: db.Namespace}, provider))
				provider.Status.Applied = new(true)
				require.NoError(t, base.Status().Update(t.Context(), provider))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
				require.NoError(t, err)
				require.True(t, db.Status.Databases[1].Ready, "the same bootstrapped provider may resume serving after revalidation")
				require.Equal(t, 2, writes)
			}
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}

type terminalErrorProvisioner struct {
	DatabaseProvisioner
	DatabaseCloser
	readErr, closeErr error
	closeCalls        int
}

func (p *terminalErrorProvisioner) Inspect(ctx context.Context, target dbtypes.ProvisionerTarget, identities []dbtypes.DatabaseIdentity) (dbtypes.Observation, error) {
	observed, err := p.DatabaseProvisioner.Inspect(ctx, target, identities)
	if err != nil {
		return observed, err
	}
	return dbtypes.Observation{Databases: append(observed.Databases[:1:1], observed.Databases[2:]...)}, p.readErr
}

func (p *terminalErrorProvisioner) CloseExisting(ctx context.Context, target dbtypes.ProvisionerTarget, request dbtypes.CloseDatabase) (dbtypes.CloseResult, error) {
	p.closeCalls++
	if p.closeErr != nil {
		return dbtypes.CloseResult{Pending: true}, p.closeErr
	}
	return p.DatabaseCloser.CloseExisting(ctx, target, request)
}

func TestTerminalServingReadAndStatusErrorsDoNotSuppressClosure(t *testing.T) {
	for _, publication := range []string{"accepted", "rejected", "conflict"} {
		for _, closeFails := range []bool{false, true} {
			t.Run(publication+map[bool]string{false: "/closed", true: "/close failed"}[closeFails], func(t *testing.T) {
				base, rc, db := terminalDependencyFixture(t, false, true)
				readErr, closeErr := errors.New("logical read rejected"), errors.New("closed-state write rejected")
				var statusErr error
				if publication == "rejected" {
					statusErr = errors.New("dependency status rejected")
				} else if publication == "conflict" {
					statusErr = apierrors.NewConflict(schema.GroupResource{Resource: "postgresdatabases"}, db.Name, errors.New("dependency status conflict"))
				}
				c := interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if current, ok := object.(*platformApi.PostgresDatabase); ok && !current.Status.Databases[1].Ready {
						require.True(t, current.Status.Databases[0].Ready)
						if statusErr != nil {
							return statusErr
						}
					}
					return next.SubResource(name).Update(ctx, object, opts...)
				}})
				provider := &terminalErrorProvisioner{DatabaseProvisioner: testDatabaseProvisioner(c, rc.Scheme), DatabaseCloser: dbcnpgadapter.NewDatabaseCloser(c, c), readErr: readErr}
				if closeFails {
					provider.closeErr = closeErr
				}
				rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), provider
				rc.DatabaseCloser = provider
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) {
					t.Fatal("terminal generation cannot retry grants")
					return nil, nil
				})
				require.ErrorIs(t, err, readErr)
				if statusErr != nil {
					require.ErrorIs(t, err, statusErr)
				}
				if closeFails {
					require.ErrorIs(t, err, closeErr)
				}
				require.Equal(t, 1, provider.closeCalls, "required closure must be attempted independently of observation and publication errors")
			})
		}
	}
}

func TestTerminalServingObservationSkipsUnbootstrappedRows(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	for i := range db.Status.Databases {
		db.Status.Databases[i].Ready = false
		db.Status.Databases[i].DatabaseRef, db.Status.Databases[i].DatabaseUID = nil, ""
	}
	require.NoError(t, base.Status().Update(t.Context(), db))
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			switch object.(type) {
			case *corev1.Secret, *corev1.ConfigMap, *cnpgv1.Database:
				t.Fatal("no serving row requires logical or bundle inspection")
			}
			return next.Get(ctx, key, object, opts...)
		},
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			t.Fatal("settled all-false terminal status must not churn")
			return nil
		},
	})
	rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), nil
	for range 2 {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(db), db))
		_, err := PostgresDatabaseService(t.Context(), rc, db, nil)
		require.NoError(t, err)
	}
}
