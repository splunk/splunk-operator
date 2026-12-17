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
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type beforeDatabaseObserve struct {
	DatabaseProvisioner
	before func()
}

func (p beforeDatabaseObserve) Observe(ctx context.Context, target dbtypes.ProvisionerTarget, expected []dbtypes.ExpectedDatabase) (dbtypes.Observation, error) {
	p.before()
	return p.DatabaseProvisioner.Observe(ctx, target, expected)
}

func TestObservationRemovalRevokesReceiptBeforeExternalRestore(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "terminal"}[terminal], func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			if !terminal {
				db.Status.ReconcileFailureType = ""
				db.Status.Phase = new(string(readyDBPhase))
				for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
					meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionTrue, Reason: "Available", ObservedGeneration: db.Generation})
				}
				require.NoError(t, base.Status().Update(t.Context(), db))
			}
			key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
			removed, publications := false, 0
			injected := false
			rc.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if removed {
					publications++
					current := obj.(*platformApi.PostgresDatabase)
					if current.Status.Databases[0].Ready {
						require.NotEmpty(t, current.Status.Databases[0].DatabaseUID)
					} else {
						require.Empty(t, current.Status.Databases[0].DatabaseUID)
					}
					require.True(t, current.Status.Databases[1].Ready)
					if terminal {
						require.True(t, hasCurrentReconcileFailure(current))
					}
				}
				return next.SubResource(name).Update(ctx, obj, opts...)
			}})
			injectRemoval := func() {
				if injected {
					return
				}
				injected = true
				removed = true
				provider := new(cnpgv1.Database)
				require.NoError(t, base.Get(t.Context(), key, provider))
				provider.Spec.Ensure = cnpgv1.EnsureAbsent
				provider.Generation++
				require.NoError(t, base.Update(t.Context(), provider))
				provider.Status.ObservedGeneration = provider.Generation
				provider.Status.Applied = new(true)
				require.NoError(t, base.Status().Update(t.Context(), provider))
			}
			if terminal {
				c := interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if err := next.Update(ctx, obj, opts...); err != nil {
						return err
					}
					if actual, ok := obj.(*cnpgv1.Database); ok && actual.Name == key.Name {
						injectRemoval()
					}
					return nil
				}})
				rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, base)
			} else {
				rc.DatabaseProvisioner = beforeDatabaseObserve{DatabaseProvisioner: rc.DatabaseProvisioner, before: injectRemoval}
			}
			repository := new(stubDBRepo)
			run := func() error {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return repository, nil })
				return err
			}
			if terminal {
				require.NoError(t, run())
			} else {
				require.ErrorContains(t, run(), "bootstrap invalidation")
			}
			require.Positive(t, publications)
			require.Empty(t, repository.calls)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
			require.False(t, db.Status.Databases[0].Ready)
			require.Empty(t, db.Status.Databases[0].DatabaseUID)
			provider := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), key, provider))
			provider.Spec.Ensure = cnpgv1.EnsurePresent
			provider.Generation++
			require.NoError(t, base.Update(t.Context(), provider))
			provider.Status.ObservedGeneration = provider.Generation
			provider.Status.Applied = new(true)
			require.NoError(t, base.Status().Update(t.Context(), provider))
			// Subsequent normal bootstrap publications can restore the new receipt.
			removed = false
			for range 3 {
				require.NoError(t, run())
			}
			if terminal {
				require.Empty(t, repository.calls)
				require.False(t, db.Status.Databases[0].Ready)
				require.Empty(t, db.Status.Databases[0].DatabaseUID)
			} else {
				require.Contains(t, repository.calls, "payments")
				require.NotContains(t, repository.calls, "archive")
				require.True(t, db.Status.Databases[0].Ready)
			}
		})
	}
}

func TestInspectionRemovalSurvivesPartialReadError(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	provider := new(cnpgv1.Database)
	require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}, provider))
	provider.Spec.Ensure = cnpgv1.EnsureAbsent
	require.NoError(t, base.Update(t.Context(), provider))
	readErr := errors.New("sibling inspection unavailable")
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*cnpgv1.Database); ok && key.Name == db.Status.Databases[1].DatabaseRef.Name {
			return readErr
		}
		return next.Get(ctx, key, obj, opts...)
	}})
	rc.DatabaseProvisioner = testDatabaseProvisioner(c, rc.Scheme)
	r := &databaseReconciliation{db: db, rc: rc, providerClusterName: "primary-cnpg", databaseEnvironmentName: "primary-cnpg"}
	_, err, stopped := r.reconcileDatabases(t.Context())
	require.True(t, stopped)
	require.ErrorIs(t, err, readErr)
	stored := new(platformApi.PostgresDatabase)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), stored))
	require.False(t, stored.Status.Databases[0].Ready)
	require.Empty(t, stored.Status.Databases[0].DatabaseUID)
	require.NotEmpty(t, stored.Status.Databases[1].DatabaseUID, "an unrelated read failure does not revoke its grant receipt")
	require.True(t, hasCurrentReconcileFailure(stored))
}

func TestUnmatchedRemovalDoesNotInvalidateBootstrapOnNormalRestore(t *testing.T) {
	for _, receipt := range []string{"", "older-instance"} {
		t.Run(map[bool]string{true: "unbootstrapped", false: "different instance"}[receipt == ""], func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases = db.Spec.Databases[:2]
			require.NoError(t, base.Update(t.Context(), db))
			db.Status.Databases = db.Status.Databases[:2]
			db.Status.ReconcileFailureType = ""
			db.Status.Phase = new(string(readyDBPhase))
			db.Status.Databases[0].DatabaseUID = types.UID(receipt)
			for _, condition := range []conditionTypes{readyCondition, privilegesReady} {
				meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: string(condition), Status: metav1.ConditionTrue, Reason: "Available", ObservedGeneration: db.Generation})
			}
			require.NoError(t, base.Status().Update(t.Context(), db))
			actual := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}, actual))
			actual.Spec.Ensure = cnpgv1.EnsureAbsent
			require.NoError(t, base.Update(t.Context(), actual))
			current, err := rc.DatabaseProvisioner.Inspect(t.Context(), databaseProvisionerTarget(db, "primary-cnpg"), databaseIdentities(db, "primary-cnpg"))
			require.NoError(t, err)
			observed, err := reconcileObservedDatabaseProvisioning(t.Context(), rc.DatabaseProvisioner, db, "primary-cnpg", "primary-cnpg", current, db.Spec.Databases)
			require.NoError(t, err)
			require.Empty(t, observed.bootstrapInvalidations, "a removal never matched to a saved receipt must not create a pass barrier")
			require.Len(t, observed.bootstrap, 1)
			require.Equal(t, "payments", observed.bootstrap[0].Name)
			repository := new(stubDBRepo)
			for range 3 {
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				_, err := PostgresDatabaseService(t.Context(), rc, db, func(context.Context, string, string, string) (ports.DBRepo, error) { return repository, nil })
				require.NoError(t, err)
			}
			require.Equal(t, []string{"payments"}, repository.calls, "normal restoration bootstraps the current instance exactly once")
			require.True(t, db.Status.Databases[0].Ready)
			require.Equal(t, actual.UID, db.Status.Databases[0].DatabaseUID)
		})
	}
}
