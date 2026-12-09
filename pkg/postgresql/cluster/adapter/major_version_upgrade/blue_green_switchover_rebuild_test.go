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
	"strings"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestPrecommitIntegrityFailureRestoresBlueAndRequiresRebuild(t *testing.T) {
	f := newCutoverFixture(t)
	f.sql.parityErr = fmt.Errorf("%w: frozen catalog changed during cutover", mvutypes.ErrCandidateInvalid)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.SourceFenceRestoredAt != nil
	})

	status := f.status()
	require.NotNil(t, status.RebuildRequired)
	assert.Contains(t, *status.RebuildRequired, "frozen catalog changed during cutover")
	assert.Nil(t, status.CommitReceipt)
	assert.Contains(t, f.calls, "restore-blue", "classification must not skip pre-commit blue restoration")
	assert.NotContains(t, f.calls, "open-green")
}

func TestPrecommitControlDriftRequiresRebuild(t *testing.T) {
	for name, drifted := range map[string]func(string) bool{
		"role capabilities": func(sql string) bool { return sql == controlRoleSQL },
		"helper definition": func(sql string) bool { return sql == controlHelperProofSQL },
	} {
		t.Run(name, func(t *testing.T) {
			conn := &cutoverSQLTestConn{query: func(sql string, _ []any) ([][]any, error) {
				return [][]any{{!drifted(sql)}}, nil
			}}
			drift := verifyControlDatabase(t.Context(), conn, cutoverIdentity{Role: "control", AttemptID: "attempt"}, "postgres")
			require.ErrorIs(t, drift, mvutypes.ErrCandidateInvalid)

			f := newCutoverFixture(t)
			f.sql.parityErr = drift
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return bg.Switchover.SourceFenceRestoredAt != nil
			})
			require.NotNil(t, f.status().RebuildRequired)
			outcome, err := f.step()
			require.NoError(t, err)
			assert.Equal(t, mvutypes.ReasonCandidateRebuildRequired, outcome.Report.Reason)
		})
	}
}

func TestPrecommitReplacedOrReconfiguredGreenRequiresRebuild(t *testing.T) {
	for name, drift := range map[string]func(*cutoverFixture){
		"configuration": func(f *cutoverFixture) {
			green := &cnpgv1.Cluster{}
			require.NoError(t, f.runtime.reader.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "green"}, green))
			green.Spec.Instances = 5
			require.NoError(t, f.runtime.client.Update(t.Context(), green))
		},
		"replaced identity": func(f *cutoverFixture) {
			f.mutate(func(_ *platformv1alpha1.PostgresCluster, bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
				bg.Green.Ref.UID = "previous-green"
			})
		},
		"changed owner": func(f *cutoverFixture) {
			green := &cnpgv1.Cluster{}
			require.NoError(t, f.runtime.reader.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "green"}, green))
			green.OwnerReferences = nil
			require.NoError(t, f.runtime.client.Update(t.Context(), green))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCutoverFixture(t)
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return bg.Switchover.ControlIdentity != nil && bg.Switchover.ControlIdentity.PreparedAt != nil
			})
			drift(f)
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return bg.Switchover.SourceFenceRestoredAt != nil
			})
			require.NotNil(t, f.status().RebuildRequired)
			outcome, err := f.step()
			require.NoError(t, err)
			assert.Equal(t, mvutypes.ReasonCandidateRebuildRequired, outcome.Report.Reason)
		})
	}
}

