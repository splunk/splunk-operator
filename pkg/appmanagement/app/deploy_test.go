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
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/splunk/enterprise"
)

func TestEnsureAppDeploymentContextRefreshesMatchingArtifactName(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "same artifact renamed"
		if changed {
			name = "different artifact retains tracked name"
		}
		t.Run(name, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			aux := []enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}}
			appCtx := newDeployedAppStatus(app.Name, "tracked-etag", enterpriseApi.DeployStatusPending, aux)
			info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
			info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhasePodCopy, Status: enterpriseApi.AppPkgPodCopyInProgress}
			phase := info.PhaseInfo
			app.Status.AppDeploymentContext = appCtx
			artifact := &appsv1alpha1.ResolvedArtifact{Name: "renamed.spl", ResolvedPath: "renamed/renamed.spl", ETag: "tracked-etag"}
			wantName := artifact.Name
			if changed {
				artifact.ETag = "different-etag"
				wantName = info.AppName
			}

			got, err := newAppReconciler().ensureAppDeploymentContext(context.Background(), testLogger(), app, newReadyAppSource("source"), artifact)
			if err != nil {
				t.Fatalf("ensureAppDeploymentContext: %v", err)
			}
			if got != appCtx || info.AppName != wantName || info.ObjectHash != "tracked-etag" {
				t.Errorf("tracked artifact = %q/%q, want %q/tracked-etag in existing context", info.AppName, info.ObjectHash, wantName)
			}
			if got.AppFrameworkConfig.AppSources[0].Location != "renamed" {
				t.Error("package location was not refreshed")
			}
			if info.PhaseInfo != phase || !reflect.DeepEqual(info.AuxPhaseInfo, aux) {
				t.Error("refreshing artifact metadata changed installation progress")
			}
		})
	}
}

func TestEnsureAppDeploymentContextInitializesArtifact(t *testing.T) {
	app := newTestApp("app", "1.0.0", "")
	artifact := &appsv1alpha1.ResolvedArtifact{Name: "sample.spl", ResolvedPath: "apps/sample.spl", ETag: "opaque/tag", Size: 256}
	appCtx, err := newAppReconciler().ensureAppDeploymentContext(context.Background(), testLogger(), app, newReadyAppSource("source"), artifact)
	if err != nil {
		t.Fatalf("ensureAppDeploymentContext: %v", err)
	}
	if app.Status.AppDeploymentContext != appCtx || !appCtx.IsDeploymentInProgress || appCtx.AppsStatusMaxConcurrentAppDownloads != 1 {
		t.Error("initial deployment context was not persisted with an active singleton download")
	}
	if app.Status.DeployedVersion != app.Spec.Version {
		t.Errorf("deployment version = %q, want %q", app.Status.DeployedVersion, app.Spec.Version)
	}
	info := appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
	if info.AppName != artifact.Name || info.ObjectHash != artifact.ETag || info.Size != artifact.Size || info.DeployStatus != enterpriseApi.DeployStatusPending || info.PhaseInfo.Status != enterpriseApi.AppPkgDownloadPending {
		t.Errorf("initial deployment does not track the resolved artifact: %+v", info)
	}
	sources := appCtx.AppFrameworkConfig.AppSources
	if len(sources) != 1 || sources[0].Name != app.Name || sources[0].Location != "apps" || sources[0].Scope != enterpriseApi.ScopeLocal || len(appCtx.AppFrameworkConfig.VolList) != 0 {
		t.Errorf("unexpected engine configuration: %+v", appCtx.AppFrameworkConfig)
	}
}

