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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	splunk "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
)

func TestSearchHeadObservationClientsReuseConnectionWithIndependentCredentials(t *testing.T) {
	type observedRequest struct {
		Method   string
		Path     string
		Username string
		Password string
	}
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, _ := r.BasicAuth()
		response := observedRequest{Method: r.Method, Path: r.URL.Path, Username: username, Password: password}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("write observation response: %v", err)
		}
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	httpClient := splunk.NewSearchHeadObservationHTTPClient()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	httpClient.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	t.Cleanup(httpClient.CloseIdleConnections)
	factory := splunk.NewSearchHeadObservationClientFactory(httpClient)
	member := factory(server.URL, "member-user", "member-password")
	captain := factory(server.URL, "captain-user", "captain-password")

	for _, read := range []struct {
		client *splunk.SplunkClient
		want   observedRequest
	}{
		{member, observedRequest{Method: http.MethodGet, Path: "/services/shcluster/member/info", Username: "member-user", Password: "member-password"}},
		{captain, observedRequest{Method: http.MethodGet, Path: "/services/shcluster/captain/info", Username: "captain-user", Password: "captain-password"}},
		{member, observedRequest{Method: http.MethodGet, Path: "/services/shcluster/member/info", Username: "member-user", Password: "member-password"}},
	} {
		var got observedRequest
		if err := read.client.GetWithContext(t.Context(), read.want.Path, &got); err != nil {
			t.Errorf("read %s: %v", read.want.Path, err)
			continue
		}
		if got != read.want {
			t.Errorf("observed request = %+v, want %+v", got, read.want)
		}
	}

	if got := connections.Load(); got != 1 {
		t.Errorf("connections = %d, want 1 for observations on the same authority", got)
	}
}
