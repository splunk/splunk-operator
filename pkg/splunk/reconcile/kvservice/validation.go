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

package kvservice

import (
	"context"
	"fmt"
	"strings"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"
	"github.com/splunk/splunk-operator/pkg/config"
	"github.com/splunk/splunk-operator/pkg/logging"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	reconcileutil "github.com/splunk/splunk-operator/pkg/splunk/reconcile"
	"github.com/splunk/splunk-operator/pkg/splunk/resources"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
)

func validateKVServiceSpec(ctx context.Context, c splcommon.ControllerClient, cr *servicesApi.KVService) error {
	spec := &cr.Spec
	if spec.Scheme == "https" {
		if len(spec.Certs) == 0 {
			return fmt.Errorf("spec.scheme https requires a serving certificate in spec.certs")
		}
		for i, cert := range spec.Certs {
			if problems := k8svalidation.IsDNS1123Subdomain(cert.SecretRef.Name); len(problems) > 0 {
				return fmt.Errorf("spec.certs[%d].secretRef.name is invalid: %s", i, strings.Join(problems, "; "))
			}
		}
	}
	spec.Image = splutil.GetKVServiceImage(spec.Image)
	for name, probe := range map[string]*enterpriseApi.Probe{"Liveness": spec.LivenessProbe, "Readiness": spec.ReadinessProbe} {
		if probe != nil {
			if err := splcommon.ValidateProbe(name, probe.InitialDelaySeconds, probe.TimeoutSeconds, probe.PeriodSeconds, probe.FailureThreshold); err != nil {
				return fmt.Errorf("validate KVService %s probe: %w", name, err)
			}
		}
	}
	if spec.Scheme == "https" && !config.DefaultMutableFeatureGate.Enabled(config.CertManagement) {
		return fmt.Errorf("spec.certs requires the CertManagement feature gate")
	}
	if err := reconcileutil.ValidateSplunkGeneralTerms(); err != nil {
		return fmt.Errorf("validate KVService general terms: %w", err)
	}
	if len(spec.ImagePullSecrets) == 0 {
		spec.ImagePullSecrets = nil
	}
	for _, secret := range spec.ImagePullSecrets {
		if _, err := splutil.GetSecretByName(ctx, c, cr.Namespace, secret.Name); err != nil {
			logging.FromContext(ctx).ErrorContext(ctx, "couldn't get secret in the imagePullSecrets config", "Secret", secret.Name, "error", err)
		}
	}
	for _, env := range spec.ExtraEnv {
		if category, managed := splutil.KVServiceManagedEnvironmentCategory(env.Name, spec.Scheme == "https"); managed {
			return fmt.Errorf("spec.extraEnv cannot override operator-managed KVService %s environment variable %q", category, env.Name)
		}
	}
	resources.SetKVServiceVolumeDefaults(spec)
	if err := reconcileutil.ValidateSpec(&spec.Spec, corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("4Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("16Gi")},
	}); err != nil {
		return fmt.Errorf("validate KVService workload settings: %w", err)
	}
	return nil
}
