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
	"slices"
	"testing"
	"testing/synctest"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/reconciliation"
	majorupgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case"
	clusterk8s "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func initialAttemptStoreFixture(t *testing.T) (client.Client, *platformv1alpha1.PostgresCluster, *majorUpgradeInfoStoreAdapter) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent-uid", Generation: 1,
		Spec:   platformv1alpha1.PostgresClusterSpec{PostgresVersion: new("18"), PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{Allow: new(true), Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen)}},
		Status: platformv1alpha1.PostgresClusterStatus{Phase: new("Ready"), ObservedGeneration: new(int64(1)), Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}}}}
	blue := &cnpgv1.Cluster{Name: parent.Name, Namespace: parent.Namespace, UID: "blue-uid", Spec: cnpgv1.ClusterSpec{Instances: 1}, Status: cnpgv1.ClusterStatus{Phase: cnpgv1.PhaseHealthy, Instances: 1, ReadyInstances: 1, CurrentPrimary: "orders-1", PGDataImageInfo: &cnpgv1.ImageInfo{MajorVersion: 17}, InstancesStatus: map[cnpgv1.PodStatus][]string{cnpgv1.PodHealthy: {"orders-1"}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(parent, blue).WithObjects(parent, blue).Build()
	return c, parent, NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, client.ObjectKeyFromObject(parent)))
}

func TestInitialBlueGreenAttemptPersistsThroughRealUseCaseSafetyReread(t *testing.T) {
	c, parent, store := initialAttemptStoreFixture(t)
	initial, enabled, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	require.NotEmpty(t, initial.AttemptID)
	backup := &completedInitialBackup{}
	useCase := majorupgrade.NewMajorUpgradeUseCase(store, backup, nil, NewUpgradeNotifier(cutoverTestEvents{}, parent), nil, nil, nil)
	require.NoError(t, useCase.Prerequisites(t.Context()))
	scheduled, err := useCase.Schedule(t.Context())
	require.NoError(t, err)
	require.True(t, scheduled)
	report, err := useCase.Act(t.Context())
	require.NoError(t, err, "the final safety reread must retain the initial construction identity")
	assert.Equal(t, string(mvutypes.Scheduled), report.Phase)
	assert.Zero(t, backup.calls, "backup creation follows durable scheduling")
	assert.True(t, report.Retry)
	fresh := new(platformv1alpha1.PostgresCluster)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	require.Len(t, fresh.Status.PostgresMajorUpgradeStatus, 1, "the first status write must reach the actual Kubernetes status store")
	assert.NotEqual(t, initial.AttemptID, fresh.Status.PostgresMajorUpgradeStatus[0].BlueGreen.AttemptID)
	assert.Equal(t, string(mvutypes.Scheduled), *fresh.Status.PostgresMajorUpgradeStatus[0].Phase)
	assert.Equal(t, "17", *fresh.Status.PostgresMajorUpgradeStatus[0].SourcePgVersion)
	assert.Equal(t, "18", *fresh.Status.PostgresMajorUpgradeStatus[0].TargetPgVersion)
	// A new reconcile constructs a new adapter and adopts the durable identity.
	nextStore := NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, client.ObjectKeyFromObject(parent)))
	next, enabled, err := nextStore.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.Equal(t, fresh.Status.PostgresMajorUpgradeStatus[0].BlueGreen.AttemptID, next.AttemptID)
	report, err = useCase.Act(t.Context())
	require.NoError(t, err)
	assert.Equal(t, string(mvutypes.Preflight), report.Phase)
	assert.Equal(t, 1, backup.calls)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	require.Len(t, fresh.Status.PostgresMajorUpgradeStatus, 1)
	assert.Equal(t, next.AttemptID, fresh.Status.PostgresMajorUpgradeStatus[0].BlueGreen.AttemptID)

}

func TestInitialBlueGreenAttemptCannotOverrideConcurrentStatusOrRecreateRemoval(t *testing.T) {
	c, parent, store := initialAttemptStoreFixture(t)
	initial, _, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	fresh := new(platformv1alpha1.PostgresCluster)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	fresh.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{SourcePgVersion: new("17"), TargetPgVersion: new("18"), Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen), Phase: new(string(mvutypes.Preflight)), BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "concurrent-attempt"}}}
	require.NoError(t, c.Status().Update(t.Context(), fresh))
	current, _, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "concurrent-attempt", current.AttemptID, "persisted ownership must override an unpersisted construction ID")
	progress := mvutypes.Progress{Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight)}}
	require.ErrorContains(t, progressError(store.SaveMajorUpgradeProgress(t.Context(), initial, progress)), "history changed")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	assert.Equal(t, "concurrent-attempt", fresh.Status.PostgresMajorUpgradeStatus[0].BlueGreen.AttemptID)
	superseding := fresh.Status.PostgresMajorUpgradeStatus[0].DeepCopy()
	superseding.BlueGreen.AttemptID = "superseding-attempt"
	fresh.Status.PostgresMajorUpgradeStatus = append(fresh.Status.PostgresMajorUpgradeStatus, *superseding)
	require.NoError(t, c.Status().Update(t.Context(), fresh))
	require.ErrorContains(t, progressError(store.SaveMajorUpgradeProgress(t.Context(), current, progress)), "superseded attempt")
	current, _, err = store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "superseding-attempt", current.AttemptID)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	fresh.Status.PostgresMajorUpgradeStatus = nil
	require.NoError(t, c.Status().Update(t.Context(), fresh))
	newIntent, _, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, initial.AttemptID, newIntent.AttemptID)
	assert.NotEqual(t, current.AttemptID, newIntent.AttemptID)
	require.ErrorContains(t, progressError(store.SaveMajorUpgradeProgress(t.Context(), current, progress)), "removed attempt")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	assert.Empty(t, fresh.Status.PostgresMajorUpgradeStatus)
}

func TestInitialBlueGreenAttemptAfterCleanedRearmCreatesOneNewDurableIdentity(t *testing.T) {
	c, parent, store := initialAttemptStoreFixture(t)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{SourcePgVersion: new("17"), TargetPgVersion: new("18"), Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen), Phase: new(string(mvutypes.Cancelled)), BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "cleaned-attempt", Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: parent.Name, UID: "blue-uid"}}, Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned}, RearmedAt: new(metav1.Now())}}}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	first, enabled, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.NotEqual(t, "cleaned-attempt", first.AttemptID)
	again, _, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, first.AttemptID, again.AttemptID)
	require.NoError(t, progressError(store.SaveMajorUpgradeProgress(t.Context(), first, mvutypes.Progress{Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight)}})))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	require.Len(t, parent.Status.PostgresMajorUpgradeStatus, 2)
	assert.Equal(t, "cleaned-attempt", parent.Status.PostgresMajorUpgradeStatus[0].BlueGreen.AttemptID)
	assert.Equal(t, first.AttemptID, parent.Status.PostgresMajorUpgradeStatus[1].BlueGreen.AttemptID)

}

type completedInitialBackup struct{ calls int }

func (backup *completedInitialBackup) CreateBackup(_ context.Context, intent mvutypes.Intent, name func(mvutypes.Intent) string) (*mvutypes.BackupInfo, error) {
	backup.calls++
	return &mvutypes.BackupInfo{BackupName: name(intent)}, nil
}

func TestMajorUpgradeInputFromClusterRequiresAllow(t *testing.T) {
	cluster := &platformv1alpha1.PostgresCluster{
		Spec: platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(false),
			},
		},
	}

	input, enabled, err := MajorUpgradeInputFromCluster(cluster)
	require.NoError(t, err)
	assert.False(t, enabled)
	assert.Empty(t, input.TargetPgVersion)
}

func TestMajorUpgradeInputFromClusterUsesPostgresVersionAsTarget(t *testing.T) {
	cluster := &platformv1alpha1.PostgresCluster{
		Spec: platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true),
			},
		},
	}

	input, enabled, err := MajorUpgradeInputFromCluster(cluster)
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, mvutypes.MajorUpgradeFlowPgUpgrade, input.Strategy)
	assert.Equal(t, "18", input.TargetPgVersion)
}

