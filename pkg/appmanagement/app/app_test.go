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
	"strings"
	"testing"
	"time"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func foundationTestApp(name string, created int64) *appsv1alpha1.App {
	return &appsv1alpha1.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Unix(created, 0)),
		},
		Spec: appsv1alpha1.AppSpec{
			AppID: "sample",
			TargetRef: appsv1alpha1.AppTargetRef{
				Kind: "Standalone",
				Name: "target",
			},
		},
	}
}

func foundationTestReconciler(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&appsv1alpha1.App{}).
		WithObjects(objects...).
		WithInterceptorFuncs(funcs).
		Build()
	return &Reconciler{Client: c}
}

func TestFinishReconcilePersistsStatusBeforeReturning(t *testing.T) {
	reconcileErr, statusErr := errors.New("reconcile failed"), errors.New("status update failed")
	engineResult := &reconcile.Result{RequeueAfter: 17 * time.Second}
	tests := []struct {
		name       string
		err        error
		engine     *reconcile.Result
		updateErr  error
		wantResult reconcile.Result
		wantErr    error
	}{
		{name: "watch driven completion"},
		{name: "engine requests another pass", engine: engineResult, wantResult: *engineResult},
		{name: "reconcile error overrides engine result", err: reconcileErr, engine: engineResult, wantErr: reconcileErr},
		{name: "status failure overrides reconcile error", err: reconcileErr, updateErr: statusErr, wantErr: statusErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			app := foundationTestApp("app", 100)
			r := foundationTestReconciler(t, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, object client.Object, opts ...client.SubResourceUpdateOption) error {
					if tt.updateErr != nil {
						return tt.updateErr
					}
					return c.SubResource(resource).Update(ctx, object, opts...)
				},
			}, app)
			if err := r.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
				t.Fatal(err)
			}
			app.Status.InstalledVersion = "1.2.3"
			result, err := r.finishReconcile(ctx, slog.New(slog.DiscardHandler), app, tt.err, tt.engine)
			if result != tt.wantResult {
				t.Errorf("finishReconcile result = %+v, want %+v", result, tt.wantResult)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("finishReconcile error = %v, want %v", err, tt.wantErr)
			}
			stored := &appsv1alpha1.App{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(app), stored); err != nil {
				t.Fatal(err)
			}
			wantVersion := "1.2.3"
			if tt.updateErr != nil {
				wantVersion = ""
			}
			if stored.Status.InstalledVersion != wantVersion {
				t.Errorf("persisted installed version = %q, want %q", stored.Status.InstalledVersion, wantVersion)
			}
		})
	}
}

func TestFinishReconcilePreservesInstallRecordWhenDeletionRacesWithRun(t *testing.T) {
	ctx := context.Background()
	app := foundationTestApp("install-race", 100)
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	now := metav1.Now()
	app.DeletionTimestamp = &now
	firstStatusUpdate := true
	r := foundationTestReconciler(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, object client.Object, opts ...client.SubResourceUpdateOption) error {
			if firstStatusUpdate {
				firstStatusUpdate = false
				return apierrors.NewConflict(schema.GroupResource{Resource: "apps"}, object.GetName(), errors.New("App deleted during AppEngine Run"))
			}
			return c.SubResource(resource).Update(ctx, object, opts...)
		},
	}, app)

	// The reconciler's in-memory object predates deletion, while the API object
	// now has a deletion timestamp and a newer resourceVersion.
	stale := app.DeepCopy()
	stale.DeletionTimestamp = nil
	stale.ResourceVersion = "1"
	stale.Status.AppDeploymentContext = newInstalledAppStatus(stale.Name, "installed-folder")
	result, err := r.finishReconcile(ctx, slog.New(slog.DiscardHandler), stale, nil, nil)
	if err != nil {
		t.Fatalf("finishReconcile() returned error after preserving deletion-raced status: %v", err)
	}
	if !result.Requeue {
		t.Errorf("finishReconcile() result = %+v, want requeue to run finalization", result)
	}

	stored := &appsv1alpha1.App{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(stale), stored); err != nil {
		t.Fatal(err)
	}
	if stored.DeletionTimestamp.IsZero() {
		t.Fatal("App deletion timestamp was not preserved")
	}
	if len(stored.Finalizers) == 0 {
		t.Fatal("App finalizer was removed before cleanup")
	}
	if got, ok := r.getInstalledAppTopFolder(stored); !ok || got != "installed-folder" {
		t.Errorf("installed app record after deletion race = (%q, %t), want (installed-folder, true)", got, ok)
	}
}

