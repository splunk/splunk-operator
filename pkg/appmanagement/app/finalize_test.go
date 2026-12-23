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
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
)

func finalizerTestApp(name string) *appsv1alpha1.App {
	app := newTestApp(name, "1.0.0", "")
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	app.Status.InstalledVersion = "1.0.0"
	app.Status.AppDeploymentContext = newInstalledAppStatus(name, "sample-app")
	return app
}

func TestFinalizeAppSkipsCleanupWhenNotNeeded(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name    string
		app     *appsv1alpha1.App
		objects []client.Object
		reason  string
	}{
		{
			name: "unsupported target",
			app: func() *appsv1alpha1.App {
				app := finalizerTestApp("unsupported")
				app.Spec.TargetRef.Kind = "SearchHeadCluster"
				return app
			}(),
			reason: appsv1alpha1.ReasonUninstallSkipped,
		},
		{
			name:   "target already deleted",
			app:    finalizerTestApp("missing-target"),
			reason: appsv1alpha1.ReasonUninstallComplete,
		},
		{
			name: "no installed app record",
			app: func() *appsv1alpha1.App {
				app := finalizerTestApp("not-installed")
				app.Status.AppDeploymentContext = nil
				return app
			}(),
			objects: []client.Object{newStandaloneCR("standalone", 1, 1)},
			reason:  appsv1alpha1.ReasonUninstallComplete,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newAppReconciler(append([]client.Object{tt.app}, tt.objects...)...)
			recorder := record.NewFakeRecorder(2)
			r.Recorder = recorder

			done, result, err := r.finalizeApp(ctx, tt.app.DeepCopy(), testLogger())
			if err != nil || !done || result.RequeueAfter != 0 {
				t.Fatalf("finalizeApp = (%v, %+v, %v), want completed without requeue", done, result, err)
			}
			updated := getApp(t, r, tt.app.Name)
			condition := condition(updated, appsv1alpha1.AppConditionTerminating)
			if condition == nil || condition.Reason != tt.reason || condition.Status != metav1.ConditionTrue {
				t.Fatalf("terminating condition = %+v, want reason %q", condition, tt.reason)
			}
			select {
			case event := <-recorder.Events:
				if !strings.Contains(event, tt.reason) {
					t.Errorf("event %q does not contain reason %q", event, tt.reason)
				}
			default:
				t.Errorf("expected deletion event with reason %q", tt.reason)
			}
		})
	}
}

func TestFinalizeAppUninstallsInstalledApp(t *testing.T) {
	app := finalizerTestApp("installed")
	sts, pod := newReadyStandalonePod("standalone")
	r := newAppReconciler(app, newStandaloneCR("standalone", 1, 1), sts, pod)
	podExec := &fakePodExecClient{installed: true}
	withPodExecClient(t, podExec)
	recorder := record.NewFakeRecorder(2)
	r.Recorder = recorder

	done, result, err := r.finalizeApp(context.Background(), app.DeepCopy(), testLogger())
	if err != nil || !done || result.RequeueAfter != 0 {
		t.Fatalf("finalizeApp = (%v, %+v, %v), want completed without requeue", done, result, err)
	}
	if podExec.calls != 2 || podExec.targetPodName != pod.Name {
		t.Errorf("pod exec calls/name = %d/%q, want 2/%q", podExec.calls, podExec.targetPodName, pod.Name)
	}
	updated := getApp(t, r, app.Name)
	condition := condition(updated, appsv1alpha1.AppConditionTerminating)
	if condition == nil || condition.Reason != appsv1alpha1.ReasonUninstallComplete {
		t.Fatalf("terminating condition = %+v, want uninstall complete", condition)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, appsv1alpha1.ReasonUninstallComplete) {
			t.Errorf("completion event = %q", event)
		}
	default:
		t.Error("expected completion event")
	}
}

func TestFinalizeAppDoesNotUninstallAbsentApp(t *testing.T) {
	app := finalizerTestApp("absent")
	sts, pod := newReadyStandalonePod("standalone")
	r := newAppReconciler(app, newStandaloneCR("standalone", 1, 1), sts, pod)
	podExec := &fakePodExecClient{installed: false}
	withPodExecClient(t, podExec)

	done, result, err := r.finalizeApp(context.Background(), app.DeepCopy(), testLogger())
	if err != nil || !done || result.RequeueAfter != 0 {
		t.Fatalf("finalizeApp = (%v, %+v, %v), want completed", done, result, err)
	}
	if podExec.calls != 1 {
		t.Errorf("pod exec calls = %d, want one installed-state check and no uninstall", podExec.calls)
	}
}

