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
	"net/url"
	"path"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/enterprise"
)

// ensureAppDeploymentContext returns the App's AppDeploymentContext, creating a persisting
// an initial one (derived from the resolved artifact) on first reconciliation, or refreshing
// package location. The context is intentionally persisted in App CR status (for now) rather
// than recomputed so install, retries are tracked across reconciles
func (r *Reconciler) ensureAppDeploymentContext(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	appSourceInstance *appsv1alpha1.AppSource,
	matchedApp *appsv1alpha1.ResolvedArtifact,
) (*enterpriseApi.AppDeploymentContext, error) {
	if appInstance.Status.AppDeploymentContext != nil {
		// Refresh renamed packages only when the revision still matches. A different
		// revision keeps its tracked filename until a version change is accepted.
		appCtx := appInstance.Status.AppDeploymentContext
		deployInfo, err := r.validateAppDeploymentContext(ctx, logger, appInstance, appCtx)
		if err != nil {
			return nil, err
		}
		if deployInfo.ObjectHash == matchedApp.ETag {
			deployInfo.AppName = matchedApp.Name
		}
		appCtx.AppFrameworkConfig.AppSources[0].Location = appPackageLocationForArtifact(appSourceInstance, matchedApp)
		return appCtx, nil
	}

	// create an ephemeral AppDeploymentContext to pass into the AppEngine pipeline
	// it is persisted in the App CR status to avoid complications around
	// status updates, making sure app actually is installed, and race conditions

	appCtx := &enterpriseApi.AppDeploymentContext{
		IsDeploymentInProgress:              true,
		AppsStatusMaxConcurrentAppDownloads: 1, // set to 1 as we expect 1 app to install per App CR

		AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{
			appInstance.Name: {
				AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{{
					AppName:      matchedApp.Name,
					ObjectHash:   matchedApp.ETag,
					Size:         matchedApp.Size,
					RepoState:    enterpriseApi.RepoStateActive,
					DeployStatus: enterpriseApi.DeployStatusPending,
					PhaseInfo: enterpriseApi.PhaseInfo{
						Phase:  enterpriseApi.PhaseDownload,
						Status: enterpriseApi.AppPkgDownloadPending,
					},
				}},
			},
		},
	}

	logger.InfoContext(ctx, "Created AppDeploymentContext for AppEngine")

	// build the AppFrameworkSpec from AppSource + App CR fields
	// VolList is intentionally being left out: App Controller already download
	// and verifies the package onto the operator pod before appEngine runs
	appSourceConf := enterpriseApi.AppSourceSpec{
		Name:     appInstance.Name,
		Location: appPackageLocationForArtifact(appSourceInstance, matchedApp),
		AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
			VolName: appSourceInstance.Name,
			// App has no scope field of its own (targetRef.kind is
			// Standalone-only today); a Standalone install is always local
			// scope in the legacy engine's terms.
			Scope: enterpriseApi.ScopeLocal,
		},
	}
	engineConf := &enterpriseApi.AppFrameworkSpec{
		SchedulerYieldInterval: 90, // default value from spec
		AppSources:             []enterpriseApi.AppSourceSpec{appSourceConf},
	}

	appCtx.AppFrameworkConfig = *engineConf
	logger.InfoContext(ctx,
		"Created AppFrameworkSpec for AppEngine",
		"appSrcLocation",
		appSourceConf.Location,
	)

	appInstance.Status.AppDeploymentContext = appCtx // set it for next reconciliation
	appInstance.Status.DeployedVersion = appInstance.Spec.Version

	return appCtx, nil
}

