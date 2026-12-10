// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package testenv

import (
	"context"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("Kraken S3 credentials", func() {
	It("creates the S3 volume Secret and workload credential references together", func() {
		previousProvider := ClusterProvider
		ClusterProvider = "kraken"
		DeferCleanup(func() { ClusterProvider = previousProvider })

		setTestEnv := func(key, value string) {
			previousValue, wasSet := os.LookupEnv(key)
			Expect(os.Setenv(key, value)).To(Succeed())
			DeferCleanup(func() {
				if wasSet {
					Expect(os.Setenv(key, previousValue)).To(Succeed())
				} else {
					Expect(os.Unsetenv(key)).To(Succeed())
				}
			})
		}
		setTestEnv("AWS_ACCESS_KEY_ID", "test-access-key")
		setTestEnv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
		setTestEnv("AWS_SESSION_TOKEN", "test-session-token")

		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		testCaseEnv := &TestCaseEnv{
			kubeClient:    kubeClient,
			namespace:     "kraken-test",
			s3IndexSecret: "splunk-s3-index-kraken-test",
		}

		Expect(testCaseEnv.createIndexSecret()).To(Succeed())

		volumeSpecs := testCaseEnv.GenerateVolumeSpecForProvider(context.Background(), "test-volume")
		Expect(volumeSpecs).To(HaveLen(1))
		Expect(volumeSpecs[0].Provider).To(Equal("aws"))
		Expect(volumeSpecs[0].Type).To(Equal("s3"))
		Expect(volumeSpecs[0].SecretRef).To(Equal(testCaseEnv.GetIndexSecretName()))

		secret := &corev1.Secret{}
		Expect(kubeClient.Get(context.Background(), types.NamespacedName{
			Namespace: testCaseEnv.namespace,
			Name:      testCaseEnv.GetIndexSecretName(),
		}, secret)).To(Succeed())
		Expect(secret.Data).To(HaveKeyWithValue("s3_access_key", []byte("test-access-key")))
		Expect(secret.Data).To(HaveKeyWithValue("s3_secret_key", []byte("test-secret-key")))
		Expect(secret.Data).To(HaveKeyWithValue("s3_session_token", []byte("test-session-token")))

		standalone := &enterpriseApi.Standalone{}
		testCaseEnv.injectAWSCredentials(standalone)
		Expect(standalone.Spec.ExtraEnv).To(ContainElements(
			HaveField("Name", "AWS_ACCESS_KEY_ID"),
			HaveField("Name", "AWS_SECRET_ACCESS_KEY"),
			HaveField("Name", "AWS_SESSION_TOKEN"),
		))
		for _, envVar := range standalone.Spec.ExtraEnv {
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(testCaseEnv.GetIndexSecretName()))
		}
	})
})
