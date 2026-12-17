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
	"testing"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type countInspector struct{ calls int }

func (i *countInspector) Inspect(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
	i.calls++
	return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
}
func TestMonitorObservesWithoutUpgradeConfigurationAndRunsAgainWhenDue(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	inspector := &countInspector{}
	monitor := NewMonitor(inspector, func() time.Time { return now })
	parent := &platformv1alpha1.PostgresCluster{}
	observation, delay := monitor.Observe(t.Context(), parent)
	if inspector.calls != 1 || observation == nil {
		t.Errorf("first observation calls=%d, status=%v; want one immediate attempt with no upgrade config", inspector.calls, observation)
	}
	if delay != Interval {
		t.Errorf("delay=%v, want %v", delay, Interval)
	}
	parent.Status.BlueGreenReadiness = observation
	now = now.Add(time.Minute)
	monitor.Observe(t.Context(), parent)
	if inspector.calls != 1 {
		t.Error("early event executed SQL")
	}
	now = now.Add(Interval)
	monitor.Observe(t.Context(), parent)
	if inspector.calls != 2 {
		t.Error("overdue periodic observation did not execute")
	}
}

func TestMonitorObservesCompleteStrategyAllowMatrixAndUnavailableResults(t *testing.T) {
	for _, strategy := range []*string{nil, new("blueGreen"), new("pgUpgrade")} {
		for _, allow := range []*bool{nil, new(false), new(true)} {
			inspector := &countInspector{}
			parent := &platformv1alpha1.PostgresCluster{Spec: platformv1alpha1.PostgresClusterSpec{PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{Strategy: strategy, Allow: allow}}}
			now := time.Now()
			monitor := NewMonitor(inspector, func() time.Time { return now })
			result, _ := monitor.Observe(t.Context(), parent)
			if inspector.calls != 1 {
				t.Errorf("strategy %v allow %v suppressed observation", strategy, allow)
			}
			if result == nil {
				t.Fatal("missing observation")
			}
			parent.Status.BlueGreenReadiness = result
			result.State = "Unknown"
			now = now.Add(Interval)
			NewMonitor(inspector, func() time.Time { return now }).Observe(t.Context(), parent)
			if inspector.calls != 2 {
				t.Error("restart or previous Unknown suppressed due observation")
			}
			result.State = "NotReady"
			now = now.Add(Interval)
			monitor.Observe(t.Context(), parent)
			if inspector.calls != 3 {
				t.Error("previous NotReady suppressed due observation")
			}
		}
	}
}

func TestMonitorSuspendsOwnedWorkAndResumesTerminalHistory(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		bg          *platformv1alpha1.PostgresBlueGreenUpgradeStatus
		suspended   bool
	}{
		{"active pgUpgrade", "Upgrading", nil, true},
		{"failed without owned work", "Failed", nil, false},
		{"failed claimed source", "Failed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{}}, true},
		{"completed history", "Completed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{}, false},
		{"cancelled history", "Cancelled", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{}, false},
		{"retained failed preparation", "Failed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{SourcePreparation: &platformv1alpha1.BlueGreenSourcePreparationStatus{}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inspector := &countInspector{}
			parent := &platformv1alpha1.PostgresCluster{Status: platformv1alpha1.PostgresClusterStatus{PostgresMajorUpgradeStatus: []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new(tc.phase), BlueGreen: tc.bg}}}}
			result, _ := NewMonitor(inspector, time.Now).Observe(t.Context(), parent)
			if tc.suspended {
				if inspector.calls != 0 || result.Reason != "UpgradeInProgress" {
					t.Errorf("owned work was observed: %+v", result)
				}
			} else if inspector.calls != 1 {
				t.Error("historical terminal state suppressed monitor")
			}
		})
	}
}

func TestMonitorDeletionSkipsInspectionAndMissingInspectorIsCompletedUnknown(t *testing.T) {
	now := metav1.Now()
	parent := &platformv1alpha1.PostgresCluster{DeletionTimestamp: &now}
	inspector := &countInspector{}
	result, delay := NewMonitor(inspector, time.Now).Observe(t.Context(), parent)
	if result != nil || delay != 0 || inspector.calls != 0 {
		t.Error("deleting parent performed advisory work")
	}
	parent.DeletionTimestamp = nil
	result, delay = NewMonitor(nil, time.Now).Observe(t.Context(), parent)
	if result.State != "Unknown" || result.LastCheckedAt == nil || result.ValidUntil == nil || delay != Interval {
		t.Error("unavailable attempt was not timestamped and scheduled")
	}
}

