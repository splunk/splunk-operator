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

package cnpg

import (
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestApplyRecordsValidatedDatabaseInstance(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	database := &cnpgv1.Database{Name: "primary-payments", Namespace: "dbs", UID: "validated-instance", Generation: 7,
		Spec: cnpgv1.DatabaseSpec{Name: "payments", Owner: "payments_admin", ClusterRef: corev1.LocalObjectReference{Name: "primary"}, ReclaimPolicy: cnpgv1.DatabaseReclaimDelete},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(database).Build()
	p := NewDatabaseProvisioner(c, scheme)
	applied, err := p.Apply(t.Context(), dbtypes.ProvisionerTarget{Namespace: "dbs", PostgresDatabaseName: "owner", PostgresDatabaseUID: "owner-uid", ProviderClusterName: "primary"}, []dbtypes.DesiredDatabase{{Name: "payments", ResourceName: database.Name, Owner: "payments_admin"}})
	require.NoError(t, err)
	require.Len(t, applied.Expected, 1)
	require.Equal(t, string(database.UID), applied.Expected[0].UID, "subsequent observation must be bound to the resource Apply validated")
	require.Equal(t, database.Generation, applied.Expected[0].Generation)
}

func TestTerminatingDatabaseIsUnavailableToInspectAndObserve(t *testing.T) {
	for _, method := range []string{"inspect", "observe"} {
		for _, deleting := range []bool{false, true} {
			t.Run(method+map[bool]string{false: "/serving", true: "/deleting"}[deleting], func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, cnpgv1.AddToScheme(scheme))
				database := &cnpgv1.Database{Name: "primary-payments", Namespace: "dbs", UID: "provider-instance", Generation: 7, Finalizers: []string{"test/hold"}, Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 7}}
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(database).WithObjects(database).Build()
				if deleting {
					require.NoError(t, c.Delete(t.Context(), database))
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(database), database))
				require.Equal(t, deleting, database.DeletionTimestamp != nil)
				p := NewDatabaseProvisioner(c, scheme)
				var observation dbtypes.Observation
				var err error
				if method == "inspect" {
					observation, err = p.Inspect(t.Context(), dbtypes.ProvisionerTarget{Namespace: database.Namespace}, []dbtypes.DatabaseIdentity{{Name: "payments", ResourceName: database.Name}})
				} else {
					observation, err = p.Observe(t.Context(), dbtypes.ProvisionerTarget{Namespace: database.Namespace}, []dbtypes.ExpectedDatabase{{Name: "payments", ResourceName: database.Name, UID: string(database.UID), Generation: database.Generation}})
				}
				require.NoError(t, err)
				require.Len(t, observation.Databases, 1)
				actual := observation.Databases[0]
				require.True(t, actual.Found)
				require.Equal(t, string(database.UID), actual.UID)
				require.Equal(t, !deleting, actual.Applied, "a terminating provider cannot certify serving readiness")
				if deleting {
					require.Contains(t, actual.Message, "delet")
				}
			})
		}
	}
}
