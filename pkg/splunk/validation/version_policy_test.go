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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/config"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
)

func TestValidatorLayers(t *testing.T) {
	review := standaloneVersionReview(t, admissionv1.Create, "", "example/splunk:10.12.0")
	baseErr := field.Forbidden(field.NewPath("spec"), "rejected by base")
	featureErr := field.Forbidden(field.NewPath("spec", "image"), "rejected by feature")
	for _, rejectBase := range []bool{false, true} {
		calls := []string{}
		base := adaptValidators(map[schema.GroupVersionResource]resourceValidator{
			StandaloneGVR: &GenericValidator[*enterpriseApi.Standalone]{
				ValidateCreateFunc: func(*enterpriseApi.Standalone) field.ErrorList {
					calls = append(calls, "base")
					if rejectBase {
						return field.ErrorList{baseErr}
					}
					return nil
				},
				WarningsOnCreateFunc: func(*enterpriseApi.Standalone) []string { return []string{"base warning"} },
			},
		})
		skipped := ValidatorLayer{
			SearchHeadClusterGVR: func(context.Context, ValidationRequest) ([]string, field.ErrorList) {
				t.Fatal("unmatched feature ran")
				return nil, nil
			},
		}
		feature := ValidatorLayer{
			StandaloneGVR: func(_ context.Context, req ValidationRequest) ([]string, field.ErrorList) {
				calls = append(calls, "feature")
				require.IsType(t, &enterpriseApi.Standalone{}, req.Object)
				return []string{"feature warning"}, field.ErrorList{featureErr}
			},
		}
		last := ValidatorLayer{
			StandaloneGVR: func(context.Context, ValidationRequest) ([]string, field.ErrorList) {
				calls = append(calls, "last")
				return []string{"last warning"}, nil
			},
		}
		warnings, err := validateAdmission(t.Context(), review, []ValidatorLayer{base, skipped, feature, last}, nil)
		var statusErr *apierrors.StatusError
		require.ErrorAs(t, err, &statusErr)
		require.True(t, apierrors.IsInvalid(statusErr))
		var wantCauses []metav1.StatusCause
		if rejectBase {
			wantCauses = append(wantCauses, metav1.StatusCause{
				Type: metav1.CauseType(baseErr.Type), Field: baseErr.Field, Message: baseErr.ErrorBody(),
			})
		}
		wantCauses = append(wantCauses, metav1.StatusCause{
			Type: metav1.CauseType(featureErr.Type), Field: featureErr.Field, Message: featureErr.ErrorBody(),
		})
		require.Equal(t, wantCauses, statusErr.ErrStatus.Details.Causes)
		require.Equal(t, []string{"base warning", "feature warning", "last warning"}, warnings)
		require.Equal(t, []string{"base", "feature", "last"}, calls)
	}
}

