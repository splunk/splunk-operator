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

package majorupgradeadapter

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/reconciliation"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type MajorUpgradeStateStore interface {
	GetSpecificationWithAnnotations(context.Context) (*platformv1alpha1.PostgresClusterSpec, map[string]string, error)
	GetGeneration(context.Context) (int64, error)
	GetReadyToStart(context.Context) (bool, error)
	GetMajorUpgradeStatus(context.Context) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error)
	UpdateMajorUpgradeStatus(context.Context, func([]platformv1alpha1.PostgresMajorUpgradeStatus, map[string]string) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error)) error
	GetSourcePgVersion(context.Context) (string, error)
}

func (r *majorUpgradeInfoStoreAdapter) ReadyToStart(ctx context.Context) (bool, error) {
	return r.store.GetReadyToStart(ctx)
}

type majorUpgradeInfoStoreAdapter struct {
	store          MajorUpgradeStateStore
	overrideTarget string
}

func NewMajorUpgradeStateStore(store MajorUpgradeStateStore) *majorUpgradeInfoStoreAdapter {
	return &majorUpgradeInfoStoreAdapter{store: store}
}

func NewMajorUpgradeStateStoreWithTarget(store MajorUpgradeStateStore, targetVersion string) *majorUpgradeInfoStoreAdapter {
	return &majorUpgradeInfoStoreAdapter{store: store, overrideTarget: targetVersion}
}

func (r *majorUpgradeInfoStoreAdapter) ReadMajorUpgradeIntent(ctx context.Context) (mvutypes.Intent, bool, error) {
	spec, annotations, err := r.store.GetSpecificationWithAnnotations(ctx)
	if err != nil {
		return mvutypes.Intent{}, false, err
	}
	// Patch in the resolved target when the raw spec has no postgresVersion —
	// this happens when the version is inherited from a PostgresClusterClass.
	if spec != nil && spec.PostgresVersion == nil && r.overrideTarget != "" {
		spec = spec.DeepCopy()
		spec.PostgresVersion = &r.overrideTarget
	}
	entries, err := r.store.GetMajorUpgradeStatus(ctx)
	if err != nil {
		return mvutypes.Intent{}, false, err
	}
	var sourceVersion string
	if len(entries) > 0 {
		entry := *mvutypes.LatestAttempt(entries)
		stage := mvutypes.CutoverStageOf(entry)
		cleanupPending := mvutypes.BlueGreenCleanupPending(spec, entry)
		publisherPending := mvutypes.RestoredPublisherDiagnosisPending(entry.BlueGreen)
		if stage.OwnsRecovery() || mvutypes.BlueGreenCancellationPending(spec, entry) || cleanupPending || publisherPending {
			intent, err := intentFromDurableAttempt(entry, entries)
			if err != nil {
				return mvutypes.Intent{}, false, err
			}
			intent.RequiresBlueGreenCleanup = cleanupPending
			if publisherPending {
				intent.PublisherCheckRetryAt, _ = retryRequestedAt(annotations)
			}
			return r.withCurrentCutoverPolicy(ctx, intent, spec)
		}
		if stage == mvutypes.CutoverRestored && entry.SourcePgVersion != nil {
			sourceVersion = *entry.SourcePgVersion
		}
	}
	if sourceVersion == "" {
		sourceVersion, err = r.store.GetSourcePgVersion(ctx)
		if err != nil {
			return mvutypes.Intent{}, false, err
		}
	}
	intent, exists, err := MajorUpgradeInputFromParts(spec, entries, annotations, sourceVersion)
	if err != nil || !exists || intent.Strategy != mvutypes.MajorUpgradeFlowBlueGreen {
		return intent, exists, err
	}
	return r.withCurrentCutoverPolicy(ctx, intent, spec)
}

