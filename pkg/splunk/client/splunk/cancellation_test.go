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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	splunk "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
)

type cancellationHTTPFunc func(*http.Request) (*http.Response, error)

func (f cancellationHTTPFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

type observedBody struct {
	io.Reader
	closed bool
	reads  int
}

func (b *observedBody) Read(p []byte) (int, error) { b.reads++; return b.Reader.Read(p) }
func (b *observedBody) Close() error               { b.closed = true; return nil }

type partialFailure struct {
	data string
	err  error
}

func (b *partialFailure) Read(p []byte) (int, error) {
	n := copy(p, b.data)
	b.data = b.data[n:]
	if b.data == "" {
		return n, b.err
	}
	return n, nil
}

func TestDoResponseBodyContract(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		data    string
		readErr error
		nilObj  bool
		wantErr bool
	}{
		{name: "decoded", status: 200, data: `{"ok":true}`},
		{name: "header acknowledgement", status: 200, readErr: errors.New("must not read"), nilObj: true},
		{name: "complete HTTP error", status: 503, data: "response-body-secret", wantErr: true},
		{name: "empty", status: 200, wantErr: true},
		{name: "malformed", status: 200, data: `{`, wantErr: true},
		{name: "valid prefix canceled", status: 200, data: `{"ok":true}`, readErr: context.Canceled, wantErr: true},
		{name: "empty deadline", status: 200, readErr: context.DeadlineExceeded, wantErr: true},
		{name: "HTTP error interrupted", status: 503, data: "response-body-secret", readErr: io.ErrUnexpectedEOF, wantErr: true},
		{name: "sensitive read failure", status: 200, data: `{"ok":true}`, readErr: errors.New("response-body-secret"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &observedBody{Reader: &partialFailure{data: tc.data, err: tc.readErr}}
			if tc.readErr == nil {
				body.Reader = strings.NewReader(tc.data)
			}
			c := splunk.NewSplunkClient("https://localhost:8089", "admin", "password")
			c.Client = cancellationHTTPFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Body: body}, nil
			})
			req, _ := http.NewRequest("GET", c.ManagementURI+"/test", nil)
			obj := map[string]bool{}
			var target interface{} = &obj
			if tc.nilObj {
				target = nil
			}
			err := c.Do(req, []int{200}, target)
			if (err != nil) != tc.wantErr {
				t.Errorf("error=%v; wantErr=%v", err, tc.wantErr)
			}
			if tc.readErr != nil && !tc.nilObj && !errors.Is(err, tc.readErr) {
				t.Errorf("error=%v; want cause %v", err, tc.readErr)
			}
			if tc.readErr != nil && !tc.nilObj && len(obj) != 0 {
				t.Errorf("decoded interrupted response: %v", obj)
			}
			if !body.closed {
				t.Error("response body not closed")
			}
			if tc.nilObj && body.reads != 0 {
				t.Errorf("header acknowledgement read body %d times", body.reads)
			}
			if tc.name == "complete HTTP error" {
				if err == nil || !strings.Contains(err.Error(), "response code=503") || splunk.ManagementErrorReason(err) != "HTTP 503" {
					t.Errorf("error=%v; want bounded HTTP 503 classification", err)
				}
			}
			if strings.Contains(fmt.Sprint(err), "response-body-secret") {
				t.Errorf("included sensitive response detail in error: %v", err)
			}
		})
	}
}

func TestDecommissionDoesNotAcceptInterruptedErrorBody(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprint(interrupted), func(t *testing.T) {
			body := &observedBody{Reader: strings.NewReader("decommission already requested")}
			if interrupted {
				body.Reader = &partialFailure{data: "decommission already requested", err: io.ErrUnexpectedEOF}
			}
			c := splunk.NewSplunkClient("https://localhost:8089", "admin", "")
			c.Client = cancellationHTTPFunc(func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 503, Body: body}, nil })
			err := c.DecommissionIndexerClusterPeer(false)
			if interrupted && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("interrupted body accepted: %v", err)
			}
			if !interrupted && err != nil {
				t.Errorf("complete legacy response rejected: %v", err)
			}
			if !body.closed {
				t.Error("body not closed")
			}
		})
	}
}

func TestRemoveSearchHeadClusterMemberRequiresCompleteErrorBody(t *testing.T) {
	const response = `{"messages":[{"text":"This node is not part of any cluster configuration; response-body-secret"}]}`
	for _, tc := range []struct {
		name    string
		readErr error
	}{
		{name: "complete idempotent response"},
		{name: "truncated response", readErr: fmt.Errorf("response-body-secret: %w", io.ErrUnexpectedEOF)},
		{name: "expired response", readErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &observedBody{Reader: strings.NewReader(response)}
			if tc.readErr != nil {
				body.Reader = &partialFailure{data: response, err: tc.readErr}
			}
			c := splunk.NewSplunkClient("https://localhost:8089", "admin", "")
			c.Client = cancellationHTTPFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: body}, nil
			})
			err := c.RemoveSearchHeadClusterMemberWithContext(context.Background())
			if tc.readErr == nil && err != nil {
				t.Errorf("complete idempotent response rejected: %v", err)
			}
			if tc.readErr != nil && !errors.Is(err, tc.readErr) {
				t.Errorf("error=%v; want read failure %v", err, tc.readErr)
			}
			if strings.Contains(fmt.Sprint(err), "response-body-secret") {
				t.Errorf("included sensitive response detail in error: %v", err)
			}
			if !body.closed {
				t.Error("response body not closed")
			}
		})
	}
}

