// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package appframework

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestShellQuoteEscapesSingleQuotes(t *testing.T) {
	got := shellQuote("admin'password")
	want := `'admin'\''password'`
	if got != want {
		t.Errorf("shellQuote() = %q; want %q", got, want)
	}
}

func TestShellQuoteKeepsPackagePathAsOneShellArgument(t *testing.T) {
	got := shellQuote("/operator-staging/appframework/source/app name'; touch /tmp/pwn; #.tgz")
	want := `'/operator-staging/appframework/source/app name'\''; touch /tmp/pwn; #.tgz'`
	if got != want {
		t.Errorf("shellQuote() = %q; want %q", got, want)
	}
}

func TestGetAppTopFolderQuotesPackagePath(t *testing.T) {
	ctx := context.Background()
	cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"}}
	podExec := &spltest.MockPodExecClient{Cr: cr, TargetPodName: "standalone-0"}
	packagePath := "/operator-staging/app name'; touch /tmp/pwn; #.tgz"
	command := "tar tf " + shellQuote(packagePath) + "|head -1|cut -d/ -f1"
	podExec.AddMockPodExecReturnContext(ctx, command, &spltest.MockPodExecReturnContext{StdOut: "sample-app\n"})

	got, err := getAppTopFolderFromPackage(ctx, cr, packagePath, podExec)
	if err != nil {
		t.Fatalf("getAppTopFolderFromPackage returned error: %v", err)
	}
	if got != "sample-app" {
		t.Errorf("getAppTopFolderFromPackage() = %q, want %q", got, "sample-app")
	}
	podExec.CheckPodExecCommands(t, "getAppTopFolderFromPackage")
}

func TestCheckIfFileExistsQuotesPath(t *testing.T) {
	ctx := context.Background()
	cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"}}
	podExec := &spltest.MockPodExecClient{Cr: cr, TargetPodName: "standalone-0"}
	filePath := "/operator-staging/app name'; touch /tmp/pwn; #.tgz"
	command := "test -f " + shellQuote(filePath) + "; echo -n $?"
	podExec.AddMockPodExecReturnContext(ctx, command, &spltest.MockPodExecReturnContext{StdOut: "0"})

	if !checkIfFileExistsOnPod(ctx, cr, filePath, podExec) {
		t.Fatal("checkIfFileExistsOnPod returned false for existing file")
	}
	podExec.CheckPodExecCommands(t, "checkIfFileExistsOnPod")
}

func TestCreateDirOnSplunkPodsQuotesPath(t *testing.T) {
	ctx := context.Background()
	cr := &enterpriseApi.Standalone{
		TypeMeta:   metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"},
	}
	podExec := &spltest.MockPodExecClient{Cr: cr, TargetPodName: "standalone-0"}
	directory := "/operator-staging/app name'; touch /tmp/pwn; #"
	command := "mkdir -p -- " + shellQuote(directory)
	podExec.AddMockPodExecReturnContext(ctx, command, &spltest.MockPodExecReturnContext{})

	if err := createDirOnSplunkPods(ctx, cr, 1, directory, podExec); err != nil {
		t.Fatalf("createDirOnSplunkPods returned error: %v", err)
	}
	podExec.CheckPodExecCommands(t, "createDirOnSplunkPods")
}

