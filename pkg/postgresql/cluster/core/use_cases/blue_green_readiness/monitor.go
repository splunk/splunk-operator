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
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const Interval = 15 * time.Minute
const ObservationTimeout = 30 * time.Second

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
		result := parent.Status.BlueGreenReadiness
		if result == nil {
			result = &platformv1alpha1.PostgresBlueGreenReadinessStatus{}
		} else {
			copy := *result
			result = &copy
		}
		result.State, result.Reason, result.Message = "Unknown", "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment."
		now := metav1.NewTime(m.now())
		result.ValidUntil = &now
		return result, Interval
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

func Delay(parent *platformv1alpha1.PostgresCluster, now time.Time) time.Duration {
	if parent == nil || parent.Status.BlueGreenReadiness == nil || parent.Status.BlueGreenReadiness.LastCheckedAt == nil {
		return 0
	}
	return max(parent.Status.BlueGreenReadiness.LastCheckedAt.Add(Interval).Sub(now), 0)
}
