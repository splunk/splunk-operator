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

package indexercluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/logging"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	rclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const maxRetryCountForCRStatusUpdate = 10

// updateCRStatus fetches the latest CR, and on top of that, updates latest status including error messages as well
func updateCRStatus(ctx context.Context, client splcommon.ControllerClient, origCR *enterpriseApi.IndexerCluster, crError *error) {
	scopedLog := logging.FromContext(ctx).With("func", "updateCRStatus", "original cr version", origCR.GetResourceVersion())

	var tryCnt int
	for tryCnt = 0; tryCnt < maxRetryCountForCRStatusUpdate; tryCnt++ {
		latestCR, err := k8sops.GetCurrentCRWithStatusUpdate(ctx, client, origCR, crError)
		if err != nil {
			if origCR.GetDeletionTimestamp() == nil {
				scopedLog.ErrorContext(ctx, "unable to Read the latest CR from the K8s", "error", err)
			}
			continue
		}

		scopedLog.InfoContext(ctx, "trying to update", "count", tryCnt)
		curCRVersion := latestCR.GetResourceVersion()
		err = client.Status().Update(ctx, latestCR)
		if err == nil {
			updatedCRVersion := latestCR.GetResourceVersion()
			scopedLog.InfoContext(ctx, "status update successful", "current CR version", curCRVersion, "updated CR version", updatedCRVersion)

			// While the current reconcile is in progress, there may be new event(s) from the
			// list of watchers satisfying the predicates. That triggeres a new reconcile right after
			// exiting from the current reconcile, in which case, refers the cached version of the
			// CR missing the updates we are doing here. From K8s resource point of view, this
			// may not be an issue(i.e., expectation is always to be declarative), but the  application
			// specific status may not be idempotent(example. trying to install an app which was already installed).
			// So, always make sure that the cache is reflecting the latest CR, before the next event
			// waiting in the Q triggers the next reconcile
			if waitForIndexerStatusCache(ctx, client, rclient.ObjectKeyFromObject(origCR), updatedCRVersion) {
				scopedLog.InfoContext(ctx, "cache is reflecting the latest CR", "updated CR version", updatedCRVersion)
			}
			// Status update successful
			break
		}

		scopedLog.ErrorContext(ctx, "error trying to update the CR status", "error", err)
		time.Sleep(time.Duration(tryCnt) * 10 * time.Millisecond)
	}

	if origCR.GetDeletionTimestamp() == nil && tryCnt >= maxRetryCountForCRStatusUpdate {
		scopedLog.ErrorContext(ctx, "status update failed", "attemptCount", tryCnt)
	}
}

func waitForIndexerStatusCache(ctx context.Context, c splcommon.ControllerClient, key rclient.ObjectKey, resourceVersion string) bool {
	for attempt := 0; attempt < maxRetryCountForCRStatusUpdate && ctx.Err() == nil; attempt++ {
		current := &enterpriseApi.IndexerCluster{}
		if err := c.Get(ctx, key, current); err == nil && current.ResourceVersion == resourceVersion {
			return true
		}
		time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
	}
	return false
}

func updateNoahIndexerStatus(ctx context.Context, c splcommon.ControllerClient, cr *enterpriseApi.IndexerCluster, previous *enterpriseApi.IndexerClusterStatus, reconcileErr error) error {
	cr.Status.Message = ""
	if reconcileErr != nil {
		cr.Status.Message = reconcileErr.Error()
	}
	if message, terminal := splcommon.TerminalMessage(reconcileErr); terminal {
		reason, _ := splcommon.TerminalReason(reconcileErr)
		cr.Status.Conditions = splcommon.UpsertStalledCondition(cr.Status.Conditions, reason, message, cr.Generation)
	} else {
		cr.Status.Conditions = splcommon.ClearStalledCondition(cr.Status.Conditions, cr.Generation)
	}
	// Preserve the last published transition when intermediate states were only in memory.
	for i := range cr.Status.Conditions {
		condition := &cr.Status.Conditions[i]
		if old := meta.FindStatusCondition(previous.Conditions, condition.Type); old != nil && old.Status == condition.Status {
			condition.LastTransitionTime = old.LastTransitionTime
		}
	}

	before := noahIndexerOwnedStatus(previous)
	desired := noahIndexerOwnedStatus(&cr.Status)
	key := rclient.ObjectKeyFromObject(cr)

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &enterpriseApi.IndexerCluster{}
		if err := c.Get(ctx, key, current); err != nil {
			return rclient.IgnoreNotFound(err)
		}
		if current.UID != cr.UID || current.Generation != cr.Generation ||
			(current.DeletionTimestamp == nil) != (cr.DeletionTimestamp == nil) ||
			current.Annotations[enterpriseApi.IndexerClusterPausedAnnotation] != cr.Annotations[enterpriseApi.IndexerClusterPausedAnnotation] {
			return fmt.Errorf("Noah IndexerCluster %s changed during reconciliation", key)
		}

		live := noahIndexerOwnedStatus(&current.Status)
		if apiequality.Semantic.DeepEqual(live, desired) {
			return nil
		}
		if !apiequality.Semantic.DeepEqual(live, before) {
			// Retrying this observation could rewind a newer operation checkpoint.
			return fmt.Errorf("Noah IndexerCluster %s status changed during reconciliation", key)
		}

		// Preserve fields and conditions owned by other controller paths on every retry.
		copyNoahIndexerStatus(&current.Status, &desired)
		if err := c.Status().Update(ctx, current); err != nil {
			return rclient.IgnoreNotFound(err)
		}
		if splcommon.IsStalled(live.Conditions) != splcommon.IsStalled(current.Status.Conditions) {
			k8sops.EmitStalledTransitionEvents(ctx, k8sops.GetEventPublisher(ctx, cr), cr.Name, live.Conditions, current.Status.Conditions)
		}
		waitForIndexerStatusCache(ctx, c, key, current.ResourceVersion)
		return nil
	})
}

func noahIndexerOwnedStatus(status *enterpriseApi.IndexerClusterStatus) enterpriseApi.IndexerClusterStatus {
	var owned enterpriseApi.IndexerClusterStatus
	copyNoahIndexerStatus(&owned, status)
	slices.SortFunc(owned.Conditions, func(a, b metav1.Condition) int { return strings.Compare(a.Type, b.Type) })
	return owned
}

func copyNoahIndexerStatus(dst, src *enterpriseApi.IndexerClusterStatus) {
	dst.Phase = src.Phase
	dst.ObservedGeneration = src.ObservedGeneration
	dst.Replicas = src.Replicas
	dst.ReadyReplicas = src.ReadyReplicas
	dst.Selector = src.Selector
	dst.Peers = src.Peers
	dst.Lifecycle = src.Lifecycle
	dst.Message = src.Message
	dst.Conditions = slices.DeleteFunc(dst.Conditions, isNoahIndexerCondition)
	for _, condition := range src.Conditions {
		if isNoahIndexerCondition(condition) {
			dst.Conditions = append(dst.Conditions, condition)
		}
	}
}

func isNoahIndexerCondition(condition metav1.Condition) bool {
	switch enterpriseApi.ConditionType(condition.Type) {
	case enterpriseApi.ConditionReady, enterpriseApi.ConditionProgressing, enterpriseApi.ConditionPaused,
		enterpriseApi.ConditionStalled, enterpriseApi.ConditionNoahDependencyResolved, enterpriseApi.ConditionNoahPeersReady:
		return true
	default:
		return false
	}
}