// validateAppDeploymentContext validates the controller-owned structure before
// either the controller or the legacy engine indexes into it.
func (r *Reconciler) validateAppDeploymentContext(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	appCtx *enterpriseApi.AppDeploymentContext,
) (*enterpriseApi.AppDeploymentInfo, error) {
	if appCtx == nil {
		return nil, r.invalidDeployContext(
			ctx,
			logger,
			appInstance,
			"AppDeploymentContext is missing",
		)
	}

	if len(appCtx.AppFrameworkConfig.AppSources) != 1 {
		return nil, r.invalidDeployContext(
			ctx,
			logger,
			appInstance,
			fmt.Sprintf(
				"AppDeploymentContext must contain exactly one app framework source for App %s; found %d",
				appInstance.Name,
				len(appCtx.AppFrameworkConfig.AppSources),
			),
		)
	}

	appSource := appCtx.AppFrameworkConfig.AppSources[0]
	if appSource.Name != appInstance.Name {
		return nil, r.invalidDeployContext(
			ctx,
			logger,
			appInstance,
			fmt.Sprintf(
				"AppDeploymentContext app framework source name %q does not match App %q",
				appSource.Name,
				appInstance.Name,
			),
		)
	}

	checks := []struct {
		ok  bool
		msg string
	}{
		{
			len(appCtx.AppsSrcDeployStatus) == 1,
			fmt.Sprintf(
				"AppDeploymentContext must contain exactly one app source deployment status for App %s; found %d",
				appInstance.Name,
				len(appCtx.AppsSrcDeployStatus),
			),
		},
		{
			appCtx.AppsStatusMaxConcurrentAppDownloads == 1,
			fmt.Sprintf(
				"AppDeploymentContext AppsStatusMaxConcurrentAppDownloads must equal 1 for App %s; found %d",
				appInstance.Name,
				appCtx.AppsStatusMaxConcurrentAppDownloads,
			),
		},
	}
	for _, check := range checks {
		if !check.ok {
			return nil, r.invalidDeployContext(ctx, logger, appInstance, check.msg)
		}
	}

	return r.getAppDeploymentInfo(ctx, logger, appInstance, appCtx)
}

// getAppDeploymentInfo returns the controller-owned deployment entry and marks
// the App invalid when the expected keyed singleton entry is missing or malformed.
func (r *Reconciler) getAppDeploymentInfo(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	appCtx *enterpriseApi.AppDeploymentContext,
) (*enterpriseApi.AppDeploymentInfo, error) {
	if appCtx == nil {
		return nil, r.invalidDeployContext(
			ctx,
			logger,
			appInstance,
			"AppDeploymentContext is missing",
		)
	}

	srcDeployInfo, ok := appCtx.AppsSrcDeployStatus[appInstance.Name]
	if !ok {
		return nil, r.invalidDeployContext(
			ctx,
			logger,
			appInstance,
			fmt.Sprintf(
				"AppDeploymentContext is missing deploy info for app source %s",
				appInstance.Name,
			),
		)
	}

	if len(srcDeployInfo.AppDeploymentInfoList) != 1 {
		return nil, r.invalidDeployContext(
			ctx,
			logger,
			appInstance,
			fmt.Sprintf(
				"AppDeploymentContext must contain exactly one deployment info item for app source %s; found %d",
				appInstance.Name,
				len(srcDeployInfo.AppDeploymentInfoList),
			),
		)
	}

	return &srcDeployInfo.AppDeploymentInfoList[0], nil
}

// invalidDeployContext marks the App as not ready with ReasonInvalidDeployContext
// and returns an error so reconciliation follows the existing error backoff path.
func (r *Reconciler) invalidDeployContext(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	message string,
) error {
	logger.ErrorContext(ctx, message)
	r.failConditionAndReady(
		appInstance,
		appsv1alpha1.AppConditionReady,
		appsv1alpha1.ReasonInvalidDeployContext,
		message,
	)

	return fmt.Errorf("%s", message)
}

