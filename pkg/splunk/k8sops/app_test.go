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

package k8sops

import (
	"context"
	"testing"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetLatestAppForDeletion(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("register App API: %v", err)
	}

	app := &appsv1alpha1.App{ObjectMeta: metav1.ObjectMeta{Name: "sample", Namespace: "default"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).Build()
	got, err := GetLatestAppForDeletion(context.Background(), c, app)
	if err != nil {
		t.Fatalf("GetLatestAppForDeletion returned error: %v", err)
	}
	if got == nil || got.Name != app.Name || got.Namespace != app.Namespace {
		t.Errorf("GetLatestAppForDeletion() = %+v, want App %s/%s", got, app.Namespace, app.Name)
	}

	missing := &appsv1alpha1.App{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default"}}
	got, err = GetLatestAppForDeletion(context.Background(), c, missing)
	if err != nil || got != nil {
		t.Errorf("GetLatestAppForDeletion() for missing App = (%+v, %v), want (nil, nil)", got, err)
	}
}
