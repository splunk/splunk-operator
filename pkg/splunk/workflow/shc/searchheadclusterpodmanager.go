// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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

package shc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/logging"
	metrics "github.com/splunk/splunk-operator/pkg/splunk/client/metrics"
	splclient "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const defaultSearchHeadDetentionTimeoutSeconds = 3600

// captainTransferTimeoutSeconds bounds transfer retries before falling back
// to detaining and recycling the captain directly.
const captainTransferTimeoutSeconds = 60

type scaleInSourcePodIdentityError struct {
	podName  string
	expected types.UID
	actual   types.UID
}

func (err *scaleInSourcePodIdentityError) Error() string {
	return fmt.Sprintf("scale-in source Pod %s changed UID from %s to %s", err.podName, err.expected, err.actual)
}

// NewSplunkClientFunc is the factory signature used by the SearchHeadCluster pod manager.
type NewSplunkClientFunc func(managementURI, username, password string) *splclient.SplunkClient

// EventPublisher publishes workflow events without coupling the workflow to a
// Kubernetes event implementation.
type EventPublisher interface {
	Normal(context.Context, string, string)
	Warning(context.Context, string, string)
}

// GetEventPublisher is retained as a seam for the existing SearchHeadCluster tests.
var GetEventPublisher = func(ctx context.Context, _ splcommon.MetaObject) EventPublisher {
	publisher, _ := ctx.Value(splcommon.EventPublisherKey).(EventPublisher)
	return publisher
}

// Operations contains the Kubernetes operations required by the pod manager.
// The reconcile package supplies the implementation so this workflow remains
// independent of the Kubernetes operations package.
type Operations struct {
	ApplyStatefulSet                func(context.Context, splcommon.ControllerClient, *appsv1.StatefulSet) (enterpriseApi.Phase, error)
	CheckPodsForTerminalFailures    func(context.Context, splcommon.ControllerClient, *appsv1.StatefulSet) error
	HandleStalePodOrTerminalFailure func(context.Context, splcommon.ControllerClient, *appsv1.StatefulSet) (enterpriseApi.Phase, error, bool)
	UpdateStatefulSetPods           func(context.Context, splcommon.ControllerClient, *appsv1.StatefulSet, splcommon.StatefulSetPodManager, int32) (enterpriseApi.Phase, error)
	PodRevisionMatches              func(context.Context, *appsv1.StatefulSet, string) (bool, error)
	ApplySecret                     func(context.Context, splcommon.ControllerClient, *corev1.Secret) (*corev1.Secret, error)
	DeleteStatefulSetPodPVCs        func(context.Context, splcommon.ControllerClient, *appsv1.StatefulSet, string) error
}

var defaultOperations Operations

// clearDetentionTimer zeroes the cluster-level detention timer fields if they belong to memberName.
// Also resets the active search count gauges to zero so stale values don't persist in Prometheus.
func (mgr *PodManager) clearDetentionTimer(memberName string) {
	if mgr.CR.Status.DetainedMemberName == memberName {
		mgr.CR.Status.DetentionStartTimestamp = 0
		mgr.CR.Status.DetainedMemberName = ""
		mgr.CR.Status.DetainedPodRevision = ""
		metrics.ActiveHistoricalSearchCount.With(prometheus.Labels{
			"sh_name": memberName,
		}).Set(0)
		metrics.ActiveRealtimeSearchCount.With(prometheus.Labels{
			"sh_name": memberName,
		}).Set(0)
	}
}

// clearCaptainTransferWindow clears only the named member's checkpoint.
func (mgr *PodManager) clearCaptainTransferWindow(memberName string) {
	if t := mgr.CR.Status.CaptainTransfer; t != nil && t.MemberName != nil && *t.MemberName == memberName {
		mgr.CR.Status.CaptainTransfer = nil
	}
}

// PodManager is used to manage the pods within a search head cluster.
type PodManager struct {
	Client                   splcommon.ControllerClient
	CR                       *enterpriseApi.SearchHeadCluster
	Secrets                  *corev1.Secret
	NewSplunkClient          NewSplunkClientFunc
	NewObservationClient     NewSplunkClientFunc
	Operations               *Operations
	revisionStatefulSet      *appsv1.StatefulSet
	ClientRouting            *ClientRouting
	clientRoutingStatefulSet *appsv1.StatefulSet
	clientRoutingPodUID      map[string]types.UID
	clientWithdrawnMember    string
	StatefulSet              *appsv1.StatefulSet
}

// NewPodManager creates a pod manager. The variable is retained as a test seam.
var NewPodManager = func(client splcommon.ControllerClient, cr *enterpriseApi.SearchHeadCluster, secret *corev1.Secret, newSplunkClient, newObservationClient NewSplunkClientFunc, operations Operations) PodManager {
	mgr := PodManager{
		CR:                   cr,
		Secrets:              secret,
		NewSplunkClient:      newSplunkClient,
		NewObservationClient: newObservationClient,
		Client:               client,
		Operations:           &operations,
	}
	return mgr
}

func (mgr *PodManager) operationSet() Operations {
	if mgr.Operations != nil {
		return *mgr.Operations
	}
	return defaultOperations
}

