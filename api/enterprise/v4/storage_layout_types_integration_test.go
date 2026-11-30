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

package v4

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestStorageLayoutSchemaAdmission(t *testing.T) {
	apiClient := requireAPIServer(t)
	tests := []struct {
		name      string
		fields    map[string]any
		rejection string
	}{
		{
			name:      "defaults an omitted layout to separate",
			fields:    nil,
			rejection: "",
		},
		{
			name: "defaults a null layout to separate",
			fields: map[string]any{
				"storageLayout": nil,
			},
			rejection: "",
		},
		{
			name: "rejects an explicitly empty layout",
			fields: map[string]any{
				"storageLayout": "",
			},
			rejection: "spec.storageLayout: Unsupported value",
		},
		{
			name: "rejects an unknown layout",
			fields: map[string]any{
				"storageLayout": "unknown",
			},
			rejection: "spec.storageLayout: Unsupported value",
		},
		{
			name: "rejects lowercase separate",
			fields: map[string]any{
				"storageLayout": "separate",
			},
			rejection: "spec.storageLayout: Unsupported value",
		},
		{
			name: "rejects lowercase single",
			fields: map[string]any{
				"storageLayout": "single",
			},
			rejection: "spec.storageLayout: Unsupported value",
		},
		{
			name: "allows separate storage",
			fields: map[string]any{
				"storageLayout": "Separate",
			},
			rejection: "",
		},
		{
			name: "allows single with default settings",
			fields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "",
		},
		{
			name: "allows single with empty storage settings",
			fields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": map[string]any{},
				"etcVolumeStorageConfig":    map[string]any{},
				"varVolumeStorageConfig":    map[string]any{},
			},
			rejection: "",
		},
		{
			name: "allows single with explicit ephemeral false",
			fields: map[string]any{
				"storageLayout": "Single",
				"etcVolumeStorageConfig": map[string]any{
					"ephemeralStorage": false,
				},
				"varVolumeStorageConfig": map[string]any{
					"ephemeralStorage": false,
				},
			},
			rejection: "",
		},
		{
			name: "allows single with a storage config",
			fields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
					"storageCapacity":  "120Gi",
				},
			},
			rejection: "",
		},
		{
			name: "rejects single settings without a layout",
			fields: map[string]any{
				"singleVolumeStorageConfig": map[string]any{},
			},
			rejection: "singleVolumeStorageConfig requires storageLayout to be Single",
		},
		{
			name: "rejects single settings with separate layout",
			fields: map[string]any{
				"storageLayout":             "Separate",
				"singleVolumeStorageConfig": map[string]any{},
			},
			rejection: "singleVolumeStorageConfig requires storageLayout to be Single",
		},
		{
			name: "rejects single ephemeral etc",
			fields: map[string]any{
				"storageLayout": "Single",
				"etcVolumeStorageConfig": map[string]any{
					"ephemeralStorage": true,
				},
			},
			rejection: "etcVolumeStorageConfig cannot enable ephemeralStorage",
		},
		{
			name: "rejects single ephemeral var",
			fields: map[string]any{
				"storageLayout": "Single",
				"varVolumeStorageConfig": map[string]any{
					"ephemeralStorage": true,
				},
			},
			rejection: "varVolumeStorageConfig cannot enable ephemeralStorage",
		},
		{
			name: "rejects single with an etc storage class",
			fields: map[string]any{
				"storageLayout": "Single",
				"etcVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
				},
			},
			rejection: "etcVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName",
		},
		{
			name: "rejects single with an etc storage capacity",
			fields: map[string]any{
				"storageLayout": "Single",
				"etcVolumeStorageConfig": map[string]any{
					"storageCapacity": "10Gi",
				},
			},
			rejection: "etcVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName or storageCapacity",
		},
		{
			name: "rejects single with a var storage class",
			fields: map[string]any{
				"storageLayout": "Single",
				"varVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
				},
			},
			rejection: "varVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName",
		},
		{
			name: "rejects single with a var storage capacity",
			fields: map[string]any{
				"storageLayout": "Single",
				"varVolumeStorageConfig": map[string]any{
					"storageCapacity": "10Gi",
				},
			},
			rejection: "varVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName or storageCapacity",
		},
		{
			name: "rejects single with an explicitly empty etc storage class",
			fields: map[string]any{
				"storageLayout": "Single",
				"etcVolumeStorageConfig": map[string]any{
					"storageClassName": "",
				},
			},
			rejection: "etcVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName",
		},
		{
			name: "rejects single with an explicitly empty var storage class",
			fields: map[string]any{
				"storageLayout": "Single",
				"varVolumeStorageConfig": map[string]any{
					"storageClassName": "",
				},
			},
			rejection: "varVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName",
		},
		{
			name: "rejects single with an explicitly empty etc storage capacity",
			fields: map[string]any{
				"storageLayout": "Single",
				"etcVolumeStorageConfig": map[string]any{
					"storageCapacity": "",
				},
			},
			rejection: "etcVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName or storageCapacity",
		},
		{
			name: "rejects single with an explicitly empty var storage capacity",
			fields: map[string]any{
				"storageLayout": "Single",
				"varVolumeStorageConfig": map[string]any{
					"storageCapacity": "",
				},
			},
			rejection: "varVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName or storageCapacity",
		},
	}
	for _, version := range []string{"v3", "v4"} {
		t.Run(version, func(t *testing.T) {
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					standalone := &Standalone{
						ObjectMeta: metav1.ObjectMeta{Name: "storage-layout-schema", Namespace: "default"},
					}
					data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(standalone)
					require.NoError(t, err)
					obj := &unstructured.Unstructured{Object: data}
					obj.SetGroupVersionKind(schema.GroupVersionKind{Group: GroupVersion.Group, Version: version, Kind: "Standalone"})
					for key, value := range tc.fields {
						require.NoError(t, unstructured.SetNestedField(obj.Object, value, "spec", key))
					}

					err = apiClient.Create(t.Context(), obj, client.DryRunAll)
					if tc.rejection != "" {
						require.True(t, apierrors.IsInvalid(err), "expected schema rejection, got %v", err)
						require.ErrorContains(t, err, tc.rejection)
						return
					}
					require.NoError(t, err)
					layout, present, err := unstructured.NestedString(obj.Object, "spec", "storageLayout")
					require.NoError(t, err)
					require.True(t, present)
					if expected := tc.fields["storageLayout"]; expected != nil {
						require.Equal(t, expected, layout)
					} else {
						require.Equal(t, "Separate", layout)
					}
				})
			}
		})
	}
}

