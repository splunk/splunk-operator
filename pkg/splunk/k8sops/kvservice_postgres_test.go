// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8sops

import (
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"
	pgdatabase "github.com/splunk/splunk-operator/pkg/postgresql/database/core"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func postgresDeploymentFixture(t *testing.T, custom bool) (*servicesApi.KVService, *platformApi.PostgresDatabase, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, enterpriseApi.AddToScheme(scheme))
	require.NoError(t, servicesApi.AddToScheme(scheme))
	require.NoError(t, platformApi.AddToScheme(scheme))
	cr := &servicesApi.KVService{
		TypeMeta:   metav1.TypeMeta{APIVersion: servicesApi.GroupVersion.String(), Kind: "KVService"},
		ObjectMeta: metav1.ObjectMeta{Name: "kv", Namespace: "test", UID: types.UID("kv-id")},
		Spec:       servicesApi.KVServiceSpec{Replicas: ptr.To(int32(1)), Postgres: servicesApi.KVServicePostgresSpec{ClusterRef: corev1.LocalObjectReference{Name: "pg"}}},
	}
	cr.Spec.Image = "kvstore/kvservice:test"
	cr.Spec.ImagePullPolicy = "IfNotPresent"
	resourceName, logicalName := "kvstore-database", "kvstore"
	if custom {
		resourceName, logicalName = "tenantdb-database", "tenantdb"
	}
	database := &platformApi.PostgresDatabase{
		ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: cr.Namespace},
		Status: platformApi.PostgresDatabaseStatus{Databases: []platformApi.DatabaseInfo{{Name: logicalName, Ready: true,
			ConfigMapRef:       &corev1.LocalObjectReference{Name: "pg-connection"},
			AdminUserSecretRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "pg-admin"}, Key: "password"},
		}}},
	}
	connection := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pg-connection", Namespace: cr.Namespace}, Data: map[string]string{
		pgconninfo.KeyClusterROEndpoint: "postgres-r.test.svc", pgconninfo.KeyPoolerROEndpoint: "postgres-pooler-ro.test.svc", pgconninfo.KeyPoolerRWEndpoint: "postgres-pooler-rw.test.svc", pgconninfo.KeyClusterRWEndpoint: "postgres-rw.test.svc", pgconninfo.KeyDefaultClusterPort: "5432", pgdatabase.ConfigMapKeyAdminUser: "kv-admin",
	}}
	admin := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pg-admin", Namespace: cr.Namespace}, Data: map[string][]byte{"password": []byte("test-db-password")}}
	if custom {
		database.Status.Databases[0].AdminUserSecretRef.Key = "owner-password"
		admin.Data = map[string][]byte{"owner-password": []byte("test-db-password")}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, database, connection, admin).Build()
	return cr, database, c
}

