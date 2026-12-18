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

package app

import (
	"context"

	"fmt"
	"log/slog"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"

	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/enterprise"
)

// Reconciler reconciles a single App: it resolves the referenced AppSource and
// target, verifies the package, hands installation to the App Framework
// engine, and uninstalls the app from target pods on deletion.
type Reconciler struct {
	client.Client
	Recorder        record.EventRecorder
	ProviderFactory providers.Factory
	nowFn           func() time.Time

	// DownloadRoot overrides splcommon.AppDownloadVolume as the root directory
	// for staging downloaded packages. Empty (default) falls
	// back to the real mounted volume. Tests set it to a writable temp dir.
	DownloadRoot string

	// Engine overrides the App Framework engine. Nil (default) falls back to
	// enterprise.NewAppFrameworkEngine(). Tests substitute a fake it prevents
	// the engine from actually running. This avoids the nil-pointer crash in
	// testing
	Engine appframework.AppEngine

	// PauseRequeueDelay is how long a paused App waits before re-checking the
	// pause annotation. Zero falls back to DefaultPauseRequeueDelay.
	PauseRequeueDelay time.Duration
}

const defaultThrottleBackoff = 30 * time.Second

type retryAfterError interface {
	RetryAfter() time.Duration
}

// DefaultPauseRequeueDelay is how long a paused App waits before re-checking
// the pause annotation when Reconciler.PauseRequeueDelay is unset.
const DefaultPauseRequeueDelay = 30 * time.Second

func (r *Reconciler) finishReconcile(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	err error,
	engineResult *reconcile.Result,
) (ctrl.Result, error) {
	if updateErr := r.Status().Update(ctx, appInstance); updateErr != nil {
		logger.ErrorContext(ctx, "Failed to update App status", "error", updateErr)
		return ctrl.Result{}, updateErr
	}

	if err != nil {
		return ctrl.Result{}, err
	}

	// defer to the engine's requested requeue interval
	if engineResult != nil {
		return *engineResult, nil
	}

	// Design decision, not a gap: pre-engine outcomes (AppSource/target not
	// found or not ready, artifact not resolved) land here with err == nil
	// and no engineResult, and intentionally do not self-requeue. These are
	// expected to clear via the AppSource/Standalone watches or a spec edit
	// (predicate.GenerationChangedPredicate), not via blind polling. A
	// genuinely transient backend error with no corresponding Kubernetes
	// signal can still leave an App NotReady until something else triggers
	// a reconcile; accepted as a trade-off against polling every App on a
	// fixed interval regardless of whether anything changed.
	return ctrl.Result{}, nil
}

// findConflictingApp reports the name of another App in the same namespace
// that already claims the same targetRef/appID tuple as appInstance,
// if any. This is a reconcile-time defense-in-depth check: the validating
// webhook's uniqueness check is the primary enforcement and normally
// prevents such a conflict from ever being created, but the webhook is
// disabled by default (ValidationWebhook feature gate), so nothing stops a
// conflicting App from existing today.
//
// Between two conflicting Apps, the earlier-created one takes precedence
// (ties break on the lexicographically smaller name, for a deterministic,
// order-independent result); only the losing (later) App is reported here,
// so an already-reconciling App is never disrupted by a later-created
// duplicate. The caller marks the losing App with AppDuplicateOfAnnotation,
// which keeps it blocked until a user removes the annotation.
func (r *Reconciler) findConflictingApp(ctx context.Context, appInstance *appsv1alpha1.App) (string, error) {
	var appList appsv1alpha1.AppList
	if err := r.List(ctx, &appList, client.InNamespace(appInstance.Namespace)); err != nil {
		return "", fmt.Errorf("list apps: %w", err)
	}

	for i := range appList.Items {
		other := &appList.Items[i]
		if other.Name == appInstance.Name {
			continue
		}
		if other.Spec.AppID != appInstance.Spec.AppID ||
			other.Spec.TargetRef != appInstance.Spec.TargetRef {
			continue
		}

		takesPrecedence := other.Name < appInstance.Name
		if !other.CreationTimestamp.Equal(&appInstance.CreationTimestamp) {
			takesPrecedence = other.CreationTimestamp.Before(&appInstance.CreationTimestamp)
		}
		if takesPrecedence {
			return other.Name, nil
		}
	}

	return "", nil
}