func TestMajorUpgradeInputFromClusterEnablesBlueGreenStrategy(t *testing.T) {
	cluster := &platformv1alpha1.PostgresCluster{
		Spec: platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow:    new(true),
				Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen),
			},
		},
	}

	input, enabled, err := MajorUpgradeInputFromCluster(cluster)
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, mvutypes.MajorUpgradeFlowBlueGreen, input.Strategy)
	assert.NotEmpty(t, input.AttemptID)
}

func TestMajorUpgradeInputFromClusterKeepsBlueGreenDisabledWithoutAllow(t *testing.T) {
	cluster := &platformv1alpha1.PostgresCluster{
		Spec: platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow:    new(false),
				Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen),
			},
		},
	}

	input, enabled, err := MajorUpgradeInputFromCluster(cluster)
	require.NoError(t, err)
	assert.False(t, enabled)
	assert.Empty(t, input)
}

func TestMajorUpgradeStateStoreReadsClusterFromSpecification(t *testing.T) {
	reader := NewMajorUpgradeStateStore(fakeStateStore{
		spec: &platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true),
			},
		},
	})

	input, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, "18", input.TargetPgVersion)
}

func TestMajorUpgradeStateStoreComposesSpecificationStatusAndAnnotations(t *testing.T) {
	completed := string(mvutypes.Completed)
	target := "17"
	retryAt := "2026-06-24T10:00:00Z"
	reader := NewMajorUpgradeStateStore(fakeStateStore{
		spec: &platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true),
			},
		},
		annotations: map[string]string{
			mvutypes.AnnotationMajorUpgradeRetryAt: retryAt,
		},
		entries: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &completed,
			TargetPgVersion: &target,
		}},
	})

	input, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, "17", input.SourcePgVersion)
	assert.Equal(t, "18", input.TargetPgVersion)
	require.NotNil(t, input.RetryRequestedAt)
	assert.Equal(t, retryAt, input.RetryRequestedAt.UTC().Format(time.RFC3339))
	require.Len(t, input.State, 1)
	assert.Equal(t, target, *input.State[0].TargetPgVersion)
}

func TestMajorUpgradeStateStoreReadsSwitchoverGateAndGeneration(t *testing.T) {
	reader := NewMajorUpgradeStateStore(fakeStateStore{
		spec: &platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: ptr.To("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: ptr.To(true), Strategy: ptr.To(mvutypes.MajorUpgradeFlowBlueGreen),
				BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeConfig{
					Switchover: ptr.To(true), SwitchoverTimeout: &metav1.Duration{Duration: 2 * time.Minute},
				},
			},
		},
		entries: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Strategy: ptr.To(mvutypes.MajorUpgradeFlowBlueGreen), SourcePgVersion: ptr.To("17"), TargetPgVersion: ptr.To("18"),
			BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-1", Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{}},
		}},
		sourcePgVersion: "17",
	})

	intent, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.Equal(t, int64(1), intent.Generation)
	assert.True(t, intent.SwitchoverAuthorized)
	assert.False(t, intent.CancelRequested)
	assert.Equal(t, 2*time.Minute, intent.SwitchoverTimeout)
}

func TestMajorUpgradeStateStoreReadsCancelGate(t *testing.T) {
	reader := NewMajorUpgradeStateStore(fakeStateStore{
		spec: &platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: ptr.To("18"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: ptr.To(false), Strategy: ptr.To(mvutypes.MajorUpgradeFlowBlueGreen),
				BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeConfig{Cancel: ptr.To(true)},
			},
		},
		entries: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Strategy: ptr.To(mvutypes.MajorUpgradeFlowBlueGreen), SourcePgVersion: ptr.To("17"), TargetPgVersion: ptr.To("18"),
			BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-1", Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{}},
		}},
		sourcePgVersion: "17",
	})

	intent, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled, "an active attempt can be cancelled after allow is cleared")
	assert.True(t, intent.CancelRequested)
}

func TestMajorUpgradeInputFromClusterSkipsWhenSourceMajorMatchesTargetMajor(t *testing.T) {
	completed := string(mvutypes.Completed)
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	source := "17"
	target := "18"

	cluster := &platformv1alpha1.PostgresCluster{
		Spec: platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new("18.2"),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true),
			},
		},
		Status: platformv1alpha1.PostgresClusterStatus{
			PostgresMajorUpgradeStatus: []platformv1alpha1.PostgresMajorUpgradeStatus{{
				Phase:           &completed,
				Strategy:        &strategy,
				SourcePgVersion: &source,
				TargetPgVersion: &target,
			}},
		},
	}

	input, enabled, err := MajorUpgradeInputFromCluster(cluster)
	require.NoError(t, err)
	assert.False(t, enabled)
	assert.Empty(t, input.TargetPgVersion)
}

func TestMajorUpgradeStateStoreReturnsSpecificationError(t *testing.T) {
	specErr := errors.New("get failed")
	reader := NewMajorUpgradeStateStore(fakeStateStore{specErr: specErr})

	input, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
	require.ErrorIs(t, err, specErr)
	assert.False(t, enabled)
	assert.Empty(t, input.TargetPgVersion)
}

func TestStateWithReportClearsTerminalFailureAfterRetry(t *testing.T) {
	source := "13"
	target := "14"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	phase := string(mvutypes.Failed)
	failedAt := metav1.NewTime(time.Date(2026, 6, 24, 10, 0, 0, 0, time.UTC))
	retryAt := metav1.NewTime(time.Date(2026, 6, 24, 10, 1, 0, 0, time.UTC))

	intent := mvutypes.Intent{
		Strategy:         strategy,
		SourcePgVersion:  source,
		TargetPgVersion:  target,
		RetryRequestedAt: &retryAt,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &phase,
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			Conditions: []metav1.Condition{{
				Type:               mvutypes.ConditionMajorUpgradeTerminalFailure,
				LastTransitionTime: failedAt,
			}},
		}},
	}
	report := reconciliationtypes.Report{
		Name:   mvutypes.UseCaseName,
		Phase:  string(mvutypes.PreUpgradeBackup),
		Reason: mvutypes.ReasonBackupStatusMissing,
		Retry:  true,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 1)
	for _, condition := range next[0].Conditions {
		if condition.Type == mvutypes.ConditionMajorUpgradeTerminalFailure {
			t.Fatalf("terminal failure condition was not cleared: %#v", next[0].Conditions)
		}
	}
}

func TestStateWithReportSurfacesRetryableFailureForBlockingObstacle(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
	}
	report := reconciliationtypes.Report{
		Name:   mvutypes.UseCaseName,
		Phase:  string(mvutypes.PreUpgradeBackup),
		Reason: mvutypes.ReasonBackupStatusMissing,
		Retry:  true,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 1)
	condition := meta.FindStatusCondition(next[0].Conditions, mvutypes.ConditionMajorUpgradeRetryableFailure)
	require.NotNil(t, condition, "expected MajorUpgradeRetryableFailure for a blocking obstacle")
	assert.Equal(t, mvutypes.ReasonBackupStatusMissing, condition.Reason)
}

func TestStateWithReportClearsRetryableFailureWhenProgressResumes(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	phase := string(mvutypes.PreUpgradeBackup)

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &phase,
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			Conditions: []metav1.Condition{{
				Type:   mvutypes.ConditionMajorUpgradeRetryableFailure,
				Status: metav1.ConditionTrue,
				Reason: mvutypes.ReasonBackupStatusMissing,
			}},
		}},
	}
	report := reconciliationtypes.Report{
		Name:   mvutypes.UseCaseName,
		Phase:  string(mvutypes.Upgrading),
		Reason: mvutypes.ReasonPgUpgradeStarted,
		Retry:  true,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 1)
	assert.Nil(t, meta.FindStatusCondition(next[0].Conditions, mvutypes.ConditionMajorUpgradeRetryableFailure),
		"retryable failure should be cleared once the upgrade progresses again")
	assert.NotNil(t, meta.FindStatusCondition(next[0].Conditions, mvutypes.ConditionMajorUpgradeProgressing))
}

