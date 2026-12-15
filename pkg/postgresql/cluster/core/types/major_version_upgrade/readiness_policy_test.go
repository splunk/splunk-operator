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

import (
	"errors"
	"testing"
)

func TestSharedUpgradePairPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, source, target string
		allowJump, invalid   bool
	}{
		{name: "adjacent", source: "17.9", target: "18"},
		{name: "same major", source: "17", target: "17"},
		{name: "unselected target", source: "unknown", target: "unknown"},
		{name: "unknown source", source: "unknown", target: "18", invalid: true},
		{name: "downgrade", source: "18", target: "17", invalid: true},
		{name: "unapproved jump", source: "16", target: "18", invalid: true},
		{name: "policy allows jump", source: "16", target: "18", allowJump: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := DefaultUpgradePolicy()
			policy.AllowDirectMultiMajorJump = tc.allowJump
			err := ValidateUpgradePair(tc.source, tc.target, policy)
			if tc.invalid != errors.Is(err, ErrInvalidUpgradeIntent) || !tc.invalid && err != nil {
				t.Fatalf("ValidateUpgradePair(%q, %q) = %v; invalid=%t", tc.source, tc.target, err, tc.invalid)
			}
		})
	}
}
