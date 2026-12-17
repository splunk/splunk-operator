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

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	sharedreconcile "github.com/splunk/splunk-operator/pkg/postgresql/shared/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func ReportCNPGAvailability(ctx context.Context, c client.Client, database *platformApi.PostgresDatabase, dependencyErr error) error {
	if dependencyErr != nil && database.DeletionTimestamp == nil {
		if _, err := initializePendingPhase(ctx, c, database); err != nil {
			return err
		}
	}
	before := database.DeepCopy()
	withdrawDatabaseReadiness(database, currentTerminalDatabaseFailures(database))
	return sharedreconcile.RecordCNPGAvailabilityFrom(ctx, c, before, database, &database.Status.Conditions, dependencyErr)
}
