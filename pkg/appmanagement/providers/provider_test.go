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
	"net/http"
	"strings"
	"testing"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func TestValidatePackagePath(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		want    string
		wantErr bool
	}{
		{name: "normalizes relative path", path: "apps/../package.tgz", want: "package.tgz"},
		{name: "nested relative path", path: "apps/package.tgz", want: "apps/package.tgz"},
		{name: "rejects empty path", path: "", wantErr: true},
		{name: "rejects current directory", path: ".", wantErr: true},
		{name: "rejects parent directory", path: "..", wantErr: true},
		{name: "rejects traversal", path: "../package.tgz", wantErr: true},
		{name: "rejects absolute path", path: "/package.tgz", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validatePackagePath(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("validatePackagePath(%q) error = %v, wantErr %t", tt.path, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("validatePackagePath(%q) = %q, want %q", tt.path, got, tt.want)
			}
			if tt.wantErr && err != nil && !strings.Contains(err.Error(), tt.path) {
				t.Errorf("error %q does not include rejected path %q", err, tt.path)
			}
		})
	}
}

func TestDefaultFactoryNewValidation(t *testing.T) {
	factory := DefaultFactory{}
	ctx := context.Background()
	tests := []struct {
		name string
		src  *appsv1alpha1.AppSource
		want string
	}{
		{name: "nil source", want: "AppSource must not be nil"},
		{name: "unsupported type", src: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "unknown"}}, want: `unsupported AppSource type "unknown"`},
		{name: "missing S3 config", src: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "s3"}}, want: "S3 configuration is missing"},
		{name: "missing Git config", src: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "git"}}, want: "git configuration is missing"},
		{name: "missing Splunkbase config", src: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "splunkbase"}}, want: "splunkbase configuration is missing"},
		{name: "missing GCS config", src: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "gcs"}}, want: "GCS configuration is missing"},
		{name: "missing Azure config", src: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{Type: "azureBlob"}}, want: "azure Blob configuration is missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := factory.New(ctx, tt.src, nil); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("New() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDefaultFactoryNewGitProvider(t *testing.T) {
	repoURL, ref := initLocalGitRepo(t, "app.conf", "version = 1.0.0\n")
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
		Type: "git",
		Git:  &appsv1alpha1.AppSourceGitSpec{Repo: repoURL, Ref: ref.String()},
	}}

	provider, err := (DefaultFactory{}).New(context.Background(), source, nil)
	if err != nil {
		t.Fatalf("DefaultFactory.New() returned error: %v", err)
	}
	gitProvider, ok := provider.(*GitProvider)
	if !ok {
		t.Fatalf("DefaultFactory.New() returned %T, want *GitProvider", provider)
	}
	if err := gitProvider.Check(context.Background()); err != nil {
		t.Errorf("GitProvider.Check() returned error: %v", err)
	}
	if err := gitProvider.Close(); err != nil {
		t.Errorf("GitProvider.Close() returned error: %v", err)
	}
}

func TestDefaultFactoryNewSplunkbaseProvider(t *testing.T) {
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
		Type:       "splunkbase",
		SplunkBase: &appsv1alpha1.AppSourceSplunkbaseSpec{},
	}}
	secret := &corev1.Secret{Data: map[string][]byte{
		"username": []byte("test-user"),
		"password": []byte("test-password"),
	}}

	// The constructor logs in using its own HTTP client, so mock its transport.
	previousTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	http.DefaultTransport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		switch request.Method + " " + request.URL.String() {
		case "POST https://splunkbase.splunk.com/api/account:login/":
			return response(http.StatusOK, "<response><id>test-token</id></response>", -1), nil
		case "GET https://splunkbase.splunk.com/api/v1/app/?limit=10&offset=0":
			if request.Header.Get("X-Auth-Token") != "test-token" {
				t.Error("Check() request did not include the login response token")
			}
			return response(http.StatusOK, "{}", 2), nil
		default:
			t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
			return nil, nil
		}
	})

	provider, err := (DefaultFactory{}).New(context.Background(), source, secret)
	if err != nil {
		t.Fatalf("DefaultFactory.New() returned error: %v", err)
	}
	splunkbaseProvider, ok := provider.(*SplunkbaseProvider)
	if !ok {
		t.Fatalf("DefaultFactory.New() returned %T, want *SplunkbaseProvider", provider)
	}
	if err := splunkbaseProvider.Check(context.Background()); err != nil {
		t.Errorf("SplunkbaseProvider.Check() returned error: %v", err)
	}
	if err := splunkbaseProvider.Close(); err != nil {
		t.Errorf("SplunkbaseProvider.Close() returned error: %v", err)
	}
}
