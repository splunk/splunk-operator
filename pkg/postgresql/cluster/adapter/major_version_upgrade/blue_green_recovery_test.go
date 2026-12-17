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
	"testing"
	"testing/synctest"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	majorversionupgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCommittedRecoveryHandlesMissingBlueWithoutAdoptingSurvivors(t *testing.T) {
	for _, state := range []string{"absent", "owned pod", "retagged owned pod", "unready pod", "terminating pod", "orphaned labelled pod", "replacement cluster", "source read unavailable", "inventory unavailable", "missing fence proof"} {
		t.Run(state, func(t *testing.T) {
			f := newCutoverFixture(t)
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool { return bg.CommitReceipt != nil })
			blue := new(cnpgv1.Cluster)
			require.NoError(t, f.runtime.reader.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "blue"}, blue))
			require.NoError(t, f.runtime.client.Delete(t.Context(), blue))
			pod := &corev1.Pod{Name: "blue-1", Namespace: "default", UID: "source-pod", Labels: map[string]string{"cnpg.io/cluster": blue.Name}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(blue, cnpgv1.SchemeGroupVersion.WithKind("Cluster"))}}
			switch state {
			case "retagged owned pod":
				pod.Labels = nil
			case "unready pod":
				pod.Status.Phase = corev1.PodRunning
			case "terminating pod":
				pod.DeletionTimestamp, pod.Finalizers = new(metav1.Now()), []string{"test-finalizer"}
			case "orphaned labelled pod":
				pod.OwnerReferences = nil
			case "replacement cluster":
				blue.UID, blue.ResourceVersion = "replacement-uid", ""
				require.NoError(t, f.runtime.client.Create(t.Context(), blue))
			case "inventory unavailable":
				f.runtime.reader = &unavailableRetiredInventory{Reader: f.runtime.reader}
			case "source read unavailable":
				f.runtime.reader = &cutoverFailOnceReader{Reader: f.runtime.reader, name: blue.Name}
			case "missing fence proof":
				f.mutate(func(_ *platformv1alpha1.PostgresCluster, bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
					bg.Switchover.DrainCompletedAt = nil
				})
			}
			if state == "owned pod" || state == "retagged owned pod" || state == "unready pod" || state == "terminating pod" || state == "orphaned labelled pod" {
				require.NoError(t, f.runtime.client.Create(t.Context(), pod))
			}
			f.calls = nil
			if state == "absent" {
				f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
					return bg.Switchover.TargetAvailableAt != nil
				})
				assert.Contains(t, f.calls, "open-green")
				assert.NotContains(t, f.calls, "fence-blue", "no provider object may be fabricated for an absent source")
			} else {
				_, err := f.step()
				require.Error(t, err)
				assert.Nil(t, f.status().Switchover.TargetAvailableAt)
				assert.NotContains(t, f.calls, "open-green")
				assert.NotContains(t, f.calls, "publish-endpoints")
				if state == "owned pod" {
					require.NoError(t, f.runtime.client.Delete(t.Context(), pod))
					f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
						return bg.Switchover.TargetAvailableAt != nil
					})
					assert.Equal(t, 1, f.endpoints.commits, "recovery after instance removal must reuse the committed attempt")
				}
			}
			assert.NotContains(t, f.calls, "restore-blue")
			assert.NotContains(t, f.calls, "restore-canonical-blue")
		})
	}
}

type unavailableRetiredInventory struct{ client.Reader }

func (r *unavailableRetiredInventory) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok {
		return errors.New("pod inventory unavailable")
	}
	return r.Reader.List(ctx, list, opts...)
}

type blockedRecoveryAccess struct {
	cutoverAccess
	inspect func(context.Context)
}

func (a blockedRecoveryAccess) FenceBlue(ctx context.Context, _ *cnpgv1.Cluster, _ *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	a.inspect(ctx)
	return false, ctx.Err()
}

func (a blockedRecoveryAccess) RestoreBlue(ctx context.Context, _ *cnpgv1.Cluster, _ *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	a.inspect(ctx)
	return false, ctx.Err()
}

func TestCommittedRecoveryBoundsEachAttemptAndRetriesForward(t *testing.T) {
	f := newCutoverFixture(t)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool { return bg.CommitReceipt != nil })
	f.clock = f.status().Switchover.DeadlineAt.Add(time.Minute)
	_, err := f.step() // Record the exceeded availability target.
	require.NoError(t, err)
	f.calls = nil
	f.runtime.access = blockedRecoveryAccess{cutoverAccess: f.access, inspect: func(ctx context.Context) {
		deadline, bounded := ctx.Deadline()
		require.True(t, bounded)
		assert.WithinDuration(t, time.Now().Add(cutoverRecoveryTimeout), deadline, time.Second)
		assert.NoError(t, ctx.Err(), "the expired interruption deadline must not cancel a fresh recovery attempt")
	}}
	_, err = f.step()
	require.NoError(t, err)
	for _, cancellation := range []string{"caller cancellation", "earlier caller deadline"} {
		t.Run(cancellation, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancellation == "earlier caller deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 25*time.Millisecond)
				defer stop()
			}
			f.runtime.access = blockedRecoveryAccess{cutoverAccess: f.access, inspect: func(operation context.Context) {
				if cancellation == "caller cancellation" {
					cancel()
				}
				<-operation.Done()
			}}
			_, err := f.runtime.AdvanceSwitchover(ctx, mvutypes.Intent{AttemptID: "attempt"}, f.status())
			require.ErrorIs(t, err, ctx.Err())
			assert.Nil(t, f.status().Switchover.TargetAvailableAt)
		})
	}
	f.runtime.access = f.access
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.TargetAvailableAt != nil
	})
	assert.NotContains(t, f.calls, "restore-blue")
	assert.NotContains(t, f.calls, "restore-canonical-blue")
	assert.Equal(t, 1, f.endpoints.commits)
}