func TestFindConflictingAppPrecedence(t *testing.T) {
	tests := []struct {
		name   string
		change func(*appsv1alpha1.App)
		want   string
	}{
		{
			name:   "older App takes precedence",
			change: func(a *appsv1alpha1.App) { a.CreationTimestamp = metav1.NewTime(time.Unix(50, 0)) },
			want:   "a-peer",
		},
		{
			name:   "newer App cannot displace an existing App",
			change: func(a *appsv1alpha1.App) { a.CreationTimestamp = metav1.NewTime(time.Unix(150, 0)) },
		},
		{name: "equal timestamps prefer smaller name", change: func(a *appsv1alpha1.App) {}, want: "a-peer"},
		{name: "equal timestamps reject larger name", change: func(a *appsv1alpha1.App) { a.Name = "z-peer" }},
		{name: "different App ID", change: func(a *appsv1alpha1.App) { a.Spec.AppID = "another" }},
		{name: "different target", change: func(a *appsv1alpha1.App) { a.Spec.TargetRef.Name = "another" }},
		{name: "different namespace", change: func(a *appsv1alpha1.App) { a.Namespace = "another" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := foundationTestApp("m-current", 100)
			peer := foundationTestApp("a-peer", 100)
			tt.change(peer)
			r := foundationTestReconciler(t, interceptor.Funcs{}, app, peer)
			got, err := r.findConflictingApp(context.Background(), app)
			if err != nil || got != tt.want {
				t.Errorf("conflicting App = %q, error = %v, want %q", got, err, tt.want)
			}
		})
	}
	listErr := errors.New("list forbidden")
	r := foundationTestReconciler(t, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return listErr
		},
	})
	if _, err := r.findConflictingApp(context.Background(), foundationTestApp("app", 100)); !errors.Is(err, listErr) {
		t.Errorf("findConflictingApp error = %v, want wrapped list error", err)
	}
}

func TestFindConflictingAppPreservesActiveInstallationClaim(t *testing.T) {
	newApp := func(name string) *appsv1alpha1.App {
		app := foundationTestApp(name, 100)
		app.Spec.AppID = "shared-app"
		return app
	}

	t.Run("active owner beats name tie-break for unclaimed app", func(t *testing.T) {
		current := newApp("a-new")
		owner := newApp("z-owner")
		owner.Status.AppDeploymentContext = &enterpriseApi.AppDeploymentContext{IsDeploymentInProgress: true}
		r := foundationTestReconciler(t, interceptor.Funcs{}, current, owner)

		got, err := r.findConflictingApp(context.Background(), current)
		if err != nil || got != owner.Name {
			t.Errorf("findConflictingApp() = %q, %v; want active owner %q", got, err, owner.Name)
		}
	})

	t.Run("unclaimed app cannot displace active owner by creation order", func(t *testing.T) {
		owner := newApp("z-owner")
		owner.CreationTimestamp = metav1.NewTime(time.Unix(200, 0))
		owner.Status.AppDeploymentContext = &enterpriseApi.AppDeploymentContext{IsDeploymentInProgress: true}
		current := newApp("a-new")
		current.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
		r := foundationTestReconciler(t, interceptor.Funcs{}, current, owner)

		got, err := r.findConflictingApp(context.Background(), owner)
		if err != nil || got != "" {
			t.Errorf("findConflictingApp() for active owner = %q, %v; want no conflict", got, err)
		}
	})
}

func TestReconcileDoesNotRunEngineWhenInstallationClaimCannotBePersisted(t *testing.T) {
	ctx := context.Background()
	statusErr := errors.New("status write conflict")
	app := newTestApp("claim-write-fails", "1.0.0", "")
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	appSource := newReadyAppSource("source")
	standalone := newStandaloneCR("standalone", 1, 1)
	testScheme := runtime.NewScheme()
	if err := appsv1alpha1.AddToScheme(testScheme); err != nil {
		t.Fatalf("add Apps API scheme: %v", err)
	}
	if err := enterpriseApi.AddToScheme(testScheme); err != nil {
		t.Fatalf("add Enterprise API scheme: %v", err)
	}
	shouldFailClaimWrite := true
	c := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(&appsv1alpha1.App{}).
		WithObjects(app, appSource, standalone).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, object client.Object, opts ...client.SubResourceUpdateOption) error {
				updatedApp, ok := object.(*appsv1alpha1.App)
				if resource == "status" && ok && updatedApp.Status.AppDeploymentContext != nil && shouldFailClaimWrite {
					shouldFailClaimWrite = false
					return statusErr
				}
				return c.SubResource(resource).Update(ctx, object, opts...)
			},
		}).
		Build()
	engine := &fakeAppEngine{}
	r := &Reconciler{
		Client:          c,
		Engine:          engine,
		ProviderFactory: &fakeFactory{provider: &fakeProvider{artifact: &appsv1alpha1.ResolvedArtifact{Name: "sample-app.tgz", ETag: "etag", Size: 42}}},
	}

	if _, err := r.Reconcile(ctx, requestFor(app.Name)); !errors.Is(err, statusErr) {
		t.Fatalf("Reconcile() error = %v, want installation-claim status error", err)
	}
	if engine.runCalls != 0 {
		t.Errorf("AppEngine.Run() called %d times without a persisted installation claim, want 0", engine.runCalls)
	}
}

