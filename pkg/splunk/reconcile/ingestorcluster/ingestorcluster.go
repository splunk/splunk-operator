// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ingestorcluster

import (
	"context"
	"fmt"

	"reflect"
	"time"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/logging"
	metrics "github.com/splunk/splunk-operator/pkg/splunk/client/metrics"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	reconcileutil "github.com/splunk/splunk-operator/pkg/splunk/reconcile"
	"github.com/splunk/splunk-operator/pkg/splunk/resources"
	splunkconfig "github.com/splunk/splunk-operator/pkg/splunk/splunkconfig"
	"github.com/splunk/splunk-operator/pkg/splunk/splunkconfig/smartbus"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	"github.com/splunk/splunk-operator/pkg/splunk/validation/versionpolicy"
	"github.com/splunk/splunk-operator/pkg/splunk/workflow/appframework"
	"github.com/splunk/splunk-operator/pkg/splunk/workflow/certs"
	configworkflow "github.com/splunk/splunk-operator/pkg/splunk/workflow/config"
	ingestorworkflow "github.com/splunk/splunk-operator/pkg/splunk/workflow/ingestorcluster"
	"github.com/splunk/splunk-operator/pkg/splunk/workflow/telapp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	ingestorTerminationGracePeriodSeconds = int64(300)
)

// apply owns the request-level IngestorCluster reconciliation boundary.
func apply(ctx context.Context, client splcommon.ControllerClient, namespacedName types.NamespacedName, recorder record.EventRecorder, policy splcommon.SplunkVersionPolicy) (reconcile.Result, error) {
	var err error

	logger := logging.FromContext(ctx).With("controller", "IngestorCluster", "name", namespacedName.Name, "namespace", namespacedName.Namespace, "reconcileID", controller.ReconcileIDFromContext(ctx))
	ctx = logging.WithLogger(ctx, logger)

	// Fetch the IngestorCluster
	instance := &enterpriseApi.IngestorCluster{}
	err = client.Get(ctx, namespacedName, instance)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after
			// reconcile request.  Owned objects are automatically
			// garbage collected. For additional cleanup logic use
			// finalizers.  Return and don't requeue
			err = nil
			return reconcile.Result{}, err
		}
		// Error reading the object - requeue the request.
		err = fmt.Errorf("could not load ingestor cluster data: %w", err)
		return reconcile.Result{}, err
	}

	// If the reconciliation is paused, set the Paused condition and requeue
	if instance.GetAnnotations()[enterpriseApi.IngestorClusterPausedAnnotation] == "true" {
		result := splcommon.SetPhaseAndConditions(instance.Status.Conditions, splcommon.PhaseConditionInput{
			Phase: instance.Status.Phase, IsPaused: true, Message: "", Generation: instance.GetGeneration(),
		})
		instance.Status.Conditions = result.Conditions
		if statusErr := client.Status().Update(ctx, instance); statusErr != nil {
			logger.ErrorContext(ctx, "failed to update paused status", "error", statusErr)
			err = statusErr
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true, RequeueAfter: splcommon.PauseRetryDelay}, err
	} else if cond := meta.FindStatusCondition(instance.Status.Conditions, string(enterpriseApi.ConditionPaused)); cond != nil && cond.Status == metav1.ConditionTrue {
		result := splcommon.SetPhaseAndConditions(instance.Status.Conditions, splcommon.PhaseConditionInput{
			Phase: instance.Status.Phase, IsPaused: false, Message: "", Generation: instance.GetGeneration(),
		})
		instance.Status.Conditions = result.Conditions
		if statusErr := client.Status().Update(ctx, instance); statusErr != nil {
			logger.ErrorContext(ctx, "failed to update unpaused status", "error", statusErr)
			err = statusErr
			return reconcile.Result{}, err
		}
	}

	logger.InfoContext(ctx, "start", "crVersion", instance.GetResourceVersion())

	// Pass event recorder through context
	ctx = context.WithValue(ctx, splcommon.EventRecorderKey, recorder)

	// Phase as of reconcile entry, so we can tell a genuine transition into
	// the Error phase apart from a CR that was already in Error.
	previousPhase := instance.Status.Phase

	result, err := ApplyIngestorCluster(ctx, client, instance, policy)
	if result.Requeue && result.RequeueAfter != 0 {
		logger.InfoContext(ctx, "requeued", "periodSeconds", int(result.RequeueAfter/time.Second))
	}
	// Record metrics if Error phase was entered. instance was mutated in place by
	// ApplyIngestorCluster, so this doesn't depend on the refetch below succeeding.
	if instance.Status.Phase == enterpriseApi.PhaseError && previousPhase != enterpriseApi.PhaseError {
		errorType := "Reconciliation failed"
		if cond := meta.FindStatusCondition(instance.Status.Conditions, string(enterpriseApi.ConditionReady)); cond != nil && cond.Message != "" {
			errorType = cond.Message
		}
		labels := metrics.GetPrometheusLabels(reconcile.Request{NamespacedName: namespacedName}, "IngestorCluster")
		labels[metrics.LabelErrorType] = errorType
		metrics.ActionFailureCounters.With(labels).Inc()
	}
	fresh := &enterpriseApi.IngestorCluster{}
	if fetchErr := client.Get(ctx, namespacedName, fresh); fetchErr != nil {
		if apierrors.IsNotFound(fetchErr) {
			err = nil
			return result, err
		}
		logger.WarnContext(ctx, "failed to refetch CR for stalled condition update", "error", fetchErr)
		err = fetchErr
		return result, err
	}
	oldConditions := append([]metav1.Condition(nil), fresh.Status.Conditions...)
	if msg, ok := splcommon.TerminalMessage(err); ok {
		reason, _ := splcommon.TerminalReason(err)
		fresh.Status.Conditions = splcommon.UpsertStalledCondition(fresh.Status.Conditions, reason, msg, fresh.GetGeneration())
	} else {
		fresh.Status.Conditions = splcommon.ClearStalledCondition(fresh.Status.Conditions, fresh.GetGeneration())
	}
	ep, epErr := k8sops.NewK8EventPublisherWithRecorder(recorder, fresh)
	if epErr != nil {
		logger.WarnContext(ctx, "failed to create event publisher", "error", epErr)
		err = epErr
		return result, err
	}
	k8sops.EmitStalledTransitionEvents(ctx, ep, fresh.GetName(), oldConditions, fresh.Status.Conditions)
	if updateErr := client.Status().Update(ctx, fresh); updateErr != nil {
		logger.WarnContext(ctx, "failed to upsert stalled condition", "error", updateErr)
		err = updateErr
		return result, err
	}
	if _, ok := splcommon.TerminalMessage(err); ok {
		return reconcile.Result{}, err
	}
	return result, err
}