func TestInstallAppQuotesPackagePath(t *testing.T) {
	for _, update := range []bool{false, true} {
		name := "install"
		if update {
			name = "update"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cr := &enterpriseApi.Standalone{ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"}}
			client := spltest.NewMockClient()
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: splcommon.GetNamespaceScopedSecretName("default"), Namespace: "default"},
				Data:       map[string][]byte{"password": []byte("admin password")},
			}
			client.AddObject(secret)

			worker := &PipelineWorker{
				appDeployInfo: &enterpriseApi.AppDeploymentInfo{
					AppName:             "sample-app.tgz",
					ObjectHash:          "etag-1",
					AppPackageTopFolder: "sample-app",
					IsUpdate:            update,
				},
				appSrcName:    "source",
				targetPodName: "standalone-0",
				client:        client,
				cr:            cr,
			}
			podExec := &spltest.MockPodExecClient{Client: client, Cr: cr, TargetPodName: worker.targetPodName}
			localCtx := &localScopePlaybookContext{worker: worker, podExecClient: podExec}
			appPkgPath := filepath.Join(appBktMnt, worker.appSrcName, getAppPackageName(worker))
			fileCheck := "test -f " + shellQuote(appPkgPath) + "; echo -n $?"
			podExec.AddMockPodExecReturnContext(ctx, fileCheck, &spltest.MockPodExecReturnContext{StdOut: "0"})

			if !update {
				installedCheck := fmt.Sprintf("/opt/splunk/bin/splunk list app %s -auth admin:%s| grep ENABLED", shellQuote("sample-app"), shellQuote("admin password"))
				podExec.AddMockPodExecReturnContext(ctx, installedCheck, &spltest.MockPodExecReturnContext{StdErr: "Could not find object id=sample-app"})
			}
			installCommand := fmt.Sprintf("/opt/splunk/bin/splunk install app %s", shellQuote(appPkgPath))
			if update {
				installCommand += " -update 1"
			}
			installCommand += " -auth admin:" + shellQuote("admin password")
			podExec.AddMockPodExecReturnContext(ctx, installCommand, &spltest.MockPodExecReturnContext{})

			if err := installApp(ctx, localCtx, cr, &enterpriseApi.PhaseInfo{}); err != nil {
				t.Fatalf("installApp returned error: %v", err)
			}
			podExec.CheckPodExecCommands(t, "installApp")
		})
	}
}

func TestCleanupAndClusterExtractionQuotePaths(t *testing.T) {
	ctx := context.Background()
	cr := &enterpriseApi.ClusterManager{
		TypeMeta:   metav1.TypeMeta{Kind: "ClusterManager"},
		ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "default"},
	}
	worker := &PipelineWorker{
		appDeployInfo: &enterpriseApi.AppDeploymentInfo{AppName: "sample app.tgz", ObjectHash: "etag-1"},
		appSrcName:    "source name",
		afwConfig:     &enterpriseApi.AppFrameworkSpec{},
		cr:            cr,
	}
	podExec := &spltest.MockPodExecClient{Cr: cr, TargetPodName: "manager-0"}
	packagePath := filepath.Join(appBktMnt, worker.appSrcName, getAppPackageName(worker))
	cleanupCommand := "rm -f -- " + shellQuote(packagePath)
	podExec.AddMockPodExecReturnContext(ctx, cleanupCommand, &spltest.MockPodExecReturnContext{})
	if err := cleanupApp(ctx, &localScopePlaybookContext{worker: worker, podExecClient: podExec}, cr, &enterpriseApi.PhaseInfo{}); err != nil {
		t.Fatalf("cleanupApp returned error: %v", err)
	}
	podExec.CheckPodExecCommands(t, "cleanupApp")

	podExec = &spltest.MockPodExecClient{Cr: cr, TargetPodName: "manager-0"}
	packagePath = "/operator-staging/app name'; touch /tmp/pwn; #.tgz"
	extractCommand := fmt.Sprintf("cd %s && tar -xzf %s && rm -rf -- %s", shellQuote(idxcAppsLocationOnClusterManager), shellQuote(packagePath), shellQuote(packagePath))
	podExec.AddMockPodExecReturnContext(ctx, extractCommand, &spltest.MockPodExecReturnContext{})
	if err := extractClusterScopedAppOnPod(ctx, worker, enterpriseApi.ScopeCluster, packagePath, "", podExec); err != nil {
		t.Fatalf("extractClusterScopedAppOnPod returned error: %v", err)
	}
	podExec.CheckPodExecCommands(t, "extractClusterScopedAppOnPod")
}

