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
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	dbcnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/cnpg"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type beforeDatabaseClose struct {
	DatabaseCloser
	before func()
}

type databaseCloserFunc func(context.Context, dbtypes.ProvisionerTarget, dbtypes.CloseDatabase) (dbtypes.CloseResult, error)

func (f databaseCloserFunc) CloseExisting(ctx context.Context, target dbtypes.ProvisionerTarget, request dbtypes.CloseDatabase) (dbtypes.CloseResult, error) {
	return f(ctx, target, request)
}

func (c beforeDatabaseClose) CloseExisting(ctx context.Context, target dbtypes.ProvisionerTarget, request dbtypes.CloseDatabase) (dbtypes.CloseResult, error) {
	c.before()
	return c.DatabaseCloser.CloseExisting(ctx, target, request)
}

func TestTerminalClosureCannotProvisionOrAdopt(t *testing.T) {
	for _, state := range []string{"missing", "ownerless", "retained", "replacement", "removal", "owned"} {
		t.Run(state, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			db.Spec.Databases[0].AllowConnections = new(false)
			require.NoError(t, base.Update(t.Context(), db))
			key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
			actual := new(cnpgv1.Database)
			require.NoError(t, base.Get(t.Context(), key, actual))
			switch state {
			case "missing":
				require.NoError(t, base.Delete(t.Context(), actual))
			case "ownerless", "retained":
				actual.OwnerReferences = nil
				if state == "retained" {
					actual.Annotations = map[string]string{"platform.splunk.com/retained-from": db.Name}
				}
				require.NoError(t, base.Update(t.Context(), actual))
			case "replacement":
				require.NoError(t, base.Delete(t.Context(), actual))
				actual.ResourceVersion, actual.UID = "", "replacement-uid"
				require.NoError(t, base.Create(t.Context(), actual))
			case "removal":
				actual.Spec.Ensure = cnpgv1.EnsureAbsent
				require.NoError(t, base.Update(t.Context(), actual))
			}
			writes := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						writes++
					}
					return next.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*cnpgv1.Database); ok {
						writes++
					}
					return next.Update(ctx, obj, opts...)
				},
			})
			rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, rc.Scheme)
			rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
			rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(rc.Client, rc.APIReader)
			r := &databaseReconciliation{db: db, rc: rc}
			_, _, _ = r.restoreClosedDatabaseState(t.Context())
			if state == "owned" {
				require.Positive(t, writes, "a verified owned instance must still close")
			} else {
				require.Zero(t, writes, "terminal recovery must not provision/adopt/restore an ineligible instance")
			}
		})
	}
}

func TestTerminalClosureNeverReopensForExtensionCleanup(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	db.Spec.Databases[0].AllowConnections = new(false)
	require.NoError(t, base.Update(t.Context(), db))
	actual := new(cnpgv1.Database)
	key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
	require.NoError(t, base.Get(t.Context(), key, actual))
	actual.Spec.AllowConnections = new(false)
	actual.Spec.Extensions = []cnpgv1.ExtensionSpec{{DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "pg_trgm", Ensure: cnpgv1.EnsurePresent}}}
	require.NoError(t, base.Update(t.Context(), actual))
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(rc.Client, rc.APIReader)
	r := &databaseReconciliation{db: db, rc: rc}
	_, _, _ = r.restoreClosedDatabaseState(t.Context())
	require.NoError(t, base.Get(t.Context(), key, actual))
	require.NotNil(t, actual.Spec.AllowConnections)
	require.False(t, *actual.Spec.AllowConnections, "terminal recovery must preserve closed connections")
	require.Equal(t, cnpgv1.EnsurePresent, actual.Spec.Extensions[0].Ensure, "cleanup requiring reopening remains deferred")
}

func TestInvalidationCreatesNextPassBarrier(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	actual := new(cnpgv1.Database)
	key := client.ObjectKey{Name: db.Status.Databases[0].DatabaseRef.Name, Namespace: db.Namespace}
	require.NoError(t, base.Get(t.Context(), key, actual))
	actual.Spec.Ensure = cnpgv1.EnsureAbsent
	require.NoError(t, base.Update(t.Context(), actual))
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(rc.Client, rc.APIReader)
	r := &databaseReconciliation{db: db, rc: rc}
	prepared, blocked, err := r.prepareDatabaseWrites(t.Context(), db, "primary-cnpg", "primary-cnpg", normalDatabaseMode)
	require.NoError(t, err)
	require.Contains(t, blocked, "payments", "successful persistence also defers this database until next pass")
	for _, definition := range prepared {
		require.NotEqual(t, "payments", definition.Name)
	}
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
	require.Empty(t, db.Status.Databases[0].DatabaseUID)
	require.False(t, db.Status.Databases[0].Ready)
}