// ReadRestoredPublisherIntent is a read-only diagnostic intent. It uses
// the durable attempt even when class, allow, or retry inputs have changed.
func (r *majorUpgradeInfoStoreAdapter) ReadRestoredPublisherIntent(ctx context.Context) (mvutypes.Intent, bool, error) {
	spec, annotations, err := r.store.GetSpecificationWithAnnotations(ctx)
	if err != nil {
		return mvutypes.Intent{}, false, err
	}
	entries, err := r.store.GetMajorUpgradeStatus(ctx)
	if err != nil {
		return mvutypes.Intent{}, false, err
	}
	entry := mvutypes.LatestAttempt(entries)
	if !mvutypes.MonitorRestoredSource(entry) || mvutypes.BlueGreenCancellationPending(spec, *entry) {
		return mvutypes.Intent{}, false, nil
	}
	intent, err := intentFromDurableAttempt(*entry, entries)
	if err != nil {
		return mvutypes.Intent{}, false, err
	}
	intent.PublisherCheckRetryAt, _ = retryRequestedAt(annotations)
	return intent, true, nil
}

// intentFromDurableAttempt resumes mandatory recovery without synthesizing a
// customer specification or suppressing its annotations. The persisted attempt
// owns its versions and identity until source restoration or completion.
func intentFromDurableAttempt(entry platformv1alpha1.PostgresMajorUpgradeStatus, entries []platformv1alpha1.PostgresMajorUpgradeStatus) (mvutypes.Intent, error) {
	if entry.BlueGreen == nil || entry.BlueGreen.AttemptID == "" || entry.SourcePgVersion == nil || *entry.SourcePgVersion == "" || entry.TargetPgVersion == nil || *entry.TargetPgVersion == "" || entry.Strategy == nil || *entry.Strategy != mvutypes.MajorUpgradeFlowBlueGreen {
		return mvutypes.Intent{}, errors.Join(mvutypes.ErrInvalidUpgradeIntent, errors.New("durable blue/green recovery identity is incomplete"))
	}
	return mvutypes.Intent{Strategy: *entry.Strategy, SourcePgVersion: *entry.SourcePgVersion, TargetPgVersion: *entry.TargetPgVersion, AttemptID: entry.BlueGreen.AttemptID, State: entries, Policy: mvutypes.DefaultUpgradePolicy()}, nil
}

func (r *majorUpgradeInfoStoreAdapter) withCurrentCutoverPolicy(ctx context.Context, intent mvutypes.Intent, spec *platformv1alpha1.PostgresClusterSpec) (mvutypes.Intent, bool, error) {
	var err error
	intent.Generation, err = r.store.GetGeneration(ctx)
	if err != nil {
		return mvutypes.Intent{}, false, err
	}
	intent.SwitchoverTimeout = platformv1alpha1.DefaultBlueGreenSwitchoverTimeout
	if spec != nil && spec.PostgresMajorUpgradeConfig != nil && spec.PostgresMajorUpgradeConfig.BlueGreen != nil {
		config := spec.PostgresMajorUpgradeConfig.BlueGreen
		intent.SwitchoverAuthorized = config.Switchover != nil && *config.Switchover
		intent.CancelRequested = config.Cancel != nil && *config.Cancel
		intent.SwitchoverTimeout = config.EffectiveSwitchoverTimeout()
	}
	return intent, true, nil
}