func newVerifiedInstallTestReconciler(t *testing.T, name string) (*Reconciler, *appsv1alpha1.App) {
	t.Helper()
	app := newTestApp(name, "1.0.0", "")
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	sts, pod := newReadyStandalonePod("standalone")
	r := newAppReconciler(app, newReadyAppSource("source"), newStandaloneCR("standalone", 1, 1), sts, pod)
	r.DownloadRoot = t.TempDir()
	payload := buildTestAppPackage(t, "[id]\nname = sample-app\nversion = 1.0.0\n")
	r.ProviderFactory = &fakeFactory{provider: &fakeProvider{
		artifact: &appsv1alpha1.ResolvedArtifact{Name: "package.tgz", ETag: "etag", Size: int64(len(payload))},
		payload:  payload,
	}}
	return r, app
}

func TestReconcileDoesNotInstallWhenVerifiedFolderCannotBePersisted(t *testing.T) {
	r, app := newVerifiedInstallTestReconciler(t, "verified-folder-write-fails")
	statusErr := errors.New("verified folder status write failed")
	failWrite := true
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, object client.Object, opts ...client.SubResourceUpdateOption) error {
			current := object.(*appsv1alpha1.App)
			if failWrite && meta.IsStatusConditionTrue(current.Status.Conditions, appsv1alpha1.AppConditionPackageVerified) {
				failWrite = false
				return statusErr
			}
			return c.SubResource(resource).Update(ctx, object, opts...)
		},
	})
	engine := &fakeAppEngine{}
	r.Engine = engine
	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); !errors.Is(err, statusErr) {
		t.Errorf("Reconcile error = %v, want verified-folder persistence error", err)
	}
	if engine.runCalls != 0 {
		t.Errorf("AppEngine.Run called %d times without a persisted folder, want 0", engine.runCalls)
	}
}

func TestReconcilePreservesCleanupFolderAcrossRestartDuringInstall(t *testing.T) {
	ctx := context.Background()
	r, app := newVerifiedInstallTestReconciler(t, "restart-during-install")
	crash := errors.New("operator restarted after installing on a pod")
	podExec := &fakePodExecClient{}
	withPodExecClient(t, podExec)
	r.Engine = &fakeAppEngine{onRun: func() {
		podExec.installed = true
		panic(crash)
	}}
	func() {
		defer func() {
			if recovered := recover(); recovered != crash {
				t.Fatalf("recovered %v, want simulated operator restart", recovered)
			}
		}()
		_, _ = r.Reconcile(ctx, requestFor(app.Name))
		t.Error("expected simulated operator restart inside AppEngine.Run")
	}()

	// A fresh reconciler has only the status persisted before Run started.
	restarted := &Reconciler{Client: r.Client}
	stored := getApp(t, restarted, app.Name)
	if folder, found := restarted.getInstalledAppTopFolder(stored); !found || folder != "sample-app" {
		t.Errorf("persisted cleanup folder = (%q, %t), want sample-app", folder, found)
	}
	if err := restarted.Delete(ctx, stored); err != nil {
		t.Fatalf("delete App after restart: %v", err)
	}
	if _, err := restarted.Reconcile(ctx, requestFor(app.Name)); err != nil {
		t.Errorf("finalization after restart: %v", err)
	}
	if podExec.calls != 2 {
		t.Errorf("pod exec calls = %d, want installed-app check and uninstall", podExec.calls)
	}
	if len(podExec.commands) != 2 || !strings.Contains(podExec.commands[1], "remove app 'sample-app'") {
		t.Errorf("pod commands = %v, want uninstall of persisted folder", podExec.commands)
	}
	if err := restarted.Get(ctx, client.ObjectKeyFromObject(app), &appsv1alpha1.App{}); !apierrors.IsNotFound(err) {
		t.Errorf("Get after cleanup = %v, want App removed after uninstall", err)
	}
}

func TestMarkDuplicateAppPreservesAnnotations(t *testing.T) {
	tests := []struct {
		name      string
		annotated bool
	}{
		{name: "no annotations"},
		{name: "preserves existing annotations", annotated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := foundationTestApp("duplicate", 100)
			if tt.annotated {
				app.Annotations = map[string]string{"keep": "value"}
			}
			r := foundationTestReconciler(t, interceptor.Funcs{}, app)
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(app), app); err != nil {
				t.Fatal(err)
			}
			if err := r.markDuplicateApp(context.Background(), app, "original"); err != nil {
				t.Fatalf("markDuplicateApp: %v", err)
			}
			stored := &appsv1alpha1.App{}
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(app), stored); err != nil {
				t.Fatal(err)
			}
			if got := stored.Annotations[appsv1alpha1.AppDuplicateOfAnnotation]; got != "original" {
				t.Errorf("duplicate annotation = %q, want original", got)
			}
			if tt.annotated && stored.Annotations["keep"] != "value" {
				t.Errorf("existing annotation was not preserved: %v", stored.Annotations)
			}
		})
	}
}