// Update for PodManager handles all updates for a statefulset of search heads
func (mgr *PodManager) Update(ctx context.Context, c splcommon.ControllerClient, statefulSet *appsv1.StatefulSet, desiredReplicas int32) (enterpriseApi.Phase, error) {
	logger := logging.FromContext(ctx).With("func", "searchHeadClusterPodManager.Update")

	// Assign client
	if mgr.Client == nil {
		mgr.Client = c
	}
	mgr.StatefulSet = statefulSet

	// Finish the currently persisted operation before honoring newer desired
	// replicas. This keeps a spec change from retargeting an in-flight scale-in.
	if lifecycle := mgr.CR.Status.Lifecycle; lifecycle != nil && lifecycle.Kind == enterpriseApi.SearchHeadClusterLifecycleScaleIn {
		desiredReplicas = lifecycle.Target.TargetReplicas
	}

	// Get event publisher from context
	eventPublisher := GetEventPublisher(ctx, mgr.CR)

	// Track last successful replica count to emit scale events after completion
	previousReadyReplicas := mgr.CR.Status.ReadyReplicas

	ops := mgr.operationSet()
	// update statefulset, if necessary
	if ops.ApplyStatefulSet == nil || ops.CheckPodsForTerminalFailures == nil || ops.HandleStalePodOrTerminalFailure == nil || ops.UpdateStatefulSetPods == nil {
		return enterpriseApi.PhaseError, fmt.Errorf("SHC StatefulSet operations are not configured")
	}
	applyPhase, err := ops.ApplyStatefulSet(ctx, mgr.Client, statefulSet)
	if err != nil {
		return enterpriseApi.PhaseError, err
	}
	if applyPhase == enterpriseApi.PhaseUpdating && (mgr.ClientRouting != nil || ops.PodRevisionMatches != nil) {
		// The StatefulSet cache and controller status can still describe the
		// old template immediately after the write. Act on the next reconcile.
		return enterpriseApi.PhaseUpdating, nil
	}

	// for now pass the targetPodName as empty since we are going to fill it in ApplyShcSecret
	podExecClient := splutil.GetPodExecClient(mgr.Client, mgr.CR, "")

	// Check if a recycle of shc pods is necessary(due to shc_secret mismatch with namespace scoped secret)
	err = ApplyShcSecret(ctx, mgr, desiredReplicas, podExecClient)
	if err != nil {
		return enterpriseApi.PhaseError, err
	}

	// update CR status with SHC information
	err = mgr.UpdateStatus(ctx, statefulSet)
	routingReady := true
	if err == nil && mgr.ClientRouting != nil {
		ready, routingErr := mgr.reconcileClientRouting(ctx, statefulSet)
		if routingErr != nil {
			return enterpriseApi.PhaseError, fmt.Errorf("reconcile search-head client routing: %w", routingErr)
		}
		routingReady = ready
	}
	captainElected := mgr.CR.Status.Captain != "" && mgr.CR.Status.CaptainReady
	if !routingReady || err != nil || mgr.CR.Status.ReadyReplicas == 0 || !mgr.CR.Status.Initialized || !captainElected || !mgr.CR.Status.MinPeersJoined {
		if phase, termErr, handled := ops.HandleStalePodOrTerminalFailure(ctx, c, statefulSet); handled {
			return phase, termErr
		}
		if !routingReady {
			return enterpriseApi.PhasePending, nil
		}
		logger.InfoContext(ctx, "SearchHeadCluster is not ready", "error", err)
		// A scale up/down can already be underway even while captain election
		// is in flight (e.g. the member being recycled was the captain). Report
		// the transient phase from replica counts alone so callers don't see a
		// false Pending for the whole election window; PrepareScaleDown/Recycle
		// still won't run until CaptainReady returns true on a later reconcile.
		if mgr.CR.Status.ReadyReplicas > desiredReplicas {
			return enterpriseApi.PhaseScalingDown, nil
		}
		if mgr.CR.Status.ReadyReplicas > 0 && mgr.CR.Status.ReadyReplicas < desiredReplicas {
			return enterpriseApi.PhaseScalingUp, nil
		}
		return enterpriseApi.PhasePending, nil
	}

	// manage scaling and updates
	phase, err := ops.UpdateStatefulSetPods(ctx, mgr.Client, statefulSet, mgr, desiredReplicas)
	if err != nil {
		return phase, err
	}

	// Emit scale events when phase is ready and ready replicas changed to match desired
	if phase == enterpriseApi.PhaseReady {
		if desiredReplicas > previousReadyReplicas && mgr.CR.Status.ReadyReplicas == desiredReplicas {
			if eventPublisher != nil {
				eventPublisher.Normal(ctx, splcommon.EventReasonScaledUp,
					fmt.Sprintf("Successfully scaled %s up from %d to %d replicas", mgr.CR.GetName(), previousReadyReplicas, desiredReplicas))
			}
		} else if desiredReplicas < previousReadyReplicas && mgr.CR.Status.ReadyReplicas == desiredReplicas {
			if eventPublisher != nil {
				eventPublisher.Normal(ctx, splcommon.EventReasonScaledDown,
					fmt.Sprintf("Successfully scaled %s down from %d to %d replicas", mgr.CR.GetName(), previousReadyReplicas, desiredReplicas))
			}
		}
	}

	return phase, nil
}

// PrepareScaleDown prepares a search-head member for scale-down. Noah mode
// persists the exact operation and target before performing member-removal or
// StatefulSet actions; classic mode keeps its existing path.
func (mgr *PodManager) PrepareScaleDown(ctx context.Context, n int32) (bool, error) {
	if mgr.CR.Spec.NoahEnabled() {
		return mgr.prepareNoahScaleDown(ctx, n)
	}
	return mgr.prepareClassicScaleDown(ctx, n)
}

func (mgr *PodManager) prepareClassicScaleDown(ctx context.Context, n int32) (bool, error) {
	logger := logging.FromContext(ctx).With("func", "PrepareScaleDown")
	memberName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, mgr.CR.GetName(), n)
	if withdrawn := mgr.clientWithdrawnMember; withdrawn != "" && withdrawn != memberName {
		for i, member := range mgr.CR.Status.Members {
			if member.Name == withdrawn {
				// Scaling takes precedence over recycling. Release the prior
				// member before withdrawing a different Pod for scale-in.
				_, err := mgr.FinishRecycle(ctx, int32(i))
				return false, err
			}
		}
	}
	// start by quarantining the pod
	result, err := mgr.PrepareRecycle(ctx, n)
	if err != nil || !result {
		return result, err
	}

	// pod is quarantined; decommission it
	logger.WarnContext(ctx, "member leaving SearchHeadCluster",
		"member", memberName,
		"remaining_count", len(mgr.CR.Status.Members)-1)

	mgr.CR.Status.Members[n].CurrentOperation = enterpriseApi.MemberOperationRemoving
	mgr.CR.Status.Members[n].OperationStartTimestamp = time.Now().Unix()

	c := mgr.getClient(ctx, n)
	err = c.RemoveSearchHeadClusterMember()
	if err != nil {
		return false, err
	}

	// FinishRecycle is never called on the scale-down path; clear timer fields only after
	// RemoveSearchHeadClusterMember succeeds to avoid resetting the clock on a transient failure.
	mgr.clearDetentionTimer(memberName)
	mgr.clearCaptainTransferWindow(memberName)

	// all done -> ok to scale down the statefulset
	return true, nil
}

