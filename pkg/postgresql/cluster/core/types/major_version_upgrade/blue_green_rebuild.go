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

package majorversionupgradetypes

import (
	"errors"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/reconciliation"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// maxRebuildReasonLength matches the API's MaxLength for rebuildRequired.
const maxRebuildReasonLength = 1024

// BlueGreenRebuildRequired reports whether the attempt can no longer be
// reused by a retry.
func BlueGreenRebuildRequired(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
	return status != nil && status.RebuildRequired != nil
}

// MarkBlueGreenRebuildRequired durably classifies a pre-commit attempt as
// unusable when cause is ErrCandidateInvalid. It never classifies a committed
// attempt, which can only fail forward, and never rewrites an earlier reason.
// It reports whether status changed.
func MarkBlueGreenRebuildRequired(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, cause error) bool {
	if status == nil || !errors.Is(cause, ErrCandidateInvalid) || CutoverStageOfStatus(status).Committed() || BlueGreenRebuildRequired(status) {
		return false
	}
	reason := cause.Error()
	if detail, ok := errors.AsType[*ActionableFailure](cause); ok && detail.Reason == ReasonSourcePrerequisiteFailed {
		reason = detail.Message
	}
	if len(reason) > maxRebuildReasonLength {
		reason = reason[:maxRebuildReasonLength-len("…")] + "…"
	}
	status.RebuildRequired = &reason
	meta.RemoveStatusCondition(&status.Conditions, ConditionRestoredPublisherVerified)
	return true
}

// ConditionRestoredPublisherVerified records the read-only publisher check
// for the most recently restored interruption window.
const ConditionRestoredPublisherVerified = "RestoredPublisherVerified"

// ConditionRestoredWritePoolerReady reports readiness of the separately
// published read-write Pooler after direct blue access has been restored.
const ConditionRestoredWritePoolerReady = "RestoredWritePoolerReady"

// MarkRestoredPublisherPending revokes the verification before a restored
// attempt can accept another interruption request.
func MarkRestoredPublisherPending(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, observedAt metav1.Time) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: ConditionRestoredPublisherVerified, Status: metav1.ConditionUnknown,
		Reason: ReasonSourcePublisherPending, Message: MessageSourcePublisherPending,
		LastTransitionTime: observedAt,
	})
}

// RestoredPublisherPendingReport keeps the restored attempt eligible for its
// read-only publisher monitor without entering another interruption window.
func RestoredPublisherPendingReport() reconciliationtypes.Report {
	return reconciliationtypes.Report{
		Name: UseCaseName, Phase: string(Failed), Reason: ReasonSourcePublisherPending, Retry: true, Sleep: new(1),
		Message: "Direct blue write access is restored. The operator is checking the source publisher before another retry can be requested.",
	}
}

// RetryRequestChangedReport ends catch-up without starting another interruption.
func RetryRequestChangedReport() reconciliationtypes.Report {
	return reconciliationtypes.Report{
		Name: UseCaseName, Phase: string(Failed), Reason: "RetryRequestChanged", Retry: true, Sleep: new(1),
		Message: "The retry request changed during catch-up. Direct blue write access is restored. Submit a newer retry timestamp to try again.",
	}
}

// RestoredPublisherDiagnosisPending applies only after production has
// returned to blue and only while the candidate could still be reused.
func RestoredPublisherDiagnosisPending(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
	return CutoverStageOfStatus(status) == CutoverRestored &&
		!BlueGreenRebuildRequired(status) &&
		!meta.IsStatusConditionTrue(status.Conditions, ConditionRestoredPublisherVerified)
}

// MonitorRestoredSource applies while a failed attempt has returned authority
// to blue. Publisher continuity and the published write pooler are observed
// independently, even when green can no longer be reused.
func MonitorRestoredSource(entry *platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	return entry != nil && entry.Phase != nil && *entry.Phase == string(Failed) &&
		CutoverStageOf(*entry) == CutoverRestored
}

// BlueGreenRetryAuthorized reports whether retryRequestedAt authorizes one
// retry of a terminal pre-commit failure. A retry reuses the attempt's
// durable artifacts, and each stage proves what it reuses again.
func BlueGreenRetryAuthorized(retryRequestedAt *metav1.Time, entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if entry.Phase == nil || *entry.Phase != string(Failed) ||
		CutoverStageOfStatus(entry.BlueGreen).Committed() || BlueGreenRebuildRequired(entry.BlueGreen) ||
		BlueGreenCancellationRequested(entry.BlueGreen) {
		return false
	}
	if CutoverStageOf(entry) == CutoverRestored {
		return RestoredRetryAuthorized(retryRequestedAt, entry)
	}
	return RetryRequestedAfterTerminalFailure(retryRequestedAt, entry)
}

const ReasonRetryAcceptedForCatchUp = "RetryAcceptedForCatchUp"

// RestoredRetryAuthorized applies the same permission rule when starting
// catch-up and when resuming it. A different annotation requires a new retry.
func RestoredRetryAuthorized(requested *metav1.Time, entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if entry.Phase == nil || BlueGreenCancellationRequested(entry.BlueGreen) ||
		!RestoredPublisherAllowsRetry(entry.BlueGreen, requested) {
		return false
	}
	switch Status(*entry.Phase) {
	case Failed:
		return RetryRequestedAfterTerminalFailure(requested, entry)
	case Upgrading:
		receipt := meta.FindStatusCondition(entry.Conditions, ConditionMajorUpgradeRetryConsumed)
		return receipt != nil && receipt.Reason == ReasonRetryAcceptedForCatchUp &&
			receipt.Message == requested.UTC().Format(time.RFC3339Nano)
	default:
		return false
	}
}

// RestoredPublisherAllowsRetry requires a request issued after the restored
// publisher was verified and after any retry that started the previous window.
func RestoredPublisherAllowsRetry(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, requested *metav1.Time) bool {
	if requested == nil || CutoverStageOfStatus(status) != CutoverRestored || RestoredPublisherDiagnosisPending(status) || BlueGreenRebuildRequired(status) {
		return false
	}
	verified := meta.FindStatusCondition(status.Conditions, ConditionRestoredPublisherVerified)
	window := status.Switchover
	return requested.After(verified.LastTransitionTime.Time) && requested.After(window.SourceFenceRestoredAt.Time) &&
		(window.RetryRequestedAt == nil || requested.After(window.RetryRequestedAt.Time))
}
