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
	"errors"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	reconciliationtypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/reconciliation"
	majorupgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case"
	backuptypes "github.com/splunk/splunk-operator/pkg/postgresql/shared/types/backup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const diagnosticSecret = "postgres://private:credential@backend/?signature=secret"

func TestPrerequisiteStatusNamesTheBlockingObject(t *testing.T) {
	for _, test := range []struct{ name, object, action string }{
		{"unmanaged database", "unmanaged", "PostgresDatabase"},
		{"replica identity", `"Odd schema"."Order items"`, "REPLICA IDENTITY"},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := &cutoverSQLTestConn{query: func(query string, _ []any) ([][]any, error) {
				switch query {
				case sourceDatabasesSQL:
					return [][]any{{"unmanaged"}}, nil
				default:
					return [][]any{{"relation without replica identity: " + test.object}}, nil
				}
			}}
			var err error
			if test.name == "unmanaged database" {
				err = checkSourceDatabases(t.Context(), conn, nil)
			} else {
				err = (&postgresSourcePreflight{}).checkDatabaseObjects(t.Context(), conn, nil, "orders", "attempt")
			}
			require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
			report := mvutypes.ReportFromError(errors.Join(err, errors.New(diagnosticSecret)))
			assert.Equal(t, "SourcePrerequisiteFailed", report.Reason)
			assert.Contains(t, report.Message, test.object)
			assert.NotContains(t, err.Error(), mvutypes.AnnotationMajorUpgradeRetryAt)
			assert.NotContains(t, report.Message, diagnosticSecret)
			assert.Empty(t, conn.execs, "a diagnostic must never repair schema or change source data")

			for _, stage := range []string{"unclaimed", "claimed", "rebuild", "already rebuild"} {
				t.Run(stage, func(t *testing.T) { assertPrerequisiteStatusRecovery(t, err, test.object, test.action, stage) })
			}
		})
	}
}

func assertPrerequisiteStatusRecovery(t *testing.T, err error, object, action, stage string) {
	t.Helper()
	report := mvutypes.ReportFromError(errors.Join(err, errors.New(diagnosticSecret)))
	c, parent, store := initialAttemptStoreFixture(t)
	intent, _, readErr := store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, readErr)
	bg := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: intent.AttemptID}
	if stage == "already rebuild" {
		bg.RebuildRequired = new("frozen inventory changed")
	}
	if stage != "unclaimed" {
		bg.Blue = &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: parent.Name, Namespace: parent.Namespace, UID: "blue-uid"}}
	}
	_, saveErr := store.SaveMajorUpgradeProgress(t.Context(), intent, mvutypes.Progress{BlueGreen: bg})
	require.NoError(t, saveErr)
	intent, _, readErr = store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, readErr)
	progress := mvutypes.Progress{Report: report}
	if stage == "rebuild" {
		invalid := mvutypes.AsCandidateInvalid(errors.Join(err, errors.New(diagnosticSecret)))
		progress.BlueGreen = intent.State[0].BlueGreen.DeepCopy()
		require.True(t, mvutypes.MarkBlueGreenRebuildRequired(progress.BlueGreen, invalid))
		assert.NotContains(t, *progress.BlueGreen.RebuildRequired, mvutypes.AnnotationMajorUpgradeRetryAt)
		progress.Report = mvutypes.ReportFromError(invalid)
	}
	_, saveErr = store.SaveMajorUpgradeProgress(t.Context(), intent, progress)
	require.NoError(t, saveErr)
	// Reconstruct the store: guidance must survive a restart.
	store = NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, client.ObjectKeyFromObject(parent)))
	intent, _, readErr = store.ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, readErr)
	failure := meta.FindStatusCondition(intent.State[0].Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure)
	require.NotNil(t, failure)
	assert.Contains(t, failure.Message, object)
	assert.NotContains(t, failure.Message, diagnosticSecret)
	wantsRetry := stage == "unclaimed" || stage == "claimed"
	if !wantsRetry {
		assert.Contains(t, failure.Message, "Cancel")
		assert.NotContains(t, failure.Message, mvutypes.AnnotationMajorUpgradeRetryAt)
		assert.Equal(t, mvutypes.ReasonCandidateRebuildRequired, failure.Reason)
	} else {
		assert.Contains(t, failure.Message, mvutypes.AnnotationMajorUpgradeRetryAt)
		gate := meta.FindStatusCondition(intent.State[0].BlueGreen.Conditions, mvutypes.ConditionRetryAvailable)
		require.NotNil(t, gate)
		assert.Equal(t, failure.Message, gate.Message, "retry guidance must match the persisted failure")
		retry := metav1.NewTime(failure.LastTransitionTime.Add(time.Minute))
		assert.True(t, mvutypes.BlueGreenRetryAuthorized(&retry, intent.State[0]))
	}
	if stage == "claimed" {
		assert.Contains(t, failure.Message, "unchanged frozen inputs")
		assert.Contains(t, failure.Message, "Cancel")
	}
	if stage == "unclaimed" {
		assert.Contains(t, failure.Message, action)
	}
	assert.Equal(t, wantsRetry, meta.IsStatusConditionTrue(intent.State[0].BlueGreen.Conditions, mvutypes.ConditionRetryAvailable))
}

