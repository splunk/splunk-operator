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
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"
	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
)

// Registered on the shared client-go scheme.Scheme at package init so every
// plain "go test" function in this package (not just Ginkgo specs under suite_test.go's
// BeforeSuite) has these CRD/API types available regardless of test run order.
func init() {
	if err := appsv1alpha1.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}
	if err := enterpriseApi.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}
}

// newAppTestScheme returns a scheme with just the App types registered,
// independent of the shared client-go scheme.Scheme (which only gains
// apps.splunk.com types via suite_test.go's Ginkgo BeforeSuite -- not
// guaranteed to have run yet for a plain *testing.T test executed outside
// the Ginkgo suite).
func newAppTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := appsv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return s
}

func newTestApp(name, version, appID string) *appsv1alpha1.App {
	if appID == "" {
		appID = "sample-app"
	}
	return &appsv1alpha1.App{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: appsv1alpha1.AppSpec{
			AppID:   appID,
			Version: version,
			TargetRef: appsv1alpha1.AppTargetRef{
				Kind: "Standalone",
				Name: "standalone",
			},
			SourceRef: appsv1alpha1.AppSourceRef{Name: "source"},
			Package:   &appsv1alpha1.AppPackageSpec{Path: ptr.To("apps/sample.spl")},
		},
	}
}

func newReadyAppSource(name string) *appsv1alpha1.AppSource {
	return &appsv1alpha1.AppSource{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       appsv1alpha1.AppSourceSpec{Type: "s3"},
		Status: appsv1alpha1.AppSourceStatus{
			Conditions: []metav1.Condition{{
				Type:               appsv1alpha1.AppSourceConditionReady,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
				Reason:             "Available",
				Message:            "ready",
			}},
		},
	}
}

func newStandaloneCR(name string, replicas, readyReplicas int32) *enterpriseApi.Standalone {
	return &enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       enterpriseApi.StandaloneSpec{Replicas: replicas},
		Status:     enterpriseApi.StandaloneStatus{ReadyReplicas: readyReplicas},
	}
}

// newDeployedAppStatus builds an AppDeploymentContext tracking a single
// already-resolved app source, as app_controller.go persists it in
// App.Status once the deployment engine has run at least once.
func newDeployedAppStatus(appName, hash string, deployStatus enterpriseApi.AppDeploymentStatus, aux []enterpriseApi.PhaseInfo) *enterpriseApi.AppDeploymentContext {
	return &enterpriseApi.AppDeploymentContext{
		AppsStatusMaxConcurrentAppDownloads: 1,
		AppFrameworkConfig: enterpriseApi.AppFrameworkSpec{
			AppSources: []enterpriseApi.AppSourceSpec{{Name: appName}},
		},
		AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{
			appName: {AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{{
				AppName:      "sample-app.tgz",
				ObjectHash:   hash,
				RepoState:    enterpriseApi.RepoStateActive,
				DeployStatus: deployStatus,
				AuxPhaseInfo: aux,
			}}},
		},
	}
}

// newInstalledAppStatus builds the minimal AppDeploymentContext finalizeApp
// needs to find an installed-app record worth uninstalling.
func newInstalledAppStatus(appName, topFolder string) *enterpriseApi.AppDeploymentContext {
	return &enterpriseApi.AppDeploymentContext{
		AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{
			appName: {AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{{
				AppPackageTopFolder: topFolder,
			}}},
		},
	}
}

// newReadyStandalonePod returns a single-replica StatefulSet plus its one
// ready pod, matching the naming resolveStandalonePodNames expects.
func newReadyStandalonePod(targetName string) (*appsv1.StatefulSet, *corev1.Pod) {
	stsName := "splunk-" + targetName + "-standalone"
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: stsName, Namespace: "default"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": targetName}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stsName + "-0",
			Namespace: "default",
			Labels:    map[string]string{"app": targetName},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	return sts, pod
}

func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// fakeProvider is a configurable providers.Provider test double. Check
// returns checkErr, Resolve returns artifact (or resolveErr), Open serves
// payload from memory (or openErr), and Close records that it was called.
type fakeProvider struct {
	checkErr   error
	artifact   *appsv1alpha1.ResolvedArtifact
	resolveErr error
	payload    []byte
	openErr    error
	closed     bool

	// resolveCalls counts Resolve invocations. Envtest specs use it as an
	// observable proxy for "did a reconcile reach resolveArtifact", since a
	// no-op reconcile (ex an ignored predicate-filtered watch event) leaves
	// no other externally visible trace. atomic because the manager
	// reconciles on its own goroutine while envtest specs poll this field.
	resolveCalls atomic.Int32
}

func (p *fakeProvider) Check(ctx context.Context) error { return p.checkErr }

func (p *fakeProvider) Resolve(ctx context.Context, spec providers.PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	p.resolveCalls.Add(1)
	if p.resolveErr != nil {
		return nil, p.resolveErr
	}
	return p.artifact, nil
}

func (p *fakeProvider) Open(ctx context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	if p.openErr != nil {
		return nil, p.openErr
	}
	return io.NopCloser(bytes.NewReader(p.payload)), nil
}

func (p *fakeProvider) Close() error {
	p.closed = true
	return nil
}

// fakeFactory is a providers.Factory test double that returns provider (or
// newErr) and counts calls to New.
type fakeFactory struct {
	provider *fakeProvider
	newErr   error
	newCalls int
}

func (f *fakeFactory) New(ctx context.Context, source *appsv1alpha1.AppSource, secret *corev1.Secret) (providers.Provider, error) {
	f.newCalls++
	if f.newErr != nil {
		return nil, f.newErr
	}
	return f.provider, nil
}