func TestKVServicePostgresDeploymentConfiguration(t *testing.T) {
	for _, custom := range []bool{false, true} {
		name := "default names"
		if custom {
			name = "custom names"
		}
		t.Run(name, func(t *testing.T) {
			cr, database, c := postgresDeploymentFixture(t, custom)
			deployment, err := serviceDeployment(t, c, cr, database)
			require.NoError(t, err)
			env := map[string]corev1.EnvVar{}
			for _, value := range deployment.Spec.Template.Spec.Containers[0].Env {
				env[value.Name] = value
			}
			assert.Equal(t, "true", env["KVSERVICE_SINGLE_TENANT_K8S_MODE"].Value)
			assertKVServiceHostSelectors(t, deployment.Spec.Template.Spec.Containers[0].Env, "pg-connection", pgconninfo.KeyPoolerRWEndpoint, pgconninfo.KeyPoolerROEndpoint)
			for _, name := range []string{"KVSERVICE_DB_PORT", "KVSERVICE_SINGLE_TENANT_PRIMARY_PORT", "KVSERVICE_SINGLE_TENANT_REPLICA_PORT"} {
				require.NotNil(t, env[name].ValueFrom, name)
				assert.Equal(t, pgconninfo.KeyDefaultClusterPort, env[name].ValueFrom.ConfigMapKeyRef.Key)
			}
			for _, name := range []string{"KVSERVICE_DB_ROOT_USER", "KVSERVICE_DB_SERVICE_USER"} {
				require.NotNil(t, env[name].ValueFrom, name)
				assert.Equal(t, pgdatabase.ConfigMapKeyAdminUser, env[name].ValueFrom.ConfigMapKeyRef.Key)
			}
			for _, name := range []string{"KVSERVICE_DB_PASSWORD", "KVSERVICE_DB_SERVICE_PASSWORD"} {
				assert.NotContains(t, env, name, "passwords must not enter the process environment")
			}
			assert.Equal(t, "/var/run/kvservice/service-password/password", env["KVSERVICE_CMPK_SERVICE_PASSWORD_FILE"].Value)
			require.Len(t, deployment.Spec.Template.Spec.Volumes, 1)
			volume := deployment.Spec.Template.Spec.Volumes[0]
			require.NotNil(t, volume.Secret)
			assert.Equal(t, "pg-admin", volume.Secret.SecretName)
			assert.Equal(t, []corev1.KeyToPath{{Key: database.Status.Databases[0].AdminUserSecretRef.Key, Path: "password"}}, volume.Secret.Items)
			require.NotNil(t, volume.Secret.DefaultMode)
			assert.EqualValues(t, 0440, *volume.Secret.DefaultMode)
			assert.Equal(t, []corev1.VolumeMount{{Name: volume.Name, MountPath: "/var/run/kvservice/service-password", ReadOnly: true}}, deployment.Spec.Template.Spec.Containers[0].VolumeMounts)
			assert.NotContains(t, env, "KVSERVICE_SINGLE_TENANT_PASS4_SYMM_KEY")
			assert.Len(t, deployment.Spec.Template.Annotations["enterprise.splunk.com/kvservice-postgres-config"], 64)
			for _, key := range []string{"enterprise.splunk.com/kvservice-postgres-admin-secret"} {
				value := deployment.Spec.Template.Annotations[key]
				assert.Contains(t, value, cr.Namespace+"/")
				assert.NotContains(t, value, "test-db-password")
				assert.NotContains(t, value, "test-pass4SymmKey")
			}

			dependencies, ready, err := ResolveKVServiceSystemDependencies(t.Context(), c, cr, database, database.Status.Databases[0].Name)
			require.NoError(t, err)
			require.NotNil(t, ready)
			assert.True(t, dependencies.ReadEndpointAvailable)
			require.NoError(t, c.Delete(t.Context(), database))
			snapshot, err := GetKVServiceDeploymentWithPostgresDependencies(t.Context(), c, cr, dependencies, nil)
			require.NoError(t, err, "the validated snapshot must not reread the PostgresDatabase")
			assert.Equal(t, deployment.Spec.Template, snapshot.Spec.Template)
			_, err = GetKVServiceDeploymentWithPostgresDependencies(t.Context(), c, cr, nil, nil)
			require.ErrorContains(t, err, "validated PostgreSQL dependencies are required")
		})
	}
}

