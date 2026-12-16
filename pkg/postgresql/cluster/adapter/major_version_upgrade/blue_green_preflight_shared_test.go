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

package majorupgradeadapter

import (
	"context"
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestSharedPreflightWithoutAttemptCannotAuthorizeExistingPublication(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	reads := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			reads++
			return errors.New("publication must not be consulted without an attempt")
		},
	}).Build()
	p := newPostgresSourcePreflight(c, "orders", &platformv1alpha1.PostgresCluster{})
	source := &cnpgv1.Cluster{Name: "source", Namespace: "default"}
	allowed, err := p.attemptPublication(t.Context(), source, "app", "")
	require.NoError(t, err)
	require.Empty(t, allowed)
	require.Zero(t, reads)
	_, err = p.attemptPublication(t.Context(), source, "app", "real-attempt")
	require.ErrorContains(t, err, "publication must not be consulted")
	require.Equal(t, 1, reads, "a durable attempt must inspect publication ownership")
}

func TestSharedPreflightClassifiesVerifiedFailureWithoutChangingLiveError(t *testing.T) {
	err := verifiedPrerequisiteFailure("database %q contains unsupported objects", "app")
	require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
	require.EqualError(t, err, mvutypes.ErrUpgradeFlowFailed.Error()+": database \"app\" contains unsupported objects")
	_, verified := errors.AsType[*verifiedPrerequisiteError](err)
	require.True(t, verified)
	_, verified = errors.AsType[*verifiedPrerequisiteError](mvutypes.ErrUpgradeFlowFailed)
	require.False(t, verified)
}

func TestSharedCredentialSelectionPreservesEnumerationOfIncompleteEvidence(t *testing.T) {
	selector := func(name, key string) *corev1.SecretKeySelector {
		return &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}
	}
	database := declaredDatabase{name: "app", parent: platformv1alpha1.PostgresDatabase{
		Status: platformv1alpha1.PostgresDatabaseStatus{Databases: []platformv1alpha1.DatabaseInfo{{Name: "app", AdminUserSecretRef: selector("admin", "custom"), RWUserSecretRef: selector("rw", "password")}}},
	}}
	selectors, complete := databaseCredentialSelectors(database)
	require.True(t, complete)
	require.Equal(t, "custom", selectors[0].Key)
	database.parent.Status.Databases[0].RWUserSecretRef.Key = ""
	_, complete = databaseCredentialSelectors(database)
	require.False(t, complete)
	require.Equal(t, []string{"admin", "rw", "source-superuser"}, credentialSecretNames(&cnpgv1.Cluster{Name: "source"}, []declaredDatabase{database}, ""), "live baseline enumeration remains complete even when advisory evidence is insufficient")
	database.definition.PasswordConfig = &platformv1alpha1.PasswordConfig{ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "external-admin"}, ExternalRWSecretRef: corev1.LocalObjectReference{Name: "external-rw"}}
	database.parent.Status.Databases = nil
	selectors, complete = databaseCredentialSelectors(database)
	require.True(t, complete)
	require.Len(t, selectors, 2)
	require.Equal(t, "password", selectors[0].Key)
}

func TestSharedPreflightDistinguishesUnsupportedAndUnknownSourceMajor(t *testing.T) {
	for _, tc := range []struct {
		source   string
		verified bool
	}{{"16", true}, {"0", false}, {"unknown", false}, {"", false}, {"17", false}} {
		t.Run("source="+tc.source, func(t *testing.T) {
			_, _, _, err := (&BlueGreenPreparer{}).inspectReadOnlySource(t.Context(), mvutypes.Intent{SourcePgVersion: tc.source}, nil)
			require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
			_, verified := errors.AsType[*verifiedPrerequisiteError](err)
			require.Equal(t, tc.verified, verified)
			if tc.source == "17" {
				require.ErrorContains(t, err, "source identity wiring is incomplete", "a supported major must proceed to source observation")
			}
		})
	}
}
