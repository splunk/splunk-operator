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
	"reflect"
	"slices"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	pg "github.com/cloudnative-pg/cloudnative-pg/pkg/postgres"
	platform "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReplicationSettingsFieldManager is the stable owner across the entire lifecycle.
const ReplicationSettingsFieldManager = "splunk-postgrescluster-replication-settings"
const BlueGreenReplicationSettingsAnnotation = "platform.splunk.com/blue-green-replication-settings"
const replicationInitializationAnnotation = "platform.splunk.com/replication-initialization"

type replicationReceipt struct {
	Attempt   string                   `json:"attempt"`
	UID       types.UID                `json:"uid"`
	Base      replicationConfiguration `json:"base"`
	Declared  replicationConfiguration `json:"declared"`
	Extension bool                     `json:"extension,omitempty"`
	Active    bool                     `json:"active,omitempty"`
	Released  bool                     `json:"released,omitempty"`
}

func replicationPath(key replicationField) []string {
	if key == replicationHA || key == replicationLogical {
		return []string{"spec", "replicationSlots", "highAvailability", string(key)}
	}
	return []string{"spec", "postgresql", "parameters", string(key)}
}

func replicationSnapshot(object *unstructured.Unstructured) (replicationConfiguration, error) {
	configuration := replicationConfiguration{}
	for _, key := range replicationFields {
		value := replicationValue{}
		raw, present, err := unstructured.NestedFieldNoCopy(object.Object, replicationPath(key)...)
		if err != nil {
			return nil, err
		}
		if present {
			var enabled bool
			switch raw := raw.(type) {
			case bool:
				enabled = raw
			case string:
				value.Raw = raw
				enabled, err = pg.ParsePostgresConfigBoolean(raw)
			default:
				err = fmt.Errorf("invalid replication setting %s", key)
			}
			if err != nil {
				return nil, err
			}
			value.Value = &enabled
		}
		path := replicationManagedPath(key)
		for _, owner := range object.GetManagedFields() {
			if owner.Subresource != "" {
				continue
			}
			var fields map[string]any
			if err := json.Unmarshal(owner.FieldsV1.GetRawBytes(), &fields); err != nil {
				return nil, err
			}
			if _, found, _ := unstructured.NestedFieldNoCopy(fields, path...); !found {
				continue
			}
			if owner.Manager == ReplicationSettingsFieldManager || owner.Manager == postgresqlParametersFieldManager || owner.Manager == legacyPostgreSQLParametersUpdateManager {
				value.Operator = true
			} else if !slices.Contains(value.External, owner.Manager) {
				value.External = append(value.External, owner.Manager)
			}
		}
		configuration[key] = value
	}
	return configuration, nil
}

func replicationDeclarations(parameters map[string]string) (replicationConfiguration, error) {
	declared := replicationConfiguration{}
	for _, key := range []replicationField{replicationFeedback, replicationSlots} {
		if raw, present := parameters[string(key)]; present {
			enabled, err := pg.ParsePostgresConfigBoolean(raw)
			if err != nil {
				return nil, err
			}
			value := replicationBoolean(enabled, true)
			value.Raw = raw
			declared[key] = value
		}
	}
	return declared, nil
}

func readReplicationObject(ctx context.Context, c client.Client, cluster *cnpgv1.Cluster) (*unstructured.Unstructured, error) {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(cnpgv1.SchemeGroupVersion.WithKind("Cluster"))
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), object); err != nil {
		return nil, err
	}
	if cluster.UID != "" && cluster.UID != object.GetUID() {
		return nil, fmt.Errorf("replication settings Cluster UID changed")
	}
	return object, nil
}

func readReplicationReceipt(object *unstructured.Unstructured) (*replicationReceipt, error) {
	raw := object.GetAnnotations()[BlueGreenReplicationSettingsAnnotation]
	if raw == "" {
		return nil, nil
	}
	var record replicationReceipt
	if err := json.Unmarshal([]byte(raw), &record); err != nil || record.Attempt == "" || record.Base == nil {
		return nil, fmt.Errorf("invalid replication settings receipt")
	}
	if record.UID != object.GetUID() {
		return nil, fmt.Errorf("replication settings receipt belongs to a different Cluster UID")
	}
	return &record, nil
}

func replicationPatch(object *unstructured.Unstructured, configuration replicationConfiguration) *unstructured.Unstructured {
	patch := &unstructured.Unstructured{Object: map[string]any{"apiVersion": cnpgv1.SchemeGroupVersion.String(), "kind": "Cluster", "metadata": map[string]any{"name": object.GetName(), "namespace": object.GetNamespace(), "uid": string(object.GetUID()), "resourceVersion": object.GetResourceVersion()}}}
	for _, key := range replicationFields {
		value := configuration[key]
		if !value.Operator || value.Value == nil {
			continue
		}
		var raw any = *value.Value
		if key == replicationFeedback || key == replicationSlots {
			text := value.Raw
			if text == "" {
				text = "off"
				if *value.Value {
					text = "on"
				}
			}
			raw = text
		}
		_ = unstructured.SetNestedField(patch.Object, raw, replicationPath(key)...)
	}
	return patch
}