func TestAdjustClusterAppsPermissionsQuotesPath(t *testing.T) {
	ctx := context.Background()
	cr := &enterpriseApi.ClusterManager{
		TypeMeta:   metav1.TypeMeta{Kind: "ClusterManager"},
		ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "default"},
	}
	podExec := &spltest.MockPodExecClient{Cr: cr, TargetPodName: "manager-0"}
	command := "chmod +660 -R " + shellQuote(idxcAppsLocationOnClusterManager)
	podExec.AddMockPodExecReturnContext(ctx, command, &spltest.MockPodExecReturnContext{})

	if err := adjustClusterAppsFilePermissions(ctx, podExec); err != nil {
		t.Fatalf("adjustClusterAppsFilePermissions returned error: %v", err)
	}
	podExec.CheckPodExecCommands(t, "adjustClusterAppsFilePermissions")
}

func TestGetResolvedAppDownloadVolumeReturnsEffectiveFallback(t *testing.T) {
	previousStorage := operatorResourceTracker.storage
	operatorResourceTracker.storage = &storageTracker{resolvedAppDownloadVolume: TmpAppDownloadDir}
	t.Cleanup(func() { operatorResourceTracker.storage = previousStorage })

	if got := GetResolvedAppDownloadVolume(); got != TmpAppDownloadDir {
		t.Errorf("GetResolvedAppDownloadVolume() = %q, want fallback %q", got, TmpAppDownloadDir)
	}
}

