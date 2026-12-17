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

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	readiness "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestReadinessReconcileDoesNotExecuteSQLOrSchedulePolling(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent).WithStatusSubresource(parent).Build()
	calls := 0
	r := &Observer{Client: c, APIReader: c, Inspector: readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls++
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})}
	result, err := r.Apply(t.Context(), client.ObjectKeyFromObject(parent))
	require.NoError(t, err)
	assert.Zero(t, calls, "SQL belongs to the background poller")
	assert.Zero(t, result.RequeueAfter, "the reconciler must not own the polling cadence")
}

func TestReadinessPublicationPreservesTimeoutAndKnownInvalidationReasons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		timedOut   bool
		change     func(*platformv1alpha1.PostgresCluster)
		wantReason string
	}{
		{name: "completed timeout", timedOut: true, wantReason: "ObservationTimedOut"},
		{name: "known input change", timedOut: true, change: func(parent *platformv1alpha1.PostgresCluster) {
			parent.Spec.PostgresVersion = new("18")
		}, wantReason: "InputsChanged"},
		{name: "lifecycle ownership", timedOut: true, change: func(parent *platformv1alpha1.PostgresCluster) {
			parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		}, wantReason: "UpgradeInProgress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, platformv1alpha1.AddToScheme(scheme))
			parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent", Generation: 3}
			fresh := parent.DeepCopy()
			if tc.change != nil {
				tc.change(fresh)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fresh).WithStatusSubresource(fresh).Build()
			now := time.Now().UTC().Truncate(time.Second)
			checked := metav1.NewTime(now)
			result := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", Reason: "PrerequisitesPassed", LastCheckedAt: &checked}
			snapshot := newReadinessSnapshotClient(c, c)
			if tc.timedOut {
				result.State, result.Reason, result.Message = "Unknown", "ObservationTimedOut", "Read-only prerequisite observation did not complete within its time budget."
				result.ValidUntil = new(metav1.NewTime(now.Add(readiness.Interval)))
			}
			r := &Observer{Client: c, Now: func() time.Time { return now }}
			require.NoError(t, publishFixture(t.Context(), r, c, parent, result, snapshot))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), fresh))
			require.NotNil(t, fresh.Status.BlueGreenReadiness)
			assert.Equal(t, "Unknown", fresh.Status.BlueGreenReadiness.State)
			assert.Equal(t, tc.wantReason, fresh.Status.BlueGreenReadiness.Reason)
			if tc.wantReason == "ObservationTimedOut" {
				assert.Equal(t, "Read-only prerequisite observation did not complete within its time budget.", fresh.Status.BlueGreenReadiness.Message)
				require.NotNil(t, fresh.Status.BlueGreenReadiness.LastCheckedAt)
				require.NotNil(t, fresh.Status.BlueGreenReadiness.ValidUntil)
				assert.True(t, checked.Equal(fresh.Status.BlueGreenReadiness.LastCheckedAt), "last checked instant changed")
				assert.True(t, fresh.Status.BlueGreenReadiness.ValidUntil.Equal(new(metav1.NewTime(now.Add(readiness.Interval)))), "expiry instant changed")
			}
		})
	}
}

func TestReadinessPublicationFailureDoesNotRepeatSQLBeforeDue(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent", Generation: 3}
	failPublication := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent).WithStatusSubresource(parent).WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		if failPublication {
			return errors.New("API unavailable")
		}
		return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}}).Build()
	now := time.Now().UTC().Truncate(time.Second)
	calls := 0
	r := &Observer{Client: c, APIReader: c, Now: func() time.Time { return now }, Inspector: readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls++
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})}
	key := client.ObjectKeyFromObject(parent)
	p := NewPoller(r, PollerOptions{})
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	_, err = r.Apply(t.Context(), key)
	require.EqualError(t, err, "API unavailable")
	require.Equal(t, 1, calls)
	now = now.Add(time.Minute)
	_, err = r.Apply(t.Context(), key)
	require.EqualError(t, err, "API unavailable")
	require.Equal(t, 1, calls, "API retries must reuse completed observation")
	failPublication = false
	result, err := r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Equal(t, 1, calls)
	fresh := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), key, fresh))
	require.Equal(t, "Ready", fresh.Status.BlueGreenReadiness.State)
	now = now.Add(14 * time.Minute)
	_, err = p.observe(t.Context(), key)
	require.NoError(t, err)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

func TestReadinessInvalidationPreservesDueTimeAndIgnoresItsOwnStatusEvents(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	now := time.Now().UTC().Truncate(time.Second)
	checked := metav1.NewTime(now)
	expiry := metav1.NewTime(now.Add(readiness.Interval))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent", Generation: 3, Status: platformv1alpha1.PostgresClusterStatus{BlueGreenReadiness: &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: &checked, ValidUntil: &expiry, ObservedGeneration: new(int64(3)), SourceVersion: "17", TargetVersion: "18"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent).WithStatusSubresource(parent).Build()
	calls := 0
	r := &Observer{Client: c, APIReader: c, Now: func() time.Time { return now }, Inspector: readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls++
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})}
	before := parent.DeepCopy()
	now = now.Add(time.Minute)
	r.markInvalid(parent)
	result, err := r.Apply(t.Context(), client.ObjectKeyFromObject(parent))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Zero(t, calls)
	after := &platformv1alpha1.PostgresCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), after))
	require.Equal(t, "Unknown", after.Status.BlueGreenReadiness.State)
	require.True(t, after.Status.BlueGreenReadiness.LastCheckedAt.Equal(&checked))
	require.True(t, after.Status.BlueGreenReadiness.ValidUntil.Equal(new(metav1.NewTime(now))))
	require.False(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}), "advisory status must not create a feedback loop")
	after.Spec.PostgresVersion = new("18")
	require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}), "parent specification changes must invalidate readiness")
}