// fakeAppEngine is a spy implementation of appframework.AppEngine.
type fakeAppEngine struct {
	runCalls             int
	onRun                func()
	updatePhaseInfoCalls int
	setDeployStatusCalls int
	prunePhaseInfoCalls  int
}

func (f *fakeAppEngine) EnsureStatus(ctx context.Context, c splcommon.ControllerClient, target splcommon.MetaObject, appDeployContext *enterpriseApi.AppDeploymentContext, appFrameworkConfig *enterpriseApi.AppFrameworkSpec, scope enterpriseApi.ScopeType) error {
	return nil
}

func (f *fakeAppEngine) EnsureRepoState(ctx context.Context, c splcommon.ControllerClient, target splcommon.MetaObject, appFrameworkConfig *enterpriseApi.AppFrameworkSpec, appDeployContext *enterpriseApi.AppDeploymentContext) error {
	return nil
}

func (f *fakeAppEngine) Run(ctx context.Context, c splcommon.ControllerClient, target splcommon.MetaObject, appDeployContext *enterpriseApi.AppDeploymentContext, appFrameworkConfig *enterpriseApi.AppFrameworkSpec) *reconcile.Result {
	f.runCalls++
	if f.onRun != nil {
		f.onRun()
	}
	return nil
}

func (f *fakeAppEngine) EnsureStagingVolume(ctx context.Context, c splcommon.ControllerClient, target splcommon.MetaObject, podTemplateSpec *corev1.PodTemplateSpec, appFrameworkConfig *enterpriseApi.AppFrameworkSpec) {
}

func (f *fakeAppEngine) SetDeployStatus(ctx context.Context, appSrc string, appSrcDeployStatus map[string]enterpriseApi.AppSrcDeployInfo, repoState enterpriseApi.AppRepoState, oldDeployStatus, newDeployStatus enterpriseApi.AppDeploymentStatus) {
	f.setDeployStatusCalls++
}

func (f *fakeAppEngine) UpdatePhaseInfo(ctx context.Context, desiredReplicas int32, appSrc string, appSrcDeployStatus map[string]enterpriseApi.AppSrcDeployInfo) {
	f.updatePhaseInfoCalls++
}

func (f *fakeAppEngine) PrunePhaseInfo(ctx context.Context, desiredReplicas int32, appSrc string, appSrcDeployStatus map[string]enterpriseApi.AppSrcDeployInfo) {
	f.prunePhaseInfoCalls++
}

var _ appframework.AppEngine = &fakeAppEngine{}

// fakePodExecClient is a scriptable splutil.PodExecClientImpl used to override
// splutil.GetPodExecClient (an exported mockable var) for finalizer tests.
type fakePodExecClient struct {
	targetPodName string
	installed     bool
	// runErr, when set, makes every RunPodExecCommand call fail.
	runErr   error
	calls    int
	commands []string
}

func (f *fakePodExecClient) RunPodExecCommand(ctx context.Context, streamOptions *remotecommand.StreamOptions, baseCmd []string) (string, string, error) {
	f.calls++
	if command, ok := streamOptions.Stdin.(*strings.Reader); ok {
		contents, _ := io.ReadAll(command)
		f.commands = append(f.commands, string(contents))
	}
	if f.runErr != nil {
		return "", "", f.runErr
	}
	if !f.installed {
		return "", "Could not find object", nil
	}
	return "OK", "", nil
}

func (f *fakePodExecClient) SetTargetPodName(ctx context.Context, name string) {
	f.targetPodName = name
}
func (f *fakePodExecClient) GetTargetPodName() string              { return f.targetPodName }
func (f *fakePodExecClient) GetCR() splcommon.MetaObject           { return nil }
func (f *fakePodExecClient) SetCR(cr splcommon.MetaObject)         {}
func (f *fakePodExecClient) GetClient() splcommon.ControllerClient { return nil }

var _ splutil.PodExecClientImpl = &fakePodExecClient{}

// withPodExecClient overrides splutil.GetPodExecClient for the duration of a
// test and restores the real implementation afterwards.
func withPodExecClient(t *testing.T, client *fakePodExecClient) {
	t.Helper()
	original := splutil.GetPodExecClient
	splutil.GetPodExecClient = func(c splcommon.ControllerClient, cr splcommon.MetaObject, targetPodName string) splutil.PodExecClientImpl {
		client.targetPodName = targetPodName
		return client
	}
	t.Cleanup(func() { splutil.GetPodExecClient = original })
}

func newAppReconciler(objs ...client.Object) *Reconciler {
	c := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&appsv1alpha1.App{}).
		WithObjects(objs...).
		Build()
	return &Reconciler{Client: c}
}

func requestFor(name string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: "default"}}
}

func getApp(t *testing.T, r *Reconciler, name string) *appsv1alpha1.App {
	t.Helper()
	app := &appsv1alpha1.App{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, app); err != nil {
		t.Fatalf("get App %s: %v", name, err)
	}
	return app
}

func condition(app *appsv1alpha1.App, condType string) *metav1.Condition {
	return meta.FindStatusCondition(app.Status.Conditions, condType)
}

// addFinalizer runs Reconcile once to add the finalizer (the controller
// always requeues immediately after that).
func addFinalizer(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	ctx := context.Background()
	result, err := r.Reconcile(ctx, requestFor(name))
	if err != nil {
		t.Fatalf("finalizer bootstrap reconcile failed: %v", err)
	}
	if result.IsZero() {
		t.Fatalf("expected finalizer bootstrap to request a requeue")
	}
}

func int32Ptr(v int32) *int32        { return &v }
func ptrTime(t time.Time) *time.Time { return &t }