func TestAppConditionsAndEvents(t *testing.T) {
	app := foundationTestApp("app", 100)
	app.Generation = 7
	recorder := record.NewFakeRecorder(2)
	r := &Reconciler{Recorder: recorder}
	r.failConditionAndReady(app, appsv1alpha1.AppConditionSourceReady, "SourceUnavailable", "source is unavailable")
	for _, conditionType := range []string{appsv1alpha1.AppConditionSourceReady, appsv1alpha1.AppConditionReady} {
		condition := meta.FindStatusCondition(app.Status.Conditions, conditionType)
		if condition == nil || condition.Status != metav1.ConditionFalse || condition.ObservedGeneration != app.Generation || condition.Reason != "SourceUnavailable" || condition.Message != "source is unavailable" {
			t.Errorf("condition %s = %+v, want failure for current generation", conditionType, condition)
		}
	}
	r.setCondition(app, appsv1alpha1.AppConditionSourceReady, metav1.ConditionTrue, "SourceAvailable", "source recovered")
	if len(app.Status.Conditions) != 2 || !meta.IsStatusConditionTrue(app.Status.Conditions, appsv1alpha1.AppConditionSourceReady) {
		t.Error("updating source readiness should replace its condition without duplicating it")
	}
	r.normalEvent(context.Background(), app, "SourceAvailable", "source recovered")
	r.warningEvent(context.Background(), app, "SourceUnavailable", "source is unavailable")
	for _, prefix := range []string{"Normal SourceAvailable ", "Warning SourceUnavailable "} {
		select {
		case event := <-recorder.Events:
			if !strings.HasPrefix(event, prefix) {
				t.Errorf("event = %q, want prefix %q", event, prefix)
			}
		default:
			t.Errorf("missing event with prefix %q", prefix)
		}
	}
	// Event recording is optional for reconcilers used without a manager.
	(&Reconciler{}).normalEvent(context.Background(), app, "Ignored", "no recorder")
	(&Reconciler{}).warningEvent(context.Background(), app, "Ignored", "no recorder")
}

// TestFindConflictingApp guards the reconcile-time defense-in-depth
// duplicate check: it must stay silent when there's no real conflict, let
// an earlier-created App keep reconciling undisturbed, and name the
// conflicting App only for the side that should defer.
func TestFindConflictingApp(t *testing.T) {
	newApp := func(name string, created time.Time, appID, targetKind, targetName string) *appsv1alpha1.App {
		return &appsv1alpha1.App{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "default",
				CreationTimestamp: metav1.NewTime(created),
			},
			Spec: appsv1alpha1.AppSpec{
				AppID:     appID,
				TargetRef: appsv1alpha1.AppTargetRef{Kind: targetKind, Name: targetName},
			},
		}
	}

	t0 := time.Unix(1000, 0)
	t1 := time.Unix(2000, 0)

	t.Run("no conflict", func(t *testing.T) {
		this := newApp("this-app", t1, "sample-app", "Standalone", "standalone")
		other := newApp("other-app", t0, "different-app", "Standalone", "standalone")

		r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(newAppTestScheme(t)).WithObjects(this, other).Build()}

		got, err := r.findConflictingApp(context.Background(), this)
		if err != nil {
			t.Errorf("findConflictingApp returned error: %v", err)
		}
		if got != "" {
			t.Errorf("findConflictingApp = %q, want no conflict", got)
		}
	})

	t.Run("this App was created first, keeps reconciling undisturbed", func(t *testing.T) {
		this := newApp("this-app", t0, "sample-app", "Standalone", "standalone")
		other := newApp("other-app", t1, "sample-app", "Standalone", "standalone")

		r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(newAppTestScheme(t)).WithObjects(this, other).Build()}

		got, err := r.findConflictingApp(context.Background(), this)
		if err != nil {
			t.Errorf("findConflictingApp returned error: %v", err)
		}
		if got != "" {
			t.Errorf("findConflictingApp = %q, want the earlier-created App to be unaffected", got)
		}
	})

	t.Run("this App was created later, defers to the conflicting App", func(t *testing.T) {
		this := newApp("this-app", t1, "sample-app", "Standalone", "standalone")
		other := newApp("other-app", t0, "sample-app", "Standalone", "standalone")

		r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(newAppTestScheme(t)).WithObjects(this, other).Build()}

		got, err := r.findConflictingApp(context.Background(), this)
		if err != nil {
			t.Errorf("findConflictingApp returned error: %v", err)
		}
		if got != "other-app" {
			t.Errorf("findConflictingApp = %q, want %q", got, "other-app")
		}
	})

	t.Run("tie on timestamp breaks by name", func(t *testing.T) {
		this := newApp("z-app", t0, "sample-app", "Standalone", "standalone")
		other := newApp("a-app", t0, "sample-app", "Standalone", "standalone")

		r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(newAppTestScheme(t)).WithObjects(this, other).Build()}

		got, err := r.findConflictingApp(context.Background(), this)
		if err != nil {
			t.Errorf("findConflictingApp returned error: %v", err)
		}
		if got != "a-app" {
			t.Errorf("findConflictingApp = %q, want %q", got, "a-app")
		}
	})
}

