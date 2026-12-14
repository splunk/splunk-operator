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
	"testing/synctest"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	pginfra "github.com/splunk/splunk-operator/pkg/postgresql/shared/infrastructure/postgres"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestCandidateReadinessChecksSourcePodsBeforeOpeningSQL(t *testing.T) {
	for _, missing := range []bool{true, false} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReplicationReadinessFixture(t, "orders")
				f.blockQuery = true
				pod := new(corev1.Pod)
				require.NoError(t, f.verifier.client.Get(t.Context(), client.ObjectKey{Namespace: f.source.Namespace, Name: "source-1"}, pod))
				if missing {
					require.NoError(t, f.verifier.client.Delete(t.Context(), pod))
				} else {
					pod.Status.Conditions[0].Status = corev1.ConditionFalse
					require.NoError(t, f.verifier.client.Status().Update(t.Context(), pod))
				}
				start := time.Now()
				ready, err := f.verify(t.Context())
				require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending)
				require.False(t, ready)
				require.Zero(t, time.Since(start), "known pod failures must not wait behind a stalled SQL sample")
				require.Zero(t, f.connections)
			})
		})
	}
}

func TestCandidateReadinessWaitsForAsynchronousFeedbackAtOneFixedWALSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReplicationReadinessFixture(t, "orders", "billing")
		f.feedbackDelay = 12 * time.Second // longer than the normal ten-second feedback interval
		f.slotDelay = 15 * time.Second
		for range 3 {
			start := time.Now()
			ready, err := f.verify(t.Context())
			require.NoError(t, err)
			require.True(t, ready)
			require.Equal(t, 15*time.Second, time.Since(start))
			for _, database := range f.status.DatabaseReplication {
				require.Equal(t, new(true), database.SubscriptionHealthy)
				require.Equal(t, new(true), database.SlotHealthy)
			}
		}
		require.Equal(t, 3, f.samples, "retries must not chase a moving blue WAL position")
	})
}

func TestCandidateReadinessWithdrawsOnSustainedLagAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReplicationReadinessFixture(t, "orders", "billing")
		ready, err := f.verify(t.Context())
		require.NoError(t, err)
		require.True(t, ready)
		f.feedbackDelay = time.Hour
		start := time.Now()
		ready, err = f.verify(t.Context())
		require.NoError(t, err, "exhausting the local observation window is pending")
		require.False(t, ready, "past readiness cannot hide current lag")
		require.Equal(t, 30*time.Second, time.Since(start), "all databases share one window")
		require.Equal(t, new(false), f.status.DatabaseReplication[0].SubscriptionHealthy)
		f.feedbackDelay = 0
		ready, err = f.verify(t.Context())
		require.NoError(t, err)
		require.True(t, ready)
	})
}

func TestCandidateReadinessReturnsPromptlyForUnhealthyPrerequisites(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*replicationReadinessFixture)
		failed bool
	}{
		{name: "worker stopped", change: func(f *replicationReadinessFixture) { f.stopped = true }},
		{name: "copy incomplete", change: func(f *replicationReadinessFixture) { f.copying = true }},
		{name: "slot missing", change: func(f *replicationReadinessFixture) { f.missingSlot = true }},
		{name: "slot unsynchronized", change: func(f *replicationReadinessFixture) { f.unsynced = true }},
		{name: "settings not converged", change: func(f *replicationReadinessFixture) { f.settingsPending = true }},
		{name: "slot invalidated", change: func(f *replicationReadinessFixture) { f.invalidation = "wal_removed" }, failed: true},
		{name: "apply conflict", change: func(f *replicationReadinessFixture) { f.applyErrors = 1 }, failed: true},
		{name: "recorded transport error with stopped worker", change: func(f *replicationReadinessFixture) {
			f.stopped, f.applyErrors = true, 1
		}, failed: true},
		{name: "reconnected with error history", change: func(f *replicationReadinessFixture) {
			f.feedbackDelay, f.applyErrors = 0, 1
		}, failed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReplicationReadinessFixture(t, "orders")
				f.feedbackDelay = time.Hour
				test.change(f)
				start := time.Now()
				ready, err := f.verify(t.Context())
				if test.failed {
					require.ErrorIs(t, err, mvutypes.ErrCandidateInvalid)
					require.NotNil(t, f.status.DatabaseReplication[0].Failure, "integrity failures must survive a pending publisher observation")
					if f.applyErrors > 0 {
						require.ErrorContains(t, err, "apply errors without enough detail to prove replication continuity")
						require.Equal(t, mvutypes.ReasonCandidateRebuildRequired, mvutypes.ReportFromError(err).Reason)
					}
				} else {
					require.NoError(t, err)
				}
				require.False(t, ready)
				require.Zero(t, time.Since(start), "only position lag may occupy the catch-up window")
			})
		})
	}
}

