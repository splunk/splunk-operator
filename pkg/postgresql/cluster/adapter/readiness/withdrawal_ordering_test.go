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

func TestKnownWithdrawalDoesNotRequireDependencyAvailability(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unavailable control", true: "known withdrawal"}[changed], func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			reads, unavailable := 0, false
			r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && unavailable {
					reads++
					return apierrors.NewServiceUnavailable("fixture dependency unavailable")
				}
				return reader.Get(ctx, key, obj, opts...)
			}})
			secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
			require.NoError(t, c.Create(t.Context(), secret))
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
			})
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
			r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
				if len(attempts) == 1 {
					require.NoError(t, writer.SubResource(sub).Patch(ctx, obj, patch, opts...))
					return apierrors.NewServiceUnavailable("fixture lost committed Ready response")
				}
				if len(attempts) == 2 {
					return apierrors.NewServiceUnavailable("fixture rejected withdrawal")
				}
				return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			_, err = r.Apply(t.Context(), key)
			require.True(t, apierrors.IsServiceUnavailable(err))
			if changed {
				clock.Step(time.Second)
				secret.Data["password"] = []byte("B")
				require.NoError(t, c.Update(t.Context(), secret))
				_, err = r.Apply(t.Context(), key)
				require.True(t, apierrors.IsServiceUnavailable(err))
				require.Len(t, attempts, 2)
				require.Equal(t, "Unknown", attempts[1].State)
			}
			unavailable = true
			_, err = r.Apply(t.Context(), key)
			if changed {
				assert.NoError(t, err)
				assert.Zero(t, reads, "known withdrawal must not depend on Secret availability")
				assert.Len(t, attempts, 3)
			} else {
				assert.True(t, apierrors.IsServiceUnavailable(err))
				assert.Equal(t, 1, reads)
				assert.Len(t, attempts, 1, "an API outage alone must not invent withdrawal")
			}
			require.NoError(t, c.Get(t.Context(), key, parent))
			if changed {
				assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
				assert.True(t, attempts[1].ValidUntil.Equal(parent.Status.BlueGreenReadiness.ValidUntil))
			} else {
				assert.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State)
			}
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestApplyRetainsMismatchFromFirstParentRead(t *testing.T) {
	for _, change := range []string{"phase", "ownership", "unchanged control"} {
		for _, unavailable := range []bool{false, true} {
			t.Run(change+"/"+map[bool]string{false: "restored read", true: "failed read"}[unavailable], func(t *testing.T) {
				p, r, c, parent, clock, calls := pollerFixture(t)
				parent.Status.Phase = new("Ready")
				require.NoError(t, c.Status().Update(t.Context(), parent))
				key := client.ObjectKeyFromObject(parent)
				_, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				original := r.pendingObservation(key).result.DeepCopy()
				clock.Step(time.Second)
				firstMismatch := clock.Now()
				if change == "phase" {
					parent.Status.Phase = new("Provisioning")
				}
				if change == "ownership" {
					parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
				}
				require.NoError(t, c.Status().Update(t.Context(), parent))
				reads := 0
				r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
						reads++
						if reads == 2 {
							parent.Status.Phase, parent.Status.PostgresMajorUpgradeStatus = new("Ready"), nil
							require.NoError(t, c.Status().Update(ctx, parent))
							if unavailable {
								return apierrors.NewServiceUnavailable("fixture second parent read failed")
							}
						}
					}
					return reader.Get(ctx, key, obj, opts...)
				}})
				var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
				r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
					return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}})
				_, err = r.Apply(t.Context(), key)
				if unavailable {
					require.True(t, apierrors.IsServiceUnavailable(err))
					clock.Step(time.Minute)
					_, err = r.Apply(t.Context(), key)
				}
				require.NoError(t, err)
				require.Len(t, attempts, 1)
				want := "Unknown"
				if change == "unchanged control" {
					want = "Ready"
				}
				assert.Equal(t, want, attempts[0].State)
				assert.True(t, original.LastCheckedAt.Equal(attempts[0].LastCheckedAt))
				if want == "Unknown" {
					assert.Equal(t, "InputsChanged", attempts[0].Reason)
					assert.True(t, firstMismatch.Equal(attempts[0].ValidUntil.Time))
				}
				assert.EqualValues(t, 1, calls.Load())
			})
		}
	}
}