func TestPrecommitSupportedObjectDriftRequiresRebuild(t *testing.T) {
	unloggedRows := func(sql string, _ []any) ([][]any, error) {
		switch {
		case sql == unsupportedDatabaseObjectsSQL:
			return [][]any{{false}}, nil
		case strings.Contains(sql, "relpersistence = 'u'"):
			return [][]any{{"public.scratch"}}, nil
		}
		return [][]any{{true}}, nil
	}
	transient := func(sql string, _ []any) ([][]any, error) {
		if strings.Contains(sql, "relpersistence = 'u'") {
			return nil, errors.New("connection reset")
		}
		return [][]any{{false}}, nil
	}
	check := func(query func(string, []any) ([][]any, error)) error {
		return (&postgresSwitchoverSQL{}).verifySupportedObjects(t.Context(), &cutoverSQLTestConn{query: query}, nil, declaredDatabase{name: "orders"}, cutoverIdentity{AttemptID: "attempt"}, sideGreen)
	}
	drift := check(unloggedRows)
	require.ErrorIs(t, drift, mvutypes.ErrCandidateInvalid, "a nonempty unlogged table appeared after preflight")
	require.False(t, mvutypes.IsTerminalFlowFailure(check(transient)), "query errors stay retryable")

	for name, cause := range map[string]error{"drift": drift, "transient": check(transient)} {
		t.Run(name, func(t *testing.T) {
			f := newCutoverFixture(t)
			f.sql.parityErr = cause
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return bg.Switchover.SourceFenceRestoredAt != nil
			})
			assert.Equal(t, name == "drift", f.status().RebuildRequired != nil)
		})
	}
}

func TestPrecommitOrdinaryFailureRemainsReusable(t *testing.T) {
	f := newCutoverFixture(t)
	f.sql.parityErr = errors.New("transient parity read failure")
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.SourceFenceRestoredAt != nil
	})
	assert.Nil(t, f.status().RebuildRequired)
}

func TestIntegrityFailureRacingCanonicalCommitIsNeverClassified(t *testing.T) {
	f := newCutoverFixture(t)
	// The canonical write lands, but its call reports an integrity failure
	// before status records a receipt. Only the canonical record knows.
	f.endpoints.commitErr = fmt.Errorf("%w: frozen catalog changed during cutover", mvutypes.ErrCandidateInvalid)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.EndpointPublicationEventRef != nil
	})
	status := f.status()
	assert.Nil(t, status.RebuildRequired, "a committed attempt fails forward and is never classified for rebuild")
	assert.NotContains(t, f.calls, "restore-blue")
}

func TestRestoredWindowReportMatchesRebuildClassification(t *testing.T) {
	now := metav1.Now()
	status := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{Sequence: 1, SourceFenceRestoredAt: &now}}
	assert.Equal(t, mvutypes.ReasonSourcePublisherPending, restoredWindowReport(status).Reason)
	status.Conditions = []metav1.Condition{{Type: mvutypes.ConditionRestoredPublisherVerified, Status: metav1.ConditionTrue, LastTransitionTime: now}}
	report := restoredWindowReport(status)
	assert.Equal(t, "SwitchoverFailed", report.Reason)
	assert.Contains(t, report.Message, "newer retry timestamp")

	status.Switchover.TimedOutAt = &now
	assert.Equal(t, "SwitchoverTimedOut", restoredWindowReport(status).Reason)

	status.RebuildRequired = new("frozen catalog changed during cutover")
	report = restoredWindowReport(status)
	assert.Equal(t, string(mvutypes.Failed), report.Phase)
	assert.Equal(t, mvutypes.ReasonCandidateRebuildRequired, report.Reason, "a rebuild must not be advertised as retryable")
	assert.NotContains(t, report.Message, "retry timestamp")
}

func TestControlledSourcePromotionRestoresBlueAndRequiresRebuild(t *testing.T) {
	f := newCutoverFixture(t)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.FenceVerifiedAt != nil
	})

	blue := new(cnpgv1.Cluster)
	require.NoError(t, f.runtime.reader.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "blue"}, blue))
	blue.Status.CurrentPrimary = "blue-2"
	blue.Status.TargetPrimary = "blue-2"
	blue.Status.TimelineID = 2
	blue.Status.InstancesReportedState = map[cnpgv1.PodName]cnpgv1.InstanceReportedState{
		"blue-1": {TimeLineID: 1},
		"blue-2": {IsPrimary: true, TimeLineID: 2},
	}
	require.NoError(t, f.runtime.client.Update(t.Context(), blue))

	_, err := f.step()
	require.NoError(t, err)
	status := f.status()
	require.NotNil(t, status.RebuildRequired, "a confirmed promotion invalidates this candidate even if parity would report success")
	assert.Contains(t, *status.RebuildRequired, "blue-1")
	assert.Contains(t, *status.RebuildRequired, "blue-2")
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.SourceFenceRestoredAt != nil
	})
	assert.Contains(t, f.calls, "restore-blue")
	assert.NotContains(t, f.calls, "open-green")
	assert.Zero(t, f.endpoints.commits)
	assert.Nil(t, f.status().CommitReceipt)
}

