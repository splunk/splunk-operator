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
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	"github.com/splunk/splunk-operator/pkg/splunk/enterprise"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
)

const (
	uninstallInitialRetryCount = 3
	uninstallRetryBackoffBase  = 15 * time.Second
)

// finalizeApp drives App CR deletion for the Standalone milestone.
// It marks the App as terminating, decides whether uninstall work is needed,
// uninstalls the app from each current Standalone pod when possible, and
// returns either a retry/forced-cleanup result or a terminal result that lets
// the caller remove the finalizer.
func (r *Reconciler) finalizeApp(
	ctx context.Context,
	appInstance *appsv1alpha1.App,
	logger *slog.Logger,
) (done bool, result ctrl.Result, err error) {
	logger.InfoContext(ctx,
		"Starting App cleanup finalizer",
		"installedVersion", appInstance.Status.InstalledVersion,
		"retriesRemaining", appInstance.GetAnnotations()[appsv1alpha1.AppUninstallRetryCountAnnotation],
	)

	r.setCondition(
		appInstance,
		appsv1alpha1.AppConditionTerminating,
		metav1.ConditionTrue,
		appsv1alpha1.ReasonUninstallPending,
		fmt.Sprintf("app %q termination is in progress", appInstance.Spec.AppID),
	)

	if appInstance.Spec.TargetRef.Kind != "Standalone" {
		message := fmt.Sprintf(
			"uninstall is only supported for Standalone targets; target kind %q is skipped",
			appInstance.Spec.TargetRef.Kind,
		)
		logger.WarnContext(ctx,
			"Skipping app uninstall for unsupported target kind",
			"targetKind",
			appInstance.Spec.TargetRef.Kind,
		)
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonUninstallSkipped, message)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionTerminating,
			metav1.ConditionTrue,
			appsv1alpha1.ReasonUninstallSkipped,
			message,
		)
		if err := r.updateTerminalDeletionStatus(ctx, appInstance, logger); err != nil {
			logger.ErrorContext(ctx, "Failed to update App status for skipped deletion", "error", err)
			return false, ctrl.Result{}, err
		}
		return true, ctrl.Result{}, nil
	}

	_, resolveErr := appframework.ResolveTarget(
		ctx,
		r.Client,
		appInstance.Namespace,
		appInstance.Spec.TargetRef.Kind,
		appInstance.Spec.TargetRef.Name,
	)
	if resolveErr != nil {
		if apierrors.IsNotFound(resolveErr) {
			logger.InfoContext(ctx,
				"Skipping app uninstall because target Standalone no longer exists",
				"targetName",
				appInstance.Spec.TargetRef.Name,
			)
			completeMessage := fmt.Sprintf(
				"target Standalone %q no longer exists; uninstall work is complete",
				appInstance.Spec.TargetRef.Name,
			)
			r.normalEvent(ctx, appInstance, appsv1alpha1.ReasonUninstallComplete, completeMessage)
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionTerminating,
				metav1.ConditionTrue,
				appsv1alpha1.ReasonUninstallComplete,
				completeMessage,
			)
			if err := r.updateTerminalDeletionStatus(ctx, appInstance, logger); err != nil {
				logger.ErrorContext(ctx, "Failed to update App status for completed deletion", "error", err)
				return false, ctrl.Result{}, err
			}
			return true, ctrl.Result{}, nil
		}
		logger.ErrorContext(ctx, "Failed to resolve target during App deletion", "error", resolveErr)

		return r.retryOrForceDeletion(
			ctx,
			appInstance,
			logger,
			appsv1alpha1.ReasonUninstallTargetResolveFailed,
			fmt.Sprintf(
				"app %q termination is waiting for target resolution to succeed",
				appInstance.Spec.AppID,
			),
			fmt.Sprintf(
				"target resolution did not recover before uninstall retries were exhausted; removing finalizer without confirmed uninstall for app %q",
				appInstance.Spec.AppID,
			),
		)
	}
	logger.InfoContext(ctx, "Resolved target for App uninstall")

	appTopFolder, found := r.getInstalledAppTopFolder(appInstance)
	if !found {
		logger.InfoContext(ctx,
			"Skipping app uninstall because no installed-app record was found in deployment context",
		)
		completeMessage := fmt.Sprintf(
			"no installed app record was found for app %q; uninstall work is complete",
			appInstance.Spec.AppID,
		)
		r.normalEvent(ctx, appInstance, appsv1alpha1.ReasonUninstallComplete, completeMessage)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionTerminating,
			metav1.ConditionTrue,
			appsv1alpha1.ReasonUninstallComplete,
			completeMessage,
		)
		if err := r.updateTerminalDeletionStatus(ctx, appInstance, logger); err != nil {
			logger.ErrorContext(ctx, "Failed to update App status for completed deletion", "error", err)
			return false, ctrl.Result{}, err
		}
		return true, ctrl.Result{}, nil
	}
	logger.InfoContext(ctx, "Found installed app record for uninstall", "appFolder", appTopFolder)

	if retryAfter := r.getPendingUninstallRetryDelay(ctx, appInstance, logger); retryAfter > 0 {
		nextRetryAt, _ := getUninstallNextRetryAt(appInstance)
		logger.InfoContext(ctx,
			"Waiting for uninstall retry window before re-attempting cleanup",
			"retryAfter",
			retryAfter,
			"nextRetryAt",
			nextRetryAt.Format(time.RFC3339Nano),
		)
		return false, ctrl.Result{RequeueAfter: retryAfter}, nil
	}

	podNames, missingPodNames, err := resolveStandalonePodNames(ctx, r.Client, appInstance)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to resolve Standalone pods during app deletion", "error", err)
		return r.retryOrForceDeletion(
			ctx,
			appInstance,
			logger,
			appsv1alpha1.ReasonUninstallPodDiscoveryFailed,
			fmt.Sprintf(
				"app %q termination is waiting for Standalone pod discovery",
				appInstance.Spec.AppID,
			),
			fmt.Sprintf(
				"Standalone pod discovery did not recover before uninstall retries were exhausted; removing finalizer without confirmed uninstall for app %q",
				appInstance.Spec.AppID,
			),
		)
	}
	logger.InfoContext(ctx,
		"Resolved Standalone pods for App uninstall",
		"podCount", len(podNames),
		"pods", podNames,
		"missingPodCount", len(missingPodNames),
		"missingPods", missingPodNames,
	)

	if len(podNames) == 0 && len(missingPodNames) == 0 {
		return r.retryOrForceDeletion(
			ctx,
			appInstance,
			logger,
			appsv1alpha1.ReasonUninstallWaitingForPods,
			fmt.Sprintf(
				"app %q termination is waiting for Standalone pods to become available for uninstall",
				appInstance.Spec.AppID,
			),
			fmt.Sprintf(
				"Standalone pods did not become available before uninstall retries were exhausted; removing finalizer without confirmed uninstall for app %q",
				appInstance.Spec.AppID,
			),
		)
	}

	failedPods := make([]string, 0)
	for _, podName := range podNames {
		podLogger := logger.With("podName", podName, "appFolder", appTopFolder)
		podLogger.DebugContext(ctx, "Checking whether app is installed before uninstall")
		podExecClient := splutil.GetPodExecClient(r.Client, appInstance, podName)
		installed, checkErr := isAppInstalledOnPod(ctx, podExecClient, appTopFolder)
		if checkErr != nil {
			podLogger.ErrorContext(ctx, "Failed to check whether app is installed during deletion", "error", checkErr)
			failedPods = append(failedPods, podName)
			r.warningEvent(
				ctx,
				appInstance,
				appsv1alpha1.ReasonUninstallRetry,
				fmt.Sprintf(
					"app %q uninstall status check failed on pod %q: %v",
					appInstance.Spec.AppID,
					podName,
					checkErr,
				),
			)
			continue
		}

		if !installed {
			podLogger.DebugContext(ctx, "App is not installed; no uninstall is needed on this pod")
			continue
		}

		podLogger.InfoContext(ctx, "Uninstalling app from pod")
		uninstallErr := uninstallAppFromPod(ctx, podExecClient, appTopFolder)
		if uninstallErr != nil {
			podLogger.ErrorContext(ctx, "Failed to uninstall app from pod", "error", uninstallErr)
			failedPods = append(failedPods, podName)
			r.warningEvent(
				ctx,
				appInstance,
				appsv1alpha1.ReasonUninstallRetry,
				fmt.Sprintf(
					"app %q uninstall failed on pod %q: %v",
					appInstance.Spec.AppID,
					podName,
					uninstallErr,
				),
			)
			continue
		}
		podLogger.InfoContext(ctx, "Uninstalled app from pod")
	}

	if len(missingPodNames) > 0 {
		missingPodList := strings.Join(missingPodNames, ", ")
		if len(failedPods) > 0 {
			failedPodList := strings.Join(failedPods, ", ")
			return r.retryOrForceDeletion(
				ctx,
				appInstance,
				logger,
				appsv1alpha1.ReasonUninstallWaitingForPods,
				fmt.Sprintf(
					"app %q uninstall is waiting for expected Standalone pod(s) %s and did not complete on pod(s) %s; retrying",
					appInstance.Spec.AppID,
					missingPodList,
					failedPodList,
				),
				fmt.Sprintf(
					"expected Standalone pod(s) %s did not become available and uninstall did not complete on pod(s) %s before uninstall retries were exhausted; removing finalizer without confirmed uninstall for app %q",
					missingPodList,
					failedPodList,
					appInstance.Spec.AppID,
				),
			)
		}

		return r.retryOrForceDeletion(
			ctx,
			appInstance,
			logger,
			appsv1alpha1.ReasonUninstallWaitingForPods,
			fmt.Sprintf(
				"app %q termination is waiting for expected Standalone pod(s) %s to become available for uninstall",
				appInstance.Spec.AppID,
				missingPodList,
			),
			fmt.Sprintf(
				"expected Standalone pod(s) %s did not become available before uninstall retries were exhausted; removing finalizer without confirmed uninstall for app %q",
				missingPodList,
				appInstance.Spec.AppID,
			),
		)
	}

	if len(failedPods) == 0 {
		logger.InfoContext(ctx, "App uninstall completed on all available Standalone pods")
		latestApp, refreshErr := k8sops.GetLatestAppForDeletion(ctx, r.Client, appInstance)
		if refreshErr != nil {
			return false, ctrl.Result{}, refreshErr
		}
		if latestApp == nil {
			return true, ctrl.Result{}, nil
		}

		latestApp.Status = appInstance.Status
		completeMessage := fmt.Sprintf(
			"app %q uninstalled from all current Standalone pods",
			appInstance.Spec.AppID,
		)
		r.normalEvent(ctx, latestApp, appsv1alpha1.ReasonUninstallComplete, completeMessage)
		r.setCondition(
			latestApp,
			appsv1alpha1.AppConditionTerminating,
			metav1.ConditionTrue,
			appsv1alpha1.ReasonUninstallComplete,
			completeMessage,
		)
		if err := r.updateTerminalDeletionStatus(ctx, latestApp, logger); err != nil {
			logger.ErrorContext(ctx, "Failed to update App status for completed deletion", "error", err)
			return false, ctrl.Result{}, err
		}
		return true, ctrl.Result{}, nil
	}

	return r.retryOrForceDeletion(
		ctx,
		appInstance,
		logger,
		appsv1alpha1.ReasonUninstallRetrying,
		fmt.Sprintf(
			"app %q uninstall did not complete on pod(s) %s; retrying",
			appInstance.Spec.AppID,
			strings.Join(failedPods, ", "),
		),
		fmt.Sprintf(
			"app %q uninstall did not complete on pod(s) %s before uninstall retries were exhausted; removing finalizer without confirmed uninstall everywhere",
			appInstance.Spec.AppID,
			strings.Join(failedPods, ", "),
		),
	)
}