type blockedRestorationEndpoints struct {
	cutoverEndpoints
	canonical bool
	inspect   func(context.Context)
}

func (e blockedRestorationEndpoints) RestoreUncommittedCanonical(ctx context.Context, key types.NamespacedName, attempt string) error {
	if e.canonical {
		e.inspect(ctx)
		return ctx.Err()
	}
	return e.cutoverEndpoints.RestoreUncommittedCanonical(ctx, key, attempt)
}

func (e blockedRestorationEndpoints) CancelPreparation(ctx context.Context, _ types.NamespacedName, _ string, _ int64) error {
	e.inspect(ctx)
	return ctx.Err()
}

func TestSourceRestorationBoundsEachAttemptAndRetries(t *testing.T) {
	for _, operation := range []string{"canonical restoration", "preparation cancellation", "source access"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCutoverFixture(t)
				f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
					return bg.Switchover.FenceVerifiedAt != nil
				})
				if operation == "preparation cancellation" {
					f.mutate(func(_ *platformv1alpha1.PostgresCluster, bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
						bg.EndpointPreparation = &platformv1alpha1.BlueGreenEndpointPreparationStatus{Generation: 1}
					})
				}
				f.clock = f.status().Switchover.DeadlineAt.Add(time.Minute)
				_, err := f.step() // Record expiry of the interruption window.
				require.NoError(t, err)
				before := f.status()
				f.calls = nil
				inspect := func(ctx context.Context) {
					deadline, bounded := ctx.Deadline()
					require.True(t, bounded, "every restoration operation must release its worker")
					assert.Equal(t, cutoverRecoveryTimeout, time.Until(deadline))
					require.NoError(t, ctx.Err(), "restoration needs a fresh budget after the interruption deadline")
					<-ctx.Done()
				}
				if operation == "source access" {
					f.runtime.access = blockedRecoveryAccess{cutoverAccess: f.access, inspect: inspect}
				} else {
					f.runtime.endpoints = blockedRestorationEndpoints{cutoverEndpoints: f.endpoints, canonical: operation == "canonical restoration", inspect: inspect}
				}
				started := time.Now()
				outcome, err := f.step()
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.NotErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
				assert.Equal(t, cutoverRecoveryTimeout, time.Since(started))
				assert.NoError(t, t.Context().Err(), "only the restoration attempt should expire")
				assert.Equal(t, string(mvutypes.SwitchingOver), outcome.Report.Phase)
				assert.True(t, outcome.Report.Retry)
				assert.Nil(t, outcome.BlueGreen.Switchover.SourceFenceRestoredAt)
				assert.Nil(t, f.status().Switchover.SourceFenceRestoredAt)

				f.runtime.access, f.runtime.endpoints = f.access, f.endpoints
				f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
					return bg.Switchover.SourceFenceRestoredAt != nil
				})
				restored := f.status()
				assert.Equal(t, before.AttemptID, restored.AttemptID)
				assert.Equal(t, before.Switchover.Sequence, restored.Switchover.Sequence)
				assert.Equal(t, before.Switchover.TimedOutAt, restored.Switchover.TimedOutAt)
				assert.Contains(t, f.calls, "restore-blue")
				assert.Zero(t, f.endpoints.commits)
				assert.NotContains(t, f.calls, "apply-fence")
				assert.NotContains(t, f.calls, "open-green")
				outcome, err = f.step()
				require.NoError(t, err)
				assert.Equal(t, string(mvutypes.Failed), outcome.Report.Phase)
				assert.Equal(t, "SwitchoverTimedOut", outcome.Report.Reason)
				assert.Equal(t, restored.Switchover.SourceFenceRestoredAt, outcome.BlueGreen.Switchover.SourceFenceRestoredAt)
			})
		})
	}
}

func TestSourceRestorationHonorsCallerCancellation(t *testing.T) {
	for _, cancellation := range []string{"caller cancellation", "earlier caller deadline"} {
		t.Run(cancellation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCutoverFixture(t)
				f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
					return bg.Switchover.FenceVerifiedAt != nil
				})
				f.clock = f.status().Switchover.DeadlineAt.Add(time.Minute)
				_, err := f.step()
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if cancellation == "earlier caller deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 25*time.Millisecond)
					defer stop()
				}
				f.runtime.access = blockedRecoveryAccess{cutoverAccess: f.access, inspect: func(operation context.Context) {
					if cancellation == "caller cancellation" {
						cancel()
					} else {
						deadline, _ := ctx.Deadline()
						actual, _ := operation.Deadline()
						assert.Equal(t, deadline, actual)
					}
					<-operation.Done()
				}}
				outcome, err := f.runtime.AdvanceSwitchover(ctx, mvutypes.Intent{AttemptID: "attempt"}, f.status())
				require.ErrorIs(t, err, ctx.Err())
				assert.True(t, outcome.Report.Retry)
				assert.Nil(t, outcome.BlueGreen.Switchover.SourceFenceRestoredAt)
			})
		})
	}
}

