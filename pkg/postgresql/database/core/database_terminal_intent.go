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
package core

import (
	"context"
	"errors"
	"fmt"
	"maps"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *databaseReconciliation) reconcileTerminalClosedState(ctx context.Context, providerName, environmentName string) (ctrl.Result, error) {
	if !requiresClosedDatabaseFinalization(r.db.Spec.Databases) {
		return ctrl.Result{}, nil
	}
	current, err := currentTerminalClosureIntent(ctx, r.rc.APIReader, r.db)
	if err != nil {
		return ctrl.Result{}, err
	}
	if current == nil {
		return ctrl.Result{Requeue: true}, nil
	}
	carryTerminalFailureEvidence(current, r.db)
	_, blocked, prepareErr := r.prepareDatabaseWrites(ctx, current, providerName, environmentName, terminalDatabaseMode)
	readiness := decisionsReadiness(r.databaseSnapshot.plans, true)
	// Closing may withdraw serving evidence; positive recovery remains owned by
	// the terminal serving observation, including after an initial grant failure.
	readiness.verified = nil
	var executionErrors []error
	executionErrors = append(executionErrors, prepareErr)
	for _, plan := range r.databaseSnapshot.plans {
		facts := plan.facts
		if facts.servingEligible {
			executionErrors = append(executionErrors, facts.err)
		}
	}
	pending, stale := len(readiness.failures) > 0 || len(readiness.invalidateBootstrap) > 0, false
	executor := terminalClosureExecutor{reader: r.rc.APIReader, closer: r.rc.DatabaseCloser, request: current, target: databaseProvisionerTarget(current, providerName), providerUID: string(r.providerUID)}
	for _, plan := range r.databaseSnapshot.plans {
		facts := plan.facts
		if facts.definition.AllowConnections == nil || *facts.definition.AllowConnections {
			continue
		}
		if _, skip := blocked[facts.definition.Name]; skip {
			pending = true
			continue
		}
		if plan.decision.action != closeExistingDatabase {
			pending = true
			continue
		}
		executed := executor.close(ctx, facts)
		executionErrors = append(executionErrors, executed.err)
		if executed.providerFailure != nil {
			failed := databaseReadinessForProviderFailure(current, executed.providerFailure.Error(), executed.destroyed)
			maps.Copy(readiness.failures, failed.failures)
			readiness.invalidateBootstrap = append(readiness.invalidateBootstrap, failed.invalidateBootstrap...)
			executionErrors = append(executionErrors, executed.providerFailure)
			break
		}
		if executed.stale {
			stale = true
			break
		}
		closed, err := executed.closed, executed.err
		readiness.invalidateBootstrap = append(readiness.invalidateBootstrap, matchingBootstrapInvalidations(current, closed.BootstrapInvalidations)...)
		if closed.Pending || err != nil {
			pending = true
			readiness.failures[facts.definition.Name] = "Waiting for verified CNPG database closure"
		}
	}
	readiness = r.withBootstrapInvalidations(readiness)
	if len(readiness.invalidateBootstrap) > 0 || len(readiness.failures) > 0 || len(readiness.verified) > 0 {
		statusErr := r.persistDatabaseSafety(ctx, current, readiness)
		executionErrors = append(executionErrors, statusErr)
		if statusErr == nil {
			r.db.Status, r.db.ResourceVersion = current.Status, current.ResourceVersion
		}
	}
	if err := errors.Join(executionErrors...); err != nil {
		return ctrl.Result{}, err
	}
	if stale {
		return ctrl.Result{Requeue: true}, nil
	}
	if pending {
		return ctrl.Result{RequeueAfter: retryDelay}, nil
	}
	return ctrl.Result{}, nil

}

// terminalClosureExecutor receives no general provisioner or SQL-grant port.
type terminalClosureExecutor struct {
	reader      client.Reader
	closer      DatabaseCloser
	request     *platformApi.PostgresDatabase
	target      dbtypes.ProvisionerTarget
	providerUID string
}

type terminalClosureExecution struct {
	closed          dbtypes.CloseResult
	stale           bool
	providerFailure error
	destroyed       bool
	err             error
}

func (e terminalClosureExecutor) close(ctx context.Context, facts databaseFacts) terminalClosureExecution {
	latest, err := currentTerminalClosureIntent(ctx, e.reader, e.request)
	if err != nil {
		return terminalClosureExecution{err: err}
	}
	if latest == nil {
		return terminalClosureExecution{stale: true}
	}
	if e.closer == nil {
		return terminalClosureExecution{err: fmt.Errorf("database closer is not configured")}
	}
	provider := new(cnpgv1.Cluster)
	if err := e.reader.Get(ctx, client.ObjectKey{Name: e.target.ProviderClusterName, Namespace: e.target.Namespace}, provider); err != nil {
		return terminalClosureExecution{providerFailure: err, destroyed: apierrors.IsNotFound(err)}
	}
	if provider.DeletionTimestamp != nil || e.providerUID != "" && string(provider.UID) != e.providerUID {
		return terminalClosureExecution{providerFailure: fmt.Errorf("authoritative provider identity is unavailable or changed before database closure"), destroyed: true}
	}
	closed, err := e.closer.CloseExisting(ctx, e.target, dbtypes.CloseDatabase{
		Instance:        dbtypes.DatabaseInstance{Name: facts.definition.Name, ResourceName: facts.resourceName, UID: facts.provider.UID},
		ResourceVersion: facts.provider.ResourceVersion, RequestGeneration: e.request.Generation, ProviderUID: string(provider.UID),
	})
	if unavailable, ok := errors.AsType[*dbtypes.ProviderObservationError](err); ok {
		return terminalClosureExecution{closed: closed, providerFailure: unavailable, destroyed: unavailable.Destroyed}
	}
	return terminalClosureExecution{closed: closed, err: err}
}

func currentTerminalClosureIntent(ctx context.Context, reader client.Reader, expected *platformApi.PostgresDatabase) (*platformApi.PostgresDatabase, error) {
	if reader == nil {
		return nil, fmt.Errorf("uncached PostgresDatabase reader is not configured for terminal closure")
	}
	if expected.UID == "" {
		return nil, fmt.Errorf("PostgresDatabase %s/%s has no UID for terminal closure", expected.Namespace, expected.Name)
	}
	current := new(platformApi.PostgresDatabase)
	if err := reader.Get(ctx, client.ObjectKeyFromObject(expected), current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading current PostgresDatabase intent before terminal closure: %w", err)
	}
	if current.UID == "" {
		return nil, fmt.Errorf("current PostgresDatabase %s/%s has no UID for terminal closure", expected.Namespace, expected.Name)
	}
	if current.UID != expected.UID || current.Generation != expected.Generation || current.DeletionTimestamp != nil {
		return nil, nil
	}
	return current, nil
}
