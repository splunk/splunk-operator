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
	"fmt"
	"math"
	"reflect"
	"slices"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// ValidateBlueGreenProgress defines the domain policy for replacing durable
// attempt state. Attempt identity, consumed gates, snapshots, and completed
// receipts are monotonic; a new interruption window requires source restoration
// and a newer explicit retry. Persistence adapters call this policy before I/O.
// A nil BlueGreen payload is report-only and preserves the current attempt.
func ValidateBlueGreenProgress(intent Intent, progress Progress) error {
	if intent.Strategy != MajorUpgradeFlowBlueGreen {
		return nil
	}
	if intent.AttemptID == "" {
		return fmt.Errorf("blue/green major upgrade progress requires an attempt ID")
	}
	if progress.BlueGreen != nil && progress.BlueGreen.AttemptID != intent.AttemptID {
		return fmt.Errorf("blue/green progress attempt ID %q does not match intent attempt ID %q", progress.BlueGreen.AttemptID, intent.AttemptID)
	}
	if err := validateSourcePreparationReceipt(intent.AttemptID, progress.BlueGreen); err != nil {
		return err
	}
	if err := validateCancellationReceipt(intent.AttemptID, progress.BlueGreen); err != nil {
		return err
	}
	if err := validateCompletionProgress(intent, progress); err != nil {
		return err
	}
	if err := validateCleanupProgress(intent, progress); err != nil {
		return err
	}

	for i := len(intent.State) - 1; i >= 0; i-- {
		current := intent.State[i]
		if !MatchesIntent(current, intent) || current.BlueGreen == nil {
			continue
		}
		if CutoverStageOf(current) == CutoverRestored && progress.BlueGreen != nil && progress.BlueGreen.Switchover != nil &&
			current.BlueGreen.Switchover.Sequence != progress.BlueGreen.Switchover.Sequence {
			if !RestoredRetryAuthorized(intent.RetryRequestedAt, current) || !sameOptionalTime(intent.RetryRequestedAt, progress.BlueGreen.Switchover.RetryRequestedAt) {
				return fmt.Errorf("blue/green progress requires the authorized retry request for another switchover window in attempt %q", intent.AttemptID)
			}
		}
		return validateExistingBlueGreenProgress(intent.AttemptID, current.BlueGreen, progress.BlueGreen)
	}
	return nil
}

func validateSourcePreparationReceipt(attemptID string, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if proposed != nil && proposed.SourcePreparation != nil &&
		(proposed.SourcePreparation.CompletedAt == nil || proposed.SourceConfigurationFingerprint == nil) {
		return fmt.Errorf("blue/green source-preparation receipt requires completion time and configuration baseline for attempt %q", attemptID)
	}
	return nil
}

// validateCancellationReceipt keeps cancellation steps behind their latch and
// on the pre-commit side of the endpoint commit.
func validateCancellationReceipt(attemptID string, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if proposed == nil || proposed.Gates == nil || proposed.Gates.Cancellation == nil {
		return nil
	}
	cancellation := proposed.Gates.Cancellation
	if cancellation.RequestedAt == nil && (cancellation.SourceAccessRestoredAt != nil || cancellation.ReplicationRemovedAt != nil ||
		cancellation.GreenReplicationRemovedAt != nil || cancellation.CredentialsRemovedAt != nil || cancellation.GreenFencedAt != nil || cancellation.CompletedAt != nil) {
		return fmt.Errorf("blue/green cancellation steps require a latched cancellation request for attempt %q", attemptID)
	}
	if cancellation.CompletedAt != nil && CutoverStageOfStatus(proposed).Committed() {
		return fmt.Errorf("blue/green progress cannot complete cancellation after endpoint commit for attempt %q", attemptID)
	}
	return nil
}

