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
package cnpg

import (
	"context"
	"fmt"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DatabaseCloser has no create, adoption or SQL-grant operation.
type DatabaseCloser struct {
	client client.Client
	reader client.Reader
}

func NewDatabaseCloser(c client.Client, reader client.Reader) *DatabaseCloser {
	return &DatabaseCloser{client: c, reader: reader}
}

func (c *DatabaseCloser) CloseExisting(ctx context.Context, target dbtypes.ProvisionerTarget, request dbtypes.CloseDatabase) (dbtypes.CloseResult, error) {
	result := dbtypes.CloseResult{Pending: true}
	if c.reader == nil {
		return result, fmt.Errorf("uncached reader is not configured for database closure")
	}
	actual := new(cnpgv1.Database)
	if err := c.reader.Get(ctx, client.ObjectKey{Name: request.Instance.ResourceName, Namespace: target.Namespace}, actual); err != nil {
		if apierrors.IsNotFound(err) {
			return result, nil
		}
		return result, err
	}
	result.Observed = observeDatabase(*actual, target, request.Instance.Name)
	if result.Observed.RemovalRequested {
		result.BootstrapInvalidations = []dbtypes.DatabaseInstance{{Name: request.Instance.Name, ResourceName: actual.Name, UID: string(actual.UID)}}
		return result, nil
	}
	if !result.Observed.IdentityValid || !result.Observed.Owned || result.Observed.Terminating || request.Instance.UID == "" || string(actual.UID) != request.Instance.UID || actual.ResourceVersion != request.ResourceVersion {
		return result, nil
	}
	before := actual.Spec.DeepCopy()
	if !connectionsDisabled(actual.Spec.AllowConnections) {
		extensions := reconcileExtensions(nil, actual.Spec.Extensions)
		actual.Spec.AllowConnections, actual.Spec.Extensions = stageExtensionRemovalBeforeClose(*actual, extensions)
	}
	if equality.Semantic.DeepEqual(*before, actual.Spec) {
		result.Pending = !result.Observed.ConnectionsClosed || !result.Observed.Applied
		return result, nil
	}
	// Verify authority after all preparatory reads, immediately before this
	// single resource update. Update carries the observed resource version.
	allowed, err := c.currentClosureIntent(ctx, target, request)
	if err != nil || !allowed {
		return result, err
	}
	if err := c.client.Update(ctx, actual); err != nil {
		return result, err
	}
	if err := c.reader.Get(ctx, client.ObjectKeyFromObject(actual), actual); err != nil {
		return result, err
	}
	result.Observed = observeDatabase(*actual, target, request.Instance.Name)
	if result.Observed.RemovalRequested {
		result.BootstrapInvalidations = []dbtypes.DatabaseInstance{{Name: request.Instance.Name, ResourceName: actual.Name, UID: string(actual.UID)}}
	}
	result.Pending = string(actual.UID) != request.Instance.UID || !result.Observed.IdentityValid || !result.Observed.Owned || result.Observed.Terminating || !result.Observed.ConnectionsClosed || !result.Observed.Applied
	return result, nil
}

func (c *DatabaseCloser) currentClosureIntent(ctx context.Context, target dbtypes.ProvisionerTarget, request dbtypes.CloseDatabase) (bool, error) {
	provider := new(cnpgv1.Cluster)
	if err := c.reader.Get(ctx, client.ObjectKey{Name: target.ProviderClusterName, Namespace: target.Namespace}, provider); err != nil {
		return false, &dbtypes.ProviderObservationError{Err: err, Destroyed: apierrors.IsNotFound(err)}
	}
	if request.ProviderUID == "" {
		return false, &dbtypes.ProviderObservationError{Err: fmt.Errorf("authoritative CNPG provider UID could not be verified")}
	}
	if provider.DeletionTimestamp != nil || string(provider.UID) != request.ProviderUID {
		return false, &dbtypes.ProviderObservationError{Err: fmt.Errorf("authoritative CNPG provider is missing, deleting or replaced"), Destroyed: true}
	}
	current := new(platformApi.PostgresDatabase)
	if err := c.reader.Get(ctx, client.ObjectKey{Name: target.PostgresDatabaseName, Namespace: target.Namespace}, current); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if string(current.UID) != target.PostgresDatabaseUID || current.Generation != request.RequestGeneration || current.DeletionTimestamp != nil {
		return false, nil
	}
	for _, definition := range current.Spec.Databases {
		if definition.Name == request.Instance.Name {
			return connectionsDisabled(definition.AllowConnections), nil
		}
	}
	return false, nil
}
