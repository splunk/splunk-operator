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
	"maps"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func legacyReplicationPreparation(object *unstructured.Unstructured) bool {
	current, _ := replicationSnapshot(object)
	return replicationEnabled(current[replicationLogical]) && replicationManagerOwns(object, legacyPostgreSQLParametersUpdateManager, replicationLogical)
}

func legacyReplicationReceipt(object *unstructured.Unstructured, base, declared replicationConfiguration) *replicationReceipt {
	recovered := maps.Clone(base)
	if len(base[replicationLogical].External) == 0 {
		recovered[replicationLogical] = replicationValue{Operator: true}
	}
	for _, key := range []replicationField{replicationFeedback, replicationSlots} {
		if len(object.GetManagedFields()) > 0 && !replicationManagerOwns(object, legacyPostgreSQLParametersUpdateManager, key) {
			continue
		}
		if value, present := declared[key]; present {
			recovered[key] = value
		} else if len(base[key].External) == 0 {
			recovered[key] = replicationValue{Operator: true}
		} else {
			value := base[key]
			value.Operator = false
			recovered[key] = value
		}
	}
	return &replicationReceipt{Attempt: "legacy", UID: object.GetUID(), Base: recovered, Declared: declared, Active: true}
}

// Metadata migration applies only to legacy Update ownership.
func migrateLegacyReplicationOwnership(ctx context.Context, c client.Client, object *unstructured.Unstructured, record *replicationReceipt, current replicationConfiguration) error {
	legacy, ordinary := false, false
	for _, key := range replicationFields {
		legacy = legacy || replicationManagerOwns(object, legacyPostgreSQLParametersUpdateManager, key)
		ordinary = ordinary || replicationManagerOwns(object, postgresqlParametersFieldManager, key)
	}
	if !legacy && !ordinary {
		return nil
	}
	patch := replicationPatch(object, current)
	raw, _ := json.Marshal(record)
	patch.SetAnnotations(map[string]string{BlueGreenReplicationSettingsAnnotation: string(raw)})
	if err := applyReplicationPatch(ctx, c, object, patch, ReplicationSettingsFieldManager); err != nil {
		return err
	}
	if ordinary {
		typed := &cnpgv1.Cluster{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(object), typed); err != nil {
			return err
		}
		parameters := map[string]string{}
		for _, field := range typed.ManagedFields {
			if field.Manager != postgresqlParametersFieldManager {
				continue
			}
			for _, key := range parsePostgreSQLParameterFieldNames(field.FieldsV1.GetRawBytes()) {
				if key != string(replicationFeedback) && key != string(replicationSlots) {
					parameters[key] = typed.Spec.PostgresConfiguration.Parameters[key]
				}
			}
		}
		if err := applyPostgreSQLParametersPatch(ctx, c, typed, parameters); err != nil {
			return err
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			return err
		}
	}
	if !legacy {
		return nil
	}
	owners := object.GetManagedFields()
	for i := range owners {
		if owners[i].Manager != legacyPostgreSQLParametersUpdateManager || owners[i].Operation != metav1.ManagedFieldsOperationUpdate || owners[i].Subresource != "" {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(owners[i].FieldsV1.GetRawBytes(), &fields); err != nil {
			return err
		}
		for _, key := range replicationFields {
			removeLegacyReplicationField(fields, replicationManagedPath(key))
		}
		raw, _ := json.Marshal(fields)
		owners[i].FieldsV1 = &metav1.FieldsV1{Raw: raw}
	}
	patch = replicationPatch(object, nil)
	patch.SetManagedFields(owners)
	raw, _ = json.Marshal(patch.Object)
	return c.Patch(ctx, object, client.RawPatch(types.MergePatchType, raw), client.FieldOwner("splunk-postgrescluster-legacy-migration"))
}

func removeLegacyReplicationField(fields map[string]any, path []string) {
	if len(path) == 1 {
		delete(fields, path[0])
		return
	}
	if child, ok := fields[path[0]].(map[string]any); ok {
		removeLegacyReplicationField(child, path[1:])
		if len(child) == 0 || len(child) == 1 && child["."] != nil {
			delete(fields, path[0])
		}
	}
}
