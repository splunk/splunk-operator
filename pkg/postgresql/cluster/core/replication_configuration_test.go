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
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReplicationConfigurationRules(t *testing.T) {
	for _, field := range replicationFields {
		for _, operator := range []bool{false, true} {
			for _, external := range []bool{false, true} {
				for _, value := range []*bool{nil, new(false), new(true)} {
					for _, active := range []bool{false, true} {
						for _, extension := range []bool{false, true} {
							t.Run(fmt.Sprintf("%s/operator=%t/external=%t/value=%v/active=%t/extension=%t", field, operator, external, value, active, extension), func(t *testing.T) {
								base := replicationConfiguration{replicationHA: replicationBoolean(true, true), replicationLogical: replicationBoolean(false, true)}
								current := replicationValue{Value: value, Operator: operator}
								if external {
									current.External = []string{"external-manager"}
								}
								base[field] = current
								declarations := replicationConfiguration{}
								if operator && value != nil && (field == replicationFeedback || field == replicationSlots) {
									declarations[field] = current
								}
								before := maps.Clone(base)
								required := replicationRequirements{Active: active, FailoverSlots: extension}
								resolved, err := resolveReplicationConfiguration(base, declarations, required)
								if err != nil {
									require.True(t, external, "only externally owned conflicts can block requirements")
									assert.ErrorContains(t, err, string(field))
									assert.ErrorContains(t, err, "external-manager")
									return
								}
								assert.Equal(t, before, base, "resolution must not change its inputs")
								again, err := resolveReplicationConfiguration(base, declarations, required)
								require.NoError(t, err)
								assert.Equal(t, resolved, again, "resolution must converge")
								if active {
									assert.True(t, replicationEnabled(resolved[replicationLogical]))
									assert.True(t, replicationEnabled(resolved[replicationHA]))
								}
								if extension || replicationEnabled(resolved[replicationLogical]) {
									assert.True(t, replicationEnabled(resolved[replicationFeedback]))
								}
								if !extension && replicationEnabled(resolved[replicationLogical]) {
									assert.True(t, replicationEnabled(resolved[replicationSlots]))
									assert.True(t, replicationEnabled(resolved[replicationHA]))
								}
								if external {
									assert.Equal(t, current.External, resolved[field].External)
									assert.True(t, sameReplicationValue(current, resolved[field]), "requirements must never take over external values")
								}
								released, err := resolveReplicationConfiguration(base, declarations, replicationRequirements{FailoverSlots: extension})
								if err != nil {
									return
								}
								repeated, err := resolveReplicationConfiguration(released, declarations, required)
								require.NoError(t, err)
								assert.Equal(t, resolved, repeated, "two attempts must preserve the same configuration as one")
							})
						}
					}
				}
			}
		}
	}
}

func TestReplicationConfigurationOrdinaryRemovalAndExternalEdits(t *testing.T) {
	for _, shared := range []bool{false, true} {
		base := replicationConfiguration{replicationFeedback: replicationBoolean(true, true)}
		if shared {
			base[replicationFeedback] = replicationBoolean(true, true, "external-manager")
		}
		result, err := resolveReplicationConfiguration(base, nil, replicationRequirements{})
		require.NoError(t, err)
		assert.False(t, result[replicationFeedback].Operator)
		if !shared {
			assert.Nil(t, result[replicationFeedback].Value)
			continue
		}
		assert.True(t, replicationEnabled(result[replicationFeedback]))
		result[replicationFeedback] = replicationBoolean(false, false, "external-manager")
		updated, err := resolveReplicationConfiguration(result, nil, replicationRequirements{})
		require.NoError(t, err)
		assert.False(t, replicationEnabled(updated[replicationFeedback]))
	}
	value := replicationBoolean(true, true)
	value.Raw = "yes"
	resolved, err := resolveReplicationConfiguration(nil, replicationConfiguration{replicationFeedback: value}, replicationRequirements{Active: true})
	require.NoError(t, err)
	assert.Equal(t, "yes", resolved[replicationFeedback].Raw)
	value.External, value.Raw = []string{"external"}, "true"
	resolved, err = resolveReplicationConfiguration(replicationConfiguration{replicationFeedback: value}, replicationConfiguration{replicationFeedback: replicationBoolean(true, true)}, replicationRequirements{})
	require.NoError(t, err)
	assert.Equal(t, "true", resolved[replicationFeedback].Raw, "shared ownership must preserve the external spelling")
}