func (mgr *PodManager) prepareNoahScaleDown(ctx context.Context, n int32) (bool, error) {
	lifecycle := mgr.CR.Status.Lifecycle
	if lifecycle == nil {
		created, err := mgr.newScaleInLifecycle(ctx, n)
		if err != nil {
			return false, err
		}
		mgr.CR.Status.Lifecycle = created
		return false, nil
	}

	if err := mgr.validateScaleInLifecycle(n); err != nil {
		return false, mgr.blockScaleInLifecycle(err)
	}
	if lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecyclePreparing || lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecycleActionPending {
		if err := mgr.validateScaleInSourcePod(ctx); err != nil {
			var identityErr *scaleInSourcePodIdentityError
			if errors.As(err, &identityErr) {
				return false, mgr.blockScaleInLifecycle(err)
			}
			return false, err
		}
	}

	switch lifecycle.Checkpoint {
	case enterpriseApi.SearchHeadClusterLifecyclePreparing:
		ready, err := mgr.PrepareRecycle(ctx, n)
		if err != nil || !ready {
			return false, err
		}
		mgr.setScaleInLifecycleAction(enterpriseApi.SearchHeadClusterLifecycleRemoveMember)
		return false, nil

	case enterpriseApi.SearchHeadClusterLifecycleActionPending:
		if lifecycle.PendingAction == nil {
			return false, mgr.blockScaleInLifecycle(fmt.Errorf("scale-in lifecycle has no pending action"))
		}
		switch lifecycle.PendingAction.Type {
		case enterpriseApi.SearchHeadClusterLifecycleRemoveMember:
			removed, err := mgr.scaleInMemberRemovalObserved(ctx, n)
			if err != nil {
				return false, err
			}
			if removed {
				mgr.setScaleInLifecycleAction(enterpriseApi.SearchHeadClusterLifecycleSetReplicas)
				return false, nil
			}
			member := &mgr.CR.Status.Members[n]
			member.CurrentOperation = enterpriseApi.MemberOperationRemoving
			if member.OperationStartTimestamp == 0 {
				member.OperationStartTimestamp = time.Now().Unix()
			}
			if err := mgr.getClient(ctx, n).RemoveSearchHeadClusterMember(); err != nil {
				return false, err
			}
			mgr.setScaleInLifecycleAction(enterpriseApi.SearchHeadClusterLifecycleWaitForMemberRemoval)
			return false, nil

		case enterpriseApi.SearchHeadClusterLifecycleWaitForMemberRemoval:
			removed, err := mgr.scaleInMemberRemovalObserved(ctx, n)
			if err != nil {
				return false, err
			}
			if removed {
				mgr.setScaleInLifecycleAction(enterpriseApi.SearchHeadClusterLifecycleSetReplicas)
			}
			return false, nil

		case enterpriseApi.SearchHeadClusterLifecycleSetReplicas:
			return true, nil

		default:
			return false, mgr.blockScaleInLifecycle(fmt.Errorf("unsupported scale-in action %q", lifecycle.PendingAction.Type))
		}

	case enterpriseApi.SearchHeadClusterLifecycleScaleDownPending:
		return true, nil

	case enterpriseApi.SearchHeadClusterLifecycleCompleted:
		mgr.CR.Status.Lifecycle = nil
		return false, nil

	case enterpriseApi.SearchHeadClusterLifecycleBlocked:
		return false, fmt.Errorf("SHC scale-in lifecycle is blocked: %s", lifecycle.Message)

	default:
		return false, mgr.blockScaleInLifecycle(fmt.Errorf("unsupported scale-in checkpoint %q", lifecycle.Checkpoint))
	}
}

func (mgr *PodManager) newScaleInLifecycle(ctx context.Context, n int32) (*enterpriseApi.SearchHeadClusterLifecycleStatus, error) {
	if mgr.StatefulSet == nil || mgr.StatefulSet.UID == "" {
		return nil, fmt.Errorf("cannot start SHC scale-in without a StatefulSet UID")
	}
	if n < 0 || n >= int32(len(mgr.CR.Status.Members)) {
		return nil, fmt.Errorf("scale-in ordinal %d is outside the observed SHC members", n)
	}
	if mgr.StatefulSet.Status.Replicas != n+1 {
		return nil, fmt.Errorf("cannot start SHC scale-in for ordinal %d: observed replicas=%d", n, mgr.StatefulSet.Status.Replicas)
	}
	memberName := mgr.CR.Status.Members[n].Name
	if memberName == "" {
		return nil, fmt.Errorf("cannot start SHC scale-in for ordinal %d without an observed member name", n)
	}
	podName := fmt.Sprintf("%s-%d", mgr.StatefulSet.Name, n)
	pod := &corev1.Pod{}
	if err := mgr.Client.Get(ctx, types.NamespacedName{Namespace: mgr.StatefulSet.Namespace, Name: podName}, pod); err != nil {
		return nil, fmt.Errorf("get scale-in source Pod %s: %w", podName, err)
	}
	if pod.UID == "" {
		return nil, fmt.Errorf("cannot start SHC scale-in for Pod %s without a Pod UID", podName)
	}
	now := metav1.Now()
	return &enterpriseApi.SearchHeadClusterLifecycleStatus{
		Kind:       enterpriseApi.SearchHeadClusterLifecycleScaleIn,
		Checkpoint: enterpriseApi.SearchHeadClusterLifecyclePreparing,
		Generation: mgr.CR.Generation,
		Target: enterpriseApi.SearchHeadClusterLifecycleTarget{
			StatefulSetUID:    mgr.StatefulSet.UID,
			SourceReplicas:    n + 1,
			TargetReplicas:    n,
			RequestedReplicas: mgr.CR.Spec.Replicas,
			MemberName:        memberName,
			PodName:           podName,
			SourcePodUID:      pod.UID,
			PVCDisposition:    enterpriseApi.SearchHeadClusterLifecyclePVCRetain,
		},
		StartedAt:          now,
		LastTransitionTime: now,
	}, nil
}

func (mgr *PodManager) validateScaleInLifecycle(n int32) error {
	lifecycle := mgr.CR.Status.Lifecycle
	if lifecycle.Kind != enterpriseApi.SearchHeadClusterLifecycleScaleIn {
		return fmt.Errorf("unsupported SHC lifecycle operation %q", lifecycle.Kind)
	}
	if mgr.StatefulSet == nil || lifecycle.Target.StatefulSetUID == "" || mgr.StatefulSet.UID != lifecycle.Target.StatefulSetUID {
		return fmt.Errorf("scale-in StatefulSet identity changed while the operation was active")
	}
	if lifecycle.Target.TargetReplicas != n || lifecycle.Target.SourceReplicas != n+1 {
		return fmt.Errorf("scale-in target changed while the operation was active")
	}
	if n >= int32(len(mgr.CR.Status.Members)) || mgr.CR.Status.Members[n].Name != lifecycle.Target.MemberName {
		return fmt.Errorf("scale-in member identity changed while the operation was active")
	}
	if lifecycle.Target.PodName == "" || lifecycle.Target.MemberName == "" || lifecycle.Target.SourcePodUID == "" {
		return fmt.Errorf("scale-in lifecycle has an incomplete member identity")
	}
	if lifecycle.Target.PVCDisposition != enterpriseApi.SearchHeadClusterLifecyclePVCDelete && lifecycle.Target.PVCDisposition != enterpriseApi.SearchHeadClusterLifecyclePVCRetain {
		return fmt.Errorf("scale-in lifecycle has unsupported PVC disposition %q", lifecycle.Target.PVCDisposition)
	}
	return nil
}