// markDuplicateApp records the conflict on appInstance via
// AppDuplicateOfAnnotation, so the App stays blocked after duplicateOf is
// deleted instead of silently installing on whichever unrelated event next
// reconciles it.
func (r *Reconciler) markDuplicateApp(ctx context.Context, appInstance *appsv1alpha1.App, duplicateOf string) error {
	annotations := appInstance.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[appsv1alpha1.AppDuplicateOfAnnotation] = duplicateOf
	appInstance.SetAnnotations(annotations)
	return r.Update(ctx, appInstance)
}

// normalEvent emits a normal event for the App when an event recorder is
// configured on the reconciler.
func (r *Reconciler) normalEvent(
	ctx context.Context,
	app *appsv1alpha1.App,
	reason, message string,
) {
	if r.Recorder == nil {
		return
	}

	eventCtx := context.WithValue(ctx, splcommon.EventRecorderKey, r.Recorder)
	enterprise.GetEventPublisher(eventCtx, app).Normal(eventCtx, reason, message)
}

// warningEvent emits a warning event for the App when an event recorder is
// configured on the reconciler.
func (r *Reconciler) warningEvent(
	ctx context.Context,
	app *appsv1alpha1.App,
	reason, message string,
) {
	if r.Recorder == nil {
		return
	}

	eventCtx := context.WithValue(ctx, splcommon.EventRecorderKey, r.Recorder)
	enterprise.GetEventPublisher(eventCtx, app).Warning(eventCtx, reason, message)
}

func (r *Reconciler) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn().UTC()
	}

	return time.Now().UTC()
}

// setCondition sets a single condition on the App's status with the standard fields
func (r *Reconciler) setCondition(
	app *appsv1alpha1.App,
	condType string,
	status metav1.ConditionStatus,
	reason, message string,
) {
	meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: app.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// failConditionAndReady sets different conditions to False (SourceReady, TargetReady, ...)
// and cascades the same reason/message into the top-level Ready condition
func (r *Reconciler) failConditionAndReady(
	app *appsv1alpha1.App,
	condType, reason, message string,
) {
	r.setCondition(app, condType, metav1.ConditionFalse, reason, message)
	r.setCondition(app, appsv1alpha1.AppConditionReady, metav1.ConditionFalse, reason, message)
}

// persistStatus flushes an intermediate status update mid-reconcile so
// progress (ex Ready condition reason changes) is visible to watchers
// before the reconcile completes. It exposes write failures to its callers;
// they intentionally log and continue so the terminal write-in finishReconcile
// still attempts to persist the latest state without changing retry behavior.
func (r *Reconciler) persistStatus(
	ctx context.Context,
	appInstance *appsv1alpha1.App,
) error {
	return r.Status().Update(ctx, appInstance)
}

func (r *Reconciler) providerFactory() providers.Factory {
	if r.ProviderFactory != nil {
		return r.ProviderFactory
	}

	return providers.DefaultFactory{}
}

// appEngine returns the App Framework engine to use for the App reconciliation.
// If the Engine field is set, it returns that. Otherwise, it returns the default
// App Framework engine.
func (r *Reconciler) appEngine() appframework.AppEngine {
	if r.Engine != nil {
		return r.Engine
	}

	return enterprise.NewAppFrameworkEngine()
}

func (r *Reconciler) pauseRequeueDelay() time.Duration {
	if r.PauseRequeueDelay > 0 {
		return r.PauseRequeueDelay
	}

	return DefaultPauseRequeueDelay
}
