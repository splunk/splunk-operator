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
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	pg "github.com/cloudnative-pg/cloudnative-pg/pkg/postgres"
	platform "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func applyReplicationConfiguration(ctx context.Context, c client.Client, object *unstructured.Unstructured, record *replicationReceipt, declared replicationConfiguration) error {
	current, err := replicationSnapshot(object)
	if err != nil {
		return err
	}
	base := maps.Clone(record.Base)
	for _, key := range replicationFields {
		original, live := base[key], current[key]
		if len(original.External) > 0 || len(live.External) > 0 {
			live.Operator = original.Operator && sameReplicationValue(original, live)
			base[key] = live
		}
	}
	effective, err := resolveReplicationConfiguration(base, declared, replicationRequirements{Active: record.Active, FailoverSlots: record.Extension})
	if err != nil {
		return err
	}
	if err := migrateLegacyReplicationOwnership(ctx, c, object, record, current); err != nil {
		return err
	}
	patch := replicationPatch(object, effective)
	raw, _ := json.Marshal(record)
	patch.SetAnnotations(map[string]string{BlueGreenReplicationSettingsAnnotation: string(raw)})
	return applyReplicationPatch(ctx, c, object, patch, ReplicationSettingsFieldManager)
}

func reconcileReplicationConfiguration(ctx context.Context, c client.Client, parent *platform.PostgresCluster, cluster *cnpgv1.Cluster, parameters map[string]string) error {
	object, err := readReplicationObject(ctx, c, cluster)
	if err != nil {
		return err
	}
	if object.GetAnnotations()[replicationInitializationAnnotation] != "" {
		return finishReplicationInitialization(ctx, c, object, cluster, parameters, parameters)
	}
	declared, err := replicationDeclarations(parameters)
	if err != nil {
		return err
	}
	record, err := readReplicationReceipt(object)
	if err != nil {
		return err
	}
	if record == nil {
		base, err := replicationSnapshot(object)
		if err != nil {
			return err
		}
		needed := len(declared) > 0 || replicationEnabled(base[replicationLogical]) || pg.IsManagedExtensionUsed("pg_failover_slots", parameters)
		for _, value := range base {
			needed = needed || value.Operator && value.Value != nil
		}
		if !needed {
			return nil
		}
		record = &replicationReceipt{Attempt: "ordinary", UID: object.GetUID(), Base: base, Released: true}
		if legacyReplicationPreparation(object) {
			record = legacyReplicationReceipt(object, base, declared)
			if legacyReplicationRemoved(parent, cluster) {
				record.Active, record.Released = false, true
			}
		}
	}
	record.Declared, record.Extension = declared, pg.IsManagedExtensionUsed("pg_failover_slots", parameters)
	return applyReplicationConfiguration(ctx, c, object, record, declared)
}

// ApplyBlueGreenLogicalSlotSynchronization adds requirements without taking external fields.
func ApplyBlueGreenLogicalSlotSynchronization(ctx context.Context, c client.Client, cluster *cnpgv1.Cluster, attempt string) error {
	object, record, err := readReplicationState(ctx, c, cluster)
	if err != nil {
		return err
	}
	if record == nil && legacyReplicationPreparation(object) {
		return nil
	}
	if record == nil || record.Attempt != attempt {
		if record != nil && record.Active {
			return fmt.Errorf("replication requirements for attempt %s are still active", record.Attempt)
		}
		base, err := replicationSnapshot(object)
		if err != nil {
			return err
		}
		var declared replicationConfiguration
		if record != nil {
			declared = record.Declared
		}
		record = &replicationReceipt{Attempt: attempt, UID: object.GetUID(), Base: base, Declared: declared, Active: true}
	}
	declared := record.Declared
	if declared == nil {
		declared, err = replicationDeclarations(ordinaryReplicationParameters(cluster))
		if err != nil {
			return err
		}
	}
	record.Declared, record.Extension = declared, pg.IsManagedExtensionUsed("pg_failover_slots", cluster.Spec.PostgresConfiguration.Parameters)
	record.Active, record.Released = true, false
	return applyReplicationConfiguration(ctx, c, object, record, declared)
}

