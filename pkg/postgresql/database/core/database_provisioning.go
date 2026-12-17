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

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// DatabaseProvisioner applies logical databases through a provider and
// observes the exact generations returned by that apply.
type DatabaseProvisioner interface {
	Inspect(ctx context.Context, target dbtypes.ProvisionerTarget, databases []dbtypes.DatabaseIdentity) (dbtypes.Observation, error)
	Apply(ctx context.Context, target dbtypes.ProvisionerTarget, desired []dbtypes.DesiredDatabase) (dbtypes.ApplyResult, error)
	Observe(ctx context.Context, target dbtypes.ProvisionerTarget, expected []dbtypes.ExpectedDatabase) (dbtypes.Observation, error)
}

// DatabaseCloser cannot provision or adopt provider resources.
type DatabaseCloser interface {
	CloseExisting(context.Context, dbtypes.ProvisionerTarget, dbtypes.CloseDatabase) (dbtypes.CloseResult, error)
}

type databaseProvisioningResult struct {
	bootstrapInvalidations []dbtypes.DatabaseInstance
	adopted                []string
	notReady               []string
	reasons                map[string]string
	bootstrap              []platformv1alpha1.DatabaseDefinition
	databaseUIDs           map[string]k8stypes.UID
	expected               []dbtypes.ExpectedDatabase
	ready                  map[string]bool
}

func reconcileObservedDatabaseProvisioning(ctx context.Context, provisioner DatabaseProvisioner, postgresDB *platformv1alpha1.PostgresDatabase, providerClusterName, environmentName string, current dbtypes.Observation, definitions []platformv1alpha1.DatabaseDefinition) (databaseProvisioningResult, error) {
	if provisioner == nil {
		return databaseProvisioningResult{reasons: databaseFailureReasons(postgresDB, "Database provisioner is not configured")}, fmt.Errorf("database provisioner is not configured")
	}
	target := databaseProvisionerTarget(postgresDB, providerClusterName)
	bootstrapCompleted := databaseBootstrapCompletion(postgresDB, current)
	result, err := reconcileDesiredDatabaseState(
		ctx,
		provisioner,
		target,
		desiredDatabasesForProvisioning(postgresDB, definitions, bootstrapCompleted, environmentName),
	)

	result.bootstrapInvalidations = matchingBootstrapInvalidations(postgresDB, append(result.bootstrapInvalidations, observedBootstrapInvalidations(current)...))
	if len(result.bootstrapInvalidations) > 0 {
		err = errors.Join(err, fmt.Errorf("observed provider database removal requires bootstrap invalidation"))
	}
	if err != nil {
		checked := make(map[string]bool, len(result.expected))
		for _, expected := range result.expected {
			checked[expected.Name] = true
		}
		for name, reason := range inspectedDatabaseFailures(postgresDB, current, nil, environmentName) {
			if _, failed := result.reasons[name]; !failed && !checked[name] {
				result.reasons[name] = reason
			}
		}
	}
	// Bootstrap evidence follows the last verified provider identity, never an
	// earlier Inspect snapshot which may have been replaced during Apply.
	completed := databaseBootstrapCompletionForUIDs(postgresDB, result.databaseUIDs)
	result.ready = make(map[string]bool, len(result.databaseUIDs))
	for _, database := range definitions {
		if _, verified := result.databaseUIDs[database.Name]; !verified {
			continue
		}
		if completed[database.Name] {
			result.ready[database.Name] = true
		} else {
			result.bootstrap = append(result.bootstrap, database)
		}
	}
	if err == nil {
		for _, database := range result.bootstrap {
			if bootstrapCompleted[database.Name] && database.AllowConnections != nil && !*database.AllowConnections {
				result.notReady = append(result.notReady, database.Name)
				result.reasons[database.Name] = "Waiting to open replacement database before initial application privileges"
			}
		}
	}
	return result, err
}

func databaseProvisionerTarget(
	postgresDB *platformv1alpha1.PostgresDatabase,
	providerClusterName string,
) dbtypes.ProvisionerTarget {
	return dbtypes.ProvisionerTarget{
		Namespace:            postgresDB.Namespace,
		PostgresDatabaseName: postgresDB.Name,
		PostgresDatabaseUID:  string(postgresDB.UID),
		ProviderClusterName:  providerClusterName,
	}
}

