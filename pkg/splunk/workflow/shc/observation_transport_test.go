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

package shc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	splclient "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type observationHTTPClientFunc func(*http.Request) (*http.Response, error)

func (f observationHTTPClientFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

// Keep the real per-member authority and TLS behavior while routing exclusively
// to a loopback listener. Each test owns its client.
func loopbackObservationClient(t *testing.T, address string) *http.Client {
	t.Helper()
	httpClient := splclient.NewSearchHeadObservationHTTPClient()
	transport := httpClient.Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
	t.Cleanup(transport.CloseIdleConnections)
	return httpClient
}

func managerWithObservationClient(t *testing.T, httpClient *http.Client) *PodManager {
	t.Helper()
	cr := newTestSHCCR("Up", 0, 0)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: cr.Status.Members[0].Name, Namespace: cr.Namespace},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: "mnt-splunk-secrets",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: "observation-password",
			}},
		}}},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "observation-password", Namespace: cr.Namespace},
		Data:       map[string][]byte{"password": []byte("before-rotation")},
	}
	k8sClient := newFakeClientBuilder(scheme).WithObjects(pod, secret).Build()
	factory := splclient.NewSearchHeadObservationClientFactory(httpClient)
	mgr := NewPodManager(k8sClient, cr, nil, splclient.NewSplunkClient, factory, Operations{})
	return &mgr
}