func TestStateWithReportStartsFreshEntryForNewIntent(t *testing.T) {
	completed := string(mvutypes.Completed)
	oldSource := "16"
	oldTarget := "17"
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &completed,
			Strategy:        &strategy,
			SourcePgVersion: &oldSource,
			TargetPgVersion: &oldTarget,
			Conditions: []metav1.Condition{{
				Type:    mvutypes.ConditionMajorUpgradeCompleted,
				Reason:  mvutypes.ReasonPgUpgradeFinalized,
				Status:  metav1.ConditionTrue,
				Message: mvutypes.MessagePgUpgradeFinalized,
			}},
		}},
	}
	report := reconciliationtypes.Report{
		Name:    mvutypes.UseCaseName,
		Phase:   string(mvutypes.Verifying),
		Reason:  mvutypes.ReasonPgUpgradeObservedComplete,
		Message: mvutypes.MessagePgUpgradeObservedComplete,
		Retry:   true,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 2)
	assert.Equal(t, oldSource, *next[0].SourcePgVersion)
	assert.Equal(t, oldTarget, *next[0].TargetPgVersion)
	assert.Equal(t, completed, *next[0].Phase)
	assert.Equal(t, source, *next[1].SourcePgVersion)
	assert.Equal(t, target, *next[1].TargetPgVersion)
	assert.Equal(t, string(mvutypes.Verifying), *next[1].Phase)
	require.Len(t, next[1].Conditions, 1)
	assert.Equal(t, mvutypes.ConditionMajorUpgradeProgressing, next[1].Conditions[0].Type)
}

func TestStateWithReportUpdatesMatchingEntryAndPreservesHistory(t *testing.T) {
	completed := string(mvutypes.Completed)
	upgrading := string(mvutypes.Upgrading)
	oldSource := "16"
	oldTarget := "17"
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{
			{
				Phase:           &completed,
				Strategy:        &strategy,
				SourcePgVersion: &oldSource,
				TargetPgVersion: &oldTarget,
			},
			{
				Phase:           &upgrading,
				Strategy:        &strategy,
				SourcePgVersion: &source,
				TargetPgVersion: &target,
			},
		},
	}
	report := reconciliationtypes.Report{
		Name:    mvutypes.UseCaseName,
		Phase:   string(mvutypes.Verifying),
		Reason:  mvutypes.ReasonPgUpgradeObservedComplete,
		Message: mvutypes.MessagePgUpgradeObservedComplete,
		Retry:   true,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 2)
	assert.Equal(t, oldSource, *next[0].SourcePgVersion)
	assert.Equal(t, oldTarget, *next[0].TargetPgVersion)
	assert.Equal(t, completed, *next[0].Phase)
	assert.Equal(t, source, *next[1].SourcePgVersion)
	assert.Equal(t, target, *next[1].TargetPgVersion)
	assert.Equal(t, string(mvutypes.Verifying), *next[1].Phase)
	require.Len(t, next[1].Conditions, 1)
	assert.Equal(t, mvutypes.ConditionMajorUpgradeProgressing, next[1].Conditions[0].Type)
}

// TestApplyBaselineWritesPostUpgradeNameOnlyWithCompletedReport locks the
// applyBaseline coupling: a Completed report + non-nil baseline must write to
// PostUpgrade, not PreUpgrade. Any change to the caller pairing (completedReport
// + post-upgrade BackupInfo) should break this test as intended.
func TestApplyBaselineWritesPostUpgradeNameOnlyWithCompletedReport(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	backupName := "my-cluster-post-upgrade-17-18"

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
	}
	report := reconciliationtypes.Report{
		Name:  mvutypes.UseCaseName,
		Phase: string(mvutypes.Completed),
		Retry: false,
	}
	baseline := &mvutypes.BackupInfo{BackupName: backupName}

	next := stateWithReport(intent, report, baseline)
	require.Len(t, next, 1)
	require.NotNil(t, next[0].BackupNames, "BackupNames must be set")
	require.NotNil(t, next[0].BackupNames.PostUpgrade, "PostUpgrade name must be written for Completed report")
	assert.Equal(t, backupName, *next[0].BackupNames.PostUpgrade)
	assert.Nil(t, next[0].BackupNames.PreUpgrade, "PreUpgrade must not be written for Completed report")
}

// TestApplyBaselineWritesPreUpgradeNameForNonCompletedReport ensures a
// non-Completed phase writes the backup name to PreUpgrade.
func TestApplyBaselineWritesPreUpgradeNameForNonCompletedReport(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	backupName := "my-cluster-pre-upgrade-17-18"

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
	}
	report := reconciliationtypes.Report{
		Name:  mvutypes.UseCaseName,
		Phase: string(mvutypes.PreUpgradeBackup),
		Retry: true,
	}
	baseline := &mvutypes.BackupInfo{BackupName: backupName}

	next := stateWithReport(intent, report, baseline)
	require.Len(t, next, 1)
	require.NotNil(t, next[0].BackupNames, "BackupNames must be set")
	require.NotNil(t, next[0].BackupNames.PreUpgrade, "PreUpgrade name must be written for non-Completed report")
	assert.Equal(t, backupName, *next[0].BackupNames.PreUpgrade)
	assert.Nil(t, next[0].BackupNames.PostUpgrade, "PostUpgrade must not be written for non-Completed report")
}

// TestRemoveConditionDoesNotMutateOriginalSlice verifies that removeCondition
// never modifies the caller's slice in-place, even when an element is removed.
func TestRemoveConditionDoesNotMutateOriginalSlice(t *testing.T) {
	original := []metav1.Condition{
		{Type: mvutypes.ConditionMajorUpgradeTerminalFailure, Status: metav1.ConditionTrue, Reason: "x", Message: "x"},
		{Type: mvutypes.ConditionMajorUpgradeProgressing, Status: metav1.ConditionTrue, Reason: "y", Message: "y"},
	}
	originalCopy := slices.Clone(original)

	result := removeCondition(original, mvutypes.ConditionMajorUpgradeTerminalFailure)

	// The original slice must be unchanged.
	assert.Equal(t, originalCopy, original, "removeCondition must not mutate the input slice")
	// The result has the condition removed.
	require.Len(t, result, 1)
	assert.Equal(t, mvutypes.ConditionMajorUpgradeProgressing, result[0].Type)
}

// TestMajorUpgradeInputFromPartsNilPostgresVersion covers the class-inheritance
// case where spec.PostgresVersion is nil — the input must report disabled so
// the use case is not activated before the version is resolved.
func TestMajorUpgradeInputFromPartsNilPostgresVersion(t *testing.T) {
	spec := &platformv1alpha1.PostgresClusterSpec{
		PostgresVersion: nil,
		PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
			Allow: new(true),
		},
	}
	intent, enabled, err := MajorUpgradeInputFromParts(spec, nil, nil, "17")
	require.NoError(t, err)
	if enabled {
		t.Fatalf("enabled = true, want false when PostgresVersion is nil")
	}
	if intent.TargetPgVersion != "" {
		t.Fatalf("TargetPgVersion = %q, want empty", intent.TargetPgVersion)
	}
}

// TestMajorUpgradeInputFromPartsNilPostgresVersionWithOverride verifies that
// NewMajorUpgradeStateStoreWithTarget patches a nil PostgresVersion from the
// class-inherited resolved version so the intent is enabled.
func TestMajorUpgradeInputFromPartsNilPostgresVersionWithOverride(t *testing.T) {
	reader := NewMajorUpgradeStateStoreWithTarget(fakeStateStore{
		spec: &platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: nil,
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true),
			},
		},
		sourcePgVersion: "17",
	}, "18")

	intent, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	if !enabled {
		t.Fatalf("enabled = false, want true when overrideTarget patches nil PostgresVersion")
	}
	if intent.TargetPgVersion != "18" {
		t.Fatalf("TargetPgVersion = %q, want %q", intent.TargetPgVersion, "18")
	}
}

// TestStateWithReportNilBaselineCompletedDoesNotWriteBackupName verifies that
// when the post-upgrade backup has no BackupInfo yet (nil baseline), Completed
// is not recorded and BackupNames is left untouched.
func TestStateWithReportNilBaselineCompletedDoesNotWriteBackupName(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
	}
	report := reconciliationtypes.Report{
		Name:  mvutypes.UseCaseName,
		Phase: string(mvutypes.Completed),
		Retry: false,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 1)
	if next[0].BackupNames != nil && next[0].BackupNames.PostUpgrade != nil {
		t.Fatalf("PostUpgrade backup name was written with nil baseline: %q", *next[0].BackupNames.PostUpgrade)
	}
}