// updateAppWithConflictRetry fetches the latest App, applies mutate to it, and
// writes it with updateFn. If updateFn hits a deletion-time conflict, it re-fetches
// the latest App and retries mutate+updateFn once more. mutate returns false to skip
// the write entirely (ex the desired state already holds). A NotFound error from
// either the fetch or the write is treated as success since the App is being removed.
func (r *Reconciler) updateAppWithConflictRetry(
	ctx context.Context,
	app *appsv1alpha1.App,
	logger *slog.Logger,
	resource string,
	mutate func(latest *appsv1alpha1.App) bool,
	updateFn func(ctx context.Context, obj *appsv1alpha1.App) error,
) error {
	attempt := func() (retryable bool, err error) {
		latest, err := k8sops.GetLatestAppForDeletion(ctx, r.Client, app)
		if err != nil || latest == nil {
			return false, err
		}
		if !mutate(latest) {
			return false, nil
		}

		switch err := updateFn(ctx, latest); {
		case err == nil:
			return false, nil
		case apierrors.IsNotFound(err):
			logger.InfoContext(ctx,
				fmt.Sprintf("Skipping %s because the App is already being removed", resource),
			)
			return false, nil
		case isDeletionConflictError(err):
			return true, nil
		default:
			return false, err
		}
	}

	retryable, err := attempt()
	if err != nil || !retryable {
		return err
	}
	logger.InfoContext(ctx, fmt.Sprintf("Retrying %s after deletion race", resource))
	retryable, err = attempt()
	if retryable && err == nil {
		return fmt.Errorf("%s still conflicted after retry", resource)
	}
	return err
}