// Apply is the request-level entry point used by the controller.
var Apply = apply

// ApplyIngestorCluster is the operation seam used by focused reconciliation tests.
var ApplyIngestorCluster = applyIngestorCluster

// applyIngestorCluster reconciles the state of an IngestorCluster custom resource.
func applyIngestorCluster(ctx context.Context, client splcommon.ControllerClient, cr *enterpriseApi.IngestorCluster, policy splcommon.SplunkVersionPolicy) (reconcile.Result, error) {
	var err error

	// Default requeue interval for the restart polling loop.
	result := reconcile.Result{
		Requeue:      true,
		RequeueAfter: time.Minute,
	}

	logger := logging.FromContext(ctx).With("func", "ApplyIngestorCluster", "name", cr.GetName(), "namespace", cr.GetNamespace())

	if cr.Status.ResourceRevMap == nil {
		cr.Status.ResourceRevMap = make(map[string]string)
	}

	eventPublisher := k8sops.GetEventPublisher(ctx, cr)
	ctx = context.WithValue(ctx, splcommon.EventPublisherKey, eventPublisher)

	cr.Kind = "IngestorCluster"

	// Initialize phase and conditions (must be before validation so we can set error messages)
	isPaused := cr.GetAnnotations()[enterpriseApi.IngestorClusterPausedAnnotation] == "true"
	setPhaseAndConditions := func(phase enterpriseApi.Phase, message string) {
		result := splcommon.SetPhaseAndConditions(cr.Status.Conditions, splcommon.PhaseConditionInput{
			Phase: phase, IsPaused: isPaused, Message: message, Generation: cr.GetGeneration(),
		})
		cr.Status.Phase = result.Phase
		cr.Status.Conditions = result.Conditions
		cr.Status.ObservedGeneration = cr.GetGeneration()
	}
	// (Placeholder) Default to Error before anything is checked, so an unexpected early
	// return leaves the CR reporting failure instead of stale success.
	setPhaseAndConditions(enterpriseApi.PhaseError, "")

	// Update the CR Status
	defer updateCRStatus(ctx, client, cr, &err)

	// Validate and updates defaults for CR
	err = validateIngestorClusterSpec(ctx, client, cr)
	if err != nil {
		eventPublisher.Warning(ctx, "ValidateIngestorClusterSpecFailed", "Validate Ingestor Cluster spec failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Ingestor Cluster spec validation failed")
		return reconcile.Result{}, splcommon.NewTerminalError(splcommon.EventReasonValidateSpecFailed, "Ingestor Cluster spec validation failed", err)
	}

	// Track previous ready replicas for scaling events
	previousReadyReplicas := cr.Status.ReadyReplicas
	if cr.Status.Replicas < cr.Spec.Replicas {
		logger.InfoContext(ctx, "scaling up ingestor cluster", "previousReplicas", cr.Status.Replicas, "newReplicas", cr.Spec.Replicas)
	}
	cr.Status.Replicas = cr.Spec.Replicas

	// If needed, migrate the app framework status
	err = appframework.CheckAndMigrateAppDeployStatus(ctx, client, cr, &cr.Status.AppContext, &cr.Spec.AppFrameworkConfig, true)
	if err != nil {
		setPhaseAndConditions(enterpriseApi.PhaseError, "App framework migration failed")
		return result, err
	}

	// If app framework is configured, then do following things
	// Initialize the S3 clients based on providers
	// Check the status of apps on remote storage
	if len(cr.Spec.AppFrameworkConfig.AppSources) != 0 {
		err = appframework.InitAndCheckAppInfoStatus(ctx, client, cr, &cr.Spec.AppFrameworkConfig, &cr.Status.AppContext)
		if err != nil {
			eventPublisher.Warning(ctx, "AppInfoStatusInitializationFailed", "Init and check app info status failed. Check operator logs for details.")
			cr.Status.AppContext.IsDeploymentInProgress = false
			setPhaseAndConditions(enterpriseApi.PhaseError, "App framework initialization failed")
			return result, err
		}
	}

	cr.Status.Selector = fmt.Sprintf("app.kubernetes.io/instance=splunk-%s-ingestor", cr.GetName())

	// Create or update general config resources
	_, err = k8sops.ApplySplunkConfig(ctx, client, cr, cr.Spec.CommonSplunkSpec, splcommon.SplunkIngestor)
	if err != nil {
		eventPublisher.Warning(ctx, "ApplySplunkConfigFailed", "Apply of general config failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to apply configuration")
		return result, fmt.Errorf("apply splunk config: %w", err)
	}

	// Check if deletion has been requested
	if cr.ObjectMeta.DeletionTimestamp != nil {
		if cr.Spec.MonitoringConsoleRef.Name != "" {
			_, err = k8sops.ApplyMonitoringConsoleEnvConfigMap(ctx, client, cr.GetNamespace(), cr.GetName(), cr.Spec.MonitoringConsoleRef.Name, make([]corev1.EnvVar, 0), false)
			if err != nil {
				eventPublisher.Warning(ctx, "ApplyMonitoringConsoleEnvConfigMapFailed", "Apply of monitoring console config map failed. Check operator logs for details.")
				setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to update Monitoring Console env ConfigMap during deletion")
				return result, err
			}
		}

		// If this is the last of its kind getting deleted,
		// remove the entry for this CR type from configMap or else
		// just decrement the refCount for this CR type
		if len(cr.Spec.AppFrameworkConfig.AppSources) != 0 {
			err = appframework.UpdateOrRemoveEntryFromConfigMapLocked(ctx, client, cr, splcommon.SplunkIngestor)
			if err != nil {
				setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to clean up resources during deletion")
				return result, err
			}
		}

		k8sops.DeleteOwnerReferencesForResources(ctx, client, cr, splcommon.SplunkIngestor)

		terminating, err := k8sops.CheckForDeletion(ctx, cr, client)
		if terminating && err == nil {
			setPhaseAndConditions(enterpriseApi.PhaseTerminating, "Resource is being deleted")
		} else {
			result.Requeue = false
		}
		return result, err
	}

	// Create or update a headless service for ingestor cluster
	err = k8sops.ApplyService(ctx, client, resources.GetSplunkService(ctx, cr, &cr.Spec.CommonSplunkSpec, splcommon.SplunkIngestor, true))
	if err != nil {
		eventPublisher.Warning(ctx, "ApplyServiceFailed", "Apply of headless service failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to create or update headless service")
		return result, err
	}

	// Create or update a regular service for ingestor cluster
	err = k8sops.ApplyService(ctx, client, resources.GetSplunkService(ctx, cr, &cr.Spec.CommonSplunkSpec, splcommon.SplunkIngestor, false))
	if err != nil {
		eventPublisher.Warning(ctx, "ApplyServiceFailed", "Apply of service failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to create or update regular service")
		return result, err
	}

	// Create PodDisruptionBudget for ingestor cluster if it does not already exist
	if err = applyPodDisruptionBudget(ctx, client, cr); err != nil {
		eventPublisher.Warning(ctx, "ApplyPodDisruptionBudgetFailed", "Apply of PodDisruptionBudget failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to create PodDisruptionBudget")
		return result, err
	}

	// If we are using App Framework and are scaling up, we should re-populate the
	// config map with all the appSource entries
	// This is done so that the new pods
	// that come up now will have the complete list of all the apps and then can
	// download and install all the apps
	// If we are scaling down, just update the auxPhaseInfo list
	if len(cr.Spec.AppFrameworkConfig.AppSources) != 0 && cr.Status.ReadyReplicas > 0 {
		statefulsetName := splutil.GetSplunkStatefulsetName(splcommon.SplunkIngestor, cr.GetName())

		isStatefulSetScaling, err := k8sops.IsStatefulSetScalingUpOrDown(ctx, client, cr, statefulsetName, cr.Spec.Replicas)
		if err != nil {
			setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to determine Scaling state")
			return result, err
		}

		appStatusContext := cr.Status.AppContext

		switch isStatefulSetScaling {
		case enterpriseApi.StatefulSetScalingUp:
			// If we are indeed scaling up, then mark the deploy status to Pending
			// for all the app sources so that we add all the app sources in config map
			cr.Status.AppContext.IsDeploymentInProgress = true

			for appSrc := range appStatusContext.AppsSrcDeployStatus {
				appframework.ChangeAppSrcDeployInfoStatus(ctx, appSrc, appStatusContext.AppsSrcDeployStatus, enterpriseApi.RepoStateActive, enterpriseApi.DeployStatusComplete, enterpriseApi.DeployStatusPending)
				appframework.ChangePhaseInfo(ctx, cr.Spec.Replicas, appSrc, appStatusContext.AppsSrcDeployStatus)
			}

		// If we are scaling down, just delete the state auxPhaseInfo entries
		case enterpriseApi.StatefulSetScalingDown:
			for appSrc := range appStatusContext.AppsSrcDeployStatus {
				appframework.RemoveStaleEntriesFromAuxPhaseInfo(ctx, cr.Spec.Replicas, appSrc, appStatusContext.AppsSrcDeployStatus)
			}
		}
	}

	users, err := configworkflow.ResolveUsers(ctx, client, cr.GetNamespace(), cr.Spec.Users)
	if err != nil {
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to resolve spec.users password Secrets")
		if configworkflow.IsUserDependencyError(err) {
			eventPublisher.Warning(ctx, splcommon.EventReasonResolveUsersFailed, err.Error())
			return reconcile.Result{}, splcommon.NewTerminalError(splcommon.EventReasonResolveUsersFailed, "referenced spec.users password Secret not found or missing its password key", err)
		}
		eventPublisher.Warning(ctx, splcommon.EventReasonResolveUsersFailed, "Failed to resolve spec.users password Secrets. Check operator logs for details.")
		return result, fmt.Errorf("resolve users: %w", err)
	}

	// Ensure the SOK defaults resources exist: a ConfigMap for non-sensitive SmartBus
	// config and a Secret for the credentials and users (both mounted via SPLUNK_DEFAULTS_URL).
	defaultsConfigMap, defaultsSecret, err := ensureIngestorDefaults(ctx, client, cr, users)
	if err != nil {
		eventPublisher.Warning(ctx, "EnsureDefaultsFailed", "Failed to ensure defaults ConfigMap/Secret. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to ensure defaults ConfigMap/Secret")
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, splcommon.NewTerminalError(splcommon.EventReasonResolveQueueObjectStorageFailed, "referenced Queue, ObjectStorage CR, or credential Secret not found", err)
		}
		return result, fmt.Errorf("ensure defaults: %w", err)
	}

	// Create or update statefulset for the ingestors
	statefulSet, err := getIngestorStatefulSet(ctx, client, cr, defaultsConfigMap.AsStatefulSetOption(), defaultsSecret.AsStatefulSetOption())
	if err != nil {
		eventPublisher.Warning(ctx, "GetIngestorStatefulSetFailed", "Get stateful set failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to create or update StatefulSet")
		return result, err
	}

	// Make changes to respective mc configmap when changing/removing mcRef from spec
	err = k8sops.ValidateMonitoringConsoleRef(ctx, client, statefulSet, make([]corev1.EnvVar, 0))
	if err != nil {
		eventPublisher.Warning(ctx, "MonitoringConsoleRefValidationFailed", "Monitoring console reference validation failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to validate Monitoring Console reference")
		return result, err
	}

	mgr := k8sops.DefaultStatefulSetPodManager{}
	allowed, checkErr := reconcileutil.EnforceVersionPolicy(ctx, client, policy, cr, &cr.Status.Conditions, versionpolicy.WorkloadImageFromStatefulSet(statefulSet))
	if checkErr != nil {
		setPhaseAndConditions(enterpriseApi.PhaseError, "Could not evaluate the Splunk version policy")
		return reconcile.Result{}, checkErr
	}
	if !allowed {
		setPhaseAndConditions(enterpriseApi.PhasePending, "Waiting for Splunk version prerequisites")
		return result, nil
	}

	phase, err := mgr.Update(ctx, client, statefulSet, cr.Spec.Replicas)
	cr.Status.ReadyReplicas = statefulSet.Status.ReadyReplicas
	if err != nil {
		eventPublisher.Warning(ctx, "UpdateStatefulSetFailed", "Stateful set update failed. Check operator logs for details.")
		setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to update pods")
		return result, err
	}
	configworkflow.GarbageCollectConfigMaps(ctx, client, cr, defaultsConfigMap.Name, statefulSet.Spec.Selector)
	configworkflow.GarbageCollectSecrets(ctx, client, cr, defaultsSecret.Name, statefulSet.Spec.Selector)
	setPhaseAndConditions(phase, "")

	// Emit scaling events when phase is ready and ready replicas changed to match desired
	if phase == enterpriseApi.PhaseReady {
		desiredReplicas := cr.Spec.Replicas
		if cr.Status.ReadyReplicas == desiredReplicas && previousReadyReplicas != desiredReplicas {
			if desiredReplicas > previousReadyReplicas {
				eventPublisher.Normal(ctx, "ScaledUp",
					fmt.Sprintf("Successfully scaled %s up from %d to %d replicas", cr.GetName(), previousReadyReplicas, desiredReplicas))
			} else if desiredReplicas < previousReadyReplicas {
				eventPublisher.Normal(ctx, "ScaledDown",
					fmt.Sprintf("Successfully scaled %s down from %d to %d replicas", cr.GetName(), previousReadyReplicas, desiredReplicas))
			}
		}
	}

	// No need to requeue if everything is ready
	if cr.Status.Phase == enterpriseApi.PhaseReady {

		// Upgrade from automated MC to MC CRD
		namespacedName := types.NamespacedName{Namespace: cr.GetNamespace(), Name: splutil.GetSplunkStatefulsetName(splcommon.SplunkMonitoringConsole, cr.GetNamespace())}
		err = k8sops.DeleteReferencesToAutomatedMCIfExists(ctx, client, cr, namespacedName)
		if err != nil {
			eventPublisher.Warning(ctx, splcommon.EventReasonMonitoringConsoleCleanupFailed, fmt.Sprintf("Failed to clean up automated monitoring console for %s — check operator logs", cr.GetName()))
			logger.ErrorContext(ctx, "delete of reference to automated MC failed", "error", err.Error())
		}
		if cr.Spec.MonitoringConsoleRef.Name != "" {
			_, err = k8sops.ApplyMonitoringConsoleEnvConfigMap(ctx, client, cr.GetNamespace(), cr.GetName(), cr.Spec.MonitoringConsoleRef.Name, make([]corev1.EnvVar, 0), true)
			if err != nil {
				eventPublisher.Warning(ctx, "ApplyMonitoringConsoleEnvConfigMapFailed", "Apply of monitoring console environment config map failed. Check operator logs for details.")
				setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to update Monitoring Console env ConfigMap")
				return result, err
			}
		}

		finalResult := appframework.HandleAppFrameworkActivity(ctx, client, cr, &cr.Status.AppContext, &cr.Spec.AppFrameworkConfig)
		result = *finalResult

		// Add a splunk operator telemetry app
		if cr.Spec.EtcVolumeStorageConfig.EphemeralStorage || !cr.Status.TelAppInstalled {
			podExecClient := splutil.GetPodExecClient(client, cr, "")
			err = telapp.AddTelApp(ctx, podExecClient, cr.Spec.Replicas, cr)
			if err != nil {
				setPhaseAndConditions(enterpriseApi.PhaseError, "Failed to install Telemetry app")
				return result, err
			}

			// Mark telemetry app as installed
			cr.Status.TelAppInstalled = true
		}
	}

	// Poll each ingestor pod for restart_required and evict pods gated by PDB.
	// Skip while app framework deployment is in progress: ansible's REST conf
	// writes transiently set restart_required on pod startup, which would
	// otherwise trigger unintended evictions during app download/install.
	var restartResult reconcile.Result
	if !cr.Status.AppContext.IsDeploymentInProgress {
		restartResult, err = ingestorworkflow.ReconcileRestart(ctx, client, cr, logger)
		if err != nil {
			eventPublisher.Warning(ctx, "RestartReconcileFailed", "Failed while reconciling ingestor pod restarts. Check operator logs for details.")
			setPhaseAndConditions(enterpriseApi.PhaseError, "Failed while reconciling ingestor pod restarts")
		}
	}

	// Always requeue to drive the restart polling loop, capped at 1 minute.
	// Honour a shorter interval if restart handling or the app-framework requested one.
	if result.RequeueAfter == 0 || result.RequeueAfter > time.Minute {
		result.RequeueAfter = time.Minute
	}
	if restartResult.RequeueAfter > 0 && restartResult.RequeueAfter < result.RequeueAfter {
		result.RequeueAfter = restartResult.RequeueAfter
	}

	return result, err
}

