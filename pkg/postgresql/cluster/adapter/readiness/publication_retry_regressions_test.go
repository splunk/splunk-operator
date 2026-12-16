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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestEnclosingDeadlineStillWinsAfterOwnershipCancellation(t *testing.T) {
	p, r, c, parent, _, calls := pollerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	r.Inspector = readinessInspectFunc(func(scanCtx context.Context, _ *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
		calls.Add(1)
		before := parent.DeepCopy()
		parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		require.NoError(t, c.Status().Update(t.Context(), parent))
		require.True(t, r.ParentPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: parent}))
		require.ErrorIs(t, context.Cause(scanCtx), readinesscore.ErrObservationSuspended)
		// Model a driver that acknowledges cancellation only after the outer
		// budget expires. The true completed-attempt reason must survive.
		<-ctx.Done()
		return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
	})
	key := client.ObjectKeyFromObject(parent)
	delay, err := p.observe(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, readinesscore.Interval, delay)
	pending := r.pendingObservation(key)
	require.NotNil(t, pending)
	assert.Equal(t, "ObservationTimedOut", pending.result.Reason)
	require.NotNil(t, pending.result.LastCheckedAt)
	assert.Nil(t, r.active)
	assert.EqualValues(t, 1, calls.Load())
}

func TestPublicationRetryPreservesWithdrawnCompletionAfterLostResponse(t *testing.T) {
	for _, ownership := range []bool{false, true} {
		for _, restored := range []bool{false, true} {
			name := "inputs changed"
			if ownership {
				name = "owned"
			}
			if restored {
				name += " then restored"
			}
			t.Run(name, func(t *testing.T) {
				p, r, c, parent, clock, calls := pollerFixture(t)
				// metav1.Time persists seconds while the in-memory receipt has
				// fractional precision; these still identify the same scan.
				clock.Step(250 * time.Millisecond)
				key := client.ObjectKeyFromObject(parent)
				_, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				pending := r.pendingObservation(key)
				if ownership {
					parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
				} else {
					parent.Status.Phase = new("Provisioning")
				}
				require.NoError(t, c.Status().Update(t.Context(), parent))
				patches := 0
				r.Client = interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, writer client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					if err := writer.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if patches == 1 {
						return apierrors.NewServiceUnavailable("fixture response lost after committed write")
					}
					return nil
				}})
				_, err = r.Apply(t.Context(), key)
				require.True(t, apierrors.IsServiceUnavailable(err))
				assert.Same(t, pending, r.pendingObservation(key))
				require.NoError(t, c.Get(t.Context(), key, parent))
				withdrawn := parent.Status.BlueGreenReadiness.DeepCopy()
				require.Equal(t, "Unknown", withdrawn.State)
				clock.Step(time.Minute)
				if restored {
					parent.Status.PostgresMajorUpgradeStatus, parent.Status.Phase = nil, nil
					require.NoError(t, c.Status().Update(t.Context(), parent))
				}
				// Deliberately no watch delivery: API publication itself already
				// recorded withdrawal and must not revive the older receipt.
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), key, parent))
				wantPatches := 1
				if ownership && restored {
					wantPatches = 2 // Explain ownership release without renewing evidence.
					assert.Equal(t, "InputsChanged", parent.Status.BlueGreenReadiness.Reason)
				}
				assert.Equal(t, wantPatches, patches, "only ownership release needs an explanation-only update after the committed withdrawal")
				assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State)
				assert.True(t, withdrawn.ValidUntil.Equal(parent.Status.BlueGreenReadiness.ValidUntil))
				_, err = r.Apply(t.Context(), key)
				require.NoError(t, err)
				assert.Equal(t, wantPatches, patches, "identical retries must not repeat the update")
				delay, err := p.observe(t.Context(), key)
				require.NoError(t, err)
				if restored {
					assert.Equal(t, readinesscore.Interval-time.Minute, delay, "same-scan precision loss must not move the in-process completion cadence")
				}
				assert.EqualValues(t, 1, calls.Load())
			})
		}
	}
}

func TestPositivePublicationUsesSerializedExpiryPrecision(t *testing.T) {
	p, r, c, parent, clock, _ := pollerFixture(t)
	clock.Step(100 * time.Millisecond)
	key := client.ObjectKeyFromObject(parent)
	_, err := p.observe(t.Context(), key)
	require.NoError(t, err)
	clock.Step(readinesscore.Interval - 50*time.Millisecond)
	_, err = r.Apply(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, parent))
	assert.Equal(t, "Unknown", parent.Status.BlueGreenReadiness.State, "Ready must never be patched with an already expired wire-format deadline")
	assert.Equal(t, "ObservationExpired", parent.Status.BlueGreenReadiness.Reason)
}
