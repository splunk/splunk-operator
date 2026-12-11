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

package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	schemavalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

func TestSplunkbaseLimitSerializationAndValidation(t *testing.T) {
	sourceSchema := loadAppsCRDSchema(t, "appsources").Properties["spec"].Properties["splunkbase"]
	validator := schemavalidation.NewSchemaValidatorFromOpenAPI(sourceSchema.ToKubeOpenAPI())
	tests := []struct {
		name      string
		limit     *int32
		wantLimit int32
		wantErr   bool
	}{
		{name: "omitted defaults to ten", wantLimit: 10},
		{name: "explicit zero is invalid", limit: ptr.To(int32(0)), wantErr: true},
		{name: "minimum", limit: ptr.To(int32(1)), wantLimit: 1},
		{name: "maximum", limit: ptr.To(int32(1000)), wantLimit: 1000},
		{name: "negative is invalid", limit: ptr.To(int32(-1)), wantLimit: -1, wantErr: true},
		{name: "over maximum is invalid", limit: ptr.To(int32(1001)), wantLimit: 1001, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(AppSourceSplunkbaseSpec{Limit: tt.limit})
			require.NoError(t, err)
			var config map[string]any
			require.NoError(t, json.Unmarshal(data, &config))
			_, present := config["limit"]
			assert.Equal(t, tt.limit != nil, present)
			defaulting.Default(config, &sourceSchema)
			assert.EqualValues(t, tt.wantLimit, config["limit"])
			errs := schemavalidation.ValidateCustomResource(field.NewPath("spec", "splunkbase"), config, validator)
			if !tt.wantErr {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.Equal(t, "spec.splunkbase.limit", errs[0].Field)
		})
	}
}

func TestAppSourceEndpointSchemaValidation(t *testing.T) {
	specSchema := loadAppsCRDSchema(t, "appsources").Properties["spec"]
	tests := []struct {
		name     string
		endpoint string
		omit     bool
		wantErr  bool
	}{
		{name: "omitted endpoint", omit: true},
		{name: "empty endpoint"},
		{name: "HTTPS endpoint", endpoint: "https://storage.example.com"},
		{name: "HTTP endpoint with port", endpoint: "http://storage.example.com:9000"},
		{name: "HTTPS endpoint with port and path", endpoint: "https://storage.example.com:9443/storage/v1/"},
		{name: "missing scheme", endpoint: "storage.example.com", wantErr: true},
		{name: "unsupported scheme", endpoint: "ftp://storage.example.com", wantErr: true},
		{name: "bucket URL", endpoint: "s3://my-bucket", wantErr: true},
		{name: "scheme without address", endpoint: "https://", wantErr: true},
		{name: "leading whitespace", endpoint: " https://storage.example.com", wantErr: true},
		{name: "trailing whitespace", endpoint: "https://storage.example.com ", wantErr: true},
		{name: "embedded whitespace", endpoint: "https://storage.example.com/my path", wantErr: true},
		{name: "embedded tab", endpoint: "https://storage.example.com\t/path", wantErr: true},
		{name: "trailing newline", endpoint: "https://storage.example.com\n", wantErr: true},
	}

	for _, backend := range []string{"s3", "gcs"} {
		t.Run(backend, func(t *testing.T) {
			backendSchema, ok := specSchema.Properties[backend]
			require.True(t, ok)
			validator := schemavalidation.NewSchemaValidatorFromOpenAPI(backendSchema.ToKubeOpenAPI())
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					config := map[string]any{"bucket": "my-bucket"}
					if backend == "s3" {
						config["region"] = "us-east-1"
					}
					if !tt.omit {
						config["endpoint"] = tt.endpoint
					}
					errs := schemavalidation.ValidateCustomResource(field.NewPath("spec", backend), config, validator)
					if !tt.wantErr {
						assert.Empty(t, errs)
						return
					}
					require.Len(t, errs, 1)
					assert.Equal(t, "spec."+backend+".endpoint", errs[0].Field)
				})
			}
		})
	}
}