func TestValidateAppDeploymentContext(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*enterpriseApi.AppDeploymentContext)
	}{
		{"valid context", nil},
		{"missing context", func(c *enterpriseApi.AppDeploymentContext) {}},
		{"missing source", func(c *enterpriseApi.AppDeploymentContext) { c.AppFrameworkConfig.AppSources = nil }},
		{"wrong source name", func(c *enterpriseApi.AppDeploymentContext) { c.AppFrameworkConfig.AppSources[0].Name = "other" }},
		{"multiple sources", func(c *enterpriseApi.AppDeploymentContext) {
			c.AppFrameworkConfig.AppSources = append(c.AppFrameworkConfig.AppSources, enterpriseApi.AppSourceSpec{Name: "other"})
		}},
		{"missing deployment status", func(c *enterpriseApi.AppDeploymentContext) { c.AppsSrcDeployStatus = nil }},
		{"wrong deployment status key", func(c *enterpriseApi.AppDeploymentContext) {
			c.AppsSrcDeployStatus["other"] = c.AppsSrcDeployStatus["app"]
			delete(c.AppsSrcDeployStatus, "app")
		}},
		{"multiple deployment sources", func(c *enterpriseApi.AppDeploymentContext) {
			c.AppsSrcDeployStatus["other"] = c.AppsSrcDeployStatus["app"]
		}},
		{"missing deployment entry", func(c *enterpriseApi.AppDeploymentContext) {
			c.AppsSrcDeployStatus["app"] = enterpriseApi.AppSrcDeployInfo{}
		}},
		{"multiple deployment entries", func(c *enterpriseApi.AppDeploymentContext) {
			c.AppsSrcDeployStatus["app"] = enterpriseApi.AppSrcDeployInfo{AppDeploymentInfoList: make([]enterpriseApi.AppDeploymentInfo, 2)}
		}},
		{"invalid download concurrency", func(c *enterpriseApi.AppDeploymentContext) { c.AppsStatusMaxConcurrentAppDownloads = 2 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			appCtx := newDeployedAppStatus(app.Name, "etag", enterpriseApi.DeployStatusPending, nil)
			if tt.mutate != nil {
				tt.mutate(appCtx)
			}
			if tt.name == "missing context" {
				appCtx = nil
			}
			r := newAppReconciler()
			info, err := r.validateAppDeploymentContext(context.Background(), testLogger(), app, appCtx)
			if tt.mutate == nil {
				if err != nil || info == nil || info.ObjectHash != "etag" {
					t.Errorf("valid context returned info=%+v err=%v", info, err)
				}
				return
			}
			if err == nil || info != nil {
				t.Errorf("malformed context returned info=%+v err=%v", info, err)
			}
			if ready := condition(app, appsv1alpha1.AppConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != appsv1alpha1.ReasonInvalidDeployContext {
				t.Errorf("Ready condition = %+v, want InvalidDeployContext", ready)
			}
		})
	}
}

func TestDeploymentStatusAndEvents(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status enterpriseApi.AppDeploymentStatus
		reason string
		event  string
	}{
		{"complete", enterpriseApi.DeployStatusComplete, appsv1alpha1.ReasonAppInstalled, "Normal "},
		{"failed", enterpriseApi.DeployStatusError, appsv1alpha1.ReasonAppInstallFailed, "Warning "},
		{"in progress", enterpriseApi.DeployStatusPending, appsv1alpha1.ReasonAppInstallInProgress, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			app.Generation, app.Status.ObservedGeneration = 7, 4
			app.Status.InstalledVersion = "0.9.0"
			app.Status.AppDeploymentContext = &enterpriseApi.AppDeploymentContext{IsDeploymentInProgress: true}
			recorder := record.NewFakeRecorder(1)
			r := &Reconciler{Recorder: recorder}
			info := enterpriseApi.AppDeploymentInfo{AppName: "sample.spl", DeployStatus: tt.status, PhaseInfo: enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall}}
			r.updateReadyConditionFromDeployStatus(app, info)
			ready := condition(app, appsv1alpha1.AppConditionReady)
			complete := tt.status == enterpriseApi.DeployStatusComplete
			if ready == nil || ready.Reason != tt.reason || (ready.Status == metav1.ConditionTrue) != complete {
				t.Errorf("Ready condition = %+v, want reason %s", ready, tt.reason)
			}
			if complete && (app.Status.InstalledVersion != app.Spec.Version || app.Status.ObservedGeneration != app.Generation || app.Status.AppDeploymentContext.IsDeploymentInProgress) {
				t.Error("successful installation did not persist completion")
			}
			if !complete && (app.Status.InstalledVersion != "0.9.0" || app.Status.ObservedGeneration != 4) {
				t.Error("unfinished installation advanced the installed version or observed generation")
			}
			r.publishInstallationResultEvent(context.Background(), app, info)
			select {
			case event := <-recorder.Events:
				if tt.event == "" || !strings.HasPrefix(event, tt.event+tt.reason+" ") {
					t.Errorf("event = %q, want prefix %q", event, tt.event+tt.reason)
				}
			default:
				if tt.event != "" {
					t.Errorf("missing %s event", tt.reason)
				}
			}
		})
	}
}