// TestStateWithReportPhaseForDuplicateEntries verifies that when multiple status
// entries match the same source→target, stateWithReport updates the last one and
// leaves earlier ones intact.
func TestStateWithReportPhaseForDuplicateEntries(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	firstPhase := string(mvutypes.Failed)
	secondPhase := string(mvutypes.Scheduled)

	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{
			{
				Phase:           &firstPhase,
				Strategy:        &strategy,
				SourcePgVersion: &source,
				TargetPgVersion: &target,
			},
			{
				Phase:           &secondPhase,
				Strategy:        &strategy,
				SourcePgVersion: &source,
				TargetPgVersion: &target,
			},
		},
	}
	report := reconciliationtypes.Report{
		Name:   mvutypes.UseCaseName,
		Phase:  string(mvutypes.Upgrading),
		Reason: mvutypes.ReasonPgUpgradeStarted,
		Retry:  true,
	}

	next := stateWithReport(intent, report, nil)
	require.Len(t, next, 2)
	// First entry is untouched.
	assert.Equal(t, firstPhase, *next[0].Phase)
	// Last matching entry is updated.
	assert.Equal(t, string(mvutypes.Upgrading), *next[1].Phase)
}

// TestPreUpgradeBackupNameSurvivesTerminalFailure verifies that when the upgrade
// transitions to Failed, the pre-upgrade backup name already written to status is
// preserved. This is the recovery anchor: the docs instruct operators to read
// status.postgresMajorUpgradeStatus[n].backupNames.preUpgrade to find the backup
// they must restore from. If stateWithReport zeroed it on failure the restore path
// would break silently.
func TestPreUpgradeBackupNameSurvivesTerminalFailure(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	preUpgradeName := "my-cluster-pre-upgrade-17-18"
	preUpgradePhase := string(mvutypes.PreUpgradeBackup)

	// Seed a prior state entry that already has the pre-upgrade backup name recorded.
	prior := platformv1alpha1.PostgresMajorUpgradeStatus{
		Phase:           &preUpgradePhase,
		Strategy:        &strategy,
		SourcePgVersion: &source,
		TargetPgVersion: &target,
		BackupNames:     &platformv1alpha1.UpgradeBackupNames{PreUpgrade: &preUpgradeName},
	}
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State:           []platformv1alpha1.PostgresMajorUpgradeStatus{prior},
	}
	failedReport := reconciliationtypes.Report{
		Name:  mvutypes.UseCaseName,
		Phase: string(mvutypes.Failed),
		Retry: false,
	}

	next := stateWithReport(intent, failedReport, nil)
	require.Len(t, next, 1)
	require.NotNil(t, next[0].BackupNames, "BackupNames must not be nil after failure")
	require.NotNil(t, next[0].BackupNames.PreUpgrade, "PreUpgrade backup name must survive terminal failure")
	assert.Equal(t, preUpgradeName, *next[0].BackupNames.PreUpgrade)
	assert.Nil(t, next[0].BackupNames.PostUpgrade, "PostUpgrade must not be written on failure")
}

// TestRetryRequestedAfterTerminalFailureEmptyConditions verifies that when the
// status entry has no conditions at all (e.g. operator restarted before conditions
// were written), RetryRequestedAfterTerminalFailure returns false rather than
// allowing a spurious retry.
func TestRetryRequestedAfterTerminalFailureEmptyConditions(t *testing.T) {
	retryAt := metav1.NewTime(time.Date(2026, 6, 24, 10, 1, 0, 0, time.UTC))
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{
		Conditions: nil, // no conditions written yet
	}
	if mvutypes.RetryRequestedAfterTerminalFailure(&retryAt, entry) {
		t.Fatalf("RetryRequestedAfterTerminalFailure = true, want false with no conditions")
	}
}

func TestStateWithProgressReplacesBlueGreenStatusAtomically(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	phase := string(mvutypes.ReadyForSwitchover)
	now := metav1.NewTime(time.Date(2026, 9, 4, 15, 0, 0, 0, time.UTC))
	updatedStatus := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
		AttemptID: "attempt-2",
		Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{
			Ref: corev1.ObjectReference{Name: "blue", Namespace: "default"},
		},
		Green: &platformv1alpha1.BlueGreenEnvironmentStatus{
			Ref: corev1.ObjectReference{Name: "green", Namespace: "default"},
		},
		CandidateEndpoints: &platformv1alpha1.BlueGreenCandidateEndpointsStatus{
			DirectService: &corev1.ObjectReference{Name: "green-rw", Namespace: "default"},
			PoolerService: &corev1.ObjectReference{Name: "green-pooler-rw", Namespace: "default"},
		},
		DatabaseReplication: []platformv1alpha1.BlueGreenDatabaseReplicationStatus{{
			PostgresDatabaseName: "app",
			PostgresDatabaseUID:  "database-uid",
			DatabaseName:         "application",
			InitialCopyComplete:  new(true),
			SubscriptionHealthy:  new(true),
		}},
		Gates: &platformv1alpha1.BlueGreenGateStatus{
			Allow: &platformv1alpha1.BlueGreenGateConsumptionStatus{Generation: 4, ConsumedAt: &now},
		},
		EndpointPreparation: &platformv1alpha1.BlueGreenEndpointPreparationStatus{Generation: 10},
		EndpointPublication: &platformv1alpha1.BlueGreenEndpointPublicationStatus{Generation: 11},
		CommitReceipt:       &platformv1alpha1.BlueGreenCommitReceiptStatus{Sequence: 2},
		Switchover:          &platformv1alpha1.BlueGreenSwitchoverStatus{StartedAt: &now},
		Recoverability: &platformv1alpha1.BlueGreenRecoverabilityStatus{
			BackupVerifiedAt: &now,
		},
		Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: "Retained"},
		Conditions: []metav1.Condition{{
			Type:               mvutypes.ConditionReadyForSwitchover,
			Status:             metav1.ConditionTrue,
			Reason:             "CandidateHealthy",
			Message:            "candidate is ready",
			LastTransitionTime: now,
		}},
	}
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		AttemptID:       "attempt-2",
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           new(string(mvutypes.Preflight)),
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			BlueGreen:       &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-2"},
		}},
	}
	report := reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: phase}

	next := stateWithProgress(intent, mvutypes.Progress{Report: report, BlueGreen: updatedStatus}, nil)

	require.Len(t, next, 1)
	require.NotNil(t, next[0].BlueGreen)
	assert.Equal(t, phase, *next[0].Phase)
	assert.Equal(t, updatedStatus, withoutGateConditions(next[0].BlueGreen))
	assert.NotEmpty(t, next[0].BlueGreen.Conditions, "every write projects gate availability")
	assert.NotSame(t, updatedStatus, next[0].BlueGreen)
	assert.Equal(t, "attempt-2", intent.State[0].BlueGreen.AttemptID)

	updatedStatus.AttemptID = "mutated"
	updatedStatus.Blue.Ref.Name = "mutated-blue"
	updatedStatus.CandidateEndpoints.DirectService.Name = "mutated-green-rw"
	updatedStatus.EndpointPreparation.Generation = 11
	updatedStatus.EndpointPublication.Generation = 12
	updatedStatus.Conditions[0].Message = "mutated condition"
	assert.Equal(t, "attempt-2", next[0].BlueGreen.AttemptID)
	assert.Equal(t, "blue", next[0].BlueGreen.Blue.Ref.Name)
	assert.Equal(t, "green-rw", next[0].BlueGreen.CandidateEndpoints.DirectService.Name)
	assert.Equal(t, int64(10), next[0].BlueGreen.EndpointPreparation.Generation)
	assert.Equal(t, int64(11), next[0].BlueGreen.EndpointPublication.Generation)
	assert.Equal(t, "candidate is ready", next[0].BlueGreen.Conditions[0].Message)
}

