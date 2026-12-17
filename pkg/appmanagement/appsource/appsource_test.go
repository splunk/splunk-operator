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

package appsource

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := appsv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme(corev1): %v", err)
	}
	return s
}

// fakeProvider is a providers.Provider test double. AppSource only calls Check
// and Close; Resolve and Open fail if reached.
type fakeProvider struct {
	checkErr error
	closed   bool
}

func (p *fakeProvider) Check(ctx context.Context) error { return p.checkErr }

func (p *fakeProvider) Resolve(ctx context.Context, spec providers.PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	return nil, errors.New("fakeProvider: Resolve not supported")
}

func (p *fakeProvider) Open(ctx context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	return nil, errors.New("fakeProvider: Open not supported")
}

func (p *fakeProvider) Close() error {
	p.closed = true
	return nil
}

// fakeFactory is a providers.Factory test double that returns provider (or
// newErr) and counts calls to New.
type fakeFactory struct {
	provider *fakeProvider
	newErr   error
	newCalls int
}

func (f *fakeFactory) New(ctx context.Context, source *appsv1alpha1.AppSource, secret *corev1.Secret) (providers.Provider, error) {
	f.newCalls++
	if f.newErr != nil {
		return nil, f.newErr
	}
	return f.provider, nil
}

// fakeRetryAfterError implements the unexported retryAfterError interface so
// completeReconcile's throttling branch can be exercised directly.
type fakeRetryAfterError struct {
	msg   string
	after time.Duration
}

func (e *fakeRetryAfterError) Error() string             { return e.msg }
func (e *fakeRetryAfterError) RetryAfter() time.Duration { return e.after }

func newGitAppSource(name string) *appsv1alpha1.AppSource {
	return &appsv1alpha1.AppSource{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Generation: 1},
		Spec: appsv1alpha1.AppSourceSpec{
			Type: "git",
			Git:  &appsv1alpha1.AppSourceGitSpec{Repo: "https://example.com/repo.git"},
		},
	}
}

func newS3AppSource(name, secretName string) *appsv1alpha1.AppSource {
	return &appsv1alpha1.AppSource{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Generation: 1},
		Spec: appsv1alpha1.AppSourceSpec{
			Type: "s3",
			S3:   &appsv1alpha1.AppSourceS3Spec{Bucket: "apps", Region: "us-east-1"},
			Auth: &appsv1alpha1.AppSourceAuth{SecretRef: corev1.LocalObjectReference{Name: secretName}},
		},
	}
}

func newSecret(name string, data map[string]string) *corev1.Secret {
	byteData := make(map[string][]byte, len(data))
	for k, v := range data {
		byteData[k] = []byte(v)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       byteData,
	}
}

// assertNotReady confirms setNotReady's mirror-into-Ready behavior: both the
// named gate condition and the top-level Ready condition must be False with
// the same reason.
func assertNotReady(t *testing.T, appSource *appsv1alpha1.AppSource, gate, reason string) {
	t.Helper()
	gateCond := meta.FindStatusCondition(appSource.Status.Conditions, gate)
	if gateCond == nil || gateCond.Status != metav1.ConditionFalse || gateCond.Reason != reason {
		t.Errorf("%s condition = %+v, want False/%s", gate, gateCond, reason)
	}
	readyCond := meta.FindStatusCondition(appSource.Status.Conditions, appsv1alpha1.AppSourceConditionReady)
	if readyCond == nil || readyCond.Status != metav1.ConditionFalse || readyCond.Reason != reason {
		t.Errorf("Ready condition = %+v, want False/%s", readyCond, reason)
	}
}

func assertReady(t *testing.T, appSource *appsv1alpha1.AppSource, status metav1.ConditionStatus, reason string) {
	t.Helper()
	cond := meta.FindStatusCondition(appSource.Status.Conditions, appsv1alpha1.AppSourceConditionReady)
	if cond == nil {
		t.Fatal("expected a Ready condition to be set")
	}
	if cond.Status != status || cond.Reason != reason {
		t.Errorf("Ready condition = %+v, want status=%s reason=%s", cond, status, reason)
	}
}