func TestIsReplicaScalingCompletesRetainedReplicas(t *testing.T) {
	for _, tt := range []struct {
		name     string
		desired  int32
		retained enterpriseApi.AppPhaseStatusType
		removed  enterpriseApi.AppPhaseStatusType
		complete bool
	}{
		{"removed pending replica", 1, enterpriseApi.AppPkgInstallComplete, enterpriseApi.AppPkgInstallPending, true},
		{"removed failed replica", 1, enterpriseApi.AppPkgInstallComplete, enterpriseApi.AppPkgInstallError, true},
		{"retained pending replica", 1, enterpriseApi.AppPkgInstallPending, enterpriseApi.AppPkgInstallComplete, false},
		{"no desired replicas", 0, enterpriseApi.AppPkgInstallComplete, enterpriseApi.AppPkgInstallError, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			appCtx := newDeployedAppStatus(app.Name, "etag", enterpriseApi.DeployStatusPending, []enterpriseApi.PhaseInfo{
				{Phase: enterpriseApi.PhaseInstall, Status: tt.retained},
				{Phase: enterpriseApi.PhaseInstall, Status: tt.removed},
			})
			app.Status.AppDeploymentContext = appCtx
			info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
			info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallPending}
			r := newAppReconciler()
			if r.isReplicaScaling(context.Background(), testLogger(), app, newStandaloneCR("standalone", tt.desired, tt.desired), enterprise.NewAppFrameworkEngine(), appCtx, info) {
				t.Error("scale down should not wait for replicas")
			}
			wantCount := 1
			if tt.desired == 0 {
				wantCount = 2
			}
			if len(info.AuxPhaseInfo) != wantCount {
				t.Errorf("retained %d replica records, want %d", len(info.AuxPhaseInfo), wantCount)
			}
			if complete := info.DeployStatus == enterpriseApi.DeployStatusComplete; complete != tt.complete {
				t.Errorf("deployment complete = %t, want %t", complete, tt.complete)
			}
			if tt.complete {
				if info.PhaseInfo.Phase != enterpriseApi.PhaseInstall || info.PhaseInfo.Status != enterpriseApi.AppPkgInstallComplete {
					t.Errorf("aggregate phase = %+v, want install complete", info.PhaseInfo)
				}
				r.updateReadyConditionFromDeployStatus(app, *info)
				if ready := condition(app, appsv1alpha1.AppConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
					t.Errorf("Ready condition = %+v, want True", ready)
				}
			}
		})
	}
}

