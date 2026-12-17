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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	splunkbaseBaseURL       = "https://splunkbase.splunk.com/"
	splunkbaseLoginURL      = "https://splunkbase.splunk.com/api/account:login/"
	splunkbaseAppsURL       = "https://splunkbase.splunk.com/api/v1/app/"
	splunkbaseRequestTimout = 30 * time.Second
	splunkbaseRetryDefault  = 30 * time.Second
)

var (
	splunkbaseThrottlePattern = regexp.MustCompile(`(?i)expected available in (\d+) seconds?`)
	splunkbaseVersionPattern  = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*)?(?:\+[0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*)?$`)
)

// splunkbaseThrottleError carries the delay requested by a throttled Splunkbase
// response so the AppSource reconciler can requeue without treating it as a
// permanent backend failure.
type splunkbaseThrottleError struct {
	message    string
	retryAfter time.Duration
}

// Error returns the Splunkbase throttling failure message.
func (e *splunkbaseThrottleError) Error() string { return e.message }

// RetryAfter returns the delay requested by Splunkbase or the provider fallback.
func (e *splunkbaseThrottleError) RetryAfter() time.Duration { return e.retryAfter }

// SplunkbaseProvider authenticates to Splunkbase and resolves application
// download URLs into metadata and package streams.
type SplunkbaseProvider struct {
	source    *appsv1alpha1.AppSource
	client    *http.Client
	authToken string
}

var _ Provider = (*SplunkbaseProvider)(nil)

// NewSplunkbaseProvider authenticates with the username and password in secret
// and retains the returned token for subsequent API and package requests.
func NewSplunkbaseProvider(
	ctx context.Context,
	source *appsv1alpha1.AppSource,
	secret *corev1.Secret,
) (*SplunkbaseProvider, error) {
	if source == nil || source.Spec.SplunkBase == nil {
		return nil, fmt.Errorf("splunkbase configuration is missing")
	}
	if secret == nil {
		return nil, fmt.Errorf("splunkbase credential secret is missing")
	}
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if username == "" || password == "" {
		return nil, fmt.Errorf("splunkbase credentials are missing")
	}

	form := url.Values{"username": {username}, "password": {password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, splunkbaseLoginURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build Splunkbase login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := &http.Client{
		Timeout: splunkbaseRequestTimout,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if !isTrustedSplunkbaseURL(req.URL) {
				return fmt.Errorf("Splunkbase redirect target must use an HTTPS splunkbase.splunk.com host")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("authenticate with Splunkbase: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("splunkbase authentication returned HTTP %d", resp.StatusCode)
	}

	var tokenResponse struct {
		ID string `xml:"id"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokenResponse); err != nil {
		return nil, fmt.Errorf("decode Splunkbase authentication token: %w", err)
	}
	if strings.TrimSpace(tokenResponse.ID) == "" {
		return nil, fmt.Errorf("splunkbase authentication response did not contain a token")
	}

	return &SplunkbaseProvider{
		source:    source.DeepCopy(),
		client:    client,
		authToken: strings.TrimSpace(tokenResponse.ID),
	}, nil
}