func TestValidateSecret(t *testing.T) {
	t.Run("anonymous git needs no secret", func(t *testing.T) {
		appSource := newGitAppSource("git-anon")
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(appSource).Build()

		secret, err := validateSecret(context.Background(), c, appSource)
		if err != nil {
			t.Errorf("validateSecret returned error: %v", err)
		}
		if secret != nil {
			t.Errorf("secret = %v, want nil", secret)
		}
		cond := meta.FindStatusCondition(appSource.Status.Conditions, appsv1alpha1.AppSourceConditionSecretValid)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != appsv1alpha1.ReasonAppSourceSecretOptional {
			t.Errorf("SecretValid condition = %+v, want True/%s", cond, appsv1alpha1.ReasonAppSourceSecretOptional)
		}
	})

	t.Run("missing auth is rejected for non-git types", func(t *testing.T) {
		for _, sourceType := range []string{"s3", "gcs", "azureBlob", "splunkbase", "", "unknown"} {
			t.Run(sourceType, func(t *testing.T) {
				appSource := &appsv1alpha1.AppSource{
					Spec: appsv1alpha1.AppSourceSpec{Type: sourceType},
				}
				c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).Build()

				secret, err := validateSecret(context.Background(), c, appSource)
				if !errors.Is(err, reconcile.TerminalError(nil)) {
					t.Errorf("validateSecret error = %v, want a terminal error for missing auth", err)
				}
				if secret != nil {
					t.Errorf("secret = %v, want nil", secret)
				}
				assertNotReady(t, appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretDataMissing)
			})
		}
	})

	t.Run("secret not found", func(t *testing.T) {
		appSource := newS3AppSource("s3-missing-secret", "does-not-exist")
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(appSource).Build()

		_, err := validateSecret(context.Background(), c, appSource)
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("validateSecret error = %v, want it to mention not found", err)
		}
		if !errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("validateSecret error = %v, want a terminal error (the Secret watch re-triggers reconcile)", err)
		}
		assertNotReady(t, appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretNotFound)
	})

	t.Run("secret read hard error", func(t *testing.T) {
		appSource := newS3AppSource("s3-read-error", "s3-creds")
		getErr := errors.New("etcd is unavailable")
		c := fake.NewClientBuilder().
			WithScheme(newTestScheme(t)).
			WithObjects(appSource).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						return getErr
					}
					return cli.Get(ctx, key, obj, opts...)
				},
			}).
			Build()

		_, err := validateSecret(context.Background(), c, appSource)
		if err == nil || !strings.Contains(err.Error(), "etcd is unavailable") {
			t.Errorf("validateSecret error = %v, want it to wrap the read failure", err)
		}
		if errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("validateSecret error = %v, want a retryable error for a transient read failure", err)
		}
		assertNotReady(t, appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretReadFailed)
	})

	t.Run("secret missing required keys", func(t *testing.T) {
		appSource := newS3AppSource("s3-partial-secret", "s3-creds")
		secret := newSecret("s3-creds", map[string]string{"s3_access_key": "present"})
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(appSource, secret).Build()

		_, err := validateSecret(context.Background(), c, appSource)
		if err == nil || !strings.Contains(err.Error(), "s3_secret_key") {
			t.Errorf("validateSecret error = %v, want it to name the missing key", err)
		}
		if !errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("validateSecret error = %v, want a terminal error (the Secret watch re-triggers reconcile)", err)
		}
		assertNotReady(t, appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretDataMissing)
	})

	t.Run("valid secret", func(t *testing.T) {
		appSource := newS3AppSource("s3-valid-secret", "s3-creds")
		secret := newSecret("s3-creds", map[string]string{"s3_access_key": "a", "s3_secret_key": "b"})
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(appSource, secret).Build()

		got, err := validateSecret(context.Background(), c, appSource)
		if err != nil {
			t.Errorf("validateSecret returned error: %v", err)
		}
		if got == nil || got.Name != "s3-creds" {
			t.Errorf("secret = %v, want the resolved s3-creds secret", got)
		}
		cond := meta.FindStatusCondition(appSource.Status.Conditions, appsv1alpha1.AppSourceConditionSecretValid)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != appsv1alpha1.ReasonAppSourceSecretValid {
			t.Errorf("SecretValid condition = %+v, want True/%s", cond, appsv1alpha1.ReasonAppSourceSecretValid)
		}
	})
}

