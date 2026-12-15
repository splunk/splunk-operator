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

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	readinessadapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/readiness"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// PostgresBlueGreenReadinessReconciler wires advisory monitoring into an independent
// queue. Background SQL is owned by Poller and never occupies reconciliation.
type PostgresBlueGreenReadinessReconciler struct {
	Observer    *readinessadapter.Observer
	Poller      *readinessadapter.Poller
	pollerClock clock.WithTicker
	newQueue    func(string, workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request]
}

func (r *PostgresBlueGreenReadinessReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.Observer.Apply(ctx, req.NamespacedName)
}

func (r *PostgresBlueGreenReadinessReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Observer.APIReader = mgr.GetAPIReader()
	if r.Poller == nil {
		options := readinessadapter.PollerOptions{Reader: mgr.GetClient(), WaitForCacheSync: mgr.GetCache().WaitForCacheSync, Clock: r.pollerClock}
		if r.newQueue != nil {
			options.NewQueue = func() workqueue.TypedRateLimitingInterface[reconcile.Request] {
				return r.newQueue("postgres-blue-green-poller", workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			}
		}
		r.Poller = readinessadapter.NewPoller(r.Observer, options)
	}
	r.Observer.Schedule = r.Poller.Schedule
	if err := mgr.Add(r.Poller); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("postgres-blue-green-readiness").
		WatchesRawSource(source.Channel(r.Poller.Events(), &handler.EnqueueRequestForObject{})).
		For(&platformv1alpha1.PostgresCluster{}, builder.WithPredicates(r.Observer.ParentPredicate())).
		Watches(&platformv1alpha1.PostgresClusterClass{}, handler.EnqueueRequestsFromMapFunc(r.Observer.MapDependency), builder.WithPredicates(readinessadapter.DependencyPredicate())).
		Watches(&platformv1alpha1.PostgresDatabase{}, handler.EnqueueRequestsFromMapFunc(r.Observer.MapDependency), builder.WithPredicates(readinessadapter.DependencyPredicate())).
		Watches(&cnpgv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.Observer.MapDependency), builder.WithPredicates(readinessadapter.DependencyPredicate())).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.Observer.MapDependency), builder.WithPredicates(readinessadapter.DependencyPredicate())).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.Observer.MapDependency), builder.WithPredicates(readinessadapter.DependencyPredicate())).
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(r.Observer.MapDependency), builder.WithPredicates(readinessadapter.DependencyPredicate())).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).Complete(r)
}