type delayedSourceRestoration struct {
	cutoverAccess
	onRestored func()
}

func (a delayedSourceRestoration) RestoreBlue(ctx context.Context, source *cnpgv1.Cluster, bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	time.Sleep(cutoverRecoveryTimeout - time.Second)
	open, err := a.cutoverAccess.RestoreBlue(ctx, source, bg)
	a.onRestored()
	return open, err
}

func TestPublisherDiagnosisRunsAfterSourceRestorationCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCutoverFixture(t)
		f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
			return bg.Switchover.FenceVerifiedAt != nil
		})
		f.clock = f.status().Switchover.DeadlineAt.Add(time.Second)
		_, err := f.step()
		require.NoError(t, err)

		restored := false
		f.runtime.access = delayedSourceRestoration{cutoverAccess: f.access, onRestored: func() { restored = true }}
		f.runtime.reader = interceptor.NewClient(f.runtime.client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, cluster := obj.(*cnpgv1.Cluster); cluster && restored {
					<-ctx.Done()
					return ctx.Err()
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		started := time.Now()
		outcome, err := f.step()
		require.NoError(t, err)
		require.NotNil(t, outcome.BlueGreen.Switchover.SourceFenceRestoredAt)
		require.NotNil(t, f.status().Switchover.SourceFenceRestoredAt)
		assert.Equal(t, cutoverRecoveryTimeout-time.Second, time.Since(started))
		assert.Equal(t, mvutypes.ReasonSourcePublisherPending, outcome.Report.Reason)

		f.calls = nil
		started = time.Now()
		outcome, err = f.step()
		require.NoError(t, err)
		assert.Equal(t, cutoverRecoveryTimeout, time.Since(started))
		assert.Equal(t, mvutypes.ReasonSourcePublisherPending, outcome.Report.Reason)
		assert.True(t, outcome.Report.Retry)
		assert.Empty(t, f.calls, "passive diagnosis must not restore, fence, or mutate either environment")
	})
}