func TestEvaluateBackend(t *testing.T) {
	t.Run("provider creation fails", func(t *testing.T) {
		appSource := newGitAppSource("backend-create-fail")
		factory := &fakeFactory{newErr: errors.New("bad credentials")}

		err := evaluateBackend(context.Background(), factory, appSource, nil)
		if err == nil || !strings.Contains(err.Error(), "bad credentials") {
			t.Errorf("evaluateBackend error = %v, want it to surface the factory error", err)
		}
		assertNotReady(t, appSource, appsv1alpha1.AppSourceConditionBackendAccessible, appsv1alpha1.ReasonAppSourceProviderCreateFailed)
	})

	t.Run("backend check fails but provider is still closed", func(t *testing.T) {
		appSource := newGitAppSource("backend-check-fail")
		provider := &fakeProvider{checkErr: errors.New("connection refused")}
		factory := &fakeFactory{provider: provider}

		err := evaluateBackend(context.Background(), factory, appSource, nil)
		if err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("evaluateBackend error = %v, want it to surface the check error", err)
		}
		assertNotReady(t, appSource, appsv1alpha1.AppSourceConditionBackendAccessible, appsv1alpha1.ReasonAppSourceBackendCheckFailed)
		if !provider.closed {
			t.Error("provider was not closed after a failed Check")
		}
	})

	t.Run("success", func(t *testing.T) {
		appSource := newGitAppSource("backend-success")
		provider := &fakeProvider{}
		factory := &fakeFactory{provider: provider}

		if err := evaluateBackend(context.Background(), factory, appSource, nil); err != nil {
			t.Errorf("evaluateBackend returned error: %v", err)
		}
		cond := meta.FindStatusCondition(appSource.Status.Conditions, appsv1alpha1.AppSourceConditionBackendAccessible)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != appsv1alpha1.ReasonAppSourceBackendReachable {
			t.Errorf("BackendAccessible condition = %+v, want True/%s", cond, appsv1alpha1.ReasonAppSourceBackendReachable)
		}
		if !provider.closed {
			t.Error("provider was not closed after a successful Check")
		}
	})
}

func TestSetReadyCondition(t *testing.T) {
	newCond := func(condType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
		return metav1.Condition{Type: condType, Status: status, Reason: reason, Message: message}
	}

	t.Run("missing SecretValid", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
		setReadyCondition(appSource)
		assertReady(t, appSource, metav1.ConditionFalse, appsv1alpha1.ReasonAppSourceStatusIncomplete)
	})

	t.Run("SecretValid false", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: appsv1alpha1.AppSourceStatus{Conditions: []metav1.Condition{
				newCond(appsv1alpha1.AppSourceConditionSecretValid, metav1.ConditionFalse, "SecretNotFound", "nope"),
			}},
		}
		setReadyCondition(appSource)
		assertReady(t, appSource, metav1.ConditionFalse, "SecretNotFound")
	})

	t.Run("SecretValid true, missing BackendAccessible", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: appsv1alpha1.AppSourceStatus{Conditions: []metav1.Condition{
				newCond(appsv1alpha1.AppSourceConditionSecretValid, metav1.ConditionTrue, "SecretValid", "ok"),
			}},
		}
		setReadyCondition(appSource)
		assertReady(t, appSource, metav1.ConditionFalse, appsv1alpha1.ReasonAppSourceStatusIncomplete)
	})

	t.Run("SecretValid true, BackendAccessible false", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: appsv1alpha1.AppSourceStatus{Conditions: []metav1.Condition{
				newCond(appsv1alpha1.AppSourceConditionSecretValid, metav1.ConditionTrue, "SecretValid", "ok"),
				newCond(appsv1alpha1.AppSourceConditionBackendAccessible, metav1.ConditionFalse, "BackendCheckFailed", "down"),
			}},
		}
		setReadyCondition(appSource)
		assertReady(t, appSource, metav1.ConditionFalse, "BackendCheckFailed")
	})

	t.Run("both true", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: appsv1alpha1.AppSourceStatus{Conditions: []metav1.Condition{
				newCond(appsv1alpha1.AppSourceConditionSecretValid, metav1.ConditionTrue, "SecretValid", "ok"),
				newCond(appsv1alpha1.AppSourceConditionBackendAccessible, metav1.ConditionTrue, "BackendReachable", "up"),
			}},
		}
		setReadyCondition(appSource)
		assertReady(t, appSource, metav1.ConditionTrue, appsv1alpha1.ReasonAppSourceAvailable)
	})
}