// validateIngestorClusterSpec checks validity and makes default updates to a IngestorClusterSpec and returns error if something is wrong
func validateIngestorClusterSpec(ctx context.Context, c splcommon.ControllerClient, cr *enterpriseApi.IngestorCluster) error {
	// We cannot have 0 replicas in IngestorCluster spec since this refers to number of ingestion pods in the ingestor cluster
	if cr.Spec.Replicas < 1 {
		cr.Spec.Replicas = 1
	}

	// queueRef.name and objectStorageRef.name are required; empty names would cause the reconciler
	// to silently skip queue/storage configuration without any error.
	if cr.Spec.QueueRef.Name == "" {
		return fmt.Errorf("IngestorCluster spec must reference a Queue via queueRef.name")
	}
	if cr.Spec.ObjectStorageRef.Name == "" {
		return fmt.Errorf("IngestorCluster spec must reference an ObjectStorage via objectStorageRef.name")
	}

	if !reflect.DeepEqual(cr.Status.AppContext.AppFrameworkConfig, cr.Spec.AppFrameworkConfig) {
		err := appframework.ValidateAppFrameworkSpec(ctx, &cr.Spec.AppFrameworkConfig, &cr.Status.AppContext, true, cr.GetObjectKind().GroupVersionKind().Kind)
		if err != nil {
			return err
		}
	}

	return reconcileutil.ValidateCommonSplunkSpec(ctx, c, &cr.Spec.CommonSplunkSpec, cr)
}

