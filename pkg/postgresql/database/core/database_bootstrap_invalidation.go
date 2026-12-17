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
	"slices"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// prepareDatabaseWrites revokes obsolete grant proof before a provider write
// can erase its removal signal. Failed persistence blocks only affected writes.
func (r *databaseReconciliation) prepareDatabaseWrites(ctx context.Context, db *platformApi.PostgresDatabase, providerName, environmentName string, mode databaseMode) ([]platformApi.DatabaseDefinition, map[string]string, error) {
	snapshot := r.observeDatabaseFacts(ctx, db, providerName, environmentName, mode)
	r.databaseSnapshot = snapshot
	var invalid []dbtypes.DatabaseInstance
	blocked := make(map[string]string)
	for _, plan := range snapshot.plans {
		facts, decision := plan.facts, plan.decision
		switch decision.action {
		case invalidateDatabase:
			invalid = append(invalid, recordedBootstrapInstance(facts.recorded))
			blocked[facts.definition.Name] = "Waiting for the next reconciliation after privilege invalidation"
		case blockDatabase:
			blocked[facts.definition.Name] = decision.reason
		}
	}
	safety := r.withBootstrapInvalidations(databaseReadiness{invalidateBootstrap: invalid})
	for _, instance := range safety.invalidateBootstrap {
		blocked[instance.Name] = "Waiting for the next reconciliation after privilege invalidation"
	}
	persistErr := r.persistBootstrapInvalidations(ctx, db, safety.invalidateBootstrap)
	if persistErr != nil {
		for _, instance := range safety.invalidateBootstrap {
			blocked[instance.Name] = "Waiting to persist invalidated initial application privileges"
		}
	}
	eligible := make([]platformApi.DatabaseDefinition, 0, len(db.Spec.Databases))
	for _, definition := range db.Spec.Databases {
		if _, skip := blocked[definition.Name]; !skip {
			eligible = append(eligible, definition)
		}
	}
	if err := errors.Join(snapshot.err, persistErr); err != nil {
		return eligible, blocked, fmt.Errorf("preparing database bootstrap evidence: %w", err)
	}
	return eligible, blocked, nil
}

func (r *databaseReconciliation) persistBootstrapInvalidations(ctx context.Context, db *platformApi.PostgresDatabase, invalid []dbtypes.DatabaseInstance) error {
	if len(invalid) == 0 {
		return nil
	}
	return r.persistDatabaseSafety(ctx, db, databaseReadiness{invalidateBootstrap: invalid})
}

func (r *databaseReconciliation) persistDatabaseSafety(ctx context.Context, db *platformApi.PostgresDatabase, readiness databaseReadiness) error {
	readiness = r.withBootstrapInvalidations(readiness)
	next := db.DeepCopy()
	condition := metav1.Condition{Type: string(databasesReady), Status: metav1.ConditionFalse, Reason: string(reasonDatabaseReconcileFailed), Message: "Waiting for verified database safety state"}
	phase := provisioningDBPhase
	if hasCurrentReconcileFailure(db) {
		condition = *meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady))
		phase = failedDBPhase
	}
	if err := persistStatusWithDatabaseReadiness(ctx, r.rc.Client, r.rc.Metrics, next, databaseReadyForGeneration(db), conditionTypes(condition.Type), condition.Status, conditionReasons(condition.Reason), condition.Message, phase, readiness); err != nil {
		return err
	}
	db.Status, db.ResourceVersion = next.Status, next.ResourceVersion
	return nil
}

// withBootstrapInvalidations retains observed identities until this service
// pass ends, including when a publication fails or another writer restores the
// provider. Only a still-matching receipt can be revoked by an earlier fact.
func (r *databaseReconciliation) withBootstrapInvalidations(readiness databaseReadiness) databaseReadiness {
	if r.bootstrapInvalidations == nil {
		r.bootstrapInvalidations = make(map[dbtypes.DatabaseInstance]struct{})
	}
	for _, instance := range readiness.invalidateBootstrap {
		r.bootstrapInvalidations[instance] = struct{}{}
	}
	readiness.invalidateBootstrap = slices.Collect(maps.Keys(r.bootstrapInvalidations))
	return readiness
}

func recordedBootstrapInstance(row platformApi.DatabaseInfo) dbtypes.DatabaseInstance {
	instance := dbtypes.DatabaseInstance{Name: row.Name, UID: string(row.DatabaseUID)}
	if row.DatabaseRef != nil {
		instance.ResourceName = row.DatabaseRef.Name
	}
	return instance
}

func observedBootstrapInvalidations(observation dbtypes.Observation) []dbtypes.DatabaseInstance {
	var invalid []dbtypes.DatabaseInstance
	for _, actual := range observation.Databases {
		if actual.RemovalRequested {
			invalid = append(invalid, dbtypes.DatabaseInstance{Name: actual.Name, ResourceName: actual.ResourceName, UID: actual.UID})
		}
	}
	return invalid
}

// Only evidence matched to a completed active receipt enters the pass ledger.
// Keep the observed identity, since subsequent status publications may replace it.
func matchingBootstrapInvalidations(db *platformApi.PostgresDatabase, facts []dbtypes.DatabaseInstance) []dbtypes.DatabaseInstance {
	var invalid []dbtypes.DatabaseInstance
	for _, instance := range facts {
		for _, definition := range db.Spec.Databases {
			for _, row := range db.Status.Databases {
				if row.Name == definition.Name && row.DatabaseRef != nil && row.DatabaseUID != "" && recordedBootstrapInstance(row) == instance {
					invalid = append(invalid, instance)
				}
			}
		}
	}
	return invalid
}