func TestRequiredSecretKeys(t *testing.T) {
	cases := []struct {
		name string
		src  *appsv1alpha1.AppSource
		want []string
	}{
		{"s3", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "s3"}}, s3SecretKeys},
		{"azureBlob", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "azureBlob"}}, azureBlobSecretKeys},
		{"gcs", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "gcs"}}, gcsSecretKeys},
		{"git with auth", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "git", Auth: &appsv1alpha1.AppSourceAuth{}}}, gitHTTPSSecretKeys},
		{"git without auth", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "git"}}, nil},
		{"splunkbase", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "splunkbase"}}, splunkbaseSecretKeys},
		{"unrecognized", &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "unknown"}}, nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := requiredSecretKeys(c.src)
			if !slices.Equal(got, c.want) {
				t.Errorf("requiredSecretKeys(%s) = %v, want %v", c.name, got, c.want)
			}
		})
	}
}

func TestMissingSecretKeys(t *testing.T) {
	secret := newSecret("creds", map[string]string{"present": "x"})

	cases := []struct {
		name     string
		required []string
		want     []string
	}{
		{"no required keys", nil, []string{}},
		{"all present", []string{"present"}, []string{}},
		{"some missing", []string{"present", "missing1", "missing2"}, []string{"missing1", "missing2"}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := missingSecretKeys(secret, c.required)
			if !slices.Equal(got, c.want) {
				t.Errorf("missingSecretKeys(%v) = %v, want %v", c.required, got, c.want)
			}
		})
	}
}

func TestCompleteReconcile(t *testing.T) {
	newTestAppSource := func(name string) *appsv1alpha1.AppSource {
		return &appsv1alpha1.AppSource{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Generation: 1}}
	}

	t.Run("nil error persists status and returns an empty result", func(t *testing.T) {
		appSource := newTestAppSource("complete-nil")
		appSource.Status.ObservedGeneration = 1
		original := &appsv1alpha1.AppSourceStatus{}
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()

		result, err := completeReconcile(context.Background(), c, appSource, original, nil)
		if err != nil {
			t.Errorf("completeReconcile returned error: %v", err)
		}
		if result != (reconcile.Result{}) {
			t.Errorf("result = %+v, want empty", result)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: "complete-nil", Namespace: "default"}, got); err != nil {
			t.Errorf("Get: %v", err)
		}
		if got.Status.ObservedGeneration != 1 {
			t.Errorf("persisted ObservedGeneration = %d, want 1", got.Status.ObservedGeneration)
		}
	})

	t.Run("retryAfterError requeues after its duration", func(t *testing.T) {
		appSource := newTestAppSource("complete-retry")
		original := appSource.Status.DeepCopy()
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()

		result, err := completeReconcile(context.Background(), c, appSource, original, &fakeRetryAfterError{msg: "throttled", after: 26 * time.Second})
		if err != nil {
			t.Errorf("completeReconcile returned error: %v, want nil (throttling is not a failure)", err)
		}
		if result.RequeueAfter != 26*time.Second {
			t.Errorf("RequeueAfter = %v, want 26s", result.RequeueAfter)
		}
	})

	t.Run("retryAfterError with a non-positive duration falls back to the default backoff", func(t *testing.T) {
		appSource := newTestAppSource("complete-retry-default")
		original := appSource.Status.DeepCopy()
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()

		result, err := completeReconcile(context.Background(), c, appSource, original, &fakeRetryAfterError{msg: "throttled", after: 0})
		if err != nil {
			t.Errorf("completeReconcile returned error: %v", err)
		}
		if result.RequeueAfter != defaultThrottleBackoff {
			t.Errorf("RequeueAfter = %v, want the default %v", result.RequeueAfter, defaultThrottleBackoff)
		}
	})

	t.Run("plain error is returned as-is", func(t *testing.T) {
		appSource := newTestAppSource("complete-plain-error")
		original := appSource.Status.DeepCopy()
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()

		wantErr := errors.New("backend unreachable")
		_, err := completeReconcile(context.Background(), c, appSource, original, wantErr)
		if !errors.Is(err, wantErr) {
			t.Errorf("completeReconcile error = %v, want it to be/wrap %v", err, wantErr)
		}
	})

	newStatusRejectingClient := func(t *testing.T, appSource *appsv1alpha1.AppSource) client.Client {
		return fake.NewClientBuilder().
			WithScheme(newTestScheme(t)).
			WithStatusSubresource(appSource).
			WithObjects(appSource).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cli client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					return errors.New("status update rejected")
				},
			}).
			Build()
	}

	t.Run("status update failure mentions both errors", func(t *testing.T) {
		appSource := newTestAppSource("complete-update-fails")
		original := &appsv1alpha1.AppSourceStatus{ObservedGeneration: 99} // force a diff so Update is attempted
		c := newStatusRejectingClient(t, appSource)

		_, err := completeReconcile(context.Background(), c, appSource, original, errors.New("original failure"))
		if err == nil || !strings.Contains(err.Error(), "status update rejected") || !strings.Contains(err.Error(), "original failure") {
			t.Errorf("completeReconcile error = %v, want it to mention both the original and update failures", err)
		}
	})

	t.Run("status update failure stays retryable after a terminal error", func(t *testing.T) {
		appSource := newTestAppSource("complete-update-fails-terminal")
		original := &appsv1alpha1.AppSourceStatus{ObservedGeneration: 99} // force a diff so Update is attempted
		c := newStatusRejectingClient(t, appSource)

		_, err := completeReconcile(context.Background(), c, appSource, original, reconcile.TerminalError(errors.New("secret not found")))
		if err == nil || !strings.Contains(err.Error(), "status update rejected") {
			t.Errorf("completeReconcile error = %v, want it to surface the update failure", err)
		}
		if errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("completeReconcile error = %v, want it retryable so status is eventually persisted", err)
		}
	})

	t.Run("terminal error is returned as terminal", func(t *testing.T) {
		appSource := newTestAppSource("complete-terminal")
		original := appSource.Status.DeepCopy()
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()

		_, err := completeReconcile(context.Background(), c, appSource, original, reconcile.TerminalError(errors.New("secret not found")))
		if !errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("completeReconcile error = %v, want a terminal error", err)
		}
	})
}

