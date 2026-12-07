// Copyright (c) 2018-2022 Splunk Inc. All rights reserved.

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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"

	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
)

func TestSplunkProvisionInitSecurityContext(t *testing.T) {
	const image = "example.invalid/splunk-provision@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	t.Setenv("SPLUNK_PROVISION_IMAGE", image)
	c := spltest.NewMockClient()
	c.AddObject(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: splutil.GetProbeConfigMapName("test"), Namespace: "test"}})
	cr := &enterpriseApi.SearchHeadCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "example", Namespace: "test",
		Annotations: map[string]string{enterpriseApi.SplunkProvisionAnnotation: "true"},
	}}

	sts, err := GetSplunkStatefulSet(t.Context(), c, cr, &cr.Spec.CommonSplunkSpec, SplunkSearchHead, 1, nil)
	require.NoError(t, err)
	pod := sts.Spec.Template.Spec
	require.Len(t, pod.InitContainers, 1)
	init := pod.InitContainers[0]
	require.Equal(t, "splunk-provision-init", init.Name)
	require.Equal(t, image, init.Image)
	require.Equal(t, new(true), pod.SecurityContext.RunAsNonRoot)
	require.NotNil(t, init.SecurityContext)
	assert.Equal(t, new(false), init.SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, init.SecurityContext.Capabilities)
	assert.Equal(t, &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}, init.SecurityContext.SeccompProfile)
}

func TestGetSplunkStatefulSetAWSZone(t *testing.T) {
	zoneFromLabel := corev1.EnvVar{
		Name: "AWS_ZONE",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
			APIVersion: "v1",
			FieldPath:  "metadata.labels['topology.kubernetes.io/zone']",
		}},
	}
	for _, tc := range []struct {
		name     string
		labels   map[string]string
		extraEnv []corev1.EnvVar
		want     corev1.EnvVar
	}{
		{name: "label absent from template", want: zoneFromLabel},
		{
			name:   "label present on template",
			labels: map[string]string{"topology.kubernetes.io/zone": "us-east-1b"},
			want:   zoneFromLabel,
		},
		{
			name:     "explicit value overrides default",
			extraEnv: []corev1.EnvVar{{Name: "AWS_ZONE", Value: "us-west-2a"}},
			want:     corev1.EnvVar{Name: "AWS_ZONE", Value: "us-west-2a"},
		},
		{
			name:     "explicit empty value overrides default",
			extraEnv: []corev1.EnvVar{{Name: "AWS_ZONE", Value: ""}},
			want:     corev1.EnvVar{Name: "AWS_ZONE", Value: ""},
		},
		{
			name: "explicit source overrides default",
			extraEnv: []corev1.EnvVar{{Name: "AWS_ZONE", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.labels['custom-zone']"},
			}}},
			want: corev1.EnvVar{Name: "AWS_ZONE", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.labels['custom-zone']"},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := spltest.NewMockClient()
			c.AddObject(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: splutil.GetProbeConfigMapName("test"), Namespace: "test"}})
			cr := &enterpriseApi.IndexerCluster{ObjectMeta: metav1.ObjectMeta{Name: "zone", Namespace: "test", Labels: tc.labels}}
			cr.Spec.ExtraEnv = tc.extraEnv

			sts, err := GetSplunkStatefulSet(t.Context(), c, cr, &cr.Spec.CommonSplunkSpec, SplunkIndexer, 1, nil)
			require.NoError(t, err)
			var zones []corev1.EnvVar
			for _, env := range sts.Spec.Template.Spec.Containers[0].Env {
				if env.Name == "AWS_ZONE" {
					zones = append(zones, env)
				}
			}
			require.Equal(t, []corev1.EnvVar{tc.want}, zones)
		})
	}
}

func TestLegacyKVStoreDefaultPolicy(t *testing.T) {
	for _, tc := range []struct {
		role InstanceType
		want string
	}{
		{SplunkStandalone, "local"},
		{SplunkDeployer, "local"},
		{SplunkIngestor, "external"},
		{"future-role", "external"},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			client := spltest.NewMockClient()
			client.AddObject(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: splutil.GetProbeConfigMapName("test"), Namespace: "test"}})
			cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "test"}}
			cr.Spec.ExtraEnv = []corev1.EnvVar{
				{Name: splcommon.KVStoreDefaultTypeEnvName, Value: "external"},
				{Name: "UNRELATED", Value: "kept"},
			}
			sts, err := GetSplunkStatefulSet(t.Context(), client, cr, &cr.Spec.CommonSplunkSpec, tc.role, 1, nil)
			require.NoError(t, err)
			env := map[string]string{}
			for _, variable := range sts.Spec.Template.Spec.Containers[0].Env {
				env[variable.Name] = variable.Value
			}
			require.Equal(t, tc.want, env[splcommon.KVStoreDefaultTypeEnvName])
			require.Equal(t, "kept", env["UNRELATED"])
		})
	}
}

type serviceAccountLookupClient struct {
	splcommon.ControllerClient
	lookups []client.ObjectKey
	readErr error
}

func (c *serviceAccountLookupClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ServiceAccount); ok {
		c.lookups = append(c.lookups, key)
		if c.readErr != nil {
			return c.readErr
		}
	}
	return c.ControllerClient.Get(ctx, key, obj, opts...)
}

func TestGetSplunkStatefulSetServiceAccount(t *testing.T) {
	account := types.NamespacedName{Namespace: "test", Name: "workload"}
	serviceAccounts := schema.GroupResource{Resource: "serviceaccounts"}
	for _, tc := range []struct {
		name    string
		request string
		readErr error
	}{
		{name: "omitted"},
		{name: "existing", request: account.Name},
		{name: "missing", request: account.Name, readErr: k8serrors.NewNotFound(serviceAccounts, account.Name)},
		{name: "forbidden", request: account.Name, readErr: k8serrors.NewForbidden(serviceAccounts, account.Name, errors.New("read denied"))},
		{name: "timeout", request: account.Name, readErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			base := spltest.NewMockClient()
			base.AddObject(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: splutil.GetProbeConfigMapName(account.Namespace), Namespace: account.Namespace,
			}})
			base.AddObject(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name: account.Name, Namespace: account.Namespace,
			}})
			reader := &serviceAccountLookupClient{ControllerClient: base, readErr: tc.readErr}
			cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: account.Namespace}}
			cr.Spec.ServiceAccount = tc.request

			sts, err := GetSplunkStatefulSet(ctx, reader, cr, &cr.Spec.CommonSplunkSpec, SplunkStandalone, 1, nil)
			if tc.request == "" {
				require.Empty(t, reader.lookups)
			} else {
				require.Equal(t, []client.ObjectKey{account}, reader.lookups)
			}
			if tc.readErr == nil {
				require.NoError(t, err)
				require.NotNil(t, sts)
				require.Equal(t, tc.request, sts.Spec.Template.Spec.ServiceAccountName)
				return
			}
			require.ErrorIs(t, err, tc.readErr)
			require.ErrorContains(t, err, account.String())
			require.Nil(t, sts)

			reader.readErr = nil
			sts, err = GetSplunkStatefulSet(ctx, reader, cr, &cr.Spec.CommonSplunkSpec, SplunkStandalone, 1, nil)
			require.NoError(t, err)
			require.NotNil(t, sts)
			require.Equal(t, account.Name, sts.Spec.Template.Spec.ServiceAccountName)
		})
	}
}

