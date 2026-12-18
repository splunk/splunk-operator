// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package searchheadcluster

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	"github.com/splunk/splunk-operator/pkg/splunk/resources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type peerRevisionTestManager struct {
	k8sops.DefaultStatefulSetPodManager
	prepared, finished []int32
}

func (m *peerRevisionTestManager) PrepareRecycle(_ context.Context, ordinal int32) (bool, error) {
	m.prepared = append(m.prepared, ordinal)
	return true, nil
}

func (m *peerRevisionTestManager) FinishRecycle(_ context.Context, ordinal int32) (bool, error) {
	m.finished = append(m.finished, ordinal)
	return true, nil
}

func TestNoahSearchHeadPeerListRollout(t *testing.T) {
	const (
		target  = "target"
		peer3   = "three-peers"
		peer4   = "four-peers"
		peer5   = "five-peers"
		old     = "old-image"
		missing = "missing"
	)
	for _, tc := range []struct {
		name          string
		podRevs       []string
		unobserved    bool
		override      bool
		additionalEnv []corev1.EnvVar
		changeEnv     bool
		wantPhase     enterpriseApi.Phase
		prepared      []int32
		finished      []int32
	}{
		{
			name: "scale up keeps retained pods after generated peer list and environment order change", podRevs: []string{peer3, peer3, peer3, target},
			wantPhase: enterpriseApi.PhaseReady, finished: []int32{3, 2, 1, 0},
		},
		{
			name: "scale up preserves environment order with references", podRevs: []string{peer3, peer3, peer3, target},
			additionalEnv: []corev1.EnvVar{{Name: "SPLUNK_DEPENDENT", Value: "$(SPLUNK_HOME)/etc"}},
			wantPhase:     enterpriseApi.PhaseUpdating, prepared: []int32{2}, finished: []int32{3},
		},
		{
			name: "scale up preserves environment order with duplicate names", podRevs: []string{peer3, peer3, peer3, target},
			additionalEnv: []corev1.EnvVar{{Name: "SPLUNK_HOME", Value: "/other/splunk"}},
			wantPhase:     enterpriseApi.PhaseUpdating, prepared: []int32{2}, finished: []int32{3},
		},
		{
			name: "scale up preserves changes to other environment values", podRevs: []string{peer3, peer3, peer3, target},
			changeEnv: true, wantPhase: enterpriseApi.PhaseUpdating, prepared: []int32{2}, finished: []int32{3},
		},
		{
			name: "scale down keeps surviving pods after several peer changes", podRevs: []string{peer4, peer5, target},
			wantPhase: enterpriseApi.PhaseReady, finished: []int32{2, 1, 0},
		},
		{
			name: "substantive rollout in progress still recycles old image", podRevs: []string{old, peer4, peer5},
			wantPhase: enterpriseApi.PhaseUpdating, prepared: []int32{0}, finished: []int32{2, 1},
		},
		{
			name: "unreadable revision cannot authorize a recycle", podRevs: []string{target, target, missing},
			wantPhase: enterpriseApi.PhaseError,
		},
		{
			name: "waits for the update revision of the latest generation", podRevs: []string{target, target, target},
			unobserved: true, wantPhase: enterpriseApi.PhaseUpdating,
		},
		{
			name: "an explicit peer list keeps normal revision matching", podRevs: []string{target, target, peer4},
			override: true, wantPhase: enterpriseApi.PhaseUpdating, prepared: []int32{2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replicas := int32(len(tc.podRevs))
			cr := &enterpriseApi.SearchHeadCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "test"}}
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "splunk-example-search-head", Namespace: cr.Namespace, UID: "search-head-sts", Generation: 9},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: replicas, ObservedGeneration: 9, UpdateRevision: target,
				},
			}
			if tc.unobserved {
				sts.Status.ObservedGeneration--
			}
			objects := []client.Object{sts}
			for name, revision := range map[string]struct {
				replicas int32
				image    string
			}{
				target: {replicas, "updated"},
				peer3:  {3, "updated"},
				peer4:  {4, "updated"},
				peer5:  {5, "updated"},
				old:    {4, "old"},
			} {
				current := cr.DeepCopy()
				current.Spec.Replicas = revision.replicas
				env := resources.GetSearchHeadExtraEnv(current, current.Spec.Replicas)
				home := "/opt/splunk"
				if tc.changeEnv && name == peer3 {
					home = "/other/splunk"
				}
				env = append(env,
					corev1.EnvVar{Name: "SPLUNK_HOME", Value: home},
					corev1.EnvVar{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
					}},
				)
				env = append(env, tc.additionalEnv...)
				// The live scale-up started on an unsorted revision. The
				// StatefulSet update sorted the new revision by variable name.
				if name != peer3 {
					slices.SortStableFunc(env, func(a, b corev1.EnvVar) int {
						return strings.Compare(a.Name, b.Name)
					})
				}
				raw, err := json.Marshal(map[string]any{
					"spec": map[string]any{
						"template": map[string]any{
							"$patch": "replace",
							"spec": map[string]any{
								"containers": []corev1.Container{{Name: "splunk", Image: revision.image, Env: env}},
							},
						},
					},
				})
				require.NoError(t, err)
				objects = append(objects, &appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Name: name, Namespace: sts.Namespace,
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
					},
					Data: runtime.RawExtension{Raw: raw},
				})
			}
			for n, revision := range tc.podRevs {
				name := fmt.Sprintf("%s-%d", sts.Name, n)
				objects = append(objects, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: sts.Namespace,
						UID:       types.UID(name),
						Labels:    map[string]string{appsv1.StatefulSetRevisionLabel: revision},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
					},
				})
			}
			if tc.override {
				cr.Spec.ExtraEnv = resources.GetSearchHeadExtraEnv(cr, replicas)[:1]
			}

			c := fake.NewClientBuilder().WithObjects(objects...).Build()
			mgr := &peerRevisionTestManager{}
			phase, err := k8sops.UpdateStatefulSetPodsWithRevisionMatcher(t.Context(), c, sts.DeepCopy(), mgr, replicas, noahSearchHeadRevisionMatcher(c, cr))
			if tc.wantPhase == enterpriseApi.PhaseError {
				assert.ErrorContains(t, err, missing)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.wantPhase, phase)
			assert.Equal(t, tc.prepared, mgr.prepared)
			assert.Equal(t, tc.finished, mgr.finished)
			for n := range tc.podRevs {
				key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, n)}
				err := c.Get(t.Context(), key, &corev1.Pod{})
				if slices.Contains(tc.prepared, int32(n)) {
					assert.True(t, apierrors.IsNotFound(err), "%s should be deleted, got %v", key, err)
				} else {
					assert.NoError(t, err, "%s should be kept", key)
				}
			}
		})
	}
}