func TestRestoredPublisherDiagnosisDoesNotNeedAnExplicitRetry(t *testing.T) {
	for _, scenario := range []string{
		"matches", "annotation replaced during verification write", "annotation removed during verification write",
		"annotation lowered and removed between pending checks", "annotation removed during publisher read",
		"annotation removed during publisher read by regular reconcile", "promotion while pending", "promotion after matching",
	} {
		t.Run(scenario, func(t *testing.T) {
			changed := scenario == "promotion while pending"
			f := newCutoverFixture(t)
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return bg.Switchover.FenceVerifiedAt != nil
			})
			ctx, c := t.Context(), f.runtime.client
			blue := new(cnpgv1.Cluster)
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: f.runtime.key.Namespace, Name: "blue"}, blue))
			blue.Status.TargetPrimary = "blue-2"
			require.NoError(t, c.Update(ctx, blue))
			f.clock = f.status().Switchover.DeadlineAt.Add(time.Second)
			f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return bg.Switchover.SourceFenceRestoredAt != nil
			})
			f.calls = nil
			early := metav1.NewTime(f.clock.Add(time.Hour))
			parent := new(platformv1alpha1.PostgresCluster)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			parent.Spec.PostgresVersion = new("18")
			parent.Spec.PostgresMajorUpgradeConfig = &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true), Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen),
			}
			if !changed {
				parent.Annotations = map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: early.UTC().Format(time.RFC3339)}
			}
			require.NoError(t, c.Update(ctx, parent))
			restart := func(writer client.Client) *majorversionupgrade.MajorUpgradeUseCase {
				store := NewMajorUpgradeStateStore(newTestClusterStateStore(t, writer, f.runtime.key))
				return majorversionupgrade.NewMajorUpgradeUseCase(store, nil, nil, nil, nil, f.candidate, f.runtime)
			}
			report, err := restart(c).DiagnoseRestoredPublisher(ctx)
			require.NoError(t, err)
			require.Equal(t, mvutypes.ReasonSourcePublisherPending, report.Reason)
			require.True(t, report.Retry)
			require.True(t, meta.IsStatusConditionFalse(f.status().Conditions, mvutypes.ConditionRetryAvailable))

			removedBetweenChecks := scenario == "annotation lowered and removed between pending checks"
			if removedBetweenChecks {
				require.NoError(t, c.Get(ctx, f.runtime.key, parent))
				receipt := meta.FindStatusCondition(parent.Status.PostgresMajorUpgradeStatus[0].Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed)
				if assert.NotNil(t, receipt, "the pending check must persist the future request") {
					assert.Equal(t, early.UTC().Format(time.RFC3339Nano), receipt.Message)
				}
				parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = early.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
				require.NoError(t, c.Update(ctx, parent))

				report, err = restart(c).DiagnoseRestoredPublisher(ctx)
				require.NoError(t, err)
				require.Equal(t, mvutypes.ReasonSourcePublisherPending, report.Reason)
				require.NoError(t, c.Get(ctx, f.runtime.key, parent))
				delete(parent.Annotations, mvutypes.AnnotationMajorUpgradeRetryAt)
				require.NoError(t, c.Update(ctx, parent))
			}

			f.clock = f.clock.Add(time.Second)
			if changed {
				reportTestPublisher(blue, "blue-2", 2)
			} else {
				reportTestPublisher(blue, "blue-1", 1)
			}
			require.NoError(t, c.Update(ctx, blue))
			removeDuringWrite := scenario == "annotation removed during verification write"
			regularReconcile := scenario == "annotation removed during publisher read by regular reconcile"
			removeDuringRead := regularReconcile || scenario == "annotation removed during publisher read"
			if removeDuringWrite || removeDuringRead {
				early = metav1.NewTime(early.Add(time.Hour))
				if regularReconcile {
					f.mutate(func(_ *platformv1alpha1.PostgresCluster, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
						status.SourcePreparation = &platformv1alpha1.BlueGreenSourcePreparationStatus{CompletedAt: new(metav1.NewTime(f.clock))}
					})
				}
				if removeDuringRead {
					require.NoError(t, c.Get(ctx, f.runtime.key, parent))
					parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = early.UTC().Format(time.RFC3339Nano)
					require.NoError(t, c.Update(ctx, parent))
				}
				changedDuringRead := false
				f.runtime.reader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, isCluster := obj.(*cnpgv1.Cluster); isCluster && key.Name == blue.Name && !changedDuringRead {
							changedDuringRead = true
							require.NoError(t, c.Get(ctx, f.runtime.key, parent))
							if removeDuringRead {
								delete(parent.Annotations, mvutypes.AnnotationMajorUpgradeRetryAt)
							} else {
								parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = early.UTC().Format(time.RFC3339Nano)
							}
							require.NoError(t, c.Update(ctx, parent))
						}
						return reader.Get(ctx, key, obj, opts...)
					},
				})
			}
			writer := c
			if scenario == "annotation replaced during verification write" || removeDuringWrite {
				replacement := scenario == "annotation replaced during verification write"
				if replacement {
					early = metav1.NewTime(early.Add(time.Hour))
				}
				replaced := false
				writer = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, writer client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if !replaced {
							replaced = true
							require.NoError(t, c.Get(ctx, f.runtime.key, parent))
							if replacement {
								parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = early.UTC().Format(time.RFC3339)
							} else {
								delete(parent.Annotations, mvutypes.AnnotationMajorUpgradeRetryAt)
							}
							require.NoError(t, c.Update(ctx, parent))
						}
						return writer.SubResource(subresource).Update(ctx, obj, opts...)
					},
				})
			}
			if regularReconcile {
				report, err = restart(writer).Act(ctx)
			} else {
				report, err = restart(writer).DiagnoseRestoredPublisher(ctx)
			}
			require.NoError(t, err)
			status := f.status()
			assert.Empty(t, f.calls, "diagnosis must not touch the interruption, endpoints or SQL")
			assert.Equal(t, int64(1), status.Switchover.Sequence)
			assert.False(t, report.Retry)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			entry := parent.Status.PostgresMajorUpgradeStatus[0]
			receipt := meta.FindStatusCondition(entry.Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed)
			if changed {
				assert.Nil(t, receipt)
				require.Equal(t, mvutypes.ReasonCandidateRebuildRequired, report.Reason)
				require.NotNil(t, status.RebuildRequired)
				assert.Contains(t, *status.RebuildRequired, "blue-1 (timeline 1) to blue-2 (timeline 2)")
				assert.True(t, meta.IsStatusConditionFalse(status.Conditions, mvutypes.ConditionRetryAvailable))
			} else {
				require.Equal(t, "SwitchoverTimedOut", report.Reason)
				assert.True(t, meta.IsStatusConditionTrue(status.Conditions, mvutypes.ConditionRetryAvailable))
				if assert.NotNil(t, receipt) {
					assert.Equal(t, early.UTC().Format(time.RFC3339Nano), receipt.Message)
				}
				require.True(t, mvutypes.RestoredPublisherAllowsRetry(status, &early), "the early request is future-dated")
				if removedBetweenChecks || removeDuringRead || removeDuringWrite {
					require.NotContains(t, parent.Annotations, mvutypes.AnnotationMajorUpgradeRetryAt, "the verification write must finish with the annotation absent")
					parent.Annotations = map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: early.UTC().Format(time.RFC3339)}
					require.NoError(t, c.Update(ctx, parent))
				}
				scheduled, err := restart(c).Schedule(ctx)
				require.NoError(t, err)
				assert.False(t, scheduled, "a request observed before verification is saved cannot start a retry")
				fresh := metav1.NewTime(early.Add(time.Second))
				assert.True(t, mvutypes.BlueGreenRetryAuthorized(&fresh, entry))
				verified := meta.FindStatusCondition(status.Conditions, mvutypes.ConditionRestoredPublisherVerified)
				report, err = restart(c).DiagnoseRestoredPublisher(ctx)
				require.NoError(t, err)
				assert.Empty(t, report.Name, "a matching event leaves the previous verification time and retry unchanged")
				assert.Equal(t, verified, meta.FindStatusCondition(f.status().Conditions, mvutypes.ConditionRestoredPublisherVerified))
				if scenario == "promotion after matching" {
					reportTestPublisher(blue, "blue-2", 2)
					require.NoError(t, c.Update(ctx, blue))
					report, err = restart(c).DiagnoseRestoredPublisher(ctx)
					require.NoError(t, err)
					require.Equal(t, mvutypes.ReasonCandidateRebuildRequired, report.Reason)
					status = f.status()
					require.NotNil(t, status.RebuildRequired)
					assert.Contains(t, *status.RebuildRequired, "blue-1 (timeline 1) to blue-2 (timeline 2)")
					assert.True(t, meta.IsStatusConditionFalse(status.Conditions, mvutypes.ConditionRetryAvailable))
					assert.False(t, meta.IsStatusConditionTrue(status.Conditions, mvutypes.ConditionRestoredPublisherVerified))
					assert.Empty(t, f.calls, "later CNPG reports cannot open another window")
				}
			}
		})
	}
}