func TestMembershipContextContract(t *testing.T) {
	for _, captain := range []bool{false, true} {
		t.Run(fmt.Sprint(captain), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			done := make(chan error, 1)
			c := splunk.NewSplunkClient("https://localhost:8089", "admin", "password")
			c.Client = cancellationHTTPFunc(func(r *http.Request) (*http.Response, error) {
				path := "/services/shcluster/member/info"
				if captain {
					path = "/services/shcluster/captain/info"
				}
				user, pass, ok := r.BasicAuth()
				if !ok || user != "admin" || pass != "password" || r.URL.Path != path || r.URL.RawQuery != "count=0&output_mode=json" {
					t.Errorf("request contract changed: %v", r)
				}
				close(started)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(time.Second):
					return nil, errors.New("request did not inherit cancellation")
				}
			})
			go func() {
				if captain {
					_, err := c.GetSearchHeadCaptainInfoWithContext(ctx)
					done <- err
				} else {
					_, err := c.GetSearchHeadClusterMemberInfoWithContext(ctx)
					done <- err
				}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("request did not start")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("error=%v; want canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("request did not stop")
			}
		})
	}
}

// receivedBody signals after bytes have passed through the real HTTP response body.
type receivedBody struct {
	io.ReadCloser
	received chan<- struct{}
}

func (b *receivedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		select {
		case b.received <- struct{}{}:
		default:
		}
	}
	return n, err
}

func TestMembershipAndRemovalBodyCancellation(t *testing.T) {
	for _, endpoint := range []string{"member", "captain", "remove"} {
		t.Run(endpoint, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			serverCanceled := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := "/services/shcluster/" + endpoint + "/info"
				body := `{"entry":[{"content":{"label":"captain","status":"Up"}}]}`
				if endpoint == "remove" {
					path = "/services/shcluster/member/consensus/default/remove_server"
					body = `{"messages":[{"text":"This node is not part of any cluster configuration"}]}`
				}
				if r.URL.Path != path {
					http.NotFound(w, r)
					return
				}
				if endpoint == "remove" {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				// Leave the chunked response open after a valid JSON value, so
				// io.ReadAll must wait for completion rather than accept its prefix.
				_, _ = io.WriteString(w, body)
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					close(serverCanceled)
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			received := make(chan struct{}, 1)
			httpClient := server.Client()
			c := splunk.NewSplunkClient(server.URL, "admin", "")
			// Keep the actual HTTP client and response; observe the first body
			// bytes so cancellation cannot pass solely before response headers.
			c.Client = cancellationHTTPFunc(func(r *http.Request) (*http.Response, error) {
				response, err := httpClient.Do(r)
				if err == nil {
					response.Body = &receivedBody{ReadCloser: response.Body, received: received}
				}
				return response, err
			})
			type result struct {
				hasInfo bool
				err     error
			}
			done := make(chan result, 1)
			go func() {
				if endpoint == "captain" {
					info, err := c.GetSearchHeadCaptainInfoWithContext(ctx)
					done <- result{hasInfo: info != nil, err: err}
				} else if endpoint == "member" {
					info, err := c.GetSearchHeadClusterMemberInfoWithContext(ctx)
					done <- result{hasInfo: info != nil, err: err}
				} else {
					done <- result{err: c.RemoveSearchHeadClusterMemberWithContext(ctx)}
				}
			}()
			select {
			case <-received:
			case result := <-done:
				t.Fatalf("request completed before cancellation: %+v", result)
			case <-time.After(5 * time.Second):
				t.Fatal("response body was not read")
			}
			cancel()
			select {
			case result := <-done:
				if result.hasInfo || !errors.Is(result.err, context.Canceled) {
					t.Errorf("canceled response: %+v", result)
				}
			case <-time.After(5 * time.Second):
				t.Error("body read did not stop")
			}
			select {
			case <-serverCanceled:
			case <-time.After(5 * time.Second):
				t.Error("server did not observe request cancellation")
			}
		})
	}
}

func TestLegacyMembershipRequestContract(t *testing.T) {
	c := splunk.NewSplunkClient("https://localhost:8089", "admin", "password")
	c.Client = cancellationHTTPFunc(func(r *http.Request) (*http.Response, error) {
		if r.Context().Err() != nil {
			t.Errorf("legacy context=%v", r.Context().Err())
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"entry":[{"content":{"label":"legacy","status":"Up"}}]}`))}, nil
	})
	member, err := c.GetSearchHeadClusterMemberInfo()
	if err != nil || member == nil || member.Status != "Up" {
		t.Errorf("legacy member=%+v error=%v", member, err)
	}
	captain, err := c.GetSearchHeadCaptainInfo()
	if err != nil || captain == nil || captain.Label != "legacy" {
		t.Errorf("legacy captain=%+v error=%v", captain, err)
	}
}
