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
	"fmt"
	"regexp"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
)

var conditionReason = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`)

// WorkloadImage identifies the candidate image for a StatefulSet in the CR's
// namespace.
type WorkloadImage struct {
	Name  string
	Image string
}

// StatefulSetTarget reads the Splunk container from the desired template.
func StatefulSetTarget(sts *appsv1.StatefulSet) WorkloadImage {
	return WorkloadImage{Name: sts.Name, Image: splunkContainerImage(sts)}
}

// StatefulSetTargetForRole describes a target before its StatefulSet has been built.
func StatefulSetTargetForRole(crName string, role splcommon.InstanceType, image string) WorkloadImage {
	return WorkloadImage{Name: splutil.GetSplunkStatefulsetName(role, crName), Image: image}
}

// EnforceVersionPolicy evaluates candidate images before the caller applies them.
// A block requests a normal requeue. An error requests an error retry. The
// condition is removed when the policy allows the caller to proceed.
func EnforceVersionPolicy(ctx context.Context, reader client.Reader, policy splcommon.SplunkVersionPolicy, cr splcommon.MetaObject, conditions *[]metav1.Condition, targets ...WorkloadImage) (bool, error) {
	result, err := evaluateVersionPolicy(ctx, reader, policy, cr, targets)
	if err != nil {
		if conditions != nil {
			*conditions = splcommon.UpsertCondition(*conditions, metav1.Condition{
				Type:               string(enterpriseApi.ConditionVersionPrerequisitesMet),
				Status:             metav1.ConditionUnknown,
				ObservedGeneration: cr.GetGeneration(),
				Reason:             string(enterpriseApi.ReasonVersionPolicyEvaluationFailed),
				Message:            splcommon.VersionPolicyEvaluationFailedMessage,
			})
		}
		return false, err
	}

	if result.Decision == splcommon.VersionPolicyBlock {
		reason := string(result.Reason)
		if conditions != nil {
			*conditions = splcommon.UpsertCondition(*conditions, metav1.Condition{
				Type:               string(enterpriseApi.ConditionVersionPrerequisitesMet),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: cr.GetGeneration(),
				Reason:             reason,
				Message:            result.Message,
			})
		}
		k8sops.GetEventPublisher(ctx, cr).Warning(ctx, reason, result.Message)
		return false, nil
	}

	if conditions != nil {
		meta.RemoveStatusCondition(conditions, string(enterpriseApi.ConditionVersionPrerequisitesMet))
	}
	return true, nil
}

func evaluateVersionPolicy(ctx context.Context, reader client.Reader, policy splcommon.SplunkVersionPolicy, cr splcommon.MetaObject, targets []WorkloadImage) (splcommon.VersionPolicyResult, error) {
	if policy == nil || len(targets) == 0 {
		return splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, nil
	}
	if reader == nil {
		return splcommon.VersionPolicyResult{}, errors.New("version policy requires a Kubernetes reader")
	}

	for _, target := range targets {
		if target.Image == "" {
			return splcommon.VersionPolicyResult{}, fmt.Errorf("candidate StatefulSet %s has no Splunk image", target.Name)
		}
		current := &appsv1.StatefulSet{}
		key := types.NamespacedName{Namespace: cr.GetNamespace(), Name: target.Name}
		var currentImage string
		var freshInstall bool
		if err := reader.Get(ctx, key, current); err != nil {
			if !apierrors.IsNotFound(err) {
				return splcommon.VersionPolicyResult{}, fmt.Errorf("read current StatefulSet %s for version policy: %w", key, err)
			}
			retained, err := k8sops.HasRetainedStatefulSetResources(ctx, reader, key)
			if err != nil {
				return splcommon.VersionPolicyResult{}, fmt.Errorf("check retained resources for StatefulSet %s: %w", key, err)
			}
			freshInstall = !retained
		} else {
			currentImage = splunkContainerImage(current)
		}
		if currentImage == target.Image {
			continue
		}

		result, err := policy.CheckPrerequisites(ctx, reader, splcommon.VersionPolicyRequest{
			CR:           cr,
			Current:      splutil.SplunkImageFromReference(currentImage),
			Requested:    splutil.SplunkImageFromReference(target.Image),
			FreshInstall: freshInstall,
		})
		if err != nil {
			return splcommon.VersionPolicyResult{}, fmt.Errorf("check Splunk version prerequisites for StatefulSet %s: %w", key, err)
		}
		switch result.Decision {
		case splcommon.VersionPolicyAllow:
			continue
		case splcommon.VersionPolicyBlock:
			if len(result.Reason) > 1024 || !conditionReason.MatchString(string(result.Reason)) || strings.TrimSpace(result.Message) == "" || len(result.Message) > 32768 {
				return splcommon.VersionPolicyResult{}, fmt.Errorf("version policy returned an invalid block reason or message for StatefulSet %s", key)
			}
			return result, nil
		default:
			return splcommon.VersionPolicyResult{}, fmt.Errorf("version policy returned an invalid decision for StatefulSet %s", key)
		}
	}
	return splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, nil
}

func splunkContainerImage(sts *appsv1.StatefulSet) string {
	if container := splutil.GetSplunkContainer(&sts.Spec.Template.Spec); container != nil {
		return container.Image
	}
	return ""
}
