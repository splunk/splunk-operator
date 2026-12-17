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

package readiness

import (
	"context"
	"errors"
	"testing"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestOwnershipReleaseRefreshesExplanationWithoutRechecking(t *testing.T) {
	for _, mode := range []string{"persisted", "pending", "restart", "completed with cleanup", "no completed scan", "no completed scan with cleanup"} {
		t.Run(mode, func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			noCompletedScan := mode == "no completed scan" || mode == "no completed scan with cleanup"
			var err error
			initialCalls := 0
			if !noCompletedScan {
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				initialCalls = 1
			}
			require.NoError(t, c.Get(t.Context(), key, parent))
			before := parent.DeepCopy()
			clock.Step(time.Second)
			parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading"), Strategy: new("blueGreen")}}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
			_, err = p.observe(t.Context(), key)
			require.NoError(t, err)
			withdrawn := r.pendingObservation(key).result.DeepCopy()
			if mode != "pending" && !noCompletedScan {
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
			}
			require.NoError(t, c.Get(t.Context(), key, parent))
			before = parent.DeepCopy()
			clock.Step(time.Minute)
			parent.Status.PostgresMajorUpgradeStatus[0].Phase = new("Completed")
			stillOwned := mode == "completed with cleanup" || mode == "no completed scan with cleanup"
			if stillOwned {
				parent.Status.PostgresMajorUpgradeStatus[0].BlueGreen = &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: "attempt", Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaning}}
			}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			require.Equal(t, stillOwned, mvutypes.ReadinessSuspended(parent), "valid lifecycle fixture")
			if mode == "restart" {
				r = &Observer{Client: c, APIReader: c, Inspector: r.Inspector, Now: clock.Now}
				p = NewPoller(r, PollerOptions{Clock: clock})
				r.ParentPredicate().Create(event.CreateEvent{Object: parent})
			} else {
				require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
			}
			if !noCompletedScan {
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
			}
			var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
			if noCompletedScan {
				r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
					return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}})
			}
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			status := parent.Status.BlueGreenReadiness
			assert.Equal(t, "Unknown", status.State)
			if stillOwned {
				assert.Equal(t, "UpgradeInProgress", status.Reason)
			} else {
				assert.Equal(t, "InputsChanged", status.Reason)
				assert.NotEqual(t, withdrawn.Message, status.Message)
				if noCompletedScan {
					assert.Equal(t, "Relevant observation inputs changed; the next regular observation will recheck prerequisites.", status.Message)
				}
			}
			if noCompletedScan {
				assert.Nil(t, status.LastCheckedAt, "publication cannot manufacture a completed scan")
				require.Len(t, attempts, 1)
				assert.Equal(t, status.State, attempts[0].State)
				assert.Equal(t, status.Reason, attempts[0].Reason, "the first attempted status must already have the current explanation")
				assert.Equal(t, status.Message, attempts[0].Message)
				assert.Nil(t, attempts[0].LastCheckedAt)
				assert.True(t, withdrawn.ValidUntil.Equal(attempts[0].ValidUntil))
			} else {
				assert.True(t, withdrawn.LastCheckedAt.Equal(status.LastCheckedAt))
			}
			assert.True(t, withdrawn.ValidUntil.Equal(status.ValidUntil))
			assert.EqualValues(t, initialCalls, calls.Load())
			patches := 0
			r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patches++
				return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			assert.Zero(t, patches, "identical release reconciliation must not patch again")
			if noCompletedScan {
				require.NoError(t, c.Get(t.Context(), key, parent))
				assert.Nil(t, parent.Status.BlueGreenReadiness.LastCheckedAt)
				assert.True(t, withdrawn.ValidUntil.Equal(parent.Status.BlueGreenReadiness.ValidUntil))
				assert.EqualValues(t, 0, calls.Load())
			}
			if !stillOwned {
				clock.Step(readinesscore.Delay(parent, clock.Now()))
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key, parent))
				assert.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State, "a genuinely new scan may establish readiness")
				assert.EqualValues(t, initialCalls+1, calls.Load())
			}
		})
	}
}