func TestReplicationConfigurationModel(t *testing.T) {
	object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": cnpgv1.SchemeGroupVersion.String(), "kind": "Cluster", "metadata": map[string]any{"name": "source", "namespace": "default", "uid": "source-uid"}, "spec": map[string]any{"replicationSlots": map[string]any{"highAvailability": map[string]any{"enabled": false, "synchronizeLogicalDecoding": false}}, "postgresql": map[string]any{"parameters": map[string]any{"hot_standby_feedback": "off", "sync_replication_slots": "yes"}}}}}
	object.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: ReplicationSettingsFieldManager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: cnpgv1.SchemeGroupVersion.String(), FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: postgreSQLParametersFieldsRaw(t, "hot_standby_feedback")}}, {Manager: "external", Operation: metav1.ManagedFieldsOperationApply, APIVersion: cnpgv1.SchemeGroupVersion.String(), FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: postgreSQLParametersFieldsRaw(t, "hot_standby_feedback", "sync_replication_slots")}}})
	configuration, err := replicationSnapshot(object)
	require.NoError(t, err)
	assert.Equal(t, new(false), configuration[replicationLogical].Value)
	assert.Equal(t, []string{"external"}, configuration[replicationFeedback].External)
	assert.Equal(t, "yes", configuration[replicationSlots].Raw)
	assert.True(t, replicationManagerOwns(object, "external", replicationSlots))
	configuration[replicationLogical] = replicationBoolean(false, true)
	patch := replicationPatch(object, configuration)
	value, present, err := unstructured.NestedBool(patch.Object, replicationPath(replicationLogical)...)
	require.NoError(t, err)
	assert.True(t, present)
	assert.False(t, value)
	text, present, err := unstructured.NestedString(patch.Object, replicationPath(replicationFeedback)...)
	require.NoError(t, err)
	assert.Equal(t, "off", text)
	declared, err := replicationDeclarations(map[string]string{"hot_standby_feedback": "off", "application_name": "unrelated"})
	require.NoError(t, err)
	assert.Len(t, declared, 1)
	record := replicationReceipt{Attempt: "attempt", UID: object.GetUID(), Base: configuration, Declared: replicationConfiguration{}}
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	object.SetAnnotations(map[string]string{BlueGreenReplicationSettingsAnnotation: string(raw)})
	parsed, err := readReplicationReceipt(object)
	require.NoError(t, err)
	assert.NotNil(t, parsed.Declared, "empty declarations must survive persistence")
	c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(object).WithReturnManagedFields().Build()
	source := &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: object.GetName(), Namespace: object.GetNamespace(), UID: object.GetUID()}}
	_, err = readReplicationObject(t.Context(), c, source)
	require.NoError(t, err)
	source.UID = "replacement"
	_, err = readReplicationObject(t.Context(), c, source)
	assert.ErrorContains(t, err, "UID")
	object.SetUID("replacement")
	_, err = readReplicationReceipt(object)
	assert.ErrorContains(t, err, "UID")
	object.SetAnnotations(map[string]string{BlueGreenReplicationSettingsAnnotation: "{"})
	_, err = readReplicationReceipt(object)
	assert.Error(t, err)
	_ = unstructured.SetNestedField(object.Object, "invalid", replicationPath(replicationFeedback)...)
	_, err = replicationSnapshot(object)
	assert.Error(t, err)
}