func TestUpdateStatusIfNeeded(t *testing.T) {
	t.Run("unchanged status is a no-op", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{ObjectMeta: metav1.ObjectMeta{Name: "unchanged", Namespace: "default"}}
		original := appSource.Status.DeepCopy()
		c := fake.NewClientBuilder().
			WithScheme(newTestScheme(t)).
			WithStatusSubresource(appSource).
			WithObjects(appSource).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cli client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					t.Error("Status().Update should not be called when status is unchanged")
					return nil
				},
			}).
			Build()

		if err := updateStatusIfNeeded(context.Background(), c, appSource, original); err != nil {
			t.Errorf("updateStatusIfNeeded returned error: %v", err)
		}
	})

	t.Run("changed status is persisted", func(t *testing.T) {
		appSource := &appsv1alpha1.AppSource{ObjectMeta: metav1.ObjectMeta{Name: "changed", Namespace: "default"}}
		original := appSource.Status.DeepCopy()
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()

		appSource.Status.ObservedGeneration = 5
		if err := updateStatusIfNeeded(context.Background(), c, appSource, original); err != nil {
			t.Errorf("updateStatusIfNeeded returned error: %v", err)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: "changed", Namespace: "default"}, got); err != nil {
			t.Errorf("Get: %v", err)
		}
		if got.Status.ObservedGeneration != 5 {
			t.Errorf("persisted ObservedGeneration = %d, want 5", got.Status.ObservedGeneration)
		}
	})
}

