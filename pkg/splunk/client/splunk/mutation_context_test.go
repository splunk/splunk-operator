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

package splunk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	splunk "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
)

func TestMutationContextAndLegacyRequestContracts(t *testing.T) {
	for _, tc := range []struct {
		name, path, query, form string
		contextual              func(*splunk.SplunkClient, context.Context) error
		legacy                  func(*splunk.SplunkClient) error
	}{
		{"detention", "/services/shcluster/member/control/control/set_manual_detention", "manual_detention=on", "", func(c *splunk.SplunkClient, ctx context.Context) error {
			return c.SetSearchHeadDetentionWithContext(ctx, true)
		}, func(c *splunk.SplunkClient) error { return c.SetSearchHeadDetention(true) }},
		{"initiate", "/services/shcluster/captain/control/control/upgrade-init", "", "", (*splunk.SplunkClient).InitiateUpgradeWithContext, (*splunk.SplunkClient).InitiateUpgrade},
		{"finalize", "/services/shcluster/captain/control/control/upgrade-finalize", "", "", (*splunk.SplunkClient).FinalizeUpgradeWithContext, (*splunk.SplunkClient).FinalizeUpgrade},
		{"remove", "/services/shcluster/member/consensus/default/remove_server", "output_mode=json", "", (*splunk.SplunkClient).RemoveSearchHeadClusterMemberWithContext, (*splunk.SplunkClient).RemoveSearchHeadClusterMember},
		{"transfer", "/services/shcluster/member/consensus/default/transfer_captaincy", "", url.Values{"mgmt_uri": {"https://target:8089/path?a=b&c=d"}}.Encode(), func(c *splunk.SplunkClient, ctx context.Context) error {
			return c.TransferSearchHeadCaptainWithContext(ctx, "https://target:8089/path?a=b&c=d")
		}, func(c *splunk.SplunkClient) error {
			return c.TransferSearchHeadCaptain("https://target:8089/path?a=b&c=d")
		}},
		{"preference", "/services/configs/conf-server/shclustering", "", "preferred_captain=false", func(c *splunk.SplunkClient, ctx context.Context) error {
			return c.SetPreferredCaptainWithContext(ctx, false)
		}, func(c *splunk.SplunkClient) error { return c.SetPreferredCaptain(false) }},
		{"restart", "/services/server/control/restart", "", "", (*splunk.SplunkClient).RestartSplunkWithContext, (*splunk.SplunkClient).RestartSplunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, legacy := range []bool{false, true} {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Minute))
				c := splunk.NewSplunkClient("https://localhost:8089", "admin", "private-password")
				calls := 0
				c.Client = cancellationHTTPFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					user, password, ok := r.BasicAuth()
					body := ""
					if r.Body != nil {
						data, _ := io.ReadAll(r.Body)
						body = string(data)
					}
					if r.Method != http.MethodPost || r.URL.Path != tc.path || r.URL.RawQuery != tc.query || body != tc.form || !ok || user != "admin" || password != "private-password" {
						t.Errorf("mutation request contract changed: method=%s path=%s query=%s body=%q auth=%t", r.Method, r.URL.Path, r.URL.RawQuery, body, ok)
					}
					if tc.form != "" && r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
						t.Error("missing form content type")
					}
					if legacy {
						if _, ok := r.Context().Deadline(); ok {
							t.Error("legacy request acquired a context deadline")
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
					}
					if got, ok := r.Context().Deadline(); !ok {
						t.Error("request lost deadline")
					} else if want, _ := ctx.Deadline(); !got.Equal(want) {
						t.Error("request changed deadline")
					}
					cancel()
					if !errors.Is(r.Context().Err(), context.Canceled) {
						t.Error("request lost cancellation")
					}
					return nil, r.Context().Err()
				})
				var err error
				if legacy {
					err = tc.legacy(c)
				} else {
					err = tc.contextual(c, ctx)
				}
				cancel()
				if calls != 1 || (legacy && err != nil) || (!legacy && !errors.Is(err, context.Canceled)) {
					t.Errorf("legacy=%t calls=%d error=%v", legacy, calls, err)
				}
				if err != nil && strings.Contains(err.Error(), "private-password") {
					t.Error("mutation leaked credentials")
				}
			}
		})
	}
}

func TestMutationCancellationReachesHTTPServer(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	c := splunk.NewSplunkClient(server.URL, "admin", "")
	c.Client = server.Client()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.InitiateUpgradeWithContext(ctx) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("mutation did not reach server")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("mutation did not stop")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("server did not observe cancellation")
	}
}