type diagnosticEvents struct{ messages []string }

func (e *diagnosticEvents) EmitNormalEvent(_ client.Object, _, message string) {
	e.messages = append(e.messages, message)
}
func (e *diagnosticEvents) EmitWarningEvent(_ client.Object, _, message string) {
	e.messages = append(e.messages, message)
}

func TestSourceBackupFailureSurvivesRestartAndRequiresDeletion(t *testing.T) {
	c, parent, _ := initialAttemptStoreFixture(t)
	require.NoError(t, corev1.AddToScheme(c.Scheme()))
	credentials := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "backup-credentials", Namespace: parent.Namespace}, Data: map[string][]byte{"password": []byte(diagnosticSecret)}}
	require.NoError(t, c.Create(t.Context(), credentials))
	key := client.ObjectKeyFromObject(parent)
	events := &diagnosticEvents{}
	// Reconstruct the use case and both adapters on every reconcile.
	reconcile := func() (bool, reconciliationtypes.Report, error) {
		store := NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, key))
		backup := NewRollbackCapabilityAdapter(c, c.Scheme(), key, backuptypes.BackupMethodVolumeSnapshot, "")
		uc := majorupgrade.NewMajorUpgradeUseCase(store, backup, nil, NewUpgradeNotifier(events, parent), nil, nil, nil)
		require.NoError(t, uc.Prerequisites(t.Context()))
		scheduled, err := uc.Schedule(t.Context())
		require.NoError(t, err)
		if !scheduled {
			return false, reconciliationtypes.Report{}, nil
		}
		report, err := uc.Act(t.Context())
		return true, report, err
	}
	_, report, err := reconcile()
	require.NoError(t, err)
	require.Equal(t, string(mvutypes.Scheduled), report.Phase)
	require.NoError(t, c.Get(t.Context(), key, parent))
	intent, _, err := NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, key)).ReadMajorUpgradeIntent(t.Context())
	require.NoError(t, err)
	failed := &cnpgv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: parent.Name + "-" + mvutypes.PreUpgradeBackupName(intent), Namespace: parent.Namespace, UID: "failed-source", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, platformv1alpha1.GroupVersion.WithKind("PostgresCluster"))}},
		Spec:   cnpgv1.BackupSpec{Cluster: cnpgv1.LocalObjectReference{Name: parent.Name}, Method: cnpgv1.BackupMethodVolumeSnapshot, Target: "prefer-standby"},
		Status: cnpgv1.BackupStatus{Phase: cnpgv1.BackupPhaseFailed, Error: diagnosticSecret}}
	require.NoError(t, c.Create(t.Context(), failed))
	_, report, err = reconcile()
	require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
	assert.Equal(t, mvutypes.ReasonSourceBackupFailed, report.Reason)
	require.NoError(t, c.Get(t.Context(), key, parent))
	entry := parent.Status.PostgresMajorUpgradeStatus[0]
	failure := meta.FindStatusCondition(entry.Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure)
	require.NotNil(t, failure)
	assert.Equal(t, report.Message, failure.Message)
	assert.Contains(t, report.Message, parent.Namespace+"/"+failed.Name)
	assert.Contains(t, report.Message, mvutypes.AnnotationMajorUpgradeRetryAt)
	gate := meta.FindStatusCondition(entry.BlueGreen.Conditions, mvutypes.ConditionRetryAvailable)
	require.NotNil(t, gate)
	assert.Equal(t, metav1.ConditionTrue, gate.Status)
	assert.Equal(t, mvutypes.ReasonSourceBackupFailed, gate.Reason)
	assert.Contains(t, gate.Message, failed.Name)
	assert.Contains(t, gate.Message, "delete")
	for _, message := range events.messages {
		assert.NotContains(t, message, diagnosticSecret)
	}
	// A repaired dependency does not reset the immutable failed CNPG request.
	credentials.Data["password"] = []byte("repaired")
	require.NoError(t, c.Update(t.Context(), credentials))
	blue := &cnpgv1.Cluster{}
	require.NoError(t, c.Get(t.Context(), key, blue))
	blue.Status.TargetPrimary = blue.Status.CurrentPrimary
	require.NoError(t, c.Status().Update(t.Context(), blue))
	scheduled, _, err := reconcile()
	require.NoError(t, err)
	assert.False(t, scheduled)
	retryAt := time.Now().Add(time.Minute).UTC()
	requestRetry := func() {
		require.NoError(t, c.Get(t.Context(), key, parent))
		parent.Annotations = map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: retryAt.Format(time.RFC3339Nano)}
		require.NoError(t, c.Update(t.Context(), parent))
		retryAt = retryAt.Add(time.Minute)
	}
	requestRetry()
	_, _, err = reconcile()
	require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed, "retry alone cannot reset a failed request")
	observed := &cnpgv1.Backup{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(failed), observed))
	assert.Equal(t, failed, observed, "the immutable failed request must remain unchanged")
	scheduled, _, err = reconcile()
	require.NoError(t, err)
	assert.False(t, scheduled, "a consumed retry cannot be reused")
	require.NoError(t, c.Delete(t.Context(), observed))
	requestRetry()
	// Simulate a crash after request creation, before saving progress.
	backup := NewRollbackCapabilityAdapter(c, c.Scheme(), key, backuptypes.BackupMethodVolumeSnapshot, "")
	_, err = backup.CreateBackup(t.Context(), intent, mvutypes.PreUpgradeBackupName)
	require.ErrorIs(t, err, mvutypes.ErrBackupStatusMissing)
	for range 2 { // Both the restart and repeated observation must use one request.
		_, report, err = reconcile()
		require.NoError(t, err)
		assert.Equal(t, string(mvutypes.PreUpgradeBackup), report.Phase)
		backups := &cnpgv1.BackupList{}
		require.NoError(t, c.List(t.Context(), backups))
		require.Len(t, backups.Items, 1)
		assert.Equal(t, failed.Name, backups.Items[0].Name)
		assert.NotEqual(t, failed.UID, backups.Items[0].UID)
		assert.Empty(t, backups.Items[0].Status.Phase)
	}
}