func TestValidateAppFrameworkSpec(t *testing.T) {
	var err error
	ctx := context.TODO()

	// Point the resolved download path at a unique, not-yet-created directory so the
	// mount-existence check below can be reliably driven between missing and present.
	resolvedVolume := filepath.Join(t.TempDir(), "appdownload")
	defaultVol := operatorResourceTracker.storage.resolvedAppDownloadVolume
	operatorResourceTracker.storage.resolvedAppDownloadVolume = resolvedVolume
	defer func() {
		operatorResourceTracker.storage.resolvedAppDownloadVolume = defaultVol
	}()

	// Valid app framework config
	AppFramework := enterpriseApi.AppFrameworkSpec{
		VolList: []enterpriseApi.VolumeSpec{
			{Name: "msos_s2s3_vol", Endpoint: "https://s3-eu-west-2.amazonaws.com", Path: "testbucket-rs-london", SecretRef: "s3-secret", Type: "s3", Provider: "aws"},
		},
		AppSources: []enterpriseApi.AppSourceSpec{
			{Name: "adminApps",
				Location: "adminAppsRepo",
				AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
					VolName: "msos_s2s3_vol",
					Scope:   enterpriseApi.ScopeLocal},
			},
			{Name: "securityApps",
				Location: "securityAppsRepo",
				AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
					VolName: "msos_s2s3_vol",
					Scope:   enterpriseApi.ScopeLocal},
			},
			{Name: "authenticationApps",
				Location: "authenticationAppsRepo",
				AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
					VolName: "msos_s2s3_vol",
					Scope:   enterpriseApi.ScopeLocal},
			},
		},
	}

	appFrameworkContext := enterpriseApi.AppDeploymentContext{
		AppsRepoStatusPollInterval: 60,
	}

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil {
		t.Errorf("App Framework configuration should have returned error as we have not mounted app download volume: %v", err)
	}

	// to pass the validation stage, add the directory to download apps
	err = os.MkdirAll(resolvedVolume, 0755)
	if err != nil {
		t.Errorf("Unable to create download directory for apps :%s", resolvedVolume)
	}

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")

	if err != nil {
		t.Errorf("Valid App Framework configuration should not cause error: %v", err)
	}

	AppFramework.VolList[0].SecretRef = ""
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("Missing Secret Object reference is a valid config that should not cause error: %v", err)
	}
	AppFramework.VolList[0].SecretRef = "s3-secret"

	// App Framework config with missing App Source name
	AppFramework.AppSources[0].Name = ""

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "app Source name is missing for AppSource at:") {

		t.Errorf("Should not accept an app source with missing name ")
	}

	//App Framework config app source config with missing location(withot default location) should errro out
	AppFramework.AppSources[0].Name = "adminApps"
	AppFramework.AppSources[0].Location = ""
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "app Source location is missing for AppSource") {
		t.Errorf("An App Source with missing location should cause an error, when there is no default location configured")
	}
	AppFramework.AppSources[0].Location = "adminAppsRepo"

	// Having defaults volume and location should not complain an app source missing the volume and remote location info.
	AppFramework.Defaults.Scope = enterpriseApi.ScopeCluster
	AppFramework.Defaults.VolName = "msos_s2s3_vol"
	AppFramework.AppSources[0].Scope = ""

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("Should accept an App Source with missing scope, when default scope is configured. But, got the error: %v", err)
	}
	AppFramework.AppSources[0].Location = "adminAppsRepo"
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopeLocal

	// Empty App Repo config should not cause an error
	err = ValidateAppFrameworkSpec(ctx, nil, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("App Repo config is optional, should not cause an error. But, got the error: %v", err)
	}

	// Configuring indexes without volume config should return error
	AppFrameworkWithoutVolumeSpec := enterpriseApi.AppFrameworkSpec{
		AppSources: []enterpriseApi.AppSourceSpec{
			{Name: "adminApps",
				Location: "adminAppsRepo",
				AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
					VolName: "msos_s2s3_vol",
					Scope:   enterpriseApi.ScopeCluster},
			},
			{Name: "securityApps",
				Location: "securityAppsRepo",
				AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
					VolName: "msos_s2s3_vol",
					Scope:   enterpriseApi.ScopeLocal},
			},
			{Name: "authenticationApps",
				Location: "authenticationAppsRepo",
				AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{
					VolName: "msos_s2s3_vol",
					Scope:   enterpriseApi.ScopeLocal},
			},
		},
	}

	err = ValidateAppFrameworkSpec(ctx, &AppFrameworkWithoutVolumeSpec, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid Volume Name for App Source") {
		t.Errorf("App Repo config without volume details should return error")
	}

	// Defaults with invalid volume reference should return error
	tmpVolume := AppFramework.Defaults.VolName
	AppFramework.Defaults.VolName = "UnknownVolume"

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid Volume Name for Defaults") {
		t.Errorf("Volume referred in the defaults should be a valid volume")
	}
	AppFramework.Defaults.VolName = tmpVolume

	//Duplicate App Source locations should return an error
	tmpVolume = AppFramework.AppSources[1].VolName
	tmpLocation := AppFramework.AppSources[1].Location

	AppFramework.AppSources[1].VolName = AppFramework.AppSources[0].VolName
	AppFramework.AppSources[1].Location = AppFramework.AppSources[0].Location

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "duplicate App Source configured") {
		t.Errorf("Duplicate app sources should return an error")
	}

	// Duplicate App Source locations across different scopes should not return an error
	tmpScope := AppFramework.AppSources[1].Scope
	AppFramework.AppSources[1].Scope = enterpriseApi.ScopeCluster
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("App Sources with different app scopes can have duplicate paths, but failed with error: %v", err)
	}

	AppFramework.AppSources[1].VolName = tmpVolume
	AppFramework.AppSources[1].Location = tmpLocation
	AppFramework.AppSources[1].Scope = tmpScope

	// Duplicate app sources names should cause an error
	tmpAppSourceName := AppFramework.AppSources[1].Name
	AppFramework.AppSources[1].Name = AppFramework.AppSources[0].Name

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "multiple app sources with the name adminApps is not allowed") {
		t.Errorf("Failed to detect duplicate app source names")
	}
	AppFramework.AppSources[1].Name = tmpAppSourceName

	// If the default volume is not configured, then each index should be configured
	// with an explicit volume info. If not, should return an error
	AppFramework.AppSources[0].VolName = ""
	AppFramework.Defaults.VolName = ""

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "volumeName is missing for App Source") {
		t.Errorf("If no default volume, App Source with missing volume info should return an error")
	}

	// If the AppSource doesn't have VolName, and if the defaults have it, shouldn't cause an error
	AppFramework.Defaults.VolName = "msos_s2s3_vol"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("If default volume, App Source with missing volume should not return an error, but got error %v", err)
	}

	// Volume referenced from an index must be a valid volume
	AppFramework.AppSources[0].VolName = "UnknownVolume"

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid Volume Name for App Source") {
		t.Errorf("Index with an invalid volume name should return error")
	}
	AppFramework.AppSources[0].VolName = "msos_s2s3_vol"

	// if the CR supports only local apps, and if the app source scope is not local, should return error
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopeCluster
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, true, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid scope for App Source") {
		t.Errorf("When called with App scope local, any app sources with the cluster scope should return an error")
	}

	// If the app scope value other than "local" or "cluster" should return an error
	AppFramework.AppSources[0].Scope = "unknown"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("scope for App Source: %s should be either %s or %s or %s", AppFramework.AppSources[0].Name, enterpriseApi.ScopeLocal, enterpriseApi.ScopeCluster, enterpriseApi.ScopePremiumApps)) {
		t.Errorf("Unsupported app scope should be cause error, but failed to detect")
	}

	// If the CR supports only local apps, and default is configured with "cluster" scope, that should be detected
	AppFramework.AppSources[0].Scope, AppFramework.AppSources[1].Scope, AppFramework.AppSources[2].Scope = enterpriseApi.ScopeLocal, enterpriseApi.ScopeLocal, enterpriseApi.ScopeLocal

	AppFramework.Defaults.Scope = enterpriseApi.ScopeCluster

	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, true, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid scope for defaults config. Only local scope is supported for this kind of CR") {
		t.Errorf("When called with App scope local, defaults with the cluster scope should return an error")
	}
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopeLocal

	// Default scope should be either "local" OR "cluster"
	AppFramework.Defaults.Scope = "unknown"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "scope for defaults should be either local") {
		t.Errorf("Unsupported default scope should be cause error, but failed to detect")
	}
	AppFramework.Defaults.Scope = enterpriseApi.ScopeCluster

	// Missing scope, if the default scope is not specified should return error
	AppFramework.Defaults.Scope = ""
	AppFramework.AppSources[0].Scope = ""
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "app Source scope is missing for") {
		t.Errorf("Missing scope should be detected, but failed")
	}
	AppFramework.Defaults.Scope = enterpriseApi.ScopeLocal
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopeLocal

	// Scope clusteWithPreConfig should not return an error

	AppFramework.Defaults.Scope = ""
	AppFramework.AppSources[0].Scope = "clusterWithPreConfig"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("Valid scope clusterWithPreConfig should not cause an error")
	}

	AppFramework.Defaults.Scope = enterpriseApi.ScopeLocal
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopeLocal

	// AppsRepoPollInterval should be in between the minAppsRepoPollInterval and maxAppsRepoPollInterval
	// Default Poll interval
	if splcommon.DefaultAppsRepoPollInterval < splcommon.MinAppsRepoPollInterval || splcommon.DefaultAppsRepoPollInterval > splcommon.MaxAppsRepoPollInterval {
		t.Errorf("defaultAppsRepoPollInterval should be within the range [%d - %d]", splcommon.MinAppsRepoPollInterval, splcommon.MaxAppsRepoPollInterval)
	}

	AppFramework.AppsRepoPollInterval = 0
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("Got error on valid App Framework configuration. Error: %v", err)
	}

	// Check for minAppsRepoPollInterval
	AppFramework.AppsRepoPollInterval = splcommon.MinAppsRepoPollInterval - 1
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("Got error on valid App Framework configuration. Error: %v", err)
	} else if appFrameworkContext.AppsRepoStatusPollInterval != splcommon.MinAppsRepoPollInterval {
		t.Errorf("Spec validation is not able to set the the AppsRepoPollInterval to minAppsRepoPollInterval. AppsRepoStatusPollInterval=%d, expected=%d", appFrameworkContext.AppsRepoStatusPollInterval, splcommon.MinAppsRepoPollInterval)
	}

	// Check for maxAppsRepoPollInterval
	AppFramework.AppsRepoPollInterval = splcommon.MaxAppsRepoPollInterval + 1
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("Got error on valid App Framework configuration. Error: %v", err)
	} else if appFrameworkContext.AppsRepoStatusPollInterval != splcommon.MaxAppsRepoPollInterval {
		t.Errorf("Spec validation is not able to set the the AppsRepoPollInterval to maxAppsRepoPollInterval. AppsRepoStatusPollInterval=%d, expected=%d", appFrameworkContext.AppsRepoStatusPollInterval, splcommon.MaxAppsRepoPollInterval)
	}

	// Invalid volume name in defaults should return an error
	AppFramework.Defaults.VolName = "unknownVolume"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid Volume Name for Defaults") {
		t.Errorf("Configuring Defaults with invalid volume name should return an error, but failed to detect")
	}

	AppFramework.Defaults.VolName = "msos_s2s3_vol"
	// Invalid remote volume type should return error.
	AppFramework.VolList[0].Type = "s4"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.Contains(err.Error(), "storageType 's4' is invalid. Valid values are 's3', 'gcs' and 'blob'") {
		t.Errorf("ValidateAppFrameworkSpec with invalid remote volume type should have returned error.")
	}

	AppFramework.VolList[0].Type = "s3"
	AppFramework.VolList[0].Provider = "invalid-provider"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.Contains(err.Error(), "provider 'invalid-provider' is invalid. Valid values are 'aws', 'minio', 'gcp' and 'azure'") {
		t.Errorf("ValidateAppFrameworkSpec with invalid provider should have returned error.")
	}

	// Validate s3 and azure are not right combination
	AppFramework.VolList[0].Type = "s3"
	AppFramework.VolList[0].Provider = "azure"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.Contains(err.Error(), "storageType 's3' cannot be used with provider 'azure'. Valid combinations are (s3,aws), (s3,minio), (gcs,gcp) and (blob,azure)") {
		t.Errorf("ValidateAppFrameworkSpec with s3 and azure combination should have returned error.")
	}

	// Validate blob and azure are right combination
	AppFramework.VolList[0].Type = "blob"
	AppFramework.VolList[0].Provider = "azure"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("ValidateAppFrameworkSpec with blob and azure combination should not have returned error.")
	}

	// Validate s3 and aws are right combination
	AppFramework.VolList[0].Type = "s3"
	AppFramework.VolList[0].Provider = "aws"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("ValidateAppFrameworkSpec with s3 and aws combination should not have returned error.")
	}

	// Validate s3 and aws are right combination
	AppFramework.VolList[0].Type = "s3"
	AppFramework.VolList[0].Provider = "minio"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("ValidateAppFrameworkSpec with s3 and minio combination should not have returned error.")
	}

	// Validate gcs and gcp are right combination
	AppFramework.VolList[0].Type = "gcs"
	AppFramework.VolList[0].Provider = "gcp"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err != nil {
		t.Errorf("ValidateAppFrameworkSpec with gcs and gcp combination should not have returned error.")
	}
	// Validate blob and aws are not right combination
	AppFramework.VolList[0].Type = "blob"
	AppFramework.VolList[0].Provider = "aws"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.Contains(err.Error(), "storageType 'blob' cannot be used with provider 'aws'. Valid combinations are (s3,aws), (s3,minio), (gcs,gcp) and (blob,azure)") {
		t.Errorf("ValidateAppFrameworkSpec with blob and aws combination should have returned error.")
	}

	// Validate blob and minio are not right combination
	AppFramework.VolList[0].Type = "blob"
	AppFramework.VolList[0].Provider = "minio"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, false, "")
	if err == nil || !strings.Contains(err.Error(), "storageType 'blob' cannot be used with provider 'minio'. Valid combinations are (s3,aws), (s3,minio), (gcs,gcp) and (blob,azure)") {
		t.Errorf("ValidateAppFrameworkSpec with blob and minio combination should have returned error.")
	}

	//
	// Start of tests for premiumApps input validations
	//
	// Scope premiumApps should not retrun an error

	AppFramework.VolList[0].Type = "s3"
	AppFramework.VolList[0].Provider = "aws"

	AppFramework.Defaults.Scope = ""
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopePremiumApps
	AppFramework.AppSources[0].PremiumAppsProps.Type = enterpriseApi.PremiumAppsTypeEs
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, true, "")
	if err != nil {
		t.Errorf("Valid scope premiumApps should not cause an error")
	}

	// Scope premiumApps should not retrun an error for a valid ssl enablement value
	AppFramework.Defaults.Scope = ""
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopePremiumApps
	AppFramework.AppSources[0].PremiumAppsProps.Type = enterpriseApi.PremiumAppsTypeEs
	AppFramework.AppSources[0].PremiumAppsProps.EsDefaults.SslEnablement = enterpriseApi.SslEnablementAuto
	AppFramework.AppSources[1].Scope = enterpriseApi.ScopePremiumApps
	AppFramework.AppSources[1].PremiumAppsProps.Type = enterpriseApi.PremiumAppsTypeEs
	AppFramework.AppSources[1].PremiumAppsProps.EsDefaults.SslEnablement = enterpriseApi.SslEnablementStrict
	AppFramework.AppSources[2].Scope = enterpriseApi.ScopePremiumApps
	AppFramework.AppSources[2].PremiumAppsProps.Type = enterpriseApi.PremiumAppsTypeEs
	AppFramework.AppSources[2].PremiumAppsProps.EsDefaults.SslEnablement = enterpriseApi.SslEnablementIgnore
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, true, "")
	if err != nil {
		t.Errorf("Valid SslEnablement flags should not cause an error")
	}

	// unknown premiumApp type
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopePremiumApps
	AppFramework.AppSources[0].PremiumAppsProps.Type = "unknowndPremiumType"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, true, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid PremiumAppsProps. Valid value is enterpriseSecurity") {
		t.Errorf("invalid premium app type should be detected, but failed")
	}

	//invalid ssl flag should throws error
	AppFramework.AppSources[0].Scope = enterpriseApi.ScopePremiumApps
	AppFramework.AppSources[0].PremiumAppsProps.Type = enterpriseApi.PremiumAppsTypeEs
	AppFramework.AppSources[0].PremiumAppsProps.EsDefaults.SslEnablement = "invalidflag"
	err = ValidateAppFrameworkSpec(ctx, &AppFramework, &appFrameworkContext, true, "")
	if err == nil || !strings.HasPrefix(err.Error(), "invalid sslEnablement. Valid values") {
		t.Errorf("invalid sslEnablement flag should be detected, but failed")
	}

	//
	// End of tests for premiumApps input validations
	//

}

