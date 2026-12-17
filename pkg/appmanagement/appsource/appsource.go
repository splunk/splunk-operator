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
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"
	"github.com/splunk/splunk-operator/pkg/logging"
)

const (
	defaultThrottleBackoff = 30 * time.Second
)

var (
	s3SecretKeys         = []string{"s3_access_key", "s3_secret_key"}
	azureBlobSecretKeys  = []string{"azure_sa_name", "azure_sa_secret_key"}
	gcsSecretKeys        = []string{"key.json"}
	gitHTTPSSecretKeys   = []string{"username", "token"}
	splunkbaseSecretKeys = []string{"username", "password"}
)

type retryAfterError interface {
	RetryAfter() time.Duration
}

// Reconcile validates the AppSource secret and backend reachability and publishes
// the result in AppSource status.
func Reconcile(ctx context.Context, c client.Client, key types.NamespacedName, providerFactory providers.Factory) (reconcile.Result, error) {
	logger := logging.FromContext(ctx).With("controller", "AppSource", "name", key.Name, "namespace", key.Namespace, "reconcileID", controller.ReconcileIDFromContext(ctx))
	ctx = logging.WithLogger(ctx, logger)

	appSource := &appsv1alpha1.AppSource{}
	if err := c.Get(ctx, key, appSource); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("could not load app source data: %w", err)
	}

	logger = logger.With("type", appSource.Spec.Type, "generation", appSource.Generation)
	ctx = logging.WithLogger(ctx, logger)

	// AppSource creates and depends on no external resources, so there is
	// nothing to clean up on delete and no finalizer is needed.
	if appSource.GetDeletionTimestamp() != nil {
		return reconcile.Result{}, nil
	}

	logger.InfoContext(ctx, "Reconciling AppSource")
	originalStatus := appSource.Status.DeepCopy()

	secret, err := validateSecret(ctx, c, appSource)
	if err != nil {
		return completeReconcile(ctx, c, appSource, originalStatus, err)
	}

	if err := evaluateBackend(ctx, providerFactory, appSource, secret); err != nil {
		return completeReconcile(ctx, c, appSource, originalStatus, err)
	}

	now := metav1.Now()
	appSource.Status.LastPolledTime = &now
	appSource.Status.ObservedGeneration = appSource.Generation
	setReadyCondition(appSource)

	return completeReconcile(ctx, c, appSource, originalStatus, nil)
}

// validateSecret checks whether the referenced secret exists and carries the
// keys required for the selected backend. Only Git sources may omit auth for
// anonymous access. other backends require a credential Secret reference.
func validateSecret(ctx context.Context, c client.Client, appSource *appsv1alpha1.AppSource) (*corev1.Secret, error) {
	logger := logging.FromContext(ctx)

	if appSource.Spec.Auth == nil {
		if appSource.Spec.Type != "git" {
			err := fmt.Errorf("auth is required for AppSource type %q", appSource.Spec.Type)
			logger.ErrorContext(ctx, "AppSource authentication is required", "error", err)
			setNotReady(appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretDataMissing, err.Error())
			return nil, reconcile.TerminalError(err)
		}

		logger.InfoContext(ctx, "Skipping secret lookup", "reason", "anonymous git access")
		meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
			Type:               appsv1alpha1.AppSourceConditionSecretValid,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: appSource.Generation,
			Reason:             appsv1alpha1.ReasonAppSourceSecretOptional,
			Message:            "no secret reference is required for anonymous git access",
		})
		return nil, nil
	}

	secretName := appSource.Spec.Auth.SecretRef.Name
	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Name:      secretName,
		Namespace: appSource.Namespace,
	}

	if err := c.Get(ctx, secretKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			logger.ErrorContext(ctx, "Referenced secret was not found", "error", err, "secret", secretName)
			setNotReady(appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretNotFound, fmt.Sprintf("referenced secret %q was not found", secretName))
			return nil, reconcile.TerminalError(fmt.Errorf("referenced secret %q not found", secretName))
		}

		logger.ErrorContext(ctx, "Failed to read referenced secret", "error", err, "secret", secretName)
		setNotReady(appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretReadFailed, fmt.Sprintf("failed to read referenced secret %q: %v", secretName, err))
		return nil, fmt.Errorf("failed to read referenced secret %q: %w", secretName, err)
	}

	requiredKeys := requiredSecretKeys(appSource)
	if len(requiredKeys) > 0 {
		missingKeys := missingSecretKeys(secret, requiredKeys)
		if len(missingKeys) > 0 {
			logger.WarnContext(ctx, "Referenced secret is missing required keys", "secret", secretName, "keys", missingKeys)
			setNotReady(appSource, appsv1alpha1.AppSourceConditionSecretValid, appsv1alpha1.ReasonAppSourceSecretDataMissing, fmt.Sprintf("secret %q is missing required keys: %s", secretName, strings.Join(missingKeys, ", ")))
			return nil, reconcile.TerminalError(fmt.Errorf("referenced secret %q is missing required keys: %s", secretName, strings.Join(missingKeys, ", ")))
		}
	}

	logger.InfoContext(ctx, "Referenced secret validated successfully", "secret", secretName)
	meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
		Type:               appsv1alpha1.AppSourceConditionSecretValid,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: appSource.Generation,
		Reason:             appsv1alpha1.ReasonAppSourceSecretValid,
		Message:            fmt.Sprintf("referenced secret %q is valid", secretName),
	})

	return secret, nil
}

