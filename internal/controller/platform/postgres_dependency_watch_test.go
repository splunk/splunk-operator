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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgfixture "github.com/splunk/splunk-operator/internal/testutil/postgres"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

type fastCNPGMonitorManager struct{ ctrl.Manager }

func (m fastCNPGMonitorManager) Add(r manager.Runnable) error {
	if monitor, ok := r.(*cnpgDependencyMonitor); ok {
		monitor.interval = 10 * time.Millisecond
	}
	return m.Manager.Add(r)
}

func TestCNPGMonitorReachesControllerQueue(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS for controller queue envtest")
	}
	output, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/cloudnative-pg/cloudnative-pg").Output()
	require.NoError(t, err)
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases"), filepath.Join(strings.TrimSpace(string(output)), "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, platformApi.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	for _, ns := range []string{"managed", "outside"} {
		require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	}
	parent := &platformApi.PostgresCluster{Name: "primary", Namespace: "managed", Spec: platformApi.PostgresClusterSpec{Class: "unused", Images: pgfixture.Images()}}
	require.NoError(t, c.Create(t.Context(), parent))
	parent.Status.Phase = new("Ready")
	require.NoError(t, c.Status().Update(t.Context(), parent))
	for _, ns := range []string{"managed", "outside"} {
		db := &platformApi.PostgresDatabase{Name: "failed", Namespace: ns, Finalizers: []string{postgresDatabaseFinalizer}, Spec: platformApi.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "primary"}, Databases: []platformApi.DatabaseDefinition{{Name: "app"}}}}
		require.NoError(t, c.Create(t.Context(), db))
		db.Status = platformApi.PostgresDatabaseStatus{Phase: new("Failed"), ObservedGeneration: new(db.Generation), ReconcileFailureType: "Privileges", Conditions: []metav1.Condition{{Type: "PrivilegesReady", Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailure", ObservedGeneration: db.Generation, LastTransitionTime: metav1.Now()}}}
		require.NoError(t, c.Status().Update(t.Context(), db))
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0", Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{"managed": {}}}, Controller: controllerconfig.Controller{SkipNameValidation: new(true)}})
	require.NoError(t, err)
	var available atomic.Bool
	available.Store(true)
	var reconciles atomic.Int64
	zeroID := controller.ReconcileIDFromContext(t.Context())
	dependency := cnpgDependencyFunc(func(ctx context.Context) error {
		if controller.ReconcileIDFromContext(ctx) != zeroID {
			reconciles.Add(1)
		}
		if !available.Load() {
			return fmt.Errorf("controller unavailable")
		}
		return nil
	})
	require.NoError(t, (&PostgresDatabaseReconciler{Client: mgr.GetClient(), Scheme: scheme, Recorder: mgr.GetEventRecorderFor("cnpg-queue-test"), CNPGAvailability: dependency}).SetupWithManager(fastCNPGMonitorManager{mgr}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("manager did not stop")
		}
	})
	key := client.ObjectKey{Namespace: "managed", Name: "failed"}
	hasCondition := func(want metav1.ConditionStatus) bool {
		db := new(platformApi.PostgresDatabase)
		if c.Get(t.Context(), key, db) != nil {
			return false
		}
		condition := meta.FindStatusCondition(db.Status.Conditions, "CNPGAvailable")
		return condition != nil && condition.Status == want && db.Status.Phase != nil && *db.Status.Phase == "Failed"
	}
	// Deterministic monitor tests cover unchanged-health suppression. This
	// integration test checks transition delivery through the production builder.
	require.Eventually(t, func() bool { return hasCondition(metav1.ConditionTrue) }, 10*time.Second, 10*time.Millisecond)
	for range 2 {
		for _, health := range []bool{false, true} {
			count := reconciles.Load()
			available.Store(health)
			want := metav1.ConditionFalse
			if health {
				want = metav1.ConditionTrue
			}
			require.Eventually(t, func() bool { return hasCondition(want) }, 2*time.Second, 10*time.Millisecond, "raw-source events must bypass the controllers' global generic-event filter, without waiting for the 30s blocked retry")
			require.Greater(t, reconciles.Load(), count)
		}
	}
	outside := new(platformApi.PostgresDatabase)
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "outside", Name: "failed"}, outside))
	require.Nil(t, meta.FindStatusCondition(outside.Status.Conditions, "CNPGAvailable"), "fanout must respect the manager's watched namespaces")
}