func (mgr *PodManager) validateScaleInSourcePod(ctx context.Context) error {
	lifecycle := mgr.CR.Status.Lifecycle
	pod := &corev1.Pod{}
	err := mgr.Client.Get(ctx, types.NamespacedName{Namespace: mgr.StatefulSet.Namespace, Name: lifecycle.Target.PodName}, pod)
	if err != nil {
		return fmt.Errorf("get scale-in source Pod %s: %w", lifecycle.Target.PodName, err)
	}
	if pod.UID != lifecycle.Target.SourcePodUID {
		return &scaleInSourcePodIdentityError{
			podName:  lifecycle.Target.PodName,
			expected: lifecycle.Target.SourcePodUID,
			actual:   pod.UID,
		}
	}
	return nil
}

func (mgr *PodManager) scaleInMemberRemovalObserved(ctx context.Context, targetOrdinal int32) (bool, error) {
	var captainOrdinal int32 = -1
	for ordinal, member := range mgr.CR.Status.Members {
		if isCaptainMember(mgr.CR.Status.Captain, member.Name) {
			captainOrdinal = int32(ordinal)
			break
		}
	}
	if captainOrdinal < 0 {
		return false, fmt.Errorf("current captain %q is not present in SearchHeadCluster member status", mgr.CR.Status.Captain)
	}

	consensus, err := mgr.getClient(ctx, captainOrdinal).GetSearchHeadClusterConsensusInfo()
	if err != nil {
		return false, err
	}
	servers := strings.Split(consensus.ServersList, ",")
	targetURI := mgr.managementURI(targetOrdinal)
	for _, server := range servers {
		server = strings.TrimSpace(server)
		if server == "" {
			return false, fmt.Errorf("captain %q returned an empty member in SHC consensus servers_list", mgr.CR.Status.Captain)
		}
		if server == targetURI {
			return false, nil
		}
	}
	return true, nil
}

func (mgr *PodManager) setScaleInLifecycleAction(action enterpriseApi.SearchHeadClusterLifecycleActionType) {
	lifecycle := mgr.CR.Status.Lifecycle
	lifecycle.Checkpoint = enterpriseApi.SearchHeadClusterLifecycleActionPending
	lifecycle.PendingAction = &enterpriseApi.SearchHeadClusterLifecyclePendingAction{Type: action}
	lifecycle.LastTransitionTime = metav1.Now()
}

func (mgr *PodManager) blockScaleInLifecycle(err error) error {
	lifecycle := mgr.CR.Status.Lifecycle
	lifecycle.Checkpoint = enterpriseApi.SearchHeadClusterLifecycleBlocked
	lifecycle.PendingAction = nil
	lifecycle.Message = err.Error()
	lifecycle.LastTransitionTime = metav1.Now()
	return err
}

// DeletePVCsOnScaleDown returns the PVC disposition captured by the active
// Noah scale-in. Classic SHCs retain the shared StatefulSet path's legacy
// delete behavior.
func (mgr *PodManager) DeletePVCsOnScaleDown(_ context.Context, n int32, podName string) (bool, error) {
	if !mgr.CR.Spec.NoahEnabled() {
		return true, nil
	}
	if err := mgr.validateScaleInLifecycle(n); err != nil {
		return false, mgr.blockScaleInLifecycle(err)
	}
	target := mgr.CR.Status.Lifecycle.Target
	if target.PodName != podName {
		return false, mgr.blockScaleInLifecycle(fmt.Errorf("PVC disposition target %q does not match scale-down Pod %q", target.PodName, podName))
	}
	return target.PVCDisposition == enterpriseApi.SearchHeadClusterLifecyclePVCDelete, nil
}

// FinishScaleDown completes the durable Noah scale-in after Kubernetes has
// removed the source Pod and the captured PVC disposition has been applied.
func (mgr *PodManager) FinishScaleDown(ctx context.Context, ordinal int32) (bool, error) {
	lifecycle := mgr.CR.Status.Lifecycle
	if lifecycle == nil {
		return true, nil
	}
	if lifecycle.Kind != enterpriseApi.SearchHeadClusterLifecycleScaleIn {
		return false, fmt.Errorf("unsupported SHC lifecycle operation %q", lifecycle.Kind)
	}
	if lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecycleBlocked {
		return false, fmt.Errorf("SHC scale-in lifecycle is blocked: %s", lifecycle.Message)
	}
	if lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecycleCompleted {
		mgr.CR.Status.Lifecycle = nil
		return false, nil
	}
	if mgr.StatefulSet == nil || mgr.StatefulSet.UID != lifecycle.Target.StatefulSetUID {
		return false, mgr.blockScaleInLifecycle(fmt.Errorf("scale-in StatefulSet identity changed before completion"))
	}
	if lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecyclePreparing ||
		(lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecycleActionPending && lifecycle.PendingAction != nil &&
			(lifecycle.PendingAction.Type == enterpriseApi.SearchHeadClusterLifecycleRemoveMember || lifecycle.PendingAction.Type == enterpriseApi.SearchHeadClusterLifecycleWaitForMemberRemoval)) {
		return true, nil
	}
	setReplicasPendingAtSourceCount := lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecycleActionPending &&
		lifecycle.PendingAction != nil && lifecycle.PendingAction.Type == enterpriseApi.SearchHeadClusterLifecycleSetReplicas &&
		ordinal == lifecycle.Target.SourceReplicas
	if ordinal != lifecycle.Target.TargetReplicas && !setReplicasPendingAtSourceCount {
		return false, mgr.blockScaleInLifecycle(fmt.Errorf("scale-in finisher ordinal %d does not match target %d", ordinal, lifecycle.Target.TargetReplicas))
	}
	if lifecycle.Checkpoint == enterpriseApi.SearchHeadClusterLifecycleActionPending && lifecycle.PendingAction != nil && lifecycle.PendingAction.Type == enterpriseApi.SearchHeadClusterLifecycleSetReplicas {
		if mgr.StatefulSet.Spec.Replicas == nil || *mgr.StatefulSet.Spec.Replicas != lifecycle.Target.TargetReplicas {
			return true, nil
		}
		now := metav1.Now()
		lifecycle.Checkpoint = enterpriseApi.SearchHeadClusterLifecycleScaleDownPending
		lifecycle.PendingAction = nil
		lifecycle.LastTransitionTime = now
		return false, nil
	}
	if lifecycle.Checkpoint != enterpriseApi.SearchHeadClusterLifecycleScaleDownPending {
		return false, fmt.Errorf("unsupported scale-in checkpoint %q", lifecycle.Checkpoint)
	}
	pod := &corev1.Pod{}
	err := mgr.Client.Get(ctx, types.NamespacedName{Namespace: mgr.StatefulSet.Namespace, Name: lifecycle.Target.PodName}, pod)
	if err == nil {
		if pod.UID != lifecycle.Target.SourcePodUID {
			return false, mgr.blockScaleInLifecycle(fmt.Errorf("scale-in source Pod %s was replaced with UID %s", lifecycle.Target.PodName, pod.UID))
		}
		return false, nil
	}
	if !k8serrors.IsNotFound(err) {
		return false, fmt.Errorf("get scale-in source Pod %s: %w", lifecycle.Target.PodName, err)
	}

	if lifecycle.Target.PVCDisposition == enterpriseApi.SearchHeadClusterLifecyclePVCDelete {
		ops := mgr.operationSet()
		if ops.DeleteStatefulSetPodPVCs == nil {
			return false, fmt.Errorf("SHC StatefulSet PVC deletion is not configured")
		}
		if err := ops.DeleteStatefulSetPodPVCs(ctx, mgr.Client, mgr.StatefulSet, lifecycle.Target.PodName); err != nil {
			return false, err
		}
		remaining, err := mgr.scaleInPVCsRemain(ctx, lifecycle.Target.PodName)
		if err != nil {
			return false, err
		}
		if remaining {
			return false, nil
		}
	} else if lifecycle.Target.PVCDisposition != enterpriseApi.SearchHeadClusterLifecyclePVCRetain {
		return false, mgr.blockScaleInLifecycle(fmt.Errorf("unsupported PVC disposition %q", lifecycle.Target.PVCDisposition))
	}

	now := metav1.Now()
	lifecycle.Checkpoint = enterpriseApi.SearchHeadClusterLifecycleCompleted
	lifecycle.PendingAction = nil
	lifecycle.CompletedAt = &now
	lifecycle.LastTransitionTime = now
	return false, nil
}