// RestoreBlueGreenReplicationSettings removes requirements through the same resolver.
func RestoreBlueGreenReplicationSettings(ctx context.Context, c client.Client, parent *platform.PostgresCluster, cluster *cnpgv1.Cluster, parameters map[string]string) (bool, error) {
	object, record, err := readReplicationState(ctx, c, cluster)
	if err != nil {
		return false, err
	}
	if record == nil {
		if !legacyReplicationPreparation(object) {
			return true, nil
		}
		if parameters == nil && parent != nil {
			parameters = parent.Spec.PostgreSQLConfig
			if len(parameters) == 0 && parent.Spec.Class != "" {
				class := &platform.PostgresClusterClass{}
				if err := c.Get(ctx, client.ObjectKey{Name: parent.Spec.Class}, class); err != nil {
					return false, err
				}
				parameters = GetMergedConfig(class, parent).Spec.PostgreSQLConfig
			}
		}
		declared, err := replicationDeclarations(parameters)
		if err != nil {
			return false, err
		}
		base, err := replicationSnapshot(object)
		if err != nil {
			return false, err
		}
		record = legacyReplicationReceipt(object, base, declared)
	}
	if !record.Active && record.Released {
		return true, nil
	}
	declared := record.Declared
	if parameters != nil {
		declared, err = replicationDeclarations(parameters)
		if err != nil {
			return false, err
		}
	}
	record.Active, record.Released = false, true
	return false, applyReplicationConfiguration(ctx, c, object, record, declared)
}

// A real Create reserves the name atomically. The temporary, valid skeleton
// has no GUC ownership to disentangle; initialization uses standard SSA handoffs.
func createReplicationManagedCluster(ctx context.Context, c client.Client, desired *cnpgv1.Cluster, parameters map[string]string, source *cnpgv1.Cluster) error {
	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return err
	}
	template := &unstructured.Unstructured{Object: data}
	base, err := replicationSnapshot(template)
	if err != nil {
		return err
	}
	declared, err := replicationDeclarations(parameters)
	if err != nil {
		return err
	}
	record := &replicationReceipt{Attempt: "ordinary", Base: base, Declared: declared, Released: true}
	if source != nil {
		object, err := readReplicationObject(ctx, c, source)
		if err != nil {
			return err
		}
		record, err = readReplicationReceipt(object)
		if err != nil {
			return err
		}
		if record == nil {
			current, err := replicationSnapshot(object)
			if err != nil {
				return err
			}
			record = legacyReplicationReceipt(object, current, declared)
		}
		record.UID = ""
		record.Declared = declared
	} else {
		for key, value := range base {
			value.Operator = true
			base[key] = value
		}
		if base[replicationHA].Value == nil {
			base[replicationHA] = replicationBoolean(true, true)
		}
	}
	record.Extension = pg.IsManagedExtensionUsed("pg_failover_slots", desired.Spec.PostgresConfiguration.Parameters)
	if _, err := resolveReplicationConfiguration(record.Base, declared, replicationRequirements{Active: record.Active, FailoverSlots: record.Extension}); err != nil {
		return err
	}
	seedParameters := maps.Clone(desired.Spec.PostgresConfiguration.Parameters)
	raw, _ := json.Marshal(record)
	metav1.SetMetaDataAnnotation(&desired.ObjectMeta, replicationInitializationAnnotation, string(raw))
	delete(desired.Annotations, BlueGreenReplicationSettingsAnnotation)
	desired.Spec.PostgresConfiguration.Parameters = nil
	if desired.Spec.ReplicationSlots == nil {
		desired.Spec.ReplicationSlots = &cnpgv1.ReplicationSlotsConfiguration{}
	}
	desired.Spec.ReplicationSlots.HighAvailability = &cnpgv1.ReplicationSlotsHAConfiguration{Enabled: new(false)}
	if err := c.Create(ctx, desired, client.FieldOwner(ReplicationSettingsFieldManager)); err != nil {
		return err
	}
	object, err := readReplicationObject(ctx, c, desired)
	if err != nil {
		return err
	}
	return finishReplicationInitialization(ctx, c, object, desired, seedParameters, parameters)
}

