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

package splunk

import (
	"net"
	"net/http"
	"time"
)

const observationTimeout = 5 * time.Second

// NewSearchHeadObservationHTTPClient creates the HTTP client for bounded search
// head member and captain polling. The caller owns its lifetime.
func NewSearchHeadObservationHTTPClient() *http.Client {
	transport := newManagementHTTPTransport()
	// Connection setup can outlive the request that started it.
	transport.DialContext = (&net.Dialer{Timeout: observationTimeout}).DialContext
	transport.TLSHandshakeTimeout = observationTimeout
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 2
	transport.MaxConnsPerHost = 2
	transport.IdleConnTimeout = 30 * time.Second

	return &http.Client{Timeout: observationTimeout, Transport: transport}
}

// NewSearchHeadObservationClientFactory wraps a shared HTTP client with the
// target and credentials supplied for one search head observation.
func NewSearchHeadObservationClientFactory(httpClient SplunkHTTPClient) func(managementURI, username, password string) *SplunkClient {
	return func(managementURI, username, password string) *SplunkClient {
		return &SplunkClient{
			ManagementURI: managementURI,
			Username:      username,
			Password:      password,
			Client:        httpClient,
		}
	}
}