func TestAppPackageLocation(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"relative path", "apps/sample.spl", "apps"},
		{"nested relative path", "apps/nested/sample.tgz", "apps/nested"},
		{"absolute url", "https://example.com/bucket/apps/sample.spl", "https://example.com/bucket/apps"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := appPackageLocation(c.in); got != c.want {
				t.Errorf("appPackageLocation(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestHasDeployFailed(t *testing.T) {
	cases := []struct {
		name string
		info enterpriseApi.AppDeploymentInfo
		want bool
	}{
		{"deploy status error", enterpriseApi.AppDeploymentInfo{DeployStatus: enterpriseApi.DeployStatusError}, true},
		{"phase download error", enterpriseApi.AppDeploymentInfo{PhaseInfo: enterpriseApi.PhaseInfo{Status: enterpriseApi.AppPkgDownloadError}}, true},
		{"aux phase install error", enterpriseApi.AppDeploymentInfo{AuxPhaseInfo: []enterpriseApi.PhaseInfo{{Status: enterpriseApi.AppPkgInstallError}}}, true},
		{"in progress", enterpriseApi.AppDeploymentInfo{DeployStatus: enterpriseApi.DeployStatusPending, PhaseInfo: enterpriseApi.PhaseInfo{Status: enterpriseApi.AppPkgDownloadPending}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasDeployFailed(c.info); got != c.want {
				t.Errorf("hasDeployFailed() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestCheckInstallationNeeded(t *testing.T) {
	newAppCtx := func(hash string, deployStatus enterpriseApi.AppDeploymentStatus, aux []enterpriseApi.PhaseInfo) (*appsv1alpha1.App, *enterpriseApi.AppDeploymentContext) {
		app := newTestApp("app", "1.0.0", "")
		appCtx := &enterpriseApi.AppDeploymentContext{
			AppFrameworkConfig: enterpriseApi.AppFrameworkSpec{AppSources: []enterpriseApi.AppSourceSpec{{Name: app.Name}}},
			AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{
				app.Name: {AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{{
					AppName:      "sample-app.tgz",
					ObjectHash:   hash,
					DeployStatus: deployStatus,
					AuxPhaseInfo: aux,
				}}},
			},
		}
		return app, appCtx
	}
	matchedApp := &appsv1alpha1.ResolvedArtifact{Name: "sample-app.tgz", ETag: "etag-1"}

	t.Run("blocks on drift when checksum changed without a version bump", func(t *testing.T) {
		app, appCtx := newAppCtx("old-etag", enterpriseApi.DeployStatusComplete, nil)
		app.Status.InstalledVersion = "1.0.0"
		r := newAppReconciler()
		standalone := newStandaloneCR("standalone", 0, 0)

		ok, err := r.checkInstallationNeeded(context.Background(), testLogger(), app, matchedApp, standalone, appCtx, &fakeAppEngine{})
		if err != nil || ok {
			t.Errorf("expected drift to block installation, ok=%v err=%v", ok, err)
		}
		drift := condition(app, appsv1alpha1.AppConditionArtifactDrift)
		if drift == nil || drift.Status != metav1.ConditionTrue {
			t.Error("expected ArtifactDrift condition to be true")
		}
	})

	t.Run("skips re-running the engine when already installed and up to date", func(t *testing.T) {
		app, appCtx := newAppCtx("etag-1", enterpriseApi.DeployStatusComplete, nil)
		app.Status.InstalledVersion = "1.0.0"
		r := newAppReconciler()
		standalone := newStandaloneCR("standalone", 0, 0)

		ok, err := r.checkInstallationNeeded(context.Background(), testLogger(), app, matchedApp, standalone, appCtx, &fakeAppEngine{})
		if err != nil || ok {
			t.Errorf("expected no reinstall needed, ok=%v err=%v", ok, err)
		}
	})

	t.Run("resets deployment info on a version bump", func(t *testing.T) {
		app, appCtx := newAppCtx("previous-etag", enterpriseApi.DeployStatusComplete, []enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall}})
		app.Status.InstalledVersion = "0.9.0" // spec.Version is 1.0.0: versionChanged=true
		statefulSet, _ := newReadyStandalonePod("standalone")
		r := newAppReconciler(statefulSet)
		standalone := newStandaloneCR("standalone", 0, 0)

		ok, err := r.checkInstallationNeeded(context.Background(), testLogger(), app, matchedApp, standalone, appCtx, &fakeAppEngine{})
		if err != nil || !ok {
			t.Errorf("expected version bump to trigger reinstall, ok=%v err=%v", ok, err)
		}
		info := appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
		if info.ObjectHash != matchedApp.ETag || !info.IsUpdate || info.DeployStatus != enterpriseApi.DeployStatusPending {
			t.Errorf("expected deployment info reset for reinstall, got %+v", info)
		}
		if info.AuxPhaseInfo != nil {
			t.Error("expected AuxPhaseInfo to be cleared on reinstall")
		}
	})

	t.Run("waits for replicas to scale up before reinstalling", func(t *testing.T) {
		app, appCtx := newAppCtx("etag-1", enterpriseApi.DeployStatusComplete, []enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall}})
		r := newAppReconciler()
		standalone := newStandaloneCR("standalone", 2, 1) // desired 2 > installed-on 1, not all ready

		ok, err := r.checkInstallationNeeded(context.Background(), testLogger(), app, matchedApp, standalone, appCtx, &fakeAppEngine{})
		if err != nil || ok {
			t.Errorf("expected to wait for replicas, ok=%v err=%v", ok, err)
		}
		ready := condition(app, appsv1alpha1.AppConditionReady)
		if ready == nil || ready.Reason != appsv1alpha1.ReasonWaitingForReplicas {
			t.Errorf("Ready condition = %+v, want WaitingForReplicas", ready)
		}
	})
}

func TestCheckInstallationNeededBlocksInFlightDrift(t *testing.T) {
	for _, installed := range []string{"", "0.9.0"} {
		t.Run("installed="+installed, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			app.Status.InstalledVersion, app.Status.DeployedVersion = installed, app.Spec.Version
			appCtx := newDeployedAppStatus(app.Name, "tracked-etag", enterpriseApi.DeployStatusPending, []enterpriseApi.PhaseInfo{
				{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete},
				{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallInProgress, FailCount: 1},
			})
			appCtx.IsDeploymentInProgress = true
			appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0].PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallInProgress}
			before := appCtx.DeepCopy()
			artifact := &appsv1alpha1.ResolvedArtifact{Name: "replacement.spl", ETag: "different-etag"}
			ok, err := newAppReconciler().checkInstallationNeeded(context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 2, 2), appCtx, &fakeAppEngine{})
			if err != nil || ok {
				t.Errorf("in-flight drift returned ok=%t err=%v, want blocked", ok, err)
			}
			if !reflect.DeepEqual(appCtx, before) || app.Status.InstalledVersion != installed || app.Status.DeployedVersion != app.Spec.Version {
				t.Error("blocked drift changed tracked artifact, version, or per-replica progress")
			}
			if drift := condition(app, appsv1alpha1.AppConditionArtifactDrift); drift == nil || drift.Status != metav1.ConditionTrue {
				t.Errorf("ArtifactDrift condition = %+v, want True", drift)
			}
			if ready := condition(app, appsv1alpha1.AppConditionReady); ready == nil || ready.Status != metav1.ConditionFalse {
				t.Errorf("Ready condition = %+v, want False", ready)
			}
		})
	}
}

