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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestNewSplunkbaseProviderValidatesConfigurationAndCredentials(t *testing.T) {
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
		SplunkBase: &appsv1alpha1.AppSourceSplunkbaseSpec{},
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
		{name: "empty credentials", source: source, secret: &corev1.Secret{}, wantErr: "credentials are missing"},
		{name: "missing username", source: source, secret: &corev1.Secret{Data: map[string][]byte{"password": []byte("test-password")}}, wantErr: "credentials are missing"},
		{name: "missing password", source: source, secret: &corev1.Secret{Data: map[string][]byte{"username": []byte("test-user")}}, wantErr: "credentials are missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewSplunkbaseProvider(context.Background(), tt.source, tt.secret)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestSplunkbaseCheckLimit(t *testing.T) {
	tests := []struct {
		name      string
		limit     *int32
		wantLimit string
		wantErr   bool
	}{
		{name: "omitted defaults to ten", wantLimit: "10"},
		{name: "explicit limit", limit: ptr.To(int32(25)), wantLimit: "25"},
		{name: "explicit zero is rejected", limit: ptr.To(int32(0)), wantErr: true},
		{name: "negative is rejected", limit: ptr.To(int32(-1)), wantErr: true},
		{name: "over maximum is rejected", limit: ptr.To(int32(1001)), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			provider := &SplunkbaseProvider{
				source: &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
					SplunkBase: &appsv1alpha1.AppSourceSplunkbaseSpec{Limit: tt.limit},
				}},
				client: &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					called = true
					assert.Equal(t, tt.wantLimit, request.URL.Query().Get("limit"))
					return response(http.StatusOK, "{}", 0), nil
				})},
			}
			err := provider.Check(context.Background())
			if tt.wantErr {
				require.ErrorContains(t, err, "limit must be between 1 and 1000")
				assert.False(t, called)
				return
			}
			require.NoError(t, err)
			assert.True(t, called)
		})
	}
}

func TestSplunkbaseResolveMapsAppConfIDToPackageURL(t *testing.T) {
	var requests []string
	client := &http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			requests = append(requests, request.Method+" "+request.URL.String())
			switch {
			case request.Method == http.MethodGet && request.URL.Path == "/api/v2/apps/appid/Splunk_TA_windows/":
				assert.Equal(t, "token", request.Header.Get("X-Auth-Token"))
				return response(http.StatusOK, `{"id":4353}`, 0), nil
			case request.Method == http.MethodHead && request.URL.Path == "/app/4353/release/9.1.0/download/":
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Etag": []string{`"etag-1"`}},
					Body:          io.NopCloser(strings.NewReader("")),
					ContentLength: 1234,
				}, nil
			default:
				return response(http.StatusNotFound, "not found", 0), nil
			}
		}),
	}
	provider := &SplunkbaseProvider{client: client, authToken: "token"}

	artifact, err := provider.Resolve(context.Background(), PackageSpec{
		AppID:   "Splunk_TA_windows",
		Version: "9.1.0",
	})

	require.NoError(t, err)
	require.NotNil(t, artifact)
	assert.Equal(t, "https://splunkbase.splunk.com/app/4353/release/9.1.0/download/", artifact.ResolvedPath)
	assert.Equal(t, int64(1234), artifact.Size)
	assert.Equal(t, "etag-1", artifact.ETag)
	assert.Equal(t, []string{
		"GET https://splunkbase.splunk.com/api/v2/apps/appid/Splunk_TA_windows/",
		"HEAD https://splunkbase.splunk.com/app/4353/release/9.1.0/download/",
	}, requests)
}

func TestSplunkbaseOpenUsesResolvedPackageURL(t *testing.T) {
	client := &http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, http.MethodGet, request.Method)
			assert.Equal(t, "/app/4353/release/9.1.0/download/", request.URL.Path)
			assert.Equal(t, "token", request.Header.Get("X-Auth-Token"))
			return response(http.StatusOK, "package", int64(len("package"))), nil
		}),
	}
	provider := &SplunkbaseProvider{client: client, authToken: "token"}

	reader, err := provider.Open(context.Background(), &appsv1alpha1.ResolvedArtifact{
		ResolvedPath: "https://splunkbase.splunk.com/app/4353/release/9.1.0/download/",
	})
	require.NoError(t, err)
	defer reader.Close()

	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "package", string(body))
}

func TestSplunkbaseOpenThrottleIsRetryable(t *testing.T) {
	client := &http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"19"}},
				Body:       io.NopCloser(strings.NewReader("try again")),
			}, nil
		}),
	}
	provider := &SplunkbaseProvider{client: client, authToken: "token"}

	_, err := provider.Open(context.Background(), &appsv1alpha1.ResolvedArtifact{
		ResolvedPath: "https://splunkbase.splunk.com/app/4353/release/9.1.0/download/",
	})

	var throttleErr *splunkbaseThrottleError
	require.ErrorAs(t, err, &throttleErr)
	assert.Equal(t, 19*time.Second, throttleErr.RetryAfter())
}

func TestSplunkbaseResolveRejectsInvalidMappingResponse(t *testing.T) {
	client := &http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{"id":0}`, 0), nil
		}),
	}
	provider := &SplunkbaseProvider{client: client}

	_, err := provider.Resolve(context.Background(), PackageSpec{AppID: "Splunk_TA_windows", Version: "9.1.0"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "numeric Splunkbase app ID")
}

func TestSplunkbaseResolveThrottleIsRetryable(t *testing.T) {
	client := &http.Client{
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"17"}},
				Body:       io.NopCloser(strings.NewReader("try again")),
			}, nil
		}),
	}
	provider := &SplunkbaseProvider{client: client}

	_, err := provider.Resolve(context.Background(), PackageSpec{AppID: "Splunk_TA_windows", Version: "9.1.0"})
	var throttleErr *splunkbaseThrottleError
	require.ErrorAs(t, err, &throttleErr)
	assert.Equal(t, 17*time.Second, throttleErr.RetryAfter())
}

func TestSplunkbasePackageURLValidation(t *testing.T) {
	appIDURL, err := buildSplunkbaseNumericAppIDLookupURL("app id")
	require.NoError(t, err)
	assert.Equal(t, "https://splunkbase.splunk.com/api/v2/apps/appid/app%20id/", appIDURL.String())

	_, err = buildSplunkbasePackageURL(0, "9.1.0")
	assert.Error(t, err)
	_, err = buildSplunkbasePackageURL(4353, "9.1/0")
	assert.Error(t, err)

	_, err = resolveSplunkbasePackageURL("http://splunkbase.splunk.com/app/4353/release/9.1.0/download/")
	assert.Error(t, err)

	_, err = resolveSplunkbasePackageURL("https://evil.example/app/4353/release/9.1.0/download/")
	assert.Error(t, err)
}

func response(status int, body string, contentLength int64) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: contentLength,
	}
}