// validateCancellationSteps keeps every cancellation step write-once. A new
// request may not first appear after the endpoint commit.
func validateCancellationSteps(attemptID string, current, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	var previous, next *platformv1alpha1.BlueGreenCancellationStatus
	if current.Gates != nil {
		previous = current.Gates.Cancellation
	}
	if proposed.Gates != nil {
		next = proposed.Gates.Cancellation
	}
	if previous == nil || previous.RequestedAt == nil {
		if next != nil && next.RequestedAt != nil && CutoverStageOfStatus(current).Committed() {
			return fmt.Errorf("blue/green progress cannot request cancellation after endpoint commit for attempt %q", attemptID)
		}
		return nil
	}
	if next == nil {
		return fmt.Errorf("blue/green progress cannot remove the cancellation receipt for attempt %q", attemptID)
	}
	if next.GreenReplicationProofVersion < previous.GreenReplicationProofVersion || next.GreenReplicationProofVersion > 1 || next.GreenReplicationProofVersion < 0 {
		return fmt.Errorf("blue/green progress cannot change cancellation SQL proof version for attempt %q", attemptID)
	}
	for _, milestone := range []struct {
		name string
		old  *metav1.Time
		new  *metav1.Time
	}{
		{"request time", previous.RequestedAt, next.RequestedAt},
		{"source access restoration time", previous.SourceAccessRestoredAt, next.SourceAccessRestoredAt},
		{"replication removal time", previous.ReplicationRemovedAt, next.ReplicationRemovedAt},
		{"green SQL removal time", previous.GreenReplicationRemovedAt, next.GreenReplicationRemovedAt},
		{"credential removal time", previous.CredentialsRemovedAt, next.CredentialsRemovedAt},
		{"green fence time", previous.GreenFencedAt, next.GreenFencedAt},
		{"completion time", previous.CompletedAt, next.CompletedAt},
	} {
		if previousTimeSet(milestone.old) && !sameOptionalTime(milestone.old, milestone.new) {
			return fmt.Errorf("blue/green progress cannot change cancellation %s for attempt %q", milestone.name, attemptID)
		}
	}
	return nil
}

// validateRebuildClassification keeps the rebuild classification write-once.
// It may not first appear after the endpoint commit, when only fail-forward
// recovery remains.
func validateRebuildClassification(attemptID string, current, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if current.RebuildRequired != nil {
		if proposed.RebuildRequired == nil || *proposed.RebuildRequired != *current.RebuildRequired {
			return fmt.Errorf("blue/green progress cannot change the rebuild classification for attempt %q", attemptID)
		}
	} else if proposed.RebuildRequired != nil && CutoverStageOfStatus(current).Committed() {
		return fmt.Errorf("blue/green progress cannot classify a committed attempt for rebuild in attempt %q", attemptID)
	}
	return nil
}