// errTestPodManager is used for UT negative testing
type errTestPodManager struct {
	c splcommon.ControllerClient
}

type scaleOutPlannerFunc func(context.Context, int32, int32) (splcommon.ScaleOutPlan, error)

func (planner scaleOutPlannerFunc) NextReplicas(ctx context.Context, appliedReplicas, requestedReplicas int32) (splcommon.ScaleOutPlan, error) {
	return planner(ctx, appliedReplicas, requestedReplicas)
}

type scaleOutPlanningPodManager struct {
	DefaultStatefulSetPodManager
	plan  splcommon.ScaleOutPlan
	calls int
}

func (mgr *scaleOutPlanningPodManager) NextReplicas(context.Context, int32, int32) (splcommon.ScaleOutPlan, error) {
	mgr.calls++
	return mgr.plan, nil
}

type scaleDownFinishingPodManager struct {
	DefaultStatefulSetPodManager
	complete bool
	err      error
	ordinal  int32
}

func (mgr *scaleDownFinishingPodManager) FinishScaleDown(_ context.Context, ordinal int32) (bool, error) {
	mgr.ordinal = ordinal
	return mgr.complete, mgr.err
}

// deferringPodManager defers recycling any ordinal listed in deferOrdinals,
// so tests can verify UpdateStatefulSetPods tries a lower ordinal instead of
// stopping at the first stale one it finds.
type deferringPodManager struct {
	DefaultStatefulSetPodManager
	deferOrdinals      map[int32]bool
	calls              []int32
	finishUpgradeCalls int
}

func (mgr *deferringPodManager) DeferRecycle(ctx context.Context, n int32, updateRevision string) (bool, error) {
	mgr.calls = append(mgr.calls, n)
	return mgr.deferOrdinals[n], nil
}

func (mgr *deferringPodManager) FinishUpgrade(ctx context.Context, n int32) error {
	mgr.finishUpgradeCalls++
	return mgr.DefaultStatefulSetPodManager.FinishUpgrade(ctx, n)
}

// Update for DefaultStatefulSetPodManager handles all updates for a statefulset of standard pods
func (mgr *errTestPodManager) Update(ctx context.Context, client splcommon.ControllerClient, statefulSet *appsv1.StatefulSet, desiredReplicas int32) (enterpriseApi.Phase, error) {
	return enterpriseApi.PhaseInstall, nil
}

// PrepareScaleDown for DefaultStatefulSetPodManager does nothing and returns true
func (mgr *errTestPodManager) PrepareScaleDown(ctx context.Context, n int32) (bool, error) {
	// Induce not ready error
	if ctx.Value("errKey") == "errVal" {
		return false, nil
	}

	return true, errors.New(splcommon.Rerr)
}

// PrepareRecycle for DefaultStatefulSetPodManager does nothing and returns true
func (mgr *errTestPodManager) PrepareRecycle(ctx context.Context, n int32) (bool, error) {
	// Induce not ready error
	if ctx.Value("errKey") == "errVal" {
		return false, nil
	}

	return true, errors.New(splcommon.Rerr)
}

// FinishRecycle for DefaultStatefulSetPodManager does nothing and returns false
func (mgr *errTestPodManager) FinishRecycle(ctx context.Context, n int32) (bool, error) {
	// Induce not ready error
	if ctx.Value("errKey") == "errVal" {
		return false, nil
	}

	return true, errors.New(splcommon.Rerr)
}

func (mgr *errTestPodManager) FinishUpgrade(ctx context.Context, n int32) error {
	// Induce not ready error
	if ctx.Value("errKey") == "errVal" {
		return nil
	}

	return errors.New(splcommon.Rerr)
}

func TestApplyStatefulSet(t *testing.T) {
	ctx := context.TODO()
	funcCalls := []spltest.MockFuncCall{{MetaName: "*v1.StatefulSet-test-splunk-stack1-indexer"}}
	getFuncCalls := []spltest.MockFuncCall{
		{MetaName: "*v1.StatefulSet-test-splunk-stack1-indexer"},
		{MetaName: "*v1.StatefulSet-test-splunk-stack1-indexer"},
	}
	createCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls, "Create": funcCalls}
	updateCalls := map[string][]spltest.MockFuncCall{"Get": getFuncCalls, "Update": funcCalls}
	var replicas int32 = 1
	current := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-indexer",
			Namespace: "test",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
		},
	}
	revised := current.DeepCopy()
	revised.Spec.Template.ObjectMeta.Labels = map[string]string{"one": "two"}
	reconcile := func(c *spltest.MockClient, cr interface{}) error {
		_, err := ApplyStatefulSet(ctx, c, cr.(*appsv1.StatefulSet))
		return err
	}
	spltest.ReconcileTester(t, "TestApplyStatefulSet", current, revised, createCalls, updateCalls, reconcile, false)

	// Negative testing
	c := spltest.NewMockClient()
	ctx = context.TODO()
	rerr := errors.New(splcommon.Rerr)
	current.Spec.Template.Spec.Containers = []corev1.Container{{Image: "abcd"}}
	c.Create(ctx, current)

	revised = current.DeepCopy()
	revised.Spec.Template.Spec.Containers = []corev1.Container{{Image: "efgh"}}
	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = rerr
	_, err := ApplyStatefulSet(ctx, c, revised)
	if err == nil {
		t.Errorf("Expected error")
	}
}

func TestDefaultStatefulSetPodManager(t *testing.T) {
	// test for updating
	mgr := DefaultStatefulSetPodManager{}
	method := "DefaultStatefulSetPodManager.Update"
	spltest.PodManagerTester(t, method, &mgr)
}

func updateStatefulSetPodsTester(t *testing.T, mgr splcommon.StatefulSetPodManager, statefulSet *appsv1.StatefulSet, desiredReplicas int32, initObjects ...client.Object) (enterpriseApi.Phase, error) {
	// initialize client
	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects(initObjects)
	phase, err := UpdateStatefulSetPods(ctx, c, statefulSet, mgr, desiredReplicas)
	return phase, err
}