func (mgr *PodManager) scaleInPVCsRemain(ctx context.Context, podName string) (bool, error) {
	for _, claimTemplate := range mgr.StatefulSet.Spec.VolumeClaimTemplates {
		pvcName := fmt.Sprintf("%s-%s", claimTemplate.Name, podName)
		pvc := &corev1.PersistentVolumeClaim{}
		err := mgr.Client.Get(ctx, types.NamespacedName{Namespace: mgr.StatefulSet.Namespace, Name: pvcName}, pvc)
		if err == nil {
			return true, nil
		}
		if !k8serrors.IsNotFound(err) {
			return false, fmt.Errorf("get scale-in PVC %s: %w", pvcName, err)
		}
	}
	return false, nil
}

// DeferRecycle defers the current captain until other members have rolled
// and rejoined, unless its own recycle has already started.
func (mgr *PodManager) DeferRecycle(ctx context.Context, n int32, updateRevision string) (bool, error) {
	if n < 0 || n >= int32(len(mgr.CR.Status.Members)) {
		return false, nil
	}
	member := mgr.CR.Status.Members[n]
	if mgr.clientWithdrawnMember != "" {
		return member.Name != mgr.clientWithdrawnMember, nil
	}
	isCaptain := isCaptainMember(mgr.CR.Status.Captain, member.Name)
	alreadyStartedOwnRecycle := member.Status == "ManualDetention" ||
		(mgr.ClientRouting != nil && member.CurrentOperation == enterpriseApi.MemberOperationDetaining)
	if !isCaptain || alreadyStartedOwnRecycle {
		return false, nil
	}

	matchRevision := mgr.operationSet().PodRevisionMatches
	others := 0
	for i, other := range mgr.CR.Status.Members {
		if int32(i) == n {
			continue
		}
		if matchRevision != nil && mgr.revisionStatefulSet != nil && other.Status == "Up" && other.PodRevision != updateRevision {
			matches, err := matchRevision(ctx, mgr.revisionStatefulSet, other.PodRevision)
			if err != nil {
				return false, err
			}
			if matches {
				continue
			}
		}
		if memberNeedsRecycle(other.PodRevision, updateRevision, other.Status) {
			others++
		}
	}

	return shouldDeferCaptainRecycle(isCaptain, alreadyStartedOwnRecycle, others), nil
}

