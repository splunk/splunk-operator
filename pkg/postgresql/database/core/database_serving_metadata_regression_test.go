// Copyright (c) 2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package core

import (
	"context"
	"maps"
	"testing"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTerminalServingConfigMapRequiresCurrentMetadata(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(map[string]string)
		valid  bool
	}{
		{name: "valid", valid: true},
		{name: "unrelated data", valid: true, change: func(data map[string]string) { data["EXTRA"] = "retained" }},
		{name: "wrong database", change: func(data map[string]string) { data[ConfigMapKeyDatabaseName] = "payments" }},
		{name: "missing database", change: func(data map[string]string) { delete(data, ConfigMapKeyDatabaseName) }},
		{name: "wrong admin", change: func(data map[string]string) { data[ConfigMapKeyAdminUser] = "payments_admin" }},
		{name: "missing rw role", change: func(data map[string]string) { delete(data, ConfigMapKeyRWUser) }},
		{name: "wrong rw endpoint", change: func(data map[string]string) { data[pgconninfo.KeyClusterRWEndpoint] = "other.dbs.svc.cluster.local" }},
		{name: "missing read endpoint", change: func(data map[string]string) { delete(data, pgconninfo.KeyClusterREndpoint) }},
		{name: "wrong port", change: func(data map[string]string) { data[pgconninfo.KeyDefaultClusterPort] = "6432" }},
		{name: "unexpected pooler", change: func(data map[string]string) { data[pgconninfo.KeyPoolerRWEndpoint] = "other.dbs.svc.cluster.local" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, rc, db := terminalDependencyFixture(t, false, false)
			original := db.Status.DeepCopy()
			row := db.Status.Databases[1]
			config := new(corev1.ConfigMap)
			key := client.ObjectKey{Namespace: db.Namespace, Name: row.ConfigMapRef.Name}
			require.NoError(t, base.Get(t.Context(), key, config))
			correct := maps.Clone(config.Data)
			require.NoError(t, base.Delete(t.Context(), config))
			config.ResourceVersion, config.UID = "", ""
			if test.change != nil {
				test.change(config.Data)
			}
			require.NoError(t, base.Create(t.Context(), config))
			require.Equal(t, db.UID, config.OwnerReferences[0].UID, "reproduce a replacement that still has the correct controller owner")

			valid, publications := test.valid, 0
			probe := &terminalInspectOnlyProvisioner{DatabaseProvisioner: testDatabaseProvisioner(base, rc.Scheme)}
			rc.DatabaseProvisioner = probe
			rc.Client = interceptor.NewClient(base, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Fatal("terminal observation must not recreate the bundle")
					return nil
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					t.Fatal("terminal observation must not repair connection metadata")
					return nil
				},
				SubResourceUpdate: func(ctx context.Context, next client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if current, ok := object.(*platformApi.PostgresDatabase); ok {
						publications++
						require.True(t, current.Status.Databases[0].Ready, "a corrupt sibling bundle must not block the verified database")
						require.Equal(t, valid, current.Status.Databases[1].Ready)
						require.Equal(t, row.DatabaseUID, current.Status.Databases[1].DatabaseUID, "metadata loss is not evidence of SQL destruction")
						require.Equal(t, original.ReconcileFailureType, current.Status.ReconcileFailureType)
					}
					return next.SubResource(name).Update(ctx, object, opts...)
				},
			})
			run := func() {
				t.Helper()
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				result, err := PostgresDatabaseService(t.Context(), rc, db, forbidTerminalGrants(t))
				require.NoError(t, err)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(db), db))
				require.Equal(t, valid, db.Status.Databases[1].Ready)
				require.Equal(t, row.DatabaseUID, db.Status.Databases[1].DatabaseUID)
				require.Equal(t, original.Databases[0], db.Status.Databases[0])
				require.True(t, hasCurrentReconcileFailure(db))
				require.Equal(t, *original.Phase, *db.Status.Phase)
				if valid {
					require.Zero(t, result.RequeueAfter)
				} else {
					require.Positive(t, result.RequeueAfter, "an owned bundle repaired without a watch event needs a bounded retry")
				}
			}
			run()
			first := publications
			run()
			require.Equal(t, first, publications, "repeated identical metadata must not churn status")
			if !test.valid {
				require.Positive(t, publications, "the negative readiness must be persisted")
				require.NoError(t, base.Get(t.Context(), key, config))
				require.NotEqual(t, correct, config.Data, "terminal mode must leave the bad bundle untouched")
				config.Data = correct
				require.NoError(t, base.Update(t.Context(), config))
				valid = true
				run()
				require.Greater(t, publications, first, "repair must publish the serving recovery")
				recovered := publications
				run()
				require.Equal(t, recovered, publications)
			}
			require.Zero(t, probe.applyCalls)
			require.Zero(t, probe.observeCalls)
		})
	}
}