func (r *majorUpgradeInfoStoreAdapter) SaveMajorUpgradeProgress(ctx context.Context, intent mvutypes.Intent, proposed mvutypes.Progress) (mvutypes.Progress, error) {
	var saved mvutypes.Progress
	var retryChanged bool
	newestObservedRetry := intent.PublisherCheckRetryAt
	err := r.store.UpdateMajorUpgradeStatus(ctx, func(entries []platformv1alpha1.PostgresMajorUpgradeStatus, annotations map[string]string) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error) {
		latest := intent
		latest.State = entries
		progress := proposed
		if intent.Strategy == mvutypes.MajorUpgradeFlowBlueGreen {
			var err error
			progress, err = preserveEndpointProgress(intent, latest, progress)
			if err != nil {
				return nil, err
			}
			progress = mvutypes.NormalizeCutoverProgress(progress)
			progress.Report = prerequisiteRecoveryReport(progress.Report, progress.BlueGreen)
		}
		validationIntent := latest
		if entry := mvutypes.LatestAttempt(entries); entry != nil && mvutypes.MatchesIntent(*entry, latest) && mvutypes.CutoverStageOf(*entry) == mvutypes.CutoverRestored {
			// Malformed input cannot authorize a retry and must not delay the
			// read-only publisher check.
			observedRetry, _ := retryRequestedAt(annotations)
			// A conflict retry can see an annotation disappear before the
			// retry gate reopens. Keep every observed value ineligible.
			newestObservedRetry = newerRetry(newestObservedRetry, observedRetry)
			validationIntent.RetryRequestedAt = observedRetry
			if progress.Report.Phase == string(mvutypes.Upgrading) || startsAnotherWindow(entry.BlueGreen, progress.BlueGreen) {
				// Remember a replacement even if the original timestamp reappears
				// before the next optimistic write attempt.
				retryChanged = retryChanged || !observedRetry.Equal(intent.RetryRequestedAt)
				if retryChanged {
					progress.BlueGreen = entry.BlueGreen.DeepCopy()
					progress.Report = mvutypes.RetryRequestChangedReport()
				} else if !mvutypes.RestoredRetryAuthorized(observedRetry, *entry) {
					return nil, fmt.Errorf("blue/green retry request is no longer authorized for attempt %q", intent.AttemptID)
				}
			}
		}
		if err := mvutypes.ValidateBlueGreenProgress(validationIntent, progress); err != nil {
			return nil, err
		}
		if err := r.validateCleanupPermission(ctx, latest, progress); err != nil {
			return nil, err
		}
		saved = progress
		return stateWithProgress(latest, progress, newestObservedRetry), nil
	})
	return saved, err
}

func startsAnotherWindow(current, proposed *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
	return proposed != nil && proposed.Switchover != nil && proposed.Switchover.Sequence != current.Switchover.Sequence
}

// Choose remediation from the attempt re-read inside the optimistic status write.
func prerequisiteRecoveryReport(report reconciliationtypes.Report, bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) reconciliationtypes.Report {
	if report.Reason == mvutypes.ReasonSourcePrerequisiteFailed {
		if mvutypes.BlueGreenRebuildRequired(bg) {
			report.Reason = mvutypes.ReasonCandidateRebuildRequired
			report.Message += " " + mvutypes.ReportFromError(mvutypes.ErrCandidateInvalid).Message
			return report
		}
		if bg != nil && bg.Blue != nil {
			report.Message += " A newer " + mvutypes.AnnotationMajorUpgradeRetryAt + " timestamp permits one recheck of this attempt's unchanged frozen inputs; it does not authorize declaration or baseline changes. Cancel and complete retained-environment cleanup before making those changes, then start a new attempt. Blue remains authoritative."
		} else {
			report.Message += " Correct the PostgresDatabase management/declaration or source prerequisites; for identity blockers configure a primary key or supported REPLICA IDENTITY. Set a newer " + mvutypes.AnnotationMajorUpgradeRetryAt + " timestamp to retry once. Blue remains authoritative."
		}
	}
	return report
}

// validateCleanupPermission rechecks unconsumed permission inside the optimistic write.
func (r *majorUpgradeInfoStoreAdapter) validateCleanupPermission(ctx context.Context, intent mvutypes.Intent, progress mvutypes.Progress) error {
	bg := progress.BlueGreen
	if bg == nil || bg.Gates == nil || bg.Gates.Cleanup == nil {
		return nil
	}
	for _, entry := range intent.State {
		if mvutypes.MatchesIntent(entry, intent) && entry.BlueGreen.Gates != nil && entry.BlueGreen.Gates.Cleanup != nil {
			return nil
		}
	}
	spec, _, err := r.store.GetSpecificationWithAnnotations(ctx)
	if err != nil {
		return err
	}
	generation, err := r.store.GetGeneration(ctx)
	if err != nil {
		return err
	}
	if !mvutypes.BlueGreenCleanupRequestedInSpec(spec) || generation != intent.Generation || bg.Gates.Cleanup.Generation != generation {
		return fmt.Errorf("cleanup permission changed before consumption")
	}
	return nil
}

