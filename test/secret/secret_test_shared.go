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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/gomega"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/test/testenv"
)

// RunS1SecretUpdateTest runs the standard S1 secret update test workflow
func RunS1SecretUpdateTest(ctx context.Context, deployment *testenv.Deployment, testcaseEnvInst *testenv.TestCaseEnv, config *testenv.ClusterReadinessConfig) {
	setup, err := testenv.SetupS1WithLMAndMC(ctx, deployment, testcaseEnvInst, config)
	Expect(err).To(Succeed(), "Unable to setup S1 with LM and MC")

	// Update Secret Value on Secret Object
	updatedSecretData, err := testenv.GenerateAndApplySecretUpdate(ctx, deployment, testcaseEnvInst, setup.NamespaceScopedSecretName)
	Expect(err).To(Succeed(), "Unable to generate and apply secret update")

	Expect(testenv.VerifyS1SecretChangeApplied(ctx, deployment, testcaseEnvInst, config, setup, updatedSecretData, true)).To(Succeed(), "S1 secret change not applied")

	standalone := &enterpriseApi.Standalone{}
	Expect(deployment.GetInstance(ctx, deployment.GetName(), standalone)).To(Succeed(), "Failed to get Standalone instance")
	Expect(testcaseEnvInst.VerifyStandaloneConditionReady(ctx, deployment, standalone)).To(Succeed(), "Standalone Ready condition not met")
}

// RunS1SecretDeleteTest runs the standard S1 secret delete test workflow
func RunS1SecretDeleteTest(ctx context.Context, deployment *testenv.Deployment, testcaseEnvInst *testenv.TestCaseEnv, config *testenv.ClusterReadinessConfig) {
	setup, err := testenv.SetupS1WithLMAndMC(ctx, deployment, testcaseEnvInst, config)
	Expect(err).To(Succeed(), "Unable to setup S1 with LM and MC")

	// Re-fetch secret struct so we can verify its data is restored after deletion
	secretStruct, err := testenv.GetSecretStruct(ctx, deployment, testcaseEnvInst.GetName(), setup.NamespaceScopedSecretName)
	Expect(err).To(Succeed(), "Unable to get secret struct")

	// Delete Secret Object
	err = testenv.DeleteSecretObject(ctx, deployment, testcaseEnvInst.GetName(), setup.NamespaceScopedSecretName)
	Expect(err).To(Succeed(), "Unable to delete secret Object")

	Expect(testenv.VerifyS1SecretChangeApplied(ctx, deployment, testcaseEnvInst, config, setup, secretStruct.Data, false)).To(Succeed(), "S1 secret delete not applied")

	standalone := &enterpriseApi.Standalone{}
	Expect(deployment.GetInstance(ctx, deployment.GetName(), standalone)).To(Succeed(), "Failed to get Standalone instance")
	Expect(testcaseEnvInst.VerifyStandaloneConditionReady(ctx, deployment, standalone)).To(Succeed(), "Standalone Ready condition not met")
}

// RunS1SecretDeleteWithMCRefTest runs the S1 secret delete test verifying secrets are
// propagated when passing an empty Data map to the secret object.
func RunS1SecretDeleteWithMCRefTest(ctx context.Context, deployment *testenv.Deployment, testcaseEnvInst *testenv.TestCaseEnv, config *testenv.ClusterReadinessConfig) {
	standalone, err := testcaseEnvInst.DeployStandaloneWithMCRef(ctx, deployment, deployment.GetName(), deployment.GetName())
	Expect(err).To(Succeed(), "Unable to deploy Standalone instance")

	namespaceScopedSecretName := fmt.Sprintf(testenv.NamespaceScopedSecretObjectName, testcaseEnvInst.GetName())
	secretStruct, err := testenv.GetSecretStruct(ctx, deployment, testcaseEnvInst.GetName(), namespaceScopedSecretName)
	Expect(err).To(Succeed(), "Unable to get secret struct")

	// Delete secret by passing empty Data Map
	err = testenv.ModifySecretObject(ctx, deployment, testcaseEnvInst.GetName(), namespaceScopedSecretName, map[string][]byte{})
	Expect(err).To(Succeed(), "Unable to delete secret Object")

	// Ensure standalone reaches Updating phase and returns to Ready
	Expect(testcaseEnvInst.VerifyStandalonePhaseAndReady(ctx, deployment, enterpriseApi.PhaseUpdating, standalone)).To(Succeed(), "Standalone did not reach Updating phase or not ready after secret delete")

	Expect(testenv.VerifySecretsPropagated(ctx, deployment, testcaseEnvInst, secretStruct.Data, false)).To(Succeed(), "Secrets not propagated after delete")

	Expect(testcaseEnvInst.VerifyStandaloneConditionReady(ctx, deployment, standalone)).To(Succeed(), "Standalone Ready condition not met")
}

