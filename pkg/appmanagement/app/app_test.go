/*
Copyright 2026.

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
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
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