// Endpoint orchestration persists its own barriers and commit receipt. Merge
// these fields from the current resource version so an outer progress write
// cannot undo a canonical commit, discard child acknowledgements, or restore
// an endpoint intent that the coordinator has cancelled.
func preserveEndpointProgress(original, latest mvutypes.Intent, progress mvutypes.Progress) (mvutypes.Progress, error) {
	var current *platformv1alpha1.PostgresBlueGreenUpgradeStatus
	for i := len(latest.State) - 1; i >= 0; i-- {
		entry := latest.State[i]
		if mvutypes.MatchesIntent(entry, latest) {
			if i != len(latest.State)-1 {
				return progress, fmt.Errorf("blue/green progress refers to a superseded attempt %q", original.AttemptID)
			}
			current = entry.BlueGreen
			break
		}
	}
	if current == nil {
		for _, entry := range original.State {
			if mvutypes.MatchesIntent(entry, original) {
				return progress, fmt.Errorf("blue/green progress refers to a removed attempt %q", original.AttemptID)
			}
		}
		if !reflect.DeepEqual(original.State, latest.State) {
			return progress, fmt.Errorf("blue/green upgrade history changed before starting attempt %q", original.AttemptID)
		}
		return progress, nil
	}
	// A stale progress payload must not replace a newer publisher
	// observation from the same attempt during the status CAS retry.
	previous := mvutypes.LatestAttempt(original.State)
	if previous != nil && mvutypes.MatchesIntent(*previous, original) && mvutypes.CutoverStageOf(*previous) == mvutypes.CutoverRestored {
		oldObservation := meta.FindStatusCondition(previous.BlueGreen.Conditions, mvutypes.ConditionRestoredPublisherVerified)
		currentObservation := meta.FindStatusCondition(current.Conditions, mvutypes.ConditionRestoredPublisherVerified)
		if !reflect.DeepEqual(oldObservation, currentObservation) {
			return progress, fmt.Errorf("blue/green publisher observation changed while saving progress for attempt %q", original.AttemptID)
		}
		oldPooler := meta.FindStatusCondition(previous.BlueGreen.Conditions, mvutypes.ConditionRestoredWritePoolerReady)
		currentPooler := meta.FindStatusCondition(current.Conditions, mvutypes.ConditionRestoredWritePoolerReady)
		if !reflect.DeepEqual(oldPooler, currentPooler) {
			return progress, fmt.Errorf("blue/green write pooler observation changed while saving progress for attempt %q", original.AttemptID)
		}
		currentEntry := mvutypes.LatestAttempt(latest.State)
		previousRetry := meta.FindStatusCondition(previous.Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed)
		currentRetry := meta.FindStatusCondition(currentEntry.Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed)
		if !reflect.DeepEqual(previousRetry, currentRetry) {
			return progress, fmt.Errorf("blue/green retry receipt changed while saving progress for attempt %q", original.AttemptID)
		}
	}
	if progress.BlueGreen == nil {
		progress.BlueGreen = current.DeepCopy()
	} else {
		progress.BlueGreen = progress.BlueGreen.DeepCopy()
	}
	progress.BlueGreen.BlueGreenEndpointProtocolStatus = *current.BlueGreenEndpointProtocolStatus.DeepCopy()
	return progress, nil
}