func TestReconcile(t *testing.T) {
	keyFor := func(appSource *appsv1alpha1.AppSource) types.NamespacedName {
		return types.NamespacedName{Name: appSource.Name, Namespace: appSource.Namespace}
	}

	t.Run("appsource not found is a no-op", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).Build()
		factory := &fakeFactory{provider: &fakeProvider{}}

		result, err := Reconcile(context.Background(), c, types.NamespacedName{Name: "missing", Namespace: "default"}, factory)
		if err != nil {
			t.Errorf("Reconcile returned error: %v", err)
		}
		if result != (reconcile.Result{}) {
			t.Errorf("result = %+v, want empty", result)
		}
	})

	t.Run("deleting appsource is an immediate no-op", func(t *testing.T) {
		deletionTime := metav1.NewTime(time.Now())
		appSource := newGitAppSource("deleting")
		appSource.Finalizers = []string{"example.com/other-finalizer"}
		appSource.DeletionTimestamp = &deletionTime
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(appSource).Build()
		factory := &fakeFactory{provider: &fakeProvider{}}

		result, err := Reconcile(context.Background(), c, keyFor(appSource), factory)
		if err != nil {
			t.Errorf("Reconcile returned error: %v", err)
		}
		if result != (reconcile.Result{}) {
			t.Errorf("result = %+v, want empty", result)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), keyFor(appSource), got); err != nil {
			t.Errorf("Get: %v", err)
		}
		if len(got.Status.Conditions) != 0 {
			t.Errorf("status = %+v, want no conditions set for a deleting AppSource", got.Status)
		}
	})

	t.Run("success path reaches Ready=True", func(t *testing.T) {
		appSource := newGitAppSource("success")
		appSource.Generation = 3
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()
		factory := &fakeFactory{provider: &fakeProvider{}}

		if _, err := Reconcile(context.Background(), c, keyFor(appSource), factory); err != nil {
			t.Errorf("Reconcile returned error: %v", err)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), keyFor(appSource), got); err != nil {
			t.Errorf("Get: %v", err)
		}
		readyCond := meta.FindStatusCondition(got.Status.Conditions, appsv1alpha1.AppSourceConditionReady)
		if readyCond == nil || readyCond.Status != metav1.ConditionTrue {
			t.Errorf("Ready condition = %+v, want True", readyCond)
		}
		if got.Status.LastPolledTime == nil {
			t.Error("LastPolledTime was not set")
		}
		if got.Status.ObservedGeneration != 3 {
			t.Errorf("ObservedGeneration = %d, want 3", got.Status.ObservedGeneration)
		}
	})

	t.Run("secret validation failure stops before the backend check", func(t *testing.T) {
		appSource := newS3AppSource("secret-fail", "does-not-exist")
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()
		factory := &fakeFactory{provider: &fakeProvider{}}

		// A missing Secret is terminal: controller-runtime does not requeue, and
		// the Secret watch re-triggers reconcile once the Secret is created.
		_, err := Reconcile(context.Background(), c, keyFor(appSource), factory)
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("Reconcile error = %v, want it to mention the missing secret", err)
		}
		if !errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("Reconcile error = %v, want a terminal error", err)
		}

		if factory.newCalls != 0 {
			t.Errorf("factory was called %d times, want 0 (should stop at the secret check)", factory.newCalls)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), keyFor(appSource), got); err != nil {
			t.Errorf("Get: %v", err)
		}
		readyCond := meta.FindStatusCondition(got.Status.Conditions, appsv1alpha1.AppSourceConditionReady)
		if readyCond == nil || readyCond.Status != metav1.ConditionFalse || readyCond.Reason != appsv1alpha1.ReasonAppSourceSecretNotFound {
			t.Errorf("Ready condition = %+v, want False/%s", readyCond, appsv1alpha1.ReasonAppSourceSecretNotFound)
		}
	})

	t.Run("missing auth stops before the backend check", func(t *testing.T) {
		appSource := newS3AppSource("missing-auth", "unused")
		appSource.Spec.Auth = nil
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()
		factory := &fakeFactory{provider: &fakeProvider{}}

		result, err := Reconcile(context.Background(), c, keyFor(appSource), factory)
		if !errors.Is(err, reconcile.TerminalError(nil)) {
			t.Errorf("Reconcile error = %v, want a terminal error for missing auth", err)
		}
		if result != (reconcile.Result{}) {
			t.Errorf("result = %+v, want empty", result)
		}
		if factory.newCalls != 0 {
			t.Errorf("factory was called %d times, want 0", factory.newCalls)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), keyFor(appSource), got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		assertNotReady(t, got, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretDataMissing)
		if got.Status.LastPolledTime != nil {
			t.Errorf("LastPolledTime = %v, want nil when credential validation fails", got.Status.LastPolledTime)
		}
	})

	t.Run("backend check failure", func(t *testing.T) {
		appSource := newGitAppSource("backend-fail")
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(appSource).WithObjects(appSource).Build()
		factory := &fakeFactory{provider: &fakeProvider{checkErr: errors.New("unreachable")}}

		// Same as above: a plain backend-check error is not a retryAfterError,
		// so Reconcile surfaces it as-is for controller-runtime's own backoff.
		if _, err := Reconcile(context.Background(), c, keyFor(appSource), factory); err == nil || !strings.Contains(err.Error(), "unreachable") {
			t.Errorf("Reconcile error = %v, want it to mention the backend failure", err)
		}

		got := &appsv1alpha1.AppSource{}
		if err := c.Get(context.Background(), keyFor(appSource), got); err != nil {
			t.Errorf("Get: %v", err)
		}
		readyCond := meta.FindStatusCondition(got.Status.Conditions, appsv1alpha1.AppSourceConditionReady)
		if readyCond == nil || readyCond.Status != metav1.ConditionFalse || readyCond.Reason != appsv1alpha1.ReasonAppSourceBackendCheckFailed {
			t.Errorf("Ready condition = %+v, want False/%s", readyCond, appsv1alpha1.ReasonAppSourceBackendCheckFailed)
		}
	})
}