func TestSaveMajorUpgradeProgressPreservesIndependentCoordinatorCommit(t *testing.T) {
	now := metav1.Now()
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{
		SourcePgVersion: new("17"), TargetPgVersion: new("18"), Strategy: &strategy,
		Phase: new(string(mvutypes.SwitchingOver)),
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
			AttemptID: "attempt", Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{StartedAt: &now},
		},
	}
	intent := mvutypes.Intent{Strategy: strategy, SourcePgVersion: "17", TargetPgVersion: "18", AttemptID: "attempt", State: []platformv1alpha1.PostgresMajorUpgradeStatus{entry}}
	current := entry.DeepCopy()
	current.BlueGreen.EndpointIntentRevision = 4
	current.BlueGreen.EndpointPreparation = &platformv1alpha1.BlueGreenEndpointPreparationStatus{Generation: 4}
	current.BlueGreen.EndpointPublication = &platformv1alpha1.BlueGreenEndpointPublicationStatus{Generation: 4}
	current.BlueGreen.CommitReceipt = &platformv1alpha1.BlueGreenCommitReceiptStatus{Sequence: 1, CommittedAt: &now}
	store := &recordingStateStore{fakeStateStore: fakeStateStore{entries: []platformv1alpha1.PostgresMajorUpgradeStatus{*current}}}
	proposed := entry.BlueGreen.DeepCopy()
	proposed.Switchover.FenceVerifiedAt = &now
	effective, err := NewMajorUpgradeStateStore(store).SaveMajorUpgradeProgress(t.Context(), intent, mvutypes.Progress{
		Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Failed)}, BlueGreen: proposed,
	})
	require.NoError(t, err)
	require.Len(t, store.saved, 1)
	saved := store.saved[0]
	assert.Equal(t, current.BlueGreen.CommitReceipt, saved.BlueGreen.CommitReceipt)
	assert.Equal(t, current.BlueGreen.EndpointPreparation, saved.BlueGreen.EndpointPreparation)
	assert.Equal(t, current.BlueGreen.EndpointPublication, saved.BlueGreen.EndpointPublication)
	assert.Equal(t, int64(4), saved.BlueGreen.EndpointIntentRevision)
	assert.Equal(t, &now, saved.BlueGreen.CommitReceipt.CommittedAt)
	assert.Equal(t, proposed.Switchover, saved.BlueGreen.Switchover, "merging coordinator evidence must preserve the runtime-owned window")
	assert.Equal(t, &now, saved.BlueGreen.Switchover.FenceVerifiedAt)
	assert.Equal(t, string(mvutypes.SwitchingOver), *saved.Phase)
	assert.Equal(t, *saved.Phase, effective.Report.Phase)
	assert.Nil(t, current.BlueGreen.Switchover.FenceVerifiedAt, "merging runtime progress must not mutate the coordinator snapshot")
	assert.Nil(t, proposed.CommitReceipt, "merging durable state must not mutate the adapter outcome")
}

func TestSaveMajorUpgradeProgressRejectsStaleRestoredPublisherObservation(t *testing.T) {
	restored := metav1.NewTime(time.Now().Add(-time.Minute))
	request := metav1.Now()
	intent := mvutypes.Intent{Strategy: mvutypes.MajorUpgradeFlowBlueGreen, AttemptID: "attempt", SourcePgVersion: "17", TargetPgVersion: "18", RetryRequestedAt: &request}
	entry := &platformv1alpha1.PostgresMajorUpgradeStatus{
		SourcePgVersion: &intent.SourcePgVersion, TargetPgVersion: &intent.TargetPgVersion, Strategy: &intent.Strategy, Phase: new(string(mvutypes.Failed)),
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: intent.AttemptID,
			Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{Sequence: 1, SourceFenceRestoredAt: &restored},
			Conditions: []metav1.Condition{{Type: mvutypes.ConditionRestoredPublisherVerified, Status: metav1.ConditionTrue, LastTransitionTime: restored}},
		},
		Conditions: []metav1.Condition{{Type: mvutypes.ConditionMajorUpgradeTerminalFailure, Status: metav1.ConditionTrue, LastTransitionTime: restored}},
	}
	intent.State = []platformv1alpha1.PostgresMajorUpgradeStatus{*entry}
	current := entry.DeepCopy()
	current.BlueGreen.Conditions[0].Status = metav1.ConditionUnknown
	store := &recordingStateStore{fakeStateStore: fakeStateStore{entries: []platformv1alpha1.PostgresMajorUpgradeStatus{*current}}}

	require.ErrorContains(t, progressError(NewMajorUpgradeStateStore(store).SaveMajorUpgradeProgress(t.Context(), intent, mvutypes.Progress{
		BlueGreen: entry.BlueGreen.DeepCopy(),
		Report:    reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Upgrading), Retry: true},
	})), "publisher observation changed")
	assert.Empty(t, store.saved, "stale catch-up progress must not reauthorize or consume a retry")
	assert.True(t, mvutypes.RestoredPublisherDiagnosisPending(current.BlueGreen))
}

func TestSaveMajorUpgradeProgressDoesNotRecreateCancelledPreparation(t *testing.T) {
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{
		SourcePgVersion: new("17"), TargetPgVersion: new("18"), Strategy: &strategy,
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt", EndpointIntentRevision: 4,
			EndpointPreparation: &platformv1alpha1.BlueGreenEndpointPreparationStatus{Generation: 4}},
	}
	intent := mvutypes.Intent{Strategy: strategy, SourcePgVersion: "17", TargetPgVersion: "18", AttemptID: "attempt", State: []platformv1alpha1.PostgresMajorUpgradeStatus{entry}}
	current := entry.DeepCopy()
	current.BlueGreen.EndpointPreparation = nil
	store := &recordingStateStore{fakeStateStore: fakeStateStore{entries: []platformv1alpha1.PostgresMajorUpgradeStatus{*current}}}
	require.NoError(t, progressError(NewMajorUpgradeStateStore(store).SaveMajorUpgradeProgress(t.Context(), intent, mvutypes.Progress{
		Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Failed)}, BlueGreen: entry.BlueGreen,
	})))
	assert.Nil(t, store.saved[0].BlueGreen.EndpointPreparation)
	assert.Equal(t, int64(4), store.saved[0].BlueGreen.EndpointIntentRevision)
}

func TestStateWithProgressPreservesExistingBlueGreenStatusWhenUnspecified(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	persisted := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-1"}
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		AttemptID:       "attempt-1",
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			BlueGreen:       persisted,
		}},
	}

	next := stateWithProgress(intent, mvutypes.Progress{
		Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight)},
	}, nil)

	require.Len(t, next, 1)
	require.NotNil(t, next[0].BlueGreen)
	assert.Equal(t, "attempt-1", next[0].BlueGreen.AttemptID)
}

func TestStateWithProgressLeavesPgUpgradeStatusWithoutBlueGreen(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
		}},
	}

	next := stateWithProgress(intent, mvutypes.Progress{
		Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight)},
	}, nil)

	require.Len(t, next, 1)
	assert.Nil(t, next[0].BlueGreen)
	assert.Equal(t, strategy, *next[0].Strategy)
	assert.Equal(t, source, *next[0].SourcePgVersion)
	assert.Equal(t, target, *next[0].TargetPgVersion)
}

func TestBlueGreenAttemptRequiresObservedRearmBeforeStartingNextAttempt(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	cancelled := string(mvutypes.Cancelled)
	entries := []platformv1alpha1.PostgresMajorUpgradeStatus{{
		Phase:           &cancelled,
		Strategy:        &strategy,
		SourcePgVersion: &source,
		TargetPgVersion: &target,
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
			AttemptID: "attempt-1",
			Cleanup:   &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned},
		},
	}}
	spec := &platformv1alpha1.PostgresClusterSpec{
		PostgresVersion: new(target),
		PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
			Allow:    new(true),
			Strategy: &strategy,
		},
	}

	_, enabled, err := MajorUpgradeInputFromParts(spec, entries, nil, source)
	require.NoError(t, err)
	assert.False(t, enabled, "a cleaned attempt must be re-armed by an observed false allow gate")

	rearmIntent, rearmRequired, err := blueGreenRearmIntent(entries, source, target)
	require.NoError(t, err)
	require.True(t, rearmRequired)
	rearmed, changed := stateWithBlueGreenRearm(entries, rearmIntent)
	require.True(t, changed)
	require.NotNil(t, rearmed[0].BlueGreen.RearmedAt)

	intent, enabled, err := MajorUpgradeInputFromParts(spec, rearmed, nil, source)
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, strategy, intent.Strategy)
	assert.NotEmpty(t, intent.AttemptID)
	assert.NotEqual(t, "attempt-1", intent.AttemptID)
}