func TestCheckInstallationNeededWaitsForStandaloneStatefulSet(t *testing.T) {
	app := newTestApp("app", "1.0.0", "")
	app.Status.DeployedVersion = app.Spec.Version
	appCtx := newDeployedAppStatus(app.Name, "etag", enterpriseApi.DeployStatusPending, nil)
	artifact := &appsv1alpha1.ResolvedArtifact{Name: "sample.spl", ETag: "etag"}
	target := newStandaloneCR("standalone", 0, 0)

	engine := &fakeAppEngine{}
	r := newAppReconciler()
	ok, err := r.checkInstallationNeeded(context.Background(), testLogger(), app, artifact, target, appCtx, engine)
	if err != nil || ok {
		t.Fatalf("missing StatefulSet returned ok=%t err=%v, want to wait", ok, err)
	}
	ready := condition(app, appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != appsv1alpha1.ReasonWaitingForReplicas {
		t.Fatalf("Ready condition = %+v, want WaitingForReplicas", ready)
	}
	if engine.updatePhaseInfoCalls != 0 || engine.setDeployStatusCalls != 0 {
		t.Errorf("missing StatefulSet mutated engine state: update=%d setStatus=%d", engine.updatePhaseInfoCalls, engine.setDeployStatusCalls)
	}

	statefulSet, _ := newReadyStandalonePod(target.Name)
	r = newAppReconciler(statefulSet)
	ok, err = r.checkInstallationNeeded(context.Background(), testLogger(), app, artifact, target, appCtx, &fakeAppEngine{})
	if err != nil || !ok {
		t.Errorf("existing StatefulSet returned ok=%t err=%v, want AppEngine to proceed", ok, err)
	}
}

func TestCheckInstallationNeededDoesNotReportReadyForDriftWithMissingReplica(t *testing.T) {
	app := newTestApp("app", "1.0.0", "")
	app.Status.InstalledVersion = app.Spec.Version
	app.Status.DeployedVersion = app.Spec.Version
	appCtx := newDeployedAppStatus(app.Name, "tracked-etag", enterpriseApi.DeployStatusComplete, []enterpriseApi.PhaseInfo{{
		Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete,
	}})
	info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
	info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}
	artifact := &appsv1alpha1.ResolvedArtifact{Name: "replacement.spl", ETag: "new-etag"}
	engine := &fakeAppEngine{}

	ok, err := newAppReconciler().checkInstallationNeeded(
		context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 2, 2), appCtx, engine,
	)
	if err != nil || ok {
		t.Fatalf("drifted artifact returned ok=%t err=%v, want changed package to remain blocked", ok, err)
	}
	ready := condition(app, appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != appsv1alpha1.ReasonWaitingForReplicas {
		t.Fatalf("Ready condition = %+v, want False/WaitingForReplicas", ready)
	}
	if drift := condition(app, appsv1alpha1.AppConditionArtifactDrift); drift == nil || drift.Status != metav1.ConditionTrue {
		t.Errorf("ArtifactDrift condition = %+v, want True", drift)
	}
	if engine.updatePhaseInfoCalls != 0 || engine.setDeployStatusCalls != 0 {
		t.Errorf("drift handling mutated engine state: update=%d setStatus=%d", engine.updatePhaseInfoCalls, engine.setDeployStatusCalls)
	}
}