func validateExistingBlueGreenProgress(attemptID string, current, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	// An omitted payload is a report-only update, not a replacement of the
	// durable attempt state. Persistence preserves it unchanged.
	if proposed == nil {
		return nil
	}
	if ptr.Deref(current.SubscriptionCreationAuthorized, false) && !ptr.Deref(proposed.SubscriptionCreationAuthorized, false) {
		return fmt.Errorf("blue/green progress cannot revoke subscription creation authorization for attempt %q", attemptID)
	}
	if current.SubscriptionPublisher != nil {
		if proposed.SubscriptionPublisher == nil || *proposed.SubscriptionPublisher != *current.SubscriptionPublisher {
			return fmt.Errorf("blue/green progress cannot change the subscription publisher for attempt %q", attemptID)
		}
	} else if proposed.SubscriptionPublisher != nil || !ptr.Deref(current.SubscriptionCreationAuthorized, false) && ptr.Deref(proposed.SubscriptionCreationAuthorized, false) {
		publisher := proposed.SubscriptionPublisher
		if current.SubscriptionCreationAuthorized == nil || *current.SubscriptionCreationAuthorized ||
			!ptr.Deref(proposed.SubscriptionCreationAuthorized, false) ||
			publisher == nil || publisher.Primary == "" || publisher.Timeline <= 0 {
			return fmt.Errorf("blue/green progress must record subscription authorization together with a valid publisher for attempt %q", attemptID)
		}
	}
	for _, database := range current.DatabaseReplication {
		if database.Failure == nil {
			continue
		}
		if !slices.ContainsFunc(proposed.DatabaseReplication, func(next platformv1alpha1.BlueGreenDatabaseReplicationStatus) bool {
			return database.PostgresDatabaseUID == next.PostgresDatabaseUID && database.DatabaseName == next.DatabaseName &&
				next.Failure != nil && *database.Failure == *next.Failure
		}) {
			return fmt.Errorf("blue/green progress cannot remove recorded replication failure for database %q in attempt %q", database.DatabaseName, attemptID)
		}
	}
	if err := validateRebuildClassification(attemptID, current, proposed); err != nil {
		return err
	}
	if err := validateCancellationSteps(attemptID, current, proposed); err != nil {
		return err
	}
	if err := preserveCompletionReceipts(current, proposed); err != nil {
		return err
	}
	if err := preserveCleanupProgress(current, proposed); err != nil {
		return err
	}
	if previous := current.SourcePreparation; previous != nil && previous.CompletedAt != nil {
		receipt := proposed.SourcePreparation
		if receipt == nil || receipt.CompletedAt == nil || !previous.CompletedAt.Time.Equal(receipt.CompletedAt.Time) {
			return fmt.Errorf("blue/green progress cannot change source-preparation receipt for attempt %q", attemptID)
		}
		if current.SourceConfigurationFingerprint == nil || proposed.SourceConfigurationFingerprint == nil ||
			*current.SourceConfigurationFingerprint != *proposed.SourceConfigurationFingerprint {
			return fmt.Errorf("blue/green progress cannot change source configuration baseline for attempt %q", attemptID)
		}
	}
	if current.CommitReceipt != nil {
		if proposed.CommitReceipt == nil {
			return fmt.Errorf("blue/green progress cannot remove endpoint commit receipt for attempt %q", attemptID)
		}
		if proposed.CommitReceipt.Sequence != current.CommitReceipt.Sequence ||
			!sameObjectReference(current.CommitReceipt.CanonicalConfigMap, proposed.CommitReceipt.CanonicalConfigMap) ||
			!sameObjectReference(current.CommitReceipt.Target, proposed.CommitReceipt.Target) ||
			!sameOptionalTime(current.CommitReceipt.CommittedAt, proposed.CommitReceipt.CommittedAt) {
			return fmt.Errorf("blue/green progress cannot rewrite endpoint commit receipt for attempt %q", attemptID)
		}
	}
	if err := validateCanonicalRecovery(attemptID, current, proposed); err != nil {
		return err
	}
	if current.Gates != nil && current.Gates.Switchover != nil {
		if proposed.Gates == nil || proposed.Gates.Switchover == nil ||
			current.Gates.Switchover.Generation != proposed.Gates.Switchover.Generation ||
			!sameOptionalTime(current.Gates.Switchover.ConsumedAt, proposed.Gates.Switchover.ConsumedAt) {
			return fmt.Errorf("blue/green progress cannot change consumed switchover gate for attempt %q", attemptID)
		}
	}
	if current.Switchover != nil {
		if proposed.Switchover == nil {
			return fmt.Errorf("blue/green progress cannot remove switchover state for attempt %q", attemptID)
		}
		previous, next := current.Switchover, proposed.Switchover
		if err := validateSwitchoverSnapshots(attemptID, previous, next); err != nil {
			return err
		}
		if proposed.CommitReceipt != nil && next.SourceFenceRestoredAt != nil {
			return fmt.Errorf("blue/green progress cannot restore blue after endpoint commit for attempt %q", attemptID)
		}
		if previous.Sequence != next.Sequence {
			if proposed.CommitReceipt != nil {
				return fmt.Errorf("blue/green progress cannot start another interruption window after endpoint commit for attempt %q", attemptID)
			}
			return validateNextSwitchoverWindow(attemptID, current, next)
		}
		if previous.RetryRequestedAt != nil && !sameOptionalTime(previous.RetryRequestedAt, next.RetryRequestedAt) {
			return fmt.Errorf("blue/green progress cannot change consumed retry request for attempt %q", attemptID)
		}
		if previous.LatchedTimeout != nil && (next.LatchedTimeout == nil || previous.LatchedTimeout.Duration != next.LatchedTimeout.Duration) {
			return fmt.Errorf("blue/green progress cannot change the latched switchover timeout for attempt %q", attemptID)
		}
		for _, milestone := range SwitchoverMilestones() {
			oldTime, newTime := milestone.Time(previous), milestone.Time(next)
			if previousTimeSet(oldTime) && !sameOptionalTime(oldTime, newTime) {
				return fmt.Errorf("blue/green progress cannot change switchover %s for attempt %q", milestone.Name, attemptID)
			}
		}

		if previous.EndpointPublicationEventRef != nil && !sameObjectReference(previous.EndpointPublicationEventRef, next.EndpointPublicationEventRef) {
			return fmt.Errorf("blue/green progress cannot change endpoint publication Event receipt for attempt %q", attemptID)
		}
		if previous.FinalBlueLSN != nil && (next.FinalBlueLSN == nil || *previous.FinalBlueLSN != *next.FinalBlueLSN) {
			return fmt.Errorf("blue/green progress cannot change final blue LSN for attempt %q", attemptID)
		}
		if previous.SequenceSynchronization != nil {
			if next.SequenceSynchronization == nil {
				return fmt.Errorf("blue/green progress cannot remove sequence synchronization receipt for attempt %q", attemptID)
			}
			for _, milestone := range []struct {
				name string
				old  *metav1.Time
				new  *metav1.Time
			}{
				{"completion time", previous.SequenceSynchronization.CompletedAt, next.SequenceSynchronization.CompletedAt},
				{"verification time", previous.SequenceSynchronization.VerifiedAt, next.SequenceSynchronization.VerifiedAt},
			} {
				if previousTimeSet(milestone.old) && !sameOptionalTime(milestone.old, milestone.new) {
					return fmt.Errorf("blue/green progress cannot change sequence synchronization %s for attempt %q", milestone.name, attemptID)
				}
			}
		}
	}
	return nil
}