// updateTerminalDeletionStatus persists the last deletion status update for an
// App and retries once on common delete-time conflict/precondition races.
func (r *Reconciler) updateTerminalDeletionStatus(
	ctx context.Context,
	app *appsv1alpha1.App,
	logger *slog.Logger,
) error {
	if err := r.updateAppWithConflictRetry(
		ctx,
		app,
		logger,
		"App terminal status update",
		func(latest *appsv1alpha1.App) bool {
			latest.Status = app.Status
			return true
		},
		func(ctx context.Context, obj *appsv1alpha1.App) error {
			return r.Status().Update(ctx, obj)
		},
	); err != nil {
		return err
	}

	logger.InfoContext(ctx, "Updated terminal App deletion status")
	return nil
}

// removeAppFinalizer removes the App cleanup finalizer using a fresh copy of
// the object and retries once when deletion races produce conflict errors.
func (r *Reconciler) removeAppFinalizer(
	ctx context.Context,
	app *appsv1alpha1.App,
	logger *slog.Logger,
) error {
	logger.InfoContext(ctx, "Removing App cleanup finalizer", "finalizer", appsv1alpha1.AppFinalizer)

	if err := r.updateAppWithConflictRetry(
		ctx,
		app,
		logger,
		"App finalizer removal",
		func(latest *appsv1alpha1.App) bool {
			if !controllerutil.ContainsFinalizer(latest, appsv1alpha1.AppFinalizer) {
				logger.InfoContext(ctx, "App cleanup finalizer is already absent", "finalizer", appsv1alpha1.AppFinalizer)
				return false
			}
			controllerutil.RemoveFinalizer(latest, appsv1alpha1.AppFinalizer)
			return true
		},
		func(ctx context.Context, obj *appsv1alpha1.App) error {
			return r.Update(ctx, obj)
		},
	); err != nil {
		return err
	}

	logger.InfoContext(ctx, "Removed App cleanup finalizer", "finalizer", appsv1alpha1.AppFinalizer)
	return nil
}