// reportTestPublisher models the CNPG status after reconciling the current primary.
func reportTestPublisher(source *cnpgv1.Cluster, primary string, timeline int) {
	source.Status.CurrentPrimary = primary
	source.Status.TargetPrimary = primary
	source.Status.TimelineID = timeline
	source.Status.InstancesReportedState = map[cnpgv1.PodName]cnpgv1.InstanceReportedState{
		cnpgv1.PodName(primary): {IsPrimary: true, TimeLineID: timeline},
	}
}

func TestUnresolvedPublisherKeepsTheExistingWindowUntilDeadline(t *testing.T) {
	f := newCutoverFixture(t)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.FenceVerifiedAt != nil
	})
	before := f.status().Switchover.DeepCopy()
	blue := new(cnpgv1.Cluster)
	require.NoError(t, f.runtime.reader.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "blue"}, blue))
	blue.Status.TargetPrimary = "blue-2"
	require.NoError(t, f.runtime.client.Update(t.Context(), blue))

	f.calls = nil
	outcome, err := f.step()
	require.NoError(t, err)
	require.Equal(t, mvutypes.ReasonSourcePublisherPending, outcome.Report.Reason)
	require.Equal(t, before, f.status().Switchover)
	require.Empty(t, f.calls)

	f.clock = before.DeadlineAt.Add(time.Second)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.SourceFenceRestoredAt != nil
	})
	require.NotNil(t, f.status().Switchover.TimedOutAt)
	require.Nil(t, f.status().RebuildRequired)
	require.Zero(t, f.endpoints.commits)
	assert.Contains(t, f.calls, "restore-blue", "source restoration must not wait for a publisher observation")
}

func TestRetryAfterRestorationRechecksPublisherBeforeFencing(t *testing.T) {
	f := timedOutFixture(t)
	before := f.status().Switchover.DeepCopy()
	blue := new(cnpgv1.Cluster)
	require.NoError(t, f.runtime.reader.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "blue"}, blue))
	reportTestPublisher(blue, "blue-2", 2)
	require.NoError(t, f.runtime.client.Update(t.Context(), blue))

	status := f.status()
	ready, err := f.runtime.RevalidateCandidate(t.Context(), mvutypes.Intent{AttemptID: status.AttemptID}, status)
	require.ErrorIs(t, err, mvutypes.ErrCandidateInvalid)
	assert.False(t, ready)
	assert.Equal(t, before, f.status().Switchover)
	assert.Empty(t, f.calls)
	assert.Zero(t, f.endpoints.commits)
}

func TestPublisherVerificationDistinguishesPendingFromLostBinding(t *testing.T) {
	for _, test := range []struct {
		name     string
		timeline *int
		change   func(*cnpgv1.ClusterStatus)
		want     error
	}{
		{name: "unchanged publisher", timeline: new(1)},
		{name: "missing binding", want: mvutypes.ErrCandidateInvalid},
		{name: "malformed binding", timeline: new(0), want: mvutypes.ErrCandidateInvalid},
		{name: "same primary on a new timeline", timeline: new(2), want: mvutypes.ErrCandidateInvalid},
		{name: "target primary differs", timeline: new(1), want: mvutypes.ErrSourcePublisherPending,
			change: func(s *cnpgv1.ClusterStatus) { s.TargetPrimary = "blue-2" }},
		{name: "timeline observation is stale", timeline: new(1), want: mvutypes.ErrSourcePublisherPending,
			change: func(s *cnpgv1.ClusterStatus) { s.TimelineID++ }},
		{name: "no reported primary", timeline: new(1), want: mvutypes.ErrSourcePublisherPending,
			change: func(s *cnpgv1.ClusterStatus) { s.InstancesReportedState = nil }},
		{name: "multiple reported primaries", timeline: new(1), want: mvutypes.ErrSourcePublisherPending,
			change: func(s *cnpgv1.ClusterStatus) {
				s.InstancesReportedState["blue-2"] = cnpgv1.InstanceReportedState{IsPrimary: true, TimeLineID: 2}
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			blue := new(cnpgv1.Cluster)
			reportTestPublisher(blue, "blue-1", 1)
			if test.change != nil {
				test.change(&blue.Status)
			}
			status := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{SubscriptionCreationAuthorized: new(true)}
			if test.timeline != nil {
				status.SubscriptionPublisher = &platformv1alpha1.BlueGreenPublisherStatus{Primary: "blue-1", Timeline: *test.timeline}
			}
			require.ErrorIs(t, verifySourcePublisher(blue, status), test.want)
		})
	}
}

