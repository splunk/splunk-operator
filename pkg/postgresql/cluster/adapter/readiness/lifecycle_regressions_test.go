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
	"testing"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestPublicationRejectsDependencyEventsDuringReceiptValidation(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	first := &corev1.Secret{Name: "first", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
	second := &corev1.Secret{Name: "second", Namespace: parent.Namespace}
	require.NoError(t, c.Create(t.Context(), first))
	require.NoError(t, c.Create(t.Context(), second))
	invalidate := false
	r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if key.Name == second.Name && invalidate {
			invalidate = false
			for _, value := range []string{"B", "A"} {
				before := first.DeepCopy()
				first.Data["password"] = []byte(value)
				require.NoError(t, c.Update(ctx, first))
				require.True(t, DependencyPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: first}))
				require.Len(t, r.MapDependency(ctx, first), 1)
			}
		}
		return reader.Get(ctx, key, obj, opts...)
	}})
	inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls.Add(1)
		for _, secret := range []*corev1.Secret{first, second} {
			require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
		}
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		assert.NotEqual(t, "Ready", obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.State, "a recorded revision change must be checked after all receipts")
		return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}})
	invalidate = true
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.Equal(t, "InputsChanged", parent.Status.BlueGreenReadiness.Reason)
	assert.EqualValues(t, 1, calls.Load())
}

func TestParentReadinessProjectionIgnoresSchedulingAndTracksConsumedInputs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*platformv1alpha1.PostgresCluster)
		wantInvalid bool
	}{
		{name: "backup schedule", change: func(p *platformv1alpha1.PostgresCluster) {
			p.Status.BackupStatus = &platformv1alpha1.BackupStatus{ObjectStore: &platformv1alpha1.ObjectStoreBackupStatus{LastScheduleTime: new(metav1.Now()), NextScheduleTime: new(metav1.Now())}}
		}},
		{name: "unrelated annotation", change: func(p *platformv1alpha1.PostgresCluster) { p.Annotations["bookkeeping"] = "updated" }},
		{name: "Ready explanation", change: func(p *platformv1alpha1.PostgresCluster) {
			p.Status.Conditions[0].Message = "refreshed"
			p.Status.Conditions[0].LastTransitionTime = metav1.Now()
		}},
		{name: "Ready false", change: func(p *platformv1alpha1.PostgresCluster) { p.Status.Conditions[0].Status = metav1.ConditionFalse }, wantInvalid: true},
		{name: "stale generation", change: func(p *platformv1alpha1.PostgresCluster) { p.Status.ObservedGeneration = new(int64(2)) }, wantInvalid: true},
		{name: "provider", change: func(p *platformv1alpha1.PostgresCluster) {
			p.Status.ProvisionerRef = &corev1.ObjectReference{Name: "replacement", UID: "replacement"}
		}, wantInvalid: true},
		{name: "ownership", change: func(p *platformv1alpha1.PostgresCluster) {
			p.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		}, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, c, parent, _, calls := pollerFixture(t)
			parent.Status.Phase = new("Ready")
			parent.Status.ObservedGeneration = new(parent.Generation)
			parent.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: parent.Generation}}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(parent), &platformv1alpha1.PostgresCluster{}))
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			before := parent.DeepCopy()
			tc.change(parent)
			// Metadata changes use the ordinary resource endpoint; status uses its own endpoint.
			if tc.name == "unrelated annotation" {
				require.NoError(t, c.Update(t.Context(), parent))
			} else {
				require.NoError(t, c.Status().Update(t.Context(), parent))
			}
			assert.Equal(t, tc.wantInvalid, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			want := "Ready"
			if tc.wantInvalid {
				want = "Unknown"
			}
			assert.Equal(t, want, parent.Status.BlueGreenReadiness.State)
			_, err = p.observe(t.Context(), key)
			require.NoError(t, err)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestPollerCancelsOwnedInspectionWithoutLosingCompletionOrCadence(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "ownership begins and ends before publication"
		if shutdown {
			name = "manager shutdown"
		}
		t.Run(name, func(t *testing.T) {
			p, r, c, parent, _, calls := pollerFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			cancelled := make(chan struct{})
			release := make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			r.Inspector = readinessInspectFunc(func(ctx context.Context, _ *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				close(started)
				<-ctx.Done()
				close(cancelled)
				<-release
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})
			type outcome struct {
				delay time.Duration
				err   error
			}
			done := make(chan outcome, 1)
			key := client.ObjectKeyFromObject(parent)
			go func() { delay, err := p.observe(ctx, key); done <- outcome{delay, err} }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("inspector did not start")
			}
			if shutdown {
				cancel()
			} else {
				before := parent.DeepCopy()
				parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
				require.NoError(t, c.Status().Update(t.Context(), parent))
				require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
			}
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				cancel()
				close(release)
				<-done
				t.Fatal("observed takeover must cancel the running inspection")
			}
			if !shutdown {
				// Release ownership before the inspector returns. The completed
				// cancellation must survive without publication's ownership guard.
				parent.Status.PostgresMajorUpgradeStatus = nil
				require.NoError(t, c.Status().Update(t.Context(), parent))
			}
			close(release)
			result := <-done
			assert.Nil(t, r.active, "completed/cancelled scans must release their registration")
			if shutdown {
				require.ErrorIs(t, result.err, context.Canceled)
				assert.Nil(t, r.pendingObservation(key))
				return
			}
			require.NoError(t, result.err)
			assert.Equal(t, readinesscore.Interval, result.delay)
			pending := r.pendingObservation(key)
			require.NotNil(t, pending)
			assert.Equal(t, "UpgradeInProgress", pending.result.Reason)
			require.NotNil(t, pending.result.LastCheckedAt)
			_, err := r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
			_, err = p.observe(t.Context(), key)
			require.NoError(t, err)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestObservationCancellationIsBoundToParentUIDAndRegistration(t *testing.T) {
	_, r, _, parent, _, _ := pollerFixture(t)
	ctx, finishOld := r.observationContext(t.Context(), parent)
	defer finishOld()
	old := parent.DeepCopy()
	old.UID = "old-parent"
	old.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
	r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: old.DeepCopy(), ObjectNew: old})
	r.ParentPredicate().Delete(event.DeleteEvent{Object: old})
	assert.NoError(t, ctx.Err(), "late old-UID events cannot cancel replacement work")

	other := parent.DeepCopy()
	other.Name = "other"
	other.Status.PostgresMajorUpgradeStatus = old.Status.PostgresMajorUpgradeStatus
	r.cancelOwnedObservation(other)
	assert.NoError(t, ctx.Err(), "ownership on another cluster cannot cancel this worker")

	newCtx, finishNew := r.observationContext(t.Context(), parent)
	defer finishNew()
	finishOld()
	r.ParentPredicate().Delete(event.DeleteEvent{Object: parent})
	assert.ErrorIs(t, context.Cause(newCtx), readinesscore.ErrObservationSuspended, "late cleanup cannot unregister newer work; a matching delete cancels it")
}
