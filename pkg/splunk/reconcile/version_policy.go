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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	"github.com/splunk/splunk-operator/pkg/splunk/validation/versionpolicy"
)

// EnforceVersionPolicy evaluates candidate images before the caller applies them.
// A block requests a normal requeue. An error requests an error retry. The
// condition is removed when the policy allows the caller to proceed.
func EnforceVersionPolicy(ctx context.Context, reader client.Reader, policy splcommon.SplunkVersionPolicy, cr splcommon.MetaObject, conditions *[]metav1.Condition, targets ...versionpolicy.WorkloadImage) (bool, error) {
	result, err := versionpolicy.EvaluateWorkloads(ctx, reader, policy, cr, targets...)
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
