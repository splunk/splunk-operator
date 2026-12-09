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

package majorversionupgrade

import (
	"context"
	"errors"
	"fmt"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/logging"
	pgcconstants "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/constants"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/reconciliation"
	usecases "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases"
	bluegreen "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case/blue_green"
	pgupgradeflow "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case/pg_upgrade"
)

type upgradeStrategy interface {
	Advance(context.Context, mvutypes.Intent) (mvutypes.Progress, error)
	RequiresPreUpgradeBackup(mvutypes.Intent) bool
}

type pgUpgradeStrategy struct{ flow upgradeFlow }

type blueGreenStrategy struct {
	phase      mvutypes.Status
	preparer   bluegreen.Preparer
	candidate  bluegreen.CandidatePreparer
	switchover bluegreen.Switchover
	canceller  bluegreen.Canceller
	completion bluegreen.Completion
}

func (s pgUpgradeStrategy) Advance(ctx context.Context, _ mvutypes.Intent) (mvutypes.Progress, error) {
	report, err := s.flow.Upgrade(ctx)
	return mvutypes.Progress{Report: report}, err
}

func (pgUpgradeStrategy) RequiresPreUpgradeBackup(mvutypes.Intent) bool { return true }

func (s blueGreenStrategy) Advance(ctx context.Context, intent mvutypes.Intent) (mvutypes.Progress, error) {
	outcome, err := bluegreen.New(s.phase, s.preparer, s.candidate, s.switchover).WithCanceller(s.canceller).WithCompletion(s.completion).Advance(ctx, intent)
	return mvutypes.Progress{Report: outcome.Report, BlueGreen: outcome.BlueGreen}, err
}

func (blueGreenStrategy) RequiresPreUpgradeBackup(intent mvutypes.Intent) bool {
	return !mvutypes.CutoverStageForIntent(intent).OwnsRecovery() && !bluegreen.SourcePreparationComplete(intent) && !mvutypes.BlueGreenCancellationApplies(intent)
}

type upgradeFlow interface {
	Upgrade(context.Context) (reconciliationtypes.Report, error)
}

type MajorUpgradeUseCase struct {
	store               majorUpgradeInfoStore
	rollback            backupProvider
	pgUpgrade           pgupgradeflow.PgUpgrade
	blueGreen           bluegreen.Preparer
	blueGreenCandidate  bluegreen.CandidatePreparer
	blueGreenSwitchover bluegreen.Switchover
	blueGreenCanceller  bluegreen.Canceller
	blueGreenCompletion bluegreen.Completion
	notifier            pgupgradeflow.Notifier

	intent mvutypes.Intent
	active bool
}

// WithBlueGreenCompletion sets the committed recovery runtime.
func (h *MajorUpgradeUseCase) WithBlueGreenCompletion(completion bluegreen.Completion) *MajorUpgradeUseCase {
	h.blueGreenCompletion = completion
	return h
}

// NewMajorUpgradeUseCase wires both strategies through one constructor.
func NewMajorUpgradeUseCase(store majorUpgradeInfoStore, rollback backupProvider, pgUpgrade pgupgradeflow.PgUpgrade, notifier pgupgradeflow.Notifier, preparer bluegreen.Preparer, candidate bluegreen.CandidatePreparer, switchover bluegreen.Switchover) *MajorUpgradeUseCase {
	return &MajorUpgradeUseCase{store: store, rollback: rollback, pgUpgrade: pgUpgrade, notifier: notifier,
		blueGreen: preparer, blueGreenCandidate: candidate, blueGreenSwitchover: switchover}
}

// WithBlueGreenCanceller enables pre-commit cancellation of blue/green attempts.
func (h *MajorUpgradeUseCase) WithBlueGreenCanceller(canceller bluegreen.Canceller) *MajorUpgradeUseCase {
	h.blueGreenCanceller = canceller
	return h
}