func TestTerminalClosureRechecksIntentBetweenSiblings(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	for i := range 2 {
		db.Spec.Databases[i].AllowConnections = new(false)
	}
	require.NoError(t, base.Update(t.Context(), db))
	second := db.Status.Databases[1].DatabaseRef.Name
	first := db.Status.Databases[0].DatabaseRef.Name
	secondWrites := 0
	c := interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		actual, ok := obj.(*cnpgv1.Database)
		if !ok {
			return next.Update(ctx, obj, opts...)
		}
		if actual.Name == second {
			secondWrites++
		}
		if err := next.Update(ctx, obj, opts...); err != nil {
			return err
		}
		if actual.Name == first {
			latest := new(platformApi.PostgresDatabase)
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(db), latest))
			latest.Spec.Databases[1].AllowConnections = new(true)
			latest.Generation++
			require.NoError(t, base.Update(ctx, latest))
		}
		return nil
	}})
	rc.Client, rc.APIReader, rc.ClusterReader, rc.DatabaseProvisioner = c, c, dbadapter.NewClusterReader(c), testDatabaseProvisioner(c, rc.Scheme)
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(c, c)
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(rc.Client, rc.APIReader)
	r := &databaseReconciliation{db: db, rc: rc}
	_, _, _ = r.restoreClosedDatabaseState(t.Context())
	require.Zero(t, secondWrites, "a first sibling write cannot authorize a later stale request")
}

func TestTerminalClosureCannotRebindAuthoritativeProviderUID(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	db.Spec.Databases[0].AllowConnections = new(false)
	require.NoError(t, base.Update(t.Context(), db))
	writes := 0
	fresh := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if err := next.Get(ctx, key, object, opts...); err != nil {
				return err
			}
			if provider, ok := object.(*cnpgv1.Cluster); ok {
				provider.UID = "replacement-physical-provider"
			}
			return nil
		},
		Update: func(ctx context.Context, next client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			if _, ok := object.(*cnpgv1.Database); ok {
				writes++
			}
			return next.Update(ctx, object, opts...)
		},
	})
	rc.APIReader = fresh
	rc.DatabaseCloser = dbcnpgadapter.NewDatabaseCloser(fresh, fresh)
	r := &databaseReconciliation{db: db, rc: rc}
	_, _, _ = r.restoreClosedDatabaseState(t.Context())
	require.Zero(t, writes, "a fresh physical UID cannot replace the authoritative identity selected by the parent")
}

func TestTerminalClosurePublishesRemovalBeforeLaterReadFailure(t *testing.T) {
	base, rc, db := terminalDependencyFixture(t, false, false)
	for i := range 2 {
		db.Spec.Databases[i].AllowConnections = new(false)
	}
	require.NoError(t, base.Update(t.Context(), db))
	removed := false
	readErr := errors.New("later parent read failed")
	rc.APIReader = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*platformApi.PostgresDatabase); ok && removed {
			return readErr
		}
		return next.Get(ctx, key, obj, opts...)
	}})
	rc.DatabaseCloser = databaseCloserFunc(func(ctx context.Context, target dbtypes.ProvisionerTarget, request dbtypes.CloseDatabase) (dbtypes.CloseResult, error) {
		require.Equal(t, "payments", request.Instance.Name)
		actual := new(cnpgv1.Database)
		require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: db.Namespace, Name: request.Instance.ResourceName}, actual))
		actual.Spec.Ensure = cnpgv1.EnsureAbsent
		require.NoError(t, base.Update(ctx, actual))
		removed = true
		return dbtypes.CloseResult{Pending: true, BootstrapInvalidations: []dbtypes.DatabaseInstance{request.Instance}}, nil
	})
	r := &databaseReconciliation{db: db, rc: rc}
	_, err, _ := r.restoreClosedDatabaseState(t.Context())
	require.ErrorIs(t, err, readErr)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
	require.Empty(t, db.Status.Databases[0].DatabaseUID, "a later read failure cannot discard observed removal")
	require.False(t, db.Status.Databases[0].Ready)
}

func TestTerminalClosurePublicationRetainsInitialFailureEvidence(t *testing.T) {
	db := scopedTerminalFixture()
	base := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "physical"}).Build()
	first := true
	rejected := errors.New("first terminal publication rejected")
	c := interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, next client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if first {
			first = false
			return rejected
		}
		return next.SubResource(name).Update(ctx, obj, opts...)
	}})
	provisioner := new(stubDatabaseProvisioner)
	closer := stubClosureDependencies(db, provisioner)
	closer.result.Pending = true
	r := &databaseReconciliation{db: db, providerClusterName: "provider", rc: &ReconcileContext{Client: c, APIReader: c, Recorder: record.NewFakeRecorder(20), DatabaseProvisioner: provisioner, DatabaseCloser: closer}}
	_, err, _ := r.handlePrivilegesError(t.Context(), ErrTerminal, db.Spec.Databases[1:2])
	require.ErrorIs(t, err, rejected)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
	require.True(t, hasCurrentReconcileFailure(db), "a follow-up safety publication cannot erase known terminal evidence")
	require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady)).Status)
}
