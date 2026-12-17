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
	"sync/atomic"
	"testing"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func pollerFixture(t *testing.T) (*Poller, *Observer, client.WithWatch, *platformv1alpha1.PostgresCluster, *clocktesting.FakeClock, *atomic.Int32) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent", Generation: 3, Annotations: map[string]string{"input": "A"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent).WithStatusSubresource(parent).Build()
	clock := clocktesting.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	calls := &atomic.Int32{}
	observer := &Observer{Client: c, APIReader: c, Now: clock.Now, Inspector: readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls.Add(1)
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", Reason: "PrerequisitesPassed"}
	})}
	return NewPoller(observer, PollerOptions{Clock: clock}), observer, c, parent, clock, calls
}

func TestPublishedReceiptCoversInputRevisionAfterEarlierRead(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	r.registerParent(parent)
	r.markInvalid(parent)
	earlierRevision, _ := r.invalid(parent)

	// Force the handoff window: an event and a complete new observation arrive
	// after Apply has read invalidation state, before it borrows the receipt.
	before := parent.DeepCopy()
	parent.Spec.Instances = new(int32(2))
	require.NoError(t, c.Update(t.Context(), parent))
	require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	receipt := r.pendingObservation(key)
	require.NotNil(t, receipt)
	require.Greater(t, receipt.revision, earlierRevision)

	published, err := r.publish(t.Context(), c, receipt)
	require.NoError(t, err)
	r.acknowledge(published)
	r.handledRevision(parent, earlierRevision)

	// A queued follow-up must retain the fresh Ready that covered the event,
	// without another SQL observation or an artificial 15-minute Unknown.
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), key, fresh))
	require.NotNil(t, fresh.Status.BlueGreenReadiness)
	assert.Equal(t, "Ready", fresh.Status.BlueGreenReadiness.State)
	assert.True(t, receipt.result.LastCheckedAt.Equal(fresh.Status.BlueGreenReadiness.LastCheckedAt))
	assert.EqualValues(t, 1, calls.Load())
}

func TestPollerQueuedReadyCannotSurviveNewerInputRevision(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	receipt := r.pendingObservation(key)
	require.NotNil(t, receipt)
	secret := &corev1.Secret{Name: "credentials", Namespace: parent.Namespace, UID: "credentials", Data: map[string][]byte{"password": []byte("A")}}
	require.NoError(t, c.Create(t.Context(), secret))
	snapshot := newReadinessSnapshotClient(c, c)
	require.NoError(t, snapshot.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{}))
	receipt = &pendingReadinessObservation{parent: parent.DeepCopy(), result: receipt.result, snapshot: snapshot, revision: r.revision(parent)}
	r.retainObservation(receipt)
	for _, value := range []string{"B", "A"} {
		secret.Data["password"] = []byte(value)
		require.NoError(t, c.Update(t.Context(), secret))
		require.Len(t, r.MapDependency(t.Context(), secret), 1)
	}
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), key, fresh))
	assert.Equal(t, "Unknown", fresh.Status.BlueGreenReadiness.State)
	assert.Equal(t, "InputsChanged", fresh.Status.BlueGreenReadiness.Reason)
	assert.True(t, receipt.result.LastCheckedAt.Equal(fresh.Status.BlueGreenReadiness.LastCheckedAt))
	delay, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, readinesscore.Interval, delay)
	assert.EqualValues(t, 1, calls.Load(), "invalidation cannot trigger another SQL observation")
	clock.Step(readinesscore.Interval)
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, fresh))
	assert.Equal(t, "Ready", fresh.Status.BlueGreenReadiness.State)
}