// ensureIngestorDefaults resolves the IngestorCluster's SmartBus queue/object-storage
// configuration once and ensures both SOK defaults resources exist:
//   - a content-addressed ConfigMap holding the non-sensitive SmartBus config, and
//   - a content-addressed Secret holding only the credentials (access_key/secret_key) and the resolved spec.users.
//
// Both are immutable and mounted into every container via SPLUNK_DEFAULTS_URL.
// Returns a zero-value DefaultsConfigMap when smartbus is not configured, and a zero-value
// DefaultsSecret when there are no users and no static credentials were resolved (e.g.
// IRSA / workload identity, where the Queue VolList is empty).
func ensureIngestorDefaults(ctx context.Context, c splcommon.ControllerClient, cr *enterpriseApi.IngestorCluster, users map[string]splcommon.UserDefault) (resources.DefaultsConfigMap, resources.DefaultsSecret, error) {
	owner := splcommon.AsOwner(cr, true)

	var configMap resources.DefaultsConfigMap
	var secretEntries []splcommon.ConfFileEntry
	if cr.Spec.QueueRef.Name != "" {
		qosCfg, err := configworkflow.ResolveQueueAndObjectStorage(ctx, c, cr, cr.Spec.QueueRef, cr.Spec.ObjectStorageRef)
		if err != nil {
			return resources.DefaultsConfigMap{}, resources.DefaultsSecret{}, fmt.Errorf("resolve queue config: %w", err)
		}
		set, err := splunkconfig.ForRole(splcommon.SplunkIngestor).
			With(smartbus.Conf(&qosCfg.Queue, &qosCfg.OS, qosCfg.AccessKey, qosCfg.SecretKey)).
			Build()
		if err != nil {
			return resources.DefaultsConfigMap{}, resources.DefaultsSecret{}, err
		}

		if len(set.NonSensitive) > 0 {
			configMap, err = configworkflow.EnsureConfigMap(ctx, c, cr, set.NonSensitive, &owner)
			if err != nil {
				return resources.DefaultsConfigMap{}, resources.DefaultsSecret{}, err
			}
		}
		secretEntries = set.Secrets
	}

	var secret resources.DefaultsSecret
	if len(secretEntries) > 0 || len(users) > 0 {
		var err error
		secret, err = configworkflow.EnsureSecret(ctx, c, cr, secretEntries, users, &owner)
		if err != nil {
			return resources.DefaultsConfigMap{}, resources.DefaultsSecret{}, err
		}
	}

	return configMap, secret, nil
}

