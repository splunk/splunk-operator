// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package indexercluster

import (
	"context"
	"errors"
	"testing"
	"time"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestApplyNoahIndexerStatusWritesTerminalTransitionOnce(t *testing.T) {
	ctx := t.Context()
	cr := &enterpriseApi.IndexerCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "idx", Namespace: "test", UID: "idx-1", Generation: 2},
		Spec:       enterpriseApi.IndexerClusterSpec{NoahClusterRef: &corev1.LocalObjectReference{}},
	}
	c := newNoahStatusTestClient(t, cr)
	key := client.ObjectKeyFromObject(cr)
	recorder := record.NewFakeRecorder(2)
	writeErr := errors.New("status write unavailable")
	failing := interceptor.NewClient(c, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return writeErr
		},
	})
	_, err := apply(ctx, failing, key, recorder, nil)
	require.ErrorIs(t, err, writeErr, "a failed write must remain retryable")
	require.Empty(t, recorder.Events, "publish a stalled event only after committing status")

	result, err := apply(ctx, c, key, recorder, nil)
	require.Zero(t, result)
	_, terminal := splcommon.TerminalMessage(err)
	require.True(t, terminal, "expected terminal spec validation error, got %v", err)
	first := &enterpriseApi.IndexerCluster{}
	require.NoError(t, c.Get(ctx, key, first))
	require.True(t, splcommon.IsStalled(first.Status.Conditions))
	require.Len(t, recorder.Events, 1)
	require.Contains(t, <-recorder.Events, splcommon.EventReasonStalled)

	result, err = apply(ctx, c, key, recorder, nil)
	require.Zero(t, result)
	_, terminal = splcommon.TerminalMessage(err)
	require.True(t, terminal)
	current := &enterpriseApi.IndexerCluster{}
	require.NoError(t, c.Get(ctx, key, current))
	require.Equal(t, first.ResourceVersion, current.ResourceVersion, "unchanged reconcile must skip status writes")
	require.Empty(t, recorder.Events)
}

func TestUpdateNoahIndexerStatusPreservesPublishedConditionTime(t *testing.T) {
	ctx := t.Context()
	cr := &enterpriseApi.IndexerCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "idx", Namespace: "test", UID: "idx-1", Generation: 2},
	}
	setNoahIndexerPhaseAndConditions(cr, false, enterpriseApi.PhaseReady, "")
	for i := range cr.Status.Conditions {
		cr.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Unix(100, 0).UTC())
	}
	c := newNoahStatusTestClient(t, cr)
	key := client.ObjectKeyFromObject(cr)
	require.NoError(t, c.Get(ctx, key, cr))
	version := cr.ResourceVersion
	before := cr.Status.DeepCopy()

	setNoahIndexerPhaseAndConditions(cr, false, enterpriseApi.PhaseError, "")
	setNoahIndexerPhaseAndConditions(cr, false, enterpriseApi.PhaseReady, "")
	require.NoError(t, updateNoahIndexerStatus(ctx, c, cr, before, nil))

	require.NoError(t, c.Get(ctx, key, cr))
	require.Equal(t, version, cr.ResourceVersion)
	require.Equal(t, before.Conditions, cr.Status.Conditions)
}

func TestUpdateNoahIndexerStatusPreservesConcurrentFields(t *testing.T) {
	ctx := t.Context()
	cr := &enterpriseApi.IndexerCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "idx", Namespace: "test", UID: "idx-1", Generation: 2},
	}
	base := newNoahStatusTestClient(t, cr)
	key := client.ObjectKeyFromObject(cr)
	require.NoError(t, base.Get(ctx, key, cr))
	before := cr.Status.DeepCopy()
	cr.Status.ReadyReplicas = 3
	attempts := 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, underlying client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			require.Equal(t, "status", subresource)
			attempts++
			if attempts == 1 {
				latest := &enterpriseApi.IndexerCluster{}
				require.NoError(t, underlying.Get(ctx, key, latest))
				latest.Status.MaintenanceMode = true
				latest.Status.Conditions = splcommon.UpsertCondition(latest.Status.Conditions, metav1.Condition{
					Type: "OtherWriter", Status: metav1.ConditionTrue, Reason: "Updated",
				})
				require.NoError(t, underlying.Status().Update(ctx, latest))
				err := underlying.Status().Update(ctx, obj, opts...)
				require.True(t, apierrors.IsConflict(err), "expected conflict, got %v", err)
				return err
			}
			return underlying.Status().Update(ctx, obj, opts...)
		},
	})

	require.NoError(t, updateNoahIndexerStatus(ctx, c, cr, before, nil))
	require.Equal(t, 2, attempts)
	require.NoError(t, base.Get(ctx, key, cr))
	require.True(t, cr.Status.MaintenanceMode)
	require.True(t, meta.IsStatusConditionTrue(cr.Status.Conditions, "OtherWriter"))
	require.EqualValues(t, 3, cr.Status.ReadyReplicas)
}

func TestUpdateNoahIndexerStatusRejectsStaleObservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*enterpriseApi.IndexerCluster)
	}{
		{"recreated CR", func(cr *enterpriseApi.IndexerCluster) { cr.UID = "idx-2" }},
		{"new generation", func(cr *enterpriseApi.IndexerCluster) { cr.Generation++ }},
		{"new checkpoint", func(cr *enterpriseApi.IndexerCluster) {
			cr.Status.Lifecycle.Checkpoint = enterpriseApi.IndexerClusterLifecycleCompleted
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cr := &enterpriseApi.IndexerCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "idx", Namespace: "test", UID: "idx-1", Generation: 2},
				Status: enterpriseApi.IndexerClusterStatus{
					Lifecycle: &enterpriseApi.IndexerClusterLifecycleStatus{
						Checkpoint: enterpriseApi.IndexerClusterLifecycleActionPending,
					},
				},
			}
			current := cr.DeepCopy()
			tc.change(current)
			c := newNoahStatusTestClient(t, current)
			key := client.ObjectKeyFromObject(cr)
			require.NoError(t, c.Get(ctx, key, current))
			before := cr.Status.DeepCopy()
			cr.Status.Lifecycle.Checkpoint = enterpriseApi.IndexerClusterLifecycleWaitingForMembership

			require.ErrorContains(t, updateNoahIndexerStatus(ctx, c, cr, before, nil), "changed during reconciliation")
			stored := &enterpriseApi.IndexerCluster{}
			require.NoError(t, c.Get(ctx, key, stored))
			require.Equal(t, current.ResourceVersion, stored.ResourceVersion)
			require.Equal(t, current.Status.Lifecycle.Checkpoint, stored.Status.Lifecycle.Checkpoint)
		})
	}
}

func newNoahStatusTestClient(t *testing.T, cr *enterpriseApi.IndexerCluster) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, enterpriseApi.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, policyv1.AddToScheme(scheme))
	return newFakeClientBuilder(scheme).WithStatusSubresource(cr).WithObjects(cr).Build()
}
