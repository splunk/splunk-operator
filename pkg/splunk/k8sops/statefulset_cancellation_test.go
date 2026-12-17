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

package k8sops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
)

type recycleCallbackPodManager struct {
	DefaultStatefulSetPodManager
	prepareRecycle func(context.Context, int32) (bool, error)
}

func (m *recycleCallbackPodManager) PrepareRecycle(ctx context.Context, ordinal int32) (bool, error) {
	return m.prepareRecycle(ctx, ordinal)
}

type recycleDeleteClient struct {
	*spltest.MockClient
	deleteOptions client.DeleteOptions
}

func (c *recycleDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.deleteOptions.ApplyOptions(opts)
	return c.MockClient.Delete(ctx, obj, opts...)
}

func TestUpdateStatefulSetPodsHonorsCancellationAfterPrepareRecycle(t *testing.T) {
	for _, cancelAfterPrepare := range []bool{true, false} {
		name := "live parent"
		if cancelAfterPrepare {
			name = "canceled during preparation"
		}
		t.Run(name, func(t *testing.T) {
			replicas := int32(1)
			statefulSet := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
				Status:     appsv1.StatefulSetStatus{ReadyReplicas: replicas, UpdateRevision: "v1"},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "splunk-stack1-0", Namespace: "test", UID: "pod-uid", ResourceVersion: "42",
					Labels: map[string]string{ControllerRevisionHashLabel: "v0"},
				},
				Status: corev1.PodStatus{
					Phase:             corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			prepared := false
			mgr := &recycleCallbackPodManager{prepareRecycle: func(gotCtx context.Context, ordinal int32) (bool, error) {
				require.Same(t, ctx, gotCtx)
				require.Equal(t, int32(0), ordinal)
				prepared = true
				if cancelAfterPrepare {
					cancel()
				}
				return true, nil
			}}
			c := &recycleDeleteClient{MockClient: spltest.NewMockClient()}
			c.AddObjects([]client.Object{statefulSet, pod})

			phase, err := UpdateStatefulSetPods(ctx, c, statefulSet, mgr, replicas)
			require.True(t, prepared)
			if cancelAfterPrepare {
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, enterpriseApi.PhaseError, phase)
				require.Empty(t, c.Calls["Delete"])
				return
			}
			require.NoError(t, err)
			require.Equal(t, enterpriseApi.PhaseUpdating, phase)
			require.Len(t, c.Calls["Delete"], 1)
			require.Same(t, ctx, c.Calls["Delete"][0].CTX)
			require.Equal(t, pod.Name, c.Calls["Delete"][0].Obj.GetName())
			require.Equal(t, pod.Namespace, c.Calls["Delete"][0].Obj.GetNamespace())
			require.NotNil(t, c.deleteOptions.Preconditions)
			require.Equal(t, &pod.UID, c.deleteOptions.Preconditions.UID)
			require.Equal(t, &pod.ResourceVersion, c.deleteOptions.Preconditions.ResourceVersion)
		})
	}
}
