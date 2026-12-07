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

package v1

import (
	"context"
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestKVServiceServicesAPIAndSubresources(t *testing.T) {
	c := requireAPIServer(t)
	mapping, err := c.RESTMapper().RESTMapping(GroupVersion.WithKind("KVService").GroupKind(), "v1")
	require.NoError(t, err)
	require.Equal(t, GroupVersion.WithResource("kvservices"), mapping.Resource)
	_, err = c.RESTMapper().RESTMapping(enterpriseApi.GroupVersion.WithKind("KVService").GroupKind(), "v4")
	require.True(t, apimeta.IsNoMatchError(err), "the unreleased Enterprise KVService API must not remain served")

	cr := &KVService{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "services-api-", Namespace: "default"},
		Spec:       KVServiceSpec{Scheme: "http", Postgres: KVServicePostgresSpec{ClusterRef: corev1.LocalObjectReference{Name: "pg"}}},
	}
	require.NoError(t, c.Create(t.Context(), cr))
	t.Cleanup(func() { require.NoError(t, c.Delete(context.Background(), cr)) })
	cr.Status.Phase = enterpriseApi.PhaseReady
	cr.Status.Replicas = 2
	cr.Status.ReadyReplicas = 2
	cr.Status.Selector = "app=kvservice"
	require.NoError(t, c.Status().Update(t.Context(), cr))

	scale := &autoscalingv1.Scale{}
	require.NoError(t, c.SubResource("scale").Get(t.Context(), cr, scale))
	require.EqualValues(t, 2, scale.Spec.Replicas)
	require.EqualValues(t, 2, scale.Status.Replicas)
	require.Equal(t, "app=kvservice", scale.Status.Selector)
	scale.Spec.Replicas = 3
	require.NoError(t, c.SubResource("scale").Update(t.Context(), cr, client.WithSubResourceBody(scale)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cr), cr))
	require.EqualValues(t, 3, *cr.Spec.Replicas)
	require.Equal(t, enterpriseApi.PhaseReady, cr.Status.Phase)
}