// evaluateBackend verifies backend access through the same provider used by the
// App controller to resolve and open packages.
func evaluateBackend(ctx context.Context, providerFactory providers.Factory, appSource *appsv1alpha1.AppSource, secret *corev1.Secret) error {
	provider, err := providerFactory.New(ctx, appSource, secret)
	if err != nil {
		setNotReady(appSource, appsv1alpha1.AppSourceConditionBackendAccessible, appsv1alpha1.ReasonAppSourceProviderCreateFailed, err.Error())
		return err
	}
	defer func() {
		if err := provider.Close(); err != nil {
			logging.FromContext(ctx).ErrorContext(ctx, "Failed to close AppSource provider", "error", err)
		}
	}()

	if err := provider.Check(ctx); err != nil {
		setNotReady(appSource, appsv1alpha1.AppSourceConditionBackendAccessible, appsv1alpha1.ReasonAppSourceBackendCheckFailed, err.Error())
		return err
	}

	meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
		Type:               appsv1alpha1.AppSourceConditionBackendAccessible,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: appSource.Generation,
		Reason:             appsv1alpha1.ReasonAppSourceBackendReachable,
		Message:            fmt.Sprintf("%s backend is accessible", appSource.Spec.Type),
	})
	return nil
}

// setNotReady records a failing condition and mirrors it into the Ready condition.
func setNotReady(appSource *appsv1alpha1.AppSource, gate, reason, message string) {
	meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
		Type:               gate,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: appSource.Generation,
		Reason:             reason,
		Message:            message,
	})
	meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
		Type:               appsv1alpha1.AppSourceConditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: appSource.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// setReadyCondition derives the Ready condition from the current validation conditions.
func setReadyCondition(appSource *appsv1alpha1.AppSource) {
	requiredConditions := []string{
		appsv1alpha1.AppSourceConditionSecretValid,
		appsv1alpha1.AppSourceConditionBackendAccessible,
	}

	for _, conditionType := range requiredConditions {
		condition := meta.FindStatusCondition(appSource.Status.Conditions, conditionType)
		if condition == nil {
			meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
				Type:               appsv1alpha1.AppSourceConditionReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: appSource.Generation,
				Reason:             appsv1alpha1.ReasonAppSourceStatusIncomplete,
				Message:            fmt.Sprintf("missing %s condition", conditionType),
			})
			return
		}

		if condition.Status != metav1.ConditionTrue {
			meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
				Type:               appsv1alpha1.AppSourceConditionReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: appSource.Generation,
				Reason:             condition.Reason,
				Message:            condition.Message,
			})
			return
		}
	}

	meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
		Type:               appsv1alpha1.AppSourceConditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: appSource.Generation,
		Reason:             appsv1alpha1.ReasonAppSourceAvailable,
		Message:            "AppSource configuration passed validation and endpoint checks",
	})
}

