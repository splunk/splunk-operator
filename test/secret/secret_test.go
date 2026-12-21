// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package secret

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/splunk/splunk-operator/test/testenv"
)

// masterManagerConfigs defines the V3 (master) and V4 (manager) variants
// shared by the C3 and M4 secret test tables.
var masterManagerConfigs = []testenv.MasterManagerTestConfig{
	{NamePrefix: "master", Label: "master", NewConfig: testenv.NewClusterReadinessConfigV3},
	{NamePrefix: "", Label: "manager", NewConfig: testenv.NewClusterReadinessConfigV4},
}

var _ = Describe("Secret test", func() {

	var testcaseEnvInst *testenv.TestCaseEnv
	var deployment *testenv.Deployment
	ctx := context.TODO()

	// S1 tests — V3/V4 distinction is irrelevant for standalone secret tests (always V4)
	Context("Standalone deployment (S1) with LM and MC", func() {
		BeforeEach(func() {
			var err error
			testcaseEnvInst, deployment, err = testenv.SetupTestCaseEnv(testenvInstance, "")
			Expect(err).To(Succeed(), "Failed to setup test case environment")
		})

		AfterEach(NodeTimeout(testenv.SetupTeardownTimeout), func(ctx SpecContext) {
			Expect(testenv.TeardownTestCaseEnv(ctx, testcaseEnvInst, deployment)).To(Succeed(), "Failed to teardown test case environment")
		})

		It("Secret update on a standalone instance with LM and MC", Label("tier:e2e-full", "sva:s1", "cloud:aws", "variant:manager", "feature:secret"), func() {
			config := testenv.NewClusterReadinessConfigV4()
			RunS1SecretUpdateTest(ctx, deployment, testcaseEnvInst, config)
		})

		It("Secret Object is recreated on delete and new secrets are applied to Splunk Pods", Label("tier:e2e-full", "sva:s1", "cloud:aws", "variant:manager", "feature:secret"), func() {
			config := testenv.NewClusterReadinessConfigV4()
			RunS1SecretDeleteTest(ctx, deployment, testcaseEnvInst, config)
		})

		It("Secret Object data is repopulated in secret object on passing empty Data map and new secrets are applied to Splunk Pods", Label("tier:e2e-pr", "sva:s1", "cloud:aws", "cloud:kraken", "variant:manager", "feature:secret"), func() {
			config := testenv.NewClusterReadinessConfigV4()
			RunS1SecretDeleteWithMCRefTest(ctx, deployment, testcaseEnvInst, config)
		})
	})

	// C3 tests — V3 (master) and V4 (manager) variants
	for _, tc := range masterManagerConfigs {
		tc := tc
		c3Labels := []string{"tier:e2e-pr", "sva:c3", "cloud:aws"}
		if tc.Label == "manager" {
			c3Labels = append(c3Labels, "cloud:kraken")
		}
		c3Labels = append(c3Labels, "variant:"+tc.Label, "feature:secret")
		Context("Clustered deployment (C3 - Clustered Indexer, Search Head Cluster)", func() {
			BeforeEach(func() {
				var err error
				testcaseEnvInst, deployment, err = testenv.SetupTestCaseEnv(testenvInstance, tc.NamePrefix)
				Expect(err).To(Succeed(), "Failed to setup test case environment")
			})

			AfterEach(NodeTimeout(testenv.SetupTeardownTimeout), func(ctx SpecContext) {
				Expect(testenv.TeardownTestCaseEnv(ctx, testcaseEnvInst, deployment)).To(Succeed(), "Failed to teardown test case environment")
			})

			It("secret update on Indexers and Search Head Cluster", Label(c3Labels...), func() {
				config := tc.NewConfig()
				var fixtureData map[string][]byte
				if tc.Label == "manager" {
					data, err := readClassicC3RotationFixture()
					Expect(err).To(Succeed(), "Unable to load Classic C3 credential fixture")
					fixtureData = data
				}
				RunC3SecretUpdateTest(ctx, deployment, testcaseEnvInst, config, fixtureData)
			})
		})
	}

	// M4 tests — V3 (master) and V4 (manager) variants
	for _, tc := range masterManagerConfigs {
		tc := tc
		Context("Multisite cluster deployment (M4 - Multisite Indexer Cluster, Search Head Cluster)", func() {
			BeforeEach(func() {
				var err error
				testcaseEnvInst, deployment, err = testenv.SetupTestCaseEnv(testenvInstance, tc.NamePrefix, testenv.WithTimeout(40000))
				Expect(err).To(Succeed(), "Failed to setup test case environment")
			})

			AfterEach(NodeTimeout(testenv.SetupTeardownTimeout), func(ctx SpecContext) {
				Expect(testenv.TeardownTestCaseEnv(ctx, testcaseEnvInst, deployment)).To(Succeed(), "Failed to teardown test case environment")
			})

			It("secret update on multisite Indexers and Search Head Cluster", Label("tier:e2e-full", "sva:m4", "cloud:aws", "variant:"+tc.Label, "feature:secret"), func() {
				config := tc.NewConfig()
				RunM4SecretUpdateTest(ctx, deployment, testcaseEnvInst, config)
			})
		})
	}
})
