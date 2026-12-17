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

package shc

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func newNoahScaleInTestManager(t *testing.T, httpClient *spltest.MockHTTPClient) (*PodManager, *spltest.MockClient, string) {
	t.Helper()

	cr := newTestSHCCR("Up", 0, 0)
	cr.Spec.NoahClusterRef = &corev1.LocalObjectReference{Name: "noah"}
	cr.Status.Members[0].Registered = true
	cr.Status.Members = append(cr.Status.Members,
		enterpriseApi.SearchHeadClusterMemberStatus{
			Name: "splunk-test-shc-search-head-1", Status: "Up", Registered: true,
		},
		enterpriseApi.SearchHeadClusterMemberStatus{
			Name: "splunk-test-shc-search-head-2", Status: "ManualDetention", Registered: true,
			CurrentOperation: enterpriseApi.MemberOperationDraining,
		},
	)
	cr.Status.Captain = cr.Status.Members[0].Name
	cr.Status.CaptainStableSince = time.Now().Unix() - captainStabilizationSeconds - 5

	mgr := newCaptainTransferCheckpointManager(cr, httpClient)
	mockClient := mgr.Client.(*spltest.MockClient)
	mockClient.NotFoundError = k8serrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "missing")
	statefulSetName := "splunk-test-shc-search-head"
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: statefulSetName, Namespace: cr.Namespace, UID: "statefulset-uid"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(3)),
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-splunk"},
			}},
		},
		Status: appsv1.StatefulSetStatus{Replicas: 3},
	}
	mgr.StatefulSet = statefulSet

	podName := fmt.Sprintf("%s-2", statefulSetName)
	var pod corev1.Pod
	if err := mockClient.Get(context.Background(), client.ObjectKey{Namespace: cr.Namespace, Name: podName}, &pod); err != nil {
		t.Fatalf("get source Pod: %v", err)
	}
	pod.UID = "source-pod-uid"
	mockClient.AddObject(&pod)

	return mgr, mockClient, podName
}