// getIngestorStatefulSet returns a Kubernetes StatefulSet object for Splunk Enterprise ingestors
func getIngestorStatefulSet(ctx context.Context, client splcommon.ControllerClient, cr *enterpriseApi.IngestorCluster, opts ...resources.StatefulSetOption) (*appsv1.StatefulSet, error) {
	certMounts, err := certs.ReconcileCerts(ctx, client, cr, reconcileutil.ToCertEntries(cr.Spec.Certs, certs.AutoDNSNames(splcommon.SplunkIngestor, cr.GetName(), cr.GetNamespace(), cr.Spec.Replicas)))
	if err != nil {
		return nil, fmt.Errorf("reconcile certs: %w", err)
	}
	ss, err := k8sops.GetSplunkStatefulSet(ctx, client, cr, &cr.Spec.CommonSplunkSpec, splcommon.SplunkIngestor, cr.Spec.Replicas, []corev1.EnvVar{}, opts...)
	if err != nil {
		return nil, err
	}
	certs.InjectCertMounts(&ss.Spec.Template, certMounts)

	// Set graceful shutdown: preStop runs splunk stop before kubelet sends SIGTERM
	gracePeriod := ingestorTerminationGracePeriodSeconds
	ss.Spec.Template.Spec.TerminationGracePeriodSeconds = &gracePeriod
	for i := range ss.Spec.Template.Spec.Containers {
		ss.Spec.Template.Spec.Containers[i].Lifecycle = &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/sh", "-c", "/opt/splunk/bin/splunk stop"},
				},
			},
		}
	}

	// Setup App framework staging volume for apps
	resources.SetupAppsStagingVolume(ctx, client, cr, &ss.Spec.Template, &cr.Spec.AppFrameworkConfig)

	return ss, nil
}
