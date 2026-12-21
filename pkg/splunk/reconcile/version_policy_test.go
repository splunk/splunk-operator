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

package reconcile

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	"github.com/splunk/splunk-operator/pkg/splunk/validation/versionpolicy"
)

func TestVersionPolicyOutcomes(t *testing.T) {
	lookupErr := errors.New("internal timeout detail")
	for _, tc := range []struct {
		name      string
		decision  splcommon.VersionPolicyResult
		err       error
		condition metav1.ConditionStatus
	}{
		{name: "allow", decision: splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}},
		{name: "block", decision: splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyBlock, Reason: enterpriseApi.ReasonKVMigrationIncomplete, Message: "Complete KV migration first."}, condition: metav1.ConditionFalse},
		{name: "evaluation error", err: lookupErr, condition: metav1.ConditionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := &enterpriseApi.Standalone{
				TypeMeta:   metav1.TypeMeta{APIVersion: enterpriseApi.GroupVersion.String(), Kind: "Standalone"},
				ObjectMeta: metav1.ObjectMeta{Namespace: versionPolicyTestNamespace, Name: "stack", Generation: 3},
			}
			sts := versionPolicyTestStatefulSet(splcommon.SplunkStandalone, cr.Name, "registry.example:5000/splunk:10.9")
			// Inject a sidecar first to ensure only the Splunk container is read.
			sts.Spec.Template.Spec.Containers = append([]corev1.Container{{Name: "sidecar", Image: "example/sidecar:1.0.0"}}, sts.Spec.Template.Spec.Containers...)
			c := newVersionPolicyTestClient(t, interceptor.Funcs{}, sts)
			candidate := cr.DeepCopy()
			candidate.Spec.Image = "registry.example:5000/splunk:10.12.0"
			calls := 0
			policy := spltest.SplunkVersionPolicyFunc(func(ctx context.Context, reader client.Reader, req splcommon.VersionPolicyRequest) (splcommon.VersionPolicyResult, error) {
				calls++
				require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}))
				require.Equal(t, cr.Name, req.CR.GetName())
				require.False(t, req.FreshInstall)
				require.Equal(t, sts.Spec.Template.Spec.Containers[1].Image, req.Current.Reference)
				require.Equal(t, candidate.Spec.Image, req.Requested.Reference)
				require.Equal(t, new(splcommon.SplunkVersion("10.9.0")), req.Current.Version)
				require.Equal(t, new(splcommon.SplunkVersion("10.12.0")), req.Requested.Version)
				return tc.decision, tc.err
			})

			var conditions []metav1.Condition
			allowed, err := EnforceVersionPolicy(t.Context(), c, policy, candidate, &conditions, versionpolicy.WorkloadImage{StatefulSetName: sts.Name, Image: candidate.Spec.Image})
			require.Equal(t, tc.decision.Decision == splcommon.VersionPolicyAllow, allowed)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			condition := splcommon.GetCondition(conditions, enterpriseApi.ConditionVersionPrerequisitesMet)
			if tc.condition == "" {
				require.Nil(t, condition)
			} else {
				require.NotNil(t, condition)
				require.Equal(t, tc.condition, condition.Status)
				require.Equal(t, cr.Generation, condition.ObservedGeneration)
			}

			if tc.decision.Decision == splcommon.VersionPolicyBlock {
				require.Equal(t, string(tc.decision.Reason), condition.Reason)
				require.Equal(t, tc.decision.Message, condition.Message)
			}
			if tc.err != nil {
				require.Equal(t, string(enterpriseApi.ReasonVersionPolicyEvaluationFailed), condition.Reason)
				require.NotContains(t, condition.Message, tc.err.Error())
			}
			require.Equal(t, 1, calls)
		})
	}
}

