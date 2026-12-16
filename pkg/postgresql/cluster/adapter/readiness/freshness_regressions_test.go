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
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func inspectSnapshot(p *Poller, r *Observer, inspect func(context.Context, client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus) {
	r.Inspector = nil
	p.newInspector = func(snapshot client.Client) readinesscore.Inspector {
		return readinessInspectFunc(func(ctx context.Context, _ *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			return inspect(ctx, snapshot)
		})
	}
}

func TestInFlightDependencyEventsInvalidatePreviouslyUnreachedSecret(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		beforeRead bool
		change     bool
	}{
		{name: "unrelated event control", want: "Ready", beforeRead: true},
		{name: "ABA while Get is in flight", want: "Unknown", beforeRead: true, change: true},
		{name: "ABA after Get", want: "Unknown", change: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			secret := &corev1.Secret{Name: "new-credential", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
			require.NoError(t, c.Create(t.Context(), secret))
			inject := false
			change := func() {
				unrelated := &corev1.Secret{Name: "unread", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("other")}}
				assert.Empty(t, r.MapDependency(t.Context(), unrelated), "unread unrelated Secrets must stay filtered")
				if !tc.change {
					return
				}
				for _, password := range []string{"B", "A"} {
					before := secret.DeepCopy()
					secret.Data["password"] = []byte(password)
					require.NoError(t, c.Update(t.Context(), secret))
					require.True(t, DependencyPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: secret}))
					assert.Len(t, r.MapDependency(t.Context(), secret), 1, "a dependency is relevant before its Get returns")
				}
			}
			r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && key.Name == secret.Name && inject {
					inject = false
					if tc.beforeRead {
						change()
					}
					err := reader.Get(ctx, key, obj, opts...)
					if !tc.beforeRead {
						change()
					}
					return err
				}
				return reader.Get(ctx, key, obj, opts...)
			}})
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				if calls.Add(1) == 1 {
					return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "ObservationUnavailable"}
				}
				require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.Empty(t, r.dependencies[key].inputs, "previous completed scan never reached this Secret")
			clock.Step(readinesscore.Interval)
			inject = true
			_, err = p.observe(t.Context(), key)
			require.NoError(t, err)
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			fresh := &platformv1alpha1.PostgresCluster{}
			require.NoError(t, c.Get(t.Context(), key, fresh))
			assert.Equal(t, tc.want, fresh.Status.BlueGreenReadiness.State)
			_, err = p.observe(t.Context(), key)
			require.NoError(t, err)
			assert.EqualValues(t, 2, calls.Load(), "events/publication must not repeat SQL")
		})
	}
}

func TestPublicationRetriesUnavailableDependencyReadsWithoutSQL(t *testing.T) {
	for _, list := range []bool{false, true} {
		name := "Get"
		if list {
			name = "List"
		}
		t.Run(name, func(t *testing.T) {
			p, r, c, parent, _, calls := pollerFixture(t)
			secret := &corev1.Secret{Name: "credential", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
			require.NoError(t, c.Create(t.Context(), secret))
			unavailable := false
			r.APIReader = interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok && unavailable {
						return apierrors.NewServiceUnavailable("fixture unavailable")
					}
					return reader.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, reader client.WithWatch, objects client.ObjectList, opts ...client.ListOption) error {
					if _, ok := objects.(*corev1.SecretList); ok && unavailable {
						return apierrors.NewServiceUnavailable("fixture unavailable")
					}
					return reader.List(ctx, objects, opts...)
				},
			})
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				if list {
					require.NoError(t, snapshot.List(ctx, &corev1.SecretList{}, client.InNamespace(parent.Namespace)))
				} else {
					require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
				}
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			pending := r.pendingObservation(key)
			require.NotNil(t, pending)
			original := pending.result.DeepCopy()
			unavailable = true
			_, err = r.Apply(t.Context(), key)
			require.Error(t, err)
			assert.True(t, apierrors.IsServiceUnavailable(err))
			assert.Same(t, pending, r.pendingObservation(key))
			assert.Equal(t, original, pending.result)
			fresh := &platformv1alpha1.PostgresCluster{}
			require.NoError(t, c.Get(t.Context(), key, fresh))
			assert.Nil(t, fresh.Status.BlueGreenReadiness, "unavailable reads cannot publish InputsChanged or consume the receipt")
			unavailable = false
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, fresh))
			assert.Equal(t, "Ready", fresh.Status.BlueGreenReadiness.State)
			assert.True(t, original.LastCheckedAt.Equal(fresh.Status.BlueGreenReadiness.LastCheckedAt))
			assert.Nil(t, r.pendingObservation(key))
			_, err = p.observe(t.Context(), key)
			require.NoError(t, err)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestOwnershipPublicationPersistsNewestCompletionAcrossRestart(t *testing.T) {
	for _, persistedNewer := range []bool{false, true} {
		name := "pending newer"
		if persistedNewer {
			name = "persisted newer"
		}
		t.Run(name, func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			checked := r.pendingObservation(key).result.LastCheckedAt.DeepCopy()
			if persistedNewer {
				checked = new(metav1.NewTime(clock.Now().Add(30 * time.Second)))
				parent.Status.BlueGreenReadiness = &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: checked, ValidUntil: new(metav1.NewTime(checked.Add(readinesscore.Interval))), ObservedGeneration: new(parent.Generation)}
			}
			parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
			require.NoError(t, c.Status().Update(t.Context(), parent))
			clock.Step(time.Minute)
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			assert.Equal(t, "UpgradeInProgress", parent.Status.BlueGreenReadiness.Reason)
			assert.True(t, checked.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
			parent.Status.PostgresMajorUpgradeStatus = nil
			require.NoError(t, c.Status().Update(t.Context(), parent))
			restarted := &Observer{Client: c, APIReader: c, Now: clock.Now, Inspector: r.Inspector}
			delay, err := NewPoller(restarted, PollerOptions{Clock: clock}).observe(t.Context(), key)
			require.NoError(t, err)
			assert.Equal(t, checked.Add(readinesscore.Interval).Sub(clock.Now()), delay)
			assert.EqualValues(t, 1, calls.Load(), "restart must retain the completed scan's cadence")
		})
	}
}

