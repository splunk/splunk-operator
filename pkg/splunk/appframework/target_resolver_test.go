package appframework

import (
	"context"
	"strings"
	"testing"

	enterpriseApiV4 "github.com/splunk/splunk-operator/api/enterprise/v4"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestResolveTargetStandalone(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := enterpriseApiV4.AddToScheme(scheme); err != nil {
		t.Fatalf("registering enterprise v4 API: %v", err)
	}

	want := &enterpriseApiV4.Standalone{
		TypeMeta: metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "standalone",
			Namespace: "test",
		},
		Spec: enterpriseApiV4.StandaloneSpec{Replicas: 3},
	}
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(want).
		Build()

	got, err := ResolveTarget(context.Background(), kubeClient, "test", "Standalone", "standalone")
	if err != nil {
		t.Fatalf("ResolveTarget returned error: %v", err)
	}

	resolved, ok := got.(*enterpriseApiV4.Standalone)
	if !ok {
		t.Fatalf("ResolveTarget returned %T, want *Standalone", got)
	}
	if resolved.Name != want.Name || resolved.Namespace != want.Namespace {
		t.Errorf("ResolveTarget returned %s/%s, want %s/%s",
			resolved.Namespace, resolved.Name, want.Namespace, want.Name)
	}
}

func TestResolveTargetNotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := enterpriseApiV4.AddToScheme(scheme); err != nil {
		t.Fatalf("registering enterprise v4 API: %v", err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	got, err := ResolveTarget(context.Background(), kubeClient, "test", "Standalone", "missing")
	if err == nil {
		t.Fatal("ResolveTarget returned no error for a missing Standalone")
	}
	if got != nil {
		t.Errorf("ResolveTarget returned %T, want nil on error", got)
	}
	if !strings.Contains(err.Error(), "Standalone test/missing") {
		t.Errorf("error %q does not identify the missing object", err)
	}
}

func TestResolveTargetUnsupportedKind(t *testing.T) {
	got, err := ResolveTarget(context.Background(), nil, "test", "SearchHeadCluster", "shc")
	if err == nil {
		t.Fatal("ResolveTarget returned no error for an unsupported kind")
	}
	if got != nil {
		t.Errorf("ResolveTarget returned %T, want nil on error", got)
	}
	if !strings.Contains(err.Error(), "unsupported target kind: SearchHeadCluster") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestGetReplicasForStandalone(t *testing.T) {
	target := &enterpriseApiV4.Standalone{
		Spec:   enterpriseApiV4.StandaloneSpec{Replicas: 3},
		Status: enterpriseApiV4.StandaloneStatus{ReadyReplicas: 2},
	}

	if got := GetDesiredReplicas(target); got != 3 {
		t.Errorf("GetDesiredReplicas() = %d, want 3", got)
	}
	if got := GetReadyReplicas(target); got != 2 {
		t.Errorf("GetReadyReplicas() = %d, want 2", got)
	}
}

func TestGetReplicasForUnsupportedTarget(t *testing.T) {
	target := &enterpriseApiV4.SearchHeadCluster{}

	if got := GetDesiredReplicas(target); got != 0 {
		t.Errorf("GetDesiredReplicas() = %d, want 0 for unsupported target", got)
	}
	if got := GetReadyReplicas(target); got != 0 {
		t.Errorf("GetReadyReplicas() = %d, want 0 for unsupported target", got)
	}
}