// isDeletionConflictError identifies the update races that commonly happen
// while the API server is concurrently processing object deletion.
func isDeletionConflictError(err error) bool {
	return apierrors.IsConflict(err) || strings.Contains(err.Error(), "Precondition failed")
}

// getInstalledAppTopFolder reads the installed app record from status and
// returns the top-level app package folder used by the Splunk CLI commands.
func (r *Reconciler) getInstalledAppTopFolder(app *appsv1alpha1.App) (string, bool) {
	appCtx := app.Status.AppDeploymentContext
	if appCtx == nil {
		return "", false
	}

	srcDeployInfo, ok := appCtx.AppsSrcDeployStatus[app.Name]
	if !ok || len(srcDeployInfo.AppDeploymentInfoList) == 0 {
		return "", false
	}

	topFolder := srcDeployInfo.AppDeploymentInfoList[0].AppPackageTopFolder
	if topFolder == "" {
		return "", false
	}

	return topFolder, true
}

// resolveStandalonePodNames returns the current ready Standalone pods available
// for uninstall plus any expected replica pod names that are still missing or
// not yet ready for pod exec.
func resolveStandalonePodNames(
	ctx context.Context,
	c client.Client,
	app *appsv1alpha1.App,
) ([]string, []string, error) {
	stsName := enterprise.GetSplunkStatefulsetName(
		enterprise.SplunkStandalone,
		app.Spec.TargetRef.Name,
	)

	sts, err := k8sops.GetStatefulSetByName(ctx, c, types.NamespacedName{
		Namespace: app.Namespace,
		Name:      stsName,
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}

	selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
	if err != nil {
		return nil, nil, err
	}

	var podList corev1.PodList
	if err := c.List(
		ctx,
		&podList,
		client.InNamespace(app.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return nil, nil, err
	}

	expectedReplicas := 1
	if sts.Spec.Replicas != nil {
		expectedReplicas = int(*sts.Spec.Replicas)
	}

	podOrdinals := make([]struct {
		name    string
		ordinal int
	}, 0, len(podList.Items))
	activeOrdinals := make(map[int]struct{}, expectedReplicas)
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}

		labelOrdinal, ok := pod.Labels[appsv1.PodIndexLabel]
		if !ok {
			lastDash := strings.LastIndex(pod.Name, "-")
			if lastDash == -1 || lastDash == len(pod.Name)-1 {
				return nil, nil, fmt.Errorf(
					"pod %s missing %s label and ordinal suffix",
					pod.Name,
					appsv1.PodIndexLabel,
				)
			}
			labelOrdinal = pod.Name[lastDash+1:]
		}

		ordinal, err := strconv.Atoi(labelOrdinal)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"pod %s has invalid %s label %q: %w",
				pod.Name,
				appsv1.PodIndexLabel,
				labelOrdinal,
				err,
			)
		}

		if !isPodReady(pod) {
			continue
		}

		podOrdinals = append(podOrdinals, struct {
			name    string
			ordinal int
		}{
			name:    pod.Name,
			ordinal: ordinal,
		})

		if ordinal >= 0 && ordinal < expectedReplicas {
			activeOrdinals[ordinal] = struct{}{}
		}
	}

	sort.Slice(podOrdinals, func(i, j int) bool {
		if podOrdinals[i].ordinal == podOrdinals[j].ordinal {
			return podOrdinals[i].name < podOrdinals[j].name
		}
		return podOrdinals[i].ordinal < podOrdinals[j].ordinal
	})

	podNames := make([]string, 0, len(podOrdinals))
	for _, podOrdinal := range podOrdinals {
		podNames = append(podNames, podOrdinal.name)
	}

	missingPodNames := make([]string, 0)
	for ordinal := 0; ordinal < expectedReplicas; ordinal++ {
		if _, found := activeOrdinals[ordinal]; found {
			continue
		}
		missingPodNames = append(missingPodNames, fmt.Sprintf("%s-%d", stsName, ordinal))
	}

	return podNames, missingPodNames, nil
}

