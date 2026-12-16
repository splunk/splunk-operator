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

package majorupgradeadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	clustercore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	clusterk8s "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/k8s"
	clusteridentity "github.com/splunk/splunk-operator/pkg/postgresql/cluster/ports/identity"
	databasecore "github.com/splunk/splunk-operator/pkg/postgresql/database/core"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// BlueGreenReadinessInspector has only the shared read-only inspection path.
// The supplied client must use uncached reads for current-state receipts.
type BlueGreenReadinessInspector struct {
	client       client.Client
	resolver     clusteridentity.ClusterCardResolver
	newPreflight func(client.Client, *platformv1alpha1.PostgresCluster) sourcePreflight
}

func NewBlueGreenReadinessInspector(c client.Client, resolver clusteridentity.ClusterCardResolver) *BlueGreenReadinessInspector {
	return &BlueGreenReadinessInspector{client: c, resolver: resolver, newPreflight: func(c client.Client, parent *platformv1alpha1.PostgresCluster) sourcePreflight {
		return newPostgresSourcePreflight(c, parent.Name, parent)
	}}
}

func (i *BlueGreenReadinessInspector) Inspect(ctx context.Context, parent *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
	result := platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "ObservationUnavailable", Message: "Current source, configuration, credentials or SQL could not be completely observed."}
	if i == nil || i.client == nil || parent == nil || i.resolver == nil {
		return result
	}
	if mvutypes.ReadinessSuspended(parent) {
		result.Reason, result.Message = "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment."
		return result
	}
	key := client.ObjectKeyFromObject(parent)
	p := NewBlueGreenPreparer(i.client, key, parent, i.resolver, BlueGreenPreflightPlan{})
	sourceKey, uid, err := p.sourceClusterKey()
	if err != nil {
		return result
	}
	source := &cnpgv1.Cluster{}
	if err := i.client.Get(ctx, sourceKey, source); err != nil || !source.DeletionTimestamp.IsZero() || source.UID == "" || uid != "" && source.UID != uid {
		return result
	}
	result.ObservedProvisionerUID = string(source.UID)
	if source.Status.PGDataImageInfo == nil || source.Status.PGDataImageInfo.MajorVersion <= 0 {
		result.Reason = "SourceVersionUnknown"
		return result
	}
	result.SourceVersion = fmt.Sprint(source.Status.PGDataImageInfo.MajorVersion)
	result.TargetVersion = mvutypes.NextSupportedMajor(result.SourceVersion)
	if result.TargetVersion == "" {
		result.Reason, result.Message = "NoSupportedTarget", "No higher operator-supported PostgreSQL major is available."
		return result
	}
	if err := mvutypes.ValidateUpgradePair(result.SourceVersion, result.TargetVersion, mvutypes.DefaultUpgradePolicy()); err != nil {
		result.State, result.Reason, result.Message = "NotReady", "UnsupportedVersionPair", "The observed source and next supported target do not form a supported live upgrade pair."
		return result
	}
	if !clusterk8s.ParentReadinessObserved(parent) {
		result.Reason, result.Message = "SourceObservationUnavailable", "Current-generation operational readiness has not been completely observed."
		return result
	}
	if !clusterk8s.ReadyToStart(parent, source) {
		result.State, result.Reason, result.Message = "NotReady", "SourceNotReady", "The current-generation parent and all source instances must be Ready."
		return result
	}
	class := &platformv1alpha1.PostgresClusterClass{}
	if err := i.client.Get(ctx, client.ObjectKey{Name: parent.Spec.Class}, class); err != nil || !class.DeletionTimestamp.IsZero() {
		return result
	}
	merged := clustercore.GetMergedConfig(class, parent)
	// Resolve the inherited plan on copies, independent of desired spec version.
	merged.Spec.PostgresVersion = new(result.TargetVersion)
	image, err := clustercore.EffectivePostgresImage(merged)
	if err != nil {
		result.Reason, result.Message = "TargetImageUnavailable", "Configure a pinned image mapping for the reported next supported target major."
		return result
	}
	p.plan = BlueGreenPreflightPlan{TargetConfiguration: merged.Spec.DeepCopy(), TargetImage: image, WALArchiveConfigured: clustercore.WALArchivingConfigured(merged)}
	if i.newPreflight == nil {
		return result
	}
	p.preflight = readinessSourcePreflight{sourcePreflight: i.newPreflight(i.client, parent), client: i.client, parent: parent}
	// No imaginary attempt ID or persisted baseline is supplied to inspection.
	_, databases, _, err := p.inspectReadOnlySource(ctx, mvutypes.Intent{SourcePgVersion: result.SourceVersion, TargetPgVersion: result.TargetVersion}, nil)
	if err == nil {
		err = p.baseline().observeApplicationCredentials(ctx, databases)
	}
	if err != nil {
		if errors.Is(err, readinesscore.ErrObservationSuspended) {
			result.Reason, result.Message = "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment."
			return result
		} else if errors.Is(err, errSourceTerminating) {
			return result
		} else if detail, ok := errors.AsType[*mvutypes.ActionableFailure](err); ok && detail.Reason == mvutypes.ReasonSourcePrerequisiteFailed {
			result.State, result.Reason, result.Message = "NotReady", detail.Reason, safeReadinessMessage(detail.Message)
		} else if detail, ok := errors.AsType[*verifiedPrerequisiteError](err); ok {
			result.State, result.Reason, result.Message = "NotReady", mvutypes.ReasonSourcePrerequisiteFailed, safeReadinessMessage(detail.message)
		} else if errors.Is(err, mvutypes.ErrTargetWALArchiveMissing) {
			result.State, result.Reason, result.Message = "NotReady", "TargetWALArchiveNotConfigured", "Configure Barman WAL archiving for the target before a blue/green upgrade."
		} else if errors.Is(err, mvutypes.ErrUpgradeFlowPending) {
			result.State, result.Reason, result.Message = "NotReady", "SourceNotReady", "The authoritative source is not ready for read-only preflight."
		}
		return result
	}
	result.State, result.Reason, result.Message = "Ready", "PrerequisitesPassed", "Shared current read-only prerequisites passed for the reported source and target majors; a live upgrade rechecks them."
	return result
}

