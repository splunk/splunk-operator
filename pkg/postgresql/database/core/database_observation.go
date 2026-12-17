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

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
)

type databaseMode uint8

const (
	normalDatabaseMode databaseMode = iota
	terminalDatabaseMode
)

type databaseAction uint8

const (
	blockDatabase databaseAction = iota
	invalidateDatabase
	applyDatabase
	closeExistingDatabase
)

type databaseFacts struct {
	definition        platformApi.DatabaseDefinition
	recorded          platformApi.DatabaseInfo
	provider          dbtypes.ObservedDatabase
	read              bool
	resourceName      string
	servingEligible   bool
	roleFailure       string
	credentialFailure string
	bundleFailure     string
	err               error
}

type databaseDecision struct {
	action databaseAction
	ready  bool
	reason string
}

// decideDatabase is shared by normal execution, terminal serving observation
// and terminal closure. Facts never themselves authorize a later write.
func decideDatabase(f databaseFacts, mode databaseMode) databaseDecision {
	knownUID := f.recorded.DatabaseUID != "" && f.recorded.DatabaseRef != nil && f.recorded.DatabaseRef.Name == f.resourceName
	if f.read && f.provider.RemovalRequested && knownUID && string(f.recorded.DatabaseUID) == f.provider.UID {
		return databaseDecision{action: invalidateDatabase, reason: "Database removal invalidated initial application privileges"}
	}
	d := databaseDecision{action: applyDatabase, reason: providerDatabaseFailure(f)}
	if !f.read || f.provider.Terminating || f.provider.Found && !f.provider.IdentityValid {
		d.action = blockDatabase
	}
	if d.reason == "" {
		switch {
		case f.roleFailure != "":
			d.reason = f.roleFailure
		case f.credentialFailure != "":
			d.reason = f.credentialFailure
		case f.bundleFailure != "":
			d.reason = f.bundleFailure
		case !knownUID:
			d.reason = "Waiting for initial application privileges"
		default:
			d.ready = true
		}
	}
	if mode == terminalDatabaseMode {
		d.action = blockDatabase
		closing := f.definition.AllowConnections != nil && !*f.definition.AllowConnections
		identityMatches := f.recorded.DatabaseRef == nil || f.recorded.DatabaseRef.Name == f.resourceName
		uidMatches := !knownUID || string(f.recorded.DatabaseUID) == f.provider.UID
		if closing && f.read && f.provider.Found && f.provider.IdentityValid && f.provider.Owned && !f.provider.Terminating && !f.provider.RemovalRequested && identityMatches && uidMatches && f.provider.UID != "" {
			d.action = closeExistingDatabase
		}
		if !f.servingEligible {
			d.ready = false
		}
		if f.provider.Found && !f.provider.Owned {
			d.ready = false
			if d.reason == "" {
				d.reason = "Provider database is not controlled by this PostgresDatabase"
			}
		}
	}
	return d
}

func providerDatabaseFailure(f databaseFacts) string {
	switch {
	case !f.read:
		return "Provider database readiness could not be verified"
	case !f.provider.Found:
		return reasonCNPGDatabaseNotFound
	case f.provider.Terminating:
		return "CNPG Database is being deleted"
	case !f.provider.IdentityValid:
		if f.provider.Message != "" {
			return f.provider.Message
		}
		return "Provider database identity could not be verified"
	case f.recorded.DatabaseRef != nil && f.recorded.DatabaseRef.Name != f.resourceName || f.recorded.DatabaseUID != "" && string(f.recorded.DatabaseUID) != f.provider.UID:
		return "Provider database identity changed"
	case f.provider.RemovalRequested:
		return "CNPG Database is configured for removal"
	case !f.provider.Applied:
		if f.provider.Message != "" {
			return f.provider.Message
		}
		return reasonCNPGDatabaseApplying
	case f.recorded.DatabaseUID != "" && f.definition.AllowConnections != nil && !*f.definition.AllowConnections && !f.provider.ConnectionsClosed:
		return "Waiting for CNPG to apply the requested closed database state"
	default:
		return ""
	}
}