func TestApplyDoesNotWithdrawReceiptProducedAfterFirstRead(t *testing.T) {
	for _, oldPending := range []bool{false, true} {
		t.Run(map[bool]string{false: "no prior receipt", true: "replaced old receipt"}[oldPending], func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			if oldPending {
				_, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				clock.Step(readinesscore.Interval - time.Second)
			}
			injected := false
			var fresh *pendingReadinessObservation
			r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := reader.Get(ctx, key, obj, opts...)
				if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok && !injected && err == nil {
					injected = true
					before := parent.DeepCopy()
					parent.Spec.Instances = new(int32(2))
					require.NoError(t, c.Update(ctx, parent))
					require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
					clock.Step(2 * time.Second)
					_, scanErr := p.observe(ctx, key)
					require.NoError(t, scanErr)
					fresh = r.pendingObservation(key)
				}
				return err
			}})
			_, err := r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NotNil(t, fresh)
			assert.Equal(t, "Ready", r.resultForPublication(fresh).State, "an earlier parent read cannot invalidate a later completed scan")
			_, err = r.Apply(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			assert.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State)
			assert.True(t, fresh.result.LastCheckedAt.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
			assert.True(t, fresh.result.ValidUntil.Equal(parent.Status.BlueGreenReadiness.ValidUntil))
			assert.EqualValues(t, map[bool]int{false: 1, true: 2}[oldPending], calls.Load())
		})
	}
}

func TestNewerWithdrawalRetainsItsOwnCompletionAndLifetime(t *testing.T) {
	for _, failure := range []string{"conflict", "unavailable"} {
		t.Run(failure, func(t *testing.T) {
			p, r, c, parent, clock, calls := pollerFixture(t)
			key := client.ObjectKeyFromObject(parent)
			secret := &corev1.Secret{Name: "input", Namespace: parent.Namespace}
			require.NoError(t, c.Create(t.Context(), secret))
			inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				calls.Add(1)
				require.NoError(t, snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18"}
			})
			_, err := p.observe(t.Context(), key)
			require.NoError(t, err)
			old := r.pendingObservation(key)
			newer := old.result.DeepCopy()
			newer.LastCheckedAt = new(metav1.NewTime(clock.Now().Add(time.Minute)))
			newer.ValidUntil = new(metav1.NewTime(newer.LastCheckedAt.Add(readinesscore.Interval)))
			clock.Step(readinesscore.Interval - time.Second)
			firstExpiry := clock.Now()
			reads := 0
			r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
					reads++
					if reads == 2 {
						parent.Status.BlueGreenReadiness = newer.DeepCopy()
						parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
						require.NoError(t, c.Status().Update(ctx, parent))
					}
				}
				return reader.Get(ctx, key, obj, opts...)
			}})
			var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
			r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
				if len(attempts) == 1 {
					retained := r.pendingObservation(key)
					assert.True(t, newer.LastCheckedAt.Equal(retained.result.LastCheckedAt), "withdrawal must belong to the newer completion")
					assert.True(t, old.result.LastCheckedAt.Equal(r.resultForPublication(old).LastCheckedAt), "do not attach newer withdrawal to the old scan")
					assert.True(t, r.dependencies[key].inputs[readinessDependency(secret)], "synthetic promotion must preserve dependency registrations")
					require.NoError(t, c.Get(ctx, key, parent))
					parent.Status.PostgresMajorUpgradeStatus = nil
					require.NoError(t, c.Status().Update(ctx, parent))
					clock.Step(2 * time.Second)
					if failure == "conflict" {
						return apierrors.NewConflict(schema.GroupResource{Resource: "postgresclusters"}, parent.Name, errors.New("fixture rejected withdrawal"))
					}
					return apierrors.NewServiceUnavailable("fixture rejected withdrawal")
				}
				return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			_, err = r.Apply(t.Context(), key)
			if failure == "unavailable" {
				require.True(t, apierrors.IsServiceUnavailable(err))
				assert.NotNil(t, r.pendingObservation(key), "older TTL must not discard the newer withdrawal")
				r.acknowledge(old)
				_, err = r.Apply(t.Context(), key)
			}
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, parent))
			assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
			assert.Equal(t, "InputsChanged", parent.Status.BlueGreenReadiness.Reason)
			assert.True(t, newer.LastCheckedAt.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
			assert.True(t, firstExpiry.Equal(parent.Status.BlueGreenReadiness.ValidUntil.Time))
			assert.Len(t, attempts, 2)
			for _, attempt := range attempts {
				assert.Equal(t, "Unknown", attempt.State)
			}
			assert.EqualValues(t, 1, calls.Load())
			assert.Equal(t, "Ready", old.result.State)
		})
	}
}