func TestKVServicePostgresDependencyChangesRollDeployment(t *testing.T) {
	tests := []struct {
		name, kind, key, value string
		changedAnnotation      string
		startDirect            bool
		primary, replica       string
	}{
		{name: "pooler endpoint", kind: "config", key: pgconninfo.KeyPoolerRWEndpoint, value: "new-pooler-rw.test.svc", changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "unused direct endpoint", kind: "config", key: pgconninfo.KeyClusterRWEndpoint, value: "new-postgres-rw.test.svc"},
		{name: "replica pooler endpoint", kind: "config", key: pgconninfo.KeyPoolerROEndpoint, value: "new-pooler-ro.test.svc", changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "unused read endpoint", kind: "config", key: pgconninfo.KeyClusterROEndpoint, value: "new-postgres-r.test.svc"},
		{name: "write fallback", kind: "config", key: pgconninfo.KeyPoolerRWEndpoint, primary: pgconninfo.KeyClusterRWEndpoint, replica: pgconninfo.KeyPoolerROEndpoint, changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "read fallback", kind: "config", key: pgconninfo.KeyPoolerROEndpoint, primary: pgconninfo.KeyPoolerRWEndpoint, replica: pgconninfo.KeyClusterROEndpoint, changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "restore write pooling", startDirect: true, kind: "config", key: pgconninfo.KeyPoolerRWEndpoint, value: "postgres-pooler-rw.test.svc", primary: pgconninfo.KeyPoolerRWEndpoint, replica: pgconninfo.KeyClusterROEndpoint, changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "restore read pooling", startDirect: true, kind: "config", key: pgconninfo.KeyPoolerROEndpoint, value: "postgres-pooler-ro.test.svc", primary: pgconninfo.KeyClusterRWEndpoint, replica: pgconninfo.KeyPoolerROEndpoint, changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "empty pooler leaves direct route unchanged", startDirect: true, kind: "config", key: pgconninfo.KeyPoolerRWEndpoint},
		{name: "port", kind: "config", key: pgconninfo.KeyDefaultClusterPort, value: "6432", changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "username", kind: "config", key: pgdatabase.ConfigMapKeyAdminUser, value: "new-admin", changedAnnotation: "enterprise.splunk.com/kvservice-postgres-config"},
		{name: "database password", kind: "admin", key: "password", value: "new-password", changedAnnotation: "enterprise.splunk.com/kvservice-postgres-admin-secret"},
		{name: "unrelated ConfigMap key", kind: "config", key: "unrelated", value: "ignored"},
		{name: "unrelated admin key changes revision", kind: "admin", key: "unrelated", value: "ignored", changedAnnotation: "enterprise.splunk.com/kvservice-postgres-admin-secret"},
		{name: "ConfigMap insertion order", kind: "reorder"},
		{name: "ConfigMap metadata", kind: "metadata"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr, database, c := postgresDeploymentFixture(t, false)
			if tt.startDirect {
				cm := &corev1.ConfigMap{}
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: cr.Namespace, Name: "pg-connection"}, cm))
				delete(cm.Data, pgconninfo.KeyPoolerRWEndpoint)
				delete(cm.Data, pgconninfo.KeyPoolerROEndpoint)
				require.NoError(t, c.Update(t.Context(), cm))
			}
			original, err := serviceDeployment(t, c, cr, database)
			require.NoError(t, err)
			initialAnnotations := original.Spec.Template.DeepCopy().Annotations
			_, err = ApplyDeployment(t.Context(), c, original)
			require.NoError(t, err)
			stored := &appsv1.Deployment{}
			key := types.NamespacedName{Namespace: cr.Namespace, Name: original.Name}
			require.NoError(t, c.Get(t.Context(), key, stored))
			version := stored.ResourceVersion
			if tt.kind == "admin" {
				name := "pg-admin"

				secret := &corev1.Secret{}
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: cr.Namespace, Name: name}, secret))
				secret.Data[tt.key] = []byte(tt.value)
				require.NoError(t, c.Update(t.Context(), secret))
			} else {
				cm := &corev1.ConfigMap{}
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: cr.Namespace, Name: "pg-connection"}, cm))
				switch tt.kind {
				case "config":
					cm.Data[tt.key] = tt.value
				case "reorder":
					cm.Data = map[string]string{pgconninfo.KeyClusterROEndpoint: cm.Data[pgconninfo.KeyClusterROEndpoint], pgconninfo.KeyPoolerROEndpoint: cm.Data[pgconninfo.KeyPoolerROEndpoint], pgconninfo.KeyPoolerRWEndpoint: cm.Data[pgconninfo.KeyPoolerRWEndpoint], pgdatabase.ConfigMapKeyAdminUser: cm.Data[pgdatabase.ConfigMapKeyAdminUser], pgconninfo.KeyDefaultClusterPort: cm.Data[pgconninfo.KeyDefaultClusterPort], pgconninfo.KeyClusterRWEndpoint: cm.Data[pgconninfo.KeyClusterRWEndpoint]}
				case "metadata":
					cm.Annotations = map[string]string{"note": "changed"}
				}
				require.NoError(t, c.Update(t.Context(), cm))
			}
			desired, err := serviceDeployment(t, c, cr, database)
			require.NoError(t, err)
			for annotation, value := range initialAnnotations {
				if annotation == tt.changedAnnotation {
					assert.NotEqual(t, value, desired.Spec.Template.Annotations[annotation])
				} else {
					assert.Equal(t, value, desired.Spec.Template.Annotations[annotation], annotation)
				}
			}
			phase, err := ApplyDeployment(t.Context(), c, desired)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, stored))
			primary, replica := tt.primary, tt.replica
			if primary == "" {
				primary, replica = pgconninfo.KeyPoolerRWEndpoint, pgconninfo.KeyPoolerROEndpoint
				if tt.startDirect {
					primary, replica = pgconninfo.KeyClusterRWEndpoint, pgconninfo.KeyClusterROEndpoint
				}
			}
			assertKVServiceHostSelectors(t, stored.Spec.Template.Spec.Containers[0].Env, "pg-connection", primary, replica)
			if tt.changedAnnotation != "" {
				assert.Equal(t, enterpriseApi.PhaseUpdating, phase)
				assert.NotEqual(t, version, stored.ResourceVersion)
			} else {
				assert.Equal(t, version, stored.ResourceVersion, "unrelated changes must not roll the workload")
			}
		})
	}
}