func TestFinalizeAppRetriesForMissingPod(t *testing.T) {
	app := finalizerTestApp("waiting")
	sts, _ := newReadyStandalonePod("standalone")
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	r := newAppReconciler(app, newStandaloneCR("standalone", 1, 0), sts)
	r.nowFn = func() time.Time { return fixedNow }

	done, result, err := r.finalizeApp(context.Background(), app.DeepCopy(), testLogger())
	if err != nil || done || result.RequeueAfter != uninstallRetryBackoffBase {
		t.Fatalf("finalizeApp = (%v, %+v, %v), want first retry after %v", done, result, err, uninstallRetryBackoffBase)
	}
	updated := getApp(t, r, app.Name)
	if got := updated.Annotations[appsv1alpha1.AppUninstallRetryCountAnnotation]; got != "2" {
		t.Errorf("remaining retry count = %q, want 2", got)
	}
	next, err := getUninstallNextRetryAt(updated)
	if err != nil || next == nil || !next.Equal(fixedNow.Add(uninstallRetryBackoffBase)) {
		t.Errorf("next retry = %v, %v", next, err)
	}
	condition := condition(updated, appsv1alpha1.AppConditionTerminating)
	if condition == nil || condition.Reason != appsv1alpha1.ReasonUninstallWaitingForPods {
		t.Errorf("terminating condition = %+v, want waiting for pods", condition)
	}
}

func TestFinalizeAppWaitsForRetryWindow(t *testing.T) {
	app := finalizerTestApp("retry-window")
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ensureUninstallRetryStateAnnotations(app, 2, ptrTime(now.Add(time.Minute)))
	r := newAppReconciler(app, newStandaloneCR("standalone", 1, 1))
	r.nowFn = func() time.Time { return now }
	withPodExecClient(t, &fakePodExecClient{installed: true})

	done, result, err := r.finalizeApp(context.Background(), app.DeepCopy(), testLogger())
	if err != nil || done || result.RequeueAfter != time.Minute {
		t.Errorf("finalizeApp = (%v, %+v, %v), want requeue after one minute", done, result, err)
	}
}

func TestFinalizeAppRetriesPodExecFailure(t *testing.T) {
	app := finalizerTestApp("exec-failure")
	sts, pod := newReadyStandalonePod("standalone")
	r := newAppReconciler(app, newStandaloneCR("standalone", 1, 1), sts, pod)
	r.nowFn = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) }
	withPodExecClient(t, &fakePodExecClient{runErr: errors.New("pod exec failed")})

	done, result, err := r.finalizeApp(context.Background(), app.DeepCopy(), testLogger())
	if err != nil || done || result.RequeueAfter != uninstallRetryBackoffBase {
		t.Fatalf("finalizeApp = (%v, %+v, %v), want retry after %v", done, result, err, uninstallRetryBackoffBase)
	}
	updated := getApp(t, r, app.Name)
	if got := condition(updated, appsv1alpha1.AppConditionTerminating); got == nil || got.Reason != appsv1alpha1.ReasonUninstallRetrying {
		t.Errorf("terminating condition = %+v, want retrying", got)
	}
}

func TestRetryOrForceDeletionExhaustsBudget(t *testing.T) {
	app := finalizerTestApp("exhausted")
	ensureUninstallRetryStateAnnotations(app, 1, nil)
	r := newAppReconciler(app)

	done, result, err := r.retryOrForceDeletion(
		context.Background(), app.DeepCopy(), testLogger(),
		appsv1alpha1.ReasonUninstallRetrying,
		"retry uninstall",
		"force deletion",
	)
	if err != nil || !done || result.RequeueAfter != 0 {
		t.Fatalf("retryOrForceDeletion = (%v, %+v, %v), want terminal completion", done, result, err)
	}
	updated := getApp(t, r, app.Name)
	got := condition(updated, appsv1alpha1.AppConditionTerminating)
	if got == nil || got.Reason != appsv1alpha1.ReasonUninstallForced || !strings.Contains(got.Message, "force deletion") {
		t.Errorf("terminating condition = %+v, want forced deletion", got)
	}
}

