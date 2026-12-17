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
	"fmt"
)

// ValidateUpgradePair is the live supported-pair policy, shared by advisory checks.
func ValidateUpgradePair(source, target string, policy UpgradePolicy) error {
	src, tgt := PostgresMajorVersion(source), PostgresMajorVersion(target)
	if tgt <= 0 {
		return nil
	}
	if src <= 0 {
		return errors.Join(ErrInvalidUpgradeIntent, errors.New("current PostgreSQL major version is unknown"))
	}
	if tgt < src {
		return errors.Join(ErrInvalidUpgradeIntent, fmt.Errorf("requested PostgreSQL major %d is a downgrade from current major %d", tgt, src))
	}
	if tgt-src > 1 && !policy.AllowDirectMultiMajorJump {
		return errors.Join(ErrInvalidUpgradeIntent, fmt.Errorf("requested PostgreSQL major %d skips intermediate versions from current major %d", tgt, src))
	}
	return nil
}
