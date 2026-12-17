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
	"encoding/base64"
	"io"
	"strings"
	"testing"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob/memblob"
	corev1 "k8s.io/api/core/v1"
)

func TestNewAzureBlobProviderValidatesConfigurationAndSecret(t *testing.T) {
	ctx := context.Background()
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{AzureBlob: &appsv1alpha1.AppSourceAzureBlobSpec{
		Container: "apps",
		Endpoint:  "https://example.blob.invalid",
	}}}
	validSecret := &corev1.Secret{Data: map[string][]byte{
		"azure_sa_name":       []byte("account"),
		"azure_sa_secret_key": []byte(base64.StdEncoding.EncodeToString(make([]byte, 32))),
	}}
	tests := []struct {
		name    string
		source  *appsv1alpha1.AppSource
		secret  *corev1.Secret
		wantErr string
	}{
		{name: "nil source", wantErr: "configuration is missing"},
		{name: "missing configuration", source: &appsv1alpha1.AppSource{}, wantErr: "configuration is missing"},
		{name: "missing secret", source: source, wantErr: "credential secret is missing"},
		{name: "missing account name", source: source, secret: &corev1.Secret{Data: map[string][]byte{"azure_sa_secret_key": []byte("key")}}, wantErr: "credentials are missing"},
		{name: "missing account key", source: source, secret: &corev1.Secret{Data: map[string][]byte{"azure_sa_name": []byte("account")}}, wantErr: "credentials are missing"},
		{name: "invalid account key", source: source, secret: &corev1.Secret{Data: map[string][]byte{"azure_sa_name": []byte("account"), "azure_sa_secret_key": []byte("invalid-base64")}}, wantErr: "create Azure shared key credential"},
		{name: "valid credentials", source: source, secret: validSecret},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := NewAzureBlobProvider(ctx, tt.source, tt.secret)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("NewAzureBlobProvider() error = %v, want error containing %q", err, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("NewAzureBlobProvider() returned error: %v", err)
				}
				if err := provider.Close(); err != nil {
					t.Errorf("Close() returned error: %v", err)
				}
			}
		})
	}
}

func TestAzureBlobProviderMethods(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()
	if err := bucket.WriteAll(ctx, "apps/package.tgz", []byte("package data"), nil); err != nil {
		t.Errorf("writing test object returned error: %v", err)
		return
	}
	provider := &AzureBlobProvider{
		source: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{AzureBlob: &appsv1alpha1.AppSourceAzureBlobSpec{
			Container: "apps-container",
			Path:      "apps",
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