// checkInstallationNeeded decides whether the AppEngine should run this reconcile.
// It returns ok=false when the loop should stop and persist status as-is (relevant
// conditions are mutated within the function): replicas are still scaling up, the
// app is already installed and up to date, or the artifact drifted without a version
// bump. It returns ok=true when the engine should run, resetting existingDeployInfo
// (within appCtx) back to the download phase first if spec.version changed. A non-nil
// error means the AppDeploymentContext is missing deploy info for this app source
func (r *Reconciler) checkInstallationNeeded(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	matchedApp *appsv1alpha1.ResolvedArtifact,
	resolvedTarget splcommon.MetaObject,
	appCtx *enterpriseApi.AppDeploymentContext,
	appEngine appframework.AppEngine,
) (bool, error) {
	existingDeployInfo, err := r.getAppDeploymentInfo(ctx, logger, appInstance, appCtx)
	if err != nil {
		return false, err
	}

	deployedVersion := appInstance.Status.DeployedVersion
	if deployedVersion == "" {
		// Older status has no version paired with ObjectHash. Preserve a known
		// completed version; otherwise pin the current request without changing
		// its hash or progress. A mismatch stays blocked until a later version bump.
		deployedVersion = appInstance.Spec.Version
		if existingDeployInfo.DeployStatus == enterpriseApi.DeployStatusComplete && appInstance.Status.InstalledVersion != "" {
			deployedVersion = appInstance.Status.InstalledVersion
		}
		appInstance.Status.DeployedVersion = deployedVersion
	}
	versionChanged := deployedVersion != appInstance.Spec.Version

	// version is the only trigger for a re-installation. A checksum change on its own
	// (artifact swapped under the same path without a version bump) is treated as
	// a drift. Show as a condition to investigate, never auto-install. This must be
	// checked before isReplicaScaling and regardless of DeployStatus: isReplicaScaling
	// can flip DeployStatus from Complete to Pending as a side effect (re-running
	// install on newly scaled-up replicas), which would otherwise mask a drifted
	// artifact and let the engine run against a stale ObjectHash
	if !versionChanged && existingDeployInfo.ObjectHash != matchedApp.ETag {
		desiredReplicas := appframework.GetDesiredReplicas(resolvedTarget)
		if desiredReplicas <= 0 {
			// Standalone defaults to one replica when its StatefulSet is created.
			desiredReplicas = 1
		}
		if int32(len(existingDeployInfo.AuxPhaseInfo)) > desiredReplicas {
			// Drift blocks the changed package, but scale-down still needs to prune
			// removed pods so a later scale-up cannot mistake a replacement pod for
			// one that already has the app installed.
			appEngine.PrunePhaseInfo(ctx, desiredReplicas, appInstance.Name, appCtx.AppsSrcDeployStatus)
		}
		logger.InfoContext(ctx,
			"Artifact checksum changed but spec.version was not bumped; not re-installing",
			"trackedChecksum", existingDeployInfo.ObjectHash,
			"discoveredChecksum", matchedApp.ETag,
			"version", appInstance.Spec.Version,
		)
		driftMessage := fmt.Sprintf(
			"artifact at '%s' changed (checksum %s -> %s) but spec.version is still %s; bump spec.version to re-install",
			matchedApp.ResolvedPath,
			existingDeployInfo.ObjectHash,
			matchedApp.ETag,
			appInstance.Spec.Version,
		)
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonChecksumChangedNoVersionBump, driftMessage)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionArtifactDrift,
			metav1.ConditionTrue,
			appsv1alpha1.ReasonChecksumChangedNoVersionBump,
			driftMessage,
		)
		// Ready is derived from InstalledVersion rather than existingDeployInfo.DeployStatus here:
		// the engine isn't running this reconcile (blocked by drift), so DeployStatus may be stale
		// or mid-transition (ex isReplicaScaling can flip it to Pending as a side effect), which
		// would otherwise make this look like an in-progress install
		if appInstance.Status.InstalledVersion == appInstance.Spec.Version && allDesiredReplicasInstalled(existingDeployInfo, resolvedTarget) {
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionReady,
				metav1.ConditionTrue,
				appsv1alpha1.ReasonAppInstalled,
				fmt.Sprintf(
					"app %s installed; artifact drift detected but ignored since spec.version was not bumped",
					matchedApp.Name,
				),
			)
			appInstance.Status.ObservedGeneration = appInstance.Generation
		} else {
			reason := appsv1alpha1.ReasonChecksumChangedNoVersionBump
			message := fmt.Sprintf(
				"app %s installation blocked by artifact drift; bump spec.version to re-install",
				matchedApp.Name,
			)
			if appInstance.Status.InstalledVersion == appInstance.Spec.Version {
				reason = appsv1alpha1.ReasonWaitingForReplicas
				message = fmt.Sprintf(
					"app %s is installed on fewer than all desired replicas; artifact drift remains blocked until spec.version is bumped",
					matchedApp.Name,
				)
			}
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionReady,
				metav1.ConditionFalse,
				reason,
				message,
			)
		}
		return false, nil
	}
	meta.RemoveStatusCondition(
		&appInstance.Status.Conditions,
		appsv1alpha1.AppConditionArtifactDrift,
	)

	// check if the replicas scaled up (only needed for standalone for now)
	// checks the desired vs installed replica count without running the engine
	if waitingForReplicas := r.isReplicaScaling(
		ctx,
		logger,
		appInstance,
		resolvedTarget,
		appEngine,
		appCtx,
		existingDeployInfo,
	); waitingForReplicas {
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonWaitingForReplicas,
			fmt.Sprintf(
				"waiting for replicas to become ready before installing app %s",
				matchedApp.Name,
			),
		)
		return false, nil
	}

	// no drift and no pending replica scale-up: skip re-running the engine if already
	// installed and up to date
	if existingDeployInfo.DeployStatus == enterpriseApi.DeployStatusComplete && !versionChanged {
		logger.InfoContext(ctx, "App already installed and up to date, skipping app engine run")
		r.updateReadyConditionFromDeployStatus(appInstance, *existingDeployInfo)
		return false, nil
	}

	// Pair the new version with its hash when resetting, so retries keep progress
	// and a later hash change for that same version is treated as artifact drift.
	if versionChanged {
		existingDeployInfo.AppName = matchedApp.Name
		existingDeployInfo.ObjectHash = matchedApp.ETag
		appInstance.Status.DeployedVersion = appInstance.Spec.Version
		existingDeployInfo.Size = matchedApp.Size
		existingDeployInfo.IsUpdate = true // tells the engine to run "install app -update 1" instead of a fresh install
		existingDeployInfo.RepoState = enterpriseApi.RepoStateActive
		existingDeployInfo.DeployStatus = enterpriseApi.DeployStatusPending
		existingDeployInfo.PhaseInfo = enterpriseApi.PhaseInfo{
			Phase:  enterpriseApi.PhaseDownload,
			Status: enterpriseApi.AppPkgDownloadPending,
		}
		existingDeployInfo.AuxPhaseInfo = nil // set this for standalone so it deploys to replicas
		appCtx.IsDeploymentInProgress = true  // re-completed installs cleared this; the scheduler needs it set to keep requeuing
	}

	if waiting, err := r.waitForStandaloneStatefulSet(ctx, logger, appInstance, resolvedTarget); err != nil {
		return false, err
	} else if waiting {
		return false, nil
	}

	return true, nil
}