func TestUnclockedOwnershipReleaseRetriesUseCurrentExplanation(t *testing.T) {
	for _, failure := range []string{"conflict", "unavailable"} {
		for _, reacquire := range []bool{false, true} {
			t.Run(failure+"/"+map[bool]string{false: "released", true: "reacquired"}[reacquire], func(t *testing.T) {
				p, r, c, parent, clock, calls := pollerFixture(t)
				key := client.ObjectKeyFromObject(parent)
				parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
				require.NoError(t, c.Status().Update(t.Context(), parent))
				_, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				pending := r.pendingObservation(key)
				original := pending.result.DeepCopy()
				require.Nil(t, original.LastCheckedAt)
				clock.Step(time.Minute)
				parent.Status.PostgresMajorUpgradeStatus[0].Phase = new("Completed")
				require.NoError(t, c.Status().Update(t.Context(), parent))
				var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
				r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
					if len(attempts) == 1 {
						if reacquire {
							parent.Status.PostgresMajorUpgradeStatus[0].Phase = new("Upgrading")
							require.NoError(t, c.Status().Update(ctx, parent))
						}
						if failure == "conflict" {
							return apierrors.NewConflict(schema.GroupResource{Resource: "postgresclusters"}, parent.Name, errors.New("fixture rejected unclocked withdrawal"))
						}
						return apierrors.NewServiceUnavailable("fixture rejected unclocked withdrawal")
					}
					return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}})
				_, err = r.Apply(t.Context(), key)
				if failure == "unavailable" {
					require.True(t, apierrors.IsServiceUnavailable(err))
					clock.Step(time.Minute)
					_, err = r.Apply(t.Context(), key)
				}
				require.NoError(t, err)
				require.Len(t, attempts, 2)
				assert.Equal(t, "InputsChanged", attempts[0].Reason)
				assert.Equal(t, "Relevant observation inputs changed; the next regular observation will recheck prerequisites.", attempts[0].Message)
				want := "InputsChanged"
				if reacquire {
					want = "UpgradeInProgress"
				}
				assert.Equal(t, want, attempts[1].Reason)
				for _, attempt := range attempts {
					assert.Equal(t, "Unknown", attempt.State)
					assert.Nil(t, attempt.LastCheckedAt)
					assert.True(t, original.ValidUntil.Equal(attempt.ValidUntil))
				}
				assert.Equal(t, original, pending.result, "receipt remains immutable")
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				assert.Len(t, attempts, 2, "unchanged retry must not rewrite the explanation")
				assert.EqualValues(t, 0, calls.Load())
			})
		}
	}
}

func TestRejectedWithdrawalCannotReviveScanWhenInputsReturn(t *testing.T) {
	for _, failure := range []string{"conflict", "unavailable"} {
		for _, changed := range []string{"parent", "dependency", "ownership", "unchanged control"} {
			t.Run(failure+"/"+changed, func(t *testing.T) {
				p, r, c, parent, clock, calls := pollerFixture(t)
				parent.Status.Phase = new("Ready")
				require.NoError(t, c.Status().Update(t.Context(), parent))
				key := client.ObjectKeyFromObject(parent)
				secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
				require.NoError(t, c.Create(t.Context(), secret))
				inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
					calls.Add(1)
					require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
					return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18"}
				})
				_, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				pending := r.pendingObservation(key)
				original := pending.result.DeepCopy()
				switch changed {
				case "parent":
					parent.Status.Phase = new("Provisioning")
					require.NoError(t, c.Status().Update(t.Context(), parent))
				case "ownership":
					parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
					require.NoError(t, c.Status().Update(t.Context(), parent))
				case "dependency":
					secret.Data["password"] = []byte("B")
					require.NoError(t, c.Update(t.Context(), secret))
				}
				var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
				r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
					if len(attempts) == 1 {
						// Reject before writing; restore original values without any watch.
						if changed == "dependency" {
							secret.Data["password"] = []byte("A")
							require.NoError(t, c.Update(ctx, secret))
						} else {
							parent.Status.Phase, parent.Status.PostgresMajorUpgradeStatus = new("Ready"), nil
							require.NoError(t, c.Status().Update(ctx, parent))
						}
						if failure == "conflict" {
							return apierrors.NewConflict(schema.GroupResource{Resource: "postgresclusters"}, parent.Name, errors.New("fixture rejected write"))
						}
						return apierrors.NewServiceUnavailable("fixture rejected write")
					}
					return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}})
				_, err = r.Apply(t.Context(), key)
				if failure == "unavailable" {
					require.True(t, apierrors.IsServiceUnavailable(err))
					assert.Same(t, pending, r.pendingObservation(key))
					assert.Equal(t, original, pending.result, "scan result remains immutable")
					clock.Step(time.Minute)
					_, err = r.Apply(t.Context(), key)
				}
				require.NoError(t, err)
				require.Len(t, attempts, 2)
				want := "Unknown"
				if changed == "unchanged control" {
					want = "Ready"
				}
				for _, attempt := range attempts {
					assert.Equal(t, want, attempt.State, "no positive patch once this scan is known stale")
				}
				require.NoError(t, c.Get(t.Context(), key, parent))
				assert.Equal(t, want, parent.Status.BlueGreenReadiness.State)
				assert.True(t, original.LastCheckedAt.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
				assert.True(t, attempts[0].ValidUntil.Equal(parent.Status.BlueGreenReadiness.ValidUntil), "retry must keep the earliest expiry")
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				assert.Len(t, attempts, 2)
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
				assert.EqualValues(t, 1, calls.Load())
				clock.Step(readinesscore.Delay(parent, clock.Now()))
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key, parent))
				assert.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State, "withdrawal cannot poison a genuinely new scan")
				assert.EqualValues(t, 2, calls.Load())
			})
		}
	}
}