func TestNoahScaleInLifecycleResumesAndCompletes(t *testing.T) {
	ctx := context.Background()
	httpClient := &spltest.MockHTTPClient{}
	mgr, mockClient, podName := newNoahScaleInTestManager(t, httpClient)

	ready, err := mgr.PrepareScaleDown(ctx, 2)
	if err != nil || ready {
		t.Errorf("first PrepareScaleDown = %v, %v; want false, nil", ready, err)
	}
	lifecycle := mgr.CR.Status.Lifecycle
	if lifecycle == nil {
		t.Fatal("first reconcile lifecycle is nil; want Preparing")
	}
	if lifecycle.Checkpoint != enterpriseApi.SearchHeadClusterLifecyclePreparing {
		t.Errorf("first reconcile lifecycle checkpoint = %q; want Preparing", lifecycle.Checkpoint)
	}
	if lifecycle.Target.PVCDisposition != enterpriseApi.SearchHeadClusterLifecyclePVCRetain {
		t.Errorf("PVC disposition = %q; want Retain", lifecycle.Target.PVCDisposition)
	}
	if lifecycle.Target.StatefulSetUID != mgr.StatefulSet.UID || lifecycle.Target.SourcePodUID != "source-pod-uid" || lifecycle.Target.PodName != podName {
		t.Errorf("lifecycle target = %+v; want captured StatefulSet and source Pod identities", lifecycle.Target)
	}
	if len(httpClient.GotRequests) != 0 {
		t.Errorf("first reconcile issued %d Splunk requests before persisting preparation", len(httpClient.GotRequests))
	}

	// A fresh manager resumes from the persisted status rather than starting over.
	restartedCR := mgr.CR.DeepCopy()
	mgr = &PodManager{
		Client:          mgr.Client,
		CR:              restartedCR,
		NewSplunkClient: mgr.NewSplunkClient,
		StatefulSet:     mgr.StatefulSet,
	}

	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err != nil || ready {
		t.Errorf("PrepareScaleDown during preparation = %v, %v; want false, nil", ready, err)
	}
	if got := mgr.CR.Status.Lifecycle.PendingAction; got == nil || got.Type != enterpriseApi.SearchHeadClusterLifecycleRemoveMember {
		t.Errorf("pending action = %+v; want RemoveMember", got)
	}

	consensusURL := mgr.managementURI(0) + "/services/shcluster/member/consensus?count=0&output_mode=json"
	consensusRequest, err := http.NewRequest(http.MethodGet, consensusURL, nil)
	if err != nil {
		t.Fatalf("create consensus request: %v", err)
	}
	consensusWithTarget := fmt.Sprintf(`{"entry":[{"content":{"servers_list":"%s,%s,%s"}}]}`,
		mgr.managementURI(0), mgr.managementURI(1), mgr.managementURI(2))
	consensusWithoutTarget := fmt.Sprintf(`{"entry":[{"content":{"servers_list":"%s,%s"}}]}`,
		mgr.managementURI(0), mgr.managementURI(1))
	removeURL := mgr.managementURI(2) + "/services/shcluster/member/consensus/default/remove_server?output_mode=json"
	httpClient.AddHandlers(
		spltest.MockHTTPHandler{Method: http.MethodGet, URL: consensusURL, Status: http.StatusOK, Body: consensusWithTarget},
		spltest.MockHTTPHandler{Method: http.MethodPost, URL: removeURL, Status: http.StatusOK},
	)
	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err != nil || ready {
		t.Errorf("PrepareScaleDown removing member = %v, %v; want false, nil", ready, err)
	}
	if got := mgr.CR.Status.Lifecycle.PendingAction; got == nil || got.Type != enterpriseApi.SearchHeadClusterLifecycleWaitForMemberRemoval {
		t.Errorf("pending action = %+v; want WaitForMemberRemoval", got)
	}
	if len(httpClient.GotRequests) != 2 {
		t.Errorf("member removal issued %d requests; want consensus read and one removal", len(httpClient.GotRequests))
	}

	// Recreate the manager again with the member still in the captain's RAFT
	// membership. It must wait and must not issue the removal request twice.
	restartedCR = mgr.CR.DeepCopy()
	mgr = &PodManager{
		Client:          mgr.Client,
		CR:              restartedCR,
		NewSplunkClient: mgr.NewSplunkClient,
		StatefulSet:     mgr.StatefulSet,
		Operations:      mgr.Operations,
	}
	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err != nil || ready {
		t.Errorf("PrepareScaleDown waiting for member removal = %v, %v; want false, nil", ready, err)
	}
	if got := mgr.CR.Status.Lifecycle.PendingAction; got == nil || got.Type != enterpriseApi.SearchHeadClusterLifecycleWaitForMemberRemoval {
		t.Errorf("pending action while member remains in consensus = %+v; want WaitForMemberRemoval", got)
	}
	if len(httpClient.GotRequests) != 3 {
		t.Errorf("restarted manager issued %d requests; want one additional consensus read", len(httpClient.GotRequests))
	}

	// A transient consensus read failure must leave the durable checkpoint
	// waiting; it must not authorize StatefulSet scale-down.
	httpClient.AddHandler(consensusRequest, http.StatusServiceUnavailable, "", fmt.Errorf("temporary consensus read failure"))
	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err == nil || ready {
		t.Errorf("PrepareScaleDown on consensus read failure = %v, %v; want false and an error", ready, err)
	}
	if got := mgr.CR.Status.Lifecycle.PendingAction; got == nil || got.Type != enterpriseApi.SearchHeadClusterLifecycleWaitForMemberRemoval {
		t.Errorf("pending action after consensus read failure = %+v; want WaitForMemberRemoval", got)
	}

	// The member remains registered in member/info in this Splunk build even
	// after removal from RAFT. Absence from the captain's current servers_list
	// is the confirmation that allows scale-in to continue.
	httpClient.AddHandler(consensusRequest, http.StatusOK, consensusWithoutTarget, nil)
	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err != nil || ready {
		t.Errorf("PrepareScaleDown after member removal = %v, %v; want false, nil", ready, err)
	}
	if got := mgr.CR.Status.Lifecycle.PendingAction; got == nil || got.Type != enterpriseApi.SearchHeadClusterLifecycleSetReplicas {
		t.Errorf("pending action after member removal = %+v; want SetReplicas", got)
	}
	if !mgr.CR.Status.Members[2].Registered {
		t.Error("test precondition changed: member info should still report registered after RAFT removal")
	}
	if len(httpClient.GotRequests) != 5 {
		t.Errorf("scale-in issued %d requests; want four consensus reads and one removal", len(httpClient.GotRequests))
	}
	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err != nil || !ready {
		t.Errorf("PrepareScaleDown for replica update = %v, %v; want true, nil", ready, err)
	}

	*mgr.StatefulSet.Spec.Replicas = 2
	complete, err := mgr.FinishScaleDown(ctx, 2)
	if err != nil || complete {
		t.Errorf("FinishScaleDown after StatefulSet update = %v, %v; want false, nil", complete, err)
	}
	if mgr.CR.Status.Lifecycle == nil {
		t.Fatal("lifecycle was cleared before scale-down postconditions were checked")
	}
	if mgr.CR.Status.Lifecycle.Checkpoint != enterpriseApi.SearchHeadClusterLifecycleScaleDownPending {
		t.Errorf("checkpoint = %q; want ScaleDownPending", mgr.CR.Status.Lifecycle.Checkpoint)
	}

	// A still-present source Pod blocks lifecycle completion. Once it disappears,
	// the lifecycle completes while retaining its PVC.
	complete, err = mgr.FinishScaleDown(ctx, 2)
	if err != nil || complete {
		t.Errorf("FinishScaleDown while Pod exists = %v, %v; want false, nil", complete, err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: mgr.CR.Namespace, Name: podName}}
	if err := mockClient.Delete(ctx, pod); err != nil {
		t.Errorf("delete source Pod in fake client: %v", err)
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Namespace: mgr.CR.Namespace,
		Name:      "pvc-splunk-" + podName,
	}}
	mockClient.AddObject(pvc)
	complete, err = mgr.FinishScaleDown(ctx, 2)
	if err != nil || complete {
		t.Errorf("FinishScaleDown after Pod removal = %v, %v; want false, nil", complete, err)
	}
	if mgr.CR.Status.Lifecycle == nil {
		t.Fatal("lifecycle is nil after Pod removal; cannot check completion timestamp")
	}
	if mgr.CR.Status.Lifecycle.Checkpoint != enterpriseApi.SearchHeadClusterLifecycleCompleted || mgr.CR.Status.Lifecycle.CompletedAt == nil {
		t.Errorf("lifecycle after cleanup = %+v; want Completed with timestamp", mgr.CR.Status.Lifecycle)
	}
	if err := mockClient.Get(ctx, client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}); err != nil {
		t.Errorf("PVC was not retained after lifecycle completion: %v", err)
	}
	complete, err = mgr.FinishScaleDown(ctx, 2)
	if err != nil || complete || mgr.CR.Status.Lifecycle != nil {
		t.Errorf("FinishScaleDown clearing completed record = %v, %v, lifecycle=%+v; want false, nil, nil", complete, err, mgr.CR.Status.Lifecycle)
	}
}