// TestReconcile_BlocksOnDuplicateApp confirms Reconcile is actually wired to
// findConflictingApp, not just that the helper is correct in isolation: a
// later-created App with the same targetRef/appID as an existing one
// must come back Ready=False/DuplicateApp naming the conflict, without
// progressing into AppSource/target resolution, while the earlier-created
// App is left unaffected.
func TestReconcile_BlocksOnDuplicateApp(t *testing.T) {
	spec := appsv1alpha1.AppSpec{
		AppID:     "sample-app",
		Version:   "1.0.0",
		TargetRef: appsv1alpha1.AppTargetRef{Kind: "Standalone", Name: "standalone"},
		SourceRef: appsv1alpha1.AppSourceRef{Name: "source"},
		Package:   &appsv1alpha1.AppPackageSpec{Path: ptr.To("apps/sample.spl")},
	}

	winner := &appsv1alpha1.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "winner",
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Unix(1000, 0)),
			Finalizers:        []string{appsv1alpha1.AppFinalizer},
		},
		Spec: spec,
	}
	loser := &appsv1alpha1.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "loser",
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Unix(2000, 0)),
			Finalizers:        []string{appsv1alpha1.AppFinalizer},
		},
		Spec: spec,
	}

	testScheme := newAppTestScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(winner, loser).
		WithObjects(winner, loser).
		Build()
	reconciler := &Reconciler{Client: c}

	ctx := context.Background()
	if _, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: loser.Name, Namespace: loser.Namespace},
	}); err != nil {
		t.Errorf("Reconcile(loser) returned error: %v", err)
	}

	gotLoser := &appsv1alpha1.App{}
	if err := c.Get(ctx, types.NamespacedName{Name: loser.Name, Namespace: loser.Namespace}, gotLoser); err != nil {
		t.Errorf("Get(loser): %v", err)
	}
	cond := meta.FindStatusCondition(gotLoser.Status.Conditions, appsv1alpha1.AppConditionReady)
	if cond == nil {
		t.Fatal("loser has no Ready condition set")
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != appsv1alpha1.ReasonDuplicateApp {
		t.Errorf("loser Ready condition = %+v, want status=False reason=%s", cond, appsv1alpha1.ReasonDuplicateApp)
	}
	if !strings.Contains(cond.Message, "winner") {
		t.Errorf("loser Ready condition message = %q, want it to name the conflicting App %q", cond.Message, "winner")
	}
	if got := gotLoser.Annotations[appsv1alpha1.AppDuplicateOfAnnotation]; got != "winner" {
		t.Errorf("loser %s annotation = %q, want %q", appsv1alpha1.AppDuplicateOfAnnotation, got, "winner")
	}

	if _, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: winner.Name, Namespace: winner.Namespace},
	}); err != nil {
		t.Errorf("Reconcile(winner) returned error: %v", err)
	}

	gotWinner := &appsv1alpha1.App{}
	if err := c.Get(ctx, types.NamespacedName{Name: winner.Name, Namespace: winner.Namespace}, gotWinner); err != nil {
		t.Errorf("Get(winner): %v", err)
	}
	if winnerCond := meta.FindStatusCondition(gotWinner.Status.Conditions, appsv1alpha1.AppConditionReady); winnerCond != nil && winnerCond.Reason == appsv1alpha1.ReasonDuplicateApp {
		t.Errorf("winner was incorrectly blocked as a duplicate: %+v", winnerCond)
	}
}

// newDuplicatePair returns two Apps claiming the same targetRef and appID,
// with winner created first. winner has no finalizer so deleting it removes
// it from the fake client immediately.
func newDuplicatePair() (winner, loser *appsv1alpha1.App) {
	winner = newTestApp("winner", "1.0.0", "")
	winner.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
	loser = newTestApp("loser", "1.0.0", "")
	loser.CreationTimestamp = metav1.NewTime(time.Unix(2000, 0))
	loser.Finalizers = []string{appsv1alpha1.AppFinalizer}
	return winner, loser
}

func removeDuplicateOfAnnotation(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	app := getApp(t, r, name)
	delete(app.Annotations, appsv1alpha1.AppDuplicateOfAnnotation)
	if err := r.Update(context.Background(), app); err != nil {
		t.Fatalf("remove %s annotation from %s: %v", appsv1alpha1.AppDuplicateOfAnnotation, name, err)
	}
}