// isPodReady reports whether the pod is currently ready for pod exec work.
func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

// isAppInstalledOnPod checks whether the app is currently installed on a pod.
// A "Could not find object" response is treated as already absent.
func isAppInstalledOnPod(
	ctx context.Context,
	podExecClient splutil.PodExecClientImpl,
	appTopFolder string,
) (bool, error) {
	safeAppTopFolder := shellQuote(appTopFolder)
	command := fmt.Sprintf(
		"/opt/splunk/bin/splunk list app %s -auth \"admin:$(cat /mnt/splunk-secrets/password)\"",
		safeAppTopFolder,
	)
	streamOptions := splutil.NewStreamOptionsObject(command)

	stdOut, stdErr, err := podExecClient.RunPodExecCommand(ctx, streamOptions, []string{"/bin/sh"})
	if strings.Contains(stdErr, "Could not find object") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(
			"could not get installed app status stdout: %s, stderr: %s, error: %v",
			stdOut,
			stdErr,
			err,
		)
	}

	return true, nil
}

// uninstallAppFromPod runs the Splunk CLI uninstall command in the target pod.
func uninstallAppFromPod(
	ctx context.Context,
	podExecClient splutil.PodExecClientImpl,
	appTopFolder string,
) error {
	safeAppTopFolder := shellQuote(appTopFolder)
	command := fmt.Sprintf(
		"/opt/splunk/bin/splunk remove app %s -auth \"admin:$(cat /mnt/splunk-secrets/password)\"",
		safeAppTopFolder,
	)
	streamOptions := splutil.NewStreamOptionsObject(command)

	stdOut, stdErr, err := podExecClient.RunPodExecCommand(ctx, streamOptions, []string{"/bin/sh"})
	if err != nil {
		return fmt.Errorf(
			"app uninstall failed stdout: %s, stderr: %s, error: %v",
			stdOut,
			stdErr,
			err,
		)
	}

	return nil
}

