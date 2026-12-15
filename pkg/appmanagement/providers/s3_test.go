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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob/memblob"
	corev1 "k8s.io/api/core/v1"
)

// TestNewS3Provider_UsesConfiguredEndpoint guards against regressing to a
// client that ignores AppSource.Spec.S3.Endpoint and silently talks to real
// AWS instead of the configured endpoint.
func TestNewS3Provider_UsesConfiguredEndpoint(t *testing.T) {
	var hit bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>test-bucket</Name>
  <Prefix></Prefix>
  <KeyCount>0</KeyCount>
  <MaxKeys>1000</MaxKeys>
  <IsTruncated>false</IsTruncated>
</ListBucketResult>`))
	}))
	defer server.Close()

	source := &appsv1alpha1.AppSource{
		Spec: appsv1alpha1.AppSourceSpec{
			Type: "s3",
			S3: &appsv1alpha1.AppSourceS3Spec{
				Endpoint: server.URL,
				Region:   "us-east-1",
				Bucket:   "test-bucket",
			},
		},
	}
	secret := &corev1.Secret{
		Data: map[string][]byte{
			"s3_access_key": []byte("test-access-key"),
			"s3_secret_key": []byte("test-secret-key"),
		},
	}

	provider, err := (DefaultFactory{}).New(context.Background(), source, secret)
	if err != nil {
		t.Fatalf("DefaultFactory.New returned error: %v", err)
	}

	if err := provider.Check(context.Background()); err != nil {
		t.Errorf("Check returned error: %v", err)
	}

	if !hit {
		t.Error("configured endpoint was never contacted; S3 client is ignoring Spec.S3.Endpoint")
	}
}

func TestNewS3ProviderValidatesConfigurationAndCredentials(t *testing.T) {
	ctx := context.Background()
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{S3: &appsv1alpha1.AppSourceS3Spec{
		Bucket: "bucket",
		Region: "us-east-1",
	}}}
	tests := []struct {
		name    string
		source  *appsv1alpha1.AppSource
		secret  *corev1.Secret
		wantErr string
	}{
		{name: "nil source", wantErr: "AppSource is nil"},
		{name: "missing configuration", source: &appsv1alpha1.AppSource{}, wantErr: "S3 configuration is missing"},
		{name: "missing secret", source: source, wantErr: "credential secret is missing"},
		{name: "empty credentials", source: source, secret: &corev1.Secret{}, wantErr: "credentials are missing"},
		{name: "missing access key", source: source, secret: &corev1.Secret{Data: map[string][]byte{"s3_secret_key": []byte("secret")}}, wantErr: "credentials are missing"},
		{name: "missing secret key", source: source, secret: &corev1.Secret{Data: map[string][]byte{"s3_access_key": []byte("access")}}, wantErr: "credentials are missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewS3Provider(ctx, tt.source, tt.secret); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewS3Provider() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestS3ProviderCloseWithNilBucket(t *testing.T) {
	if err := (&S3Provider{}).Close(); err != nil {
		t.Errorf("Close() with nil bucket returned error: %v", err)
	}
}

func TestS3ProviderMethods(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()
	if err := bucket.WriteAll(ctx, "apps/package.tgz", []byte("package data"), nil); err != nil {
		t.Errorf("writing test object returned error: %v", err)
		return
	}
	provider := &S3Provider{
		source: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{S3: &appsv1alpha1.AppSourceS3Spec{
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
	if artifact.Name != "package.tgz" || artifact.ResolvedPath != "package.tgz" {
		t.Errorf("Resolve returned unexpected artifact: %+v", artifact)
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