func (h *MajorUpgradeUseCase) Prerequisites(ctx context.Context) error {
	intent, enabled, err := h.readIntent(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	if intent.SourcePgVersion == "" {
		return errors.Join(usecases.ErrPrerequisiteNotReady, errors.New("source PostgreSQL version not yet written to status"))
	}
	if intent.Strategy == mvutypes.MajorUpgradeFlowBlueGreen && !blueGreenAttemptStarted(intent) && !mvutypes.BlueGreenCancellationApplies(intent) {
		ready, err := h.store.ReadyToStart(ctx)
		if err != nil {
			return err
		}
		if !ready {
			return errors.Join(usecases.ErrPrerequisiteNotReady, errors.New("source components must be ready before blue/green preparation"))
		}
	}
	return nil
}

func blueGreenAttemptStarted(intent mvutypes.Intent) bool {
	if mvutypes.CutoverStageForIntent(intent).OwnsRecovery() {
		return true
	}
	for _, entry := range intent.State {
		if !mvutypes.MatchesIntent(entry, intent) || entry.Phase == nil {
			continue
		}
		// A requested retry is a new start, even when it reuses the durable
		// attempt identity. Recheck source readiness before blocking components.
		if *entry.Phase == string(mvutypes.Failed) && retryAuthorized(intent, entry) {
			return false
		}
		return *entry.Phase != string(mvutypes.Scheduled)
	}
	return false
}

func (h *MajorUpgradeUseCase) Schedule(ctx context.Context) (bool, error) {
	intent, enabled, err := h.readIntent(ctx)
	if err != nil || !enabled {
		h.active = false
		return false, err
	}
	h.intent = intent
	h.active = false
	if intent.RequiresBlueGreenRearm {
		h.active = true
		return true, nil
	}

	if mvutypes.CutoverStageForIntent(intent).OwnsRecovery() {
		h.active = true
		return true, nil
	}

	for _, entry := range intent.State {
		if !mvutypes.MatchesIntent(entry, intent) || entry.Phase == nil {
			continue
		}
		switch *entry.Phase {
		case string(mvutypes.Completed), string(mvutypes.Cancelled):
			return false, nil
		case string(mvutypes.Failed):
			if mvutypes.BlueGreenCancellationApplies(intent) {
				h.active = true
				return true, nil
			}
			if retryAuthorized(intent, entry) {
				h.active = true
				return true, nil
			}
			return false, nil
		}
	}

	h.active = true
	return true, nil
}

func (h *MajorUpgradeUseCase) BlocksComponents() []string {
	if h == nil || !h.active || h.intent.RequiresBlueGreenRearm {
		return nil
	}
	blocked := []string{
		pgcconstants.ComponentProvisioner,
		pgcconstants.ComponentPooler,
		pgcconstants.ComponentBackup,
		pgcconstants.ComponentConfigMap,
		pgcconstants.ComponentManagedRoles,
		pgcconstants.ComponentCustomMetrics,
	}
	if h.intent.Strategy == mvutypes.MajorUpgradeFlowBlueGreen {
		// Blue still needs its verified leaf after canonical commit. The
		// candidate owns a separate certificate, and cert-manager continues
		// renewing both existing Certificate resources independently.
		blocked = append(blocked, pgcconstants.ComponentServerTLS)
		if mvutypes.CutoverStageForIntent(h.intent) == mvutypes.CutoverRestored {
			blocked = append(blocked, pgcconstants.ComponentSecret, pgcconstants.ComponentObjectStore)
		}
	}
	return blocked
}

// DiagnoseRestoredPublisher observes restored blue without starting an upgrade
// retry or teardown. A verified direct route can coexist with an unavailable pooler.
func (h *MajorUpgradeUseCase) DiagnoseRestoredPublisher(ctx context.Context) (reconciliationtypes.Report, error) {
	intent, enabled, err := h.store.ReadRestoredPublisherIntent(ctx)
	if err != nil || !enabled {
		return reconciliationtypes.Report{}, err
	}
	h.intent = intent
	if h.blueGreenSwitchover == nil {
		return reconciliationtypes.Report{}, fmt.Errorf("%w: blue/green publisher diagnosis is not configured", mvutypes.ErrUpgradeFlowFailed)
	}
	status := mvutypes.LatestAttempt(intent.State).BlueGreen.DeepCopy()
	outcome, err := h.blueGreenSwitchover.DiagnoseRestoredPublisher(ctx, status)
	if outcome.BlueGreen == nil && outcome.Report.Name == "" {
		return outcome.Report, err
	}
	return h.finishProgress(ctx, mvutypes.Progress{Report: outcome.Report, BlueGreen: outcome.BlueGreen}, err)
}

func (h *MajorUpgradeUseCase) Act(ctx context.Context) (reconciliationtypes.Report, error) {

	intent, enabled, err := h.readIntent(ctx)
	logger := logging.FromContext(ctx)

	if err != nil {
		return mvutypes.ReportFromError(err), err
	}
	if !enabled {
		return mvutypes.ReportFromError(mvutypes.ErrUpgradeIntentMissing), nil
	}
	h.intent = intent
	if h.intent.RequiresBlueGreenRearm {
		if err := h.store.SaveBlueGreenRearm(ctx, h.intent); err != nil {
			return mvutypes.ReportFromError(err), err
		}
		return reconciliationtypes.Report{Name: mvutypes.UseCaseName}, nil
	}

	// Cancelling an existing attempt must not reauthorize its original version
	// jump against a current or unavailable class policy.
	if !mvutypes.BlueGreenCancellationApplies(h.intent) {
		if err := h.validateIntent(); err != nil {
			return h.finish(ctx, mvutypes.ReportFromError(err), nil, err)
		}
	}

	// Establish a durable attempt identity before backups or source mutations.
	if h.intent.Strategy == mvutypes.MajorUpgradeFlowBlueGreen && !hasPersistedAttempt(h.intent) {
		return h.finish(ctx, reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Scheduled), Reason: mvutypes.ReasonUpgradeFlowPending, Message: "The blue/green attempt is scheduled durably; preparation starts on the next reconcile.", Retry: true, Sleep: new(1)}, nil, nil)
	}

	strategy := h.strategyFor(h.intent)
	if strategy == nil {
		strategyError := mvutypes.ErrUnsupportedUpgradeStrategy
		err := errors.Join(strategyError, errors.New(h.intent.Strategy))
		return h.finish(ctx, mvutypes.ReportFromError(err), nil, err)
	}

	if !strategy.RequiresPreUpgradeBackup(h.intent) {
		return h.advanceStrategy(ctx, strategy, nil)
	}
	if h.rollback == nil {
		err := mvutypes.ErrBackupProviderMissing
		return h.finish(ctx, mvutypes.ReportFromError(err), nil, err)
	}

	currentPhase := phaseForIntent(h.intent.State, h.intent)
	if currentPhase == mvutypes.PostUpgradeBackup {
		logger.InfoContext(ctx, "major version upgrade post upgrade reconciliation")
		return h.postUpgradeBackup(ctx)
	}

	backupStatus, err := h.rollback.CreateBackup(ctx, h.intent, mvutypes.PreUpgradeBackupName)
	if err != nil {
		report, cause := resolveBackupErr(err, mvutypes.ErrPreUpgradeBackupNotReady)
		return h.finish(ctx, report, backupStatus, cause)
	}

	if backupStatus == nil {
		err := mvutypes.ErrPreUpgradeBackupNotReady
		report := mvutypes.ReportFromError(err)
		return h.finish(ctx, report, nil, reportCause(err, report))
	}
	return h.advanceStrategy(ctx, strategy, backupStatus)
}