func validateNextSwitchoverWindow(attemptID string, current *platformv1alpha1.PostgresBlueGreenUpgradeStatus, next *platformv1alpha1.BlueGreenSwitchoverStatus) error {
	previous := current.Switchover
	if !isNextSwitchoverSequence(previous.Sequence, next.Sequence) || current.CommitReceipt != nil ||
		!RestoredPublisherAllowsRetry(current, next.RetryRequestedAt) ||
		!sameCutoverAccessStatus(previous.BlueGreenCutoverAccessStatus, next.BlueGreenCutoverAccessStatus) {
		return fmt.Errorf("blue/green progress requires verified blue restoration and a newer retry for another switchover window in attempt %q", attemptID)
	}
	pristine := platformv1alpha1.BlueGreenSwitchoverWindow{Sequence: next.Sequence, RetryRequestedAt: next.RetryRequestedAt}
	if !reflect.DeepEqual(next.BlueGreenSwitchoverWindow, pristine) {
		return fmt.Errorf("blue/green progress cannot reuse interruption proofs in a new switchover window for attempt %q", attemptID)
	}

	return nil
}

func isNextSwitchoverSequence(previous, next int64) bool {
	return previous != math.MaxInt64 && next == previous+1
}

func sameCutoverAccessStatus(previous, next platformv1alpha1.BlueGreenCutoverAccessStatus) bool {
	return reflect.DeepEqual(previous, next)
}