func MajorUpgradeInputFromCluster(cluster *platformv1alpha1.PostgresCluster) (mvutypes.Intent, bool, error) {
	if cluster == nil {
		return mvutypes.Intent{}, false, nil
	}

	return MajorUpgradeInputFromParts(&cluster.Spec, cluster.Status.PostgresMajorUpgradeStatus, cluster.Annotations, cluster.Status.CurrentPgVersion)
}

func MajorUpgradeInputFromParts(spec *platformv1alpha1.PostgresClusterSpec, entries []platformv1alpha1.PostgresMajorUpgradeStatus, annotations map[string]string, fallbackPgVersion string) (mvutypes.Intent, bool, error) {
	if intent, selected, err := durableCleanupIntent(spec, entries); selected || err != nil {
		return intent, selected, err
	}
	if spec == nil || spec.PostgresVersion == nil {
		return mvutypes.Intent{}, false, nil
	}
	strategy := majorUpgradeStrategy(spec.PostgresMajorUpgradeConfig)
	activeBlueGreen := strategy == mvutypes.MajorUpgradeFlowBlueGreen && mvutypes.HasActiveBlueGreenAttempt(entries)
	if shouldObserveBlueGreenRearm(spec) && !activeBlueGreen {
		return blueGreenRearmIntent(entries, sourcePgVersion(entries, fallbackPgVersion), *spec.PostgresVersion)
	}
	// Once consumed, allow is not a pause switch. Blue remains writable, but
	// candidate replication and frozen-source checks must keep running even if
	// the user clears allow while this attempt is active.
	if !majorUpgradeAllowed(spec.PostgresMajorUpgradeConfig) && !activeBlueGreen {
		return mvutypes.Intent{}, false, nil
	}

	retryRequestedAt, err := retryRequestedAt(annotations)
	if err != nil {
		entry := mvutypes.LatestAttempt(entries)
		if !activeBlueGreen || entry == nil || mvutypes.CutoverStageOf(*entry) != mvutypes.CutoverRestored {
			return mvutypes.Intent{}, false, err
		}
		// Treat malformed retries on restored blue as withdrawn so they don't
		// interrupt ordinary reconciliation or prevent catch-up from stopping.
	}

	source := sourcePgVersion(entries, fallbackPgVersion)
	target := *spec.PostgresVersion
	if source != "" && samePostgresMajor(source, target) {
		return mvutypes.Intent{}, false, nil
	}

	intent := mvutypes.Intent{
		Strategy:         strategy,
		SourcePgVersion:  source,
		TargetPgVersion:  target,
		Policy:           mvutypes.DefaultUpgradePolicy(),
		State:            append([]platformv1alpha1.PostgresMajorUpgradeStatus(nil), entries...),
		RetryRequestedAt: retryRequestedAt,
	}
	if strategy == mvutypes.MajorUpgradeFlowBlueGreen {
		attemptID, ok := blueGreenAttemptID(intent)
		if !ok {
			return mvutypes.Intent{}, false, nil
		}
		intent.AttemptID = attemptID
	}

	return intent, true, nil
}

// durableCleanupIntent keeps the attempt identity after current and target majors match.
func durableCleanupIntent(spec *platformv1alpha1.PostgresClusterSpec, entries []platformv1alpha1.PostgresMajorUpgradeStatus) (mvutypes.Intent, bool, error) {
	entry := mvutypes.LatestAttempt(entries)
	if entry == nil || !mvutypes.BlueGreenCleanupPending(spec, *entry) {
		return mvutypes.Intent{}, false, nil
	}
	intent, err := intentFromDurableAttempt(*entry, entries)
	intent.RequiresBlueGreenCleanup = true
	return intent, true, err
}

func majorUpgradeAllowed(config *platformv1alpha1.PostgresMajorUpgradeConfig) bool {
	return config != nil && config.Allow != nil && *config.Allow
}

func majorUpgradeStrategy(config *platformv1alpha1.PostgresMajorUpgradeConfig) string {
	if config != nil && config.Strategy != nil && *config.Strategy != "" {
		return *config.Strategy
	}
	return mvutypes.MajorUpgradeFlowPgUpgrade
}