// allDesiredReplicasInstalled verifies the tracked install phase for each
// desired replica and confirms that all of those replicas are ready.
func allDesiredReplicasInstalled(
	deployInfo *enterpriseApi.AppDeploymentInfo,
	resolvedTarget splcommon.MetaObject,
) bool {
	desiredReplicas := appframework.GetDesiredReplicas(resolvedTarget)
	if desiredReplicas <= 0 {
		// Standalone defaults to one replica when its StatefulSet is created.
		desiredReplicas = 1
	}
	if appframework.GetReadyReplicas(resolvedTarget) != desiredReplicas || int32(len(deployInfo.AuxPhaseInfo)) < desiredReplicas {
		return false
	}
	for _, phase := range deployInfo.AuxPhaseInfo[:desiredReplicas] {
		if phase.Phase != enterpriseApi.PhaseInstall || phase.Status != enterpriseApi.AppPkgInstallComplete {
			return false
		}
	}
	return true
}

// waitForStandaloneStatefulSet holds AppEngine until the target's StatefulSet
// exists. A newly created Standalone can still report zero replicas before its
// reconciler applies the default of one, which otherwise lets the scheduler run
// without a StatefulSet to inspect.
func (r *Reconciler) waitForStandaloneStatefulSet(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	resolvedTarget splcommon.MetaObject,
) (bool, error) {
	standalone, ok := resolvedTarget.(*enterpriseApi.Standalone)
	if !ok {
		return false, nil
	}

	statefulSetName := enterprise.GetSplunkStatefulsetName(enterprise.SplunkStandalone, standalone.Name)
	statefulSet := &appsv1.StatefulSet{}
	err := r.Get(ctx, types.NamespacedName{Namespace: appInstance.Namespace, Name: statefulSetName}, statefulSet)
	if apierrors.IsNotFound(err) {
		logger.InfoContext(ctx, "Waiting for target StatefulSet before starting AppEngine", "statefulSet", statefulSetName)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonWaitingForReplicas,
			fmt.Sprintf("waiting for target StatefulSet %s before installing app", statefulSetName),
		)
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get target StatefulSet %s before installing app: %w", statefulSetName, err)
	}
	return false, nil
}

// appPackageLocation returns the directory containing a package path. URL paths
// (e.g. Splunkbase) must be parsed before applying path.Dir so the scheme isn't corrupted.
func appPackageLocation(packagePath string) string {
	if packageURL, err := url.Parse(packagePath); err == nil && packageURL.IsAbs() && packageURL.Host != "" {
		packageURL.Path = path.Dir(packageURL.Path)
		packageURL.RawPath = ""
		return packageURL.String()
	}

	return path.Dir(packagePath)
}