// shellQuote wraps an arbitrary value for safe single-quoted she'll use.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// getPendingUninstallRetryDelay returns the remaining wait time before another
// uninstall attempt is allowed. A zero duration means the retry window has
// expired or was never scheduled.
func (r *Reconciler) getPendingUninstallRetryDelay(
	ctx context.Context,
	app *appsv1alpha1.App,
	logger *slog.Logger,
) time.Duration {
	retriesLeft, err := getUninstallRetryCount(app)
	if err != nil {
		logger.DebugContext(ctx,
			"Ignoring malformed uninstall retry count while checking retry window",
			"annotation",
			appsv1alpha1.AppUninstallRetryCountAnnotation,
			"value",
			app.GetAnnotations()[appsv1alpha1.AppUninstallRetryCountAnnotation],
			"error",
			err.Error(),
		)
		return 0
	}

	nextRetryAt, err := getUninstallNextRetryAt(app)
	if err != nil {
		logger.DebugContext(ctx,
			"Ignoring malformed next uninstall retry timestamp while checking retry window",
			"annotation",
			appsv1alpha1.AppUninstallNextRetryAtAnnotation,
			"value",
			app.GetAnnotations()[appsv1alpha1.AppUninstallNextRetryAtAnnotation],
			"error",
			err.Error(),
		)
		return 0
	}

	if retriesLeft <= 0 || nextRetryAt == nil {
		return 0
	}

	now := r.now()
	if !now.Before(*nextRetryAt) {
		return 0
	}

	return nextRetryAt.Sub(now)
}