func TestWebhookVersionPolicyResponses(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, config.DefaultMutableFeatureGate, featuregatetesting.FeatureOverrides{
		config.ValidationWebhook: true, config.CrossVersionFieldProtection: false,
	})

	const (
		appliedImage   = "example/splunk:10.9.0"
		oldSpecImage   = "example/splunk:10.10.0"
		requestedImage = "example/splunk:10.12.0"
		blockMessage   = "Complete KV migration first."
		internalDetail = "private upstream failure detail"
	)
	t.Setenv("RELATED_IMAGE_SPLUNK_ENTERPRISE", requestedImage)

	for _, tc := range []struct {
		name          string
		operation     admissionv1.Operation
		oldImage      string
		subResource   string
		withWorkload  bool
		decision      splcommon.VersionPolicyResult
		evaluationErr error
		wantCalls     int
		wantCode      int32
	}{
		{name: "allowed upgrade", operation: admissionv1.Update, oldImage: oldSpecImage, withWorkload: true,
			decision: splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, wantCalls: 1, wantCode: http.StatusOK},
		{name: "blocked upgrade", operation: admissionv1.Update, oldImage: oldSpecImage, withWorkload: true,
			decision:  splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyBlock, Reason: enterpriseApi.ReasonKVMigrationIncomplete, Message: blockMessage},
			wantCalls: 1, wantCode: http.StatusUnprocessableEntity},
		{name: "evaluation failure", operation: admissionv1.Update, oldImage: oldSpecImage, withWorkload: true,
			evaluationErr: errors.New(internalDetail), wantCalls: 1, wantCode: http.StatusInternalServerError},
		{name: "same effective image", operation: admissionv1.Update, oldImage: "", wantCode: http.StatusOK},
		{name: "subresource", operation: admissionv1.Update, oldImage: oldSpecImage, subResource: "status", wantCode: http.StatusOK},
		{name: "fresh install", operation: admissionv1.Create,
			decision: splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, wantCalls: 1, wantCode: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tc.withWorkload {
				sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
					Namespace: "test", Name: splutil.GetSplunkStatefulsetName(splcommon.SplunkStandalone, "stack"),
				}}
				sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "splunk", Image: appliedImage}}
				builder.WithObjects(sts)
			}
			calls := 0
			policy := spltest.SplunkVersionPolicyFunc(func(_ context.Context, _ client.Reader, req splcommon.VersionPolicyRequest) (splcommon.VersionPolicyResult, error) {
				calls++
				require.Equal(t, "stack", req.CR.GetName())
				require.Equal(t, requestedImage, req.Requested.Reference)
				require.Equal(t, !tc.withWorkload, req.FreshInstall)
				if tc.withWorkload {
					require.Equal(t, appliedImage, req.Current.Reference)
				} else {
					require.Nil(t, req.Current.Version)
				}
				return tc.decision, tc.evaluationErr
			})
			server := NewWebhookServer(WebhookServerOptions{
				Client: builder.Build(),
				ValidatorLayers: []ValidatorLayer{
					DefaultValidators,
					NewVersionPolicyValidators(policy),
				},
			})
			review := standaloneVersionReview(t, tc.operation, tc.oldImage, requestedImage)
			review.Request.SubResource = tc.subResource
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/validate", bytes.NewReader(mustMarshal(t, review)))
			server.HandleValidate(response, request)

			require.Equal(t, tc.wantCalls, calls)
			require.Equal(t, http.StatusOK, response.Code)
			var result admissionv1.AdmissionReview
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.NotNil(t, result.Response)
			require.NotNil(t, result.Response.Result)
			require.Equal(t, tc.wantCode == http.StatusOK, result.Response.Allowed)
			require.Equal(t, tc.wantCode, result.Response.Result.Code)
			switch tc.wantCode {
			case http.StatusUnprocessableEntity:
				require.Equal(t, metav1.StatusReasonInvalid, result.Response.Result.Reason)
				require.Equal(t, "Standalone", result.Response.Result.Details.Kind)
				require.Equal(t, enterpriseApi.GroupVersion.Group, result.Response.Result.Details.Group)
				require.Equal(t, "stack", result.Response.Result.Details.Name)
				require.Equal(t, "spec.image", result.Response.Result.Details.Causes[0].Field)
				require.Contains(t, result.Response.Result.Details.Causes[0].Message, blockMessage)
			case http.StatusInternalServerError:
				require.Equal(t, metav1.StatusReasonInternalError, result.Response.Result.Reason)
				require.Contains(t, result.Response.Result.Message, splcommon.VersionPolicyEvaluationFailedMessage)
				require.NotContains(t, response.Body.String(), internalDetail)
			}
		})
	}
}

