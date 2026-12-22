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
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/util"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAFWSchedulerEntryWaitsForStatefulSet(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apps scheme: %v", err)
	}
	if err := enterpriseApi.AddToScheme(scheme); err != nil {
		t.Fatalf("add enterprise scheme: %v", err)
	}

	cr := &enterpriseApi.Standalone{
		TypeMeta:   metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
	}
	statefulSetName := util.GetSplunkStatefulsetName(splcommon.SplunkStandalone, cr.Name)
	tests := []struct {
		name    string
		objects []runtime.Object
	}{
		{name: "statefulset missing"},
		{
			name: "replicas unset",
			objects: []runtime.Object{&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: statefulSetName, Namespace: cr.Namespace},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme)
			for _, object := range tt.objects {
				clientBuilder = clientBuilder.WithRuntimeObjects(object)
			}
			client := clientBuilder.Build()

			requeue, err := afwSchedulerEntry(context.Background(), client, cr, &enterpriseApi.AppDeploymentContext{}, &enterpriseApi.AppFrameworkSpec{})
			if err != nil {
				t.Fatalf("afwSchedulerEntry() error = %v", err)
			}
			if !requeue {
				t.Error("afwSchedulerEntry() should requeue while the target StatefulSet is unavailable")
			}
		})
	}
}
