// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package common

import (
	"context"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SplunkVersionPolicy evaluates prerequisites for a requested Splunk Enterprise
// image. Implementations may use reader for read-only lookups and must honor
// context cancellation. Return an error when prerequisites cannot be evaluated.
type SplunkVersionPolicy interface {
	CheckPrerequisites(ctx context.Context, reader client.Reader, request VersionPolicyRequest) (VersionPolicyResult, error)
}

// VersionPolicyEvaluationFailedMessage is safe to surface when policy evaluation fails.
const VersionPolicyEvaluationFailedMessage = "Could not evaluate the Splunk version policy. Retry or check the operator logs for details."

// VersionPolicyRequest describes the requested image and the state of the workload.
type VersionPolicyRequest struct {
	CR           MetaObject  // Proposed CR, treated as read-only.
	Current      SplunkImage // Empty when the applied image is unknown.
	Requested    SplunkImage
	FreshInstall bool // The StatefulSet and its Pods and PVCs are absent.
}

// SplunkImage carries an image reference and the release version, when known.
type SplunkImage struct {
	Reference string
	Version   *SplunkVersion // nil means unknown.
}

// SplunkVersion is a normalized numeric release version, for example 10.12.0.
type SplunkVersion string

// VersionPolicyDecision is the outcome of a successfully evaluated check.
type VersionPolicyDecision uint8

const (
	VersionPolicyAllow VersionPolicyDecision = iota + 1
	VersionPolicyBlock
)

// VersionPolicyResult is the policy's decision. A block requires a Kubernetes
// condition reason and an actionable message safe to show to users.
type VersionPolicyResult struct {
	Decision VersionPolicyDecision
	Reason   enterpriseApi.ConditionReason
	Message  string
}
