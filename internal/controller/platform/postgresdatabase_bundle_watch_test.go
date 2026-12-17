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

package controller

import (
	"testing"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPublishedDatabaseBundleMapping(t *testing.T) {
	makeDatabase := func(name, namespace string, rows ...platformApi.DatabaseInfo) *platformApi.PostgresDatabase {
		return &platformApi.PostgresDatabase{Name: name, Namespace: namespace, Status: platformApi.PostgresDatabaseStatus{Databases: rows}}
	}
	row := platformApi.DatabaseInfo{
		Name: "app", Ready: false,
		AdminUserSecretRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "shared"}},
		RWUserSecretRef:    &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "shared"}},
		ConfigMapRef:       &corev1.LocalObjectReference{Name: "shared"},
	}
	one := makeDatabase("one", "ns", row, row)
	two := makeDatabase("two", "ns", platformApi.DatabaseInfo{ConfigMapRef: &corev1.LocalObjectReference{Name: "shared"}})
	other := makeDatabase("other", "elsewhere", row)
	empty := makeDatabase("empty", "ns", platformApi.DatabaseInfo{AdminUserSecretRef: new(corev1.SecretKeySelector), ConfigMapRef: new(corev1.LocalObjectReference)})
	require.Equal(t, []string{"Secret/shared", "ConfigMap/shared"}, extractPublishedDatabaseBundle(one), "unready rows retain deduplicated, type-specific repair routes")
	require.Empty(t, extractPublishedDatabaseBundle(empty))
	require.Nil(t, extractPublishedDatabaseBundle(new(corev1.Secret)))
	require.Nil(t, extractPublishedDatabaseBundle((*platformApi.PostgresDatabase)(nil)))

	base := fake.NewClientBuilder().WithScheme(newDatabaseWatchScheme(t)).
		WithStatusSubresource(one).WithObjects(one, two, other, empty).
		WithIndex(&platformApi.PostgresDatabase{}, indexPublishedDatabaseBundle, extractPublishedDatabaseBundle).Build()
	r := &PostgresDatabaseReconciler{Client: base}
	expectParents := func(object client.Object, names ...string) {
		t.Helper()
		var got []types.NamespacedName
		for _, request := range r.enqueuePostgresDatabasesForPublishedBundle(t.Context(), object) {
			got = append(got, request.NamespacedName)
		}
		var want []types.NamespacedName
		for _, name := range names {
			want = append(want, types.NamespacedName{Namespace: "ns", Name: name})
		}
		require.ElementsMatch(t, want, got)
	}
	expectParents(&corev1.Secret{Name: "shared", Namespace: "ns"}, "one")
	expectParents(&corev1.ConfigMap{Name: "shared", Namespace: "ns"}, "one", "two")
	expectParents(&corev1.Secret{Name: "unrelated", Namespace: "ns"})
	expectParents(&corev1.Secret{Name: "shared", Namespace: "unrelated"})
	expectParents(&corev1.Secret{Name: "shared"})
	expectParents(&corev1.Secret{Namespace: "ns"})
	expectParents(new(corev1.Namespace))
	expectParents((*corev1.Secret)(nil))
	expectParents((*corev1.ConfigMap)(nil))
	expectParents(nil)
	ownedElsewhere := &corev1.Secret{Name: "shared", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{APIVersion: platformApi.GroupVersion.String(), Kind: "PostgresDatabase", Name: "another-owner", UID: "another-uid", Controller: new(true)}}}
	expectParents(ownedElsewhere, "one")

	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(one), one))
	for i := range one.Status.Databases {
		one.Status.Databases[i].AdminUserSecretRef.Name = "replacement"
		one.Status.Databases[i].RWUserSecretRef.Name = "replacement"
	}
	require.NoError(t, base.Status().Update(t.Context(), one))
	expectParents(&corev1.Secret{Name: "shared", Namespace: "ns"})
	expectParents(&corev1.Secret{Name: "replacement", Namespace: "ns"}, "one")
	expectParents(&corev1.ConfigMap{Name: "shared", Namespace: "ns"}, "one", "two")

	withoutIndex := fake.NewClientBuilder().WithScheme(newDatabaseWatchScheme(t)).WithObjects(one).Build()
	missing := &PostgresDatabaseReconciler{Client: withoutIndex}
	require.Empty(t, missing.enqueuePostgresDatabasesForPublishedBundle(t.Context(), &corev1.Secret{Name: "replacement", Namespace: "ns"}), "a missing cache index is not a reason for an unbounded fallback scan")
}