func TestAppPackageFilenameUsesOriginalETagConsistently(t *testing.T) {
	for _, tag := range []string{"abc123", `"abc123"`, "opaque/tag", `W/"abc"`} {
		t.Run(tag, func(t *testing.T) {
			info := &enterpriseApi.AppDeploymentInfo{AppName: "package.tgz", ObjectHash: tag}
			worker := &PipelineWorker{appDeployInfo: info}
			name := getAppPackageName(worker)
			if filepath.Base(name) != name {
				t.Errorf("scheduler filename %q contains a directory component", name)
			}
			root := t.TempDir() + string(os.PathSeparator)
			if got := getLocalAppFileName(context.Background(), root, info.AppName, tag); got != filepath.Join(root, name) {
				t.Errorf("download filename %q does not match scheduler filename %q", got, name)
			}
			if info.ObjectHash != tag {
				t.Errorf("filename construction changed ObjectHash to %q, want %q", info.ObjectHash, tag)
			}
		})
	}
}

func TestOpaqueETagPackageIsFoundByCacheAndPodCopyWorker(t *testing.T) {
	ctx := context.Background()
	originalRoot := operatorResourceTracker.storage.resolvedAppDownloadVolume
	operatorResourceTracker.storage.resolvedAppDownloadVolume = t.TempDir()
	t.Cleanup(func() { operatorResourceTracker.storage.resolvedAppDownloadVolume = originalRoot })
	cr := &enterpriseApi.Standalone{
		TypeMeta:   metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{Name: "stack", Namespace: "default"},
	}
	config := &enterpriseApi.AppFrameworkSpec{AppSources: []enterpriseApi.AppSourceSpec{{
		Name:                 "apps",
		AppSourceDefaultSpec: enterpriseApi.AppSourceDefaultSpec{Scope: enterpriseApi.ScopeLocal},
	}}}
	const tag = `W/"opaque/tag"`
	const contents = "package data"
	info := &enterpriseApi.AppDeploymentInfo{
		AppName:    "package.tgz",
		ObjectHash: tag,
		Size:       int64(len(contents)),
		PhaseInfo: enterpriseApi.PhaseInfo{
			Phase:  enterpriseApi.PhasePodCopy,
			Status: enterpriseApi.AppPkgPodCopyPending,
		},
	}
	info.AuxPhaseInfo = []enterpriseApi.PhaseInfo{info.PhaseInfo}
	c := spltest.NewMockClient()
	podExec := &spltest.MockPodExecClient{Client: c, Cr: cr, TargetPodName: "splunk-stack-standalone-0"}
	// Stop at the pod-directory check after the worker finds the staging file.
	// This verifies its local filename without opening a pod stream.
	dirCheck := fmt.Sprintf("test -d %s; echo -n $?", shellQuote(filepath.Join(appBktMnt, "apps")))
	podExec.AddMockPodExecReturnContext(ctx, dirCheck, &spltest.MockPodExecReturnContext{StdOut: "1"})
	var waiter sync.WaitGroup
	worker := &PipelineWorker{
		cr: cr, client: c, afwConfig: config, appSrcName: "apps",
		appDeployInfo: info, podExecClient: podExec, targetPodName: podExec.TargetPodName, waiter: &waiter,
	}
	dir := getAppPackageLocalDir(cr, enterpriseApi.ScopeLocal, "apps")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Old cache entries are deliberately missed; download and pod-copy retries
	// regenerate them under the new filename instead of trusting an alias.
	legacyFilename := filepath.Join(dir, info.AppName+"_"+strings.Trim(tag, "\""))
	if err := os.MkdirAll(filepath.Dir(legacyFilename), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyFilename, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if isAppAlreadyDownloaded(ctx, worker) {
		t.Error("download worker unexpectedly reused a legacy raw-ETag cache entry")
	}
	filename := filepath.Join(dir, splutil.AppPackageFileName(info.AppName, tag))
	if err := os.WriteFile(filename, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isAppAlreadyDownloaded(ctx, worker) {
		t.Error("download worker did not find the staged package for an opaque ETag")
	}
	waiter.Add(1)
	permits := make(chan struct{}, 1)
	permits <- struct{}{}
	runPodCopyWorker(ctx, worker, permits)
	phaseInfo := info.AuxPhaseInfo[0]
	if phaseInfo.Status == enterpriseApi.AppPkgMissingFromOperator || phaseInfo.FailCount != 1 {
		t.Errorf("pod-copy worker did not reach the mocked pod-directory check: %+v", phaseInfo)
	}
	if info.ObjectHash != tag {
		t.Errorf("worker changed ObjectHash to %q, want %q", info.ObjectHash, tag)
	}
}