func TestCheckInstallationNeededKeepsReadyWhenAllReplicasHaveInstalledArtifact(t *testing.T) {
	app := newTestApp("app", "1.0.0", "")
	app.Status.InstalledVersion = app.Spec.Version
	app.Status.DeployedVersion = app.Spec.Version
	appCtx := newDeployedAppStatus(app.Name, "tracked-etag", enterpriseApi.DeployStatusComplete, []enterpriseApi.PhaseInfo{{
		Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete,
	}})
	info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
	info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}
	artifact := &appsv1alpha1.ResolvedArtifact{Name: "replacement.spl", ETag: "new-etag"}

	ok, err := newAppReconciler().checkInstallationNeeded(
		context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 1, 1), appCtx, &fakeAppEngine{},
	)
	if err != nil || ok {
		t.Fatalf("drifted artifact returned ok=%t err=%v, want changed package to remain blocked", ok, err)
	}
	ready := condition(app, appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != appsv1alpha1.ReasonAppInstalled {
		t.Errorf("Ready condition = %+v, want True/AppInstalled", ready)
	}
}

func TestCheckInstallationNeededPrunesRemovedReplicaWhileDrifted(t *testing.T) {
	app := newTestApp("app", "1.0.0", "")
	app.Status.InstalledVersion = app.Spec.Version
	app.Status.DeployedVersion = app.Spec.Version
	appCtx := newDeployedAppStatus(app.Name, "tracked-etag", enterpriseApi.DeployStatusComplete, []enterpriseApi.PhaseInfo{
		{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete},
		{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete},
	})
	info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
	info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}
	artifact := &appsv1alpha1.ResolvedArtifact{Name: "replacement.spl", ETag: "new-etag"}
	engine := enterprise.NewAppFrameworkEngine()
	r := newAppReconciler()

	ok, err := r.checkInstallationNeeded(
		context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 1, 1), appCtx, engine,
	)
	if err != nil || ok || len(info.AuxPhaseInfo) != 1 {
		t.Fatalf("scale-down drift returned ok=%t err=%v retained=%d, want blocked with one retained replica", ok, err, len(info.AuxPhaseInfo))
	}
	if ready := condition(app, appsv1alpha1.AppConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition after scale-down = %+v, want True while the remaining replica is installed", ready)
	}

	// A later 1-to-2 scale-up must see the replacement replica as uninstalled.
	ok, err = r.checkInstallationNeeded(
		context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 2, 2), appCtx, engine,
	)
	if err != nil || ok {
		t.Fatalf("scale-up drift returned ok=%t err=%v, want changed package to remain blocked", ok, err)
	}
	if len(info.AuxPhaseInfo) != 1 {
		t.Errorf("scale-up drift retained %d replica records, want only the original installed replica", len(info.AuxPhaseInfo))
	}
	if ready := condition(app, appsv1alpha1.AppConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != appsv1alpha1.ReasonWaitingForReplicas {
		t.Errorf("Ready condition after scale-up = %+v, want False/WaitingForReplicas", ready)
	}
}

func TestCheckInstallationNeededResumesPendingReplicaAfterScaleDown(t *testing.T) {
	app := newTestApp("app", "1.0.0", "")
	app.Status.DeployedVersion = app.Spec.Version
	appCtx := newDeployedAppStatus(app.Name, "etag", enterpriseApi.DeployStatusError, []enterpriseApi.PhaseInfo{
		{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete},
		{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallPending},
		{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallError, FailCount: 1},
	})
	appCtx.IsDeploymentInProgress = true
	info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
	info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallError, FailCount: 1}
	statefulSet, _ := newReadyStandalonePod("standalone")
	r := newAppReconciler(statefulSet)
	engine := enterprise.NewAppFrameworkEngine()

	ok, err := r.checkInstallationNeeded(
		context.Background(), testLogger(), app, &appsv1alpha1.ResolvedArtifact{Name: "sample.spl", ETag: "etag"},
		newStandaloneCR("standalone", 2, 2), appCtx, engine,
	)
	if err != nil || !ok {
		t.Fatalf("checkInstallationNeeded returned ok=%t err=%v, want engine to resume pending replica", ok, err)
	}
	if len(info.AuxPhaseInfo) != 2 || info.AuxPhaseInfo[0].Status != enterpriseApi.AppPkgInstallComplete || info.AuxPhaseInfo[1].Status != enterpriseApi.AppPkgInstallPending {
		t.Errorf("retained replica phases = %+v, want completed pod 0 and pending pod 1", info.AuxPhaseInfo)
	}
	if info.PhaseInfo.Phase != enterpriseApi.PhaseDownload || info.PhaseInfo.Status != enterpriseApi.AppPkgDownloadPending {
		t.Errorf("aggregate phase = %+v, want download pending to re-enter scheduler", info.PhaseInfo)
	}
	if info.PhaseInfo.FailCount != 0 {
		t.Errorf("aggregate fail count = %d, want zero so the scheduler can re-enter", info.PhaseInfo.FailCount)
	}
	if info.DeployStatus != enterpriseApi.DeployStatusPending {
		t.Errorf("deploy status = %v, want Pending", info.DeployStatus)
	}
}