func TestObservationTransportReusesAcrossManagersWithFreshCredentials(t *testing.T) {
	var accepted atomic.Int64
	type seenRequest struct{ path, username, password, host string }
	seen := make(chan seenRequest, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Proto != "HTTP/1.1" || r.URL.RawQuery != "count=0&output_mode=json" {
			t.Errorf("observation request = %s %s, query %q, want GET HTTP/1.1 with count=0&output_mode=json", r.Method, r.Proto, r.URL.RawQuery)
		}
		username, password, ok := r.BasicAuth()
		if !ok {
			t.Error("observation request must use basic auth")
		}
		select {
		case seen <- seenRequest{r.URL.Path, username, password, r.Host}:
		default:
			t.Error("unexpected additional request on the observation transport")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"entry":[{"content":{"label":"captain","status":"Up"}}]}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	httpClient := loopbackObservationClient(t, server.Listener.Addr().String())
	mgr := managerWithObservationClient(t, httpClient)
	var mutationFactories atomic.Int64
	var mutationRequests atomic.Int64
	mutationFactory := func(uri, username, password string) *splclient.SplunkClient {
		mutationFactories.Add(1)
		c := splclient.NewSplunkClient(uri, username, password)
		c.Client = observationHTTPClientFunc(func(r *http.Request) (*http.Response, error) {
			mutationRequests.Add(1)
			const detentionPath = "/services/shcluster/member/control/control/set_manual_detention"
			detention := r.URL.Query().Get("manual_detention")
			if r.Method != http.MethodPost || r.URL.Path != detentionPath || detention != "off" {
				t.Errorf("mutation request = %s %s with manual_detention=%q, want POST %s with manual_detention=off", r.Method, r.URL.Path, detention, detentionPath)
			}
			_, gotPassword, ok := r.BasicAuth()
			if !ok || gotPassword != "after-rotation" {
				t.Error("mutation request must use the rotated basic auth password")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		return c
	}
	mgr.NewSplunkClient = mutationFactory
	observe := func(mgr *PodManager, password string) {
		t.Helper()
		member, err := GetSearchHeadClusterMemberInfo(t.Context(), mgr, 0)
		if err != nil || member == nil || member.Status != "Up" {
			t.Errorf("member observation: info=%+v err=%v, want status Up", member, err)
		}

		captain, err := GetSearchHeadCaptainInfo(t.Context(), mgr, 0)
		if err != nil || captain == nil || captain.Label != "captain" {
			t.Errorf("captain observation: info=%+v err=%v, want captain label", captain, err)
		}

		paths := []string{"/services/shcluster/member/info", "/services/shcluster/captain/info"}
		if got := len(seen); got != len(paths) {
			t.Fatalf("observed %d requests, want %d", got, len(paths))
		}
		for _, path := range paths {
			request := <-seen
			if request.path != path {
				t.Errorf("observation path = %q, want %q", request.path, path)
			}
			if request.username != "admin" || request.password != password {
				t.Errorf("observation %s did not use the expected credentials", path)
			}
			if got, want := "https://"+request.host, mgr.managementURI(0); got != want {
				t.Errorf("observation %s URI = %q, want %q", path, got, want)
			}
		}
	}
	observe(mgr, "before-rotation")
	secret := &corev1.Secret{}
	if err := mgr.Client.Get(t.Context(), client.ObjectKey{Namespace: mgr.CR.Namespace, Name: "observation-password"}, secret); err != nil {
		t.Fatalf("get observation secret: %v", err)
	}
	secret.Data["password"] = []byte("after-rotation")
	if err := mgr.Client.Update(t.Context(), secret); err != nil {
		t.Fatalf("rotate observation password: %v", err)
	}
	observe(mgr, "after-rotation")
	fresh := NewPodManager(mgr.Client, mgr.CR.DeepCopy(), nil, mutationFactory, mgr.NewObservationClient, Operations{})
	observe(&fresh, "after-rotation")
	if got := mutationFactories.Load(); got != 0 {
		t.Errorf("mutation factory calls after observations = %d, want 0", got)
	}
	if got := accepted.Load(); got != 1 {
		t.Errorf("connections across managers and credential rotation = %d, want 1", got)
	}
	fresh.CR.Status.Members[0].Status = "ManualDetention"
	if _, err := fresh.FinishRecycle(t.Context(), 0); err != nil {
		t.Errorf("finish recycle: %v", err)
	}
	if got := mutationFactories.Load(); got != 1 {
		t.Errorf("mutation factory calls after recycle = %d, want 1", got)
	}
	if got := mutationRequests.Load(); got != 1 {
		t.Errorf("mutation requests after recycle = %d, want 1", got)
	}
	if got := accepted.Load(); got != 1 {
		t.Errorf("observation pool connections after mutation = %d, want 1", got)
	}
}

func TestObservationTransportExpiresIdleConnection(t *testing.T) {
	var accepted atomic.Int64
	closed := make(chan struct{}, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"entry":[{"content":{"status":"Up"}}]}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			accepted.Add(1)
		case http.StateClosed:
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	httpClient := loopbackObservationClient(t, server.Listener.Addr().String())
	httpClient.Transport.(*http.Transport).IdleConnTimeout = 25 * time.Millisecond
	mgr := managerWithObservationClient(t, httpClient)
	if _, err := GetSearchHeadClusterMemberInfo(t.Context(), mgr, 0); err != nil {
		t.Fatal(err)
	}
	// Observe actual peer closure before making the next request, rather than
	// relying on an exact timer duration or a retry hiding an expired socket.
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("idle connection was not closed")
	}
	if _, err := GetSearchHeadClusterMemberInfo(t.Context(), mgr, 0); err != nil {
		t.Errorf("member observation after idle expiry: %v", err)
	}
	if got := accepted.Load(); got != 2 {
		t.Errorf("connections after idle expiry = %d, want 2", got)
	}
}

func TestObservationTransportReleasesSlotsAfterStalledTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"entry":[{"content":{"status":"Up"}}]}`)
	}))
	t.Cleanup(server.Close)
	httpClient := loopbackObservationClient(t, server.Listener.Addr().String())
	transport := httpClient.Transport.(*http.Transport)
	dialHealthy := transport.DialContext

	// The first two dials connect to peers that read but never answer TLS.
	stalledDials := make(chan net.Conn, 2)
	var stalledPeers [2]net.Conn
	deadline := time.Now().Add(10 * time.Second)
	for i := range stalledPeers {
		conn, peer := net.Pipe()
		t.Cleanup(func() {
			conn.Close()
			peer.Close()
		})
		if err := peer.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		stalledDials <- conn
		stalledPeers[i] = peer
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		select {
		case conn := <-stalledDials:
			return conn, nil
		default:
			return dialHealthy(ctx, network, address)
		}
	}

	mgr := managerWithObservationClient(t, httpClient)
	for i := range stalledPeers {
		ctx, cancel := context.WithCancel(t.Context())
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{TLSHandshakeStart: cancel})
		_, err := GetSearchHeadClusterMemberInfo(ctx, mgr, 0)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("observation %d after TLS starts: err=%v; want context canceled", i+1, err)
		}
	}
	for i, peer := range stalledPeers {
		if _, err := io.Copy(io.Discard, peer); err != nil {
			t.Errorf("stalled TLS peer %d did not observe connection close: %v", i+1, err)
		}
	}
	info, err := GetSearchHeadClusterMemberInfo(t.Context(), mgr, 0)
	if err != nil || info == nil || info.Status != "Up" {
		t.Errorf("observation after stalled TLS: info=%+v err=%v", info, err)
	}
}

// Exercise the constructor's actual cap rather than reducing it for the test.
// Two server-confirmed in-flight reads occupy both slots before the captain read.
func TestObservationTransportCapsConcurrentRequestsAndRecovers(t *testing.T) {
	memberStarted := make(chan struct{}, 2)
	holdMembers := make(chan struct{})
	releaseMembers := func() {
		select {
		case <-holdMembers:
		default:
			close(holdMembers)
		}
	}
	var captainRequests atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/services/shcluster/captain/info" {
			captainRequests.Add(1)
		} else {
			select {
			case memberStarted <- struct{}{}:
			default:
				t.Error("unexpected additional member request")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			select {
			case <-holdMembers:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, `{"entry":[{"content":{"label":"captain","status":"Up"}}]}`)
	}))
	server.StartTLS()
	t.Cleanup(server.Close)
	httpClient := loopbackObservationClient(t, server.Listener.Addr().String())
	mgr := managerWithObservationClient(t, httpClient)
	t.Cleanup(releaseMembers)
	membersDone := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := GetSearchHeadClusterMemberInfo(t.Context(), mgr, 0)
			membersDone <- err
		}()
	}
	for range 2 {
		select {
		case <-memberStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("both member requests did not reach their handlers")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	captain, err := GetSearchHeadCaptainInfo(ctx, mgr, 0)
	if captain != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("queued captain observation: info=%+v err=%v; want deadline exceeded", captain, err)
	}
	if got := captainRequests.Load(); got != 0 {
		t.Errorf("captain requests reaching server=%d; want zero while both connection slots are occupied", got)
	}
	releaseMembers()
	for range 2 {
		select {
		case err := <-membersDone:
			if err != nil {
				t.Errorf("held member request after release: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("held member request did not complete after release")
		}
	}
	captain, err = GetSearchHeadCaptainInfo(t.Context(), mgr, 0)
	if err != nil || captain == nil || captain.Label != "captain" {
		t.Errorf("captain observation after queued cancellation: info=%+v err=%v", captain, err)
	}
	if got := captainRequests.Load(); got != 1 {
		t.Errorf("captain requests reaching server=%d; want only the successful follow-up", got)
	}
}