// TestReconcile_DuplicateBlockIsSticky verifies that a blocked App stays
// blocked after the App it duplicated is deleted, and is only re-evaluated
// once the duplicate-of annotation is removed.
func TestReconcile_DuplicateBlockIsSticky(t *testing.T) {
	winner, loser := newDuplicatePair()
	r := newAppReconciler(winner, loser)
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, requestFor(loser.Name)); err != nil {
		t.Fatalf("Reconcile(loser) returned error: %v", err)
	}
	if got := getApp(t, r, loser.Name).Annotations[appsv1alpha1.AppDuplicateOfAnnotation]; got != winner.Name {
		t.Fatalf("loser %s annotation = %q, want %q", appsv1alpha1.AppDuplicateOfAnnotation, got, winner.Name)
	}

	if err := r.Delete(ctx, winner); err != nil {
		t.Fatalf("Delete(winner): %v", err)
	}
	if _, err := r.Reconcile(ctx, requestFor(loser.Name)); err != nil {
		t.Fatalf("Reconcile(loser) after winner deletion returned error: %v", err)
	}
	blocked := getApp(t, r, loser.Name)
	if cond := condition(blocked, appsv1alpha1.AppConditionReady); cond == nil || cond.Reason != appsv1alpha1.ReasonDuplicateApp {
		t.Errorf("loser Ready condition after winner deletion = %+v, want reason %s", cond, appsv1alpha1.ReasonDuplicateApp)
	}
	if cond := condition(blocked, appsv1alpha1.AppConditionSourceReady); cond != nil {
		t.Errorf("loser progressed past the duplicate check after winner deletion: SourceReady = %+v", cond)
	}

	removeDuplicateOfAnnotation(t, r, loser.Name)
	if _, err := r.Reconcile(ctx, requestFor(loser.Name)); err != nil {
		t.Fatalf("Reconcile(loser) after annotation removal returned error: %v", err)
	}
	unblocked := getApp(t, r, loser.Name)
	if got, ok := unblocked.Annotations[appsv1alpha1.AppDuplicateOfAnnotation]; ok {
		t.Errorf("loser was re-marked as a duplicate of %q with no conflict remaining", got)
	}
	if cond := condition(unblocked, appsv1alpha1.AppConditionReady); cond != nil && cond.Reason == appsv1alpha1.ReasonDuplicateApp {
		t.Errorf("loser still blocked after annotation removal: %+v", cond)
	}
	if cond := condition(unblocked, appsv1alpha1.AppConditionSourceReady); cond == nil {
		t.Error("loser did not progress past the duplicate check after annotation removal")
	}
}

// TestReconcile_RemarksDuplicateWhileConflictRemains verifies that removing
// the duplicate-of annotation while the other App still exists blocks the
// App again.
func TestReconcile_RemarksDuplicateWhileConflictRemains(t *testing.T) {
	winner, loser := newDuplicatePair()
	r := newAppReconciler(winner, loser)
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, requestFor(loser.Name)); err != nil {
		t.Fatalf("Reconcile(loser) returned error: %v", err)
	}
	removeDuplicateOfAnnotation(t, r, loser.Name)
	if _, err := r.Reconcile(ctx, requestFor(loser.Name)); err != nil {
		t.Fatalf("Reconcile(loser) after annotation removal returned error: %v", err)
	}

	got := getApp(t, r, loser.Name)
	if v := got.Annotations[appsv1alpha1.AppDuplicateOfAnnotation]; v != winner.Name {
		t.Errorf("loser %s annotation = %q, want %q", appsv1alpha1.AppDuplicateOfAnnotation, v, winner.Name)
	}
	if cond := condition(got, appsv1alpha1.AppConditionReady); cond == nil || cond.Reason != appsv1alpha1.ReasonDuplicateApp {
		t.Errorf("loser Ready condition = %+v, want reason %s", cond, appsv1alpha1.ReasonDuplicateApp)
	}
}

func TestReconcile_AddsFinalizerAndRequeues(t *testing.T) {
	app := newTestApp("finalizer-app", "1.0.0", "")
	r := newAppReconciler(app)

	result, err := r.Reconcile(context.Background(), requestFor(app.Name))
	if err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	if result.IsZero() {
		t.Error("expected a requeue after adding the finalizer")
	}

	updated := getApp(t, r, app.Name)
	found := false
	for _, f := range updated.Finalizers {
		if f == appsv1alpha1.AppFinalizer {
			found = true
		}
	}
	if !found {
		t.Errorf("expected finalizer %q on App, got %v", appsv1alpha1.AppFinalizer, updated.Finalizers)
	}
}

func TestReconcile_IgnoresMissingApp(t *testing.T) {
	r := newAppReconciler()

	result, err := r.Reconcile(context.Background(), requestFor("missing"))
	if err != nil {
		t.Fatalf("Reconcile returned error for missing App: %v", err)
	}
	if !result.IsZero() {
		t.Errorf("Reconcile result = %+v, want zero result for missing App", result)
	}
}

func TestReconcile_PausedAppRequeuesWithoutResolvingSource(t *testing.T) {
	app := newTestApp("paused-app", "1.0.0", "")
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	app.Annotations = map[string]string{appsv1alpha1.AppPausedAnnotation: "true"}
	r := newAppReconciler(app)
	factory := &fakeFactory{}
	r.ProviderFactory = factory

	result, err := r.Reconcile(context.Background(), requestFor(app.Name))
	if err != nil {
		t.Fatalf("Reconcile returned error for paused App: %v", err)
	}
	if result.RequeueAfter != DefaultPauseRequeueDelay {
		t.Errorf("RequeueAfter = %s, want %s", result.RequeueAfter, DefaultPauseRequeueDelay)
	}
	if factory.newCalls != 0 {
		t.Errorf("provider factory called %d times for paused App, want 0", factory.newCalls)
	}
}