func TestScaleOutStatefulSet(t *testing.T) {
	tests := []struct {
		name      string
		applied   int32
		requested int32
		planner   splcommon.StatefulSetScaleOutPlanner
		want      splcommon.ScaleOutPlan
	}{
		{
			name:      "defaults to unrestricted scale-out",
			applied:   1,
			requested: 3,
			want:      splcommon.ScaleOutPlan{TargetReplicas: 3},
		},
		{
			name:      "uses planner-selected next replica",
			applied:   1,
			requested: 3,
			planner: scaleOutPlannerFunc(func(context.Context, int32, int32) (splcommon.ScaleOutPlan, error) {
				return splcommon.ScaleOutPlan{TargetReplicas: 2}, nil
			}),
			want: splcommon.ScaleOutPlan{TargetReplicas: 2},
		},
		{
			name:      "allows planner to wait",
			applied:   1,
			requested: 3,
			planner: scaleOutPlannerFunc(func(context.Context, int32, int32) (splcommon.ScaleOutPlan, error) {
				return splcommon.ScaleOutPlan{TargetReplicas: 1}, nil
			}),
			want: splcommon.ScaleOutPlan{TargetReplicas: 1},
		},
		{
			name:      "reports completion at the requested count",
			applied:   3,
			requested: 3,
			planner: scaleOutPlannerFunc(func(context.Context, int32, int32) (splcommon.ScaleOutPlan, error) {
				return splcommon.ScaleOutPlan{Complete: true, TargetReplicas: 3}, nil
			}),
			want: splcommon.ScaleOutPlan{Complete: true, TargetReplicas: 3},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			statefulSet := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
				Spec:       appsv1.StatefulSetSpec{Replicas: &test.applied},
			}
			client := spltest.NewMockClient()
			require.NoError(t, client.Create(t.Context(), statefulSet))

			plan, err := ScaleOutStatefulSet(t.Context(), client, statefulSet, test.planner, test.requested)
			require.NoError(t, err)
			assert.Equal(t, test.want, plan)

			stored := &appsv1.StatefulSet{}
			require.NoError(t, client.Get(t.Context(), types.NamespacedName{Name: statefulSet.Name, Namespace: statefulSet.Namespace}, stored))
			require.NotNil(t, stored.Spec.Replicas)
			assert.Equal(t, test.want.TargetReplicas, *stored.Spec.Replicas)
		})
	}
}

func TestScaleOutStatefulSetRejectsUnsafePlan(t *testing.T) {
	applied := int32(2)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &applied},
	}
	client := spltest.NewMockClient()
	require.NoError(t, client.Create(t.Context(), statefulSet))
	planner := scaleOutPlannerFunc(func(context.Context, int32, int32) (splcommon.ScaleOutPlan, error) {
		return splcommon.ScaleOutPlan{TargetReplicas: 4}, nil
	})

	_, err := ScaleOutStatefulSet(t.Context(), client, statefulSet, planner, 3)
	require.ErrorContains(t, err, "exceeds requested replicas")
}

func TestUpdateStatefulSetPodsUsesOptionalScaleOutPlanner(t *testing.T) {
	applied := int32(1)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &applied},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: applied},
	}
	mgr := &scaleOutPlanningPodManager{plan: splcommon.ScaleOutPlan{TargetReplicas: 2}}

	phase, err := updateStatefulSetPodsTester(t, mgr, statefulSet, 3, statefulSet)
	require.NoError(t, err)
	assert.Equal(t, enterpriseApi.PhaseScalingUp, phase)
	assert.Equal(t, 1, mgr.calls)
	assert.Equal(t, int32(2), *statefulSet.Spec.Replicas)
}

func TestUpdateStatefulSetPodsUsesOptionalScaleDownFinisher(t *testing.T) {
	replicas := int32(1)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: replicas},
	}

	tests := []struct {
		name      string
		complete  bool
		err       error
		wantPhase enterpriseApi.Phase
	}{
		{name: "waits for completion", wantPhase: enterpriseApi.PhaseScalingDown},
		{name: "propagates error", err: errors.New("finish failed"), wantPhase: enterpriseApi.PhaseError},
		{name: "continues after completion", complete: true, wantPhase: enterpriseApi.PhaseScalingUp},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mgr := &scaleDownFinishingPodManager{complete: test.complete, err: test.err}
			client := spltest.NewMockClient()
			client.AddObject(statefulSet.DeepCopy())

			phase, err := UpdateStatefulSetPods(t.Context(), client, statefulSet.DeepCopy(), mgr, 2)
			if test.err != nil {
				require.ErrorIs(t, err, test.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, test.wantPhase, phase)
			assert.Equal(t, int32(1), mgr.ordinal)
		})
	}
}

func TestUpdateStatefulSetPodsDeletesScaledDownPVC(t *testing.T) {
	replicas := int32(2)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-etc", Namespace: "test"},
			}},
		},
		Status: appsv1.StatefulSetStatus{ReadyReplicas: replicas},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "pvc-etc-splunk-stack1-1", Namespace: "test",
	}}
	mockClient := spltest.NewMockClient()
	mockClient.AddObjects([]client.Object{statefulSet, pvc})

	phase, err := UpdateStatefulSetPods(t.Context(), mockClient, statefulSet.DeepCopy(), &DefaultStatefulSetPodManager{}, 1)
	require.NoError(t, err)
	assert.Equal(t, enterpriseApi.PhaseScalingDown, phase)

	err = mockClient.Get(t.Context(), types.NamespacedName{Name: pvc.Name, Namespace: pvc.Namespace}, &corev1.PersistentVolumeClaim{})
	require.True(t, k8serrors.IsNotFound(err), "expected PVC deletion, got %v", err)
	require.NoError(t, DeleteStatefulSetPodPVCs(t.Context(), mockClient, statefulSet, "splunk-stack1-1"))
}

// A manager implementing StatefulSetRecycleOrderer can defer the
// highest-ordinal stale pod and have the scan continue on to try a lower
// ordinal instead of stopping — this is what lets a manager recycle every
// other member before a specific one (e.g. SHC's captain).
func TestUpdateStatefulSetPodsUsesOptionalRecycleOrderer(t *testing.T) {
	replicas := int32(2)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: replicas, UpdateRevision: "v1"},
	}
	runningReady := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "test",
				Labels:    map[string]string{ControllerRevisionHashLabel: "v0"},
			},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
			},
		}
	}
	pod0 := runningReady("splunk-stack1-0")
	pod1 := runningReady("splunk-stack1-1")

	mgr := &deferringPodManager{deferOrdinals: map[int32]bool{1: true}}
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{statefulSet, pod0, pod1})

	phase, err := UpdateStatefulSetPods(context.TODO(), c, statefulSet, mgr, 2)
	require.NoError(t, err)
	assert.Equal(t, enterpriseApi.PhaseUpdating, phase)

	// Ordinal 1 (deferred) must have been asked about before the scan moved
	// on to ordinal 0 — same descending order as always, just skippable.
	assert.Equal(t, []int32{1, 0}, mgr.calls)

	// Ordinal 0 must have actually been recycled (deleted); ordinal 1 must
	// not have been touched at all.
	require.Len(t, c.Calls["Delete"], 1)
	require.NotNil(t, c.Calls["Delete"][0].Obj)
	assert.Equal(t, "splunk-stack1-0", c.Calls["Delete"][0].Obj.GetName())
}