func TestBlueGreenActiveAttemptKeepsRunningAfterAllowIsCleared(t *testing.T) {
	source, target := "17", "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	phase := string(mvutypes.Upgrading)
	entries := []platformv1alpha1.PostgresMajorUpgradeStatus{{
		Phase: &phase, Strategy: &strategy, SourcePgVersion: &source, TargetPgVersion: &target,
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
			AttemptID: "attempt-1", Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue"}},
		},
	}}
	spec := &platformv1alpha1.PostgresClusterSpec{
		PostgresVersion: new(target),
		PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
			Allow: new(false), Strategy: &strategy,
		},
	}
	intent, enabled, err := MajorUpgradeInputFromParts(spec, entries, nil, source)
	require.NoError(t, err)
	require.True(t, enabled, "the consumed gate must not suspend source and candidate checks")
	assert.Equal(t, "attempt-1", intent.AttemptID)
	assert.False(t, intent.RequiresBlueGreenRearm)
}

func TestMajorUpgradeStateStoreReadReturnsBlueGreenRearmWithoutWritingStatus(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	cancelled := string(mvutypes.Cancelled)
	store := &recordingStateStore{fakeStateStore: fakeStateStore{
		spec: &platformv1alpha1.PostgresClusterSpec{
			PostgresVersion: new(target),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow:    new(false),
				Strategy: &strategy,
			},
		},
		sourcePgVersion: source,
		entries: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &cancelled,
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
				AttemptID: "attempt-1",
				Cleanup:   &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned},
			},
		}},
	}}

	intent, enabled, err := NewMajorUpgradeStateStore(store).ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.True(t, intent.RequiresBlueGreenRearm)
	assert.Equal(t, "attempt-1", intent.AttemptID)
	assert.Empty(t, store.saved)

	require.NoError(t, NewMajorUpgradeStateStore(store).SaveBlueGreenRearm(t.Context(), intent))
	require.Len(t, store.saved, 1)
	require.NotNil(t, store.saved[0].BlueGreen.RearmedAt)
}

func TestStateWithProgressAppendsNewBlueGreenAttemptHistory(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	priorPhase := string(mvutypes.Cancelled)
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		AttemptID:       "attempt-2",
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &priorPhase,
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
				AttemptID: "attempt-1",
				RearmedAt: &metav1.Time{},
				Cleanup:   &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned},
			},
		}},
	}

	next := stateWithProgress(intent, mvutypes.Progress{
		Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight)},
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
			AttemptID: "attempt-2",
		},
	}, nil)

	require.Len(t, next, 2)
	assert.Equal(t, "attempt-1", next[0].BlueGreen.AttemptID)
	assert.Equal(t, platformv1alpha1.BlueGreenCleanupStateCleaned, next[0].BlueGreen.Cleanup.State)
	assert.Equal(t, "attempt-2", next[1].BlueGreen.AttemptID)
}

func TestStateWithProgressDeepCopiesPreservedBlueGreenStatus(t *testing.T) {
	source := "17"
	target := "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	persisted := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
		AttemptID: "attempt-1",
		Blue:      &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue"}},
	}
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		AttemptID:       "attempt-1",
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			BlueGreen:       persisted,
		}},
	}

	next := stateWithProgress(intent, mvutypes.Progress{
		Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight)},
	}, nil)
	next[0].BlueGreen.Blue.Ref.Name = "mutated"
	assert.Equal(t, "blue", intent.State[0].BlueGreen.Blue.Ref.Name)
}

func TestCompactBlueGreenHistoryRetainsTenCleanedSummariesAndArtifacts(t *testing.T) {
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	entries := make([]platformv1alpha1.PostgresMajorUpgradeStatus, 0, 12)
	for i := range 11 {
		attemptID := fmt.Sprintf("cleaned-%d", i)
		entries = append(entries, platformv1alpha1.PostgresMajorUpgradeStatus{
			Strategy: &strategy,
			BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
				AttemptID: attemptID,
				CommitReceipt: &platformv1alpha1.BlueGreenCommitReceiptStatus{
					Sequence: int64(i + 1),
				},
				Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned},
			},
		})
	}
	entries = append(entries, platformv1alpha1.PostgresMajorUpgradeStatus{
		Strategy: &strategy,
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
			AttemptID:     "retained-artifacts",
			CommitReceipt: &platformv1alpha1.BlueGreenCommitReceiptStatus{Sequence: 99},
			Cleanup:       &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateRetained},
		},
	})

	compacted := compactBlueGreenHistory(entries)
	require.Len(t, compacted, 11)
	assert.Equal(t, "cleaned-1", compacted[0].BlueGreen.AttemptID)
	assert.Nil(t, compacted[0].BlueGreen.CommitReceipt, "cleaned history must be a compacted summary")
	assert.True(t, compacted[0].BlueGreen.HistoryCompacted, "cleaned summary must carry an explicit marker")
	assert.Equal(t, platformv1alpha1.BlueGreenCleanupStateCleaned, compacted[0].BlueGreen.Cleanup.State)
	assert.Equal(t, "retained-artifacts", compacted[len(compacted)-1].BlueGreen.AttemptID)
	assert.False(t, compacted[len(compacted)-1].BlueGreen.HistoryCompacted, "retained artifacts must keep detailed history")
	assert.NotNil(t, compacted[len(compacted)-1].BlueGreen.CommitReceipt, "attempts with retained artifacts must not be compacted")
	assert.True(t, compactBlueGreenHistory(compacted)[0].BlueGreen.HistoryCompacted, "repeated compaction must keep the marker")
}

func TestMajorUpgradeInputSkipsUnavailableBlueGreenSourceHistory(t *testing.T) {
	blueGreen := mvutypes.MajorUpgradeFlowBlueGreen
	pgUpgrade := mvutypes.MajorUpgradeFlowPgUpgrade
	failed := string(mvutypes.Failed)
	completed := string(mvutypes.Completed)
	source15 := "15"
	target16 := "16"
	target17 := "17"
	spec := &platformv1alpha1.PostgresClusterSpec{
		PostgresVersion: new(target17),
		PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{
			Allow:    new(true),
			Strategy: &pgUpgrade,
		},
	}
	entries := []platformv1alpha1.PostgresMajorUpgradeStatus{
		{
			Phase:           &failed,
			Strategy:        &blueGreen,
			SourcePgVersion: &source15,
			TargetPgVersion: &target16,
			BlueGreen:       &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "unavailable"},
			Conditions: []metav1.Condition{{
				Type:   mvutypes.ConditionMajorUpgradeTerminalFailure,
				Status: metav1.ConditionTrue,
				Reason: mvutypes.ReasonBlueGreenStrategyUnavailable,
			}},
		},
		{
			Phase:           &completed,
			Strategy:        &pgUpgrade,
			SourcePgVersion: &source15,
			TargetPgVersion: &target16,
		},
	}

	intent, enabled, err := MajorUpgradeInputFromParts(spec, entries, nil, target16)
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, target16, intent.SourcePgVersion)
	assert.Equal(t, target17, intent.TargetPgVersion)
}

func TestBlueGreenAttemptIDBlocksNewFamilyWhilePriorAttemptIsActive(t *testing.T) {
	blueGreen := mvutypes.MajorUpgradeFlowBlueGreen
	source15 := "15"
	target16 := "16"
	source16 := "16"
	target17 := "17"
	intent := mvutypes.Intent{
		Strategy:        blueGreen,
		SourcePgVersion: source16,
		TargetPgVersion: target17,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Strategy:        &blueGreen,
			SourcePgVersion: &source15,
			TargetPgVersion: &target16,
			BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
				AttemptID: "retained-15-to-16",
				Blue:      &platformv1alpha1.BlueGreenEnvironmentStatus{},
				Cleanup:   &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateRetained},
			},
		}},
	}

	attemptID, canStart := blueGreenAttemptID(intent)
	assert.False(t, canStart)
	assert.Empty(t, attemptID)
}