func reconcileDesiredDatabaseState(
	ctx context.Context,
	provisioner DatabaseProvisioner,
	target dbtypes.ProvisionerTarget,
	desired []dbtypes.DesiredDatabase,
) (databaseProvisioningResult, error) {
	applied, applyErr := provisioner.Apply(ctx, target, desired)
	var observed dbtypes.Observation
	var observeErr error
	if len(applied.Expected) > 0 {
		observed, observeErr = provisioner.Observe(ctx, target, applied.Expected)
	}

	result := databaseProvisioningResult{
		bootstrapInvalidations: append(applied.BootstrapInvalidations, observedBootstrapInvalidations(observed)...),
		adopted:                applied.Adopted,
		expected:               applied.Expected,
		reasons:                make(map[string]string),
		databaseUIDs:           make(map[string]k8stypes.UID),
	}
	byName := make(map[string]dbtypes.ObservedDatabase, len(observed.Databases))
	for _, database := range observed.Databases {
		byName[database.Name] = database
	}
	for _, expected := range applied.Expected {
		database, found := byName[expected.Name]
		switch {
		case !found || !database.Found:
			result.notReady = append(result.notReady, expected.Name)
			result.reasons[expected.Name] = reasonCNPGDatabaseNotFound
			if !found && observeErr != nil {
				result.reasons[expected.Name] = "Provider database readiness could not be verified"
			}
		case expected.UID == "" || database.UID == "" || database.UID != expected.UID:
			result.notReady = append(result.notReady, expected.Name)
			result.reasons[expected.Name] = "Waiting for the provider database instance validated by Apply"
		case database.ObservedGeneration != expected.Generation:
			result.notReady = append(result.notReady, expected.Name)
			result.reasons[expected.Name] = reasonCNPGDatabaseApplying
		case !database.Applied:
			result.notReady = append(result.notReady, expected.Name)
			if database.Message != "" {
				result.reasons[expected.Name] = database.Message
			} else {
				result.reasons[expected.Name] = reasonCNPGDatabaseApplying
			}
		default:
			result.databaseUIDs[expected.Name] = k8stypes.UID(database.UID)
		}
	}
	if applyErr != nil {
		if len(applied.Failures) > 0 {
			maps.Copy(result.reasons, applied.Failures)
		} else if failure, ok := errors.AsType[*dbtypes.DatabaseOperationError](applyErr); ok {
			result.reasons[failure.Database] = applyErr.Error()
		} else {
			for _, database := range desired {
				if _, verified := result.databaseUIDs[database.Name]; !verified {
					result.reasons[database.Name] = applyErr.Error()
				}
			}
		}
	}
	return result, errors.Join(applyErr, observeErr)
}

// Inspect facts survive an unsuccessful Apply, including a conflict. An absent
// or replaced provider cannot keep its previously published serving readiness.
func inspectedDatabaseFailures(postgresDB *platformv1alpha1.PostgresDatabase, observation dbtypes.Observation, inspectErr error, environment string) map[string]string {
	failures := make(map[string]string)
	for _, facts := range databaseFactsFromObservation(postgresDB, observation, inspectErr, environment) {
		if reason := providerDatabaseFailure(facts); reason != "" {
			failures[facts.definition.Name] = reason
		}
	}
	return failures
}

func desiredDatabasesForProvisioning(
	postgresDB *platformv1alpha1.PostgresDatabase,
	definitions []platformv1alpha1.DatabaseDefinition,
	bootstrapCompleted map[string]bool,
	providerClusterName string,
) []dbtypes.DesiredDatabase {
	desired := make([]dbtypes.DesiredDatabase, 0, len(definitions))
	for _, database := range definitions {
		allowConnections := cloneBool(database.AllowConnections)
		if allowConnections != nil && !*allowConnections && !bootstrapCompleted[database.Name] {
			// SOK must connect to a new database once to establish application
			// privileges. The requested false value is applied after that bootstrap.
			allowConnections = boolPointer(true)
		}
		desired = append(desired, desiredDatabase(postgresDB, database, allowConnections, providerClusterName))
	}
	return desired
}

