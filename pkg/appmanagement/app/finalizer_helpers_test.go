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
	"strconv"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
)

func TestShellQuote(t *testing.T) {
	if got := shellQuote("it's an app"); got != `'it'\''s an app'` {
		t.Errorf("shellQuote returned %q", got)
	}
}

func TestIsPodReady(t *testing.T) {
	readyPod := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionTrue},
	}}}
	notReadyPod := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse},
	}}}
	noConditionPod := &corev1.Pod{}

	if !isPodReady(readyPod) {
		t.Error("expected ready pod to report ready")
	}
	if isPodReady(notReadyPod) {
		t.Error("expected not-ready pod to report not ready")
	}
	if isPodReady(noConditionPod) {
		t.Error("expected pod without a Ready condition to report not ready")
	}
}

func TestIsDeletionConflictError(t *testing.T) {
	if isDeletionConflictError(fmt.Errorf("some other error")) {
		t.Error("expected unrelated error to not be a deletion conflict")
	}
	if !isDeletionConflictError(fmt.Errorf("etcdserver: Precondition failed")) {
		t.Error("expected precondition-failed error to be a deletion conflict")
	}
}

func TestUninstallRetryStateAnnotations(t *testing.T) {
	app := &appsv1alpha1.App{}

	count, err := getUninstallRetryCount(app)
	if err != nil || count != uninstallInitialRetryCount {
		t.Errorf("expected default retry count %d, got %d (err=%v)", uninstallInitialRetryCount, count, err)
	}
	if nextRetryAt, err := getUninstallNextRetryAt(app); err != nil || nextRetryAt != nil {
		t.Errorf("expected no scheduled retry by default, got %v (err=%v)", nextRetryAt, err)
	}

	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	ensureUninstallRetryStateAnnotations(app, 1, &when)

	count, err = getUninstallRetryCount(app)
	if err != nil || count != 1 {
		t.Errorf("expected retry count 1, got %d (err=%v)", count, err)
	}
	nextRetryAt, err := getUninstallNextRetryAt(app)
	if err != nil || nextRetryAt == nil || !nextRetryAt.Equal(when) {
		t.Errorf("expected next retry at %v, got %v (err=%v)", when, nextRetryAt, err)
	}

	ensureUninstallRetryStateAnnotations(app, 0, nil)
	if _, found := app.Annotations[appsv1alpha1.AppUninstallNextRetryAtAnnotation]; found {
		t.Error("expected nextRetryAt annotation to be cleared when nextRetryAt is nil")
	}

	app.Annotations[appsv1alpha1.AppUninstallRetryCountAnnotation] = "not-a-number"
	if _, err := getUninstallRetryCount(app); err == nil {
		t.Error("expected invalid retry count annotation to error")
	}

	app.Annotations[appsv1alpha1.AppUninstallNextRetryAtAnnotation] = "not-a-timestamp"
	if _, err := getUninstallNextRetryAt(app); err == nil {
		t.Error("expected invalid retry timestamp annotation to error")
	}

	app.Annotations[appsv1alpha1.AppUninstallRetryCountAnnotation] = strconv.Itoa(uninstallInitialRetryCount + 1)
	if _, err := getUninstallRetryCount(app); err == nil {
		t.Error("expected retry count above the initial budget to error")
	}
}

func TestResolveStandalonePodNames(t *testing.T) {
	app := newTestApp("pod-app", "1.0.0", "")
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-standalone-standalone", Namespace: "default"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: int32Ptr(2),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "standalone"}},
		},
	}
	readyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-standalone-standalone-0", Namespace: "default", Labels: map[string]string{"app": "standalone"}},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	notReadyPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "splunk-standalone-standalone-1", Namespace: "default", Labels: map[string]string{"app": "standalone"}},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(sts, readyPod0, notReadyPod1).Build()
	podNames, missingPodNames, err := resolveStandalonePodNames(context.Background(), c, app)
	if err != nil {
		t.Fatalf("resolveStandalonePodNames failed: %v", err)
	}
	if len(podNames) != 1 || podNames[0] != "splunk-standalone-standalone-0" {
		t.Errorf("expected only the ready pod, got %v", podNames)
	}
	if len(missingPodNames) != 1 || missingPodNames[0] != "splunk-standalone-standalone-1" {
		t.Errorf("expected ordinal 1 to be reported missing, got %v", missingPodNames)
	}
}
