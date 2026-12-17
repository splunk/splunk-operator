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

package majorversionupgradetypes

import "testing"

func TestReadinessSelectsNextSupportedMajorWithoutImageMappings(t *testing.T) {
	if target := NextSupportedMajor("17.9"); target != "18" {
		t.Fatalf("next supported major = %q, want 18 even without a target image mapping", target)
	}
}

func TestReadinessTargetPolicyRejectsUnknownAndHasNoTargetAfterNewestMajor(t *testing.T) {
	for _, source := range []string{"", "unknown", "0", "18", "18.1"} {
		if target := NextSupportedMajor(source); target != "" {
			t.Errorf("source %q selected unexpected target %q", source, target)
		}
	}
	if target := NextSupportedMajor("15"); target != "17" {
		t.Fatalf("lowest supported target=%q, want 17", target)
	}
	if err := ValidateUpgradePair("15", NextSupportedMajor("15"), DefaultUpgradePolicy()); err == nil {
		t.Fatal("next supported policy silently permitted an unsupported skipped pair")
	}
}