func TestPollerOldAcknowledgementAndDeleteCannotEraseReplacement(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	old := r.pendingObservation(key)
	require.NoError(t, c.Delete(t.Context(), parent))
	replacement := parent.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.UID = "replacement"
	require.NoError(t, c.Create(t.Context(), replacement))
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	current := r.pendingObservation(key)
	require.NotNil(t, current)
	require.Equal(t, replacement.UID, current.parent.UID)
	r.ParentPredicate().Delete(event.DeleteEvent{Object: parent})
	r.acknowledge(old)
	r.handledRevision(parent, 1)
	_, oldHandled := r.handled[identity(parent)]
	assert.False(t, oldHandled, "obsolete acknowledgement cannot recreate cleaned bookkeeping")
	assert.Same(t, current, r.pendingObservation(key))
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load(), "replacement cadence survives a late old delete")
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), key, fresh))
	assert.Equal(t, "Ready", fresh.Status.BlueGreenReadiness.State)
}

func TestPollerFullChannelRetainsReceiptWithoutRepeatingSQL(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	second := parent.DeepCopy()
	second.ResourceVersion = ""
	second.Name, second.UID = "second", "second"
	require.NoError(t, c.Create(t.Context(), second))
	for _, object := range []*platformv1alpha1.PostgresCluster{parent, second} {
		_, err := p.observe(t.Context(), client.ObjectKeyFromObject(object))
		require.NoError(t, err)
	}
	assert.True(t, p.notify(client.ObjectKeyFromObject(parent)))
	assert.False(t, p.notify(client.ObjectKeyFromObject(second)))
	pending := r.pendingObservation(client.ObjectKeyFromObject(second))
	_, err := p.observe(t.Context(), client.ObjectKeyFromObject(second))
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())
	assert.Same(t, pending, r.pendingObservation(client.ObjectKeyFromObject(second)))
	first := <-p.Events()
	assert.Empty(t, first.Object.(*platformv1alpha1.PostgresCluster).Spec.Class)
	assert.Nil(t, first.Object.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness)
	require.True(t, p.notify(client.ObjectKeyFromObject(second)))
	assert.Equal(t, "second", (<-p.Events()).Object.GetName())
}

func TestPollerExpiredDeliveryDoesNotRefreshObservation(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	clock.Step(readinesscore.Interval)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), key, fresh))
	assert.Nil(t, fresh.Status.BlueGreenReadiness, "expired mailbox cannot publish or refresh Ready")
	assert.EqualValues(t, 1, calls.Load())
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())
}

func TestObservationReceiptValidationSharesMonitorBudget(t *testing.T) {
	for _, cancelDuringReceipt := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "cancelled final receipt"}[cancelDuringReceipt], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			snapshot := &readinessSnapshotClient{checks: []func(context.Context) (bool, error){func(context.Context) (bool, error) {
				if cancelDuringReceipt {
					cancel()
				}
				return true, nil
			}}}
			inspector := receiptInspector{snapshot: snapshot, Inspector: readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})}
			result, _ := readinesscore.NewMonitor(inspector, time.Now).Observe(ctx, &platformv1alpha1.PostgresCluster{})
			require.NotNil(t, result.LastCheckedAt)
			if cancelDuringReceipt {
				assert.Equal(t, "Unknown", result.State)
				assert.Equal(t, "ObservationTimedOut", result.Reason)
			} else {
				assert.Equal(t, "Ready", result.State)
			}
		})
	}
}

func TestPollerSuspendedReceiptWithoutCompletionResumesWhenOwnershipEnds(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	require.NotNil(t, r.pendingObservation(key))
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.Nil(t, parent.Status.BlueGreenReadiness.LastCheckedAt)
	assert.Equal(t, "UpgradeInProgress", parent.Status.BlueGreenReadiness.Reason)
	assert.Zero(t, calls.Load())
	parent.Status.PostgresMajorUpgradeStatus = nil
	require.NoError(t, c.Status().Update(t.Context(), parent))
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())
}

