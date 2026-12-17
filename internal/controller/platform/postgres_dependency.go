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
	"errors"
	"fmt"
	"time"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	clustercore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core"
	dbcore "github.com/splunk/splunk-operator/pkg/postgresql/database/core"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const cnpgDependencyRetry = 30 * time.Second

type cnpgDependency interface{ Check(context.Context) error }

// An unavailable controller blocks mutation, not the last verified serving state.
func checkCNPGDependency(ctx context.Context, c client.Client, dependency cnpgDependency, key client.ObjectKey, object client.Object) (ctrl.Result, bool, error) {
	if dependency == nil {
		return ctrl.Result{}, false, nil
	}
	if err := c.Get(ctx, key, object); err != nil {
		return ctrl.Result{}, true, client.IgnoreNotFound(err)
	}
	dependencyErr := dependency.Check(ctx)
	var statusErr error
	switch cr := object.(type) {
	case *platformApi.PostgresCluster:
		statusErr = clustercore.ReportCNPGAvailability(ctx, c, cr, dependencyErr)
	case *platformApi.PostgresDatabase:
		statusErr = dbcore.ReportCNPGAvailability(ctx, c, cr, dependencyErr)
	}
	if dependencyErr != nil {
		return ctrl.Result{RequeueAfter: cnpgDependencyRetry}, true, statusErr
	}
	// A failed health publication must not prevent independently required closure.
	return ctrl.Result{}, false, statusErr
}

// A terminal domain error must not suppress retry of an independent status write.
func combineCNPGDependencyError(dependencyErr, reconcileErr error) error {
	if dependencyErr != nil && errors.Is(reconcileErr, reconcile.TerminalError(nil)) {
		// Keep the diagnosis, but wrap only the retryable publication error:
		// controller-runtime treats any wrapped terminal marker as terminal.
		return fmt.Errorf("recording CNPG availability: %w; PostgreSQL reconciliation: %v", dependencyErr, reconcileErr)
	}
	return errors.Join(dependencyErr, reconcileErr)
}
