/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package validation

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/splunk/splunk-operator/pkg/config"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
)

func TestAppAdmissionRespectsValidationWebhook(t *testing.T) {
	for _, resource := range []string{"apps", "appsources"} {
		for _, validationEnabled := range []bool{false, true} {
			for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Delete} {
				t.Run(fmt.Sprintf("%s/%s/validation=%t", resource, operation, validationEnabled), func(t *testing.T) {
					featuregatetesting.SetFeatureGatesDuringTest(t, config.DefaultMutableFeatureGate, featuregatetesting.FeatureOverrides{
						config.ValidationWebhook:           validationEnabled,
						config.CrossVersionFieldProtection: false,
					})
					var object runtime.Object = newValidApp("app-one")
					if resource == "appsources" {
						object = newAppSource("source-one")
					}
					raw, err := json.Marshal(object)
					require.NoError(t, err)
					server := NewWebhookServer(WebhookServerOptions{
						ValidatorLayers: []ValidatorLayer{DefaultValidators},
						Client:          newValidationClient(t),
					})
					_, err = server.validate(context.Background(), &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
						Resource:  metav1.GroupVersionResource{Group: "apps.splunk.com", Version: "v1alpha1", Resource: resource},
						Namespace: "default",
						Operation: operation,
						Object:    runtime.RawExtension{Raw: raw},
						OldObject: runtime.RawExtension{Raw: raw},
					}})
					// App validation still rejects a missing source when enabled.
					// AppSource relies on its CRD schema and has no typed validator.
					if validationEnabled && resource == "apps" && operation != admissionv1.Delete {
						require.ErrorContains(t, err, "spec.sourceRef.name")
					} else {
						require.NoError(t, err)
					}
				})
			}
		}
	}
}