func (h *MajorUpgradeUseCase) advanceStrategy(ctx context.Context, strategy upgradeStrategy, baseline *mvutypes.BackupInfo) (reconciliationtypes.Report, error) {
	progress, err := strategy.Advance(ctx, h.intent)
	if baseline != nil {
		progress.Baseline = baseline
	}
	if progress.Report.Name == "" {
		if err != nil {
			progress.Report = mvutypes.ReportFromError(err)
		} else {
			progress.Report.Name = mvutypes.UseCaseName
		}
	}
	return h.finishProgress(ctx, progress, err)
}

func (h *MajorUpgradeUseCase) postUpgradeBackup(ctx context.Context) (reconciliationtypes.Report, error) {
	backupStatus, err := h.rollback.CreateBackup(ctx, h.intent, mvutypes.PostUpgradeBackupName)
	if err != nil {
		report, cause := resolveBackupErr(err, mvutypes.ErrPostUpgradeBackupNotReady)
		return h.finish(ctx, report, backupStatus, cause)
	}
	if backupStatus == nil {
		report := mvutypes.ReportFromError(mvutypes.ErrPostUpgradeBackupNotReady)
		return h.finish(ctx, report, nil, reportCause(nil, report))
	}

	return h.finish(ctx, completedReport(), backupStatus, nil)
}

