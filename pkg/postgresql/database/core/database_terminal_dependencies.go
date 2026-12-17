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
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *databaseReconciliation) observeTerminalServingDependencies(ctx context.Context) (databaseReadiness, error) {
	snapshot := r.observeDatabaseFacts(ctx, r.db, r.providerClusterName, r.databaseEnvironmentName, terminalDatabaseMode)
	readiness := decisionsReadiness(snapshot.plans, true)
	var readErrors []error
	for _, plan := range snapshot.plans {
		facts := plan.facts
		if facts.servingEligible {
			readErrors = append(readErrors, facts.err)
		}
	}
	if len(readiness.failures) > 0 || len(readiness.verified) > 0 {
		readErrors = append(readErrors, snapshot.err)
	}
	return readiness, errors.Join(readErrors...)

}

func hasCurrentScopedTerminalFailure(db *platformApi.PostgresDatabase) bool {
	failure := meta.FindStatusCondition(db.Status.Conditions, string(privilegesReady))
	return hasCurrentReconcileFailure(db) && failure != nil && failure.Reason == string(reasonPrivilegesTerminalFailureScoped)
}

func observeServingCredentials(ctx context.Context, reader client.Reader, database *platformApi.PostgresDatabase, definition platformApi.DatabaseDefinition) (string, error) {
	admin, rw := ResolveSecretNames(database.Name, definition)
	roles := EffectiveRoleNames(definition)
	for _, credential := range []struct{ role, name string }{{roles.Admin, admin}, {roles.RW, rw}} {
		var secret *corev1.Secret
		var err error
		if definition.PasswordConfig != nil {
			secret, err = readExternalRoleSecret(ctx, reader, database, credential.name)
		} else {
			secret, err = readProvisionedRoleSecret(ctx, reader, database, credential.role, credential.name)
		}
		if err == nil {
			if secret.DeletionTimestamp != nil {
				return fmt.Sprintf("Serving Secret %s is being deleted", credential.name), nil
			}
			if definition.PasswordConfig != nil {
				err = ValidateExternalDatabaseSecret(secret, credential.name, credential.role)
			} else {
				err = validateManagedRoleSecret(database, credential.role, credential.name, secret)
			}
		}
		if err != nil {
			if chooseSecretError(err) != nil {
				return err.Error(), nil
			}
			return err.Error(), fmt.Errorf("reading terminal serving credential %s: %w", credential.name, err)
		}
	}
	return "", nil
}

func (r *databaseReconciliation) observeServingConfigMap(ctx context.Context, database *platformApi.PostgresDatabase, definition platformApi.DatabaseDefinition, row platformApi.DatabaseInfo) (string, error) {
	if row.ConfigMapRef == nil || row.ConfigMapRef.Name == "" {
		return "Serving database has no published ConfigMap reference", nil
	}
	config := new(corev1.ConfigMap)
	if err := r.rc.Client.Get(ctx, client.ObjectKey{Namespace: database.Namespace, Name: row.ConfigMapRef.Name}, config); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("Serving ConfigMap %s is missing", row.ConfigMapRef.Name), nil
		}
		return err.Error(), fmt.Errorf("reading terminal serving ConfigMap %s: %w", row.ConfigMapRef.Name, err)
	}
	if config.DeletionTimestamp != nil {
		return fmt.Sprintf("Serving ConfigMap %s is being deleted", config.Name), nil
	}
	if err := validateResourceAdoption(config, database, config.Data[ConfigMapKeyDatabaseName] == definition.Name); err != nil {
		return err.Error(), nil
	}
	if r.cnpgCluster == nil {
		return "Serving connection metadata has no verified provider", nil
	}
	endpoints, err := resolveClusterEndpoints(r.clusterFacts.ConnectionPoolerStatus, r.cnpgCluster, database.Namespace)
	if err != nil {
		return err.Error(), nil
	}
	expected, _, err := buildDatabaseConfigMapDataForDatabase(definition, endpoints)
	if err != nil {
		return err.Error(), nil
	}
	for _, key := range []string{ConfigMapKeyDatabaseName, ConfigMapKeyAdminUser, ConfigMapKeyRWUser} {
		if config.Data[key] != expected[key] {
			return fmt.Sprintf("Serving ConfigMap %s has invalid %s", config.Name, key), nil
		}
	}
	if !pgconninfo.EndpointDataMatches(config.Data, expected) {
		return fmt.Sprintf("Serving ConfigMap %s does not match the verified provider endpoints", config.Name), nil
	}
	return "", nil
}
