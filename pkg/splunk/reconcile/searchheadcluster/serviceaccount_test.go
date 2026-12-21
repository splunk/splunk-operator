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

package searchheadcluster

import (
	"context"
	"errors"
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	configworkflow "github.com/splunk/splunk-operator/pkg/splunk/workflow/config"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type deniedServiceAccountClient struct {
	splcommon.ControllerClient
	account   types.NamespacedName
	readError error
	reached   bool
}

func (c *deniedServiceAccountClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ServiceAccount); ok && key == c.account {
		c.reached = true
		return c.readError
	}
	return c.ControllerClient.Get(ctx, key, obj, opts...)
}

// Run from TestApplySearchHeadCluster, which prepares the existing terms fixture.
func testRequestedServiceAccountReadFailure(t *testing.T) {
	for _, mode := range []string{"Classic", "Noah"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			base := spltest.NewMockClientWithNamespaces("test", "default")
			cr := &enterpriseApi.SearchHeadCluster{
				TypeMeta:   metav1.TypeMeta{APIVersion: enterpriseApi.GroupVersion.String(), Kind: "SearchHeadCluster"},
				ObjectMeta: metav1.ObjectMeta{Name: "accounts", Namespace: "test", UID: "shc-identity"},
				Spec:       enterpriseApi.SearchHeadClusterSpec{Replicas: 3},
			}
			cr.Spec.ServiceAccount = "requested"
			cr.Spec.Image = "splunk/test"
			roles := []splcommon.InstanceType{splcommon.SplunkSearchHead, splcommon.SplunkDeployer}
			if mode == "Noah" {
				cr.Spec.NoahClusterRef = &corev1.LocalObjectReference{Name: "noah"}
				base.AddObject(noahClusterForSHCTest(cr.Namespace, "noah", "noah-auth"))
				base.AddObject(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "noah-auth", Namespace: cr.Namespace},
					Data:       map[string][]byte{configworkflow.NoahAuthSecretKey: []byte(t.Name())},
				})
				roles = []splcommon.InstanceType{splcommon.SplunkSearchHead}
			}
			base.AddObject(cr)
			originals := make(map[types.NamespacedName]*appsv1.StatefulSet, len(roles))
			for _, role := range roles {
				key := types.NamespacedName{Name: splutil.GetSplunkStatefulsetName(role, cr.Name), Namespace: cr.Namespace}
				sts := &appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
					Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						ServiceAccountName: "previous",
						Containers:         []corev1.Container{{Name: "splunk", Image: cr.Spec.Image}},
					}}},
				}
				originals[key] = sts.DeepCopy()
				base.AddObject(sts)
			}
			account := types.NamespacedName{Name: cr.Spec.ServiceAccount, Namespace: cr.Namespace}
			fault := &deniedServiceAccountClient{
				ControllerClient: base,
				account:          account,
				readError:        k8serrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, account.Name, errors.New("synthetic denial")),
			}

			_, err := ApplySearchHeadCluster(ctx, fault, cr, nil, nil)

			require.True(t, fault.reached, "must reach the requested ServiceAccount GET, err=%v", err)
			require.True(t, k8serrors.IsForbidden(err), "must preserve the requested ServiceAccount error, got %v", err)
			require.ErrorContains(t, err, account.String())
			require.Equal(t, enterpriseApi.PhaseError, cr.Status.Phase)
			require.Contains(t, cr.Status.Message, account.String())
			for key, original := range originals {
				var persisted appsv1.StatefulSet
				require.NoError(t, base.Get(ctx, key, &persisted))
				require.Equal(t, original.Spec, persisted.Spec, "must not mutate StatefulSet %s after ServiceAccount lookup fails", key)
			}
		})
	}
}