func readClassicC3RotationFixture() (map[string][]byte, error) {
	if os.Getenv("SOK_CLASSIC_EVIDENCE_ACTIVE") != "true" {
		return nil, nil
	}
	privateOutput := os.Getenv("SOK_PRIVATE_OUTPUT_DIR")
	path := os.Getenv("SOK_REDACTION_EVIDENCE_FILE")
	if !filepath.IsAbs(privateOutput) || path != filepath.Join(filepath.Dir(privateOutput), "fixture.json") {
		return nil, errors.New("Classic fixture was not staged by the evidence runner")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("unable to read staged Classic fixture")
	}
	var fixture struct {
		Scenario    string            `json:"scenario"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := json.Unmarshal(content, &fixture); err != nil {
		return nil, errors.New("invalid staged Classic fixture")
	}
	if fixture.Scenario != "classic-c3-secret-rotation" {
		return nil, nil
	}
	values := fixture.Credentials
	for _, key := range []string{"hec_token", "password", "pass4SymmKey", "idxc_secret", "shc_secret"} {
		if values[key] == "" {
			return nil, errors.New("staged Classic rotation fixture is incomplete")
		}
	}
	return testenv.GetSecretDataMap(values["hec_token"], values["password"], values["pass4SymmKey"], values["idxc_secret"], values["shc_secret"]), nil
}

// RunC3SecretUpdateTest runs the standard C3 secret update test workflow.
func RunC3SecretUpdateTest(ctx context.Context, deployment *testenv.Deployment, testcaseEnvInst *testenv.TestCaseEnv, config *testenv.ClusterReadinessConfig, fixtureData map[string][]byte) {
	Expect(config.DeployC3WithLicense(ctx, deployment, testcaseEnvInst, 3, true)).To(Succeed(), "Unable to deploy C3 with license")

	mc, resourceVersion, updatedSecretData, err := testenv.ApplySecretUpdateAndVerifyCMUpdating(ctx, deployment, testcaseEnvInst, config, fixtureData)
	Expect(err).To(Succeed(), "Unable to apply secret update and verify CM updating")

	Expect(testenv.VerifyLMAndClusterManagerReady(ctx, deployment, testcaseEnvInst, config)).To(Succeed(), "LM and Cluster Manager not ready")

	// Verify the cascade in the order the operator actually performs it:
	// CM -> IndexerCluster roll -> SearchHeadCluster roll. Waiting on SHC
	// before IDXC has finished rolling can exhaust the SHC ready budget
	// while search peers are still being recycled.

	// Ensure Indexers go to Ready phase. Secret-driven rolling restart of a
	// 3-node IDXC plus CM bundle push can exceed the 15m DefaultTimeout used
	// by VerifySingleSiteIndexersReady, so wait with a larger budget here.
	idxcName := deployment.GetName() + "-idxc"
	Expect(testcaseEnvInst.WatchForIndexerClusterPhase(ctx, deployment, testcaseEnvInst.GetName(), idxcName, enterpriseApi.PhaseReady, testenv.SecretUpdateClusterReadyTimeout)).To(Succeed(), "Indexers not ready")

	// Wait for PasswordSyncCompleted event on IndexerCluster
	err = testcaseEnvInst.WaitForPasswordSyncCompleted(ctx, deployment, testcaseEnvInst.GetName(), idxcName, testenv.PasswordSyncEventTimeout)
	Expect(err).To(Succeed(), "Timed out waiting for PasswordSyncCompleted event on IndexerCluster")

	// Ensure Search Head Cluster goes to Ready phase (same rationale as IDXC).
	shcInstance := deployment.GetName() + "-shc"
	Expect(testcaseEnvInst.WatchForSearchHeadClusterPhase(ctx, deployment, testcaseEnvInst.GetName(), shcInstance, enterpriseApi.PhaseReady, testenv.SecretUpdateClusterReadyTimeout)).To(Succeed(), "Search Head Cluster not ready")

	// Wait for PasswordSyncCompleted event on SearchHeadCluster
	err = testcaseEnvInst.WaitForPasswordSyncCompleted(ctx, deployment, testcaseEnvInst.GetName(), shcInstance, testenv.PasswordSyncEventTimeout)
	Expect(err).To(Succeed(), "Timed out waiting for PasswordSyncCompleted event on SearchHeadCluster")

	Expect(testenv.VerifyPostSecretChangeCluster(ctx, deployment, testcaseEnvInst, mc, resourceVersion, updatedSecretData)).To(Succeed(), "Post secret change cluster verification failed")

	Expect(testcaseEnvInst.VerifyC3ConditionsReady(ctx, deployment)).To(Succeed(), "C3 Ready conditions not met")
	if fixtureData != nil {
		receipt, err := os.OpenFile("classic-c3-rotation.log", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		Expect(err).To(Succeed(), "Unable to create fixture rotation receipt")
		_, writeErr := receipt.WriteString("Classic C3 credential rotation verified\n")
		closeErr := receipt.Close()
		Expect(writeErr).To(Succeed(), "Unable to write fixture rotation receipt")
		Expect(closeErr).To(Succeed(), "Unable to close fixture rotation receipt")
	}
}

// RunM4SecretUpdateTest runs the standard M4 secret update test workflow
func RunM4SecretUpdateTest(ctx context.Context, deployment *testenv.Deployment, testcaseEnvInst *testenv.TestCaseEnv, config *testenv.ClusterReadinessConfig) {
	siteCount := 3

	Expect(config.DeployM4WithLicense(ctx, deployment, testcaseEnvInst, 1, siteCount)).To(Succeed(), "Unable to deploy M4 with license")

	mc, resourceVersion, updatedSecretData, err := testenv.ApplySecretUpdateAndVerifyCMUpdating(ctx, deployment, testcaseEnvInst, config, nil)
	Expect(err).To(Succeed(), "Unable to apply secret update and verify CM updating")

	Expect(config.LicenseManagerReady(ctx, deployment, testcaseEnvInst)).To(Succeed(), "License Manager not ready")
	Expect(testcaseEnvInst.VerifyM4ComponentsReady(ctx, deployment, siteCount, func() error {
		return config.ClusterManagerReady(ctx, deployment, testcaseEnvInst)
	})).To(Succeed(), "M4 components not ready")

	Expect(testenv.VerifyPostSecretChangeCluster(ctx, deployment, testcaseEnvInst, mc, resourceVersion, updatedSecretData)).To(Succeed(), "Post secret change cluster verification failed")

	Expect(testcaseEnvInst.VerifyM4ConditionsReady(ctx, deployment, siteCount)).To(Succeed(), "M4 Ready conditions not met")
}
