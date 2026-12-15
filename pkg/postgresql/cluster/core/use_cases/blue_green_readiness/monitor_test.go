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
