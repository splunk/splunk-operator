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

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func testCNPGMonitor(t *testing.T, available *bool) *cnpgDependencyMonitor {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, platformApi.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&platformApi.PostgresDatabase{Name: "one", Namespace: "managed"},
		&platformApi.PostgresDatabase{Name: "two", Namespace: "managed"},
	).Build()
	return &cnpgDependencyMonitor{reader: c, dependency: cnpgDependencyFunc(func(context.Context) error {
		if !*available {
			return fmt.Errorf("unavailable")
		}
		return nil
	}), list: &platformApi.PostgresDatabaseList{}, events: make(chan event.GenericEvent, 2)}
}

func TestCNPGMonitorQueuesOnlyTransitions(t *testing.T) {
	available := true
	m := testCNPGMonitor(t, &available)
	require.True(t, m.NeedLeaderElection())
	for range 3 {
		require.NoError(t, m.poll(t.Context()))
	}
	require.Empty(t, m.events, "unchanged healthy polling must not reconcile resources")
	for _, health := range []bool{false, true, false, true} {
		available = health
		require.NoError(t, m.poll(t.Context()))
		require.Len(t, m.events, 2, "loss and restoration must wake existing resources")
		names := []string{(<-m.events).Object.GetName(), (<-m.events).Object.GetName()}
		require.ElementsMatch(t, []string{"one", "two"}, names)
		require.NoError(t, m.poll(t.Context()))
		require.Empty(t, m.events, "an unchanged probe must not cause status churn")
	}
}

func TestCNPGMonitorInitialUnavailableQueues(t *testing.T) {
	for _, kind := range []string{"cluster", "database"} {
		t.Run(kind, func(t *testing.T) {
			available := false
			m := testCNPGMonitor(t, &available)
			if kind == "cluster" {
				c := m.reader.(client.Client)
				for _, name := range []string{"one", "two"} {
					require.NoError(t, c.Create(t.Context(), &platformApi.PostgresCluster{Name: name, Namespace: "managed"}))
				}
				m.list = &platformApi.PostgresClusterList{}
			}
			require.NoError(t, m.poll(t.Context()))
			require.Len(t, m.events, 2, "initial resource reconciles may have observed healthy before this first probe")
		})
	}
}

func TestCNPGMonitorRetriesListFailure(t *testing.T) {
	available := true
	m := testCNPGMonitor(t, &available)
	require.NoError(t, m.poll(t.Context()))
	base := m.reader.(client.WithWatch)
	fail := true
	m.reader = interceptor.NewClient(base, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if fail {
			return fmt.Errorf("temporary list failure")
		}
		return c.List(ctx, list, opts...)
	}})
	available = false
	require.ErrorContains(t, m.poll(t.Context()), "temporary list failure")
	require.Empty(t, m.events)
	fail = false
	require.NoError(t, m.poll(t.Context()))
	require.Len(t, m.events, 2, "a failed fanout must not consume the transition")
}

func TestCNPGMonitorCancellationDoesNotLoseTransition(t *testing.T) {
	available := true
	m := testCNPGMonitor(t, &available)
	require.NoError(t, m.poll(t.Context()))
	available = false
	m.events = make(chan event.GenericEvent, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.poll(ctx) }()
	require.Eventually(t, func() bool { return len(m.events) == 1 }, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("fanout ignored cancellation")
	}
	m.events = make(chan event.GenericEvent, 2)
	require.NoError(t, m.poll(t.Context()))
	require.Len(t, m.events, 2, "an interrupted fanout must retry the whole transition")
}