// appPackageLocationForArtifact keeps the legacy App Framework engine input
// source-like. Splunkbase artifacts are already resolved to a package URL, but
// the engine only needs a stable source label because the controller downloads
// and verifies the package before handing it to the engine.
func appPackageLocationForArtifact(
	appSourceInstance *appsv1alpha1.AppSource,
	artifact *appsv1alpha1.ResolvedArtifact,
) string {
	if appSourceInstance != nil && appSourceInstance.Spec.Type == "splunkbase" {
		return "splunkbase"
	}
	if artifact == nil {
		return ""
	}
	return appPackageLocation(artifact.ResolvedPath)
}

// updateReadyConditionFromDeployStatus sets the App's Ready condition (and,
// on success, InstalledVersion/ObservedGeneration) based on the AppEngine's
// reported deploy status for the current app
func (r *Reconciler) updateReadyConditionFromDeployStatus(
	appInstance *appsv1alpha1.App,
	deployInfo enterpriseApi.AppDeploymentInfo,
) {
	switch {
	case deployInfo.DeployStatus == enterpriseApi.DeployStatusComplete:
		if appInstance.Status.AppDeploymentContext != nil {
			appInstance.Status.AppDeploymentContext.IsDeploymentInProgress = false
		}
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionTrue,
			appsv1alpha1.ReasonAppInstalled,
			fmt.Sprintf("app %s installed successfully", deployInfo.AppName),
		)
		appInstance.Status.InstalledVersion = appInstance.Spec.Version
		// only update ObservedGeneration once the reconciliation has been fully completed
		appInstance.Status.ObservedGeneration = appInstance.Generation

	case hasDeployFailed(deployInfo):
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonAppInstallFailed,
			fmt.Sprintf(
				"app %s installation failed (phase: %s); exhausted all retries",
				deployInfo.AppName,
				deployInfo.PhaseInfo.Phase,
			),
		)
	default:
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonAppInstallInProgress,
			fmt.Sprintf(
				"app %s installation in progress (phase: %s)",
				deployInfo.AppName,
				deployInfo.PhaseInfo.Phase,
			),
		)
	}
}

// publishInstallationResultEvent emits a terminal installation event when the
// AppEngine reports either successful completion or an exhausted failure.
func (r *Reconciler) publishInstallationResultEvent(
	ctx context.Context,
	appInstance *appsv1alpha1.App,
	deployInfo enterpriseApi.AppDeploymentInfo,
) {
	if deployInfo.DeployStatus == enterpriseApi.DeployStatusComplete {
		r.normalEvent(
			ctx,
			appInstance,
			appsv1alpha1.ReasonAppInstalled,
			fmt.Sprintf(
				"app %q version %q installed successfully on %s target %q",
				appInstance.Spec.AppID,
				appInstance.Spec.Version,
				appInstance.Spec.TargetRef.Kind,
				appInstance.Spec.TargetRef.Name,
			),
		)
		return
	}

	if hasDeployFailed(deployInfo) {
		r.warningEvent(
			ctx,
			appInstance,
			appsv1alpha1.ReasonAppInstallFailed,
			fmt.Sprintf(
				"app %q version %q installation failed (deploy status: %d, phase: %s, phase status: %d)",
				appInstance.Spec.AppID,
				appInstance.Spec.Version,
				deployInfo.DeployStatus,
				deployInfo.PhaseInfo.Phase,
				deployInfo.PhaseInfo.Status,
			),
		)
	}
}