func TestRepeatedOwnedInvalidationDoesNotRewriteExpiredStatus(t *testing.T) {
	_, r, c, parent, clock, calls := pollerFixture(t)
	parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
	expired := metav1.NewTime(clock.Now().Add(-time.Second))
	parent.Status.BlueGreenReadiness = &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "UpgradeInProgress", Message: "Upgrade, recovery or cleanup work owns this environment.", LastCheckedAt: new(metav1.NewTime(clock.Now().Add(-time.Minute))), ValidUntil: &expired, ObservedGeneration: new(parent.Generation)}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	patches := 0
	r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		patches++
		return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}})
	for range 2 {
		r.markInvalid(parent)
		_, err := r.Apply(t.Context(), client.ObjectKeyFromObject(parent))
		require.NoError(t, err)
		clock.Step(time.Minute)
	}
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
	assert.Zero(t, patches, "identical expired Unknown must not create another status write")
	assert.True(t, expired.Equal(fresh.Status.BlueGreenReadiness.ValidUntil))
	assert.Zero(t, calls.Load())
}

func TestPublicationRechecksExpiryAfterReadsAndConflicts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		advance  time.Duration
		conflict bool
		want     string
	}{
		{name: "unexpired control", advance: readinesscore.Interval - time.Minute, want: "Ready"},
		{name: "exact expiry during read", advance: readinesscore.Interval, want: "Unknown"},
		{name: "past expiry during read", advance: readinesscore.Interval + time.Second, want: "Unknown"},
		{name: "expiry on conflict retry", advance: readinesscore.Interval - time.Second, conflict: true, want: "Unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			secret := &corev1.Secret{Name: "credential", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
			require.NoError(t, c.Create(t.Context(), secret))
			advance := false
			r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && advance {
					advance = false
					clock.Step(tc.advance)
				}
				return reader.Get(ctx, key, obj, opts...)
			}})
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			completed := r.pendingObservation(key).result.DeepCopy()
			conflict := tc.conflict
			r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				status := obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness
				if status.State == "Ready" {
					assert.True(t, clock.Now().Before(status.ValidUntil.Time), "no positive patch attempt at or after expiry")
				}
				if conflict {
					conflict = false
					clock.Step(2 * time.Second)
					return apierrors.NewConflict(schema.GroupResource{Resource: "postgresclusters"}, parent.Name, errors.New("fixture conflict"))
				}
				return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			advance = true
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			fresh := &platformv1alpha1.PostgresCluster{}
			require.NoError(t, c.Get(t.Context(), key, fresh))
			assert.Equal(t, tc.want, fresh.Status.BlueGreenReadiness.State)
			assert.True(t, completed.LastCheckedAt.Equal(fresh.Status.BlueGreenReadiness.LastCheckedAt))
			assert.True(t, completed.ValidUntil.Equal(fresh.Status.BlueGreenReadiness.ValidUntil), "publication must not extend lifetime")
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestDependencyIndexRetainsOldInputsDuringScanWithoutAliasingReceipts(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	key := client.ObjectKeyFromObject(parent)
	old := &corev1.Secret{Name: "old-input", Namespace: parent.Namespace}
	current := &corev1.Secret{Name: "new-input", Namespace: parent.Namespace}
	require.NoError(t, c.Create(t.Context(), old))
	require.NoError(t, c.Create(t.Context(), current))
	var first *readinessSnapshotClient
	inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		if calls.Add(1) == 1 {
			first = snapshot.(*readinessSnapshotClient)
			require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(old), &corev1.Secret{}))
		} else {
			require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(current), &corev1.Secret{}))
			assert.True(t, r.dependencies[key].inputs[readinessDependency(old)], "the previous scan's inputs remain relevant while checking")
			assert.True(t, r.dependencies[key].inputs[readinessDependency(current)])
		}
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	clock.Step(readinesscore.Interval)
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.False(t, first.dependencies[readinessDependency(current)], "in-flight registration must not mutate a completed receipt")
	assert.False(t, r.dependencies[key].inputs[readinessDependency(old)], "completed scans replace the index with their exact inputs")

	replacement := parent.DeepCopy()
	replacement.UID = "replacement"
	r.beginObservation(replacement)
	first.onDependency(readinessDependency(old))
	assert.Equal(t, replacement.UID, r.dependencies[key].uid)
	assert.Empty(t, r.dependencies[key].inputs, "a late old-UID callback cannot register inputs on the replacement")
}