func TestCheckInstallationNeededVersionResetSurvivesStatusPersistence(t *testing.T) {
	for _, hash := range []string{"same-etag", "new-etag"} {
		t.Run(hash, func(t *testing.T) {
			ctx := context.Background()
			app := newTestApp("app", "2.0.0", "")
			app.Status.InstalledVersion, app.Status.DeployedVersion = "1.0.0", "1.0.0"
			app.Status.AppDeploymentContext = newDeployedAppStatus(app.Name, "same-etag", enterpriseApi.DeployStatusComplete, []enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}})
			statefulSet, _ := newReadyStandalonePod("standalone")
			r := newAppReconciler(app, statefulSet)
			app = getApp(t, r, app.Name)
			appCtx := app.Status.AppDeploymentContext
			artifact := &appsv1alpha1.ResolvedArtifact{Name: "upgraded.spl", ETag: hash, Size: 512}
			target := newStandaloneCR("standalone", 0, 0)
			ok, err := r.checkInstallationNeeded(ctx, testLogger(), app, artifact, target, appCtx, &fakeAppEngine{})
			if err != nil || !ok {
				t.Fatalf("version bump returned ok=%t err=%v, want installation", ok, err)
			}
			info := &appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
			if info.ObjectHash != hash || info.AppName != artifact.Name || info.Size != artifact.Size || !info.IsUpdate || info.DeployStatus != enterpriseApi.DeployStatusPending || info.PhaseInfo.Status != enterpriseApi.AppPkgDownloadPending || len(info.AuxPhaseInfo) != 0 || !appCtx.IsDeploymentInProgress {
				t.Errorf("version bump did not reset deployment: %+v", info)
			}
			if app.Status.DeployedVersion != app.Spec.Version || app.Status.InstalledVersion != "1.0.0" {
				t.Errorf("versions after reset: deployment=%q installed=%q", app.Status.DeployedVersion, app.Status.InstalledVersion)
			}
			info.PhaseInfo = enterpriseApi.PhaseInfo{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallInProgress}
			info.AuxPhaseInfo = []enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}}
			before := appCtx.DeepCopy()
			if err := r.Status().Update(ctx, app); err != nil {
				t.Fatalf("persist deployment status: %v", err)
			}
			restarted := &Reconciler{Client: r.Client}
			app = getApp(t, restarted, app.Name)
			ok, err = restarted.checkInstallationNeeded(ctx, testLogger(), app, artifact, target, app.Status.AppDeploymentContext, &fakeAppEngine{})
			if err != nil || !ok || !reflect.DeepEqual(app.Status.AppDeploymentContext, before) || app.Status.DeployedVersion != app.Spec.Version || app.Status.InstalledVersion != "1.0.0" {
				t.Errorf("retry reset persisted progress or versions: ok=%t err=%v status=%+v", ok, err, app.Status)
			}
		})
	}
}