func TestSingleVolumeStorageSchemaValidation(t *testing.T) {
	apiClient := requireAPIServer(t)
	tests := []struct {
		name      string
		field     string
		value     any
		rejection string
	}{
		{
			name:      "omitted class",
			field:     "storageClassName",
			value:     nil,
			rejection: "",
		},
		{
			name:      "empty class",
			field:     "storageClassName",
			value:     "",
			rejection: "",
		},
		{
			name:      "simple class",
			field:     "storageClassName",
			value:     "fast",
			rejection: "",
		},
		{
			name:      "DNS subdomain class",
			field:     "storageClassName",
			value:     "ssd-1.storage.example",
			rejection: "",
		},
		{
			name:      "maximum length class",
			field:     "storageClassName",
			value:     strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61),
			rejection: "",
		},
		{
			name:      "uppercase class",
			field:     "storageClassName",
			value:     "Fast",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "slash in class",
			field:     "storageClassName",
			value:     "bad/class",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "underscore in class",
			field:     "storageClassName",
			value:     "bad_class",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "leading hyphen in class",
			field:     "storageClassName",
			value:     "-fast",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "trailing hyphen in class",
			field:     "storageClassName",
			value:     "fast-",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "empty DNS label in class",
			field:     "storageClassName",
			value:     "fast..example",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "trailing dot in class",
			field:     "storageClassName",
			value:     "fast.example.",
			rejection: "storageClassName must be a valid DNS-1123 subdomain",
		},
		{
			name:      "class exceeds maximum length",
			field:     "storageClassName",
			value:     strings.Repeat("a", 254),
			rejection: "may not be more than 253",
		},
		{
			name:      "omitted capacity",
			field:     "storageCapacity",
			value:     nil,
			rejection: "",
		},
		{
			name:      "empty capacity",
			field:     "storageCapacity",
			value:     "",
			rejection: "",
		},
		{
			name:      "binary capacity",
			field:     "storageCapacity",
			value:     "120Gi",
			rejection: "",
		},
		{
			name:      "capacity below one GiB",
			field:     "storageCapacity",
			value:     "512Mi",
			rejection: "",
		},
		{
			name:      "fractional capacity",
			field:     "storageCapacity",
			value:     "0.5Gi",
			rejection: "",
		},
		{
			name:      "decimal capacity",
			field:     "storageCapacity",
			value:     "1000M",
			rejection: "",
		},
		{
			name:      "exponent capacity",
			field:     "storageCapacity",
			value:     "1e3",
			rejection: "",
		},
		{
			name:      "one byte capacity",
			field:     "storageCapacity",
			value:     "1",
			rejection: "",
		},
		{
			name:      "positive fractional byte capacity",
			field:     "storageCapacity",
			value:     "0.001",
			rejection: "",
		},
		{
			name:      "malformed capacity",
			field:     "storageCapacity",
			value:     "invalid",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "invalid capacity suffix",
			field:     "storageCapacity",
			value:     "1GiB",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "whitespace capacity",
			field:     "storageCapacity",
			value:     " ",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "zero capacity",
			field:     "storageCapacity",
			value:     "0",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "zero binary capacity",
			field:     "storageCapacity",
			value:     "0Gi",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "zero decimal capacity",
			field:     "storageCapacity",
			value:     "0m",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "negative capacity",
			field:     "storageCapacity",
			value:     "-1Gi",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
		{
			name:      "negative fractional capacity",
			field:     "storageCapacity",
			value:     "-0.5Gi",
			rejection: "storageCapacity must be a positive Kubernetes storage quantity",
		},
	}
	for _, version := range []string{"v3", "v4"} {
		t.Run(version, func(t *testing.T) {
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&Standalone{})
					require.NoError(t, err)
					obj := &unstructured.Unstructured{Object: data}
					obj.SetGroupVersionKind(schema.GroupVersionKind{Group: GroupVersion.Group, Version: version, Kind: "Standalone"})
					obj.SetNamespace("default")
					obj.SetGenerateName("single-volume-validation-")
					require.NoError(t, unstructured.SetNestedField(obj.Object, "Single", "spec", "storageLayout"))
					config := map[string]any{}
					if tc.value != nil {
						config[tc.field] = tc.value
					}
					require.NoError(t, unstructured.SetNestedMap(obj.Object, config, "spec", "singleVolumeStorageConfig"))
					err = apiClient.Create(t.Context(), obj, client.DryRunAll)
					if tc.rejection == "" {
						require.NoError(t, err)
						return
					}
					require.True(t, apierrors.IsInvalid(err), "expected schema rejection, got %v", err)
					require.ErrorContains(t, err, "spec.singleVolumeStorageConfig."+tc.field)
					require.ErrorContains(t, err, tc.rejection)

					// Also exercise UPDATE admission, checking the field validation
					// message so immutability alone cannot make this test pass.
					require.NoError(t, unstructured.SetNestedMap(obj.Object, map[string]any{}, "spec", "singleVolumeStorageConfig"))
					require.NoError(t, apiClient.Create(t.Context(), obj))
					original := obj.DeepCopy()
					t.Cleanup(func() { require.NoError(t, apiClient.Delete(context.Background(), original)) })
					require.NoError(t, unstructured.SetNestedMap(obj.Object, config, "spec", "singleVolumeStorageConfig"))
					err = apiClient.Update(t.Context(), obj)
					require.True(t, apierrors.IsInvalid(err), "expected schema rejection, got %v", err)
					require.ErrorContains(t, err, "spec.singleVolumeStorageConfig."+tc.field)
					require.ErrorContains(t, err, tc.rejection)
					stored := original.DeepCopy()
					require.NoError(t, apiClient.Get(t.Context(), client.ObjectKeyFromObject(original), stored))
					require.Equal(t, original.Object["spec"], stored.Object["spec"])
				})
			}
		})
	}
}