// retryOrForceDeletion advances the bounded uninstallation retry budget and then
// updates deletion status either for another retry or for terminal forced
// cleanup once retries are exhausted.
func (r *Reconciler) retryOrForceDeletion(
	ctx context.Context,
	app *appsv1alpha1.App,
	logger *slog.Logger,
	retryReason, retryMessage, forcedMessage string,
) (bool, ctrl.Result, error) {
	if retryAfter := r.getPendingUninstallRetryDelay(ctx, app, logger); retryAfter > 0 {
		nextRetryAt, _ := getUninstallNextRetryAt(app)
		logger.InfoContext(ctx,
			"Waiting for uninstall retry window before re-attempting cleanup",
			"retryAfter",
			retryAfter,
			"nextRetryAt",
			nextRetryAt.Format(time.RFC3339Nano),
		)
		return false, ctrl.Result{RequeueAfter: retryAfter}, nil
	}

	retriesLeft, err := getUninstallRetryCount(app)
	if err != nil {
		logger.InfoContext(ctx,
			"Resetting invalid uninstall retry count annotation",
			"annotation",
			appsv1alpha1.AppUninstallRetryCountAnnotation,
			"value",
			app.GetAnnotations()[appsv1alpha1.AppUninstallRetryCountAnnotation],
			"error",
			err.Error(),
		)
		retriesLeft = uninstallInitialRetryCount
	}

	now := r.now()

	if retriesLeft > 0 {
		retriesLeft--
	}

	attempt := uninstallInitialRetryCount - retriesLeft
	terminal := retriesLeft == 0
	reason := retryReason
	message := fmt.Sprintf(
		"%s (attempt %d/%d, retries left %d)",
		retryMessage,
		attempt,
		uninstallInitialRetryCount,
		retriesLeft,
	)
	if terminal {
		reason = appsv1alpha1.ReasonUninstallForced
		message = fmt.Sprintf(
			"%s (attempt %d/%d)",
			forcedMessage,
			attempt,
			uninstallInitialRetryCount,
		)
	}

	var retryAfter time.Duration
	var nextRetryWindow *time.Time
	if !terminal {
		retryAfter = uninstallRetryBackoffBase * time.Duration(attempt)
		next := now.Add(retryAfter)
		nextRetryWindow = &next
	}

	if terminal {
		logger.WarnContext(ctx,
			"App uninstall retries exhausted; continuing with forced deletion",
			"reason", reason,
			"attempt", attempt,
			"maxAttempts", uninstallInitialRetryCount,
		)
	} else {
		logger.InfoContext(ctx,
			"App uninstall is incomplete; scheduling retry",
			"reason", reason,
			"attempt", attempt,
			"maxAttempts", uninstallInitialRetryCount,
			"retriesRemaining", retriesLeft,
			"retryAfter", retryAfter,
			"nextRetryAt", nextRetryWindow.Format(time.RFC3339Nano),
		)
	}

	if err := r.persistUninstallRetryState(
		ctx,
		app,
		retriesLeft,
		nextRetryWindow,
		logger,
	); err != nil {
		return false, ctrl.Result{}, err
	}

	return r.updateDeletionCondition(ctx, app, logger, reason, message, terminal, retryAfter)
}

// getUninstallRetryCount reads the remaining uninstallation retry budget from the
// App annotation, defaulting to the initial retry count when unset.
func getUninstallRetryCount(app *appsv1alpha1.App) (int, error) {
	if app.Annotations == nil {
		return uninstallInitialRetryCount, nil
	}

	value, found := app.Annotations[appsv1alpha1.AppUninstallRetryCountAnnotation]
	if !found || value == "" {
		return uninstallInitialRetryCount, nil
	}

	retryCount, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid retry count %q: %w", value, err)
	}
	if retryCount < 0 {
		return 0, fmt.Errorf("retry count must be non-negative")
	}
	if retryCount > uninstallInitialRetryCount {
		return 0, fmt.Errorf("retry count must not exceed %d", uninstallInitialRetryCount)
	}

	return retryCount, nil
}