// Ordinal 0 is the last one this loop ever checks. Deferring it must not be
// mistaken for "every ordinal resolved" — falling through from a deferred,
// unresolved ordinal 0 would incorrectly report Ready/finalize the upgrade
// even though that ordinal was skipped, not actually recycled.
func TestUpdateStatefulSetPodsDoesNotReportReadyWhenLastOrdinalIsDeferred(t *testing.T) {
	replicas := int32(1)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: replicas, UpdateRevision: "v1"},
	}
	pod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels:    map[string]string{ControllerRevisionHashLabel: "v0"},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
		},
	}

	mgr := &deferringPodManager{deferOrdinals: map[int32]bool{0: true}}
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{statefulSet, pod0})

	phase, err := UpdateStatefulSetPods(context.TODO(), c, statefulSet, mgr, 1)
	require.NoError(t, err)
	assert.Equal(t, enterpriseApi.PhaseUpdating, phase)
	assert.Empty(t, c.Calls["Delete"], "a deferred ordinal must not be deleted")
}

// A deferred ordinal need not be the last one the loop checks to trigger a
// premature Ready: it's enough for every ordinal *below* the deferred one to
// already be on the current revision. The deferred (e.g. captain) ordinal
// itself is still stale — it was only skipped, never actually recycled — so
// the phase must stay Updating and FinishUpgrade must not run.
func TestUpdateStatefulSetPodsDoesNotFinishUpgradeWhenDeferredOrdinalHasLowerCurrentPods(t *testing.T) {
	replicas := int32(2)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: replicas, UpdateRevision: "v1"},
	}
	readyPod := func(name, revision string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "test",
				Labels:    map[string]string{ControllerRevisionHashLabel: revision},
			},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
			},
		}
	}
	// Ordinal 1 (e.g. the captain): stale, but deferred.
	pod1 := readyPod("splunk-stack1-1", "v0")
	// Ordinal 0: already on the current revision per a fresh live read, even
	// though DeferRecycle's own (cached-status-based) view of "others" is
	// what caused ordinal 1 to be deferred in the first place.
	pod0 := readyPod("splunk-stack1-0", "v1")

	mgr := &deferringPodManager{deferOrdinals: map[int32]bool{1: true}}
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{statefulSet, pod0, pod1})

	phase, err := UpdateStatefulSetPods(context.TODO(), c, statefulSet, mgr, 2)
	require.NoError(t, err)
	assert.Equal(t, enterpriseApi.PhaseUpdating, phase)
	assert.Empty(t, c.Calls["Delete"], "the stale, deferred ordinal must not be deleted this pass")
	assert.Zero(t, mgr.finishUpgradeCalls, "FinishUpgrade must not run while a deferred ordinal remains unresolved")
}

func TestUpdateStatefulSetPodsSkipsScaleOutPlannerAtDesiredReplicas(t *testing.T) {
	replicas := int32(1)
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: replicas},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1-0", Namespace: "test"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Ready: true,
			}},
		},
	}
	mgr := &scaleOutPlanningPodManager{plan: splcommon.ScaleOutPlan{TargetReplicas: replicas}}

	phase, err := updateStatefulSetPodsTester(t, mgr, statefulSet, replicas, statefulSet, pod)
	require.NoError(t, err)
	assert.Equal(t, enterpriseApi.PhaseReady, phase)
	assert.Zero(t, mgr.calls)
}

func TestUpdateStatefulSetPods(t *testing.T) {
	mgr := DefaultStatefulSetPodManager{}
	var replicas int32 = 1
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1",
			Namespace: "test",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{ObjectMeta: metav1.ObjectMeta{Name: "pvc-etc", Namespace: "test"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pvc-var", Namespace: "test"}},
			},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:        replicas,
			ReadyReplicas:   replicas,
			UpdatedReplicas: replicas,
			UpdateRevision:  "v1",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				ControllerRevisionHashLabel: "v0",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Ready: true},
			},
		},
	}

	var phase enterpriseApi.Phase
	phase, err := updateStatefulSetPodsTester(t, &mgr, statefulSet, 1 /*desiredReplicas*/, statefulSet, pod)
	if err != nil && phase != enterpriseApi.PhaseUpdating {
		t.Errorf("UpdateStatefulSetPods should not have returned error=%s with phase=%s", err, phase)
	}

	// readyReplicas < replicas
	replicas = 3
	statefulSet.Status.ReadyReplicas = 2
	statefulSet.Spec.Replicas = &replicas
	phase, err = updateStatefulSetPodsTester(t, &mgr, statefulSet, 1 /*desiredReplicas*/, statefulSet, pod)
	if err != nil && phase != enterpriseApi.PhaseUpdating {
		t.Errorf("UpdateStatefulSetPods should not have returned error=%s with phase=%s", err, phase)
	}

	// CurrentRevision = UpdateRevision
	statefulSet.Status.CurrentRevision = "v1"
	phase, err = updateStatefulSetPodsTester(t, &mgr, statefulSet, 1 /*desiredReplicas*/, statefulSet, pod)
	if err == nil && phase != enterpriseApi.PhaseScalingUp {
		t.Errorf("UpdateStatefulSetPods should have returned error or phase should have been PhaseError, but we got phase=%s", phase)
	}

	// readyReplicas > replicas
	replicas = 2
	statefulSet.Status.ReadyReplicas = 3
	statefulSet.Spec.Replicas = &replicas
	statefulSet.Status.CurrentRevision = ""
	phase, err = updateStatefulSetPodsTester(t, &mgr, statefulSet, 1 /*desiredReplicas*/, statefulSet, pod)
	if err == nil && phase != enterpriseApi.PhaseScalingDown {
		t.Errorf("UpdateStatefulSetPods should have returned error or phase should have been PhaseError, but we got phase=%s", phase)
	}

	// CurrentRevision = UpdateRevision
	statefulSet.Status.CurrentRevision = "v1"
	phase, err = updateStatefulSetPodsTester(t, &mgr, statefulSet, 1 /*desiredReplicas*/, statefulSet, pod)
	if err == nil && phase != enterpriseApi.PhaseScalingDown {
		t.Errorf("UpdateStatefulSetPods should have returned error or phase should have been PhaseError, but we got phase=%s", phase)
	}

	// Negative testing
	ctx := context.TODO()
	replicas = 3
	rerr := errors.New(splcommon.Rerr)
	c := spltest.NewMockClient()
	statefulSet = &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1",
			Namespace: "test",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{ObjectMeta: metav1.ObjectMeta{Name: "pvc-etc", Namespace: "test"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pvc-var", Namespace: "test"}},
			},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:        replicas,
			ReadyReplicas:   replicas,
			UpdatedReplicas: replicas,
			UpdateRevision:  "v1",
		},
	}
	statefulSet.Status.ReadyReplicas = 3
	// Add statefulSet to mock client so UpdateStatefulSetPods can re-fetch it
	c.AddObject(statefulSet)
	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = rerr
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &mgr, 1)
	if err == nil {
		t.Errorf("Expected error")
	}

	// Prepare scale down errors
	replicas = 3
	errPodMgr := errTestPodManager{
		c: c,
	}
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &errPodMgr, 1)
	if err == nil {
		t.Errorf("Expected error")
	}
	replicas = 3
	ctx = context.WithValue(ctx, "errKey", "errVal")
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &errPodMgr, 1)
	if err != nil {
		t.Errorf("scale down not ready, don't expect error")
	}

	// Scaling down errors
	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = nil
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = rerr
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &mgr, 1)
	if err == nil {
		t.Errorf("Expected error")
	}

	replicas = 3
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = nil
	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = rerr
	pvc := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-etc-splunk-stack1-2",
			Namespace: "test",
		},
	}
	c.Create(ctx, &pvc)
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &mgr, 1)
	if err == nil {
		t.Errorf("Expected error")
	}

	// Pod revision different errors
	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = nil
	replicas = 3
	pod.Name = "splunk-stack1-2"
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			Name:  "splunkcontiner",
			Ready: true,
		},
	}
	pod.ObjectMeta.Labels = make(map[string]string)
	pod.ObjectMeta.Labels[ControllerRevisionHashLabel] = "v2"
	c.Create(ctx, pod)
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &errPodMgr, 3)
	if err != nil {
		t.Errorf("Ready fail for prepareRecycle pod revision hash different, no expected error")
	}

	ctx = context.WithValue(ctx, "errKey", "newVal")
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &errPodMgr, 3)
	if err == nil {
		t.Errorf("Expected error")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = rerr
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &mgr, 3)
	if err == nil {
		t.Errorf("Expected error")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = nil
	pod.ObjectMeta.Labels[ControllerRevisionHashLabel] = "v1"
	c.Update(ctx, pod)

	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &errPodMgr, 3)
	if err == nil {
		t.Errorf("Expected error")
	}

	ctx = context.WithValue(ctx, "errKey", "errVal")
	_, err = UpdateStatefulSetPods(ctx, c, statefulSet, &errPodMgr, 3)
	if err != nil {
		t.Errorf("Don't expected error, finish recyle complete flag failure")
	}

	newCtx := context.WithValue(context.TODO(), "errVal", "newVal")
	_, err = UpdateStatefulSetPods(newCtx, c, statefulSet, &mgr, 3)
}

