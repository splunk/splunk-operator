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
	dbclusterinfo "github.com/splunk/splunk-operator/pkg/postgresql/database/ports/clusterinfo"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalClosureRequiresCurrentIntent(t *testing.T) {
	for _, initial := range []bool{false, true} {
		for _, change := range []string{"unchanged", "status only", "generation", "uid", "empty uid", "empty observed uid", "deleting", "missing", "read error", "nil reader"} {
			t.Run(map[bool]string{false: "current", true: "initial"}[initial]+"/"+change, func(t *testing.T) {
				db := scopedTerminalFixture()
				db.UID = "request-uid"
				if change == "empty uid" {
					db.UID = ""
				}
				c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(db).WithObjects(db, &cnpgv1.Cluster{Name: "provider", Namespace: db.Namespace, UID: "provider-uid"}).Build()
				readFailure := errors.New("uncached request read failed")
				reader := interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if change == "read error" {
						return readFailure
					}
					if change == "missing" {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "postgresdatabases"}, db.Name)
					}
					if err := next.Get(ctx, key, object, opts...); err != nil {
						return err
					}
					current, ok := object.(*platformApi.PostgresDatabase)
					if !ok {
						return nil
					}
					switch change {
					case "status only":
						current.ResourceVersion = "new-status-version"
					case "generation":
						current.Generation++
						current.Spec.Databases[1].AllowConnections = new(true)
					case "uid":
						current.UID = "replacement-request"
					case "empty observed uid":
						current.UID = ""
					case "deleting":
						current.DeletionTimestamp = new(metav1.Now())
					}
					return nil
				}})
				provisioner := new(stubDatabaseProvisioner)
				closer := stubClosureDependencies(db, provisioner)
				card := testResolvedClusterCard("primary", db.Namespace, "provider")
				card.Authoritative.Identity.UID = "provider-uid"
				rc := &ReconcileContext{Client: c, APIReader: reader, DatabaseProvisioner: provisioner, DatabaseCloser: closer, Recorder: record.NewFakeRecorder(20), ClusterReader: clusterReadinessReaderFunc(func(context.Context, string, string) (dbclusterinfo.ResolvedClusterFacts, error) {
					return dbclusterinfo.ResolvedClusterFacts{Lifecycle: dbclusterinfo.LifecycleReady, Cluster: card}, nil
				})}
				if change == "nil reader" {
					rc.APIReader = nil
				}
				r := &databaseReconciliation{db: db, rc: rc, providerClusterName: "provider"}
				var err error
				var requeue bool
				if initial {
					result, currentErr, stop := r.handlePrivilegesError(t.Context(), ErrTerminal, db.Spec.Databases[1:2])
					require.True(t, stop)
					err, requeue = currentErr, result.Requeue || result.RequeueAfter > 0
				} else {
					result, currentErr, stop := r.restoreClosedDatabaseState(t.Context())
					require.True(t, stop)
					err, requeue = currentErr, result.Requeue || result.RequeueAfter > 0
				}
				if change == "unchanged" || change == "status only" {
					if change == "status only" && err != nil {
						require.True(t, apierrors.IsConflict(err), "a status race is retained without suppressing an authorized close")
					} else {
						require.NoError(t, err)
					}
					require.NotEmpty(t, closer.requests)
					require.Empty(t, provisioner.desired)
				} else {
					require.Empty(t, closer.requests, "a stale or unverified request cannot authorize terminal closure")
					require.True(t, requeue || err != nil, "skip must schedule a current reconciliation")
					if change == "read error" {
						require.ErrorIs(t, err, readFailure)
					}
				}
			})
		}
	}
}

func TestDatabaseObservationRequiresValidatedInstance(t *testing.T) {
	for _, test := range []struct {
		name        string
		expectedUID string
		observedUID string
		generation  int64
		applied     bool
		verified    bool
	}{
		{name: "same instance", expectedUID: "validated", observedUID: "validated", generation: 2, applied: true, verified: true},
		{name: "replacement", expectedUID: "validated", observedUID: "replacement", generation: 2, applied: true},
		{name: "missing expected uid", observedUID: "validated", generation: 2, applied: true},
		{name: "missing observed uid", expectedUID: "validated", generation: 2, applied: true},
		{name: "stale generation", expectedUID: "validated", observedUID: "validated", generation: 1, applied: true},
		{name: "unapplied", expectedUID: "validated", observedUID: "validated", generation: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &stubDatabaseProvisioner{
				applyResult: dbtypes.ApplyResult{Expected: []dbtypes.ExpectedDatabase{{Name: "payments", UID: test.expectedUID, Generation: 2}}},
				observation: dbtypes.Observation{Databases: []dbtypes.ObservedDatabase{{Name: "payments", UID: test.observedUID, Found: true, ObservedGeneration: test.generation, Applied: test.applied}}},
			}
			result, err := reconcileDesiredDatabaseState(t.Context(), provider, dbtypes.ProvisionerTarget{}, []dbtypes.DesiredDatabase{{Name: "payments"}})
			require.NoError(t, err)
			if test.verified {
				require.EqualValues(t, test.observedUID, result.databaseUIDs["payments"])
				require.Empty(t, result.notReady)
			} else {
				require.Empty(t, result.databaseUIDs)
				require.Contains(t, result.notReady, "payments")
				require.NotEmpty(t, result.reasons["payments"])
			}
		})
	}
}