func samePostgresMajor(source, target string) bool {
	sourceMajor, _, _ := strings.Cut(source, ".")
	targetMajor, _, _ := strings.Cut(target, ".")
	return sourceMajor != "" && sourceMajor == targetMajor
}

func sourcePgVersion(entries []platformv1alpha1.PostgresMajorUpgradeStatus, fallbackPgVersion string) string {
	for i := range slices.Backward(entries) {
		entry := entries[i]
		unavailableBlueGreen := false
		if entry.BlueGreen != nil && entry.Phase != nil && *entry.Phase == string(mvutypes.Failed) {
			for _, condition := range entry.Conditions {
				if condition.Type == mvutypes.ConditionMajorUpgradeTerminalFailure &&
					condition.Reason == mvutypes.ReasonBlueGreenStrategyUnavailable {
					unavailableBlueGreen = true
					break
				}
			}
		}
		if entry.Phase != nil && *entry.Phase != string(mvutypes.Completed) && entry.SourcePgVersion != nil {
			if unavailableBlueGreen {
				continue
			}
			return *entry.SourcePgVersion
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if entry.Phase != nil && *entry.Phase == string(mvutypes.Completed) && entry.TargetPgVersion != nil {
			return *entry.TargetPgVersion
		}
	}
	return fallbackPgVersion
}

func retryRequestedAt(annotations map[string]string) (*metav1.Time, error) {
	if annotations == nil {
		return nil, nil
	}

	value := annotations[mvutypes.AnnotationMajorUpgradeRetryAt]
	if value == "" {
		return nil, nil
	}

	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, fmt.Errorf("invalid %s annotation value %q: %w", mvutypes.AnnotationMajorUpgradeRetryAt, value, err)
	}

	retryAt := metav1.NewTime(parsed)
	return &retryAt, nil
}

func stateWithReport(intent mvutypes.Intent, report reconciliationtypes.Report, baseline *mvutypes.BackupInfo) []platformv1alpha1.PostgresMajorUpgradeStatus {
	return stateWithProgress(intent, mvutypes.Progress{Report: report, Baseline: baseline}, nil)
}

func stateWithProgress(intent mvutypes.Intent, progress mvutypes.Progress, observedRetry *metav1.Time) []platformv1alpha1.PostgresMajorUpgradeStatus {
	current := currentOrNewEntry(intent.State, intent)
	previous := current
	current.SourcePgVersion = &intent.SourcePgVersion
	current.TargetPgVersion = &intent.TargetPgVersion
	current.Strategy = &intent.Strategy
	applyTimestamps(&current, progress.Report)
	if progress.Report.Phase != "" {
		current.Phase = &progress.Report.Phase
	}
	applyBaseline(&current, progress.Report, progress.Baseline)
	applyBlueGreenProgress(&current, intent, progress)
	if current.BlueGreen != nil && !mvutypes.MonitorRestoredSource(&current) {
		meta.RemoveStatusCondition(&current.BlueGreen.Conditions, mvutypes.ConditionRestoredWritePoolerReady)
	}
	if bg := current.BlueGreen; bg != nil && bg.Recoverability != nil && bg.Recoverability.BackupVerifiedAt != nil && bg.Recoverability.TargetBackupName != nil {
		if current.BackupNames == nil {
			current.BackupNames = &platformv1alpha1.UpgradeBackupNames{}
		}
		current.BackupNames.PostUpgrade = new(*bg.Recoverability.TargetBackupName)
	}
	if !mvutypes.BlueGreenCancellationRequested(current.BlueGreen) {
		if mvutypes.CutoverStageOf(previous) == mvutypes.CutoverRestored {
			recordRestoredRetry(&current, previous, intent.RetryRequestedAt, observedRetry)
		} else if mvutypes.RetryRequestedAfterTerminalFailure(intent.RetryRequestedAt, previous) {
			recordRetryReceipt(&current, intent.RetryRequestedAt, "RetryConsumed")
			current.Conditions = removeCondition(current.Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure)
		}
	}
	if progress.Report.Phase != "" {
		applyConditions(&current, progress.Report)
	}
	applyBlueGreenGateConditions(&current)
	return stateWithCurrentEntry(intent.State, intent, current)
}