func TestCheckPodsForTerminalFailures(t *testing.T) {
	ctx := context.TODO()

	selectorLabels := map[string]string{"app": "splunk-stack1"}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
		},
	}
	makeWaitingPod := func(name, containerName, reason string, isInit bool) *corev1.Pod {
		cs := corev1.ContainerStatus{
			Name:  containerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "test message"}},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Labels: selectorLabels},
		}
		if isInit {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{cs}
		} else {
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
		}
		return pod
	}

	// nil selector: should return nil without listing
	ssNoSelector := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "test"}}
	c := spltest.NewMockClient()
	if err := checkPodsForTerminalFailures(ctx, c, ssNoSelector); err != nil {
		t.Errorf("nil selector: expected nil, got %v", err)
	}

	// healthy pod: no terminal failures
	c = spltest.NewMockClient()
	healthyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1-0", Namespace: "test", Labels: selectorLabels},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "splunk", Ready: true}},
		},
	}
	c.AddObject(healthyPod)
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err != nil {
		t.Errorf("healthy pod: expected nil, got %v", err)
	}

	// ErrImagePull on main container
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "ErrImagePull", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err == nil {
		t.Errorf("ErrImagePull: expected error, got nil")
	}

	// ImagePullBackOff on main container
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "ImagePullBackOff", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err == nil {
		t.Errorf("ImagePullBackOff: expected error, got nil")
	}

	// InvalidImageName on main container
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "InvalidImageName", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err == nil {
		t.Errorf("InvalidImageName: expected error, got nil")
	}

	// CreateContainerConfigError on init-container
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "init", "CreateContainerConfigError", true))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err == nil {
		t.Errorf("CreateContainerConfigError on init-container: expected error, got nil")
	}

	// CreateContainerError on main container
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "CreateContainerError", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err == nil {
		t.Errorf("CreateContainerError: expected error, got nil")
	}

	// RunContainerError on main container
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "RunContainerError", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err == nil {
		t.Errorf("RunContainerError: expected error, got nil")
	}

	// Non-terminal waiting reason should not trigger an error
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "ContainerCreating", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err != nil {
		t.Errorf("ContainerCreating: expected nil, got %v", err)
	}

	// CrashLoopBackOff is deliberately NOT terminal for Splunk (pods can crash-loop
	// during initial cluster formation before stabilising)
	c = spltest.NewMockClient()
	c.AddObject(makeWaitingPod("splunk-stack1-0", "splunk", "CrashLoopBackOff", false))
	if err := checkPodsForTerminalFailures(ctx, c, statefulSet); err != nil {
		t.Errorf("CrashLoopBackOff: expected nil (not terminal for Splunk), got %v", err)
	}
}

func TestUpdateStatefulSetPods_TerminalFailure(t *testing.T) {
	mgr := DefaultStatefulSetPodManager{}
	var replicas int32 = 1
	selectorLabels := map[string]string{"app": "splunk-stack1"}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:      replicas,
			ReadyReplicas: 0, // pod not yet ready → triggers terminal check
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1-0", Namespace: "test", Labels: selectorLabels},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "splunk",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "ImagePullBackOff",
							Message: "Back-off pulling image \"bad-image:notexist\"",
						},
					},
				},
			},
		},
	}

	phase, err := updateStatefulSetPodsTester(t, &mgr, statefulSet, 1, statefulSet, pod)
	if err == nil {
		t.Errorf("expected error for ImagePullBackOff pod, got nil")
	}
	if phase != enterpriseApi.PhaseError {
		t.Errorf("expected PhaseError for ImagePullBackOff pod, got %s", phase)
	}
	if !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("expected TerminalError so controller-runtime does not requeue, got %T: %v", err, err)
	}
}

// TestUpdateStatefulSetPods_RecyclesStaleTerminalPod verifies the OnDelete deadlock fix:
// once the CR spec is corrected (StatefulSet's UpdateRevision moves on), a Pod that is stuck
// in a terminal state on the old revision must be recycled instead of repeatedly reporting
// the same now-stale terminal failure forever.
func TestUpdateStatefulSetPods_RecyclesStaleTerminalPod(t *testing.T) {
	mgr := DefaultStatefulSetPodManager{}
	var replicas int32 = 1
	selectorLabels := map[string]string{"app": "splunk-stack1"}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:       replicas,
			ReadyReplicas:  0,
			UpdateRevision: "v2",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"app":                       "splunk-stack1",
				ControllerRevisionHashLabel: "v1",
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "splunk",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "ImagePullBackOff",
							Message: "Back-off pulling image \"bad-image:notexist\"",
						},
					},
				},
			},
		},
	}

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{statefulSet, pod})

	phase, err := UpdateStatefulSetPods(ctx, c, statefulSet, &mgr, 1)
	if err != nil {
		t.Errorf("UpdateStatefulSetPods should not have returned error=%s", err)
	}
	if phase != enterpriseApi.PhaseUpdating {
		t.Errorf("expected PhaseUpdating for a stale not-ready pod, got phase=%s", phase)
	}

	var got corev1.Pod
	err = c.Get(ctx, types.NamespacedName{Namespace: "test", Name: "splunk-stack1-0"}, &got)
	if !k8serrors.IsNotFound(err) {
		t.Errorf("expected stale not-ready Pod to be deleted, Get returned err=%v", err)
	}
}

