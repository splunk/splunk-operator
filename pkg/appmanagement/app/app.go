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
	"errors"
	"fmt"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"
	"github.com/splunk/splunk-operator/pkg/logging"
	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/enterprise"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	"github.com/splunk/splunk-operator/pkg/splunk/validation"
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

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := slog.Default().With("controller", "App", "name", req.Name, "namespace", req.Namespace, "reconcileID", controller.ReconcileIDFromContext(ctx))
	ctx = logging.WithLogger(ctx, logger)

	appInstance, err := k8sops.GetAppIfPresent(ctx, r.Client, req.NamespacedName)
	if err != nil {
		// Error reading the object - requeue the request
		logger.ErrorContext(ctx, "Failed to get App", "error", err)
		return ctrl.Result{}, fmt.Errorf("get App %s: %w", req.NamespacedName, err)
	}
	if appInstance == nil {
		// If the custom resource is not found then it usually means that it was deleted or not created
		logger.InfoContext(ctx, "App resource not found. Ignoring since object must be deleted")
		return ctrl.Result{}, nil
	}

	if appInstance.GetAnnotations()[appsv1alpha1.AppPausedAnnotation] == "true" {
		logger.InfoContext(ctx, "App reconciliation is paused")
		return ctrl.Result{RequeueAfter: r.pauseRequeueDelay()}, nil
	}

	if appInstance.GetDeletionTimestamp() != nil {
		deletionLogger := logger.With(
			"appId", appInstance.Spec.AppID,
			"targetKind", appInstance.Spec.TargetRef.Kind,
			"targetName", appInstance.Spec.TargetRef.Name,
		)
		deletionLogger.InfoContext(ctx,
			"App deletion flow started",
			"deletionTimestamp", appInstance.GetDeletionTimestamp().Time,
			"finalizerPresent", controllerutil.ContainsFinalizer(appInstance, appsv1alpha1.AppFinalizer),
		)

		if controllerutil.ContainsFinalizer(appInstance, appsv1alpha1.AppFinalizer) {
			done, result, err := r.finalizeApp(ctx, appInstance, deletionLogger)
			if err != nil {
				deletionLogger.ErrorContext(ctx, "App deletion flow failed during finalization", "error", err)
				return result, fmt.Errorf("could not finalize app: %w", err)
			}
			if !done {
				deletionLogger.InfoContext(ctx,
					"App deletion flow is waiting for cleanup to complete",
					"requeueAfter", result.RequeueAfter,
				)
				return result, nil
			}
		} else {
			deletionLogger.InfoContext(ctx,
				"App cleanup finalizer is not present; no uninstall work is required",
			)
		}

		deletionLogger.InfoContext(ctx, "App cleanup is complete; removing finalizer")
		if err := r.removeAppFinalizer(ctx, appInstance, deletionLogger); err != nil {
			deletionLogger.ErrorContext(ctx, "App deletion flow failed while removing finalizer", "error", err)
			return ctrl.Result{}, fmt.Errorf("could not remove app finalizer: %w", err)
		}
		deletionLogger.InfoContext(ctx, "App deletion flow completed")

		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(appInstance, appsv1alpha1.AppFinalizer) {
		controllerutil.AddFinalizer(appInstance, appsv1alpha1.AppFinalizer)
		ensureUninstallRetryStateAnnotations(appInstance, uninstallInitialRetryCount, nil)
		if err := r.Update(ctx, appInstance); err != nil {
			return ctrl.Result{}, fmt.Errorf("could not add app finalizer %w", err)
		}

		return ctrl.Result{Requeue: true}, nil
	}

	logger.InfoContext(ctx, "Reconciling App", "appId", appInstance.Spec.AppID)

	duplicateOf := appInstance.GetAnnotations()[appsv1alpha1.AppDuplicateOfAnnotation]
	newlyMarked := false
	if duplicateOf == "" {
		conflictName, err := r.findConflictingApp(ctx, appInstance)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("check app uniqueness: %w", err)
		}
		if conflictName != "" {
			if err := r.markDuplicateApp(ctx, appInstance, conflictName); err != nil {
				return ctrl.Result{}, fmt.Errorf("mark app as duplicate: %w", err)
			}
			duplicateOf = conflictName
			newlyMarked = true
		}
	}
	if duplicateOf != "" {
		message := fmt.Sprintf(
			"blocked as a duplicate of App %q (same targetRef and appID); this App will not be installed, even if %q is deleted, until the %s annotation is removed",
			duplicateOf,
			duplicateOf,
			appsv1alpha1.AppDuplicateOfAnnotation,
		)
		logger.WarnContext(ctx, "App is blocked as a duplicate", "duplicateOf", duplicateOf)
		if newlyMarked {
			r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonDuplicateApp, message)
		}
		r.setCondition(appInstance, appsv1alpha1.AppConditionReady, metav1.ConditionFalse, appsv1alpha1.ReasonDuplicateApp, message)
		// The block is sticky and only lifted by removing the annotation, so
		// there is nothing to poll for.
		return r.finishReconcile(ctx, logger, appInstance, nil, nil)
	}

	appSourceInstance, ok, err := r.resolveAppSource(ctx, appInstance, logger)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolve AppSource %q: %w", appInstance.Spec.SourceRef.Name, err)
	}
	if !ok {
		return r.finishReconcile(ctx, logger, appInstance, err, nil)
	}

	if errs := validation.ValidateAppPackageReference(appInstance, appSourceInstance); len(errs) > 0 {
		err := errs.ToAggregate()
		appInstance.Status.ResolvedArtifact = nil
		meta.RemoveStatusCondition(
			&appInstance.Status.Conditions,
			appsv1alpha1.AppConditionArtifactDrift,
		)
		meta.RemoveStatusCondition(
			&appInstance.Status.Conditions,
			appsv1alpha1.AppConditionPackageVerified,
		)
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonInvalidPackageReference, err.Error())
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonInvalidPackageReference,
			err.Error(),
		)
		return r.finishReconcile(ctx, logger, appInstance, nil, nil)
	}

	// resolve the target topology
	resolvedTarget, err := appframework.ResolveTarget(
		ctx,
		r.Client,
		appInstance.Namespace,
		appInstance.Spec.TargetRef.Kind,
		appInstance.Spec.TargetRef.Name,
	)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to resolve target topology", "error", err)
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonTargetNotFound, err.Error())
		r.failConditionAndReady(
			appInstance,
			appsv1alpha1.AppConditionTargetReady,
			appsv1alpha1.ReasonTargetNotFound,
			err.Error(),
		)
		return r.finishReconcile(ctx, logger, appInstance, nil, nil)
	}

	logger.InfoContext(ctx,
		"Resolved target topology",
		"kind",
		appInstance.Spec.TargetRef.Kind,
		"targetName",
		appInstance.Spec.TargetRef.Name,
	)
	r.setCondition(appInstance, appsv1alpha1.AppConditionTargetReady, metav1.ConditionTrue,
		appsv1alpha1.ReasonTargetResolved, "target topology CR found and valid")

	r.setCondition(
		appInstance,
		appsv1alpha1.AppConditionReady,
		metav1.ConditionFalse,
		appsv1alpha1.ReasonPackageVerificationInProgress,
		"resolving and verifying package against spec.appID and spec.version",
	)
	if err := r.persistStatus(ctx, appInstance); err != nil {
		// Preserve the existing best-effort behavior: package verification continues
		// and finishReconcile will make the terminal status update attempt.
		logger.ErrorContext(ctx, "Failed to persist App Status", "error", err)
	}

	matchedApp, provider, ok, requeueAfter := r.resolveArtifact(
		ctx,
		logger,
		appSourceInstance,
		appInstance,
	)
	if provider != nil {
		defer func() {
			if err := provider.Close(); err != nil {
				logger.ErrorContext(ctx, "Failed to close AppSource provider", "error", err)
			}
		}()
	}
	if !ok {
		if requeueAfter > 0 {
			return r.finishReconcile(ctx, logger, appInstance, nil, &ctrl.Result{RequeueAfter: requeueAfter})
		}
		return r.finishReconcile(ctx, logger, appInstance, nil, nil)
	}

	appCtx, err := r.ensureAppDeploymentContext(ctx, logger, appInstance, appSourceInstance, matchedApp)
	if err != nil {
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonInvalidDeployContext, err.Error())
		return r.finishReconcile(ctx, logger, appInstance, err, nil)
	}
	appEngine := r.appEngine()

	installationCheckOk, err := r.checkInstallationNeeded(
		ctx,
		logger,
		appInstance,
		matchedApp,
		resolvedTarget,
		appCtx,
		appEngine,
	)
	if err != nil {
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonInvalidDeployContext, err.Error())
		return r.finishReconcile(ctx, logger, appInstance, err, nil)
	}
	if !installationCheckOk {
		if meta.IsStatusConditionTrue(appInstance.Status.Conditions, appsv1alpha1.AppConditionArtifactDrift) {
			meta.RemoveStatusCondition(&appInstance.Status.Conditions, appsv1alpha1.AppConditionPackageVerified)
		}
		return r.finishReconcile(ctx, logger, appInstance, nil, nil)
	}

	r.setCondition(
		appInstance,
		appsv1alpha1.AppConditionReady,
		metav1.ConditionFalse,
		appsv1alpha1.ReasonPackageVerificationInProgress,
		"verifying package against spec.appID and spec.version",
	)
	if err := r.persistStatus(ctx, appInstance); err != nil {
		logger.ErrorContext(ctx, "Failed to persist App installation claim before AppEngine Run", "error", err)
		return ctrl.Result{}, fmt.Errorf("failed to persist App installation claim before AppEngine Run: %w", err)
	}

	// Status().Update refreshes appInstance in place and can replace status pointers.
	// Always reacquire the persisted context before passing it to the engine so its
	// phase and completion mutations are written back by finishReconcile.
	if appInstance.Status.AppDeploymentContext != nil {
		appCtx = appInstance.Status.AppDeploymentContext
	}

	topFolder, err := r.verifyPackage(
		ctx,
		provider,
		resolvedTarget,
		appInstance,
		matchedApp,
	)
	if err != nil {
		var retryErr retryAfterError
		if errors.As(err, &retryErr) {
			retryAfter := retryErr.RetryAfter()
			if retryAfter <= 0 {
				retryAfter = defaultThrottleBackoff
			}
			message := fmt.Sprintf("package download throttled; retrying in %s", retryAfter)
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionPackageVerified,
				metav1.ConditionFalse,
				appsv1alpha1.ReasonVerifyingPackage,
				message,
			)
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionReady,
				metav1.ConditionFalse,
				appsv1alpha1.ReasonVerifyingPackage,
				message,
			)
			return r.finishReconcile(ctx, logger, appInstance, nil, &ctrl.Result{RequeueAfter: retryAfter})
		}

		logger.ErrorContext(ctx, "Package verification failed", "error", err)

		r.warningEvent(
			ctx,
			appInstance,
			appsv1alpha1.ReasonPackageVerificationFailed,
			fmt.Sprintf("package verification failed: %v", err),
		)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionPackageVerified,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonPackageVerificationFailed,
			err.Error(),
		)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonPackageVerificationFailed,
			fmt.Sprintf("package verification failed: %v", err),
		)

		return r.finishReconcile(ctx, logger, appInstance, nil, nil)
	}

	deployInfo, err := r.validateAppDeploymentContext(ctx, logger, appInstance, appCtx)
	if err != nil {
		return r.finishReconcile(ctx, logger, appInstance, err, nil)
	}
	if deployInfo.AppPackageTopFolder == "" {
		deployInfo.AppPackageTopFolder = topFolder
	}

	r.setCondition(
		appInstance,
		appsv1alpha1.AppConditionPackageVerified,
		metav1.ConditionTrue,
		appsv1alpha1.ReasonPackageVerified,
		"package app id and version match spec",
	)

	r.setCondition(
		appInstance,
		appsv1alpha1.AppConditionReady,
		metav1.ConditionFalse,
		appsv1alpha1.ReasonAppInstallInProgress,
		fmt.Sprintf("app %s installation in progress", matchedApp.Name),
	)
	if err := r.persistStatus(ctx, appInstance); err != nil {
		// The finalizer must know the folder even if the operator restarts during Run.
		return ctrl.Result{}, fmt.Errorf("persist verified App package before AppEngine Run: %w", err)
	}

	// Status().Update may decode into a newly allocated object, so re-read and
	// validate the context from status before establishing the engine boundary.
	appCtx = appInstance.Status.AppDeploymentContext
	if _, err := r.validateAppDeploymentContext(ctx, logger, appInstance, appCtx); err != nil {
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonInvalidDeployContext, err.Error())
		return r.finishReconcile(ctx, logger, appInstance, err, nil)
	}

	r.normalEvent(
		ctx,
		appInstance,
		appsv1alpha1.ReasonAppInstallInProgress,
		fmt.Sprintf(
			"app %q version %q installation started on %s target %q",
			appInstance.Spec.AppID,
			appInstance.Spec.Version,
			appInstance.Spec.TargetRef.Kind,
			appInstance.Spec.TargetRef.Name,
		),
	)
	logger.InfoContext(ctx,
		"Starting AppEngine Run",
		"appUID", appInstance.UID,
		"generation", appInstance.Generation,
		"version", appInstance.Spec.Version,
		"artifactETag", matchedApp.ETag,
		"targetKind", appInstance.Spec.TargetRef.Kind,
		"targetName", appInstance.Spec.TargetRef.Name,
		"deleting", appInstance.GetDeletionTimestamp() != nil,
	)

	// Run is expected to join all of its workers before returning. The detached
	// copy keeps the scheduler from mutating the live AppDeploymentContext while it
	// is running; it does not fix data races between workers internal to the scheduler.
	workingCtx := appCtx.DeepCopy()
	engineResult := appEngine.Run(
		ctx,
		r.Client,
		resolvedTarget,
		workingCtx,
		&workingCtx.AppFrameworkConfig,
	)
	deployInfo, err = r.validateAppDeploymentContext(ctx, logger, appInstance, workingCtx)
	if err != nil {
		// Keep the prior live AppDeploymentContext when the engine returns malformed output.
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonInvalidDeployContext, err.Error())
		return r.finishReconcile(ctx, logger, appInstance, err, engineResult)
	}

	// Publish the detached copy only after Run and all of its workers have returned,
	// and after verifying that the engine preserved the one-App context invariant.
	appInstance.Status.AppDeploymentContext = workingCtx

	logger.InfoContext(ctx,
		"AppEngine Run completed",
		"deployStatus", deployInfo.DeployStatus,
		"phase",
		deployInfo.PhaseInfo.Phase,
		"phaseStatus",
		deployInfo.PhaseInfo.Status,
	)
	r.updateReadyConditionFromDeployStatus(appInstance, *deployInfo)
	r.publishInstallationResultEvent(ctx, appInstance, *deployInfo)

	return r.finishReconcile(ctx, logger, appInstance, nil, engineResult)
}