func replicationManagedPath(key replicationField) []string {
	path := replicationPath(key)
	for i := range path {
		path[i] = "f:" + path[i]
	}
	return path
}

func replicationManagerOwns(object *unstructured.Unstructured, manager string, key replicationField) bool {
	for _, entry := range object.GetManagedFields() {
		if entry.Manager == manager && entry.Subresource == "" {
			var fields map[string]any
			_ = json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields)
			if _, found, _ := unstructured.NestedFieldNoCopy(fields, replicationManagedPath(key)...); found {
				return true
			}
		}
	}
	return false
}

// SetBlueGreenLogicalSlotSynchronization is the pure spec form used by fingerprints.
func SetBlueGreenLogicalSlotSynchronization(spec *cnpgv1.ClusterSpec) bool {
	before, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(spec)
	if spec.ReplicationSlots != nil && spec.ReplicationSlots.HighAvailability != nil && spec.ReplicationSlots.HighAvailability.Enabled == nil {
		_ = unstructured.SetNestedField(before, true, "replicationSlots", "highAvailability", "enabled")
	}
	object := &unstructured.Unstructured{Object: map[string]any{"spec": runtime.DeepCopyJSONValue(before)}}
	base, _ := replicationSnapshot(object)
	for key, value := range base {
		value.Operator = true
		base[key] = value
	}
	declared, _ := replicationDeclarations(spec.PostgresConfiguration.Parameters)
	effective, _ := resolveReplicationConfiguration(base, declared, replicationRequirements{Active: true, FailoverSlots: pg.IsManagedExtensionUsed("pg_failover_slots", spec.PostgresConfiguration.Parameters)})
	patch := replicationPatch(object, effective)
	for _, key := range replicationFields {
		if value, found, _ := unstructured.NestedFieldNoCopy(patch.Object, replicationPath(key)...); found {
			_ = unstructured.SetNestedField(object.Object, value, replicationPath(key)...)
		}
	}
	after, _, _ := unstructured.NestedMap(object.Object, "spec")
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(after, spec)
	return reflect.DeepEqual(before, after)
}

func ordinaryReplicationParameters(cluster *cnpgv1.Cluster) map[string]string {
	parameters := map[string]string{}
	for _, field := range cluster.ManagedFields {
		if field.Manager != postgresqlParametersFieldManager && field.Manager != ReplicationSettingsFieldManager {
			continue
		}
		for _, key := range parsePostgreSQLParameterFieldNames(field.FieldsV1.GetRawBytes()) {
			if value, ok := cluster.Spec.PostgresConfiguration.Parameters[key]; ok {
				parameters[key] = value
			}
		}
	}
	return parameters
}

func applyReplicationPatch(ctx context.Context, c client.Client, object, patch *unstructured.Unstructured, manager string, options ...client.ApplyOption) error {
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(patch), append([]client.ApplyOption{client.FieldOwner(manager)}, options...)...); err != nil {
		return err
	}
	return c.Get(ctx, client.ObjectKeyFromObject(object), object)
}

func readReplicationState(ctx context.Context, c client.Client, cluster *cnpgv1.Cluster) (*unstructured.Unstructured, *replicationReceipt, error) {
	object, err := readReplicationObject(ctx, c, cluster)
	if err != nil {
		return nil, nil, err
	}
	record, err := readReplicationReceipt(object)
	return object, record, err
}

func legacyReplicationRemoved(parent *platform.PostgresCluster, cluster *cnpgv1.Cluster) bool {
	if parent == nil {
		return false
	}
	for i := len(parent.Status.PostgresMajorUpgradeStatus) - 1; i >= 0; i-- {
		bg := parent.Status.PostgresMajorUpgradeStatus[i].BlueGreen
		if bg == nil {
			continue
		}
		if ref := parent.Status.ProvisionerRef; bg.HistoryCompacted && bg.Cleanup != nil && bg.Cleanup.State == platform.BlueGreenCleanupStateCleaned && ref != nil && ref.UID != "" && ref.UID == cluster.UID && ref.Name == cluster.Name && ref.Namespace == cluster.Namespace {
			return true
		}
		for _, environment := range []*platform.BlueGreenEnvironmentStatus{bg.Blue, bg.Green} {
			if environment == nil || environment.Ref.UID != cluster.UID || environment.Ref.Name != cluster.Name {
				continue
			}
			return bg.Completion != nil && bg.Completion.ReplicationRemovedAt != nil || bg.Gates != nil && bg.Gates.Cancellation != nil && bg.Gates.Cancellation.ReplicationRemovedAt != nil
		}
	}
	return false
}