// TestUpdateStatefulSetPods_TerminalFailureOnDifferentPod verifies that when the not-ready
// pod being examined in the ready-loop is merely stale (old revision, but otherwise healthy)
// while a *different* pod is the one actually stuck in a terminal container state on the
// current revision, the terminal pod is surfaced/recycled based on its own staleness — not
// the loop pod's. Recycling the wrong pod would delete a harmless stale pod and mask the real
// terminal failure.
func TestUpdateStatefulSetPods_TerminalFailureOnDifferentPod(t *testing.T) {
	mgr := DefaultStatefulSetPodManager{}
	var replicas int32 = 2
	selectorLabels := map[string]string{"app": "splunk-stack1"}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:       replicas,
			ReadyReplicas:  replicas, // matches desiredReplicas → reaches the per-pod update loop
			UpdateRevision: "v1",
		},
	}
	// Not-ready but otherwise-healthy pod on a stale revision; not stuck in any terminal state.
	// This is the pod the per-pod loop examines first (ordinal readyReplicas-1).
	stalePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-1",
			Namespace: "test",
			Labels: map[string]string{
				"app":                       "splunk-stack1",
				ControllerRevisionHashLabel: "v0",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}
	// The actual terminal-failure pod, already on the current revision — recycling it would be
	// wrong, since a fresh Pod would just hit the same bad image again; it must be surfaced.
	terminalPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"app":                       "splunk-stack1",
				ControllerRevisionHashLabel: "v1",
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "splunk",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "ImagePullBackOff",
							Message: "Back-off pulling image \"bad-image:notexist\"",
						},
					},
				},
			},
		},
	}

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{statefulSet, stalePod, terminalPod})

	phase, err := UpdateStatefulSetPods(ctx, c, statefulSet, &mgr, replicas)
	if phase != enterpriseApi.PhaseError {
		t.Errorf("expected PhaseError for terminal pod on current revision, got phase=%s", phase)
	}
	if !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("expected TerminalError so controller-runtime does not requeue, got %T: %v", err, err)
	}

	var got corev1.Pod
	if err := c.Get(ctx, types.NamespacedName{Namespace: "test", Name: "splunk-stack1-1"}, &got); err != nil {
		t.Errorf("expected stale non-terminal Pod to be left alone, Get returned err=%v", err)
	}
}

// blockingPodManager simulates a production pod manager (e.g. searchHeadClusterPodManager)
// whose PrepareRecycle returns (false, nil) — the exact behaviour when a pod in ImagePullBackOff
// has never registered as a cluster member (Status == ""). If PrepareRecycle were ever called
// from recycleStalePod, the blocking return would prevent pod deletion and the test would fail.
type blockingPodManager struct {
	DefaultStatefulSetPodManager
	prepareRecycleCalled bool
}

func (m *blockingPodManager) PrepareRecycle(_ context.Context, _ int32) (bool, error) {
	m.prepareRecycleCalled = true
	return false, nil
}

// TestRecycleStalePod_SkipsPrepareRecycleForTerminalPod verifies that a pod stuck in a terminal
// container state on a stale revision is deleted directly without going through PrepareRecycle.
// PrepareRecycle requires a live Splunk instance and deadlocks for pods that never started.
func TestRecycleStalePod_SkipsPrepareRecycleForTerminalPod(t *testing.T) {
	mgr := &blockingPodManager{}
	var replicas int32 = 1
	selectorLabels := map[string]string{"app": "splunk-stack1"}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:       replicas,
			ReadyReplicas:  0,
			UpdateRevision: "v2",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"app":                       "splunk-stack1",
				ControllerRevisionHashLabel: "v1", // stale: v1 != updateRevision v2
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "splunk",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "ImagePullBackOff",
							Message: "Back-off pulling image \"bad-image:notexist\"",
						},
					},
				},
			},
		},
	}

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{statefulSet, pod})

	phase, err := UpdateStatefulSetPods(ctx, c, statefulSet, mgr, 1)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if phase != enterpriseApi.PhaseUpdating {
		t.Errorf("expected PhaseUpdating, got %s", phase)
	}
	if mgr.prepareRecycleCalled {
		t.Error("PrepareRecycle must NOT be called for a pod in a terminal container state — it never ran Splunk")
	}
	var got corev1.Pod
	if getErr := c.Get(ctx, types.NamespacedName{Namespace: "test", Name: "splunk-stack1-0"}, &got); !k8serrors.IsNotFound(getErr) {
		t.Errorf("expected stale terminal pod to be deleted, Get returned %v", getErr)
	}
}

// makeTerminalPod builds a pod with the given name, revision hash, and container waiting reason,
// using selectorLabels so findTerminalPod can locate it.
func makeTerminalPod(name, revision, reason string, selectorLabels map[string]string) *corev1.Pod {
	labels := make(map[string]string, len(selectorLabels)+1)
	for k, v := range selectorLabels {
		labels[k] = v
	}
	labels[ControllerRevisionHashLabel] = revision
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Labels: labels},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: reason},
				},
			}},
		},
	}
}

func makeStatefulSetForHandleTest(updateRevision string, selectorLabels map[string]string) *appsv1.StatefulSet {
	var replicas int32 = 1
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1", Namespace: "test"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:       replicas,
			ReadyReplicas:  0,
			UpdateRevision: updateRevision,
		},
	}
}

// TestHandleStalePodOrTerminalFailure_RecyclesStale verifies that a terminal pod whose revision
// is behind UpdateRevision (i.e. the CR spec was already corrected) is deleted and PhaseUpdating
// returned — the self-heal path that the early-exit callers (SHC, IndexerCluster) need.
func TestHandleStalePodOrTerminalFailure_RecyclesStale(t *testing.T) {
	sel := map[string]string{"app": "splunk-stack1"}
	sts := makeStatefulSetForHandleTest("v2", sel)
	pod := makeTerminalPod("splunk-stack1-0", "v1", "ImagePullBackOff", sel) // v1 != v2 → stale

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{sts, pod})

	phase, err, handled := HandleStalePodOrTerminalFailure(ctx, c, sts)
	if !handled {
		t.Fatal("expected handled=true for a terminal pod")
	}
	if err != nil {
		t.Errorf("expected no error for stale terminal pod, got %v", err)
	}
	if phase != enterpriseApi.PhaseUpdating {
		t.Errorf("expected PhaseUpdating, got %s", phase)
	}
	var got corev1.Pod
	if getErr := c.Get(ctx, types.NamespacedName{Namespace: "test", Name: "splunk-stack1-0"}, &got); !k8serrors.IsNotFound(getErr) {
		t.Errorf("expected stale terminal pod to be deleted, Get returned %v", getErr)
	}
}