func applyTimestamps(current *platformv1alpha1.PostgresMajorUpgradeStatus, report reconciliationtypes.Report) {
	if current.StartedAt == nil {
		now := metav1.Now()
		current.StartedAt = &now
	}
	if report.Phase == string(mvutypes.Completed) && current.CompletedAt == nil {
		now := metav1.Now()
		current.CompletedAt = &now
	}
}

// applyBaseline writes the backup name into the correct slot.
// The post-upgrade name is only written when report.Phase == Completed; callers
// MUST pass completedReport() together with the post-upgrade BackupInfo — if a
// non-Completed report is paired with a post-upgrade backup the name lands in
// PreUpgrade, corrupting status. This coupling is intentional but fragile: do
// not change the pairing without updating the corresponding test.
func applyBaseline(current *platformv1alpha1.PostgresMajorUpgradeStatus, report reconciliationtypes.Report, baseline *mvutypes.BackupInfo) {
	if baseline == nil {
		return
	}
	if baseline.BackupStatus != nil {
		current.BackupStatus = baseline.BackupStatus
	}
	if baseline.BackupName == "" {
		return
	}
	if current.BackupNames == nil {
		current.BackupNames = &platformv1alpha1.UpgradeBackupNames{}
	}
	if report.Phase == string(mvutypes.Completed) {
		current.BackupNames.PostUpgrade = &baseline.BackupName
	} else {
		current.BackupNames.PreUpgrade = &baseline.BackupName
	}
}

func applyConditions(current *platformv1alpha1.PostgresMajorUpgradeStatus, report reconciliationtypes.Report) {
	// Cancellation clears the old failure once it makes recovery progress.
	if mvutypes.BlueGreenCancellationRequested(current.BlueGreen) && report.Phase != string(mvutypes.Failed) {
		current.Conditions = removeCondition(current.Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure)
	}
	condition := conditionFromReport(report)
	// A retryable failure is transient: once the upgrade makes progress again,
	// drop any stale MajorUpgradeRetryableFailure so it does not linger.
	if condition.Type != mvutypes.ConditionMajorUpgradeRetryableFailure {
		current.Conditions = removeCondition(current.Conditions, mvutypes.ConditionMajorUpgradeRetryableFailure)
	}
	if condition.Type != mvutypes.ConditionMajorUpgradeProgressing {
		current.Conditions = removeCondition(current.Conditions, mvutypes.ConditionMajorUpgradeProgressing)
	}
	meta.SetStatusCondition(&current.Conditions, condition)
}

// recordRestoredRetry keeps a monotonic receipt for retired requests and
// grants permission to resume catch-up only for the exact accepted timestamp.
func recordRestoredRetry(current *platformv1alpha1.PostgresMajorUpgradeStatus, previous platformv1alpha1.PostgresMajorUpgradeStatus, requested, observed *metav1.Time) {
	authorized := mvutypes.RestoredRetryAuthorized(requested, previous)
	if authorized {
		reason := "RetryConsumed"
		if current.Phase != nil && *current.Phase == string(mvutypes.Upgrading) {
			reason = mvutypes.ReasonRetryAcceptedForCatchUp
		}
		recordRetryReceipt(current, requested, reason)
		current.Conditions = removeCondition(current.Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure)
	}
	if current.Phase == nil || *current.Phase != string(mvutypes.Failed) {
		return
	}

	// Once catch-up stops, the prior receipt must never authorize resumption.
	if receipt := meta.FindStatusCondition(current.Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed); receipt != nil && receipt.Reason == mvutypes.ReasonRetryAcceptedForCatchUp {
		receipt.Reason = "RetryConsumed"
	}

	// Save the cutoff while publisher verification is pending so removing
	// the annotation between checks cannot make that request eligible.
	publisherCheckPending := mvutypes.RestoredPublisherDiagnosisPending(previous.BlueGreen) ||
		mvutypes.RestoredPublisherDiagnosisPending(current.BlueGreen)
	catchUpStopped := authorized || previous.Phase != nil && *previous.Phase == string(mvutypes.Upgrading)
	if catchUpStopped {
		observed = newerRetry(observed, requested)
	}
	if (publisherCheckPending || catchUpStopped) && mvutypes.RetryRequestUnconsumed(observed, *current) {
		recordRetryReceipt(current, observed, "RetryConsumed")
	}
}