func TestSearchHeadClusterVersionPolicyAdmissionTargets(t *testing.T) {
	const (
		memberImage    = "example/splunk:10.9.0"
		deployerImage  = "example/splunk:10.10.0"
		requestedImage = "example/splunk:10.12.0"
	)

	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	for _, tc := range []struct {
		name              string
		noah              bool
		withDeployer      bool
		wantCurrentImages []string
	}{
		{name: "classic checks deployer and members", withDeployer: true, wantCurrentImages: []string{deployerImage, memberImage}},
		{name: "Noah without a deployer", noah: true, wantCurrentImages: []string{memberImage}},
		{name: "Noah with a leftover deployer", noah: true, withDeployer: true, wantCurrentImages: []string{memberImage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := &enterpriseApi.SearchHeadCluster{
				TypeMeta:   metav1.TypeMeta{APIVersion: enterpriseApi.GroupVersion.String(), Kind: "SearchHeadCluster"},
				ObjectMeta: metav1.ObjectMeta{Name: "stack", Namespace: "test"},
			}
			cr.Spec.Replicas = 3
			cr.Spec.Image = requestedImage
			if tc.noah {
				cr.Spec.NoahClusterRef = &corev1.LocalObjectReference{Name: "noah"}
			}
			oldCR := cr.DeepCopy()
			oldCR.Spec.Image = memberImage

			statefulSet := func(role splcommon.InstanceType, image string) *appsv1.StatefulSet {
				sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
					Namespace: cr.Namespace, Name: splutil.GetSplunkStatefulsetName(role, cr.Name),
				}}
				sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "splunk", Image: image}}
				return sts
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(statefulSet(splcommon.SplunkSearchHead, memberImage))
			if tc.withDeployer {
				builder.WithObjects(statefulSet(splcommon.SplunkDeployer, deployerImage))
			}

			var currentImages []string
			policy := spltest.SplunkVersionPolicyFunc(func(_ context.Context, _ client.Reader, req splcommon.VersionPolicyRequest) (splcommon.VersionPolicyResult, error) {
				require.Equal(t, requestedImage, req.Requested.Reference)
				currentImages = append(currentImages, req.Current.Reference)
				if tc.noah && req.Current.Reference != memberImage {
					return splcommon.VersionPolicyResult{
						Decision: splcommon.VersionPolicyBlock,
						Reason:   enterpriseApi.ReasonKVMigrationIncomplete,
						Message:  "Complete KV migration first.",
					}, nil
				}
				return splcommon.VersionPolicyResult{Decision: splcommon.VersionPolicyAllow}, nil
			})
			review := &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
				Operation: admissionv1.Update,
				Namespace: cr.Namespace,
				Resource:  metav1.GroupVersionResource(SearchHeadClusterGVR),
				Object:    runtime.RawExtension{Raw: mustMarshal(t, cr)},
				OldObject: runtime.RawExtension{Raw: mustMarshal(t, oldCR)},
			}}
			layers := []ValidatorLayer{
				DefaultValidators,
				NewVersionPolicyValidators(policy),
			}
			_, err := validateAdmission(t.Context(), review, layers, builder.Build())
			require.NoError(t, err)
			require.Equal(t, tc.wantCurrentImages, currentImages)
		})
	}
}

func standaloneVersionReview(t *testing.T, operation admissionv1.Operation, oldImage, image string) *admissionv1.AdmissionReview {
	t.Helper()
	cr := &enterpriseApi.Standalone{
		TypeMeta:   metav1.TypeMeta{APIVersion: enterpriseApi.GroupVersion.String(), Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{Name: "stack", Namespace: "test"},
	}
	cr.Spec.Image = image
	request := &admissionv1.AdmissionRequest{
		UID: "version-policy-request", Operation: operation, Namespace: cr.Namespace, Name: cr.Name,
		Resource: metav1.GroupVersionResource{Group: StandaloneGVR.Group, Version: StandaloneGVR.Version, Resource: StandaloneGVR.Resource},
		Object:   runtime.RawExtension{Raw: mustMarshal(t, cr)},
	}
	if operation == admissionv1.Update {
		oldCR := cr.DeepCopy()
		oldCR.Spec.Image = oldImage
		request.OldObject = runtime.RawExtension{Raw: mustMarshal(t, oldCR)}
	}
	return &admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request:  request,
	}
}