func TestPendingCatchUpRetiresAcceptedFutureRetry(t *testing.T) {
	for _, waitBeforePublisherCheck := range []bool{false, true} {
		name := "first catch-up pass"
		if waitBeforePublisherCheck {
			name = "publisher becomes uncertain after a catch-up wait"
		}
		t.Run(name, func(t *testing.T) {
			f := timedOutFixture(t)
			f.mutate(func(_ *platformv1alpha1.PostgresCluster, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
				status.SourcePreparation = &platformv1alpha1.BlueGreenSourcePreparationStatus{CompletedAt: new(metav1.NewTime(f.clock))}
			})
			ctx, c := t.Context(), f.runtime.client
			parent := new(platformv1alpha1.PostgresCluster)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			future := metav1.NewTime(f.clock.Add(time.Hour))
			parent.Spec.PostgresVersion = new("18")
			parent.Spec.PostgresMajorUpgradeConfig = &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true), Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen),
			}
			parent.Annotations = map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: future.UTC().Format(time.RFC3339)}
			require.NoError(t, c.Update(ctx, parent))

			restart := func() *majorversionupgrade.MajorUpgradeUseCase {
				store := NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, f.runtime.key))
				notifier := NewUpgradeNotifier(cutoverTestEvents{}, parent)
				return majorversionupgrade.NewMajorUpgradeUseCase(store, nil, nil, notifier, nil, f.candidate, f.runtime)
			}
			store := NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, f.runtime.key))
			if waitBeforePublisherCheck {
				f.sql.behind = true
				report, err := restart().Act(ctx)
				require.NoError(t, err)
				require.Equal(t, string(mvutypes.Upgrading), report.Phase)
				require.NoError(t, c.Get(ctx, f.runtime.key, parent))
				entry := parent.Status.PostgresMajorUpgradeStatus[0]
				require.Nil(t, meta.FindStatusCondition(entry.Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure))
				receipt := meta.FindStatusCondition(entry.Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed)
				require.NotNil(t, receipt)
				require.Equal(t, future.UTC().Format(time.RFC3339Nano), receipt.Message)
				require.Equal(t, mvutypes.ReasonRetryAcceptedForCatchUp, receipt.Reason)
				f.sql.behind = false
			}
			f.sql.catchUpErr = mvutypes.ErrSourcePublisherPending
			intent, enabled, err := store.ReadMajorUpgradeIntent(ctx)
			require.NoError(t, err)
			require.True(t, enabled)
			require.True(t, future.Equal(intent.RetryRequestedAt))
			if !waitBeforePublisherCheck {
				require.True(t, mvutypes.BlueGreenRetryAuthorized(intent.RetryRequestedAt, intent.State[0]))
			}

			report, err := restart().Act(ctx)
			require.NoError(t, err)
			require.Equal(t, mvutypes.ReasonSourcePublisherPending, report.Reason)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			entry := parent.Status.PostgresMajorUpgradeStatus[0]
			require.True(t, mvutypes.MonitorRestoredSource(&entry))
			require.True(t, meta.IsStatusConditionFalse(entry.BlueGreen.Conditions, mvutypes.ConditionRetryAvailable))
			consumed := meta.FindStatusCondition(entry.Conditions, mvutypes.ConditionMajorUpgradeRetryConsumed)
			require.NotNil(t, consumed)
			assert.Equal(t, future.UTC().Format(time.RFC3339Nano), consumed.Message)
			require.NotContains(t, f.calls, "apply-fence")

			f.calls = nil
			f.sql.catchUpErr = nil
			f.clock = f.clock.Add(time.Second)
			_, err = restart().DiagnoseRestoredPublisher(ctx)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			entry = parent.Status.PostgresMajorUpgradeStatus[0]
			require.True(t, meta.IsStatusConditionTrue(entry.BlueGreen.Conditions, mvutypes.ConditionRetryAvailable))
			require.True(t, mvutypes.RestoredPublisherAllowsRetry(entry.BlueGreen, &future), "wall-clock comparison alone would accept this future request")
			scheduled, err := restart().Schedule(ctx)
			require.NoError(t, err)
			require.False(t, scheduled, "the retired request is spent despite its future timestamp")
			report, err = restart().Act(ctx)
			require.NoError(t, err)
			assert.Equal(t, string(mvutypes.Failed), report.Phase, "a fresh Act read cannot revive the spent request")
			assert.Empty(t, f.calls)
			assert.Equal(t, int64(1), entry.BlueGreen.Switchover.Sequence)

			fresh := future.Add(time.Second)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = fresh.UTC().Format(time.RFC3339)
			require.NoError(t, c.Update(ctx, parent))
			scheduled, err = restart().Schedule(ctx)
			require.NoError(t, err)
			assert.True(t, scheduled)
		})
	}
}

