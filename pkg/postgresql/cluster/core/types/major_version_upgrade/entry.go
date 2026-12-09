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
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func MatchesIntent(entry platformv1alpha1.PostgresMajorUpgradeStatus, intent Intent) bool {
	if !MatchesUpgradeFamily(entry, intent) {
		return false
	}

	if intent.Strategy != MajorUpgradeFlowBlueGreen {
		return true
	}

	return intent.AttemptID != "" &&
		entry.BlueGreen != nil &&
		entry.BlueGreen.AttemptID == intent.AttemptID
}

// MatchesUpgradeFamily reports whether an entry belongs to the source, target,
// and strategy family selected by an intent. A blue/green family can have more
// than one durable attempt; callers that mutate an attempt must use
// MatchesIntent, which additionally requires the attempt ID.
func MatchesUpgradeFamily(entry platformv1alpha1.PostgresMajorUpgradeStatus, intent Intent) bool {
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return deref(entry.SourcePgVersion) == intent.SourcePgVersion &&
		deref(entry.TargetPgVersion) == intent.TargetPgVersion &&
		deref(entry.Strategy) == intent.Strategy
}

// IsBlueGreenAttemptCleaned reports whether an attempt is retained only as a
// cleaned history entry and is eligible to be re-armed by an observed false
// allow gate.
func IsBlueGreenAttemptCleaned(entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	return entry.BlueGreen != nil &&
		entry.BlueGreen.Cleanup != nil &&
		entry.BlueGreen.Cleanup.State == platformv1alpha1.BlueGreenCleanupStateCleaned
}

// IsBlueGreenAttemptActive reports whether a blue/green entry owns source-side
// artifacts whose configuration must remain frozen. An attempt ID written while
// entering Preflight is only a scheduling record: it becomes active after the
// source environment has been durably recorded.
func IsBlueGreenAttemptActive(entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if entry.BlueGreen == nil || entry.BlueGreen.Blue == nil || IsBlueGreenAttemptCleaned(entry) {
		return false
	}
	for _, condition := range entry.Conditions {
		if condition.Type == ConditionMajorUpgradeTerminalFailure &&
			condition.Reason == ReasonBlueGreenStrategyUnavailable {
			return false
		}
	}
	return true
}

// HasActiveBlueGreenAttempt reports whether any retained status entry owns
// source-side artifacts. Admission users share this predicate so cluster and
// database definitions freeze at the same lifecycle boundary.
func HasActiveBlueGreenAttempt(entries []platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	for i := len(entries) - 1; i >= 0; i-- {
		if IsBlueGreenAttemptActive(entries[i]) {
			return true
		}
	}
	return false
}

// IsBlueGreenConfigurationFrozen reports whether the attempt still owns a
// workflow phase whose captured configuration must remain unchanged. The
// broad freeze ends at Completed or Cancelled; retained cleanup artifacts do
// not keep user configuration frozen after production has reached a safe
// terminal boundary.
func IsBlueGreenConfigurationFrozen(entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if !IsBlueGreenAttemptActive(entry) {
		return false
	}
	if entry.Phase == nil {
		return true
	}
	return *entry.Phase != string(Completed) && *entry.Phase != string(Cancelled)
}

// HasBlueGreenConfigurationFreeze reports whether any retained attempt still
// owns an active schema/configuration freeze. This is intentionally narrower
// than HasActiveBlueGreenAttempt, which also protects attempt identity and
// retained resource ownership through explicit cleanup.
func HasBlueGreenConfigurationFreeze(entries []platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	for i := len(entries) - 1; i >= 0; i-- {
		if IsBlueGreenConfigurationFrozen(entries[i]) {
			return true
		}
	}
	return false
}

// RetryRequestUnconsumed rejects requests at or before the durable retry receipt.
func RetryRequestUnconsumed(retryRequestedAt *metav1.Time, entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if retryRequestedAt == nil {
		return false
	}
	// The receipt stores the accepted annotation value, not the controller's
	// clock. Keep nanoseconds in Message because metav1.Time JSON drops them.
	for _, condition := range entry.Conditions {
		if condition.Type == ConditionMajorUpgradeRetryConsumed {
			consumedAt, err := time.Parse(time.RFC3339Nano, condition.Message)
			if err != nil || !retryRequestedAt.After(consumedAt) {
				return false
			}
		}
	}

	return true
}

func RetryRequestedAfterTerminalFailure(retryRequestedAt *metav1.Time, entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if !RetryRequestUnconsumed(retryRequestedAt, entry) {
		return false
	}

	for _, condition := range entry.Conditions {
		if condition.Type != ConditionMajorUpgradeTerminalFailure || condition.LastTransitionTime.IsZero() {
			continue
		}
		return retryRequestedAt.Time.After(condition.LastTransitionTime.Time)
	}

	return false
}