func TestStorageLayoutSchemaUpdates(t *testing.T) {
	apiClient := requireAPIServer(t)
	configured := map[string]any{
		"storageClassName": "fast",
		"storageCapacity":  "120Gi",
	}
	tests := []struct {
		name      string
		oldFields map[string]any
		newFields map[string]any
		rejection string
	}{
		{
			name:      "defaults an omitted layout on update",
			oldFields: nil,
			newFields: nil,
			rejection: "",
		},
		{
			name:      "allows omitted to separate",
			oldFields: nil,
			newFields: map[string]any{
				"storageLayout": "Separate",
			},
			rejection: "",
		},
		{
			name: "allows separate to omitted",
			oldFields: map[string]any{
				"storageLayout": "Separate",
			},
			newFields: nil,
			rejection: "",
		},
		{
			name: "defaults separate to null",
			oldFields: map[string]any{
				"storageLayout": "Separate",
			},
			newFields: map[string]any{
				"storageLayout": nil,
			},
			rejection: "",
		},
		{
			name:      "rejects omitted to single",
			oldFields: nil,
			newFields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name: "rejects separate to single",
			oldFields: map[string]any{
				"storageLayout": "Separate",
			},
			newFields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name: "rejects single to separate",
			oldFields: map[string]any{
				"storageLayout": "Single",
			},
			newFields: map[string]any{
				"storageLayout": "Separate",
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name: "rejects single to omitted",
			oldFields: map[string]any{
				"storageLayout": "Single",
			},
			newFields: nil,
			rejection: "storageLayout is immutable after creation",
		},
		{
			name: "rejects single to null",
			oldFields: map[string]any{
				"storageLayout": "Single",
			},
			newFields: map[string]any{
				"storageLayout": nil,
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name: "allows unrelated updates in single mode",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			newFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
				"replicas":                  int64(2),
			},
			rejection: "",
		},
		{
			name: "allows omitting empty optional settings",
			oldFields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "",
					"storageCapacity":  "",
				},
			},
			newFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": map[string]any{},
			},
			rejection: "",
		},
		{
			name: "rejects adding single settings",
			oldFields: map[string]any{
				"storageLayout": "Single",
			},
			newFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects adding empty single settings",
			oldFields: map[string]any{
				"storageLayout": "Single",
			},
			newFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": map[string]any{},
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects removing single settings",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			newFields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects removing empty single settings",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": map[string]any{},
			},
			newFields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects changing the single class",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			newFields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "slow",
					"storageCapacity":  "120Gi",
				},
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects changing the single capacity",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			newFields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
					"storageCapacity":  "150Gi",
				},
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects clearing the single class",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			newFields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageCapacity": "120Gi",
				},
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name: "rejects clearing the single capacity",
			oldFields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": configured,
			},
			newFields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
				},
			},
			rejection: "singleVolumeStorageConfig is immutable after creation",
		},
		{
			name:      "allows separate storage edits",
			oldFields: nil,
			newFields: map[string]any{
				"etcVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
					"storageCapacity":  "20Gi",
				},
				"varVolumeStorageConfig": map[string]any{
					"ephemeralStorage": true,
				},
			},
			rejection: "",
		},
	}
	for _, version := range []string{"v3", "v4"} {
		t.Run(version, func(t *testing.T) {
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&Standalone{})
					require.NoError(t, err)
					obj := &unstructured.Unstructured{Object: data}
					obj.SetGroupVersionKind(schema.GroupVersionKind{Group: GroupVersion.Group, Version: version, Kind: "Standalone"})
					obj.SetNamespace("default")
					obj.SetGenerateName("storage-layout-update-")
					for key, value := range tc.oldFields {
						require.NoError(t, unstructured.SetNestedField(obj.Object, value, "spec", key))
					}
					require.NoError(t, apiClient.Create(t.Context(), obj))
					original := obj.DeepCopy()
					t.Cleanup(func() { require.NoError(t, apiClient.Delete(context.Background(), original)) })

					unstructured.RemoveNestedField(obj.Object, "spec", "storageLayout")
					for key := range tc.oldFields {
						unstructured.RemoveNestedField(obj.Object, "spec", key)
					}
					for key, value := range tc.newFields {
						require.NoError(t, unstructured.SetNestedField(obj.Object, value, "spec", key))
					}
					err = apiClient.Update(t.Context(), obj)
					if tc.rejection == "" {
						require.NoError(t, err)
						layout, present, err := unstructured.NestedString(obj.Object, "spec", "storageLayout")
						require.NoError(t, err)
						require.True(t, present)
						if expected := tc.newFields["storageLayout"]; expected != nil {
							require.Equal(t, expected, layout)
						} else {
							require.Equal(t, "Separate", layout)
						}
						return
					}
					require.True(t, apierrors.IsInvalid(err), "expected schema rejection, got %v", err)
					require.ErrorContains(t, err, tc.rejection)
					stored := original.DeepCopy()
					require.NoError(t, apiClient.Get(t.Context(), client.ObjectKeyFromObject(original), stored))
					require.Equal(t, original.Object["spec"], stored.Object["spec"], "rejected update must leave the stored spec unchanged")
				})
			}
		})
	}
}