func TestNoahScaleInLifecycleBlocksChangedStatefulSetIdentity(t *testing.T) {
	ctx := context.Background()
	mgr, _, _ := newNoahScaleInTestManager(t, &spltest.MockHTTPClient{})

	ready, err := mgr.PrepareScaleDown(ctx, 2)
	if err != nil || ready {
		t.Fatalf("initial PrepareScaleDown = %v, %v; want false, nil", ready, err)
	}
	mgr.StatefulSet.UID = "replacement-statefulset-uid"
	ready, err = mgr.PrepareScaleDown(ctx, 2)
	if err == nil || ready {
		t.Errorf("PrepareScaleDown after StatefulSet replacement = %v, %v; want false and an error", ready, err)
	}
	if mgr.CR.Status.Lifecycle.Checkpoint != enterpriseApi.SearchHeadClusterLifecycleBlocked {
		t.Errorf("checkpoint = %q; want Blocked", mgr.CR.Status.Lifecycle.Checkpoint)
	}
	if mgr.CR.Status.Lifecycle.Message == "" {
		t.Error("blocked lifecycle has no explanatory message")
	}
}

func TestNoahScaleInFinisherChecksStatefulSetIdentityBeforeEarlyReturn(t *testing.T) {
	ctx := context.Background()
	mgr, _, _ := newNoahScaleInTestManager(t, &spltest.MockHTTPClient{})
	_, err := mgr.PrepareScaleDown(ctx, 2)
	if err != nil {
		t.Fatalf("initial PrepareScaleDown: %v", err)
	}
	mgr.CR.Status.Lifecycle.Checkpoint = enterpriseApi.SearchHeadClusterLifecycleActionPending
	mgr.CR.Status.Lifecycle.PendingAction = &enterpriseApi.SearchHeadClusterLifecyclePendingAction{
		Type: enterpriseApi.SearchHeadClusterLifecycleSetReplicas,
	}
	*mgr.StatefulSet.Spec.Replicas = mgr.CR.Status.Lifecycle.Target.TargetReplicas
	mgr.StatefulSet.Status.Replicas = mgr.CR.Status.Lifecycle.Target.TargetReplicas
	mgr.StatefulSet.UID = "replacement-statefulset-uid"

	complete, err := mgr.FinishScaleDown(ctx, mgr.CR.Status.Lifecycle.Target.TargetReplicas)
	if err == nil || complete {
		t.Errorf("FinishScaleDown after StatefulSet replacement = %v, %v; want false and an error", complete, err)
	}
	if mgr.CR.Status.Lifecycle.Checkpoint != enterpriseApi.SearchHeadClusterLifecycleBlocked {
		t.Errorf("checkpoint = %q; want Blocked", mgr.CR.Status.Lifecycle.Checkpoint)
	}
}

func TestScaleInMemberRemovalObservedRejectsMalformedConsensus(t *testing.T) {
	ctx := context.Background()
	httpClient := &spltest.MockHTTPClient{}
	mgr, _, _ := newNoahScaleInTestManager(t, httpClient)
	consensusURL := mgr.managementURI(0) + "/services/shcluster/member/consensus?count=0&output_mode=json"
	consensusRequest, err := http.NewRequest(http.MethodGet, consensusURL, nil)
	if err != nil {
		t.Fatalf("create consensus request: %v", err)
	}
	httpClient.AddHandler(consensusRequest, http.StatusOK, `{"entry":[{"content":{"servers_list":"https://search-head-0:8089,,https://search-head-1:8089"}}]}`, nil)

	removed, err := mgr.scaleInMemberRemovalObserved(ctx, 2)
	if err == nil || removed {
		t.Errorf("scaleInMemberRemovalObserved = %v, %v; want false and an error", removed, err)
	}
}
