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

// Package enterprise provides core Splunk Enterprise reconciliation logic.
package enterprise

import (
	"context"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/resources"
	workflowappframework "github.com/splunk/splunk-operator/pkg/splunk/workflow/appframework"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// appFrameworkEngine is the default AppEngine implementation.
type appFrameworkEngine struct{}

// NewAppFrameworkEngine returns a default AppEngine implementation.
func NewAppFrameworkEngine() appframework.AppEngine {
	return &appFrameworkEngine{}
}

// EnsureStatus validates and migrates app framework status when needed.
func (e *appFrameworkEngine) EnsureStatus(ctx context.Context, client splcommon.ControllerClient, target splcommon.MetaObject, appDeployContext *enterpriseApi.AppDeploymentContext, appFrameworkConfig *enterpriseApi.AppFrameworkSpec, scope enterpriseApi.ScopeType) error {
	return workflowappframework.CheckAndMigrateAppDeployStatus(ctx, client, target, appDeployContext, appFrameworkConfig, scope == enterpriseApi.ScopeLocal)
}

// EnsureRepoState initializes clients and checks remote app status when app framework is configured.
func (e *appFrameworkEngine) EnsureRepoState(ctx context.Context, client splcommon.ControllerClient, target splcommon.MetaObject, appFrameworkConfig *enterpriseApi.AppFrameworkSpec, appDeployContext *enterpriseApi.AppDeploymentContext) error {
	return workflowappframework.InitAndCheckAppInfoStatus(ctx, client, target, appFrameworkConfig, appDeployContext)
}

// Run runs the app framework pipeline only when the CR is ready.
func (e *appFrameworkEngine) Run(ctx context.Context, client splcommon.ControllerClient, target splcommon.MetaObject, appDeployContext *enterpriseApi.AppDeploymentContext, appFrameworkConfig *enterpriseApi.AppFrameworkSpec) *reconcile.Result {
	return workflowappframework.HandleAppFrameworkActivity(ctx, client, target, appDeployContext, appFrameworkConfig)
}

// UpdatePhaseInfo updates deployment phase tracking for the given app source.
func (e *appFrameworkEngine) UpdatePhaseInfo(ctx context.Context, desiredReplicas int32, appSrc string, appSrcDeployStatus map[string]enterpriseApi.AppSrcDeployInfo) {
	workflowappframework.ChangePhaseInfo(ctx, desiredReplicas, appSrc, appSrcDeployStatus)
}

// PrunePhaseInfo trims aux phase tracking entries.
func (e *appFrameworkEngine) PrunePhaseInfo(ctx context.Context, desiredReplicas int32, appSrc string, appSrcDeployStatus map[string]enterpriseApi.AppSrcDeployInfo) {
	workflowappframework.RemoveStaleEntriesFromAuxPhaseInfo(ctx, desiredReplicas, appSrc, appSrcDeployStatus)
}

// SetDeployStatus records a deployment status transition.
func (e *appFrameworkEngine) SetDeployStatus(ctx context.Context, appSrc string, appSrcDeployStatus map[string]enterpriseApi.AppSrcDeployInfo, repoState enterpriseApi.AppRepoState, oldDeployStatus enterpriseApi.AppDeploymentStatus, newDeployStatus enterpriseApi.AppDeploymentStatus) {
	workflowappframework.ChangeAppSrcDeployInfoStatus(ctx, appSrc, appSrcDeployStatus, repoState, oldDeployStatus, newDeployStatus)
}

// EnsureStagingVolume adds the staging volume for app framework use.
func (e *appFrameworkEngine) EnsureStagingVolume(ctx context.Context, client splcommon.ControllerClient, target splcommon.MetaObject, podTemplateSpec *corev1.PodTemplateSpec, appFrameworkConfig *enterpriseApi.AppFrameworkSpec) {
	resources.SetupAppsStagingVolume(ctx, client, target, podTemplateSpec, appFrameworkConfig)
}