func TestFirstReadRetainsInvalidNewerAPICompletion(t *testing.T) {
	for _, change := range []string{"ownership", "provider", "valid newer control"} {
		for _, unavailable := range []bool{false, true} {
			t.Run(change+"/"+map[bool]string{false: "restored", true: "read unavailable"}[unavailable], func(t *testing.T) {
				p, r, c, parent, clock, calls := pollerFixture(t)
				key := client.ObjectKeyFromObject(parent)
				_, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				newer := r.pendingObservation(key).result.DeepCopy()
				newer.ObservedProvisionerUID = "provider"
				newer.LastCheckedAt = new(metav1.NewTime(clock.Now().Add(time.Minute)))
				newer.ValidUntil = new(metav1.NewTime(newer.LastCheckedAt.Add(readinesscore.Interval)))
				if change == "valid newer control" {
					parent.Spec.Instances = new(int32(2))
					require.NoError(t, c.Update(t.Context(), parent))
				}
				parent.Status.ProvisionerRef = &corev1.ObjectReference{Name: parent.Name, UID: "provider"}
				if change == "ownership" {
					parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
				}
				if change == "provider" {
					parent.Status.ProvisionerRef.UID = "changed"
				}
				parent.Status.BlueGreenReadiness = newer.DeepCopy()
				require.NoError(t, c.Status().Update(t.Context(), parent))
				clock.Step(readinesscore.Interval - time.Second)
				firstExpiry := clock.Now()
				reads := 0
				r.APIReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
						reads++
						if reads == 2 {
							parent.Status.PostgresMajorUpgradeStatus = nil
							parent.Status.ProvisionerRef.UID = "provider"
							require.NoError(t, c.Status().Update(ctx, parent))
							if unavailable {
								return apierrors.NewServiceUnavailable("fixture second read unavailable")
							}
						}
					}
					return reader.Get(ctx, key, obj, opts...)
				}})
				var attempts []*platformv1alpha1.PostgresBlueGreenReadinessStatus
				r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					attempts = append(attempts, obj.(*platformv1alpha1.PostgresCluster).Status.BlueGreenReadiness.DeepCopy())
					return writer.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}})
				_, err = r.Apply(t.Context(), key)
				if unavailable {
					require.True(t, apierrors.IsServiceUnavailable(err))
					clock.Step(2 * time.Second)
					_, err = r.Apply(t.Context(), key)
				}
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key, parent))
				if change == "valid newer control" {
					assert.Equal(t, "Ready", parent.Status.BlueGreenReadiness.State)
					assert.Empty(t, attempts, "old input mismatch cannot poison newer valid API evidence")
				} else {
					assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
					assert.True(t, firstExpiry.Equal(parent.Status.BlueGreenReadiness.ValidUntil.Time))
					for _, attempt := range attempts {
						assert.Equal(t, "Unknown", attempt.State)
					}
				}
				assert.True(t, newer.LastCheckedAt.Equal(parent.Status.BlueGreenReadiness.LastCheckedAt))
				assert.EqualValues(t, 1, calls.Load())
			})
		}
	}
}
