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

package majorupgradeadapter

import (
	"context"
	"errors"
	"fmt"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// observeSourcePublisher uses CNPG's current and target primary and the
// corresponding PostgreSQL instance report. A promotion can update these
// fields in separate writes. Wait for a consistent observation before
// treating the original publisher as lost or continuing to use it.
func observeSourcePublisher(source *cnpgv1.Cluster) (platformv1alpha1.BlueGreenPublisherStatus, error) {
	status := source.Status
	report, found := status.InstancesReportedState[cnpgv1.PodName(status.CurrentPrimary)]
	if status.CurrentPrimary == "" || status.CurrentPrimary != status.TargetPrimary ||
		status.TimelineID <= 0 || !found || !report.IsPrimary || report.TimeLineID != status.TimelineID {
		return platformv1alpha1.BlueGreenPublisherStatus{}, mvutypes.ErrSourcePublisherPending
	}
	for pod, other := range status.InstancesReportedState {
		if other.IsPrimary && string(pod) != status.CurrentPrimary {
			return platformv1alpha1.BlueGreenPublisherStatus{}, mvutypes.ErrSourcePublisherPending
		}
	}
	return platformv1alpha1.BlueGreenPublisherStatus{Primary: status.CurrentPrimary, Timeline: status.TimelineID}, nil
}

// SourcePublisherObservationChanged identifies status updates relevant to
// publisher checks, without watching unrelated CNPG instance report fields.
func SourcePublisherObservationChanged(previous, current *cnpgv1.Cluster) bool {
	oldPublisher, oldErr := observeSourcePublisher(previous)
	newPublisher, newErr := observeSourcePublisher(current)
	return oldPublisher != newPublisher || (oldErr == nil) != (newErr == nil)
}

func verifySourcePublisher(source *cnpgv1.Cluster, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	bound := status.SubscriptionPublisher
	if status.SubscriptionCreationAuthorized == nil || !*status.SubscriptionCreationAuthorized ||
		bound == nil || bound.Primary == "" || bound.Timeline <= 0 {
		return fmt.Errorf("%w: the attempt is missing an authorized blue publisher binding", mvutypes.ErrCandidateInvalid)
	}
	publisher, err := observeSourcePublisher(source)
	if err != nil {
		return err
	}
	if publisher != *bound {
		return fmt.Errorf("%w: blue publisher changed from %s (timeline %d) to %s (timeline %d)",
			mvutypes.ErrCandidateInvalid, bound.Primary, bound.Timeline, publisher.Primary, publisher.Timeline)
	}
	return nil
}

// verifyBoundPublisher is used at the canonical write boundary and after
// source restoration. Both environments are resolved by attempt-owned UID.
func verifyBoundPublisher(ctx context.Context, reader client.Reader, parent *platformv1alpha1.PostgresCluster, bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if _, err := readCutoverCandidate(ctx, reader, parent, bg.Green, bg.AttemptID); err != nil {
		return err
	}
	source, err := readCutoverEnvironment(ctx, reader, parent, bg.Blue)
	if err != nil {
		return classifyReplacedEnvironment(err)
	}
	return verifySourcePublisher(source, bg)
}

// classifyReplicationIntegrityFailure gives a confirmed publisher change
// precedence over an apply error or slot invalidation. The verifier records
// the failure before this check so an unsettled publisher cannot erase it.
func classifyReplicationIntegrityFailure(ctx context.Context, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, cause error, readSource func(context.Context) (*cnpgv1.Cluster, error)) error {
	failure, ok := errors.AsType[*replicationIntegrityFailure](cause)
	if !ok {
		return cause
	}
	if err := refreshSourcePublisher(ctx, status, readSource); err != nil {
		return err
	}
	return fmt.Errorf("%w: %v", mvutypes.ErrCandidateInvalid, failure)
}

func refreshSourcePublisher(ctx context.Context, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, readSource func(context.Context) (*cnpgv1.Cluster, error)) error {
	source, err := readSource(ctx)
	if err != nil {
		if errors.Is(err, mvutypes.ErrCandidateInvalid) {
			return err
		}
		return fmt.Errorf("%w: %w", mvutypes.ErrSourcePublisherPending, err)
	}
	return verifySourcePublisher(source, status)
}