func TestReconcile_RunsEngineAfterPackageVerification(t *testing.T) {
	app := newTestApp("verified-app", "1.0.0", "")
	app.Finalizers = []string{appsv1alpha1.AppFinalizer}
	appSource := newReadyAppSource("source")
	standalone := newStandaloneCR("standalone", 1, 1)
	statefulSet, pod := newReadyStandalonePod("standalone")
	payload := buildTestAppPackage(t, "[id]\nname = sample-app\nversion = 1.0.0\n")
	provider := &fakeProvider{
		artifact: &appsv1alpha1.ResolvedArtifact{Name: "sample-app.tgz", ETag: "etag-1", Size: int64(len(payload))},
		payload:  payload,
	}
	engine := &fakeAppEngine{}
	r := newAppReconciler(app, appSource, standalone, statefulSet, pod)
	r.DownloadRoot = t.TempDir()
	r.ProviderFactory = &fakeFactory{provider: provider}
	r.Engine = engine

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	if engine.runCalls != 1 {
		t.Errorf("AppEngine.Run() called %d times, want 1", engine.runCalls)
	}
	if !provider.closed {
		t.Error("AppSource provider was not closed after package verification and installation")
	}
	updated := getApp(t, r, app.Name)
	if updated.Status.AppDeploymentContext == nil || !updated.Status.AppDeploymentContext.IsDeploymentInProgress {
		t.Errorf("AppDeploymentContext = %+v, want persisted active installation context", updated.Status.AppDeploymentContext)
	}
	verified := condition(updated, appsv1alpha1.AppConditionPackageVerified)
	if verified == nil || verified.Status != metav1.ConditionTrue {
		t.Errorf("PackageVerified condition = %+v, want True", verified)
	}
}