type databasePlan struct {
	facts    databaseFacts
	decision databaseDecision
}

type databaseSnapshot struct {
	plans       []databasePlan
	observation dbtypes.Observation
	err         error
}

func (r *databaseReconciliation) observeDatabaseFacts(ctx context.Context, db *platformApi.PostgresDatabase, provider, environment string, mode databaseMode) databaseSnapshot {
	snapshot := databaseSnapshot{}
	if r.rc.DatabaseProvisioner == nil {
		snapshot.err = fmt.Errorf("database provisioner is not configured for database inspection")
	} else {
		snapshot.observation, snapshot.err = r.rc.DatabaseProvisioner.Inspect(ctx, databaseProvisionerTarget(db, provider), databaseIdentities(db, environment))
	}
	facts := databaseFactsFromObservation(db, snapshot.observation, snapshot.err, environment)
	for i := range facts {
		f := &facts[i]
		definition, row := f.definition, f.recorded
		completed := row.DatabaseRef != nil && row.DatabaseRef.Name != "" && row.DatabaseUID != ""
		if mode == normalDatabaseMode || completed {
			request := *db
			request.Spec.Databases = []platformApi.DatabaseDefinition{definition}
			if gate := evaluateRoleGate(&request, r.clusterFacts.ManagedRolesStatus); gate.State != roleGateProceed {
				f.roleFailure = gate.Message
			}
			f.credentialFailure, f.err = observeServingCredentials(ctx, r.rc.Client, db, definition)
			if f.credentialFailure == "" {
				var err error
				f.bundleFailure, err = r.observeServingConfigMap(ctx, db, definition, row)
				f.err = errors.Join(f.err, err)
			}
		}
		snapshot.plans = append(snapshot.plans, databasePlan{facts: *f, decision: decideDatabase(*f, mode)})
	}
	return snapshot
}

func databaseFactsFromObservation(db *platformApi.PostgresDatabase, observation dbtypes.Observation, inspectErr error, environment string) []databaseFacts {
	observed := make(map[string]dbtypes.ObservedDatabase, len(observation.Databases))
	for _, actual := range observation.Databases {
		observed[actual.Name] = actual
	}
	rows := make(map[string]platformApi.DatabaseInfo, len(db.Status.Databases))
	for _, row := range db.Status.Databases {
		rows[row.Name] = row
	}
	failed := currentTerminalDatabaseFailures(db)
	facts := make([]databaseFacts, 0, len(db.Spec.Databases))
	for _, definition := range db.Spec.Databases {
		actual, read := observed[definition.Name]
		row := rows[definition.Name]
		_, blocked := failed[definition.Name]
		completed := row.DatabaseRef != nil && row.DatabaseRef.Name != "" && row.DatabaseUID != ""
		f := databaseFacts{definition: definition, recorded: row, provider: actual, read: read, resourceName: cnpgDatabaseResourceName(db, definition.Name, environment), servingEligible: !blocked && (row.Ready || hasCurrentScopedTerminalFailure(db) && completed)}
		if !read && inspectErr == nil {
			f.read = true
		}
		facts = append(facts, f)
	}
	return facts
}

func decisionsReadiness(plans []databasePlan, servingOnly bool) databaseReadiness {
	r := databaseReadiness{failures: make(map[string]string), verified: make(map[string]bool)}
	for _, plan := range plans {
		f, d := plan.facts, plan.decision
		if d.action == invalidateDatabase {
			r.invalidateBootstrap = append(r.invalidateBootstrap, recordedBootstrapInstance(f.recorded))
		}
		if servingOnly && !f.servingEligible {
			continue
		}
		if d.ready {
			r.verified[f.definition.Name] = true
		} else if d.reason != "" {
			r.failures[f.definition.Name] = d.reason
		}
	}
	return r
}