// readinessSourcePreflight checks ownership after plan/network/inventory reads,
// immediately before the advisory enters the shared SQL capability.
type readinessSourcePreflight struct {
	sourcePreflight
	client client.Client
	parent *platformv1alpha1.PostgresCluster
}

func (p readinessSourcePreflight) Inspect(ctx context.Context, source *cnpgv1.Cluster, databases []declaredDatabase, attempt string) ([]databasePreflight, error) {
	current := &platformv1alpha1.PostgresCluster{}
	if err := p.client.Get(ctx, client.ObjectKeyFromObject(p.parent), current); err != nil {
		return nil, err
	}
	if current.UID != p.parent.UID || !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("observation parent identity is no longer current")
	}
	if mvutypes.ReadinessSuspended(current) {
		return nil, readinesscore.ErrObservationSuspended
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.sourcePreflight == nil {
		return nil, fmt.Errorf("source inspection is unavailable")
	}
	return p.sourcePreflight.Inspect(ctx, source, databases, attempt)
}

func safeReadinessMessage(message string) string {
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, message)
	runes := []rune(message)
	if len(runes) > 1024 {
		message = string(runes[:1024])
	}
	return message
}

func (p sourceBaseline) observeApplicationCredentials(ctx context.Context, databases []declaredDatabase) error {
	observed := make(map[string]*corev1.Secret)
	readSecret := func(name string) (*corev1.Secret, error) {
		if secret, ok := observed[name]; ok {
			return secret, nil
		}
		secret := &corev1.Secret{}
		if err := p.client.Get(ctx, client.ObjectKey{Namespace: p.key.Namespace, Name: name}, secret); err != nil {
			return nil, fmt.Errorf("observing application credential: %w", err)
		}
		observed[name] = secret
		return secret, nil
	}
	for _, database := range databases {
		selectors, complete := databaseCredentialSelectors(database)
		if !complete {
			return fmt.Errorf("application credential references are incomplete")
		}
		for _, selector := range selectors {
			secret, err := readSecret(selector.Name)
			if err != nil {
				return err
			}
			if len(secret.Data[selector.Key]) == 0 {
				return fmt.Errorf("application credential password data is unavailable")
			}
		}
		if config := database.definition.PasswordConfig; config != nil {
			roles := databasecore.EffectiveRoleNames(database.definition)
			for _, ref := range []struct{ name, role string }{{config.ExternalAdminSecretRef.Name, roles.Admin}, {config.ExternalRWSecretRef.Name, roles.RW}} {
				secret, err := readSecret(ref.name)
				if err != nil {
					return err
				}
				if err := databasecore.ValidateExternalDatabaseSecret(secret, ref.name, ref.role); err != nil {
					return fmt.Errorf("validating external application credential: %w", err)
				}
			}
		}
	}
	return nil
}
