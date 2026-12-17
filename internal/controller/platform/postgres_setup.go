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
	"fmt"

	readinessadapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/readiness"
	identityadapter "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/identity"
	pgprometheus "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/prometheus"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	ctrl "sigs.k8s.io/controller-runtime"
)

// SetupPostgresControllers registers PostgreSQL controllers and background work.
// The caller owns the PostgresController feature gate and metric registration.
func SetupPostgresControllers(mgr ctrl.Manager, metrics ports.Recorder) error {
	identityResolver := identityadapter.NewIdentityResolver()
	if err := mgr.Add(pgprometheus.NewFleetCollector(mgr.GetClient(), metrics)); err != nil {
		return fmt.Errorf("register PostgreSQL fleet metrics collector: %w", err)
	}

	if err := (&PostgresDatabaseReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorderFor("postgresdatabase-controller"),
		Metrics:          metrics,
		IdentityResolver: identityResolver,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create PostgresDatabase controller: %w", err)
	}

	if err := (&PostgresBlueGreenReadinessReconciler{
		Observer: &readinessadapter.Observer{Client: mgr.GetClient(), IdentityResolver: identityResolver},
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create PostgresBlueGreenReadiness controller: %w", err)
	}

	if err := (&PostgresClusterReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorderFor("postgrescluster-controller"),
		Metrics:          metrics,
		IdentityResolver: identityResolver,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create PostgresCluster controller: %w", err)
	}
	return nil
}