func TestRestoredCatchUpRejectsReplacedRetry(t *testing.T) {
	for _, scenario := range []string{"retired request", "removed request", "invalid request", "newer request", "concurrent change while saving a window", "concurrent change while saving a stop", "stop status writes conflict", "promotion while stopping"} {
		t.Run(scenario, func(t *testing.T) {
			f := timedOutFixture(t)
			f.mutate(func(_ *platformv1alpha1.PostgresCluster, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
				status.SourcePreparation = &platformv1alpha1.BlueGreenSourcePreparationStatus{CompletedAt: new(metav1.NewTime(f.clock))}
			})
			ctx, c := t.Context(), f.runtime.client
			parent := new(platformv1alpha1.PostgresCluster)
			require.NoError(t, c.Get(ctx, f.runtime.key, parent))
			parent.Spec.PostgresVersion = new("18")
			parent.Spec.PostgresMajorUpgradeConfig = &platformv1alpha1.PostgresMajorUpgradeConfig{
				Allow: new(true), Strategy: new(mvutypes.MajorUpgradeFlowBlueGreen),
			}
			retired := f.clock.Add(time.Hour).Format(time.RFC3339)
			accepted := f.clock.Add(2 * time.Hour).Format(time.RFC3339)
			parent.Annotations = map[string]string{mvutypes.AnnotationMajorUpgradeRetryAt: retired}
			require.NoError(t, c.Update(ctx, parent))
			restart := func(writer client.Client) *majorversionupgrade.MajorUpgradeUseCase {
				store := NewMajorUpgradeStateStore(newTestClusterStateStore(t, writer, f.runtime.key))
				return majorversionupgrade.NewMajorUpgradeUseCase(store, nil, nil, NewUpgradeNotifier(cutoverTestEvents{}, parent), nil, f.candidate, f.runtime)
			}
			submit := func(value string) {
				require.NoError(t, c.Get(ctx, f.runtime.key, parent))
				if value == "" {
					delete(parent.Annotations, mvutypes.AnnotationMajorUpgradeRetryAt)
				} else {
					if parent.Annotations == nil {
						parent.Annotations = make(map[string]string)
					}
					parent.Annotations[mvutypes.AnnotationMajorUpgradeRetryAt] = value
				}
				require.NoError(t, c.Update(ctx, parent))
			}

			// Retire a future-dated request before starting a fresh retry.
			f.sql.catchUpErr = mvutypes.ErrSourcePublisherPending
			report, err := restart(c).Act(ctx)
			require.NoError(t, err)
			require.Equal(t, mvutypes.ReasonSourcePublisherPending, report.Reason)
			f.sql.catchUpErr = nil
			_, err = restart(c).DiagnoseRestoredPublisher(ctx)
			require.NoError(t, err)
			if scenario == "removed request" {
				f.mutate(func(_ *platformv1alpha1.PostgresCluster, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
					meta.SetStatusCondition(&status.Conditions, metav1.Condition{
						Type: mvutypes.ConditionRestoredWritePoolerReady, Status: metav1.ConditionFalse, Reason: "PoolerNotReady",
					})
				})
			}
			submit(accepted)
			f.sql.behind = true
			report, err = restart(c).Act(ctx)
			require.NoError(t, err)
			require.Equal(t, string(mvutypes.Upgrading), report.Phase)
			assert.Nil(t, meta.FindStatusCondition(f.status().Conditions, mvutypes.ConditionRestoredWritePoolerReady), "catch-up leaves the idle recovery observation behind")

			f.sql.behind = false
			f.calls = nil
			if scenario == "promotion while stopping" {
				blue := new(cnpgv1.Cluster)
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: "blue"}, blue))
				reportTestPublisher(blue, "blue-2", 2)
				require.NoError(t, c.Update(ctx, blue))
			}
			if scenario == "stop status writes conflict" {
				submit("")
				writes := 0
				writer := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
						writes++
						return apierrors.NewConflict(platformv1alpha1.GroupVersion.WithResource("postgresclusters").GroupResource(), obj.GetName(), errors.New("concurrent status update"))
					},
				})
				_, err = restart(writer).Act(ctx)
				require.True(t, apierrors.IsConflict(err), "every attempt to save the stop conflicts: %v", err)
				require.Greater(t, writes, 1)
				require.NoError(t, c.Get(ctx, f.runtime.key, parent))
				entry := parent.Status.PostgresMajorUpgradeStatus[0]
				require.Equal(t, string(mvutypes.Upgrading), *entry.Phase)
				require.Equal(t, int64(1), entry.BlueGreen.Switchover.Sequence)
				assert.NotContains(t, f.calls, "apply-fence")

				submit(accepted)
				f.sql.behind = true
				report, err = restart(c).Act(ctx)
				require.NoError(t, err)
				require.Equal(t, string(mvutypes.Upgrading), report.Phase, "the original request can resume catch-up before the stop is saved")
				f.sql.behind = false
			}
			newer := f.clock.Add(3 * time.Hour).Format(time.RFC3339)
			concurrent := scenario == "concurrent change while saving a window" || scenario == "concurrent change while saving a stop"
			if concurrent {
				if scenario == "concurrent change while saving a stop" {
					submit(retired)
				}
				writes := 0
				writer := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, writer client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						writes++
						switch writes {
						case 1:
							submit(newer)
						case 2:
							submit(accepted)
						}
						return writer.SubResource(subresource).Update(ctx, obj, opts...)
					},
				})
				report, err = restart(writer).Act(ctx)
				assert.Equal(t, 3, writes, "the replacement and restoration must each cause a resource version conflict")
			} else {
				replacement := retired
				switch scenario {
				case "removed request", "stop status writes conflict", "promotion while stopping":
					replacement = ""
				case "invalid request":
					replacement = "invalid"
				case "newer request":
					replacement = newer
				}
				submit(replacement)
				report, err = restart(c).Act(ctx)
			}
			require.NoError(t, err)
			assert.Equal(t, string(mvutypes.Failed), report.Phase)
			assert.Equal(t, "RetryRequestChanged", report.Reason)
			assert.True(t, report.Retry, "the saved stop schedules publisher diagnosis")
			require.Equal(t, new(1), report.Sleep)
			require.Equal(t, int64(1), f.status().Switchover.Sequence)
			assert.NotContains(t, f.calls, "apply-fence")
			if scenario == "promotion while stopping" {
				report, err = restart(c).DiagnoseRestoredPublisher(ctx)
				require.NoError(t, err)
				require.Equal(t, mvutypes.ReasonCandidateRebuildRequired, report.Reason)
				assert.False(t, report.Retry, "a confirmed promotion settles publisher diagnosis")
				require.True(t, meta.IsStatusConditionFalse(f.status().Conditions, mvutypes.ConditionRetryAvailable))
				return
			}
			if scenario == "invalid request" {
				require.NoError(t, restart(c).Prerequisites(ctx), "withdrawn retries must leave ordinary source reconciliation available")
			}
			for _, rejected := range []string{accepted, newer} {
				if rejected == newer && !concurrent && scenario != "newer request" {
					continue
				}
				submit(rejected)
				scheduled, err := restart(c).Schedule(ctx)
				require.NoError(t, err)
				assert.False(t, scheduled, "the discarded request cannot be replayed")
			}

			fresh := f.clock.Add(4 * time.Hour)
			submit(fresh.Format(time.RFC3339))
			scheduled, err := restart(c).Schedule(ctx)
			require.NoError(t, err)
			require.True(t, scheduled)
			report, err = restart(c).Act(ctx)
			require.NoError(t, err)
			assert.Equal(t, string(mvutypes.SwitchingOver), report.Phase)
			window := f.status().Switchover
			assert.Equal(t, int64(2), window.Sequence)
			assert.True(t, fresh.Equal(window.RetryRequestedAt.Time))
			assert.Nil(t, window.StartedAt, "fencing only runs after the new window is durably saved")
		})
	}
}