func TestKVServicePostgresDependencyReadinessAndReadErrors(t *testing.T) {
	for _, scope := range []string{"system", "tenant"} {
		resolve := ResolveKVServiceSystemDependencies
		if scope == "tenant" {
			resolve = ResolveKVServiceTenantDependencies
		}
		for _, name := range []string{"no database info", "not ready", "no ConfigMap reference", "no Secret reference", "missing ConfigMap", "missing admin Secret"} {
			t.Run(scope+"/"+name, func(t *testing.T) {
				cr, database, c := postgresDeploymentFixture(t, false)
				switch name {
				case "no database info":
					database.Status.Databases = nil
				case "not ready":
					database.Status.Databases[0].Ready = false
				case "no ConfigMap reference":
					database.Status.Databases[0].ConfigMapRef = nil
				case "no Secret reference":
					database.Status.Databases[0].AdminUserSecretRef = nil
				case "missing ConfigMap":
					require.NoError(t, c.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pg-connection", Namespace: cr.Namespace}}))
				case "missing admin Secret":
					require.NoError(t, c.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pg-admin", Namespace: cr.Namespace}}))

				}
				dependencies, ready, err := resolve(t.Context(), c, cr, database, "kvstore")
				assert.Nil(t, dependencies)
				assert.Nil(t, ready)
				if name == "missing ConfigMap" || name == "missing admin Secret" {
					require.ErrorContains(t, err, "resolve "+scope+" database connection for \"kvstore\"")
					assert.True(t, apierrors.IsNotFound(err), "wrapped errors must preserve Kubernetes error classification")
				} else {
					require.NoError(t, err)
				}

			})
		}
	}
}

func serviceDeployment(t *testing.T, c client.Client, cr *servicesApi.KVService, database *platformApi.PostgresDatabase) (*appsv1.Deployment, error) {
	t.Helper()
	snapshot, info, err := ResolveKVServiceSystemDependencies(t.Context(), c, cr, database, database.Status.Databases[0].Name)
	require.NoError(t, err)
	require.NotNil(t, info)
	return GetKVServiceDeploymentWithPostgresDependencies(t.Context(), c, cr, snapshot, nil)
}

func TestKVServicePostgresEndpointFallback(t *testing.T) {
	for _, tt := range []struct {
		name, primary, replica, wantError string
		changes                           map[string]string
		remove                            []string
	}{
		{name: "missing write pooler", remove: []string{pgconninfo.KeyPoolerRWEndpoint}, primary: pgconninfo.KeyClusterRWEndpoint, replica: pgconninfo.KeyPoolerROEndpoint},
		{name: "empty write pooler", changes: map[string]string{pgconninfo.KeyPoolerRWEndpoint: ""}, primary: pgconninfo.KeyClusterRWEndpoint, replica: pgconninfo.KeyPoolerROEndpoint},
		{name: "missing read pooler", remove: []string{pgconninfo.KeyPoolerROEndpoint}, primary: pgconninfo.KeyPoolerRWEndpoint, replica: pgconninfo.KeyClusterROEndpoint},
		{name: "empty read pooler", changes: map[string]string{pgconninfo.KeyPoolerROEndpoint: ""}, primary: pgconninfo.KeyPoolerRWEndpoint, replica: pgconninfo.KeyClusterROEndpoint},
		{name: "both poolers missing", remove: []string{pgconninfo.KeyPoolerRWEndpoint, pgconninfo.KeyPoolerROEndpoint}, primary: pgconninfo.KeyClusterRWEndpoint, replica: pgconninfo.KeyClusterROEndpoint},
		{name: "both poolers empty", changes: map[string]string{pgconninfo.KeyPoolerRWEndpoint: "", pgconninfo.KeyPoolerROEndpoint: ""}, primary: pgconninfo.KeyClusterRWEndpoint, replica: pgconninfo.KeyClusterROEndpoint},
		{name: "unused direct hosts missing", remove: []string{pgconninfo.KeyClusterRWEndpoint, pgconninfo.KeyClusterROEndpoint}, primary: pgconninfo.KeyPoolerRWEndpoint, replica: pgconninfo.KeyPoolerROEndpoint},
		{name: "no write host", changes: map[string]string{pgconninfo.KeyPoolerRWEndpoint: "", pgconninfo.KeyClusterRWEndpoint: ""}, wantError: pgconninfo.KeyClusterRWEndpoint},
		{name: "read hosts empty", changes: map[string]string{pgconninfo.KeyPoolerROEndpoint: "", pgconninfo.KeyClusterROEndpoint: ""}, primary: pgconninfo.KeyPoolerRWEndpoint},
		{name: "read hosts absent", remove: []string{pgconninfo.KeyPoolerROEndpoint, pgconninfo.KeyClusterROEndpoint}, primary: pgconninfo.KeyPoolerRWEndpoint},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr, database, c := postgresDeploymentFixture(t, false)
			cm := &corev1.ConfigMap{}
			require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: cr.Namespace, Name: "pg-connection"}, cm))
			for key, value := range tt.changes {
				cm.Data[key] = value
			}
			for _, key := range tt.remove {
				delete(cm.Data, key)
			}
			require.NoError(t, c.Update(t.Context(), cm))
			dependencies, info, err := ResolveKVServiceSystemDependencies(t.Context(), c, cr, database, "kvstore")
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Nil(t, dependencies)
				require.Nil(t, info)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, info)
			assert.Equal(t, tt.replica != "", dependencies.ReadEndpointAvailable)
			assertKVServiceHostSelectors(t, dependencies.Environment, "pg-connection", tt.primary, tt.replica)

		})
	}
}

func assertKVServiceHostSelectors(t *testing.T, environment []corev1.EnvVar, configMap, primary, replica string) {
	t.Helper()
	variables := make(map[string]corev1.EnvVar, len(environment))
	for _, env := range environment {
		variables[env.Name] = env
	}
	for name, key := range map[string]string{
		"KVSERVICE_DB_HOST":                    primary,
		"KVSERVICE_SINGLE_TENANT_PRIMARY_HOST": primary,
		"KVSERVICE_SINGLE_TENANT_REPLICA_HOST": replica,
	} {
		if key == "" {
			require.NotContains(t, variables, name)
			continue
		}
		require.Contains(t, variables, name)
		env := variables[name]
		require.NotNil(t, env.ValueFrom, name)
		assert.Empty(t, env.Value, name)
		assert.Equal(t, &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: configMap}, Key: key}, env.ValueFrom.ConfigMapKeyRef, name)
	}
	if replica == "" {
		assert.NotContains(t, variables, "KVSERVICE_SINGLE_TENANT_REPLICA_PORT")
	}
}