func TestCheckInstallationNeededMigratesUnmarkedDeployment(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  enterpriseApi.AppDeploymentStatus
		hash    string
		allow   bool
		version string
	}{
		{"completed old version permits upgrade", enterpriseApi.DeployStatusComplete, "old-etag", true, "1.0.0"},
		{"unfinished different artifact blocks", enterpriseApi.DeployStatusPending, "old-etag", false, "1.0.0"},
		{"matching artifact adopts desired version", enterpriseApi.DeployStatusPending, "new-etag", true, "1.0.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			app.Status.InstalledVersion = "0.9.0"
			appCtx := newDeployedAppStatus(app.Name, tt.hash, tt.status, []enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallInProgress}})
			before := appCtx.DeepCopy()
			artifact := &appsv1alpha1.ResolvedArtifact{Name: "sample.spl", ETag: "new-etag"}
			statefulSet, _ := newReadyStandalonePod("standalone")
			r := newAppReconciler(statefulSet)
			ok, err := r.checkInstallationNeeded(context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 0, 0), appCtx, &fakeAppEngine{})
			if err != nil || ok != tt.allow || app.Status.DeployedVersion != tt.version || app.Status.InstalledVersion != "0.9.0" {
				t.Errorf("migration returned ok=%t err=%v deployment=%q installed=%q", ok, err, app.Status.DeployedVersion, app.Status.InstalledVersion)
			}
			if tt.status == enterpriseApi.DeployStatusComplete {
				info := appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0]
				if info.ObjectHash != artifact.ETag || info.DeployStatus != enterpriseApi.DeployStatusPending || len(info.AuxPhaseInfo) != 0 {
					t.Errorf("old deployment did not restart for upgrade: %+v", info)
				}
			} else if !reflect.DeepEqual(appCtx, before) {
				t.Error("migration changed existing in-flight progress")
			}
			if !tt.allow {
				app.Spec.Version = "2.0.0"
				ok, err = r.checkInstallationNeeded(context.Background(), testLogger(), app, artifact, newStandaloneCR("standalone", 0, 0), appCtx, &fakeAppEngine{})
				if err != nil || !ok || app.Status.DeployedVersion != app.Spec.Version || appCtx.AppsSrcDeployStatus[app.Name].AppDeploymentInfoList[0].ObjectHash != artifact.ETag {
					t.Errorf("explicit version bump could not recover blocked migration: ok=%t err=%v", ok, err)
				}
			}
		})
	}
}

func TestIsReplicaScaling(t *testing.T) {
	r := newAppReconciler()
	app := newTestApp("scale-app", "1.0.0", "")

	t.Run("scale up not yet ready waits without mutating state", func(t *testing.T) {
		engine := &fakeAppEngine{}
		standalone := newStandaloneCR("standalone", 2, 1)
		info := &enterpriseApi.AppDeploymentInfo{AuxPhaseInfo: []enterpriseApi.PhaseInfo{{}}}
		appCtx := &enterpriseApi.AppDeploymentContext{AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{}}

		if waiting := r.isReplicaScaling(context.Background(), testLogger(), app, standalone, engine, appCtx, info); !waiting {
			t.Error("expected to wait for replicas to become ready")
		}
		if engine.updatePhaseInfoCalls != 0 || engine.setDeployStatusCalls != 0 {
			t.Error("expected no engine mutation while waiting for replicas")
		}
	})

	t.Run("scale up ready resets phase info via the engine", func(t *testing.T) {
		engine := &fakeAppEngine{}
		standalone := newStandaloneCR("standalone", 2, 2)
		info := &enterpriseApi.AppDeploymentInfo{AuxPhaseInfo: []enterpriseApi.PhaseInfo{{}}}
		appCtx := &enterpriseApi.AppDeploymentContext{AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{}}

		if waiting := r.isReplicaScaling(context.Background(), testLogger(), app, standalone, engine, appCtx, info); waiting {
			t.Error("expected scale-up completion to proceed, not wait")
		}
		if engine.updatePhaseInfoCalls != 1 || engine.setDeployStatusCalls != 1 {
			t.Errorf("expected engine to reset phase info once, got update=%d setStatus=%d", engine.updatePhaseInfoCalls, engine.setDeployStatusCalls)
		}
	})

	t.Run("scale down prunes stale aux phase info", func(t *testing.T) {
		engine := &fakeAppEngine{}
		standalone := newStandaloneCR("standalone", 1, 1)
		info := &enterpriseApi.AppDeploymentInfo{AuxPhaseInfo: []enterpriseApi.PhaseInfo{{}, {}}}
		appCtx := &enterpriseApi.AppDeploymentContext{AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{}}

		if waiting := r.isReplicaScaling(context.Background(), testLogger(), app, standalone, engine, appCtx, info); waiting {
			t.Error("scale-down should never report waiting")
		}
		if engine.prunePhaseInfoCalls != 1 {
			t.Errorf("expected PrunePhaseInfo to be called once, got %d", engine.prunePhaseInfoCalls)
		}
	})

	t.Run("no desired replicas is a no-op", func(t *testing.T) {
		engine := &fakeAppEngine{}
		standalone := newStandaloneCR("standalone", 0, 0)
		info := &enterpriseApi.AppDeploymentInfo{}
		appCtx := &enterpriseApi.AppDeploymentContext{}

		if waiting := r.isReplicaScaling(context.Background(), testLogger(), app, standalone, engine, appCtx, info); waiting {
			t.Error("expected no-op when desired replicas is zero")
		}
	})
}
