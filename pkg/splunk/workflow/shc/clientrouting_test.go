// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package shc

import (
	"context"
	"testing"
	"time"

	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestClientRoutingAdoptsAndWaitsForWithdrawalBeforeDetention(t *testing.T) {
	ctx := context.Background()
	cr := newTestSHCCR("", 0, 0)
	cr.Status.Captain = "other-member"
	cr.Status.CaptainStableSince = time.Now().Unix() - captainStabilizationSeconds
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-test-shc-search-head", Namespace: cr.Namespace, UID: "sts-uid"},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: cr.Status.Members[0].Name, Namespace: cr.Namespace, UID: "old-sh",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-test-shc-search-head-service", Namespace: cr.Namespace},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"role": "search-head"}},
	}
	endpoints := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "current-endpoints", Namespace: cr.Namespace,
			Labels: map[string]string{discoveryv1.LabelServiceName: svc.Name},
		},
		Endpoints: []discoveryv1.Endpoint{{TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: pod.Name, UID: pod.UID}}},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	liveClient := newFakeClientBuilder(scheme).WithObjects(pod, svc, endpoints).Build()
	var cachedPod *corev1.Pod
	mgr := &PodManager{
		CR: cr,
		Client: interceptor.NewClient(liveClient, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if found, ok := obj.(*corev1.Pod); ok && cachedPod != nil && key == client.ObjectKeyFromObject(cachedPod) {
					cachedPod.DeepCopyInto(found)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}),
		clientRoutingStatefulSet: sts,
		clientRoutingPodUID:      map[string]types.UID{pod.Name: pod.UID},
		ClientRouting: &ClientRouting{
			Service:              svc,
			ApplyService:         k8sops.ApplyService,
			PatchPodLabel:        k8sops.PatchPodLabel,
			PatchServiceSelector: k8sops.PatchServiceSelector,
		},
	}

	adopted, err := mgr.reconcileClientRouting(ctx, sts)
	require.NoError(t, err)
	require.False(t, adopted, "the existing service must remain available until healthy members are observed")
	require.NoError(t, liveClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	unlabeledPod := pod.DeepCopy()

	cr.Status.Members[0].Status = "Up"
	adopted, err = mgr.reconcileClientRouting(ctx, sts)
	require.NoError(t, err)
	require.True(t, adopted)
	current := &corev1.Service{}
	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(svc), current))
	require.Equal(t, map[string]string{"role": "search-head", ClientServingLabel: clientServing}, current.Spec.Selector)
	serviceVersion := current.ResourceVersion
	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, clientServing, pod.Labels[ClientServingLabel])

	// The API has enrolled this member, but the controller cache can still
	// return the Pod from before that label write for the rest of this reconcile.
	cachedPod = unlabeledPod
	recovered, err := mgr.FinishRecycle(ctx, 0)
	require.NoError(t, err)
	require.False(t, recovered, "wait until the serving label is visible")
	ready, err := mgr.PrepareRecycle(ctx, 0)
	require.NoError(t, err)
	require.False(t, ready, "wait until enrollment is visible before withdrawing the member")
	cachedPod = nil

	// A member that was already detained also gets its first withdrawal label
	// from routing reconciliation. The recycle must wait for that write too.
	servingPod := pod.DeepCopy()
	cr.Status.Members[0].Status = "ManualDetention"
	_, err = mgr.reconcileClientRouting(ctx, sts)
	require.NoError(t, err)
	cachedPod = servingPod
	ready, err = mgr.PrepareRecycle(ctx, 0)
	require.NoError(t, err)
	require.False(t, ready)
	cachedPod = nil
	cr.Status.Members[0].Status = "Up"
	recovered, err = mgr.FinishRecycle(ctx, 0)
	require.NoError(t, err)
	require.True(t, recovered, "a formerly detained member rejoins the client Service")

	// No Splunk client is configured. Neither reconcile may call Splunk
	// while Kubernetes still advertises the selected member.
	for range 2 {
		ready, err := mgr.PrepareRecycle(ctx, 0)
		require.NoError(t, err)
		require.False(t, ready)
	}
	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, clientWithdrawn, pod.Labels[ClientServingLabel])
	require.True(t, podReady(pod))

	_, err = mgr.reconcileClientRouting(ctx, sts)
	require.NoError(t, err)
	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(svc), current))
	require.Equal(t, serviceVersion, current.ResourceVersion, "the configured Service needs no patch")
	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, clientWithdrawn, pod.Labels[ClientServingLabel], "Up while waiting must preserve withdrawal")

	cr.Status.Members[0].Status = "ManualDetention"
	drained, err := mgr.PrepareRecycle(ctx, 0)
	require.NoError(t, err)
	require.False(t, drained, "an already detained member must still wait for endpoint removal")

	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(endpoints), endpoints))
	endpoints.Endpoints = nil
	require.NoError(t, mgr.Client.Update(ctx, endpoints))
	withdrawn, err := mgr.withdrawClientEndpoint(ctx, pod)
	require.NoError(t, err)
	require.True(t, withdrawn)

	cr.Status.Members[0].Status = "Up"
	mgr.clientRoutingPodUID[pod.Name] = "previous-pod"
	recovered, err = mgr.FinishRecycle(ctx, 0)
	require.NoError(t, err)
	require.False(t, recovered, "an Up observation from a different Pod cannot restore the endpoint")

	mgr.clientRoutingPodUID[pod.Name] = pod.UID
	recovered, err = mgr.FinishRecycle(ctx, 0)
	require.NoError(t, err)
	require.True(t, recovered)
	require.NoError(t, mgr.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, clientServing, pod.Labels[ClientServingLabel])
}

func TestClientRoutingContinuesInFlightRecycleAfterCaptainChanges(t *testing.T) {
	cr := threeMemberSHCCR([3]struct{ podRevision, status string }{
		{"old", "Up"}, {"old", "Up"}, {"old", "Up"},
	})
	cr.Status.Captain = cr.Status.Members[1].Name
	mgr := &PodManager{CR: cr, clientWithdrawnMember: cr.Status.Members[1].Name}
	deferOther, err := mgr.DeferRecycle(context.Background(), 2, "current")
	require.NoError(t, err)
	require.True(t, deferOther)
	deferDraining, err := mgr.DeferRecycle(context.Background(), 1, "current")
	require.NoError(t, err)
	require.False(t, deferDraining)
}