func finishReplicationInitialization(ctx context.Context, c client.Client, object *unstructured.Unstructured, cluster *cnpgv1.Cluster, seedParameters, declarations map[string]string) error {
	record := &replicationReceipt{}
	if err := json.Unmarshal([]byte(object.GetAnnotations()[replicationInitializationAnnotation]), record); err != nil {
		return err
	}
	record.UID = object.GetUID()
	declared, err := replicationDeclarations(declarations)
	if err != nil {
		return err
	}
	record.Declared, record.Extension = declared, pg.IsManagedExtensionUsed("pg_failover_slots", seedParameters)
	effective, err := resolveReplicationConfiguration(record.Base, record.Declared, replicationRequirements{Active: record.Active, FailoverSlots: record.Extension})
	if err != nil {
		return err
	}
	current, err := replicationSnapshot(object)
	if err != nil {
		return err
	}
	if !replicationEnabled(current[replicationHA]) {
		// Only our just-created false value may be transferred with force. UID/RV
		// guards make a concurrent external ownership change fail rather than win.
		for _, owner := range object.GetManagedFields() {
			if owner.Manager != ReplicationSettingsFieldManager && replicationManagerOwns(object, owner.Manager, replicationHA) {
				return replicationConflict(replicationHA, current[replicationHA])
			}
		}
		patch := replicationPatch(object, nil)
		patch.Object["spec"] = runtime.DeepCopyJSONValue(object.Object["spec"])
		_ = unstructured.SetNestedField(patch.Object, true, replicationPath(replicationHA)...)
		if err := applyReplicationPatch(ctx, c, object, patch, ReplicationSettingsFieldManager, client.ForceOwnership); err != nil {
			return err
		}
	}
	seeded := maps.Clone(effective)
	for key, value := range seeded {
		value.Operator = true
		seeded[key] = value
	}
	patch := replicationPatch(object, seeded)
	parameters := withoutReplicationParameters(seedParameters)
	if parameters == nil {
		parameters = map[string]string{}
	}
	required, _, _ := unstructured.NestedStringMap(patch.Object, "spec", "postgresql", "parameters")
	maps.Copy(parameters, required)
	_ = unstructured.SetNestedStringMap(patch.Object, parameters, "spec", "postgresql", "parameters")
	if err := applyReplicationPatch(ctx, c, object, patch, ReplicationSettingsFieldManager); err != nil {
		return err
	}
	managers := map[string]replicationConfiguration{}
	for key, value := range effective {
		for _, manager := range value.External {
			if managers[manager] == nil {
				managers[manager] = replicationConfiguration{}
			}
			value.Operator = true
			managers[manager][key] = value
		}
	}
	for _, manager := range slices.Sorted(maps.Keys(managers)) {
		if err := applyReplicationPatch(ctx, c, object, replicationPatch(object, managers[manager]), manager); err != nil {
			return err
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
		return err
	}
	if unrelated := withoutReplicationParameters(declarations); len(unrelated) > 0 {
		if err := applyPostgreSQLParametersPatch(ctx, c, cluster, unrelated); err != nil {
			return err
		}
	}
	remaining := withoutReplicationParameters(parameters)
	for key := range declarations {
		delete(remaining, key)
	}
	if len(remaining) > 0 {
		inherited := buildPostgreSQLParametersPatch(cluster, remaining).(*unstructured.Unstructured)
		if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(inherited), client.FieldOwner("splunk-postgrescluster-inherited-parameters")); err != nil {
			return err
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
		return err
	}
	if err := applyReplicationConfiguration(ctx, c, object, record, record.Declared); err != nil {
		return err
	}
	patch = replicationPatch(object, nil)
	patch.Object["metadata"].(map[string]any)["annotations"] = map[string]any{replicationInitializationAnnotation: nil}
	raw, _ := json.Marshal(patch.Object)
	if err := c.Patch(ctx, object, client.RawPatch(types.MergePatchType, raw), client.FieldOwner(ReplicationSettingsFieldManager)); err != nil {
		return err
	}
	return c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)
}

// ReconcileBlueGreenCandidateReplication initializes ownership before readiness checks.
func ReconcileBlueGreenCandidateReplication(ctx context.Context, c client.Client, source, desired, current *cnpgv1.Cluster, parameters map[string]string) (*cnpgv1.Cluster, error) {
	if current == nil {
		return desired, createReplicationManagedCluster(ctx, c, desired, parameters, source)
	}
	if current.Annotations[replicationInitializationAnnotation] != "" {
		object, err := readReplicationObject(ctx, c, current)
		if err != nil {
			return nil, err
		}
		return current, finishReplicationInitialization(ctx, c, object, current, desired.Spec.PostgresConfiguration.Parameters, parameters)
	}
	return current, nil
}

func withoutReplicationParameters(parameters map[string]string) map[string]string {
	other := maps.Clone(parameters)
	delete(other, string(replicationFeedback))
	delete(other, string(replicationSlots))
	return other
}