func TestSuspendedMonitorPreservesExpiredObservationAcrossClockAdvance(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	expired := metav1.NewTime(now.Add(-time.Minute))
	checked := metav1.NewTime(now.Add(-2 * time.Minute))
	parent := &platformv1alpha1.PostgresCluster{Status: platformv1alpha1.PostgresClusterStatus{
		PostgresMajorUpgradeStatus: []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}},
		BlueGreenReadiness:         &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "UpgradeInProgress", Message: "Upgrade, recovery or cleanup work owns this environment.", LastCheckedAt: &checked, ValidUntil: &expired},
	}}
	inspector := &countInspector{}
	monitor := NewMonitor(inspector, func() time.Time { return now })
	first, _ := monitor.Observe(t.Context(), parent)
	if !first.ValidUntil.Equal(&expired) {
		t.Error("suspension extended an already-expired observation")
	}
	parent.Status.BlueGreenReadiness = first
	now = now.Add(time.Minute)
	second, _ := monitor.Observe(t.Context(), parent)
	if !first.ValidUntil.Equal(second.ValidUntil) || !second.LastCheckedAt.Equal(&checked) || inspector.calls != 0 {
		t.Error("unchanged suspension moved expiry/completion or repeated SQL")
	}
}

func TestInvalidationPreservesCompletedMetadataAndNeverExtendsExpiry(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	for _, offset := range []time.Duration{-time.Minute, 0, time.Minute} {
		t.Run(offset.String(), func(t *testing.T) {
			previous := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", LastCheckedAt: new(metav1.NewTime(now.Add(-time.Minute))), ValidUntil: new(metav1.NewTime(now.Add(offset)))}
			original := previous.DeepCopy()
			result := Invalidate(previous, now, "InputsChanged", "Fixture inputs changed.")
			assert.Equal(t, original, previous, "invalidation must not mutate immutable observation evidence")
			assert.Equal(t, original.LastCheckedAt, result.LastCheckedAt)
			assert.Equal(t, original.SourceVersion, result.SourceVersion)
			assert.Equal(t, original.TargetVersion, result.TargetVersion)
			assert.True(t, result.ValidUntil.Time.Equal(minTime(original.ValidUntil.Time, now)))
			assert.Equal(t, result, Invalidate(result, now.Add(time.Minute), result.Reason, result.Message))
		})
	}
	result := Invalidate(nil, now, "InputsChanged", "Fixture inputs changed.")
	assert.Nil(t, result.LastCheckedAt)
	assert.True(t, result.ValidUntil.Time.Equal(now))
}

func TestNewestCompletedStatusWinsOverSuspensionOnlyMetadata(t *testing.T) {
	completed := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", LastCheckedAt: new(metav1.NewTime(time.Now()))}
	suspended := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "UpgradeInProgress"}
	for _, previous := range []*platformv1alpha1.PostgresBlueGreenReadinessStatus{nil, suspended} {
		for _, reversed := range []bool{false, true} {
			a, b := previous, completed
			if reversed {
				a, b = b, a
			}
			result := MostRecentStatus(a, b)
			require.NotNil(t, result)
			assert.Equal(t, completed, result)
			assert.NotSame(t, completed, result)
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func TestSameCompletionPreservesWithdrawalAndPrecisionButNewCompletionReplacesIt(t *testing.T) {
	checked := time.Date(2026, 12, 16, 0, 0, 0, 250000000, time.UTC)
	ready := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", LastCheckedAt: new(metav1.NewTime(checked)), ValidUntil: new(metav1.NewTime(checked.Add(Interval)))}
	withdrawn := ready.DeepCopy()
	withdrawn.State, withdrawn.Reason = "Unknown", "InputsChanged"
	withdrawn.LastCheckedAt = new(metav1.NewTime(checked.Truncate(time.Second)))
	withdrawn.ValidUntil = new(metav1.NewTime(checked.Truncate(time.Second)))
	for _, reversed := range []bool{false, true} {
		a, b := ready, withdrawn
		if reversed {
			a, b = b, a
		}
		merged := MostRecentStatus(a, b)
		assert.Equal(t, "Unknown", merged.State)
		assert.Equal(t, withdrawn.ValidUntil, merged.ValidUntil)
		assert.Equal(t, ready.LastCheckedAt, merged.LastCheckedAt, "retain the same completion's in-memory precision for cadence")
		newCheck := ready.DeepCopy()
		newCheck.SourceVersion, newCheck.TargetVersion = "18", "19"
		newCheck.LastCheckedAt = new(metav1.NewTime(checked.Add(Interval)))
		newCheck.ValidUntil = new(metav1.NewTime(checked.Add(2 * Interval)))
		assert.Equal(t, newCheck, MostRecentStatus(merged, newCheck), "a genuinely newer check replaces all old observation metadata")
	}
	assert.Equal(t, "Ready", ready.State, "merging must not mutate immutable receipts")
	assert.Equal(t, checked.Truncate(time.Second), withdrawn.LastCheckedAt.Time)
}