// TestHandleStalePodOrTerminalFailure_SurfacesCurrentTerminal verifies that a terminal pod on
// the current revision is surfaced as a TerminalError — the user has not yet fixed the image.
func TestHandleStalePodOrTerminalFailure_SurfacesCurrentTerminal(t *testing.T) {
	sel := map[string]string{"app": "splunk-stack1"}
	sts := makeStatefulSetForHandleTest("v1", sel)
	pod := makeTerminalPod("splunk-stack1-0", "v1", "ErrImagePull", sel) // v1 == v1 → current

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{sts, pod})

	phase, err, handled := HandleStalePodOrTerminalFailure(ctx, c, sts)
	if !handled {
		t.Fatal("expected handled=true for a terminal pod")
	}
	if phase != enterpriseApi.PhaseError {
		t.Errorf("expected PhaseError for current terminal pod, got %s", phase)
	}
	if !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("expected TerminalError so controller-runtime does not requeue, got %T: %v", err, err)
	}
	var got corev1.Pod
	if getErr := c.Get(ctx, types.NamespacedName{Namespace: "test", Name: "splunk-stack1-0"}, &got); getErr != nil {
		t.Errorf("current terminal pod must not be deleted, Get returned %v", getErr)
	}
}

// TestHandleStalePodOrTerminalFailure_NoTerminalPod verifies that when no pod is in a terminal
// state the function signals it did not handle anything, leaving the caller to proceed normally.
// TestHandleStalePodOrTerminalFailure_StaleWithRunningContainer verifies that a stale pod
// whose sidecar is stuck in a terminal state but whose main container is running is NOT
// recycled directly. Recycling would bypass PrepareRecycle and kill a live member.
func TestHandleStalePodOrTerminalFailure_StaleWithRunningContainer(t *testing.T) {
	sel := map[string]string{"app": "splunk-stack1"}
	sts := makeStatefulSetForHandleTest("v2", sel) // v2 = UpdateRevision

	labels := map[string]string{"app": "splunk-stack1", ControllerRevisionHashLabel: "v1"} // stale
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-stack1-0", Namespace: "test", Labels: labels},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "splunk",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
				{
					Name: "sidecar",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"},
					},
				},
			},
		},
	}

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{sts, pod})

	phase, err, handled := HandleStalePodOrTerminalFailure(ctx, c, sts)
	if !handled {
		t.Fatal("expected handled=true: pod has a terminal sidecar")
	}
	if phase != enterpriseApi.PhaseError {
		t.Errorf("expected PhaseError for stale pod with running Splunk container, got %s", phase)
	}
	if !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Errorf("expected TerminalError so controller-runtime does not requeue, got %T: %v", err, err)
	}
	// The pod must NOT be deleted — Splunk is running.
	var got corev1.Pod
	if getErr := c.Get(ctx, types.NamespacedName{Namespace: "test", Name: "splunk-stack1-0"}, &got); getErr != nil {
		t.Errorf("stale pod with running container must not be deleted, Get returned %v", getErr)
	}
}

func TestHandleStalePodOrTerminalFailure_NoTerminalPod(t *testing.T) {
	sel := map[string]string{"app": "splunk-stack1"}
	sts := makeStatefulSetForHandleTest("v1", sel)
	healthyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels:    sel,
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	ctx := context.TODO()
	c := spltest.NewMockClient()
	c.AddObjects([]client.Object{sts, healthyPod})

	_, _, handled := HandleStalePodOrTerminalFailure(ctx, c, sts)
	if handled {
		t.Error("expected handled=false when no pod is in a terminal container state")
	}
}

func TestSetStatefulSetOwnerRef(t *testing.T) {
	ctx := context.TODO()
	cr := enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}

	c := spltest.NewMockClient()
	current := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-test-monitoring-console",
			Namespace: "test",
		},
	}
	namespacedName := types.NamespacedName{Namespace: "test", Name: "splunk-test-monitoring-console"}

	err := SetStatefulSetOwnerRef(ctx, c, &cr, namespacedName)
	if !k8serrors.IsNotFound(err) {
		t.Errorf("Couldn't detect resource %s", current.GetName())
	}

	// Create statefulset
	err = splutil.CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create owner reference  %s", current.GetName())
	}

	// Test existing owner reference
	err = SetStatefulSetOwnerRef(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("Couldn't set owner ref for resource %s", current.GetName())
	}

	// Try adding same owner again
	err = SetStatefulSetOwnerRef(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("Couldn't set owner ref for statefulset %s", current.GetName())
	}
}

func TestGetStatefulSetByName(t *testing.T) {
	ctx := context.TODO()
	c := spltest.NewMockClient()

	current := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-test-monitoring-console",
			Namespace: "test",
		},
	}

	_, err := ApplyStatefulSet(ctx, c, &current)
	if err != nil {
		return
	}

	namespacedName := types.NamespacedName{Namespace: "test", Name: "splunk-test-monitoring-console"}
	_, err = GetStatefulSetByName(ctx, c, namespacedName)
	if err != nil {
		t.Error(err.Error())
	}
}

func TestDeleteReferencesToAutomatedMCIfExists(t *testing.T) {
	ctx := context.TODO()
	cr := enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}

	cr1 := enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack2",
			Namespace: "test",
		},
	}

	c := spltest.NewMockClient()
	current := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-test-monitoring-console",
			Namespace: "test",
		},
	}
	namespacedName := types.NamespacedName{Namespace: "test", Name: "splunk-test-monitoring-console"}

	err := SetStatefulSetOwnerRef(ctx, c, &cr, namespacedName)
	if !k8serrors.IsNotFound(err) {
		t.Errorf("Couldn't detect resource %s", current.GetName())
	}

	// Create statefulset
	err = splutil.CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create owner reference  %s", current.GetName())
	}

	// Test existing owner reference
	err = SetStatefulSetOwnerRef(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("Couldn't set owner ref for resource %s", current.GetName())
	}

	err = SetStatefulSetOwnerRef(ctx, c, &cr1, namespacedName)
	if err != nil {
		t.Errorf("Couldn't set owner ref for resource %s", current.GetName())
	}

	configmap := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-test-monitoring-console",
			Namespace: "test",
		},
	}

	// Create configmap
	err = splutil.CreateResource(ctx, c, &configmap)
	if err != nil {
		t.Errorf("Failed to create resource  %s", current.GetName())
	}

	// multiple owner ref
	err = DeleteReferencesToAutomatedMCIfExists(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("Couldn't delete resource %s", current.GetName())
	}

	// single owner
	// Create statefulset
	err = splutil.CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create owner reference  %s", current.GetName())
	}

	// set owner reference
	err = SetStatefulSetOwnerRef(ctx, c, &cr1, namespacedName)
	if err != nil {
		t.Errorf("Couldn't set owner ref for resource %s", current.GetName())
	}

	// Create configmap
	err = splutil.CreateResource(ctx, c, &configmap)
	if err != nil {
		t.Errorf("Failed to create resource  %s", current.GetName())
	}

	// multiple owner ref
	err = DeleteReferencesToAutomatedMCIfExists(ctx, c, &cr1, namespacedName)
	if err != nil {
		t.Errorf("Couldn't delete resource %s", current.GetName())
	}

	// Negative testing
	c = spltest.NewMockClient()
	err = DeleteReferencesToAutomatedMCIfExists(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("MC ss doesn't exist, don't expected error")
	}

	c.Create(ctx, &current)
	err = SetStatefulSetOwnerRef(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("Couldn't set OR resource %s", current.GetName())
	}

	rerr := errors.New(splcommon.Rerr)
	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = rerr
	err = DeleteReferencesToAutomatedMCIfExists(ctx, c, &cr, namespacedName)
	if err == nil {
		t.Errorf("expected error")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = nil
	err = DeleteReferencesToAutomatedMCIfExists(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("didn't expect error")
	}

	or := []metav1.OwnerReference{}
	current.SetOwnerReferences(or)
	c.Update(ctx, &current)
	err = DeleteReferencesToAutomatedMCIfExists(ctx, c, &cr, namespacedName)
	if err != nil {
		t.Errorf("didn't expect error")
	}
}