// Check verifies authenticated access to the Splunkbase app-list endpoint. HTTP
// 429 responses are returned with retry timing understood by the reconciler.
func (p *SplunkbaseProvider) Check(ctx context.Context) error {
	limit := int32(10)
	if p.source.Spec.SplunkBase.Limit != nil {
		limit = *p.source.Spec.SplunkBase.Limit
	}
	if limit < 1 || limit > 1000 {
		return fmt.Errorf("splunkbase limit must be between 1 and 1000")
	}
	checkURL := fmt.Sprintf("%s?limit=%d&offset=0", splunkbaseAppsURL, limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	if err != nil {
		return fmt.Errorf("build Splunkbase check request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Auth-Token", p.authToken)

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("check Splunkbase access: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode == http.StatusTooManyRequests {
		return &splunkbaseThrottleError{
			message:    fmt.Sprintf("splunkbase check returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
			retryAfter: splunkbaseRetryAfter(resp.Header.Get("Retry-After"), body),
		}
	}
	return fmt.Errorf("splunkbase check returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

// Resolve maps the App manifest appID to the numeric Splunkbase app ID, builds the
// versioned package URL, and returns package metadata without downloading the
// package payload. When Splunkbase omits an ETag, a deterministic hash of the
// URL and available headers is used instead.
func (p *SplunkbaseProvider) Resolve(ctx context.Context, packageSpec PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	if !splunkbaseVersionPattern.MatchString(packageSpec.Version) {
		return nil, fmt.Errorf("invalid Splunkbase package version %q", packageSpec.Version)
	}

	numericAppID, err := p.lookupSplunkbaseNumericAppID(ctx, packageSpec.AppID)
	if err != nil {
		return nil, err
	}
	packageURL, err := buildSplunkbasePackageURL(numericAppID, packageSpec.Version)
	if err != nil {
		return nil, err
	}

	req, err := p.newRequest(ctx, http.MethodHead, packageURL)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("resolve Splunkbase package for app ID %q: %w", packageSpec.AppID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &splunkbaseThrottleError{
				message:    fmt.Sprintf("resolve Splunkbase package for app ID %q returned HTTP %d: %s", packageSpec.AppID, resp.StatusCode, strings.TrimSpace(string(body))),
				retryAfter: splunkbaseRetryAfter(resp.Header.Get("Retry-After"), body),
			}
		}
		return nil, fmt.Errorf("resolve Splunkbase package for app ID %q: HTTP %d: %s", packageSpec.AppID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if resp.ContentLength < 0 {
		return nil, fmt.Errorf("resolve Splunkbase package for app ID %q: missing Content-Length", packageSpec.AppID)
	}

	name := splunkbaseResponseFilename(resp, packageURL)
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	lastModified, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	if lastModified.IsZero() {
		lastModified = time.Now()
	}
	if etag == "" {
		hash := sha256.Sum256([]byte(packageURL.String() + "\x00" + resp.Header.Get("Last-Modified") + "\x00" + strconv.FormatInt(resp.ContentLength, 10)))
		etag = hex.EncodeToString(hash[:])
	}

	return &appsv1alpha1.ResolvedArtifact{
		Name:            name,
		ResolvedPath:    packageURL.String(),
		ETag:            etag,
		Size:            resp.ContentLength,
		LastFetchedTime: metav1.NewTime(lastModified),
	}, nil
}

// lookupSplunkbaseNumericAppID maps an app ID to Splunkbase's numeric app ID.
func (p *SplunkbaseProvider) lookupSplunkbaseNumericAppID(ctx context.Context, appID string) (int64, error) {
	if appID == "" {
		return 0, fmt.Errorf("splunkbase appID is required")
	}

	lookupURL, err := buildSplunkbaseNumericAppIDLookupURL(appID)
	if err != nil {
		return 0, err
	}
	req, err := p.newRequest(ctx, http.MethodGet, lookupURL)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("lookup Splunkbase numeric app ID for %q: %w", appID, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("read Splunkbase app ID response for %q: %w", appID, err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		if resp.StatusCode == http.StatusTooManyRequests {
			return 0, &splunkbaseThrottleError{
				message:    fmt.Sprintf("lookup Splunkbase numeric app ID for %q returned HTTP %d: %s", appID, resp.StatusCode, strings.TrimSpace(string(body))),
				retryAfter: splunkbaseRetryAfter(resp.Header.Get("Retry-After"), body),
			}
		}
		return 0, fmt.Errorf("lookup Splunkbase numeric app ID for %q returned HTTP %d: %s", appID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	numericAppID, err := parseSplunkbaseNumericAppID(body)
	if err != nil {
		return 0, fmt.Errorf("decode Splunkbase app ID response for %q: %w", appID, err)
	}
	return numericAppID, nil
}

// parseSplunkbaseNumericAppID accepts the numeric id returned by the app details API.
func parseSplunkbaseNumericAppID(body []byte) (int64, error) {
	var response struct {
		NumericAppID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return 0, err
	}
	if response.NumericAppID <= 0 {
		return 0, fmt.Errorf("response does not contain a positive numeric Splunkbase app ID")
	}
	return response.NumericAppID, nil
}

func buildSplunkbaseNumericAppIDLookupURL(appID string) (*url.URL, error) {
	if appID == "" {
		return nil, fmt.Errorf("invalid Splunkbase app.conf ID %q", appID)
	}
	baseURL, err := url.Parse(splunkbaseBaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse Splunkbase base URL: %w", err)
	}
	return url.Parse(strings.TrimSuffix(baseURL.String(), "/") + "/api/v2/apps/appid/" + url.PathEscape(appID) + "/")
}

func buildSplunkbasePackageURL(numericAppID int64, version string) (*url.URL, error) {
	if numericAppID <= 0 {
		return nil, fmt.Errorf("invalid numeric Splunkbase app ID %d", numericAppID)
	}
	if !splunkbaseVersionPattern.MatchString(version) {
		return nil, fmt.Errorf("invalid Splunkbase package version %q", version)
	}

	baseURL, err := url.Parse(splunkbaseBaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse Splunkbase base URL: %w", err)
	}
	baseURL.Path = strings.TrimSuffix(baseURL.Path, "/") + "/app/" + strconv.FormatInt(numericAppID, 10) + "/release/" + version + "/download/"
	return baseURL, nil
}

// Open performs an authenticated GET for the resolved Splunkbase package. The
// caller must close the returned response body.
func (p *SplunkbaseProvider) Open(ctx context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	if artifact == nil {
		return nil, fmt.Errorf("resolved artifact is nil")
	}
	packageURL, err := resolveSplunkbasePackageURL(artifact.ResolvedPath)
	if err != nil {
		return nil, err
	}
	req, err := p.newRequest(ctx, http.MethodGet, packageURL)
	if err != nil {
		return nil, err
	}
	downloadClient := *p.client
	downloadClient.Timeout = 0
	resp, err := downloadClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("open Splunkbase package %q: %w", artifact.ResolvedPath, err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			return nil, &splunkbaseThrottleError{
				message:    fmt.Sprintf("open Splunkbase package %q returned HTTP 429: %s", artifact.ResolvedPath, strings.TrimSpace(string(body))),
				retryAfter: splunkbaseRetryAfter(resp.Header.Get("Retry-After"), body),
			}
		}
		resp.Body.Close()
		return nil, fmt.Errorf("open Splunkbase package %q: HTTP %d", artifact.ResolvedPath, resp.StatusCode)
	}
	return resp.Body, nil
}

// Close is a no-op because the shared HTTP client does not require closing.
func (p *SplunkbaseProvider) Close() error { return nil }

// newRequest constructs an authenticated request for a validated package URL.
func (p *SplunkbaseProvider) newRequest(ctx context.Context, method string, packageURL *url.URL) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, packageURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build Splunkbase package request: %w", err)
	}
	req.Header.Set("X-Auth-Token", p.authToken)
	return req, nil
}

// resolveSplunkbasePackageURL validates a generated or persisted Splunkbase
// package URL and rejects non-HTTPS or off-domain destinations.
func resolveSplunkbasePackageURL(packagePath string) (*url.URL, error) {
	packageURL, err := url.Parse(strings.TrimSpace(packagePath))
	if err != nil {
		return nil, fmt.Errorf("invalid Splunkbase package path %q: %w", packagePath, err)
	}
	if !isTrustedSplunkbaseURL(packageURL) {
		return nil, fmt.Errorf("splunkbase package path must resolve to an HTTPS splunkbase.splunk.com URL")
	}
	return packageURL, nil
}

func isTrustedSplunkbaseURL(packageURL *url.URL) bool {
	if packageURL == nil || packageURL.Scheme != "https" {
		return false
	}
	hostname := strings.ToLower(packageURL.Hostname())
	return hostname == "splunkbase.splunk.com" || strings.HasSuffix(hostname, ".splunkbase.splunk.com")
}

// splunkbaseResponseFilename prefers Content-Disposition and otherwise derives a
// safe archive name from the final package URL.
func splunkbaseResponseFilename(resp *http.Response, packageURL *url.URL) string {
	if disposition := resp.Header.Get("Content-Disposition"); disposition != "" {
		if _, params, err := mime.ParseMediaType(disposition); err == nil && params["filename"] != "" {
			return path.Base(params["filename"])
		}
	}
	name := path.Base(packageURL.Path)
	if name == "." || name == "/" || name == "download" {
		return "splunkbase-app.tgz"
	}
	return name
}

// splunkbaseRetryAfter parses the standard Retry-After seconds value, then the
// legacy Splunkbase response text, and finally falls back to a fixed delay.
func splunkbaseRetryAfter(retryAfterHeader string, responseBody []byte) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfterHeader)); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if matches := splunkbaseThrottlePattern.FindStringSubmatch(string(responseBody)); len(matches) == 2 {
		if seconds, err := strconv.Atoi(matches[1]); err == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
	}
	return splunkbaseRetryDefault
}