func TestMissingGreenRequiresRebuildAfterRestoringBlue(t *testing.T) {
	f := newCutoverFixture(t)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.FenceVerifiedAt != nil
	})
	require.NoError(t, f.runtime.client.Delete(t.Context(), &cnpgv1.Cluster{Name: "green", Namespace: f.runtime.key.Namespace}))

	outcome, err := f.step()
	require.NoError(t, err)
	require.Equal(t, string(mvutypes.SwitchingOver), outcome.Report.Phase)
	require.NotNil(t, outcome.BlueGreen.RebuildRequired)
	require.Nil(t, outcome.BlueGreen.Switchover.SourceFenceRestoredAt)
	assert.Contains(t, *outcome.BlueGreen.RebuildRequired, "recorded green CNPG Cluster is missing")

	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.SourceFenceRestoredAt != nil
	})
	outcome, err = f.step()
	require.NoError(t, err)
	assert.Contains(t, f.calls, "restore-blue")
	assert.Zero(t, f.endpoints.commits)
	assert.Equal(t, mvutypes.ReasonCandidateRebuildRequired, outcome.Report.Reason)
}

type cutoverApplyErrorSQL struct {
	cutoverSQL
	applyError func(context.Context, *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error
}

func (sql cutoverApplyErrorSQL) VerifyFinalParity(ctx context.Context, _, _ *cnpgv1.Cluster, _ []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, _ cutoverIdentity) (bool, error) {
	return false, sql.applyError(ctx, status)
}

func (sql cutoverApplyErrorSQL) VerifyCandidateCatchUp(ctx context.Context, _, _ *cnpgv1.Cluster, _ []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, _ cutoverIdentity) (bool, error) {
	return false, sql.applyError(ctx, status)
}

func TestCutoverReplicationApplyErrorPrefersConfirmedPublisherChange(t *testing.T) {
	for _, scenario := range []string{"final parity", "retry catch-up"} {
		t.Run(scenario, func(t *testing.T) {
			var f *cutoverFixture
			if scenario == "final parity" {
				f = newCutoverFixture(t)
				f.until(func(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
					return status.Switchover.FinalBlueLSN != nil
				})
			} else {
				f = timedOutFixture(t)
			}
			f.runtime.sql = cutoverApplyErrorSQL{cutoverSQL: f.sql, applyError: func(ctx context.Context, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) error {
				blue := new(cnpgv1.Cluster)
				require.NoError(t, f.runtime.client.Get(ctx, client.ObjectKey{Namespace: f.runtime.key.Namespace, Name: "blue"}, blue))
				reportTestPublisher(blue, "blue-2", 2)
				require.NoError(t, f.runtime.client.Update(ctx, blue))
				failure := &replicationIntegrityFailure{reason: "green subscription orders reported 1 apply errors"}
				status.DatabaseReplication[0].Failure = new(failure.Error())
				return failure
			}}
			if scenario == "final parity" {
				_, err := f.step()
				require.NoError(t, err)
				require.NotNil(t, f.status().RebuildRequired)
				require.Contains(t, *f.status().RebuildRequired, "blue-1 (timeline 1) to blue-2 (timeline 2)")
				require.Zero(t, f.endpoints.commits)
			} else {
				ready, err := f.runtime.RevalidateCandidate(t.Context(), mvutypes.Intent{}, f.status())
				require.False(t, ready)
				require.ErrorIs(t, err, mvutypes.ErrCandidateInvalid)
				require.ErrorContains(t, err, "blue-1 (timeline 1) to blue-2 (timeline 2)")
				require.NotContains(t, f.calls, "apply-fence")
			}
		})
	}
}