// PrepareRecycle for PodManager prepares search head pod to be recycled for updates; it returns true when ready
func (mgr *PodManager) PrepareRecycle(ctx context.Context, n int32) (bool, error) {
	logger := logging.FromContext(ctx).With("func", "PrepareRecycle")
	memberName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, mgr.CR.GetName(), n)

	// Do not start recycling another member — including via scale-down, which
	// calls this too — until the captain has held stable for a minimum
	// settle duration. Without this, recycling the captain and then
	// immediately recycling the next member could happen back-to-back with
	// no confirmation the newly elected captain actually held.
	if !captainStable(mgr.CR.Status.Captain, mgr.CR.Status.CaptainStableSince, time.Now()) {
		logger.InfoContext(ctx, "waiting for captain to stabilize before recycling another member",
			"memberName", memberName,
			"captain", mgr.CR.Status.Captain,
			"captainStableSince", mgr.CR.Status.CaptainStableSince)
		return false, nil
	}

	status := mgr.CR.Status.Members[n].Status
	// Transfer before upgrade initialization or detention, including on scale-down.
	// Recheck the observed captain each reconcile; after the timeout, accept the
	// direct-recycle fallback and its involuntary-election risk.
	// Detained members must finish draining without rearming the transfer window.
	if status == "Up" && isCaptainMember(mgr.CR.Status.Captain, memberName) {
		window := nextCaptainTransferWindow(mgr.CR.Status.CaptainTransfer, memberName, time.Now())
		if time.Now().Unix()-*window.StartTimestamp < captainTransferTimeoutSeconds {
			mgr.CR.Status.CaptainTransfer = window

			target := mgr.lowestUpMemberOrdinal(n)
			logger.InfoContext(ctx, "transferring captaincy away from member about to be disrupted",
				"memberName", memberName, "targetOrdinal", target)
			// Transfer is the first step of Detaining; actual detention refreshes its timestamp.
			mgr.CR.Status.Members[n].CurrentOperation = enterpriseApi.MemberOperationDetaining
			mgr.CR.Status.Members[n].OperationStartTimestamp = time.Now().Unix()

			c := mgr.getClient(ctx, n)
			// Best effort: clear this member's preference before transferring.
			// The write may not affect live election logic; the timeout still bounds retries.
			if err := c.SetPreferredCaptain(false); err != nil {
				logger.WarnContext(ctx, "unable to clear preferred_captain before transferring captaincy; proceeding with the transfer anyway",
					"memberName", memberName, "error", err)
			}
			if err := c.TransferSearchHeadCaptain(mgr.managementURI(target)); err != nil {
				return false, err
			}
			return false, nil
		}
		logger.WarnContext(ctx, "captain transfer did not take effect in time, recycling the captain's pod directly instead",
			"memberName", memberName, "timeoutSeconds", captainTransferTimeoutSeconds)
		if eventPublisher := GetEventPublisher(ctx, mgr.CR); eventPublisher != nil {
			eventPublisher.Warning(ctx, splcommon.EventReasonCaptainTransferTimeoutForced,
				fmt.Sprintf("Captain transfer away from %s did not take effect within %ds; recycling its pod directly", memberName, captainTransferTimeoutSeconds))
		} else {
			logger.WarnContext(ctx, "event publisher unavailable, skipping CaptainTransferTimeoutForced event", "memberName", memberName)
		}
	}

	if status == "Up" {
		// Clear any stale timer from a prior recycle episode before starting a new one.
		// This handles the case where a timeout-forced recycle left a non-zero timestamp
		// that was never cleared by FinishRecycle (e.g. a new revision arrived before
		// the pod returned to Up and FinishRecycle was skipped).
		mgr.clearDetentionTimer(memberName)
		mgr.CR.Status.Members[n].CurrentOperation = enterpriseApi.MemberOperationDetaining
		mgr.CR.Status.Members[n].OperationStartTimestamp = time.Now().Unix()
	}
	if mgr.ClientRouting != nil && (status == "Up" || status == "ManualDetention") {
		pod, err := mgr.clientRoutingPod(ctx, memberName)
		if err != nil || pod == nil {
			return false, err
		}
		// Routing reconciliation enrolls new members and withdraws members
		// already in detention. Wait for its write to reach the Pod cache.
		serving := pod.Labels[ClientServingLabel]
		if serving == "" || (status == "ManualDetention" && serving != clientWithdrawn) {
			return false, nil
		}
		withdrawn, err := mgr.withdrawClientEndpoint(ctx, pod)
		if err != nil || !withdrawn {
			return false, err
		}
	}

	switch status {
	case "Up":
		// Do not restore preferred_captain before removal: the member could reclaim captaincy.
		// Restart configuration owns any later preference assignment.
		c := mgr.getClient(ctx, n)
		// Detain search head
		logger.InfoContext(ctx, "detaining SearchHeadCluster member", "memberName", memberName)

		podExecClient := splutil.GetPodExecClient(mgr.Client, mgr.CR, splutil.GetApplicablePodNameForK8Probes(mgr.CR, n))

		err := splutil.SetProbeLevelOnSplunkPod(ctx, podExecClient, livenessProbeLevelOne)

		if err != nil {
			// During the Recycle, our reconcile loop is entered multiple times. If the Pod is already down,
			// there is a chance of readiness probe failing, in which case, even the podExec will not be successful.
			// So, just log the message, and ignore the error.
			logger.WarnContext(ctx, "setting Probe level failed. Probably, the Pod is already down", "memberName", memberName)
		}

		logger.InfoContext(ctx, "initializes rolling upgrade process")
		err = c.InitiateUpgrade()

		if err != nil {
			logger.ErrorContext(ctx, "initialization of rolling upgrade failed", "error", err)
			return false, err
		}

		if isNewUpgradeWindow(mgr.CR.Status.UpgradeStartTimestamp, mgr.CR.Status.UpgradeEndTimestamp) {
			currentTime := time.Now().Unix()
			mgr.CR.Status.UpgradeStartTimestamp = currentTime

			metrics.UpgradeStartTime.Set(float64(currentTime))

			mgr.CR.Status.UpgradePhase = enterpriseApi.UpgradePhaseUpgrading
		}

		return false, c.SetSearchHeadDetention(true)

	case "ManualDetention":

		metrics.ActiveHistoricalSearchCount.With(prometheus.Labels{
			"sh_name": mgr.CR.Status.Members[n].Name,
		}).Set(float64(mgr.CR.Status.Members[n].ActiveHistoricalSearchCount))

		metrics.ActiveRealtimeSearchCount.With(prometheus.Labels{
			"sh_name": mgr.CR.Status.Members[n].Name,
		}).Set(float64(mgr.CR.Status.Members[n].ActiveRealtimeSearchCount))

		timeout := effectiveDetentionTimeoutSeconds(mgr.CR.Spec.DetentionTimeoutSeconds)

		now := time.Now()
		window := nextDetentionWindow(
			DetentionWindow{
				StartTimestamp: mgr.CR.Status.DetentionStartTimestamp,
				MemberName:     mgr.CR.Status.DetainedMemberName,
				PodRevision:    mgr.CR.Status.DetainedPodRevision,
			},
			memberName,
			mgr.CR.Status.Members[n].PodRevision,
			now,
		)
		mgr.CR.Status.DetentionStartTimestamp = window.StartTimestamp
		mgr.CR.Status.DetainedMemberName = window.MemberName
		mgr.CR.Status.DetainedPodRevision = window.PodRevision
		mgr.CR.Status.Members[n].CurrentOperation = enterpriseApi.MemberOperationDraining
		mgr.CR.Status.Members[n].OperationStartTimestamp = window.StartTimestamp

		activeSearches := activeSearchCount(
			mgr.CR.Status.Members[n].ActiveHistoricalSearchCount,
			mgr.CR.Status.Members[n].ActiveRealtimeSearchCount,
		)
		timeElapsed := now.Unix() - window.StartTimestamp

		if activeSearches <= 0 {
			logger.InfoContext(ctx, "detention complete", "memberName", memberName)
			mgr.clearDetentionTimer(memberName)
			mgr.CR.Status.Members[n].CurrentOperation = enterpriseApi.MemberOperationRecycling
			mgr.CR.Status.Members[n].OperationStartTimestamp = now.Unix()
			return true, nil
		}

		if detentionTimedOut(window, timeout, now) {
			logger.WarnContext(ctx, "detention timeout exceeded; forcing recycle",
				"memberName", memberName,
				"elapsedSeconds", timeElapsed,
				"timeoutSeconds", timeout,
				"activeHistoricalSearchCount", mgr.CR.Status.Members[n].ActiveHistoricalSearchCount,
				"activeRealtimeSearchCount", mgr.CR.Status.Members[n].ActiveRealtimeSearchCount)
			eventPublisher := GetEventPublisher(ctx, mgr.CR)
			if eventPublisher != nil {
				eventPublisher.Warning(ctx, splcommon.EventReasonDetentionTimeoutForced,
					fmt.Sprintf("Member %s forced recycle after %ds in detention with %d active searches",
						memberName, timeElapsed, activeSearches))
			} else {
				logger.WarnContext(ctx, "event publisher unavailable, skipping DetentionTimeoutForced event",
					"memberName", memberName)
			}
			mgr.CR.Status.Members[n].CurrentOperation = enterpriseApi.MemberOperationRecycling
			mgr.CR.Status.Members[n].OperationStartTimestamp = now.Unix()
			return true, nil
		}

		logger.InfoContext(ctx, "waiting for active searches to complete",
			"memberName", memberName,
			"activeSearches", activeSearches,
			"elapsedSeconds", timeElapsed,
			"timeoutSeconds", timeout)

		return false, nil

	case "": // this can happen after the member has already been recycled and we're just waiting for state to update
		logger.InfoContext(ctx, "member has empty Status", "memberName", memberName)
		return false, nil
	}

	// unhandled status
	return false, fmt.Errorf("Status=%s", mgr.CR.Status.Members[n].Status)
}