func completedReport() reconciliationtypes.Report {
	return reconciliationtypes.Report{
		Name:    mvutypes.UseCaseName,
		Phase:   string(mvutypes.Completed),
		Reason:  mvutypes.ReasonPgUpgradeFinalized,
		Message: mvutypes.MessagePgUpgradeFinalized,
		Retry:   false,
	}
}

// resolveBackupErr maps a backup error to a report and its propagation cause.
// Terminal flow errors pass through unchanged; all others are
// wrapped in retryableSentinel so ReportFromError maps them to a retryable phase.
func resolveBackupErr(err, retryableSentinel error) (reconciliationtypes.Report, error) {
	if mvutypes.IsTerminalFlowFailure(err) {
		return mvutypes.ReportFromError(err), err
	}
	report := mvutypes.ReportFromError(errors.Join(retryableSentinel, err))
	return report, reportCause(err, report)
}

func reportCause(err error, report reconciliationtypes.Report) error {
	if report.Retry &&
		(report.Phase == string(mvutypes.PreUpgradeBackup) ||
			report.Phase == string(mvutypes.PostUpgradeBackup) ||
			report.Phase == string(mvutypes.Upgrading)) {
		return nil
	}
	return err
}

func (h *MajorUpgradeUseCase) validateIntent() error {
	src := mvutypes.PostgresMajorVersion(h.intent.SourcePgVersion)
	tgt := mvutypes.PostgresMajorVersion(h.intent.TargetPgVersion)
	if tgt <= 0 {
		// Target major is unparseable: nothing meaningful to validate yet.
		return nil
	}
	if src <= 0 {
		// Source major is unknown/unparseable. Refuse rather than silently
		// skipping the downgrade and multi-major-jump guards below — an
		// unknown source must never be treated as "anything goes".
		return errors.Join(mvutypes.ErrInvalidUpgradeIntent, errors.New(
			"current PostgreSQL major version is unknown"))
	}
	if tgt < src {
		return errors.Join(mvutypes.ErrInvalidUpgradeIntent, fmt.Errorf(
			"requested PostgreSQL major %d is a downgrade from current major %d", tgt, src))
	}
	if tgt-src > 1 && !h.intent.Policy.AllowDirectMultiMajorJump {
		return errors.Join(mvutypes.ErrInvalidUpgradeIntent, fmt.Errorf(
			"requested PostgreSQL major %d skips intermediate versions from current major %d", tgt, src))
	}
	return nil
}

func (h *MajorUpgradeUseCase) readIntent(ctx context.Context) (mvutypes.Intent, bool, error) {
	if h.store == nil {
		return mvutypes.Intent{}, false, errors.Join(mvutypes.ErrStateTemporarilyUnavailable, errors.New("major upgrade info store is not configured"))
	}
	intent, enabled, err := h.store.ReadMajorUpgradeIntent(ctx)
	return intent, enabled && !intent.RequiresBlueGreenCleanup, err
}

func (h *MajorUpgradeUseCase) strategyFor(intent mvutypes.Intent) upgradeStrategy {
	switch intent.Strategy {
	case mvutypes.MajorUpgradeFlowPgUpgrade:
		return pgUpgradeStrategy{flow: pgupgradeflow.NewPgUpgradeFlow(h.pgUpgrade, phaseForIntent(intent.State, intent))}
	case mvutypes.MajorUpgradeFlowBlueGreen:
		return blueGreenStrategy{phase: phaseForIntent(intent.State, intent), preparer: h.blueGreen, candidate: h.blueGreenCandidate, switchover: h.blueGreenSwitchover, canceller: h.blueGreenCanceller, completion: h.blueGreenCompletion}
	default:
		return nil
	}
}

func phaseForIntent(entries []platformv1alpha1.PostgresMajorUpgradeStatus, intent mvutypes.Intent) mvutypes.Status {
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if !mvutypes.MatchesIntent(entry, intent) || entry.Phase == nil {
			continue
		}
		phase := mvutypes.Status(*entry.Phase)
		if phase == mvutypes.Failed && mvutypes.BlueGreenCancellationApplies(intent) {
			return mvutypes.Cancelling
		}
		if intent.Strategy == mvutypes.MajorUpgradeFlowBlueGreen && mvutypes.CutoverStageOf(entry).OwnsRecovery() {
			return mvutypes.Status(mvutypes.NormalizeCutoverProgress(mvutypes.Progress{Report: reconciliationtypes.Report{Phase: string(phase)}, BlueGreen: entry.BlueGreen}).Report.Phase)
		}

		switch {
		// A terminal failure that the operator has asked to retry restarts from a
		// clean Scheduled phase: the strategy flow has no Failed state to resume,
		// so feeding it Failed would just re-fail. This mirrors the retry gate in
		// Schedule, which re-activates the use case on the same signal.
		case phase == mvutypes.Failed && retryAuthorized(intent, entry):
			return mvutypes.Scheduled
		// PreUpgradeBackup is owned by the outer use case, not the strategy flow.
		// If we resume into this phase the flow should restart pg_upgrade from the top.
		case phase == mvutypes.PreUpgradeBackup:
			return mvutypes.Scheduled
		}
		return phase
	}
	return mvutypes.Scheduled
}