func TestVersionPolicyRecordsWarningsForRepeatedBlocks(t *testing.T) {
	cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "stack", Namespace: versionPolicyTestNamespace}}
	sts := versionPolicyTestStatefulSet(splcommon.SplunkStandalone, cr.Name, "example/splunk:10.9.0")
	c := newVersionPolicyTestClient(t, interceptor.Funcs{}, sts)
	target := versionpolicy.WorkloadImage{StatefulSetName: sts.Name, Image: "example/splunk:10.12.0"}
	recorder := record.NewFakeRecorder(2)
	ctx := context.WithValue(t.Context(), splcommon.EventRecorderKey, recorder)
	block := splcommon.VersionPolicyResult{
		Decision: splcommon.VersionPolicyBlock,
		Reason:   enterpriseApi.ReasonKVServiceNotReady,
		Message:  "Wait for the KVService to become ready.",
	}
	policy := spltest.SplunkVersionPolicyFunc(func(context.Context, client.Reader, splcommon.VersionPolicyRequest) (splcommon.VersionPolicyResult, error) {
		return block, nil
	})

	for range 2 {
		allowed, err := EnforceVersionPolicy(ctx, c, policy, cr, &cr.Status.Conditions, target)
		require.NoError(t, err)
		require.False(t, allowed)
		require.Len(t, recorder.Events, 1)
		require.Equal(t, "Warning KVServiceNotReady Wait for the KVService to become ready.", <-recorder.Events)
	}
	condition := splcommon.GetCondition(cr.Status.Conditions, enterpriseApi.ConditionVersionPrerequisitesMet)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, string(block.Reason), condition.Reason)
}

func TestVersionPolicyDistinguishesFirstInstallAndRetainedData(t *testing.T) {
	cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "stack", Namespace: versionPolicyTestNamespace}}
	sts := versionPolicyTestStatefulSet(splcommon.SplunkStandalone, cr.Name, "example/splunk:10.12.0")
	c := newVersionPolicyTestClient(t, interceptor.Funcs{})
	var freshInstalls []bool
	policy := spltest.SplunkVersionPolicyFunc(func(_ context.Context, _ client.Reader, req splcommon.VersionPolicyRequest) (splcommon.VersionPolicyResult, error) {
		freshInstalls = append(freshInstalls, req.FreshInstall)
		require.Equal(t, splcommon.SplunkImage{}, req.Current)
		require.Equal(t, new(splcommon.SplunkVersion("10.12.0")), req.Requested.Version)
		return splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, nil
	})
	target := versionpolicy.WorkloadImageFromStatefulSet(sts)
	allowed, err := EnforceVersionPolicy(t.Context(), c, policy, cr, &cr.Status.Conditions, target)
	require.NoError(t, err)
	require.True(t, allowed)
	require.Equal(t, []bool{true}, freshInstalls)

	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: cr.Namespace, Name: "pvc-var-" + sts.Name + "-0"}}
	require.NoError(t, c.Create(t.Context(), claim))
	allowed, err = EnforceVersionPolicy(t.Context(), c, policy, cr, &cr.Status.Conditions, target)
	require.NoError(t, err)
	require.True(t, allowed)
	require.Equal(t, []bool{true, false}, freshInstalls)

	require.NoError(t, c.Create(t.Context(), sts))
	allowed, err = EnforceVersionPolicy(t.Context(), c, policy, cr, &cr.Status.Conditions, target)
	require.NoError(t, err)
	require.True(t, allowed)
	require.Equal(t, []bool{true, false}, freshInstalls, "an applied target should continue rolling without a new check")
}

func TestVersionPolicyReturnsStatefulSetReadFailure(t *testing.T) {
	cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "stack", Namespace: versionPolicyTestNamespace}}
	target := versionpolicy.WorkloadImageFromStatefulSet(versionPolicyTestStatefulSet(splcommon.SplunkStandalone, cr.Name, "example/splunk:10.12.0"))
	readErr := errors.New("StatefulSet read failed")
	reader := newVersionPolicyTestClient(t, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	})
	var calls int
	policy := spltest.SplunkVersionPolicyFunc(func(context.Context, client.Reader, splcommon.VersionPolicyRequest) (splcommon.VersionPolicyResult, error) {
		calls++
		return splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, nil
	})

	allowed, err := EnforceVersionPolicy(t.Context(), reader, policy, cr, nil, target)
	require.ErrorIs(t, err, readErr)
	require.False(t, allowed)
	require.Zero(t, calls)
}

func TestVersionPolicyDoesNotGuessImageVersions(t *testing.T) {
	for _, image := range []string{
		"registry.example:5000/splunk",
		"registry.example/splunk:latest",
		"registry.example/splunk:10.12.0-custom",
		"registry.example/splunk:10.12.0@sha256:0123456789",
	} {
		require.Nil(t, splutil.SplunkImageFromReference(image).Version, image)
	}
}

const versionPolicyTestNamespace = "test"

func newVersionPolicyTestClient(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, enterpriseApi.AddToScheme(scheme))
	return spltest.NewFakeClientBuilder(scheme).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()
}

func versionPolicyTestStatefulSet(role splcommon.InstanceType, name, image string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: splutil.GetSplunkStatefulsetName(role, name), Namespace: versionPolicyTestNamespace},
		Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "splunk", Image: image}},
		}}},
	}
}