func TestCandidateReadinessPreservesQueryErrorsAndCallerCancellation(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(*testing.T, *replicationReadinessFixture) (context.Context, error)
	}{
		{name: "query failure", run: func(t *testing.T, f *replicationReadinessFixture) (context.Context, error) {
			f.queryError = errors.New("SQL observation failed")
			return t.Context(), f.queryError
		}},
		{name: "caller cancellation", run: func(t *testing.T, f *replicationReadinessFixture) (context.Context, error) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			go func() { time.Sleep(2 * time.Second); cancel() }()
			return ctx, context.Canceled
		}},
		{name: "caller deadline", run: func(t *testing.T, f *replicationReadinessFixture) (context.Context, error) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			t.Cleanup(cancel)
			return ctx, context.DeadlineExceeded
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newReplicationReadinessFixture(t, "orders")
				f.feedbackDelay = time.Hour
				ctx, wantError := test.run(t, f)
				ready, err := f.verify(ctx)
				require.False(t, ready)
				require.ErrorIs(t, err, wantError)
			})
		})
	}
}

func TestCandidateReadinessBoundsSQLWithTheSharedObservationDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newReplicationReadinessFixture(t, "orders")
		f.blockQuery = true
		start := time.Now()
		ready, err := f.verify(t.Context())
		require.NoError(t, err)
		require.False(t, ready)
		require.Equal(t, 30*time.Second, time.Since(start))
	})
}

type replicationReadinessFixture struct {
	connections                                                          int
	verifier                                                             *postgresCandidateVerifier
	source, target                                                       *cnpgv1.Cluster
	databases                                                            []declaredDatabase
	status                                                               *platformv1alpha1.PostgresBlueGreenUpgradeStatus
	samples                                                              int
	sampledAt                                                            time.Time
	feedbackDelay                                                        time.Duration
	slotDelay                                                            time.Duration
	stopped, copying, missingSlot, unsynced, settingsPending, blockQuery bool
	invalidation                                                         string
	applyErrors                                                          int64
	queryError                                                           error
}

func (f *replicationReadinessFixture) verify(ctx context.Context) (bool, error) {
	return f.verifier.VerifyReplication(ctx, f.source, f.target, f.databases, f.status)
}

func newReplicationReadinessFixture(t *testing.T, names ...string) *replicationReadinessFixture {
	t.Helper()
	source, verifier, _ := sourceInventoryTestFixture(t, nil, false)
	source.UID = "blue-uid"
	source.Spec.Instances = 2
	setLogicalSlotSynchronization(&source.Spec)
	source.Status.Phase = cnpgv1.PhaseHealthy
	source.Status.Instances, source.Status.ReadyInstances = 2, 2
	source.Status.CurrentPrimary = "source-1"
	source.Status.InstancesStatus = map[cnpgv1.PodStatus][]string{cnpgv1.PodHealthy: {"source-1", "source-2"}}
	for i, name := range source.Status.InstancesStatus[cnpgv1.PodHealthy] {
		require.NoError(t, verifier.client.Create(t.Context(), observedInstanceTestPod(source, name, fmt.Sprintf("10.0.0.%d", i+1))))
	}
	f := &replicationReadinessFixture{
		verifier: verifier, source: source, target: &cnpgv1.Cluster{Name: "green", Namespace: source.Namespace},
		status: &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt-1"},
	}
	for _, name := range names {
		f.databases = append(f.databases, declaredDatabase{name: name})
		f.status.DatabaseReplication = append(f.status.DatabaseReplication, platformv1alpha1.BlueGreenDatabaseReplicationStatus{DatabaseName: name})
	}
	verifier.connectEnvironment = func(ctx context.Context, _ *cnpgv1.Cluster, host, _ string) (pginfra.Conn, error) {
		f.connections++
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "every SQL operation must have a bounded context")
		require.LessOrEqual(t, time.Until(deadline), 30*time.Second)
		return &cutoverSQLTestConn{query: func(query string, args []any) ([][]any, error) {
			if f.blockQuery {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if f.queryError != nil {
				return nil, f.queryError
			}
			switch {
			case strings.Contains(query, "pg_current_wal_lsn()::text"):
				f.samples++
				f.sampledAt = time.Now()
				return [][]any{{"0/100"}}, nil
			case query == subscriptionApplyErrorsSQL:
				return [][]any{{f.applyErrors}}, nil
			case strings.Contains(query, "JOIN pg_stat_subscription worker"):
				require.Equal(t, "0/100", args[2])
				progress := int64(2)
				if time.Since(f.sampledAt) < f.feedbackDelay {
					progress = 1
				}
				if f.stopped {
					progress = 0
				}
				return [][]any{{progress}}, nil
			case strings.Contains(query, "pg_subscription_rel rel"):
				return [][]any{{!f.copying}}, nil
			case strings.Contains(query, "current_setting('hot_standby_feedback')::boolean"):
				return [][]any{{!f.settingsPending}}, nil
			case strings.Contains(query, "SELECT active, confirmed_flush_lsn IS NOT NULL"):
				require.Equal(t, "0/100", args[1])
				if f.missingSlot {
					return nil, nil
				}
				primary := host == "10.0.0.1"
				return [][]any{{primary, true, f.invalidation, true, !primary && !f.unsynced, false, time.Since(f.sampledAt) >= f.slotDelay}}, nil
			case strings.Contains(query, "SELECT slot_name || '/' || database"):
				var rows [][]any
				for _, database := range f.databases {
					rows = append(rows, []any{replicationSlotName(verifier.logicalName, database.name) + "/" + database.name})
				}
				return rows, nil
			default:
				return nil, fmt.Errorf("unexpected replication query: %s", query)
			}
		}}, nil
	}
	return f
}