func TestBlueGreenAttemptIDRetainsTerminalPreflightAttempt(t *testing.T) {
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	source := "16"
	target := "17"
	failed := string(mvutypes.Failed)
	intent := mvutypes.Intent{
		Strategy:        strategy,
		SourcePgVersion: source,
		TargetPgVersion: target,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{{
			Phase:           &failed,
			Strategy:        &strategy,
			SourcePgVersion: &source,
			TargetPgVersion: &target,
			BlueGreen:       &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-1"},
		}},
	}

	attemptID, canStart := blueGreenAttemptID(intent)
	assert.True(t, canStart)
	assert.Equal(t, "attempt-1", attemptID)
}

type fakeStateStore struct {
	spec            *platformv1alpha1.PostgresClusterSpec
	annotations     map[string]string
	entries         []platformv1alpha1.PostgresMajorUpgradeStatus
	sourcePgVersion string
	specErr         error
	statusErr       error
	sourceErr       error
}

type recordingStateStore struct {
	fakeStateStore
	saved []platformv1alpha1.PostgresMajorUpgradeStatus
}

func (s *recordingStateStore) UpdateMajorUpgradeStatus(_ context.Context, update func([]platformv1alpha1.PostgresMajorUpgradeStatus, map[string]string) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error)) error {
	entries, err := update(s.entries, s.annotations)
	if err != nil {
		return err
	}
	s.saved = entries
	return s.statusErr
}

func (f fakeStateStore) GetSpecificationWithAnnotations(context.Context) (*platformv1alpha1.PostgresClusterSpec, map[string]string, error) {
	if f.specErr != nil {
		return nil, nil, f.specErr
	}
	if f.spec != nil {
		return f.spec, f.annotations, nil
	}
	return &platformv1alpha1.PostgresClusterSpec{}, f.annotations, nil
}

func (fakeStateStore) GetReadyToStart(context.Context) (bool, error) { return true, nil }

func (fakeStateStore) GetGeneration(context.Context) (int64, error) { return 1, nil }

func (f fakeStateStore) GetMajorUpgradeStatus(context.Context) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error) {
	return f.entries, f.statusErr
}

func (f fakeStateStore) UpdateMajorUpgradeStatus(_ context.Context, update func([]platformv1alpha1.PostgresMajorUpgradeStatus, map[string]string) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error)) error {
	if f.statusErr != nil {
		return f.statusErr
	}
	_, err := update(f.entries, f.annotations)
	return err
}

func (f fakeStateStore) GetSourcePgVersion(context.Context) (string, error) {
	if f.sourceErr != nil {
		return "", f.sourceErr
	}
	return f.sourcePgVersion, f.statusErr
}

func TestConsumedCutoverIntentSurvivesMissingSourceAndMutableInputs(t *testing.T) {
	now := metav1.Now()
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{SourcePgVersion: new("17"), TargetPgVersion: new("18"), Strategy: &strategy, Phase: new(string(mvutypes.SwitchingOver)), BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt", Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{}, Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{Sequence: 1, StartedAt: &now}}}
	store := fakeStateStore{spec: &platformv1alpha1.PostgresClusterSpec{PostgresVersion: new("19")}, entries: []platformv1alpha1.PostgresMajorUpgradeStatus{entry}, sourceErr: errors.New("old source no longer exists"), annotations: map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: "malformed"}}
	intent, enabled, err := NewMajorUpgradeStateStore(store).ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.Equal(t, "17", intent.SourcePgVersion)
	assert.Equal(t, "18", intent.TargetPgVersion)
	assert.Equal(t, strategy, intent.Strategy)
	assert.Equal(t, "attempt", intent.AttemptID)
	store.entries[0].BlueGreen.Switchover.SourceFenceRestoredAt = &now
	store.entries[0].Phase = new(string(mvutypes.Failed))
	store.spec.PostgresMajorUpgradeConfig = &platformv1alpha1.PostgresMajorUpgradeConfig{Allow: new(true), Strategy: &strategy}
	intent, enabled, err = NewMajorUpgradeStateStore(store).ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.True(t, mvutypes.RestoredPublisherDiagnosisPending(mvutypes.LatestAttempt(intent.State).BlueGreen))
	assert.Nil(t, intent.RetryRequestedAt)
	store.entries[0].BlueGreen.Conditions = []metav1.Condition{{Type: mvutypes.ConditionRestoredPublisherVerified, Status: metav1.ConditionTrue, LastTransitionTime: now}}
	store.spec.PostgresVersion = new("18")
	intent, enabled, err = NewMajorUpgradeStateStore(store).ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err, "a malformed retry must leave blue available for ordinary reconciliation")
	require.True(t, enabled)
	assert.Nil(t, intent.RetryRequestedAt)
}

func newTestClusterStateStore(t *testing.T, writer client.Client, key client.ObjectKey) *clusterk8s.ClusterStateStore {
	t.Helper()
	store, err := clusterk8s.NewClusterStateStoreWithReader(writer, writer, key)
	require.NoError(t, err)
	return store
}

func progressError(_ mvutypes.Progress, err error) error { return err }

func TestDurableResumeDoesNotModifySpecOrAnnotations(t *testing.T) {
	now := metav1.Now()
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen), SourcePgVersion: new("17"), TargetPgVersion: new("18"), BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt", Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{StartedAt: &now, LatchedTimeout: &metav1.Duration{Duration: time.Minute}}}}
	for _, config := range []*platformv1alpha1.PostgresMajorUpgradeConfig{nil, {Allow: new(false), Strategy: new(mvutypes.MajorUpgradeFlowPgUpgrade)}} {
		spec := &platformv1alpha1.PostgresClusterSpec{PostgresVersion: new("19"), PostgresMajorUpgradeConfig: config}
		before := spec.DeepCopy()
		annotations := map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: "malformed", "unrelated": "kept"}
		store := fakeStateStore{spec: spec, entries: []platformv1alpha1.PostgresMajorUpgradeStatus{entry}, annotations: annotations, sourceErr: errors.New("source absent")}
		got, enabled, err := NewMajorUpgradeStateStore(store).ReadMajorUpgradeIntent(t.Context())
		require.NoError(t, err)
		require.True(t, enabled)
		assert.Equal(t, "18", got.TargetPgVersion)
		assert.Equal(t, before, spec)
		assert.Equal(t, "malformed", annotations[mvutypes.AnnotationMajorUpgradeRetryAt])
		assert.Equal(t, "kept", annotations["unrelated"])
		broken := entry.DeepCopy()
		broken.TargetPgVersion = nil
		store.entries = []platformv1alpha1.PostgresMajorUpgradeStatus{*broken}
		_, _, err = NewMajorUpgradeStateStore(store).ReadMajorUpgradeIntent(t.Context())
		assert.ErrorIs(t, err, mvutypes.ErrInvalidUpgradeIntent)
	}
}

func TestRearmUsesCurrentCASHistory(t *testing.T) {
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen), SourcePgVersion: new("17"), TargetPgVersion: new("18"), BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "old", Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned}}}
	intent := mvutypes.Intent{Strategy: mvutypes.MajorUpgradeFlowBlueGreen, SourcePgVersion: "17", TargetPgVersion: "18", AttemptID: "old", RequiresBlueGreenRearm: true, State: []platformv1alpha1.PostgresMajorUpgradeStatus{entry}}
	newer := entry.DeepCopy()
	newer.BlueGreen.AttemptID = "newer"
	store := &recordingStateStore{fakeStateStore: fakeStateStore{entries: []platformv1alpha1.PostgresMajorUpgradeStatus{entry, *newer}}}
	err := NewMajorUpgradeStateStore(store).SaveBlueGreenRearm(t.Context(), intent)
	require.ErrorContains(t, err, "no longer current")
	assert.Empty(t, store.saved)
}

func TestRetainedCancelledAttemptBlocksANewAttempt(t *testing.T) {
	source, target := "17", "18"
	strategy := mvutypes.MajorUpgradeFlowBlueGreen
	entries := []platformv1alpha1.PostgresMajorUpgradeStatus{{
		Phase: new(string(mvutypes.Cancelled)), Strategy: &strategy, SourcePgVersion: &source, TargetPgVersion: &target,
		BlueGreen: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-1",
			Blue:  &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue"}},
			Green: &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "green"}}},
	}}
	for _, allow := range []bool{true, false} {
		spec := &platformv1alpha1.PostgresClusterSpec{PostgresVersion: new(target),
			PostgresMajorUpgradeConfig: &platformv1alpha1.PostgresMajorUpgradeConfig{Allow: new(allow), Strategy: &strategy}}
		intent, enabled, err := MajorUpgradeInputFromParts(spec, entries, nil, source)
		require.NoError(t, err)
		require.True(t, enabled)
		assert.Equal(t, "attempt-1", intent.AttemptID, "the retained attempt keeps its identity until cleanup")
		assert.False(t, intent.RequiresBlueGreenRearm, "re-arming requires a cleaned attempt")
	}
}