// requiredSecretKeys returns the secret keys required for the selected AppSource backend.
func requiredSecretKeys(appSource *appsv1alpha1.AppSource) []string {
	switch appSource.Spec.Type {
	case "s3":
		return s3SecretKeys
	case "azureBlob":
		return azureBlobSecretKeys
	case "gcs":
		return gcsSecretKeys
	case "git":
		if appSource.Spec.Auth != nil {
			return gitHTTPSSecretKeys
		}
		return nil
	case "splunkbase":
		return splunkbaseSecretKeys
	default:
		return nil
	}
}

// missingSecretKeys returns a slice of keys that are required but missing from the secret data.
func missingSecretKeys(secret *corev1.Secret, requiredKeys []string) []string {
	missingKeys := make([]string, 0, len(requiredKeys))
	for _, key := range requiredKeys {
		if len(secret.Data[key]) == 0 {
			missingKeys = append(missingKeys, key)
		}
	}

	return missingKeys
}

// completeReconcile updates status and converts provider throttling errors into delayed requeues.
func completeReconcile(
	ctx context.Context,
	c client.Client,
	appSource *appsv1alpha1.AppSource,
	originalStatus *appsv1alpha1.AppSourceStatus,
	reconcileErr error,
) (reconcile.Result, error) {
	logger := logging.FromContext(ctx)

	if err := updateStatusIfNeeded(ctx, c, appSource, originalStatus); err != nil {
		logger.ErrorContext(ctx, "Failed to update AppSource status", "error", err)
		// reconcileErr is not wrapped so a terminal reconcileErr cannot stop the
		// retry needed to persist status.
		if reconcileErr != nil {
			return reconcile.Result{}, fmt.Errorf("failed to update AppSource status: %w (reconcile error: %v)", err, reconcileErr)
		}
		return reconcile.Result{}, fmt.Errorf("failed to update AppSource status: %w", err)
	}

	if reconcileErr == nil {
		return reconcile.Result{}, nil
	}

	var retryErr retryAfterError
	if errors.As(reconcileErr, &retryErr) {
		requeueAfter := retryErr.RetryAfter()
		if requeueAfter <= 0 {
			requeueAfter = defaultThrottleBackoff
		}
		logger.InfoContext(ctx, "Requeuing AppSource after provider throttling", "requeueAfter", requeueAfter.String())
		return reconcile.Result{RequeueAfter: requeueAfter}, nil
	}

	return reconcile.Result{}, reconcileErr
}

// updateStatusIfNeeded persists AppSource status when it differs from the original status.
func updateStatusIfNeeded(
	ctx context.Context,
	c client.Client,
	appSource *appsv1alpha1.AppSource,
	originalStatus *appsv1alpha1.AppSourceStatus,
) error {
	logger := logging.FromContext(ctx)

	if originalStatus != nil && equality.Semantic.DeepEqual(*originalStatus, appSource.Status) {
		logger.InfoContext(ctx, "AppSource status already up to date")
		return nil
	}

	if err := c.Status().Update(ctx, appSource); err != nil {
		return err
	}
	conditionStatus := func(conditionType string) string {
		condition := meta.FindStatusCondition(appSource.Status.Conditions, conditionType)
		if condition == nil {
			return ""
		}
		return string(condition.Status)
	}

	logger.InfoContext(
		ctx,
		"Updated AppSource status",
		"ready", conditionStatus(appsv1alpha1.AppSourceConditionReady),
		"secretValid", conditionStatus(appsv1alpha1.AppSourceConditionSecretValid),
		"backendAccessible", conditionStatus(appsv1alpha1.AppSourceConditionBackendAccessible),
	)

	return nil
}
