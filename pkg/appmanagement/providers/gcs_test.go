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

package providers

import (
	"context"
	"io"
	"strings"
	"testing"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob/memblob"
	corev1 "k8s.io/api/core/v1"
)

func TestNewGCSProviderValidatesConfigurationAndSecret(t *testing.T) {
	ctx := context.Background()
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{GCS: &appsv1alpha1.AppSourceGCSSpec{
		Bucket:   "apps",
		Endpoint: " http://storage.example.test ",
	}}}
	validSecret := &corev1.Secret{Data: map[string][]byte{"key.json": []byte(`{"type":"authorized_user","client_id":"id","client_secret":"secret","refresh_token":"refresh"}`)}}
	tests := []struct {
		name    string
		source  *appsv1alpha1.AppSource
		secret  *corev1.Secret
		wantErr string
	}{
		{name: "nil source", wantErr: "configuration is missing"},
		{name: "missing configuration", source: &appsv1alpha1.AppSource{}, wantErr: "configuration is missing"},
		{name: "missing secret", source: source, wantErr: "key.json is missing"},
		{name: "empty secret", source: source, secret: &corev1.Secret{}, wantErr: "key.json is missing"},
		{name: "missing key data", source: source, secret: &corev1.Secret{Data: map[string][]byte{"key.json": nil}}, wantErr: "key.json is missing"},
		{name: "invalid key data", source: source, secret: &corev1.Secret{Data: map[string][]byte{"key.json": []byte("invalid-json")}}, wantErr: "create GCS client"},
		{name: "valid credentials", source: source, secret: validSecret},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := NewGCSProvider(ctx, tt.source, tt.secret)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("NewGCSProvider() error = %v, want error containing %q", err, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("NewGCSProvider() returned error: %v", err)
				}
				if err := provider.Close(); err != nil {
					t.Errorf("Close() returned error: %v", err)
				}
			}
		})
	}
}

func TestGCSProviderMethods(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()
	if err := bucket.WriteAll(ctx, "apps/package.tgz", []byte("package data"), nil); err != nil {
		t.Errorf("writing test object returned error: %v", err)
		return
	}
	provider := &GCSProvider{
		source: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{GCS: &appsv1alpha1.AppSourceGCSSpec{
			Bucket: "apps-bucket",
			Path:   "apps",
		}}},
		bucket: bucket,
	}
	if err := provider.Check(ctx); err != nil {
		t.Errorf("Check returned error: %v", err)
	}
	artifact, err := provider.Resolve(ctx, PackageSpec{Path: "package.tgz"})
	if err != nil {
		t.Errorf("Resolve returned error: %v", err)
		return
	}
	reader, err := provider.Open(ctx, artifact)
	if err != nil {
		t.Errorf("Open returned error: %v", err)
		return
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		t.Errorf("reading Open result returned error: %v", err)
		_ = reader.Close()
		return
	}
	if err := reader.Close(); err != nil {
		t.Errorf("closing Open result returned error: %v", err)
	}
	if string(content) != "package data" {
		t.Errorf("Open returned %q, want package contents", content)
	}
	if err := provider.Close(); err != nil {
		t.Errorf("Close returned error: %v", err)
	}
}