func TestSuspensionOnlyMailboxPreservesEarlierFailedWithdrawal(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	parent.Status.Phase = new("Ready")
	require.NoError(t, c.Status().Update(t.Context(), parent))
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	parent.Status.Phase = new("Provisioning")
	require.NoError(t, c.Status().Update(t.Context(), parent))
	var first *platformv1alpha1.PostgresBlueGreenReadinessStatus
	r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		first = obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy()
		return apierrors.NewServiceUnavailable("fixture rejected write")
	}})
	_, err = r.Apply(t.Context(), key)
	require.True(t, apierrors.IsServiceUnavailable(err))
	old := r.pendingObservation(key)
	clock.Step(time.Minute)
	parent.Status.Phase = new("Ready")
	parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	current := r.pendingObservation(key)
	require.NotSame(t, old, current)
	r.acknowledge(old)
	assert.Same(t, current, r.pendingObservation(key))
	r.Client = c
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.True(t, first.ValidUntil.Equal(parent.Status.BlueGreenReadiness.ValidUntil), "suspension derivative cannot extend known withdrawal")
	assert.True(t, first.LastCheckedAt.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
	assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
	assert.EqualValues(t, 1, calls.Load(), "suspension derivative performs no SQL")
}

func TestSameScanWithdrawalRecordedDuringReceiptsPreventsPositiveAttempt(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace}
	require.NoError(t, c.Create(t.Context(), secret))
	inject := false
	r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Secret); ok && inject {
			inject = false
			clock.Step(time.Minute)
			current := &platformv1alpha1.PostgresCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(parent), current))
			current.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
			require.NoError(t, c.Status().Update(ctx, current))
			_, err := p.observe(ctx, client.ObjectKeyFromObject(parent))
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(parent), current))
			current.Status.PostgresMajorUpgradeStatus = nil
			require.NoError(t, c.Status().Update(ctx, current))
		}
		return reader.Get(ctx, key, obj, opts...)
	}})
	inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls.Add(1)
		require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		assert.Equal(t, "Unknown", obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.State, "a same-scan withdrawal arriving during receipt reads must be observed before every positive attempt")
		return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}})
	inject = true
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
	assert.EqualValues(t, 1, calls.Load())
}

func TestLateWithdrawalSharesSameScanStateButNotNewUID(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	old := r.pendingObservation(key)
	decision := readinesscore.Invalidate(old.result, clock.Now(), "InputsChanged", "Fixture input changed.")
	clock.Step(time.Minute)
	parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	current := r.pendingObservation(key)
	require.NotSame(t, old, current)
	r.rememberWithdrawal(old, decision)
	assert.True(t, decision.ValidUntil.Equal(r.resultForPublication(current).ValidUntil), "late old publisher updates the same completed scan")
	r.acknowledge(old)
	assert.Same(t, current, r.pendingObservation(key))

	require.NoError(t, c.Delete(t.Context(), parent))
	replacement := parent.DeepCopy()
	replacement.ResourceVersion, replacement.UID = "", "replacement"
	replacement.Status = platformv1alpha1.PostgresClusterStatus{}
	require.NoError(t, c.Create(t.Context(), replacement))
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	newScan := r.pendingObservation(key)
	require.Equal(t, replacement.UID, newScan.parent.UID)
	r.rememberWithdrawal(old, decision)
	r.acknowledge(old)
	assert.Same(t, newScan, r.pendingObservation(key))
	assert.Equal(t, "Ready", r.resultForPublication(newScan).State)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, replacement))
	assert.Equal(t, "Ready", replacement.Status.BlueGreenReadiness.State)
	assert.EqualValues(t, 2, calls.Load())
}