func TestResolveStandalonePodNamesMissingAndInvalidStatefulSet(t *testing.T) {
	ctx := context.Background()
	app := newTestApp("pod-discovery", "1.0.0", "")
	client := newAppReconciler().Client
	if pods, missing, err := resolveStandalonePodNames(ctx, client, app); err != nil || pods != nil || missing != nil {
		t.Fatalf("missing StatefulSet = %v, %v, %v; want no work and no error", pods, missing, err)
	}

	sts, _ := newReadyStandalonePod("standalone")
	sts.Spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Invalid"}}}
	r := newAppReconciler(sts)
	if _, _, err := resolveStandalonePodNames(ctx, r.Client, app); err == nil {
		t.Error("expected invalid StatefulSet selector to fail")
	}
}

func TestResolveStandalonePodNamesRejectsInvalidOrdinal(t *testing.T) {
	app := newTestApp("pod-ordinal", "1.0.0", "")
	sts, pod := newReadyStandalonePod("standalone")
	pod.Labels[appsv1.PodIndexLabel] = "not-an-integer"
	r := newAppReconciler(sts, pod)
	if _, _, err := resolveStandalonePodNames(context.Background(), r.Client, app); err == nil {
		t.Error("expected invalid pod ordinal to fail")
	}
}

func TestResolveStandalonePodNamesMissingOrdinalSuffix(t *testing.T) {
	app := newTestApp("pod-suffix", "1.0.0", "")
	sts, pod := newReadyStandalonePod("standalone")
	pod.Name = "nosuffix"
	pod.Labels = map[string]string{"app": "standalone"}
	r := newAppReconciler(sts, pod)
	if _, _, err := resolveStandalonePodNames(context.Background(), r.Client, app); err == nil {
		t.Error("expected malformed pod name to fail")
	}
}