func desiredDatabase(
	postgresDB *platformv1alpha1.PostgresDatabase,
	database platformv1alpha1.DatabaseDefinition,
	allowConnections *bool,
	providerClusterName string,
) dbtypes.DesiredDatabase {
	reclaim := dbtypes.ReclaimDelete
	if database.DeletionPolicy == deletionPolicyRetain {
		reclaim = dbtypes.ReclaimRetain
	}
	bootstrapUID := ""
	resourceName := cnpgDatabaseResourceName(postgresDB, database.Name, providerClusterName)
	for _, row := range postgresDB.Status.Databases {
		if row.Name == database.Name && row.DatabaseRef != nil && row.DatabaseRef.Name == resourceName {
			bootstrapUID = string(row.DatabaseUID)
		}
	}
	return dbtypes.DesiredDatabase{
		BootstrapUID: bootstrapUID,
		ResourceName: cnpgDatabaseResourceName(postgresDB, database.Name, providerClusterName),
		Name:         database.Name,
		Owner:        EffectiveRoleNames(database).Admin,
		Reclaim:      reclaim,
		Extensions:   append([]string(nil), database.Extensions...),
		Creation: dbtypes.DatabaseCreationOptions{
			Template:         database.Template,
			Encoding:         database.Encoding,
			Locale:           database.Locale,
			LocaleProvider:   database.LocaleProvider,
			LocaleCollate:    database.LocaleCollate,
			LocaleCType:      database.LocaleCType,
			ICULocale:        database.ICULocale,
			ICURules:         database.ICURules,
			BuiltinLocale:    database.BuiltinLocale,
			CollationVersion: database.CollationVersion,
		},
		Mutable: dbtypes.DatabaseMutableOptions{
			IsTemplate:       cloneBool(database.IsTemplate),
			AllowConnections: allowConnections,
			ConnectionLimit:  cloneInt32(database.ConnectionLimit),
			Tablespace:       database.Tablespace,
		},
	}
}

func databaseIdentities(postgresDB *platformv1alpha1.PostgresDatabase, providerClusterName string) []dbtypes.DatabaseIdentity {
	result := make([]dbtypes.DatabaseIdentity, 0, len(postgresDB.Spec.Databases))
	for _, database := range postgresDB.Spec.Databases {
		result = append(result, dbtypes.DatabaseIdentity{
			Name: database.Name, ResourceName: cnpgDatabaseResourceName(postgresDB, database.Name, providerClusterName),
		})
	}
	return result
}

func databaseBootstrapCompletion(
	postgresDB *platformv1alpha1.PostgresDatabase,
	observation dbtypes.Observation,
) map[string]bool {
	current := make(map[string]k8stypes.UID, len(observation.Databases))
	for _, database := range observation.Databases {
		if database.Found {
			current[database.Name] = k8stypes.UID(database.UID)
		}
	}
	return databaseBootstrapCompletionForUIDs(postgresDB, current)
}

func databaseBootstrapCompletionForUIDs(postgresDB *platformv1alpha1.PostgresDatabase, current map[string]k8stypes.UID) map[string]bool {
	result := make(map[string]bool, len(postgresDB.Status.Databases))
	for _, database := range postgresDB.Status.Databases {
		if databaseProvisioned(database) && database.DatabaseUID != "" && database.DatabaseUID == current[database.Name] {
			result[database.Name] = true
		}
	}
	return result
}

func requiresClosedDatabaseFinalization(databases []platformv1alpha1.DatabaseDefinition) bool {
	for _, database := range databases {
		if database.AllowConnections != nil && !*database.AllowConnections {
			return true
		}
	}
	return false
}

func bootstrapDatabaseReasons(databases []platformv1alpha1.DatabaseDefinition) map[string]string {
	reasons := make(map[string]string, len(databases))
	for _, database := range databases {
		reasons[database.Name] = "Waiting for initial application privileges"
	}
	return reasons
}

// privilegeReconciliationDatabases keeps bootstrap selection and the deliberate
// all-database retry after a stale terminal failure consistent across phases.
func privilegeReconciliationDatabases(postgresDB *platformv1alpha1.PostgresDatabase, bootstrap []platformv1alpha1.DatabaseDefinition, retryAfterStaleFailure bool) []platformv1alpha1.DatabaseDefinition {
	if len(bootstrap) > 0 || !retryAfterStaleFailure {
		return bootstrap
	}
	return postgresDB.Spec.Databases
}

// databaseReadinessReasons combines provider and privilege proofs. A converged
// provider row still waits for outstanding grants; concrete provider failures
// retain their more specific messages.
func databaseReadinessReasons(result databaseProvisioningResult, privilegeDatabases []platformv1alpha1.DatabaseDefinition) map[string]string {
	reasons := bootstrapDatabaseReasons(result.bootstrap)
	for _, database := range privilegeDatabases {
		if _, bootstrap := reasons[database.Name]; !bootstrap {
			reasons[database.Name] = "Waiting for application privileges"
		}
	}
	maps.Copy(reasons, result.reasons)
	return reasons
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	return boolPointer(*value)
}

func boolPointer(value bool) *bool {
	return &value
}

func cloneInt32(value *int32) *int32 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