func TestIsStatefulSetScalingUp(t *testing.T) {
	ctx := context.TODO()
	var replicas int32 = 1
	statefulSetName := "splunk-stand1-standalone"

	cr := enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stand1",
			Namespace: "test",
		},
	}

	current := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      statefulSetName,
			Namespace: "test",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
		},
	}

	c := spltest.NewMockClient()

	*current.Spec.Replicas = 2
	_, err := IsStatefulSetScalingUpOrDown(ctx, c, &cr, statefulSetName, replicas)
	if err == nil {
		t.Errorf("IsStatefulSetScalingUp should have returned error as we have not yet added statefulset to client.")
	}

	c.AddObject(current)
	_, err = IsStatefulSetScalingUpOrDown(ctx, c, &cr, statefulSetName, replicas)
	if err != nil {
		t.Errorf("IsStatefulSetScalingUp should not have returned error")
	}

	var higherRep int32 = 3
	var lowerRef int32 = 0
	_, err = IsStatefulSetScalingUpOrDown(ctx, c, &cr, statefulSetName, higherRep)
	if err != nil {
		t.Errorf("IsStatefulSetScalingUp should not have returned error")
	}
	_, err = IsStatefulSetScalingUpOrDown(ctx, c, &cr, statefulSetName, lowerRef)
	if err != nil {
		t.Errorf("IsStatefulSetScalingUp should not have returned error")
	}
}

func TestRemoveUnwantedOwnerRefSs(t *testing.T) {
	ctx := context.TODO()
	cr := enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}

	c := spltest.NewMockClient()
	current := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-test-monitoring-console",
			Namespace: "test",
		},
	}
	namespacedName := types.NamespacedName{Namespace: "test", Name: "splunk-test-monitoring-console"}

	err := RemoveUnwantedOwnerRefSs(ctx, c, namespacedName, &cr)
	if err == nil {
		t.Errorf("Expected an error for statefulSet not found")
	}

	c.AddObject(&current)
	err = RemoveUnwantedOwnerRefSs(ctx, c, namespacedName, &cr)
	if err != nil {
		t.Errorf("Unexpected error")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = errors.New(splcommon.Rerr)
	err = RemoveUnwantedOwnerRefSs(ctx, c, namespacedName, &cr)
	if err == nil {
		t.Errorf("Expected error")
	}
}

func TestSplunkStatefulSetStorageLayout(t *testing.T) {
	c := spltest.NewMockClient()
	c.AddObject(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: splutil.GetProbeConfigMapName("test"), Namespace: "test",
	}})
	cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: "test"}}
	spec := &cr.Spec.CommonSplunkSpec
	build := func() *appsv1.StatefulSet {
		t.Helper()
		sts, err := GetSplunkStatefulSet(t.Context(), c, cr, spec, SplunkStandalone, 1, nil)
		require.NoError(t, err)
		return sts
	}
	legacy := build()
	require.Len(t, legacy.Spec.VolumeClaimTemplates, 2)
	assert.Equal(t, "pvc-etc", legacy.Spec.VolumeClaimTemplates[0].Name)
	assert.Equal(t, "pvc-var", legacy.Spec.VolumeClaimTemplates[1].Name)
	assert.Contains(t, legacy.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "pvc-etc", MountPath: "/opt/splunk/etc"})
	assert.Contains(t, legacy.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "pvc-var", MountPath: "/opt/splunk/var"})
	spec.StorageLayout = enterpriseApi.StorageLayoutSeparate
	assert.Equal(t, legacy.Spec, build().Spec)

	spec.StorageLayout = enterpriseApi.StorageLayoutSingle
	spec.SingleVolumeStorageConfig = &enterpriseApi.SingleVolumeStorageConfig{StorageClassName: new("fast"), StorageCapacity: new("120Gi")}
	single := build()
	require.Len(t, single.Spec.VolumeClaimTemplates, 1)
	claim := single.Spec.VolumeClaimTemplates[0]
	assert.Equal(t, "pvc-splunk", claim.Name)
	require.NotNil(t, claim.Spec.StorageClassName)
	assert.Equal(t, "fast", *claim.Spec.StorageClassName)
	assert.True(t, resource.MustParse("120Gi").Equal(claim.Spec.Resources.Requests[corev1.ResourceStorage]))
	assert.Equal(t, legacy.Spec.VolumeClaimTemplates[0].Labels, claim.Labels)
	assert.Contains(t, single.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "pvc-splunk", MountPath: "/opt/splunk/etc", SubPath: "etc"})
	assert.Contains(t, single.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "pvc-splunk", MountPath: "/opt/splunk/var", SubPath: "var"})

	spec.SingleVolumeStorageConfig = nil
	defaultClaim := build().Spec.VolumeClaimTemplates[0]
	assert.Nil(t, defaultClaim.Spec.StorageClassName)
	assert.True(t, resource.MustParse("110Gi").Equal(defaultClaim.Spec.Resources.Requests[corev1.ResourceStorage]))
}

func TestSingleVolumePVCCleanup(t *testing.T) {
	const namespace = "test"
	cr := &enterpriseApi.Standalone{
		TypeMeta:   metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{Name: "cleanup", Namespace: namespace},
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-cleanup-standalone", Namespace: namespace},
		Spec: appsv1.StatefulSetSpec{VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-splunk"},
		}}},
	}
	claim := func(name, instance string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, Labels: map[string]string{"app.kubernetes.io/instance": instance},
		}}
	}
	scaledDown := claim("pvc-splunk-splunk-cleanup-standalone-1", sts.Name)
	remaining := claim("pvc-splunk-splunk-cleanup-standalone-0", sts.Name)
	unrelated := claim("pvc-splunk-splunk-other-standalone-0", "splunk-other-standalone")
	c := fake.NewClientBuilder().WithObjects(scaledDown, remaining, unrelated).Build()

	require.NoError(t, DeleteStatefulSetPodPVCs(t.Context(), c, sts, sts.Name+"-1"))
	require.True(t, k8serrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(scaledDown), &corev1.PersistentVolumeClaim{})))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(remaining), &corev1.PersistentVolumeClaim{}))

	require.NoError(t, DeleteSplunkPvc(t.Context(), cr, c))
	require.True(t, k8serrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(remaining), &corev1.PersistentVolumeClaim{})))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(unrelated), &corev1.PersistentVolumeClaim{}))
}