// getUninstallNextRetryAt reads the next permitted uninstallation retry time from
// the App annotation, returning nil when no retry window is scheduled.
func getUninstallNextRetryAt(app *appsv1alpha1.App) (*time.Time, error) {
	if app.Annotations == nil {
		return nil, nil
	}

	value, found := app.Annotations[appsv1alpha1.AppUninstallNextRetryAtAnnotation]
	if !found || value == "" {
		return nil, nil
	}

	nextRetryAt, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, fmt.Errorf("invalid retry timestamp %q: %w", value, err)
	}

	nextRetryAt = nextRetryAt.UTC()
	return &nextRetryAt, nil
}

// persistUninstallRetryState stores the remaining uninstallation retry budget and
// next permitted retry time on a fresh copy of the App so later reconciles
// continue the same retry sequence.
func (r *Reconciler) persistUninstallRetryState(
	ctx context.Context,
	app *appsv1alpha1.App,
	retryCount int,
	nextRetryAt *time.Time,
	logger *slog.Logger,
) error {
	if err := r.updateAppWithConflictRetry(
		ctx,
		app,
		logger,
		"App uninstall retry-count annotation update",
		func(latest *appsv1alpha1.App) bool {
			ensureUninstallRetryStateAnnotations(latest, retryCount, nextRetryAt)
			app.Annotations = latest.Annotations
			return true
		},
		func(ctx context.Context, obj *appsv1alpha1.App) error {
			return r.Update(ctx, obj)
		},
	); err != nil {
		return err
	}

	logger.InfoContext(ctx,
		"Updated App uninstall retry state",
		"retriesRemaining", retryCount,
		"nextRetryAt", nextRetryAt,
	)
	return nil
}

// ensureUninstallRetryStateAnnotations sets the deletion retry-count and
// retry-window annotations.
func ensureUninstallRetryStateAnnotations(
	app *appsv1alpha1.App,
	retryCount int,
	nextRetryAt *time.Time,
) {
	if app.Annotations == nil {
		app.Annotations = map[string]string{}
	}
	app.Annotations[appsv1alpha1.AppUninstallRetryCountAnnotation] = strconv.Itoa(retryCount)
	if nextRetryAt == nil {
		delete(app.Annotations, appsv1alpha1.AppUninstallNextRetryAtAnnotation)
		return
	}

	app.Annotations[appsv1alpha1.AppUninstallNextRetryAtAnnotation] = nextRetryAt.UTC().Format(time.RFC3339Nano)
}

// updateDeletionCondition writes the current terminating condition and decides
// whether reconcile should requeue or finish deletion as a terminal outcome.
func (r *Reconciler) updateDeletionCondition(
	ctx context.Context,
	app *appsv1alpha1.App,
	logger *slog.Logger,
	reason, message string,
	terminal bool,
	retryAfter time.Duration,
) (bool, ctrl.Result, error) {
	latest, err := k8sops.GetLatestAppForDeletion(ctx, r.Client, app)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if latest == nil {
		return true, ctrl.Result{}, nil
	}

	latest.Status = app.Status
	r.setCondition(
		latest,
		appsv1alpha1.AppConditionTerminating,
		metav1.ConditionTrue,
		reason,
		message,
	)

	if terminal {
		r.warningEvent(ctx, app, reason, message)
		if err := r.updateTerminalDeletionStatus(ctx, latest, logger); err != nil {
			logger.ErrorContext(ctx, "Failed to update App status for forced cleanup", "error", err)
			return false, ctrl.Result{}, err
		}
		logger.InfoContext(ctx, "Recorded terminal App deletion outcome", "reason", reason)
		return true, ctrl.Result{}, nil
	}

	if err := r.Status().Update(ctx, latest); err != nil {
		logger.ErrorContext(ctx, "Failed to update App status during deletion retry", "error", err)
		return false, ctrl.Result{}, err
	}
	logger.InfoContext(ctx,
		"Recorded App deletion retry status",
		"reason", reason,
		"requeueAfter", retryAfter,
	)

	return false, ctrl.Result{RequeueAfter: retryAfter}, nil
}
