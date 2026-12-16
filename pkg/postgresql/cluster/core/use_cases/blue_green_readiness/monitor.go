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

package readiness

import (
	"context"
	"errors"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const Interval = 15 * time.Minute
const ObservationTimeout = 30 * time.Second

// ErrObservationSuspended cancels advisory work when lifecycle work takes ownership.
var ErrObservationSuspended = errors.New("lifecycle work owns the observation environment")

type Inspector interface {
	Inspect(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus
}

type Monitor struct {
	inspector Inspector
	now       func() time.Time
}

func NewMonitor(inspector Inspector, now func() time.Time) *Monitor {
	if now == nil {
		now = time.Now
	}
	return &Monitor{inspector: inspector, now: now}
}

// Observe runs only completed attempts on the regular clock. Early invalidation
// is owned by the controller and never moves LastCheckedAt or this due time.
func (m *Monitor) Observe(ctx context.Context, parent *platformv1alpha1.PostgresCluster) (*platformv1alpha1.PostgresBlueGreenReadinessStatus, time.Duration) {
	if parent == nil || !parent.DeletionTimestamp.IsZero() {
		return nil, 0
	}
	if mvutypes.ReadinessSuspended(parent) {
		return Invalidate(parent.Status.BlueGreenReadiness, m.now(), "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment."), Interval
	}
	if delay := Delay(parent, m.now()); delay > 0 {
		return nil, delay
	}
	scanCtx, cancel := context.WithTimeout(ctx, ObservationTimeout)
	defer cancel()
	result := platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "ObservationUnavailable", Message: "Read-only prerequisite observation is unavailable."}
	if m.inspector != nil {
		result = m.inspector.Inspect(scanCtx, parent)
	}
	if scanCtx.Err() != nil {
		result.State, result.Reason, result.Message = "Unknown", "ObservationTimedOut", "Read-only prerequisite observation did not complete within its time budget."
	}
	checked := metav1.NewTime(m.now())
	expiry := metav1.NewTime(checked.Add(Interval))
	result.LastCheckedAt, result.ValidUntil = &checked, &expiry
	result.ObservedGeneration = new(parent.Generation)
	return &result, Interval
}

// Invalidate withdraws applicability without moving completion or extending expiry.
func Invalidate(previous *platformv1alpha1.PostgresBlueGreenReadinessStatus, now time.Time, reason, message string) *platformv1alpha1.PostgresBlueGreenReadinessStatus {
	result := previous.DeepCopy()
	if result == nil {
		result = &platformv1alpha1.PostgresBlueGreenReadinessStatus{}
	}
	result.State, result.Reason, result.Message = "Unknown", reason, message
	if result.ValidUntil == nil || result.ValidUntil.After(now) {
		result.ValidUntil = new(metav1.NewTime(now))
	}
	return result
}

// NewerCompletion compares persisted completion identities. metav1.Time stores
// whole seconds; the regular cadence prevents distinct same-second checks.
func NewerCompletion(candidate, previous *platformv1alpha1.PostgresBlueGreenReadinessStatus) bool {
	return candidate != nil && candidate.LastCheckedAt != nil && (previous == nil || previous.LastCheckedAt == nil || candidate.LastCheckedAt.Truncate(time.Second).After(previous.LastCheckedAt.Truncate(time.Second)))
}

// MostRecentStatus retains the newest check's metadata. Copies of the same
// completion preserve withdrawal and the earliest expiry, even after a lost
// API response leaves a positive receipt pending in memory.
func MostRecentStatus(previous, candidate *platformv1alpha1.PostgresBlueGreenReadinessStatus) *platformv1alpha1.PostgresBlueGreenReadinessStatus {
	if previous == nil || NewerCompletion(candidate, previous) {
		return candidate.DeepCopy()
	}
	if candidate == nil || NewerCompletion(previous, candidate) || previous.LastCheckedAt == nil || candidate.LastCheckedAt == nil {
		return previous.DeepCopy()
	}
	result := previous.DeepCopy()
	if candidate.State == "Unknown" || result.State == "Ready" && candidate.State != "Ready" {
		result = candidate.DeepCopy()
	}
	for _, observed := range []*platformv1alpha1.PostgresBlueGreenReadinessStatus{previous, candidate} {
		// Keep subsecond completion precision for the in-process cadence; only
		// publication rounds it to the API's representation.
		if observed.LastCheckedAt.After(result.LastCheckedAt.Time) {
			result.LastCheckedAt = observed.LastCheckedAt.DeepCopy()
		}
		if observed.ValidUntil != nil && (result.ValidUntil == nil || observed.ValidUntil.Before(result.ValidUntil)) {
			result.ValidUntil = observed.ValidUntil.DeepCopy()
		}
	}
	return result
}

func Delay(parent *platformv1alpha1.PostgresCluster, now time.Time) time.Duration {
	if parent == nil || parent.Status.BlueGreenReadiness == nil || parent.Status.BlueGreenReadiness.LastCheckedAt == nil {
		return 0
	}
	return max(parent.Status.BlueGreenReadiness.LastCheckedAt.Add(Interval).Sub(now), 0)
}
