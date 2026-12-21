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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/splunk/splunk-operator/test/testenv"
)

var (
	testenvInstance *testenv.TestEnv
	testSuiteName   = "secret-" + testenv.RandomDNSName(3)
)

// TestSecret is the main entry point
func TestSecret(t *testing.T) {
	RegisterFailHandler(Fail)

	sc, _ := GinkgoConfiguration()
	sc.Timeout = testenv.MediumLongSuiteTimeout

	RunSpecs(t, "Running "+testSuiteName, sc)
}

func TestClassicC3RotationFixture(t *testing.T) {
	privateDir := t.TempDir()
	path := filepath.Join(privateDir, "fixture.json")
	t.Setenv("SOK_CLASSIC_EVIDENCE_ACTIVE", "true")
	t.Setenv("SOK_PRIVATE_OUTPUT_DIR", filepath.Join(privateDir, "output"))
	t.Setenv("SOK_REDACTION_EVIDENCE_FILE", path)

	credentials := make(map[string]string)
	for _, key := range []string{"password", "pass4SymmKey", "idxc_secret", "shc_secret"} {
		credentials[key] = "Fixture1_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	}
	credentials["hec_token"] = uuid.NewString()
	fixture, err := json.Marshal(map[string]any{"scenario": "classic-c3-secret-rotation", "credentials": credentials})
	if err != nil {
		t.Fatal("marshal synthetic fixture:", err)
	}
	if err := os.WriteFile(path, fixture, 0o600); err != nil {
		t.Fatal("stage synthetic fixture:", err)
	}
	data, err := readClassicC3RotationFixture()
	if err != nil {
		t.Errorf("read staged fixture: %v", err)
	}
	for key, value := range credentials {
		if string(data[key]) != value {
			t.Errorf("fixture value for %s did not reach the rotation data", key)
		}
	}

	t.Setenv("SOK_REDACTION_EVIDENCE_FILE", filepath.Join(privateDir, "caller.json"))
	if _, err := readClassicC3RotationFixture(); err == nil {
		t.Error("rotation accepted an unstaged fixture")
	}
	t.Setenv("SOK_CLASSIC_EVIDENCE_ACTIVE", "false")
	if data, err := readClassicC3RotationFixture(); data != nil || err != nil {
		t.Error("ordinary runs must leave rotation data generation unchanged")
	}
}

var _ = BeforeSuite(func() {
	var err error
	testenvInstance, err = testenv.NewDefaultTestEnv(testSuiteName)
	Expect(err).To(Succeed(), "Failed to initialize test environment")
})

var _ = AfterSuite(func() {
	if testenvInstance != nil {
		Expect(testenvInstance.Teardown()).To(Succeed(), "Failed to teardown test environment")
	}
})
