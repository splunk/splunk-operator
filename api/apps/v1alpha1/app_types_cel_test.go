/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/yaml"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/utils/ptr"
)

func TestAppPackageSerializationAndValidation(t *testing.T) {
	packageSchema := loadAppsCRDSchema(t, "apps").Properties["spec"].Properties["package"]
	validator := cel.NewValidator(&packageSchema, false, celconfig.PerCallLimit)
	require.NotNil(t, validator)

	tests := []struct {
		name        string
		pkg         *AppPackageSpec
		wantPackage bool
		wantPath    bool
		wantErr     bool
	}{
		{name: "omitted package"},
		{name: "omitted path", pkg: &AppPackageSpec{}, wantPackage: true},
		{name: "explicit empty path", pkg: &AppPackageSpec{Path: ptr.To("")}, wantPackage: true, wantPath: true, wantErr: true},
		{name: "valid package path", pkg: &AppPackageSpec{Path: ptr.To("apps/sample.spl")}, wantPackage: true, wantPath: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(AppSpec{Package: tt.pkg})
			require.NoError(t, err)
			var spec map[string]any
			require.NoError(t, json.Unmarshal(data, &spec))
			pkg, present := spec["package"]
			require.Equal(t, tt.wantPackage, present)
			if !present {
				return
			}
			packageObject, ok := pkg.(map[string]any)
			require.True(t, ok)
			_, present = packageObject["path"]
			assert.Equal(t, tt.wantPath, present)
			errs, _ := validator.Validate(context.Background(), field.NewPath("spec", "package"),
				&packageSchema, pkg, nil, celconfig.RuntimeCELCostBudget)
			if !tt.wantErr {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.Equal(t, "spec.package.path", errs[0].Field)
		})
	}
}

func TestAppPackagePathCELValidation(t *testing.T) {
	packageSchema := loadAppsCRDSchema(t, "apps").Properties["spec"].Properties["package"]
	validator := cel.NewValidator(&packageSchema, false, celconfig.PerCallLimit)
	require.NotNil(t, validator)

	tests := []struct {
		name    string
		pkg     map[string]any
		wantErr bool
	}{
		{name: "path omitted", pkg: map[string]any{}},
		{name: "tgz archive", pkg: map[string]any{"path": "apps/sample-app.tgz"}},
		{name: "tar.gz archive", pkg: map[string]any{"path": "apps/sample-app.tar.gz"}},
		{name: "spl archive", pkg: map[string]any{"path": "apps/sample-app.spl"}},
		{name: "non-archive extension", pkg: map[string]any{"path": "apps/readme.txt"}, wantErr: true},
		{name: "trailing whitespace", pkg: map[string]any{"path": "apps/sample-app.tgz "}, wantErr: true},
		{name: "explicit empty path", pkg: map[string]any{"path": ""}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs, _ := validator.Validate(
				context.Background(),
				field.NewPath("spec", "package"),
				&packageSchema,
				tt.pkg,
				nil,
				celconfig.RuntimeCELCostBudget,
			)
			if !tt.wantErr {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.Equal(t, "spec.package.path", errs[0].Field)
			assert.Contains(t, errs[0].Detail, "must be a valid splunk app package")
		})
	}
}

// loadAppsCRDSchema reads a generated apps.splunk.com CRD so tests exercise the shipped schema.
func loadAppsCRDSchema(t *testing.T, resource string) *structuralschema.Structural {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "crd", "bases", "apps.splunk.com_"+resource+".yaml"))
	require.NoError(t, err)

	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))

	for _, version := range crd.Spec.Versions {
		if version.Name != GroupVersion.Version {
			continue
		}
		var internal apiextensions.JSONSchemaProps
		require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
			version.Schema.OpenAPIV3Schema, &internal, nil,
		))
		structural, err := structuralschema.NewStructural(&internal)
		require.NoError(t, err)
		return structural
	}

	t.Fatalf("CRD version %q not found", GroupVersion.Version)
	return nil
}
