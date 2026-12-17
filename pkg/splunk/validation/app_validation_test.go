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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
)

func TestValidateAppCreate(t *testing.T) {
	tests := []struct {
		name          string
		app           *appsv1alpha1.App
		objects       []client.Object
		wantErrCount  int
		wantErrFields []string
		wantMessage   string
	}{
		{
			name: "valid app",
			app:  newValidApp("app-one"),
			objects: []client.Object{
				newAppSource("source-one"),
			},
			wantErrCount: 0,
		},
		{
			name:         "missing referenced AppSource",
			app:          newValidApp("app-one"),
			wantErrCount: 1,
			wantErrFields: []string{
				"spec.sourceRef.name",
			},
			wantMessage: "Not found",
		},
		{
			name: "duplicate target appID tuple",
			app:  newValidApp("app-two"),
			objects: []client.Object{
				newAppSource("source-one"),
				newValidApp("app-existing"),
			},
			wantErrCount: 1,
			wantErrFields: []string{
				"spec",
			},
			wantMessage: "same targetRef and appID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vc := NewValidationContext(context.Background(), newValidationClient(t, tt.objects...), tt.app.Namespace)
			errs := ValidateAppCreateWithContext(tt.app, vc)
			require.Len(t, errs, tt.wantErrCount)

			for i, wantField := range tt.wantErrFields {
				assert.Equal(t, wantField, errs[i].Field)
			}

			if tt.wantMessage != "" && len(errs) > 0 {
				assert.Contains(t, errs[0].Error(), tt.wantMessage)
			}
		})
	}
}

func TestValidateAppUpdate(t *testing.T) {
	tests := []struct {
		name          string
		app           *appsv1alpha1.App
		oldApp        *appsv1alpha1.App
		objects       []client.Object
		wantErrCount  int
		wantErrFields []string
	}{
		{
			name: "webhook allows mutable field changes",
			app: func() *appsv1alpha1.App {
				app := newValidApp("app-one")
				app.Spec.Version = "2.0.0"
				app.Spec.Package.Path = ptr.To("apps/sample-app-v2.tgz")
				return app
			}(),
			oldApp: func() *appsv1alpha1.App {
				app := newValidApp("app-one")
				app.Spec.Version = "1.0.0"
				app.Spec.Package.Path = ptr.To("apps/sample-app-v1.tgz")
				return app
			}(),
			objects: []client.Object{
				newAppSource("source-one"),
			},
			wantErrCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vc := NewValidationContext(context.Background(), newValidationClient(t, tt.objects...), tt.app.Namespace)
			errs := ValidateAppUpdateWithContext(tt.app, tt.oldApp, vc)
			require.Len(t, errs, tt.wantErrCount)

			for i, wantField := range tt.wantErrFields {
				assert.Equal(t, wantField, errs[i].Field)
			}
		})
	}
}

func TestValidateAppPackageReference(t *testing.T) {
	tests := []struct {
		name         string
		app          *appsv1alpha1.App
		source       *appsv1alpha1.AppSource
		wantErrCount int
	}{
		{
			name: "private source rejects omitted package",
			app: func() *appsv1alpha1.App {
				app := newValidApp("private-missing-package")
				app.Spec.Package = nil
				return app
			}(),
			source:       newAppSource("source-one"),
			wantErrCount: 1,
		},
		{
			name: "private source requires package path",
			app: func() *appsv1alpha1.App {
				app := newValidApp("private-missing-path")
				app.Spec.Package.Path = nil
				return app
			}(),
			source:       newAppSource("source-one"),
			wantErrCount: 1,
		},
		{
			name: "private source accepts existing version format",
			app: func() *appsv1alpha1.App {
				app := newValidApp("existing-version-format")
				app.Spec.Version = "1.2-beta"
				return app
			}(),
			source:       newAppSource("source-one"),
			wantErrCount: 0,
		},
		{
			name: "Splunkbase source accepts omitted package",
			app: func() *appsv1alpha1.App {
				app := newValidApp("splunkbase-no-package")
				app.Spec.Package = nil
				return app
			}(),
			source:       newSplunkbaseSource("source-one"),
			wantErrCount: 0,
		},
		{
			name: "Splunkbase source derives package path",
			app: func() *appsv1alpha1.App {
				app := newValidApp("splunkbase-app")
				app.Spec.Package.Path = nil
				return app
			}(),
			source:       newSplunkbaseSource("source-one"),
			wantErrCount: 0,
		},
		{
			name: "Splunkbase rejects arbitrary package path",
			app: func() *appsv1alpha1.App {
				app := newValidApp("splunkbase-invalid-path")
				app.Spec.Package.Path = ptr.To("apps/sample-app.tgz")
				return app
			}(),
			source:       newSplunkbaseSource("source-one"),
			wantErrCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vc := NewValidationContext(context.Background(), newValidationClient(t, tt.source), tt.app.Namespace)
			errs := ValidateAppCreateWithContext(tt.app, vc)
			require.Len(t, errs, tt.wantErrCount)
		})
	}
}