func TestPollerStartupRetryScopeLazyQueueAndCancellation(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	second := parent.DeepCopy()
	second.ResourceVersion = ""
	second.Name, second.UID = "second", "second"
	require.NoError(t, c.Create(t.Context(), second))
	outside := parent.DeepCopy()
	outside.ResourceVersion = ""
	outside.Namespace, outside.UID = "outside", "outside"
	require.NoError(t, c.Create(t.Context(), outside))
	var lists, factories atomic.Int32
	retries := make(chan struct{}, 4)
	reader := interceptor.NewClient(c, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if lists.Add(1) == 1 {
			return errors.New("temporary discovery failure")
		}
		return c.List(ctx, list, append(opts, client.InNamespace(parent.Namespace))...)
	}})
	p = NewPoller(r, PollerOptions{Reader: reader, Clock: clock, NewQueue: func() workqueue.TypedRateLimitingInterface[reconcile.Request] {
		factories.Add(1)
		queue := workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](), workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{Clock: clock})
		return &pollerRetryQueue{TypedRateLimitingInterface: queue, retries: retries}
	}})
	p.Schedule(client.ObjectKeyFromObject(parent))
	assert.Zero(t, factories.Load(), "standby construction/scheduling must not start a queue goroutine")
	assert.True(t, p.NeedLeaderElection())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx) }()
	require.Eventually(t, func() bool { return lists.Load() == 1 && clock.Waiters() >= 2 }, time.Second, time.Millisecond)
	clock.Step(time.Second)
	require.Eventually(t, func() bool { return calls.Load() == 2 }, time.Second, time.Millisecond)
	assert.Len(t, p.events, 1, "a full outward channel cannot block another SQL observation")
	assert.EqualValues(t, 1, factories.Load())
	select {
	case <-retries:
	case <-time.After(time.Second):
		t.Fatal("full channel did not schedule notification retry")
	}
	first := <-p.events
	assert.Equal(t, parent.Name, first.Object.GetName())
	clock.Step(time.Second)
	require.Eventually(t, func() bool { return len(p.events) == 1 }, time.Second, time.Millisecond)
	assert.EqualValues(t, 2, calls.Load(), "channel recovery must deliver without SQL rescan")
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("poller did not stop with full channel")
	}
	assert.True(t, p.queue.ShuttingDown())
	p.Schedule(client.ObjectKeyFromObject(parent))
}

func TestPollerCacheSyncCancellationDoesNotDiscover(t *testing.T) {
	p, r, _, parent, _, calls := pollerFixture(t)
	entered := make(chan struct{})
	p = NewPoller(r, PollerOptions{WaitForCacheSync: func(ctx context.Context) bool { close(entered); <-ctx.Done(); return false }})
	p.Schedule(client.ObjectKeyFromObject(parent))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx) }()
	<-entered
	cancel()
	require.NoError(t, <-done)
	assert.Zero(t, calls.Load())
}

func TestStaleMailboxCannotSwallowInvalidationOrSuspensionOfNewerStatus(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalidation", true: "lifecycle ownership"}[owned], func(t *testing.T) {
			p, r, c, parent, clock, _ := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			clock.Step(2 * time.Minute)
			checked := metav1.NewTime(clock.Now())
			parent.Status.BlueGreenReadiness = &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: &checked, ValidUntil: new(metav1.NewTime(clock.Now().Add(readinesscore.Interval))), ObservedGeneration: new(parent.Generation)}
			reason := "InputsChanged"
			if owned {
				parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
				reason = "UpgradeInProgress"
			} else {
				r.markInvalid(parent)
			}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
			assert.Equal(t, reason, parent.Status.BlueGreenReadiness.Reason)
			assert.True(t, checked.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
		})
	}
}

func TestInvalidationDuringPublicationSurvivesForFollowUp(t *testing.T) {
	p, r, c, parent, _, _ := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	var writes []string
	invalidate := true
	r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		if invalidate {
			invalidate = false
			r.markInvalid(parent)
		}
		writes = append(writes, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.State)
		return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}})
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	_, invalid := r.invalid(parent)
	require.True(t, invalid, "an event during an in-flight API write must remain unhandled")
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, []string{"Ready", "Unknown"}, writes, "in-flight write is followed by invalidation and old Ready is not restored")
}