type restoredPoolerSQL struct {
	cutoverSQL
	probe func(context.Context, *cnpgv1.Cluster, string) (bool, error)
}

func (s restoredPoolerSQL) VerifyRestoredWritePooler(ctx context.Context, blue *cnpgv1.Cluster, host string) (bool, error) {
	return s.probe(ctx, blue, host)
}

func TestRestoredBlueReportsPublishedWritePoolerSeparately(t *testing.T) {
	f := newCutoverFixture(t)
	ctx, c := t.Context(), f.runtime.client
	require.NoError(t, appsv1.AddToScheme(c.Scheme()))
	parent := new(platformv1alpha1.PostgresCluster)
	require.NoError(t, c.Get(ctx, f.runtime.key, parent))
	parentOwner := *metav1.NewControllerRef(parent, platformv1alpha1.GroupVersion.WithKind("PostgresCluster"))
	const host = "blue-pooler-rw.default.svc.cluster.local"
	canonical := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "access", Namespace: parent.Namespace, OwnerReferences: []metav1.OwnerReference{parentOwner},
		Annotations: map[string]string{pgconninfo.AnnotationActiveEnvironment: "blue"}},
		Data: map[string]string{pgconninfo.KeyPoolerRWEndpoint: host}}
	require.NoError(t, c.Create(ctx, canonical))
	f.mutate(func(parent *platformv1alpha1.PostgresCluster, _ *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
		parent.Status.Resources = &platformv1alpha1.PostgresClusterResources{ConfigMapRef: &corev1.LocalObjectReference{Name: canonical.Name}}
	})
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.FenceVerifiedAt != nil
	})
	f.clock = f.status().Switchover.DeadlineAt.Add(time.Second)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.SourceFenceRestoredAt != nil
	})
	restored := f.status().Switchover.SourceFenceRestoredAt

	probes, backendWritable := 0, false
	var probeErr error
	f.runtime.sql = restoredPoolerSQL{cutoverSQL: f.sql, probe: func(_ context.Context, blue *cnpgv1.Cluster, endpoint string) (bool, error) {
		probes++
		assert.Equal(t, "blue", blue.Name)
		assert.Equal(t, host, endpoint)
		return backendWritable, probeErr
	}}
	diagnose := func() (reportRetry bool) {
		store := NewMajorUpgradeStateStore(newTestClusterStateStore(t, c, f.runtime.key))
		runtime := majorversionupgrade.NewMajorUpgradeUseCase(store, nil, nil, nil, nil, f.candidate, f.runtime)
		report, err := runtime.DiagnoseRestoredPublisher(ctx)
		require.NoError(t, err)
		return report.Retry
	}

	require.True(t, diagnose())
	unavailable := f.status()
	assert.Equal(t, restored, unavailable.Switchover.SourceFenceRestoredAt)
	assert.True(t, meta.IsStatusConditionFalse(unavailable.Conditions, mvutypes.ConditionRestoredWritePoolerReady))
	assert.True(t, meta.IsStatusConditionTrue(unavailable.Conditions, mvutypes.ConditionRetryAvailable), "the separate pooler observation does not gate publisher verification")
	assert.Zero(t, probes, "a missing pooler Service cannot be probed")

	pooler := &cnpgv1.Pooler{Name: "blue-pooler-rw", Namespace: parent.Namespace, UID: "pooler-uid", OwnerReferences: []metav1.OwnerReference{parentOwner},
		Spec:   cnpgv1.PoolerSpec{Cluster: cnpgv1.LocalObjectReference{Name: "blue"}, Type: cnpgv1.PoolerTypeRW, Instances: new(int32(1))},
		Status: cnpgv1.PoolerStatus{Phase: cnpgv1.PoolerPhaseActive, Instances: 1}}
	selector := map[string]string{"cnpg.io/poolerName": pooler.Name}
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(pooler, cnpgv1.SchemeGroupVersion.WithKind("Pooler"))}
	service := &corev1.Service{Name: pooler.Name, Namespace: pooler.Namespace, UID: "pooler-service-uid", OwnerReferences: owner,
		Spec: corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Name: "pgbouncer", Port: 5432, TargetPort: intstr.FromString("pgbouncer"), Protocol: corev1.ProtocolTCP}}}}
	deployment := &appsv1.Deployment{Name: pooler.Name, Namespace: pooler.Namespace, UID: "deployment-uid", Generation: 1, OwnerReferences: owner,
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{Labels: selector, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pgbouncer", Image: "pgbouncer:test", Ports: []corev1.ContainerPort{{Name: "pgbouncer", ContainerPort: 5432}}}}}}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}}
	for _, object := range []client.Object{pooler, service, deployment} {
		require.NoError(t, c.Create(ctx, object))
	}
	require.True(t, diagnose())
	assert.Equal(t, 1, probes)
	assert.True(t, meta.IsStatusConditionFalse(f.status().Conditions, mvutypes.ConditionRestoredWritePoolerReady), "the rollout alone cannot prove a writable backend")

	probeErr = errors.New("pooler rejected the operator probe")
	require.True(t, diagnose())
	condition := meta.FindStatusCondition(f.status().Conditions, mvutypes.ConditionRestoredWritePoolerReady)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionUnknown, condition.Status)
	probeErr = nil

	blue := new(cnpgv1.Cluster)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: "blue"}, blue))
	reportTestPublisher(blue, "blue-2", 2)
	require.NoError(t, c.Update(ctx, blue))
	require.True(t, diagnose(), "pooler readiness is observed even when green requires a rebuild")
	require.NotNil(t, f.status().RebuildRequired)
	backendWritable = true
	require.False(t, diagnose())
	recovered := f.status()
	assert.True(t, meta.IsStatusConditionTrue(recovered.Conditions, mvutypes.ConditionRestoredWritePoolerReady))
	assert.Equal(t, restored, recovered.Switchover.SourceFenceRestoredAt)
	assert.Equal(t, int64(1), recovered.Switchover.Sequence)
	require.NoError(t, c.Get(ctx, f.runtime.key, parent))
	entry := parent.Status.PostgresMajorUpgradeStatus[0]
	failure := meta.FindStatusCondition(entry.Conditions, mvutypes.ConditionMajorUpgradeTerminalFailure)
	require.NotNil(t, failure)
	assert.Equal(t, mvutypes.ReasonCandidateRebuildRequired, failure.Reason, "a pooler-only write must preserve the upgrade failure")
}