func (r *Reconciler) finishReconcile(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	err error,
	engineResult *reconcile.Result,
) (ctrl.Result, error) {
	if updateErr := r.Status().Update(ctx, appInstance); updateErr != nil {
		if apierrors.IsConflict(updateErr) {
			persisted, recoveryErr := r.persistStatusAfterDeletionConflict(ctx, appInstance)
			if recoveryErr != nil {
				logger.ErrorContext(ctx, "Failed to preserve App install status after deletion conflict", "error", recoveryErr)
				return ctrl.Result{}, fmt.Errorf("preserve App install status after deletion conflict: %w", recoveryErr)
			}
			if persisted {
				logger.InfoContext(ctx, "Preserved App install status after deletion raced with AppEngine Run")
				return ctrl.Result{Requeue: true}, nil
			}
		}
		logger.ErrorContext(ctx, "Failed to update App status", "error", updateErr)
		return ctrl.Result{}, fmt.Errorf("update App status: %w", updateErr)
	}

	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile App: %w", err)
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

// persistStatusAfterDeletionConflict retries a status write only when the
// resourceVersion conflict came from deletion racing with AppEngine.Run. The
// deletion timestamp prevents the object from disappearing while its finalizer
// remains, so copying the completed engine status onto the latest object lets
// finalizeApp find and uninstall the package on the next reconcile.
func (r *Reconciler) persistStatusAfterDeletionConflict(
	ctx context.Context,
	appInstance *appsv1alpha1.App,
) (bool, error) {
	persisted := false
	deletionObserved := false
	recoveryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &appsv1alpha1.App{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(appInstance), latest); err != nil {
			return err
		}
		if latest.DeletionTimestamp.IsZero() {
			return errors.New("App is not deleting after status update conflict")
		}
		deletionObserved = true

		latest.Status = appInstance.DeepCopy().Status
		if err := r.Status().Update(ctx, latest); err != nil {
			return err
		}
		persisted = true
		return nil
	})
	if !deletionObserved {
		return false, nil
	}
	if recoveryErr != nil {
		return false, recoveryErr
	}
	if !persisted {
		return false, errors.New("failed to preserve App status after deletion conflict")
	}
	return true, recoveryErr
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
	appHasClaim := hasActiveInstallationClaim(appInstance)

	for i := range appList.Items {
		other := &appList.Items[i]
		if other.Name == appInstance.Name {
			continue
		}
		if other.Spec.AppID != appInstance.Spec.AppID ||
			other.Spec.TargetRef != appInstance.Spec.TargetRef {
			continue
		}
		otherHasClaim := hasActiveInstallationClaim(other)
		if otherHasClaim && !appHasClaim {
			return other.Name, nil
		}
		if appHasClaim {
			// A claimed App keeps ownership while it installs or while its
			// finalizer is cleaning up. Creation time and name only arbitrate
			// among Apps that have not started claiming the installation.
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

func hasActiveInstallationClaim(appInstance *appsv1alpha1.App) bool {
	if appInstance == nil || appInstance.Status.AppDeploymentContext == nil {
		return false
	}
	if appInstance.Status.AppDeploymentContext.IsDeploymentInProgress || appInstance.Status.InstalledVersion != "" {
		return true
	}
	return appInstance.DeletionTimestamp != nil && !appInstance.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(appInstance, appsv1alpha1.AppFinalizer)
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