// isReplicaScaling checks the target's desired replica count against the number of
// pods the app is installed on (only meaningful for standalone for now) and returns
// true if the reconciler should wait for new pods to become ready before letting the
// engine run again. As a side effect it mutates appCtx's AppsSrcDeployStatus via the
// AppEngine: on scale up (once ready) it resets phase info to re-trigger install on the
// new pods, and on scale down it prunes stale AuxPhaseInfo left over from removed pods
func (r *Reconciler) isReplicaScaling(
	ctx context.Context,
	logger *slog.Logger,
	appInstance *appsv1alpha1.App,
	resolvedTarget splcommon.MetaObject,
	appEngine appframework.AppEngine,
	appCtx *enterpriseApi.AppDeploymentContext,
	existingDeployInfo *enterpriseApi.AppDeploymentInfo,
) bool {
	desiredReplicas := appframework.GetDesiredReplicas(resolvedTarget)

	if desiredReplicas <= 0 {
		return false
	}

	installedOnPods := len(existingDeployInfo.AuxPhaseInfo)

	switch {
	case desiredReplicas > int32(installedOnPods):
		if appframework.GetReadyReplicas(resolvedTarget) != desiredReplicas {
			logger.InfoContext(ctx,
				"Waiting for new pods to be ready before re-running app installation",
				"installedOnPods",
				installedOnPods,
				"desiredReplicas",
				desiredReplicas,
			)

			return true
		}
		logger.InfoContext(ctx,
			"Replicas scaled up, re-running app installation",
			"installedOnPods",
			installedOnPods,
			"desiredReplicas",
			desiredReplicas,
		)
		// reset phase info back to downloading + also update the new aux pod
		appEngine.UpdatePhaseInfo(
			ctx,
			desiredReplicas,
			appInstance.Name,
			appCtx.AppsSrcDeployStatus,
		)
		// set the deployment status pending to install app on the new replicas
		appEngine.SetDeployStatus(
			ctx,
			appInstance.Name,
			appCtx.AppsSrcDeployStatus,
			enterpriseApi.RepoStateActive,
			enterpriseApi.DeployStatusComplete,
			enterpriseApi.DeployStatusPending,
		)

	case desiredReplicas < int32(installedOnPods):
		// we can end up in a scenario where the user scaled down but the aux info becomes stale
		// leading to new replica's not having the app installed
		logger.InfoContext(ctx, "Replicas scaled down, pruning stale AuxPhaseInfo")
		appEngine.PrunePhaseInfo(
			ctx,
			desiredReplicas,
			appInstance.Name,
			appCtx.AppsSrcDeployStatus,
		)
		allInstalled := len(existingDeployInfo.AuxPhaseInfo) > 0
		for _, phase := range existingDeployInfo.AuxPhaseInfo {
			if phase.Phase != enterpriseApi.PhaseInstall || phase.Status != enterpriseApi.AppPkgInstallComplete {
				allInstalled = false
				break
			}
		}
		if allInstalled {
			existingDeployInfo.PhaseInfo = enterpriseApi.PhaseInfo{
				Phase:  enterpriseApi.PhaseInstall,
				Status: enterpriseApi.AppPkgInstallComplete,
			}
			existingDeployInfo.DeployStatus = enterpriseApi.DeployStatusComplete
		} else if hasDeployFailed(*existingDeployInfo) {
			// The failed replica may be pruned while a retained replica is still
			// pending. Reset the aggregate phase to let the scheduler resume it;
			// UpdatePhaseInfo preserves progress on the retained AuxPhaseInfo entries.
			oldDeployStatus := existingDeployInfo.DeployStatus
			appEngine.UpdatePhaseInfo(ctx, desiredReplicas, appInstance.Name, appCtx.AppsSrcDeployStatus)
			existingDeployInfo.PhaseInfo = enterpriseApi.PhaseInfo{
				Phase:  enterpriseApi.PhaseDownload,
				Status: enterpriseApi.AppPkgDownloadPending,
			}
			appEngine.SetDeployStatus(
				ctx,
				appInstance.Name,
				appCtx.AppsSrcDeployStatus,
				enterpriseApi.RepoStateActive,
				oldDeployStatus,
				enterpriseApi.DeployStatusPending,
			)
		}
	}

	return false

}

// hasDeployFailed returns whether the AppEngine has completely failed to on the current app
// failure can happen during replication or its per-pod (aux pods) has exhausted all the reties.
// doesn't distinguish between downloading, pod copy, or install failure, only that the pipeline
// will not retry anymore without new CR
func hasDeployFailed(deployInfo enterpriseApi.AppDeploymentInfo) bool {
	isPhaseStatuError := func(status enterpriseApi.AppPhaseStatusType) bool {
		return status == enterpriseApi.AppPkgDownloadError ||
			status == enterpriseApi.AppPkgPodCopyError ||
			status == enterpriseApi.AppPkgInstallError
	}

	if deployInfo.DeployStatus == enterpriseApi.DeployStatusError {
		return true
	}

	if isPhaseStatuError(deployInfo.PhaseInfo.Status) {
		return true
	}

	for _, auxPhaseInfo := range deployInfo.AuxPhaseInfo {
		if isPhaseStatuError(auxPhaseInfo.Status) {
			return true
		}
	}

	return false
}