func TestCancellationSavedConditionsReplaceFailedAttemptWithoutRetry(t *testing.T) {
	c, parent, store := initialAttemptStoreFixture(t)
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	bg := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt"}
	parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen), SourcePgVersion: new("17"), TargetPgVersion: new("18"), Phase: new(string(mvutypes.Failed)), BlueGreen: bg,
		Conditions: []metav1.Condition{{Type: mvutypes.ConditionMajorUpgradeTerminalFailure, Status: metav1.ConditionTrue, Reason: "Failed", LastTransitionTime: now}, {Type: mvutypes.ConditionMajorUpgradeProgressing, Status: metav1.ConditionTrue, Reason: "Upgrading", LastTransitionTime: now}},
	}}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	intent, enabled, err := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	assert.Nil(t, intent.RetryRequestedAt)
	bg.Gates = &platformv1alpha1.BlueGreenGateStatus{Cancellation: &platformv1alpha1.BlueGreenCancellationStatus{RequestedAt: &now}}
	for _, stage := range []struct {
		phase, reason string
		retry         bool
		condition     string
		status        metav1.ConditionStatus
	}{
		{string(mvutypes.Cancelling), mvutypes.ReasonCancellationInProgress, true, mvutypes.ConditionMajorUpgradeProgressing, metav1.ConditionTrue},
		{string(mvutypes.Cancelling), mvutypes.ReasonCancellationBlocked, true, mvutypes.ConditionMajorUpgradeRetryableFailure, metav1.ConditionTrue},
		{string(mvutypes.Cancelled), mvutypes.ReasonCancelled, false, mvutypes.ConditionMajorUpgradeProgressing, metav1.ConditionFalse},
	} {
		if stage.phase == string(mvutypes.Cancelled) {
			bg.Gates.Cancellation.CompletedAt = &now
		}
		_, err := store.SaveMajorUpgradeProgress(t.Context(), intent, mvutypes.Progress{BlueGreen: bg, Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: stage.phase, Reason: stage.reason, Retry: stage.retry}})
		require.NoError(t, err)
		fresh := new(platformv1alpha1.PostgresCluster)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
		conditions := fresh.Status.PostgresMajorUpgradeStatus[0].Conditions
		assert.Nil(t, meta.FindStatusCondition(conditions, mvutypes.ConditionMajorUpgradeTerminalFailure))
		condition := meta.FindStatusCondition(conditions, stage.condition)
		require.NotNil(t, condition)
		assert.Equal(t, stage.status, condition.Status)
		assert.Equal(t, stage.reason, condition.Reason)
		if stage.condition != mvutypes.ConditionMajorUpgradeRetryableFailure {
			assert.Nil(t, meta.FindStatusCondition(conditions, mvutypes.ConditionMajorUpgradeRetryableFailure))
		}
		intent.State = fresh.Status.PostgresMajorUpgradeStatus
	}
}

func TestRetriedFailureNeedsANewerRetryTimestamp(t *testing.T) {
	failedAt := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	retryAt := metav1.NewTime(failedAt.Add(time.Minute))
	strategy := mvutypes.MajorUpgradeFlowPgUpgrade
	entry := platformv1alpha1.PostgresMajorUpgradeStatus{Strategy: &strategy, SourcePgVersion: ptr.To("17"), TargetPgVersion: ptr.To("18"),
		Phase:      ptr.To(string(mvutypes.Failed)),
		Conditions: []metav1.Condition{{Type: mvutypes.ConditionMajorUpgradeTerminalFailure, Status: metav1.ConditionTrue, Reason: mvutypes.ReasonUpgradeFlowFailed, LastTransitionTime: failedAt}}}
	intent := mvutypes.Intent{Strategy: strategy, SourcePgVersion: "17", TargetPgVersion: "18", RetryRequestedAt: &retryAt,
		State: []platformv1alpha1.PostgresMajorUpgradeStatus{entry}}
	require.True(t, mvutypes.RetryRequestedAfterTerminalFailure(&retryAt, entry))

	report := mvutypes.ReportFromError(mvutypes.ErrUpgradeFlowFailed)
	next := stateWithProgress(intent, mvutypes.Progress{Report: report}, nil)
	require.Len(t, next, 1)
	assert.Equal(t, string(mvutypes.Failed), *next[0].Phase)
	assert.False(t, mvutypes.RetryRequestedAfterTerminalFailure(&retryAt, next[0]), "one timestamp authorizes at most one retry")
	assert.True(t, mvutypes.RetryRequestedAfterTerminalFailure(new(metav1.NewTime(time.Now().Add(time.Hour))), next[0]))
}

func TestRetryConsumptionSurvivesClockSkewAndStatusReload(t *testing.T) {
	for _, strategy := range []string{mvutypes.MajorUpgradeFlowPgUpgrade, mvutypes.MajorUpgradeFlowBlueGreen} {
		for _, progressFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/progress=%t", strategy, progressFirst), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c, parent, store := initialAttemptStoreFixture(t)
					parent.Spec.PostgresMajorUpgradeConfig.Strategy = &strategy
					retryAt := time.Now().UTC().Add(5 * time.Second)
					parent.Annotations = map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: retryAt.Format(time.RFC3339Nano)}
					require.NoError(t, c.Update(t.Context(), parent))
					entry := platformv1alpha1.PostgresMajorUpgradeStatus{Strategy: &strategy, SourcePgVersion: new("17"), TargetPgVersion: new("18"), Phase: new(string(mvutypes.Failed)),
						Conditions: []metav1.Condition{{Type: mvutypes.ConditionMajorUpgradeTerminalFailure, Status: metav1.ConditionTrue, Reason: mvutypes.ReasonUpgradeFlowFailed, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute))}}}
					if strategy == mvutypes.MajorUpgradeFlowBlueGreen {
						entry.BlueGreen = &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt"}
					}
					parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{entry}
					require.NoError(t, c.Status().Update(t.Context(), parent))
					for request := range 2 {
						intent, enabled, err := store.ReadMajorUpgradeIntent(t.Context())
						require.NoError(t, err)
						require.True(t, enabled)
						useCase := majorupgrade.NewMajorUpgradeUseCase(store, nil, nil, nil, nil, nil, nil)
						scheduled, err := useCase.Schedule(t.Context())
						require.NoError(t, err)
						require.True(t, scheduled, "a newer retry value must authorize one retry")
						if progressFirst {
							require.NoError(t, progressError(store.SaveMajorUpgradeProgress(t.Context(), intent, mvutypes.Progress{Report: reconciliationtypes.Report{Name: mvutypes.UseCaseName, Phase: string(mvutypes.Preflight), Reason: mvutypes.ReasonUpgradeFlowPending, Retry: true}})))
							intent, _, err = store.ReadMajorUpgradeIntent(t.Context())
							require.NoError(t, err)
						}
						failure := mvutypes.Progress{Report: mvutypes.ReportFromError(mvutypes.ErrUpgradeFlowFailed)}
						for range 3 {
							require.NoError(t, progressError(store.SaveMajorUpgradeProgress(t.Context(), intent, failure)))
							store = NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, client.ObjectKeyFromObject(parent)))
							intent, _, err = store.ReadMajorUpgradeIntent(t.Context())
							require.NoError(t, err)
							useCase = majorupgrade.NewMajorUpgradeUseCase(store, nil, nil, nil, nil, nil, nil)
							scheduled, err = useCase.Schedule(t.Context())
							require.NoError(t, err)
							require.False(t, scheduled, "an unchanged future timestamp must not authorize another retry after status reload")
						}
						if request == 0 {
							require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
							// A newer value in the same second must survive status serialization too.
							retryAt = retryAt.Add(time.Nanosecond)
							parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = retryAt.Format(time.RFC3339Nano)
							require.NoError(t, c.Update(t.Context(), parent))
						}
					}
				})
			})
		}
	}
}