func validateSwitchoverSnapshots(attemptID string, previous, next *platformv1alpha1.BlueGreenSwitchoverStatus) error {
	if previous.GreenConfigurationFingerprint != nil && (next.GreenConfigurationFingerprint == nil || *previous.GreenConfigurationFingerprint != *next.GreenConfigurationFingerprint) {
		return fmt.Errorf("blue/green progress cannot change green configuration baseline for attempt %q", attemptID)
	}
	if len(previous.GreenCredentialFingerprints) > 0 {
		if len(previous.GreenCredentialFingerprints) != len(next.GreenCredentialFingerprints) {
			return fmt.Errorf("blue/green progress cannot change green credential inventory for attempt %q", attemptID)
		}
		for i, old := range previous.GreenCredentialFingerprints {
			candidate := next.GreenCredentialFingerprints[i]
			if old.SecretName != candidate.SecretName || old.SecretUID != candidate.SecretUID || old.Fingerprint != candidate.Fingerprint || !sameOptionalTime(old.CapturedAt, candidate.CapturedAt) {
				return fmt.Errorf("blue/green progress cannot change green credential baseline for attempt %q", attemptID)
			}
		}
	}
	for _, snapshot := range []struct {
		previous *[]string
		next     *[]string
	}{{previous.OriginalHBA, next.OriginalHBA}, {previous.GreenOriginalHBA, next.GreenOriginalHBA}} {
		if snapshot.previous != nil && (snapshot.next == nil || !reflect.DeepEqual(*snapshot.previous, *snapshot.next)) {
			return fmt.Errorf("blue/green progress cannot change original HBA snapshot for attempt %q", attemptID)
		}
	}
	if len(previous.OriginalRoleLogins) > 0 && !reflect.DeepEqual(previous.OriginalRoleLogins, next.OriginalRoleLogins) ||
		len(previous.GreenOriginalRoleLogins) > 0 && !reflect.DeepEqual(previous.GreenOriginalRoleLogins, next.GreenOriginalRoleLogins) {
		return fmt.Errorf("blue/green progress cannot change original role login snapshot for attempt %q", attemptID)
	}
	if identity := previous.ControlIdentity; identity != nil {
		if next.ControlIdentity == nil || identity.RoleName != next.ControlIdentity.RoleName ||
			!sameObjectReference(&identity.SecretRef, &next.ControlIdentity.SecretRef) ||
			identity.PreparedAt != nil && !sameOptionalTime(identity.PreparedAt, next.ControlIdentity.PreparedAt) {
			return fmt.Errorf("blue/green progress cannot change control identity for attempt %q", attemptID)
		}
	}
	return nil
}

func validateCanonicalRecovery(attemptID string, current, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	if current.CanonicalRecovery == nil && (proposed == nil || proposed.CanonicalRecovery == nil) {
		return nil
	}
	if proposed == nil || proposed.CanonicalRecovery == nil || proposed.CommitReceipt == nil || current.CommitReceipt == nil {
		return fmt.Errorf("blue/green progress cannot remove canonical recovery proof for attempt %q", attemptID)
	}
	recovery, receipt := proposed.CanonicalRecovery, proposed.CommitReceipt
	if recovery.CommitSequence != receipt.Sequence || receipt.CanonicalConfigMap == nil || recovery.ConfigMap.Name != receipt.CanonicalConfigMap.Name ||
		recovery.ConfigMap.Namespace != receipt.CanonicalConfigMap.Namespace || recovery.ConfigMap.UID == "" ||
		recovery.EndpointFingerprint == "" || recovery.RecoveredAt == nil || proposed.EndpointPreparation == nil ||
		proposed.EndpointPreparation.EndpointFingerprint == nil || recovery.EndpointFingerprint != *proposed.EndpointPreparation.EndpointFingerprint {
		return fmt.Errorf("blue/green progress has invalid canonical recovery proof for attempt %q", attemptID)
	}
	if previous := current.CanonicalRecovery; previous != nil {
		if previous.ConfigMap.UID == recovery.ConfigMap.UID && !reflect.DeepEqual(previous, recovery) ||
			previous.CommitSequence != recovery.CommitSequence || previous.EndpointFingerprint != recovery.EndpointFingerprint ||
			previous.RecoveredAt != nil && recovery.RecoveredAt.Before(previous.RecoveredAt) {
			return fmt.Errorf("blue/green progress cannot rewrite canonical recovery proof for attempt %q", attemptID)
		}
	}
	return nil
}