func TestPrerequisiteDiagnosticReadFailureDoesNotPermitPreparation(t *testing.T) {
	conn := &cutoverSQLTestConn{query: func(string, []any) ([][]any, error) { return nil, errors.New(diagnosticSecret) }}
	err := (&postgresSourcePreflight{}).checkDatabaseObjects(t.Context(), conn, nil, "orders", "attempt")
	require.Error(t, err, "an unavailable inventory must not make the source eligible")
	assert.NotContains(t, mvutypes.ReportFromError(err).Message, diagnosticSecret)
	assert.Empty(t, conn.execs)
}

func TestSourceBackupDeletionGuidanceRequiresExactRequest(t *testing.T) {
	for _, mismatch := range []string{"foreign owner", "source cluster", "backup method", "backup target", "plugin name", "plugin parameters", "snapshot options", "matching plugin"} {
		t.Run(mismatch, func(t *testing.T) {
			c, parent, store := initialAttemptStoreFixture(t)
			key := client.ObjectKeyFromObject(parent)
			blue := &cnpgv1.Cluster{}
			require.NoError(t, c.Get(t.Context(), key, blue))
			blue.Status.TargetPrimary = blue.Status.CurrentPrimary
			require.NoError(t, c.Status().Update(t.Context(), blue))
			intent, _, err := store.ReadMajorUpgradeIntent(t.Context())
			require.NoError(t, err)
			foreign := &cnpgv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: parent.Name + "-" + mvutypes.PreUpgradeBackupName(intent), Namespace: parent.Namespace, UID: "foreign", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, platformv1alpha1.GroupVersion.WithKind("PostgresCluster"))}},
				Spec: cnpgv1.BackupSpec{Cluster: cnpgv1.LocalObjectReference{Name: parent.Name}, Method: cnpgv1.BackupMethodVolumeSnapshot, Target: "prefer-standby"}, Status: cnpgv1.BackupStatus{Phase: cnpgv1.BackupPhaseFailed}}
			method, plugin := backuptypes.BackupMethodVolumeSnapshot, ""
			switch mismatch {
			case "foreign owner":
				foreign.OwnerReferences = nil
			case "source cluster":
				foreign.Spec.Cluster.Name = "another-cluster"
			case "backup method":
				foreign.Spec.Method = cnpgv1.BackupMethodPlugin
			case "backup target":
				foreign.Spec.Target = "primary"
			case "plugin name", "plugin parameters":
				method, plugin = backuptypes.BackupMethodPlugin, "expected.plugin"
				foreign.Spec.Method = cnpgv1.BackupMethodPlugin
				foreign.Spec.PluginConfiguration = &cnpgv1.BackupPluginConfiguration{Name: "another.plugin"}
				if mismatch == "plugin parameters" {
					foreign.Spec.PluginConfiguration = &cnpgv1.BackupPluginConfiguration{Name: plugin, Parameters: map[string]string{"unexpected": "value"}}
				}
			case "snapshot options":
				foreign.Spec.Online = new(false)
			case "matching plugin":
				method, plugin = backuptypes.BackupMethodPlugin, "expected.plugin"
				foreign.Spec.Method = cnpgv1.BackupMethodPlugin
				foreign.Spec.PluginConfiguration = &cnpgv1.BackupPluginConfiguration{Name: plugin}
			}
			require.NoError(t, c.Create(t.Context(), foreign))
			adapter := NewRollbackCapabilityAdapter(c, c.Scheme(), key, method, plugin)
			_, err = adapter.CreateBackup(t.Context(), intent, mvutypes.PreUpgradeBackupName)
			require.Error(t, err)
			report := mvutypes.ReportFromError(err)
			if mismatch == "matching plugin" {
				assert.Equal(t, mvutypes.ReasonSourceBackupFailed, report.Reason)
				assert.Contains(t, report.Message, "delete")
			} else {
				assert.NotEqual(t, mvutypes.ReasonSourceBackupFailed, report.Reason)
				assert.NotContains(t, report.Message, "delete")
			}
			observed := &cnpgv1.Backup{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(foreign), observed))
			assert.Equal(t, foreign, observed)
		})
	}
}