func TestGetInstalledAppTopFolder(t *testing.T) {
	for _, tt := range []struct {
		name string
		ctx  *enterpriseApi.AppDeploymentContext
		want string
		ok   bool
	}{
		{name: "missing context"},
		{name: "missing app", ctx: &enterpriseApi.AppDeploymentContext{}},
		{name: "empty deployment list", ctx: &enterpriseApi.AppDeploymentContext{AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{"app": {}}}},
		{name: "empty folder", ctx: newInstalledAppStatus("app", ""), ok: false},
		{name: "folder found", ctx: newInstalledAppStatus("app", "sample-app"), want: "sample-app", ok: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp("app", "1.0.0", "")
			app.Status.AppDeploymentContext = tt.ctx
			got, ok := (&Reconciler{}).getInstalledAppTopFolder(app)
			if got != tt.want || ok != tt.ok {
				t.Errorf("getInstalledAppTopFolder = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestRemoveAppFinalizer(t *testing.T) {
	app := finalizerTestApp("remove-finalizer")
	r := newAppReconciler(app)
	if err := r.removeAppFinalizer(context.Background(), app, testLogger()); err != nil {
		t.Fatalf("removeAppFinalizer: %v", err)
	}
	updated := getApp(t, r, app.Name)
	for _, finalizer := range updated.Finalizers {
		if finalizer == appsv1alpha1.AppFinalizer {
			t.Error("App cleanup finalizer remains after successful removal")
		}
	}
}

type conflictOnceClient struct {
	client.Client
	conflictsRemaining int
}

func (c *conflictOnceClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.conflictsRemaining > 0 {
		c.conflictsRemaining--
		return apierrors.NewConflict(schema.GroupResource{Resource: "apps"}, obj.GetName(), errors.New("stale resource version"))
	}
	return c.Client.Update(ctx, obj, opts...)
}

func TestRemoveAppFinalizerRetriesConflict(t *testing.T) {
	app := finalizerTestApp("conflicting-finalizer")
	r := newAppReconciler(app)
	baseClient := r.Client
	r.Client = &conflictOnceClient{Client: baseClient, conflictsRemaining: 1}
	if err := r.removeAppFinalizer(context.Background(), app, testLogger()); err != nil {
		t.Fatalf("removeAppFinalizer after conflict: %v", err)
	}
	updated := getApp(t, r, app.Name)
	for _, finalizer := range updated.Finalizers {
		if finalizer == appsv1alpha1.AppFinalizer {
			t.Error("App cleanup finalizer remains after conflict retry")
		}
	}
}

func TestUpdateAppWithConflictRetryTreatsNotFoundAsSuccess(t *testing.T) {
	app := finalizerTestApp("already-removed")
	r := newAppReconciler(app)
	err := r.updateAppWithConflictRetry(
		context.Background(), app, testLogger(), "test update",
		func(*appsv1alpha1.App) bool { return true },
		func(context.Context, *appsv1alpha1.App) error {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "apps"}, app.Name)
		},
	)
	if err != nil {
		t.Errorf("NotFound should be treated as completed deletion: %v", err)
	}
}

func TestUninstallHelpersHandleMissingAndFailedCommands(t *testing.T) {
	ctx := context.Background()
	missing := &fakePodExecClient{installed: false}
	installed, err := isAppInstalledOnPod(ctx, missing, "sample-app")
	if err != nil || installed {
		t.Errorf("missing app check = (%v, %v), want absent without error", installed, err)
	}

	failedCheck := &fakePodExecClient{runErr: errors.New("stream error")}
	if _, err := isAppInstalledOnPod(ctx, failedCheck, "sample-app"); err == nil {
		t.Error("expected app status command failure to be returned")
	}
	if err := uninstallAppFromPod(ctx, failedCheck, "sample-app"); err == nil {
		t.Error("expected uninstall command failure to be returned")
	}
}

func TestUninstallAppFromPodQuotesMountedPassword(t *testing.T) {
	ctx := context.Background()
	podExec := &fakePodExecClient{installed: true}
	if err := uninstallAppFromPod(ctx, podExec, "sample app"); err != nil {
		t.Fatalf("uninstallAppFromPod returned error: %v", err)
	}
	want := `/opt/splunk/bin/splunk remove app 'sample app' -auth "admin:$(cat /mnt/splunk-secrets/password)"`
	if len(podExec.commands) != 1 || podExec.commands[0] != want {
		t.Errorf("uninstall command = %v, want [%q]", podExec.commands, want)
	}
}

func TestGetPendingUninstallRetryDelay(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	r := &Reconciler{nowFn: func() time.Time { return now }}
	t.Run("not scheduled", func(t *testing.T) {
		if got := r.getPendingUninstallRetryDelay(context.Background(), newTestApp("none", "1.0.0", ""), testLogger()); got != 0 {
			t.Errorf("delay = %v, want zero", got)
		}
	})
	t.Run("scheduled", func(t *testing.T) {
		app := newTestApp("scheduled", "1.0.0", "")
		ensureUninstallRetryStateAnnotations(app, 1, ptrTime(now.Add(30*time.Second)))
		if got := r.getPendingUninstallRetryDelay(context.Background(), app, testLogger()); got != 30*time.Second {
			t.Errorf("delay = %v, want 30 seconds", got)
		}
	})
	t.Run("invalid annotations", func(t *testing.T) {
		app := newTestApp("invalid", "1.0.0", "")
		app.Annotations = map[string]string{appsv1alpha1.AppUninstallRetryCountAnnotation: "invalid"}
		if got := r.getPendingUninstallRetryDelay(context.Background(), app, testLogger()); got != 0 {
			t.Errorf("delay = %v, want zero", got)
		}
	})
	t.Run("invalid retry timestamp", func(t *testing.T) {
		app := newTestApp("invalid-time", "1.0.0", "")
		app.Annotations = map[string]string{
			appsv1alpha1.AppUninstallRetryCountAnnotation:  "2",
			appsv1alpha1.AppUninstallNextRetryAtAnnotation: "not-a-timestamp",
		}
		if got := r.getPendingUninstallRetryDelay(context.Background(), app, testLogger()); got != 0 {
			t.Errorf("delay = %v, want zero", got)
		}
	})
	t.Run("retry window expired", func(t *testing.T) {
		app := newTestApp("expired", "1.0.0", "")
		ensureUninstallRetryStateAnnotations(app, 1, ptrTime(now.Add(-time.Second)))
		if got := r.getPendingUninstallRetryDelay(context.Background(), app, testLogger()); got != 0 {
			t.Errorf("delay = %v, want zero", got)
		}
	})
}

func TestResolveStandalonePodNamesIgnoresTerminatingPods(t *testing.T) {
	app := newTestApp("terminating", "1.0.0", "")
	sts, pod := newReadyStandalonePod("standalone")
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.Finalizers = []string{"hold-for-test"}
	r := newAppReconciler(sts, pod)
	pods, missing, err := resolveStandalonePodNames(context.Background(), r.Client, app)
	if err != nil || len(pods) != 0 || len(missing) != 1 {
		t.Errorf("resolveStandalonePodNames = (%v, %v, %v), want no active pod and one missing", pods, missing, err)
	}
}

func deletingTestApp(name string) *appsv1alpha1.App {
	app := newTestApp(name, "1.0.0", "")
	now := metav1.Now()
	app.DeletionTimestamp = &now
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	return app
}

func TestFinalizeApp_UnsupportedTargetKindRemovesFinalizer(t *testing.T) {
	app := deletingTestApp("delete-non-standalone")
	app.Spec.TargetRef.Kind = "SearchHeadCluster"
	r := newAppReconciler(app)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	if err := r.Get(context.Background(), types.NamespacedName{Name: app.Name, Namespace: "default"}, &appsv1alpha1.App{}); err == nil {
		t.Error("expected the App to be removed once the finalizer completed")
	}
}

func TestFinalizeApp_MissingTargetRemovesFinalizer(t *testing.T) {
	app := deletingTestApp("delete-missing-target")
	r := newAppReconciler(app)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	if err := r.Get(context.Background(), types.NamespacedName{Name: app.Name, Namespace: "default"}, &appsv1alpha1.App{}); err == nil {
		t.Error("expected the App to be removed once the finalizer completed")
	}
}

func TestFinalizeApp_NoInstalledRecordRemovesFinalizer(t *testing.T) {
	app := deletingTestApp("delete-no-record")
	standalone := newStandaloneCR("standalone", 1, 1)
	r := newAppReconciler(app, standalone)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	if err := r.Get(context.Background(), types.NamespacedName{Name: app.Name, Namespace: "default"}, &appsv1alpha1.App{}); err == nil {
		t.Error("expected the App to be removed once the finalizer completed")
	}
}

func TestFinalizeApp_UninstallsFromReadyPods(t *testing.T) {
	app := deletingTestApp("delete-success")
	app.Status.AppDeploymentContext = newInstalledAppStatus(app.Name, "sample-app")
	standalone := newStandaloneCR("standalone", 1, 1)
	sts, pod := newReadyStandalonePod("standalone")
	r := newAppReconciler(app, standalone, sts, pod)

	spy := &fakePodExecClient{installed: true}
	withPodExecClient(t, spy)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	if spy.calls != 2 { // one status check + one uninstall, no redundant exec calls
		t.Errorf("exec calls = %d, want 2", spy.calls)
	}

	if err := r.Get(context.Background(), types.NamespacedName{Name: app.Name, Namespace: "default"}, &appsv1alpha1.App{}); err == nil {
		t.Error("expected the App to be removed once the finalizer completed")
	}
}

func TestFinalizeApp_WaitsForRetryWindowWithoutTouchingPods(t *testing.T) {
	app := deletingTestApp("delete-retry-window")
	app.Status.AppDeploymentContext = newInstalledAppStatus(app.Name, "sample-app")
	fixedNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ensureUninstallRetryStateAnnotations(app, 2, ptrTime(fixedNow.Add(time.Hour)))
	standalone := newStandaloneCR("standalone", 1, 1)
	r := newAppReconciler(app, standalone)
	r.nowFn = func() time.Time { return fixedNow }

	spy := &fakePodExecClient{installed: true}
	withPodExecClient(t, spy)

	result, err := r.Reconcile(context.Background(), requestFor(app.Name))
	if err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want > 0", result.RequeueAfter)
	}
	if spy.calls != 0 {
		t.Errorf("exec calls = %d, want 0 (should not touch pods during the retry window)", spy.calls)
	}
}

func TestFinalizeApp_ForcesFinalizerRemovalOnceRetriesExhausted(t *testing.T) {
	app := deletingTestApp("delete-forced")
	app.Status.AppDeploymentContext = newInstalledAppStatus(app.Name, "sample-app")
	standalone := newStandaloneCR("standalone", 1, 1)
	sts, pod := newReadyStandalonePod("standalone")
	r := newAppReconciler(app, standalone, sts, pod)

	spy := &fakePodExecClient{installed: true, runErr: fmt.Errorf("exec failed")}
	withPodExecClient(t, spy)

	// Advance the clock past the largest possible backoff window
	// (uninstallRetryBackoffBase * uninstallInitialRetryCount) on every call
	// so the retry budget is exhausted quickly regardless of those constants.
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	step := uninstallRetryBackoffBase * time.Duration(uninstallInitialRetryCount+1)

	removed := false
	for i := 0; i <= uninstallInitialRetryCount; i++ {
		clock = clock.Add(step)
		r.nowFn = func() time.Time { return clock }

		if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
			t.Fatalf("Reconcile returned error: %v", err)
		}

		latest := &appsv1alpha1.App{}
		if getErr := r.Get(context.Background(), types.NamespacedName{Name: app.Name, Namespace: "default"}, latest); getErr != nil {
			removed = true
			break
		}
		app = latest
	}
	if !removed {
		t.Error("expected the App to be removed once uninstall retries were exhausted")
	}
}