func newerRetry(first, second *metav1.Time) *metav1.Time {
	if first == nil || second != nil && second.After(first.Time) {
		return second
	}
	return first
}

func recordRetryReceipt(current *platformv1alpha1.PostgresMajorUpgradeStatus, request *metav1.Time, reason string) {
	meta.SetStatusCondition(&current.Conditions, metav1.Condition{
		Type: mvutypes.ConditionMajorUpgradeRetryConsumed, Status: metav1.ConditionTrue,
		Reason: reason, Message: request.UTC().Format(time.RFC3339Nano), LastTransitionTime: metav1.Now(),
	})
}

func applyBlueGreenGateConditions(current *platformv1alpha1.PostgresMajorUpgradeStatus) {
	if current.BlueGreen == nil {
		return
	}
	for _, condition := range mvutypes.BlueGreenGateConditions(*current) {
		meta.SetStatusCondition(&current.BlueGreen.Conditions, condition)
	}
}

func currentOrNewEntry(entries []platformv1alpha1.PostgresMajorUpgradeStatus, intent mvutypes.Intent) platformv1alpha1.PostgresMajorUpgradeStatus {
	for i := len(entries) - 1; i >= 0; i-- {
		if mvutypes.MatchesIntent(entries[i], intent) {
			return *entries[i].DeepCopy()
		}
	}

	return platformv1alpha1.PostgresMajorUpgradeStatus{}
}

func stateWithCurrentEntry(entries []platformv1alpha1.PostgresMajorUpgradeStatus, intent mvutypes.Intent, current platformv1alpha1.PostgresMajorUpgradeStatus) []platformv1alpha1.PostgresMajorUpgradeStatus {
	next := slices.Clone(entries)
	for i := len(next) - 1; i >= 0; i-- {
		if mvutypes.MatchesIntent(next[i], intent) {
			next[i] = current
			return compactBlueGreenHistory(next)
		}
	}
	return compactBlueGreenHistory(append(next, current))
}

func removeCondition(conditions []metav1.Condition, conditionType string) []metav1.Condition {
	filtered := make([]metav1.Condition, 0, len(conditions))
	for _, condition := range conditions {
		if condition.Type == conditionType {
			continue
		}
		filtered = append(filtered, condition)
	}
	return filtered
}

func conditionFromReport(report reconciliationtypes.Report) metav1.Condition {
	conditionType := mvutypes.ConditionMajorUpgradeProgressing
	status := metav1.ConditionTrue

	switch {
	case report.Phase == string(mvutypes.Completed):
		conditionType = mvutypes.ConditionMajorUpgradeCompleted
	case report.Phase == string(mvutypes.Cancelled):
		status = metav1.ConditionFalse
	case report.Phase == string(mvutypes.Failed):
		conditionType = mvutypes.ConditionMajorUpgradeTerminalFailure
	case report.Retry && mvutypes.IsRetryableFailureReason(report.Reason):
		conditionType = mvutypes.ConditionMajorUpgradeRetryableFailure
	}

	message := report.Message
	if message == "" {
		message = report.Reason
	}
	reason := report.Reason
	if reason == "" {
		reason = report.Phase
	}
	if message == "" {
		message = reason
	}

	return metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
}