func TestReconcile_SourceReadyFalseWhenAppSourceMissing(t *testing.T) {
	app := newTestApp("missing-source", "1.0.0", "")
	r := newAppReconciler(app)
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	updated := getApp(t, r, app.Name)
	cond := condition(updated, appsv1alpha1.AppConditionSourceReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1alpha1.ReasonAppSourceNotFound {
		t.Errorf("SourceReady condition = %+v, want False/%s", cond, appsv1alpha1.ReasonAppSourceNotFound)
	}
	ready := condition(updated, appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != appsv1alpha1.ReasonAppSourceNotFound {
		t.Errorf("Ready condition = %+v, want False/%s", ready, appsv1alpha1.ReasonAppSourceNotFound)
	}
}

func TestReconcile_SourceReadyFalseWhenAppSourceNotReady(t *testing.T) {
	app := newTestApp("not-ready-source", "1.0.0", "")
	appSource := newReadyAppSource("source")
	meta.SetStatusCondition(&appSource.Status.Conditions, metav1.Condition{
		Type:   appsv1alpha1.AppSourceConditionReady,
		Status: metav1.ConditionFalse,
		Reason: "NotReady",
	})
	r := newAppReconciler(app, appSource)
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	cond := condition(getApp(t, r, app.Name), appsv1alpha1.AppConditionSourceReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1alpha1.ReasonAppSourceNotReady {
		t.Errorf("SourceReady condition = %+v, want False/%s", cond, appsv1alpha1.ReasonAppSourceNotReady)
	}
}

func TestReconcile_TargetReadyFalseWhenStandaloneMissing(t *testing.T) {
	app := newTestApp("missing-target", "1.0.0", "")
	appSource := newReadyAppSource("source")
	r := newAppReconciler(app, appSource)
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	updated := getApp(t, r, app.Name)
	cond := condition(updated, appsv1alpha1.AppConditionTargetReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1alpha1.ReasonTargetNotFound {
		t.Errorf("TargetReady condition = %+v, want False/%s", cond, appsv1alpha1.ReasonTargetNotFound)
	}
}

func TestReconcile_ReadyFalseWhenProviderTypeUnsupported(t *testing.T) {
	app := newTestApp("bad-provider", "1.0.0", "")
	appSource := newReadyAppSource("source")
	standalone := newStandaloneCR("standalone", 1, 1)
	r := newAppReconciler(app, appSource, standalone)
	r.ProviderFactory = &fakeFactory{newErr: fmt.Errorf("unsupported AppSource type")}
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	cond := condition(getApp(t, r, app.Name), appsv1alpha1.AppConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1alpha1.ReasonAppSourceTypeUnsupported {
		t.Errorf("Ready condition = %+v, want False/%s", cond, appsv1alpha1.ReasonAppSourceTypeUnsupported)
	}
}

func TestReconcile_ReadyFalseWhenArtifactNotFound(t *testing.T) {
	app := newTestApp("missing-artifact", "1.0.0", "")
	appSource := newReadyAppSource("source")
	standalone := newStandaloneCR("standalone", 1, 1)
	r := newAppReconciler(app, appSource, standalone)
	r.ProviderFactory = &fakeFactory{provider: &fakeProvider{resolveErr: fmt.Errorf("not found")}}
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	updated := getApp(t, r, app.Name)
	cond := condition(updated, appsv1alpha1.AppConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1alpha1.ReasonArtifactNotFound {
		t.Errorf("Ready condition = %+v, want False/%s", cond, appsv1alpha1.ReasonArtifactNotFound)
	}
	if updated.Status.ResolvedArtifact != nil {
		t.Errorf("ResolvedArtifact = %+v, want nil", updated.Status.ResolvedArtifact)
	}
}

func TestReconcile_SplunkbaseAllowsOmittedPackage(t *testing.T) {
	for _, tt := range []struct {
		name string
		pkg  *appsv1alpha1.AppPackageSpec
	}{
		{name: "omitted package"},
		{name: "omitted path", pkg: &appsv1alpha1.AppPackageSpec{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp("splunkbase-app", "1.0.0", "")
			app.Spec.Package = tt.pkg
			appSource := newReadyAppSource("source")
			appSource.Spec.Type = "splunkbase"
			r := newAppReconciler(app, appSource, newStandaloneCR("standalone", 1, 1))
			r.ProviderFactory = &fakeFactory{provider: &fakeProvider{resolveErr: fmt.Errorf("not found")}}
			addFinalizer(t, r, app.Name)
			if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
				t.Fatalf("Reconcile returned error: %v", err)
			}
			ready := condition(getApp(t, r, app.Name), appsv1alpha1.AppConditionReady)
			if ready == nil || ready.Reason != appsv1alpha1.ReasonArtifactNotFound {
				t.Errorf("Ready = %+v, want provider artifact lookup to run", ready)
			}
		})
	}
}

func TestReconcile_SkipsEngineRunWhenAlreadyInstalled(t *testing.T) {
	app := newTestApp("already-installed", "1.0.0", "")
	app.Status.InstalledVersion = "1.0.0"
	// AuxPhaseInfo matches the single ready replica so isReplicaScaling
	// doesn't treat this as a fresh scale-up.
	app.Status.AppDeploymentContext = newDeployedAppStatus(app.Name, "etag-1", enterpriseApi.DeployStatusComplete,
		[]enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}})
	appSource := newReadyAppSource("source")
	standalone := newStandaloneCR("standalone", 1, 1)
	r := newAppReconciler(app, appSource, standalone)
	r.ProviderFactory = &fakeFactory{provider: &fakeProvider{
		artifact: &appsv1alpha1.ResolvedArtifact{Name: "sample-app.tgz", ETag: "etag-1", Size: 42},
	}}
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	updated := getApp(t, r, app.Name)
	ready := condition(updated, appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != appsv1alpha1.ReasonAppInstalled {
		t.Errorf("Ready condition = %+v, want True/%s", ready, appsv1alpha1.ReasonAppInstalled)
	}
}

func TestReconcile_ReportsArtifactDriftWithoutReinstalling(t *testing.T) {
	app := newTestApp("drift-app", "1.0.0", "")
	app.Status.InstalledVersion = "1.0.0"
	app.Status.AppDeploymentContext = newDeployedAppStatus(app.Name, "old-etag", enterpriseApi.DeployStatusComplete,
		[]enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall, Status: enterpriseApi.AppPkgInstallComplete}})
	appSource := newReadyAppSource("source")
	standalone := newStandaloneCR("standalone", 1, 1)
	r := newAppReconciler(app, appSource, standalone)
	r.ProviderFactory = &fakeFactory{provider: &fakeProvider{
		artifact: &appsv1alpha1.ResolvedArtifact{Name: "sample-app.tgz", ETag: "new-etag", Size: 42},
	}}
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	updated := getApp(t, r, app.Name)
	drift := condition(updated, appsv1alpha1.AppConditionArtifactDrift)
	if drift == nil || drift.Status != metav1.ConditionTrue || drift.Reason != appsv1alpha1.ReasonChecksumChangedNoVersionBump {
		t.Errorf("ArtifactDrift condition = %+v, want True/%s", drift, appsv1alpha1.ReasonChecksumChangedNoVersionBump)
	}
	ready := condition(updated, appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != appsv1alpha1.ReasonAppInstalled {
		t.Errorf("Ready condition = %+v, want True/%s", ready, appsv1alpha1.ReasonAppInstalled)
	}
}

func TestReconcile_WaitsForReplicasBeforeReinstalling(t *testing.T) {
	app := newTestApp("scaling-app", "1.0.0", "")
	app.Status.InstalledVersion = "1.0.0"
	app.Status.AppDeploymentContext = newDeployedAppStatus(app.Name, "etag-1", enterpriseApi.DeployStatusComplete,
		[]enterpriseApi.PhaseInfo{{Phase: enterpriseApi.PhaseInstall}})
	appSource := newReadyAppSource("source")
	// desired=2, ready=1: scale-up not yet complete.
	standalone := newStandaloneCR("standalone", 2, 1)
	r := newAppReconciler(app, appSource, standalone)
	r.ProviderFactory = &fakeFactory{provider: &fakeProvider{
		artifact: &appsv1alpha1.ResolvedArtifact{Name: "sample-app.tgz", ETag: "etag-1", Size: 42},
	}}
	addFinalizer(t, r, app.Name)

	if _, err := r.Reconcile(context.Background(), requestFor(app.Name)); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	ready := condition(getApp(t, r, app.Name), appsv1alpha1.AppConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != appsv1alpha1.ReasonWaitingForReplicas {
		t.Errorf("Ready condition = %+v, want False/%s", ready, appsv1alpha1.ReasonWaitingForReplicas)
	}
}
