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
	"fmt"
	"slices"

	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ClientServingLabel is reserved for the Noah SHC routing controller.
	ClientServingLabel = "enterprise.splunk.com/shc-client-serving"
	clientServing      = "true"
	clientWithdrawn    = "false"
)

// ClientRouting manages the regular Noah SH Service. Pod readiness and the
// headless management Service remain available to the recycle workflow.
type ClientRouting struct {
	Service              *corev1.Service
	ApplyService         func(context.Context, splcommon.ControllerClient, *corev1.Service) error
	PatchPodLabel        func(context.Context, splcommon.ControllerClient, *corev1.Pod, string, string) error
	PatchServiceSelector func(context.Context, splcommon.ControllerClient, *corev1.Service, string, string) error
}

func podReady(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
	})
}

func (mgr *PodManager) setClientServing(ctx context.Context, pod *corev1.Pod, value string) error {
	return mgr.ClientRouting.PatchPodLabel(ctx, mgr.Client, pod, ClientServingLabel, value)
}

// reconcileClientRouting enrolls Ready, Up members. Existing withdrawals
// persist on the individual Pod until FinishRecycle releases that member, or
// until deletion and a fresh Pod joins. Seed labels before adopting a live
// Service so adding its selector leaves all eligible endpoints in place.
func (mgr *PodManager) reconcileClientRouting(ctx context.Context, statefulSet *appsv1.StatefulSet) (bool, error) {
	routing := mgr.ClientRouting
	current := &corev1.Service{}
	err := mgr.Client.Get(ctx, client.ObjectKeyFromObject(routing.Service), current)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	adopting := err == nil && current.Spec.Selector[ClientServingLabel] != clientServing
	mgr.clientWithdrawnMember = ""
	observedReady := int32(0)
	for _, member := range mgr.CR.Status.Members {
		pod, err := mgr.clientRoutingPod(ctx, member.Name)
		if err != nil {
			return false, err
		}
		if pod == nil || !podReady(pod) {
			continue
		}
		if pod.Labels[ClientServingLabel] == clientWithdrawn {
			mgr.clientWithdrawnMember = member.Name
		}
		switch member.Status {
		case "Up":
			if pod.Labels[ClientServingLabel] == "" {
				if err := mgr.setClientServing(ctx, pod, clientServing); err != nil {
					return false, err
				}
			}
		case "ManualDetention":
			if err := mgr.setClientServing(ctx, pod, clientWithdrawn); err != nil {
				return false, err
			}
			mgr.clientWithdrawnMember = member.Name
		default:
			// Preserve the existing Service selector until its Ready Pods
			// have usable membership observations.
			continue
		}
		observedReady++
	}
	if adopting && (observedReady == 0 || observedReady < statefulSet.Status.ReadyReplicas) {
		return false, nil
	}
	service := routing.Service.DeepCopy()
	service.Spec.Selector[ClientServingLabel] = clientServing
	if err := routing.ApplyService(ctx, mgr.Client, service); err != nil {
		return false, err
	}
	// ApplyService preserves existing selectors. Add only this routing
	// selector to the current Service returned by that operation.
	return true, routing.PatchServiceSelector(ctx, mgr.Client, service, ClientServingLabel, clientServing)
}

// withdrawClientEndpoint waits for Kubernetes to publish withdrawal before
// detention starts. A newly withdrawn Pod always yields to a later reconcile.
func (mgr *PodManager) withdrawClientEndpoint(ctx context.Context, pod *corev1.Pod) (bool, error) {
	if pod.Labels[ClientServingLabel] != clientWithdrawn {
		return false, mgr.setClientServing(ctx, pod, clientWithdrawn)
	}
	var endpoints discoveryv1.EndpointSliceList
	service := mgr.ClientRouting.Service
	if err := mgr.Client.List(ctx, &endpoints, client.InNamespace(service.Namespace), client.MatchingLabels{
		discoveryv1.LabelServiceName: service.Name,
	}); err != nil {
		return false, err
	}
	for _, slice := range endpoints.Items {
		for _, endpoint := range slice.Endpoints {
			if endpoint.TargetRef != nil && endpoint.TargetRef.Kind == "Pod" && endpoint.TargetRef.Name == pod.Name {
				return false, nil
			}
			if slices.ContainsFunc(pod.Status.PodIPs, func(ip corev1.PodIP) bool {
				return slices.Contains(endpoint.Addresses, ip.IP)
			}) {
				return false, nil
			}
		}
	}
	return len(endpoints.Items) > 0, nil
}

func (mgr *PodManager) clientRoutingPod(ctx context.Context, name string) (*corev1.Pod, error) {
	uid := mgr.clientRoutingPodUID[name]
	if uid == "" {
		return nil, nil
	}
	pod := &corev1.Pod{}
	if err := mgr.Client.Get(ctx, client.ObjectKey{Namespace: mgr.CR.Namespace, Name: name}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if pod.UID != uid || pod.DeletionTimestamp != nil {
		return nil, nil
	}
	if !metav1.IsControlledBy(pod, mgr.clientRoutingStatefulSet) {
		return nil, fmt.Errorf("search head %s is not controlled by StatefulSet %s", name, mgr.clientRoutingStatefulSet.Name)
	}
	return pod, nil
}
