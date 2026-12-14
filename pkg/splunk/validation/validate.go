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
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApiV3 "github.com/splunk/splunk-operator/api/enterprise/v3"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"
)

var (
	scheme = runtime.NewScheme()
	codecs serializer.CodecFactory
)

func init() {
	_ = appsv1alpha1.AddToScheme(scheme)
	_ = enterpriseApiV3.AddToScheme(scheme)
	_ = enterpriseApi.AddToScheme(scheme)
	_ = platformApi.AddToScheme(scheme)
	_ = servicesApi.AddToScheme(scheme)
	codecs = serializer.NewCodecFactory(scheme)
}

// Validate performs validation on an AdmissionReview request
// Returns warnings (even on success) and an error if validation fails
func Validate(ar *admissionv1.AdmissionReview, validators map[schema.GroupVersionResource]Validator) ([]string, error) {
	return ValidateWithClient(ar, validators, nil)
}

// ValidateWithClient performs validation on an AdmissionReview request with a Kubernetes client
// The client enables resource existence checks (e.g., verifying secrets exist)
// Returns warnings (even on success) and an error if validation fails
func ValidateWithClient(ar *admissionv1.AdmissionReview, validators map[schema.GroupVersionResource]Validator, k8sClient client.Client) ([]string, error) {
	return validateWithClient(context.Background(), ar, validators, k8sClient)
}

// validateWithClient preserves cancellation of the HTTP admission request for all
// Kubernetes lookups performed by typed validators.
func validateWithClient(ctx context.Context, ar *admissionv1.AdmissionReview, validators map[schema.GroupVersionResource]Validator, k8sClient client.Client) ([]string, error) {
	if ar == nil || ar.Request == nil {
		return nil, fmt.Errorf("admission review or request is nil")
	}

	req := ar.Request

	// Extract GVR from request
	gvr := schema.GroupVersionResource{
		Group:    req.Resource.Group,
		Version:  req.Resource.Version,
		Resource: req.Resource.Resource,
	}

	// Lookup validator by GVR
	validator, ok := validators[gvr]
	if !ok {
		return nil, fmt.Errorf("no validator registered for resource %s", gvr.String())
	}

	obj, oldObj, err := decodeAdmissionObjects(req)
	if err != nil {
		return nil, err
	}

	// Create validation context if client is available
	var vc *ValidationContext
	if k8sClient != nil {
		vc = NewValidationContext(ctx, k8sClient, req.Namespace)
	}

	var fieldErrs field.ErrorList
	var warnings []string

	// Perform validation based on operation
	switch req.Operation {
	case admissionv1.Create:
		if vc != nil {
			fieldErrs = validator.ValidateCreateWithContext(obj, vc)
		} else {
			fieldErrs = validator.ValidateCreate(obj)
		}
		warnings = validator.GetWarningsOnCreate(obj)

	case admissionv1.Update:
		if vc != nil {
			fieldErrs = validator.ValidateUpdateWithContext(obj, oldObj, vc)
		} else {
			fieldErrs = validator.ValidateUpdate(obj, oldObj)
		}
		warnings = validator.GetWarningsOnUpdate(obj, oldObj)

	case admissionv1.Delete:
		fieldErrs = validateDeleteOperation(validator, obj, vc)

	default:
		// CONNECT and other operations are allowed by default.
		return nil, nil
	}

	// If there are validation errors, return an aggregate error
	if len(fieldErrs) > 0 {
		groupKind := validator.GetGroupKind(obj)
		name := validator.GetName(obj)
		return warnings, apierrors.NewInvalid(groupKind, name, fieldErrs)
	}

	return warnings, nil
}

func validateDeleteOperation(validator Validator, obj runtime.Object, vc *ValidationContext) field.ErrorList {
	if vc != nil {
		return validator.ValidateDeleteWithContext(obj, vc)
	}
	return validator.ValidateDelete(obj)
}

func decodeAdmissionObjects(req *admissionv1.AdmissionRequest) (runtime.Object, runtime.Object, error) {
	// DELETE requests carry the existing resource in OldObject. Object may be empty.
	rawObject := req.Object.Raw
	if req.Operation == admissionv1.Delete {
		rawObject = req.OldObject.Raw
	}
	obj, err := deserializeObject(rawObject)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to deserialize object: %w", err)
	}

	var oldObj runtime.Object
	if req.Operation != admissionv1.Delete && len(req.OldObject.Raw) > 0 {
		oldObj, err = deserializeObject(req.OldObject.Raw)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to deserialize old object: %w", err)
		}
	}
	return obj, oldObj, nil
}

// deserializeObject deserializes raw bytes into a runtime.Object
func deserializeObject(raw []byte) (runtime.Object, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty raw object")
	}

	decoder := codecs.UniversalDeserializer()
	obj, _, err := decoder.Decode(raw, nil, nil)
	if err != nil {
		return nil, err
	}

	return obj, nil
}