func (h *MajorUpgradeUseCase) rawPersistedPhase() mvutypes.Status {
	for i := len(h.intent.State) - 1; i >= 0; i-- {
		entry := h.intent.State[i]
		if !mvutypes.MatchesIntent(entry, h.intent) || entry.Phase == nil {
			continue
		}
		return mvutypes.Status(*entry.Phase)
	}
	return mvutypes.Scheduled
}

func (h *MajorUpgradeUseCase) finish(ctx context.Context, report reconciliationtypes.Report, baseline *mvutypes.BackupInfo, cause error) (reconciliationtypes.Report, error) {
	return h.finishProgress(ctx, mvutypes.Progress{Report: report, Baseline: baseline}, cause)
}

func (h *MajorUpgradeUseCase) finishProgress(ctx context.Context, progress mvutypes.Progress, cause error) (reconciliationtypes.Report, error) {
	if h.store != nil {
		saved, err := h.store.SaveMajorUpgradeProgress(ctx, h.intent, progress)
		if err != nil {
			return progress.Report, err
		}
		progress = saved
	}
	h.emitPhaseEvent(progress.Report)
	return progress.Report, cause
}

func hasPersistedAttempt(intent mvutypes.Intent) bool {
	for _, entry := range intent.State {
		if mvutypes.MatchesIntent(entry, intent) {
			return true
		}
	}
	return false
}

// retryAuthorized reports whether the annotation authorizes one more run of a
// terminal failure.
func retryAuthorized(intent mvutypes.Intent, entry platformv1alpha1.PostgresMajorUpgradeStatus) bool {
	if intent.Strategy == mvutypes.MajorUpgradeFlowBlueGreen {
		return mvutypes.BlueGreenRetryAuthorized(intent.RetryRequestedAt, entry)
	}
	return mvutypes.RetryRequestedAfterTerminalFailure(intent.RetryRequestedAt, entry)
}

func (h *MajorUpgradeUseCase) emitPhaseEvent(report reconciliationtypes.Report) {
	if mvutypes.Status(report.Phase) == h.rawPersistedPhase() {
		return
	}
	switch mvutypes.Status(report.Phase) {
	case mvutypes.PreUpgradeBackup:
		h.notifier.Inform(mvutypes.EventPreUpgradeBackupStarted, mvutypes.MessagePreUpgradeBackupStarted)
	case mvutypes.Preflight:
		h.notifier.Inform(mvutypes.EventMajorUpgradeScheduled, mvutypes.MessageMajorUpgradeScheduled)
	case mvutypes.Upgrading:
		h.notifier.Inform(mvutypes.EventMajorUpgradeStarted, mvutypes.MessageMajorUpgradeStarted)
	case mvutypes.PostUpgradeBackup:
		h.notifier.Inform(mvutypes.EventPostUpgradeBackupStarted, mvutypes.MessagePostUpgradeBackupStarted)
	case mvutypes.Completed:
		h.notifier.Inform(mvutypes.EventMajorUpgradeCompleted, mvutypes.MessageMajorUpgradeCompleted)
	case mvutypes.Failed:
		h.notifier.Warn(mvutypes.EventMajorUpgradeFailed, fmt.Sprintf(mvutypes.MessageMajorUpgradeFailed, report.Message))
	case mvutypes.Cancelling:
		h.notifier.Inform(mvutypes.EventMajorUpgradeCancelling, mvutypes.MessageMajorUpgradeCancelling)
	case mvutypes.Cancelled:
		h.notifier.Inform(mvutypes.EventMajorUpgradeCancelled, mvutypes.MessageMajorUpgradeCancelled)
	}
}
