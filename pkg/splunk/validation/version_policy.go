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

package validation

import (
	"context"
	"errors"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/logging"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	"github.com/splunk/splunk-operator/pkg/splunk/validation/versionpolicy"
)

var errVersionPolicyEvaluation = errors.New(splcommon.VersionPolicyEvaluationFailedMessage)

// NewVersionPolicyValidators registers the image policy for Enterprise workload
// CRs served by the typed v4 webhook.
func NewVersionPolicyValidators(policy splcommon.SplunkVersionPolicy) ValidatorLayer {
	if policy == nil {
		return nil
	}
	return ValidatorLayer{
		StandaloneGVR: newVersionPolicyValidatorForRole(policy,
			func(cr *enterpriseApi.Standalone) string { return cr.Spec.Image }, splcommon.SplunkStandalone),
		ClusterManagerGVR: newVersionPolicyValidatorForRole(policy,
			func(cr *enterpriseApi.ClusterManager) string { return cr.Spec.Image }, splcommon.SplunkClusterManager),
		IndexerClusterGVR: newVersionPolicyValidatorForRole(policy,
			func(cr *enterpriseApi.IndexerCluster) string { return cr.Spec.Image }, splcommon.SplunkIndexer),
		IngestorClusterGVR: newVersionPolicyValidatorForRole(policy,
			func(cr *enterpriseApi.IngestorCluster) string { return cr.Spec.Image }, splcommon.SplunkIngestor),
		LicenseManagerGVR: newVersionPolicyValidatorForRole(policy,
			func(cr *enterpriseApi.LicenseManager) string { return cr.Spec.Image }, splcommon.SplunkLicenseManager),
		MonitoringConsoleGVR: newVersionPolicyValidatorForRole(policy,
			func(cr *enterpriseApi.MonitoringConsole) string { return cr.Spec.Image }, splcommon.SplunkMonitoringConsole),
		SearchHeadClusterGVR: newVersionPolicyValidator(policy,
			func(cr *enterpriseApi.SearchHeadCluster) string { return cr.Spec.Image },
			func(cr *enterpriseApi.SearchHeadCluster) []splcommon.InstanceType {
				if cr.Spec.NoahEnabled() {
					return []splcommon.InstanceType{splcommon.SplunkSearchHead}
				}
				return []splcommon.InstanceType{splcommon.SplunkDeployer, splcommon.SplunkSearchHead}
			}),
	}
}

func newVersionPolicyValidatorForRole[T splcommon.MetaObject](policy splcommon.SplunkVersionPolicy, specImage func(T) string, role splcommon.InstanceType) Validator {
	roles := []splcommon.InstanceType{role}
	return newVersionPolicyValidator(policy, specImage, func(T) []splcommon.InstanceType { return roles })
}

func newVersionPolicyValidator[T splcommon.MetaObject](policy splcommon.SplunkVersionPolicy, specImage func(T) string, rolesFor func(T) []splcommon.InstanceType) Validator {
	return func(ctx context.Context, req ValidationRequest) ([]string, field.ErrorList) {
		if req.SubResource != "" || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
			return nil, nil
		}

		cr, ok := req.Object.(T)
		if !ok {
			return nil, versionPolicyEvaluationError(ctx, fmt.Errorf("unexpected version policy object type %T", req.Object))
		}
		image := splutil.GetSplunkImage(specImage(cr))
		if req.Operation == admissionv1.Update {
			oldCR, ok := req.OldObject.(T)
			if !ok {
				return nil, versionPolicyEvaluationError(ctx, fmt.Errorf("unexpected previous version policy object type %T; expecting %T", req.OldObject, req.Object))
			}
			if image == splutil.GetSplunkImage(specImage(oldCR)) {
				return nil, nil
			}
		}

		roles := rolesFor(cr)
		targets := make([]versionpolicy.WorkloadImage, 0, len(roles))
		for _, role := range roles {
			targets = append(targets, versionpolicy.WorkloadImage{
				StatefulSetName: splutil.GetSplunkStatefulsetName(role, cr.GetName()),
				Image:           image,
			})
		}
		result, err := versionpolicy.EvaluateWorkloads(ctx, req.Reader, policy, cr, targets...)
		if err != nil {
			return nil, versionPolicyEvaluationError(ctx, err)
		}
		if result.Decision == splcommon.VersionPolicyBlock {
			return nil, field.ErrorList{field.Forbidden(field.NewPath("spec", "image"), result.Message)}
		}
		return nil, nil
	}
}

func versionPolicyEvaluationError(ctx context.Context, err error) field.ErrorList {
	logging.FromContext(ctx).ErrorContext(ctx, "Unable to evaluate Splunk version policy in admission", "error", err)
	return field.ErrorList{field.InternalError(field.NewPath("spec", "image"), errVersionPolicyEvaluation)}
}