func TestSkippedObservationKeepsConservativeDependencyMappingAfterRestart(t *testing.T) {
	p, r, c, parent, clock, calls := pollerFixture(t)
	parent.Status.BlueGreenReadiness = &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: new(metav1.NewTime(clock.Now())), ValidUntil: new(metav1.NewTime(clock.Now().Add(readinesscore.Interval)))}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	_, err := p.observe(t.Context(), client.ObjectKeyFromObject(parent))
	require.NoError(t, err)
	assert.Zero(t, calls.Load())
	assert.Len(t, r.MapDependency(t.Context(), &corev1.Secret{Name: "not-yet-inspected", Namespace: parent.Namespace}), 1, "without an in-process inspection the dependency set is still unknown")
}

func TestSnapshotReceiptDistinguishesAbsenceChangesAndReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name                                             string
		exists, create, remove, unavailable, wantCurrent bool
	}{
		{name: "expected absence", wantCurrent: true},
		{name: "newly created", create: true},
		{name: "disappeared", exists: true, remove: true},
		{name: "unchanged", exists: true, wantCurrent: true},
		{name: "absence unavailable", unavailable: true},
		{name: "existing unavailable", exists: true, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, c, parent, _, _ := pollerFixture(t)
			secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace}
			if tc.exists {
				require.NoError(t, c.Create(t.Context(), secret))
			}
			unavailable := false
			reader := interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if unavailable {
					return apierrors.NewServiceUnavailable("fixture unavailable")
				}
				return reader.Get(ctx, key, obj, opts...)
			}})
			snapshot := newReadinessSnapshotClient(c, reader)
			err := snapshot.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
			if tc.exists {
				require.NoError(t, err)
			} else {
				require.True(t, apierrors.IsNotFound(err))
			}
			if tc.create {
				require.NoError(t, c.Create(t.Context(), secret))
			}
			if tc.remove {
				require.NoError(t, c.Delete(t.Context(), secret))
			}
			unavailable = tc.unavailable
			current, err := snapshot.current(t.Context())
			assert.Equal(t, tc.wantCurrent, current)
			if tc.unavailable {
				assert.True(t, apierrors.IsServiceUnavailable(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUnavailableReceiptDuringObservationCompletesUnknownOnRegularCadence(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace}
	require.NoError(t, c.Create(t.Context(), secret))
	unavailable := false
	r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Secret); ok && unavailable {
			return apierrors.NewServiceUnavailable("fixture unavailable")
		}
		return reader.Get(ctx, key, obj, opts...)
	}})
	inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls.Add(1)
		require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
		unavailable = true
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})
	key := client.ObjectKeyFromObject(parent)
	delay, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	result := r.pendingObservation(key).result
	assert.Equal(t, "Unknown", result.State)
	assert.Equal(t, "ObservationUnavailable", result.Reason)
	require.NotNil(t, result.LastCheckedAt)
	assert.Equal(t, readinesscore.Interval, delay)
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())
}