func TestStorageLayoutSchemaSpecPresence(t *testing.T) {
	apiClient := requireAPIServer(t)
	resources := []struct {
		version  string
		kind     string
		template client.Object
	}{
		{
			version:  "v3",
			kind:     "ClusterMaster",
			template: &ClusterManager{},
		},
		{
			version:  "v3",
			kind:     "IndexerCluster",
			template: &IndexerCluster{},
		},
		{
			version:  "v3",
			kind:     "LicenseMaster",
			template: &LicenseManager{},
		},
		{
			version:  "v3",
			kind:     "MonitoringConsole",
			template: &MonitoringConsole{},
		},
		{
			version:  "v3",
			kind:     "SearchHeadCluster",
			template: &SearchHeadCluster{},
		},
		{
			version:  "v3",
			kind:     "Standalone",
			template: &Standalone{},
		},
		{
			version:  "v4",
			kind:     "ClusterManager",
			template: &ClusterManager{},
		},
		{
			version:  "v4",
			kind:     "IndexerCluster",
			template: &IndexerCluster{},
		},
		{
			version:  "v4",
			kind:     "LicenseManager",
			template: &LicenseManager{},
		},
		{
			version:  "v4",
			kind:     "MonitoringConsole",
			template: &MonitoringConsole{},
		},
		{
			version:  "v4",
			kind:     "SearchHeadCluster",
			template: &SearchHeadCluster{},
		},
		{
			version:  "v4",
			kind:     "Standalone",
			template: &Standalone{},
		},
	}
	tests := []struct {
		name      string
		oldSpec   bool
		newSpec   bool
		fields    map[string]any
		rejection string
	}{
		{
			name:      "allows metadata updates with spec omitted",
			oldSpec:   false,
			newSpec:   false,
			fields:    nil,
			rejection: "",
		},
		{
			name:      "allows adding a default spec",
			oldSpec:   false,
			newSpec:   true,
			fields:    nil,
			rejection: "",
		},
		{
			name:    "allows adding a Separate spec",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"storageLayout": "Separate",
			},
			rejection: "",
		},
		{
			name:    "allows adding unrelated and legacy storage fields",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"image": "splunk/splunk:test",
				"etcVolumeStorageConfig": map[string]any{
					"storageCapacity": "20Gi",
				},
			},
			rejection: "",
		},
		{
			name:    "rejects adding a Single spec",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name:    "rejects adding a Single spec with empty settings",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"storageLayout":             "Single",
				"singleVolumeStorageConfig": map[string]any{},
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name:    "rejects adding a configured Single spec",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
					"storageCapacity":  "120Gi",
				},
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name:    "rejects adding empty single volume settings with a default spec",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"singleVolumeStorageConfig": map[string]any{},
			},
			rejection: "singleVolumeStorageConfig requires storageLayout to be Single",
		},
		{
			name:    "rejects adding single volume settings with a default spec",
			oldSpec: false,
			newSpec: true,
			fields: map[string]any{
				"singleVolumeStorageConfig": map[string]any{
					"storageCapacity": "120Gi",
				},
			},
			rejection: "singleVolumeStorageConfig requires storageLayout to be Single",
		},
		{
			name:    "allows removing a Separate spec",
			oldSpec: true,
			newSpec: false,
			fields: map[string]any{
				"storageLayout": "Separate",
				"image":         "splunk/splunk:test",
				"etcVolumeStorageConfig": map[string]any{
					"storageCapacity": "20Gi",
				},
			},
			rejection: "",
		},
		{
			name:    "rejects removing a Single spec",
			oldSpec: true,
			newSpec: false,
			fields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name:    "rejects removing a configured Single spec",
			oldSpec: true,
			newSpec: false,
			fields: map[string]any{
				"storageLayout": "Single",
				"singleVolumeStorageConfig": map[string]any{
					"storageClassName": "fast",
					"storageCapacity":  "120Gi",
				},
			},
			rejection: "storageLayout is immutable after creation",
		},
		{
			name:    "allows metadata updates with a Single spec",
			oldSpec: true,
			newSpec: true,
			fields: map[string]any{
				"storageLayout": "Single",
			},
			rejection: "",
		},
	}
	for _, resource := range resources {
		t.Run(resource.version+"/"+resource.kind, func(t *testing.T) {
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(resource.template)
					require.NoError(t, err)
					spec, present, err := unstructured.NestedMap(data, "spec")
					require.NoError(t, err)
					require.True(t, present)
					for key, value := range tc.fields {
						require.NoError(t, unstructured.SetNestedField(spec, value, key))
					}
					obj := &unstructured.Unstructured{Object: data}
					obj.SetGroupVersionKind(schema.GroupVersionKind{Group: GroupVersion.Group, Version: resource.version, Kind: resource.kind})
					obj.SetNamespace("default")
					obj.SetGenerateName("storage-spec-presence-")
					if tc.oldSpec {
						require.NoError(t, unstructured.SetNestedMap(obj.Object, spec, "spec"))
					} else {
						unstructured.RemoveNestedField(obj.Object, "spec")
					}
					require.NoError(t, apiClient.Create(t.Context(), obj))
					original := obj.DeepCopy()
					t.Cleanup(func() { require.NoError(t, apiClient.Delete(context.Background(), original)) })

					obj.SetLabels(map[string]string{"test": "storage-spec-presence"})
					if tc.newSpec {
						require.NoError(t, unstructured.SetNestedMap(obj.Object, spec, "spec"))
					} else {
						unstructured.RemoveNestedField(obj.Object, "spec")
					}
					err = apiClient.Update(t.Context(), obj)
					if tc.rejection == "" {
						require.NoError(t, err)
						_, present := obj.Object["spec"]
						require.Equal(t, tc.newSpec, present)
						if tc.newSpec && tc.fields["image"] != nil {
							image, _, err := unstructured.NestedString(obj.Object, "spec", "image")
							require.NoError(t, err)
							require.Equal(t, tc.fields["image"], image)
							capacity, _, err := unstructured.NestedString(obj.Object, "spec", "etcVolumeStorageConfig", "storageCapacity")
							require.NoError(t, err)
							require.Equal(t, "20Gi", capacity)
						}
						return
					}
					require.True(t, apierrors.IsInvalid(err), "expected schema rejection, got %v", err)
					require.ErrorContains(t, err, tc.rejection)
					stored := original.DeepCopy()
					require.NoError(t, apiClient.Get(t.Context(), client.ObjectKeyFromObject(original), stored))
					require.Equal(t, original.Object["spec"], stored.Object["spec"], "rejected update must leave the stored spec unchanged")
				})
			}
		})
	}
}