// FinishRecycle for PodManager completes recycle event for search head pod; it returns true when complete
func (mgr *PodManager) FinishRecycle(ctx context.Context, n int32) (bool, error) {
	logger := logging.FromContext(ctx).With("func", "FinishRecycle")
	memberName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, mgr.CR.GetName(), n)

	switch mgr.CR.Status.Members[n].Status {
	case "Up":
		// not in detention; clear any stale timer fields left by a timeout-forced recycle
		mgr.clearDetentionTimer(memberName)
		mgr.clearCaptainTransferWindow(memberName)
		if mgr.ClientRouting != nil {
			pod, err := mgr.clientRoutingPod(ctx, memberName)
			if err != nil || pod == nil || !podReady(pod) {
				return false, err
			}
			if pod.Labels[ClientServingLabel] == "" {
				// A newly Up Pod is enrolled by routing reconciliation.
				return false, nil
			}
			if err := mgr.setClientServing(ctx, pod, clientServing); err != nil {
				return false, err
			}
		}
		return true, nil

	case "ManualDetention":
		// release from detention
		logger.InfoContext(ctx, "releasing SearchHeadCluster member from detention", "memberName", memberName)
		mgr.clearDetentionTimer(memberName)
		c := mgr.getClient(ctx, n)
		return false, c.SetSearchHeadDetention(false)

	case "": // member info is transiently unavailable (e.g. pod mid-restart); wait for it to come back
		logger.InfoContext(ctx, "member status is transiently unavailable, waiting for it to be reported again", "memberName", memberName)
		return false, nil
	}

	// unhandled status
	return false, fmt.Errorf("Status=%s", mgr.CR.Status.Members[n].Status)
}

func (mgr *PodManager) FinishUpgrade(ctx context.Context, n int32) error {
	// check if shc is in an upgrade process
	if mgr.CR.Status.UpgradePhase == enterpriseApi.UpgradePhaseUpgrading {
		logger := logging.FromContext(ctx).With("func", "FinishUpgrade")
		c := mgr.getClient(ctx, n)

		// stop gathering metrics
		currentTime := time.Now().Unix()
		mgr.CR.Status.UpgradeEndTimestamp = currentTime

		metrics.UpgradeEndTime.Set(float64(currentTime))

		// revert upgrade state status
		mgr.CR.Status.UpgradePhase = enterpriseApi.UpgradePhaseUpgraded

		logger.InfoContext(ctx, "finalize Upgrade")
		return c.FinalizeUpgrade()
	}

	return nil
}

// getClient for PodManager returns a SplunkClient for the member n
func (mgr *PodManager) getClient(ctx context.Context, n int32) *splclient.SplunkClient {
	return mgr.clientForMember(ctx, n, mgr.NewSplunkClient)
}

func (mgr *PodManager) getObservationClient(ctx context.Context, n int32) *splclient.SplunkClient {
	newClient := mgr.NewObservationClient
	if newClient == nil {
		newClient = mgr.NewSplunkClient
	}
	return mgr.clientForMember(ctx, n, newClient)
}

func (mgr *PodManager) clientForMember(ctx context.Context, n int32, newClient NewSplunkClientFunc) *splclient.SplunkClient {
	logger := logging.FromContext(ctx).With("func", "searchHeadClusterPodManager.getClient")
	memberName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, mgr.CR.GetName(), n)

	// Retrieve admin password from Pod
	adminPwd, err := splutil.GetSpecificSecretTokenFromPod(ctx, mgr.Client, memberName, mgr.CR.GetNamespace(), "password")
	if err != nil {
		logger.ErrorContext(ctx, "couldn't retrieve the admin password from Pod", "member", memberName, "error", err)
	}

	return newClient(mgr.managementURI(n), "admin", adminPwd)
}

// managementURI returns the management (REST) URI for search head ordinal n.
func (mgr *PodManager) managementURI(n int32) string {
	memberName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, mgr.CR.GetName(), n)
	fqdnName := splcommon.GetServiceFQDN(mgr.CR.GetNamespace(),
		fmt.Sprintf("%s.%s", memberName, splcommon.GetSplunkServiceName(splcommon.SplunkSearchHead, mgr.CR.GetName(), true)))
	return fmt.Sprintf("https://%s:8089", fqdnName)
}

// lowestUpMemberOrdinal picks the lowest Up member other than excluding.
// If none is Up, it uses the first other member, or excluding if none exists.
func (mgr *PodManager) lowestUpMemberOrdinal(excluding int32) int32 {
	fallback := excluding
	for i, member := range mgr.CR.Status.Members {
		if int32(i) == excluding {
			continue
		}
		if fallback == excluding {
			fallback = int32(i)
		}
		if member.Status == "Up" {
			return int32(i)
		}
	}
	return fallback
}

// GetSearchHeadClusterMemberInfo used in mocking this function
var GetSearchHeadClusterMemberInfo = func(ctx context.Context, mgr *PodManager, n int32) (*splclient.SearchHeadClusterMemberInfo, error) {
	c := mgr.getObservationClient(ctx, n)
	return c.GetSearchHeadClusterMemberInfoWithContext(ctx)
}

// GetSearchHeadCaptainInfo used in mocking this function
var GetSearchHeadCaptainInfo = func(ctx context.Context, mgr *PodManager, n int32) (*splclient.SearchHeadCaptainInfo, error) {
	c := mgr.getObservationClient(ctx, n)
	return c.GetSearchHeadCaptainInfoWithContext(ctx)
}