// TestValidateAdmissionReviewForApp exercises the real production path: the
// App entry in DefaultValidators, invoked through ValidateWithClient the same
// way the webhook server does once given a client.
func TestValidateAdmissionReviewForApp(t *testing.T) {
	app := newValidApp("app-one")

	raw, err := json.Marshal(app)
	require.NoError(t, err)

	admissionReview := &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:       "app-test-uid",
			Operation: admissionv1.Create,
			Resource: metav1.GroupVersionResource{
				Group:    appsv1alpha1.GroupVersion.Group,
				Version:  appsv1alpha1.GroupVersion.Version,
				Resource: "apps",
			},
			Object: runtime.RawExtension{Raw: raw},
		},
	}

	warnings, err := ValidateWithClient(admissionReview, DefaultValidators, newValidationClient(t, newAppSource("source-one")))
	assert.NoError(t, err)
	assert.Empty(t, warnings)
}

// TestValidateAdmissionReviewForApp_MissingSourceRejected confirms the
// registry-based wiring actually enforces the sourceRef-exists check when a
// client is available, not just when calling ValidateAppCreateWithContext directly.
func TestValidateAdmissionReviewForApp_MissingSourceRejected(t *testing.T) {
	app := newValidApp("app-one")

	raw, err := json.Marshal(app)
	require.NoError(t, err)

	admissionReview := &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:       "app-test-uid",
			Operation: admissionv1.Create,
			Resource: metav1.GroupVersionResource{
				Group:    appsv1alpha1.GroupVersion.Group,
				Version:  appsv1alpha1.GroupVersion.Version,
				Resource: "apps",
			},
			Object: runtime.RawExtension{Raw: raw},
		},
	}

	// No AppSource object seeded: the referenced AppSource doesn't exist.
	_, err = ValidateWithClient(admissionReview, DefaultValidators, newValidationClient(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.sourceRef.name")
}

// TestValidateAdmissionReviewForApp_NoClientSkipsChecks documents the
// current, known, intentional behavior: without a client (as happens today
// since cmd/main.go doesn't yet pass one into WebhookServerOptions), App
// validation falls back to the basic, context-free path, which has nothing
// to check and never rejects anything.
func TestValidateAdmissionReviewForApp_NoClientSkipsChecks(t *testing.T) {
	app := newValidApp("app-one")

	raw, err := json.Marshal(app)
	require.NoError(t, err)

	admissionReview := &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:       "app-test-uid",
			Operation: admissionv1.Create,
			Resource: metav1.GroupVersionResource{
				Group:    appsv1alpha1.GroupVersion.Group,
				Version:  appsv1alpha1.GroupVersion.Version,
				Resource: "apps",
			},
			Object: runtime.RawExtension{Raw: raw},
		},
	}

	// No client at all: Validate() takes this path, same as Validate(ar, validators).
	warnings, err := Validate(admissionReview, DefaultValidators)
	assert.NoError(t, err)
	assert.Empty(t, warnings)
}

func newValidationClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, appsv1alpha1.AddToScheme(scheme))

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		Build()
}

func newValidApp(name string) *appsv1alpha1.App {
	return &appsv1alpha1.App{
		TypeMeta: metav1.TypeMeta{
			APIVersion: appsv1alpha1.GroupVersion.String(),
			Kind:       "App",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: appsv1alpha1.AppSpec{
			AppID:   "sample-app",
			Version: "1.0.0",
			TargetRef: appsv1alpha1.AppTargetRef{
				Kind: "Standalone",
				Name: "standalone-sample",
			},
			SourceRef: appsv1alpha1.AppSourceRef{
				Name: "source-one",
			},
			Package: &appsv1alpha1.AppPackageSpec{Path: ptr.To("apps/sample-app.tgz")},
		},
	}
}

func newAppSource(name string) *appsv1alpha1.AppSource {
	return &appsv1alpha1.AppSource{
		TypeMeta: metav1.TypeMeta{
			APIVersion: appsv1alpha1.GroupVersion.String(),
			Kind:       "AppSource",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: appsv1alpha1.AppSourceSpec{
			Type: "s3",
			S3: &appsv1alpha1.AppSourceS3Spec{
				Bucket: "my-bucket",
				Region: "us-east-1",
			},
		},
	}
}

func newSplunkbaseSource(name string) *appsv1alpha1.AppSource {
	source := newAppSource(name)
	source.Spec.Type = "splunkbase"
	source.Spec.S3 = nil
	source.Spec.SplunkBase = &appsv1alpha1.AppSourceSplunkbaseSpec{}
	return source
}