func TestObservationCompletingAfterPublishedInvalidationCannotRestoreReady(t *testing.T) {
	p, r, c, parent, _, _ := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	r.Inspector = readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		close(started)
		<-release
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})
	finished := make(chan error, 1)
	go func() { _, err := p.observe(t.Context(), key); finished <- err }()
	<-started
	r.markInvalid(parent)
	_, err := r.Apply(t.Context(), key)
	require.NoError(t, err)
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), key, fresh))
	require.Equal(t, "Unknown", fresh.Status.BlueGreenReadiness.State)
	close(release)
	require.NoError(t, <-finished)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, fresh))
	assert.Equal(t, "Unknown", fresh.Status.BlueGreenReadiness.State)
	assert.Equal(t, "InputsChanged", fresh.Status.BlueGreenReadiness.Reason)
}

func TestNewObservationDuringPublicationSurvivesOldAcknowledgement(t *testing.T) {
	for _, failOld := range []bool{false, true} {
		t.Run(map[bool]string{false: "old publication succeeds", true: "old publication fails"}[failOld], func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			once := true
			r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if once {
					once = false
					clock.Step(readinesscore.Interval)
					_, err := p.observe(ctx, key)
					require.NoError(t, err)
					if failOld {
						return errors.New("old publication failed")
					}
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			_, err = r.Apply(t.Context(), key)
			if failOld {
				require.EqualError(t, err, "old publication failed")
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, r.pendingObservation(key), "old successful publication must not remove a newer receipt")
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			fresh := &platformv1alpha1.PostgresCluster{}
			require.NoError(t, c.Get(t.Context(), key, fresh))
			assert.True(t, fresh.Status.BlueGreenReadiness.LastCheckedAt.Equal(new(metav1.NewTime(clock.Now()))))
			assert.EqualValues(t, 2, calls.Load())
		})
	}
}

// Recording AddAfter establishes the fake-clock barrier before its next step.
type pollerRetryQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	retries chan<- struct{}
}

func (q *pollerRetryQueue) AddAfter(request reconcile.Request, delay time.Duration) {
	q.TypedRateLimitingInterface.AddAfter(request, delay)
	if delay == time.Second {
		select {
		case q.retries <- struct{}{}:
		default:
		}
	}
}

func TestPollerRestartPreservesPersistedCadenceAndWithdrawsOldSnapshot(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	checked := metav1.NewTime(clock.Now())
	parent.Status.BlueGreenReadiness = &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: &checked, ValidUntil: new(metav1.NewTime(clock.Now().Add(readinesscore.Interval))), ObservedGeneration: new(parent.Generation)}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	key := client.ObjectKeyFromObject(parent)
	// Discovery can run before the initial cache event; registration is shared.
	delay, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, readinesscore.Interval, delay)
	assert.Zero(t, calls.Load(), "restart must not bypass the persisted due time")
	r.ParentPredicate().Create(event.CreateEvent{Object: parent})
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
	assert.True(t, checked.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
	clock.Step(readinesscore.Interval)
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	// Replaying the original initial cache event does not invalidate the new scan.
	r.ParentPredicate().Create(event.CreateEvent{Object: parent})
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State)
	assert.EqualValues(t, 1, calls.Load())
}

func TestPublicationDoesNotExposeImmutableMailboxToClientMutation(t *testing.T) {
	p, r, c, parent, _, _ := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	receipt := r.pendingObservation(key)
	require.NotNil(t, receipt)
	original := receipt.result.DeepCopy()
	r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		// A client may decode its API response back into the supplied object.
		obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.Message = "response decoded by client"
		return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}})
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, original, receipt.result, "client mutation must not reach the shared receipt")
}