// updateStatus for PodManager uses the REST API to update the status for a SearcHead custom resource
func (mgr *PodManager) UpdateStatus(ctx context.Context, statefulSet *appsv1.StatefulSet) error {
	if mgr.ClientRouting != nil {
		mgr.clientRoutingStatefulSet = statefulSet
		mgr.clientRoutingPodUID = make(map[string]types.UID)
	}
	mgr.revisionStatefulSet = statefulSet
	matchRevision := mgr.operationSet().PodRevisionMatches
	var scaleInTarget string
	if lifecycle := mgr.CR.Status.Lifecycle; lifecycle != nil && lifecycle.Kind == enterpriseApi.SearchHeadClusterLifecycleScaleIn {
		scaleInTarget = lifecycle.Target.PodName
	}
	// populate members status using REST API to get search head cluster member info
	previousCaptain := mgr.CR.Status.Captain
	previousCaptainReady := mgr.CR.Status.CaptainReady
	previousCaptainStableSince := mgr.CR.Status.CaptainStableSince
	previousMemberCount := int32(len(mgr.CR.Status.Members))
	previousPodRevisions := make(map[string]string, len(mgr.CR.Status.Members))
	type memberOperationState struct {
		operation enterpriseApi.MemberOperation
		since     int64
	}
	previousOperations := make(map[string]memberOperationState, len(mgr.CR.Status.Members))
	for _, member := range mgr.CR.Status.Members {
		if member.PodRevision != "" {
			previousPodRevisions[member.Name] = member.PodRevision
		}
		if member.CurrentOperation != "" {
			previousOperations[member.Name] = memberOperationState{
				operation: member.CurrentOperation,
				since:     member.OperationStartTimestamp,
			}
		}
	}

	mgr.CR.Status.Captain = ""
	mgr.CR.Status.CaptainReady = false
	mgr.CR.Status.MinPeersJoined = false
	mgr.CR.Status.ReadyReplicas = statefulSet.Status.ReadyReplicas
	if mgr.CR.Status.ReadyReplicas == 0 {
		return nil
	}

	shcLogger := logging.FromContext(ctx)

	gotCaptainInfo := false
	for n := int32(0); n < statefulSet.Status.Replicas; n++ {
		memberName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, mgr.CR.GetName(), n)
		memberStatus := enterpriseApi.SearchHeadClusterMemberStatus{Name: memberName}
		var pod corev1.Pod
		podKey := client.ObjectKey{Namespace: mgr.CR.GetNamespace(), Name: memberName}
		podErr := mgr.Client.Get(ctx, podKey, &pod)
		if mgr.ClientRouting != nil && podErr == nil {
			mgr.clientRoutingPodUID[memberName] = pod.UID
		}
		memberInfo, err := GetSearchHeadClusterMemberInfo(ctx, mgr, n)
		if err == nil {
			memberStatus.Status = memberInfo.Status
			memberStatus.Adhoc = memberInfo.Adhoc
			memberStatus.Registered = memberInfo.Registered
			memberStatus.ActiveHistoricalSearchCount = memberInfo.ActiveHistoricalSearchCount
			memberStatus.ActiveRealtimeSearchCount = memberInfo.ActiveRealtimeSearchCount
		} else {
			shcLogger.ErrorContext(ctx, "unable to retrieve SearchHeadCluster member info", "memberName", memberName, "error", err)
		}

		// Populate PodRevision from the pod's controller-revision-hash label so PrepareRecycle
		// can detect when a replacement pod enters ManualDetention with a new revision.
		// Preserve the last known non-empty revision when the pod read fails or the label is
		// transiently absent; a transient miss must not reset the detention timer.
		if podErr == nil {
			if rev := pod.GetLabels()["controller-revision-hash"]; rev != "" {
				memberStatus.PodRevision = rev
				if previous := previousPodRevisions[memberName]; previous != "" && previous != rev {
					mgr.clearCaptainTransferWindow(memberName)
				}
			} else {
				memberStatus.PodRevision = previousPodRevisions[memberName]
			}
		} else {
			memberStatus.PodRevision = previousPodRevisions[memberName]
		}

		// CurrentOperation/OperationStartTimestamp are rebuilt from scratch every reconcile just
		// like the rest of memberStatus, so carry the previous cycle's value forward by default —
		// PrepareRecycle/PrepareScaleDown are the ones that advance it to a new stage — and clear
		// it once the member is confirmed back Up on the StatefulSet's current revision, whether
		// or not PrepareRecycle ran for it this cycle (it stops being called at all once revisions
		// match, so nothing else would ever clear a stale value otherwise).
		if prev, ok := previousOperations[memberName]; ok {
			memberStatus.CurrentOperation = prev.operation
			memberStatus.OperationStartTimestamp = prev.since
		}
		operationComplete := memberOperationComplete(memberStatus.Status, memberStatus.PodRevision, statefulSet.Status.UpdateRevision)
		// Revision equivalence can complete a recycle, but does not confirm removal of a scale-in target.
		if !operationComplete && matchRevision != nil && memberName != scaleInTarget && memberStatus.CurrentOperation != "" && memberStatus.Status == "Up" {
			// Leave the operation in place if revision verification is
			// unavailable. The recycle loop reports the verification error.
			matches, err := matchRevision(ctx, statefulSet, memberStatus.PodRevision)
			operationComplete = err == nil && matches
		}
		if operationComplete {
			memberStatus.CurrentOperation = ""
			memberStatus.OperationStartTimestamp = 0
		}

		if err == nil && !gotCaptainInfo {
			// try querying captain api; note that this should work on any node
			captainInfo, err := GetSearchHeadCaptainInfo(ctx, mgr, n)
			if err == nil {
				mgr.CR.Status.Captain = captainInfo.Label
				mgr.CR.Status.CaptainReady = captainInfo.ServiceReady
				mgr.CR.Status.Initialized = captainInfo.Initialized
				mgr.CR.Status.MinPeersJoined = captainInfo.MinPeersJoined
				mgr.CR.Status.MaintenanceMode = captainInfo.MaintenanceMode
				gotCaptainInfo = true
				mgr.CR.Status.CaptainStableSince = nextCaptainStableSince(
					previousCaptain, previousCaptainReady, previousCaptainStableSince,
					captainInfo.Label, captainInfo.ServiceReady, time.Now())

				if previousCaptain != "" && previousCaptain != captainInfo.Label {
					shcLogger.InfoContext(ctx, "captain election completed",
						"old_captain", previousCaptain,
						"new_captain", captainInfo.Label)
				}
			} else {
				mgr.CR.Status.CaptainReady = false
				shcLogger.ErrorContext(ctx, "captain election failed",
					"member", memberName,
					"error", err)
			}
		}

		if n < int32(len(mgr.CR.Status.Members)) {
			mgr.CR.Status.Members[n] = memberStatus
		} else {
			mgr.CR.Status.Members = append(mgr.CR.Status.Members, memberStatus)
		}
	}

	// truncate any extra members that we didn't check (leftover from scale down)
	if statefulSet.Status.Replicas < int32(len(mgr.CR.Status.Members)) {
		mgr.CR.Status.Members = mgr.CR.Status.Members[:statefulSet.Status.Replicas]
	}

	newMemberCount := int32(len(mgr.CR.Status.Members))
	if newMemberCount > previousMemberCount {
		shcLogger.InfoContext(ctx, "member joined SearchHeadCluster",
			"total_members", newMemberCount,
			"previous_members", previousMemberCount)
	} else if newMemberCount < previousMemberCount {
		shcLogger.WarnContext(ctx, "member left SearchHeadCluster",
			"total_members", newMemberCount,
			"previous_members", previousMemberCount)
	}

	return nil
}

const livenessProbeLevelOne = 1