func previousTimeSet(value *metav1.Time) bool { return value != nil && !value.IsZero() }

func sameOptionalTime(left, right *metav1.Time) bool {
	if left == nil || left.IsZero() {
		return right == nil || right.IsZero()
	}
	return right != nil && left.Equal(right)
}

func sameObjectReference(left, right *corev1.ObjectReference) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// BlueGreenRecoverable requires a verified target backup and WAL baseline.
func BlueGreenRecoverable(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
	if bg == nil || bg.Recoverability == nil {
		return false
	}
	r := bg.Recoverability
	backupNamed := r.TargetBackupName != nil && *r.TargetBackupName != ""
	return backupNamed && r.BackupVerifiedAt != nil && r.WALArchiveBaselineVerifiedAt != nil
}

// validateCompletionProgress enforces checkpoint prerequisites, including report-only updates.
func validateCompletionProgress(intent Intent, progress Progress) error {
	bg := progress.BlueGreen
	if bg == nil {
		for _, entry := range intent.State {
			if MatchesIntent(entry, intent) {
				bg = entry.BlueGreen
			}
		}
	}
	phase := Status(progress.Report.Phase)
	if bg == nil || bg.Completion == nil {
		if phase == Recoverable || phase == Completed {
			return fmt.Errorf("blue/green completion requires post-commit receipts")
		}
		return nil
	}
	c := bg.Completion
	if !CutoverStageOfStatus(bg).Committed() || c.StartedAt == nil {
		return fmt.Errorf("blue/green completion requires a durable green commit and start time")
	}
	recoveryStarted := false
	if r := bg.Recoverability; r != nil {
		recoveryStarted = r.BackupVerifiedAt != nil || r.WALArchiveBaselineVerifiedAt != nil
	}
	if recoveryStarted && c.SourceStoppedAt == nil {
		return fmt.Errorf("target recovery evidence requires source producer shutdown")
	}
	requiresRecovery := phase == Recoverable || c.ReplicationRemovedAt != nil
	if requiresRecovery && !BlueGreenRecoverable(bg) {
		return fmt.Errorf("replication teardown requires verified target backup and WAL")
	}
	if c.SourceCredentialsRetiredAt != nil && c.ReplicationRemovedAt == nil {
		return fmt.Errorf("blue/green credential retirement precedes replication teardown")
	}
	if c.CredentialsRemovedAt != nil && c.SourceCredentialsRetiredAt == nil {
		return fmt.Errorf("blue/green credential retirement precedes replication teardown")
	}
	readyToComplete := BlueGreenRecoverable(bg) && c.CredentialsRemovedAt != nil && CutoverStageOfStatus(bg) == CutoverHandedOff
	if phase == Completed && !readyToComplete {
		return fmt.Errorf("blue/green completion requires target availability, recoverability, and credential removal")
	}
	return nil
}

// preserveCompletionReceipts prevents changing saved checkpoints.
func preserveCompletionReceipts(previous, next *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
	// Nil old fields permit new checkpoints; populated fields must stay equal.
	if !equality.Semantic.DeepDerivative(previous.Completion, next.Completion) {
		return fmt.Errorf("blue/green progress cannot remove or rewrite completion receipts")
	}
	if r := previous.Recoverability; r != nil {
		if !recoveryAnchorPreserved(r, next.Recoverability) {
			return fmt.Errorf("blue/green progress cannot change its target recovery backup")
		}
		if !equality.Semantic.DeepDerivative(r, next.Recoverability) {
			return fmt.Errorf("blue/green progress cannot rewrite completion evidence")
		}
	}
	return nil
}

// recoveryAnchorPreserved keeps a recorded backup name unchanged.
func recoveryAnchorPreserved(previous, next *platformv1alpha1.BlueGreenRecoverabilityStatus) bool {
	if next == nil {
		return false
	}
	return previous.TargetBackupName == nil || ptr.Equal(previous.TargetBackupName, next.TargetBackupName)
}