func TestReadinessDependencyFilteringIgnoresBookkeepingAndWatchesInspectedInputs(t *testing.T) {
	predicate := DependencyPredicate()
	source := &cnpgv1.Cluster{Name: "orders", Namespace: "default", UID: "provider", ResourceVersion: "1", Status: cnpgv1.ClusterStatus{ReadyInstances: 3, PGDataImageInfo: &cnpgv1.ImageInfo{MajorVersion: 17}}}
	heartbeat := source.DeepCopy()
	heartbeat.ResourceVersion = "2"
	heartbeat.Annotations = map[string]string{"bookkeeping": "updated"}
	heartbeat.Status.PhaseReason = "unrelated status heartbeat"
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: source, ObjectNew: heartbeat}))
	changed := heartbeat.DeepCopy()
	changed.Status.ReadyInstances = 2
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: source, ObjectNew: changed}))
	changed = heartbeat.DeepCopy()
	changed.Status.PGDataImageInfo.MajorVersion = 18
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: source, ObjectNew: changed}))
	secret := &corev1.Secret{Name: "credential", Namespace: "default", UID: "secret", ResourceVersion: "1", Data: map[string][]byte{"password": []byte("test")}}
	metadataOnly := secret.DeepCopy()
	metadataOnly.ResourceVersion = "2"
	metadataOnly.Labels = map[string]string{"bookkeeping": "updated"}
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: secret, ObjectNew: metadataOnly}))
	credentialChanged := metadataOnly.DeepCopy()
	credentialChanged.Data["password"] = []byte("rotated")
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: secret, ObjectNew: credentialChanged}))
	recreated := metadataOnly.DeepCopy()
	recreated.UID = "new-secret"
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: secret, ObjectNew: recreated}))
	pod := &corev1.Pod{Name: "orders-1", Namespace: "default", UID: "pod", Labels: map[string]string{"cnpg.io/cluster": "orders"}}
	podHeartbeat := pod.DeepCopy()
	podHeartbeat.Status.Phase = corev1.PodRunning
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: pod, ObjectNew: podHeartbeat}))
	podHeartbeat.Labels["security"] = "restricted"
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: pod, ObjectNew: podHeartbeat}))
}

func publishFixture(ctx context.Context, r *Observer, reader client.Reader, parent *platformv1alpha1.PostgresCluster, result *platformv1alpha1.PostgresBlueGreenReadinessStatus, snapshot *readinessSnapshotClient) error {
	_, err := r.publish(ctx, reader, &pendingReadinessObservation{parent: parent, result: result, snapshot: snapshot, revision: r.revision(parent)})
	return err
}

func TestSecretReloadLabelInvalidatesPublishedReadinessWithoutRepeatingSQL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		changed bool
	}{
		{"unrelated", map[string]string{"cnpg.io/reload": "true", "bookkeeping": "changed"}, false},
		{"removed", nil, true}, {"false", map[string]string{"cnpg.io/reload": "false"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, c, parent, _, calls := pollerFixture(t)
			secret := &corev1.Secret{Name: "credentials", Namespace: parent.Namespace, Labels: map[string]string{"cnpg.io/reload": "true"}, Data: map[string][]byte{"password": []byte("fixture")}}
			require.NoError(t, c.Create(t.Context(), secret))
			key := client.ObjectKeyFromObject(parent)
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			original := r.pendingObservation(key)
			snapshot := newReadinessSnapshotClient(c, c)
			require.NoError(t, snapshot.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{}))
			r.retainObservation(&pendingReadinessObservation{parent: parent.DeepCopy(), result: original.result, snapshot: snapshot, revision: r.revision(parent)})
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			fresh := &platformv1alpha1.PostgresCluster{}
			require.NoError(t, c.Get(t.Context(), key, fresh))
			require.Equal(t, "Ready", fresh.Status.BlueGreenReadiness.State)
			before := secret.DeepCopy()
			secret.Labels = tc.labels
			require.NoError(t, c.Update(t.Context(), secret))
			changed := DependencyPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: secret})
			require.Equal(t, tc.changed, changed)
			if changed {
				require.Len(t, r.MapDependency(t.Context(), secret), 1)
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
			}
			require.NoError(t, c.Get(t.Context(), key, fresh))
			expected := "Ready"
			if tc.changed {
				expected = "Unknown"
			}
			require.Equal(t, expected, fresh.Status.BlueGreenReadiness.State)
			require.EqualValues(t, 1, calls.Load(), "dependency events must not rerun SQL")
		})
	}
}