func TestFailedSyntheticWithdrawalRemainsPendingAcrossRetry(t *testing.T) {
	for _, name := range []string{"provider restored without watch", "watched operational change", "revalidation unavailable"} {
		watched := name == "watched operational change"
		readerFailure := name == "revalidation unavailable"
		t.Run(name, func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			parent.Status.Phase = new("Ready")
			parent.Status.ProvisionerRef = &corev1.ObjectReference{Name: parent.Name, UID: "provider-old"}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace}
			require.NoError(t, c.Create(t.Context(), secret))
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", ObservedProvisionerUID: "provider-old"}
			})
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.Nil(t, r.pendingObservation(key))
			require.NoError(t, c.Get(t.Context(), key, parent))
			require.False(t, advisoryInputsInvalid(parent), "healthy persisted readiness fixture")
			clock.Step(time.Second)
			before := parent.DeepCopy()
			if watched {
				parent.Status.Phase = new("Provisioning")
			} else {
				parent.Status.ProvisionerRef.UID = "provider-new"
			}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			if watched {
				require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
			}
			firstExpiry := readinesscore.Invalidate(parent.Status.BlueGreenReadiness, clock.Now(), "InputsChanged", "Fixture change.").ValidUntil
			if readerFailure {
				reads := 0
				r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
						reads++
						if reads == 2 {
							parent.Status.ProvisionerRef.UID = "provider-old"
							require.NoError(t, c.Status().Update(ctx, parent))
							return apierrors.NewServiceUnavailable("fixture failed parent revalidation before Patch")
						}
					}
					return reader.Get(ctx, key, obj, opts...)
				}})
			}
			var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
			r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
				if len(attempts) == 1 && !readerFailure {
					return apierrors.NewServiceUnavailable("fixture rejected synthetic withdrawal")
				}
				return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			_, err = r.Apply(t.Context(), key)
			require.True(t, apierrors.IsServiceUnavailable(err))
			assert.NotNil(t, r.pendingObservation(key), "retain known withdrawal before publication can fail")
			assert.True(t, r.dependencies[key].inputs[readinessDependency(secret)], "synthetic retention must preserve the dependency index")
			require.NoError(t, c.Get(t.Context(), key, parent))
			require.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State, "failed write did not commit")
			clock.Step(time.Minute)
			if !watched {
				parent.Status.ProvisionerRef.UID = "provider-old"
				require.NoError(t, c.Status().Update(t.Context(), parent))
				require.False(t, advisoryInputsInvalid(parent), "raw current inputs match again without a watch")
			}
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State, "known-stale persisted evidence must still be withdrawn")
			assert.True(t, firstExpiry.Equal(parent.Status.BlueGreenReadiness.ValidUntil), "synthetic retry preserves the first detected expiry")
			assert.EqualValues(t, 1, calls.Load())
			assert.True(t, r.dependencies[key].inputs[readinessDependency(secret)])
		})
	}
}

func TestSyntheticInvalidationRespectsConcurrentScanScope(t *testing.T) {
	for _, mode := range []string{"same completion", "newer completion", "replacement UID"} {
		t.Run(mode, func(t *testing.T) {
			p, r, c, parent, clock, _ := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			old := r.pendingObservation(key)
			synthetic := &pendingReadinessObservation{parent: old.parent.DeepCopy(), result: readinesscore.Invalidate(old.result, clock.Now(), "InputsChanged", "Fixture mismatch."), snapshot: newReadinessSnapshotClient(c, c)}
			if mode == "newer completion" {
				clock.Step(readinesscore.Interval)
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
			} else if mode == "replacement UID" {
				require.NoError(t, c.Delete(t.Context(), parent))
				parent.ResourceVersion, parent.UID = "", "replacement"
				require.NoError(t, c.Create(t.Context(), parent))
				_, err = p.observe(t.Context(), key)
				require.NoError(t, err)
			}
			current := r.pendingObservation(key)
			registered := r.retainInvalidation(synthetic)
			if mode == "same completion" {
				assert.Same(t, current, registered)
				assert.Same(t, old.snapshot, registered.snapshot, "keep the real scan snapshot")
				assert.Equal(t, "Unknown", r.resultForPublication(current).State)
			} else {
				assert.Nil(t, registered, "obsolete invalidation cannot take over a newer completion or UID")
				r.acknowledge(old)
				assert.Same(t, current, r.pendingObservation(key))
				assert.Equal(t, "Ready", r.resultForPublication(current).State)
			}
		})
	}
}
