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
	"testing"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	clustercore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReadinessWALMatchesEffectiveTargetBackupConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name              string
		enabled, override *bool
		barman            bool
		snapshot          bool
		want              string
	}{
		{name: "inherited enabled", enabled: new(true), barman: true, want: "Ready"},
		{name: "explicit false overrides class", enabled: new(true), override: new(false), barman: true, want: "NotReady"},
		{name: "missing enabled", barman: true, want: "NotReady"},
		{name: "no Barman", enabled: new(true), want: "NotReady"},
		{name: "snapshot only", enabled: new(true), snapshot: true, want: "NotReady"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, c, inspector, sql := readinessInspectorFixture(t)
			if tc.override != nil {
				parent.Spec.Backup = &platformv1alpha1.BackupConfig{Enabled: tc.override}
			}
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := reader.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if class, ok := obj.(*platformv1alpha1.PostgresClusterClass); ok {
					class.Spec.Config.Backup = &platformv1alpha1.BackupConfig{Enabled: tc.enabled}
					if !tc.barman {
						class.Spec.CNPG.Backup.BarmanObjectStore = nil
					}
					if tc.snapshot {
						class.Spec.CNPG.Backup.VolumeSnapshot = &platformv1alpha1.CNPGVolumeSnapshotConfig{}
					}
					cfg := clustercore.GetMergedConfig(class, parent)
					_, plugins := clustercore.BackupConfigurationForEnvironment(cfg, "target")
					assert.Equal(t, tc.want == "Ready", len(plugins) != 0, "actual target WAL builder control")
				}
				return nil
			}})
			result := inspector.Inspect(t.Context(), parent)
			assert.Equal(t, tc.want, result.State)
			if tc.want == "Ready" {
				assert.Equal(t, 1, sql.calls)
			} else {
				assert.Equal(t, "TargetWALArchiveNotConfigured", result.Reason)
				assert.Zero(t, sql.calls)
			}
		})
	}
}

func TestReadinessRechecksParentOwnershipImmediatelyBeforeSQL(t *testing.T) {
	for _, name := range []string{"healthy control", "takeover during class read", "replaced parent", "deleting parent", "unavailable parent"} {
		t.Run(name, func(t *testing.T) {
			parent, c, inspector, sql := readinessInspectorFixture(t)
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok && name == "unavailable parent" {
					return apierrors.NewServiceUnavailable("fixture unavailable")
				}
				if err := reader.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if class, ok := obj.(*platformv1alpha1.PostgresClusterClass); ok {
					class.Spec.Config.Backup = &platformv1alpha1.BackupConfig{Enabled: new(true)}
					if name == "takeover during class read" {
						current := &platformv1alpha1.PostgresCluster{}
						require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(parent), current))
						current.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
						require.NoError(t, reader.Status().Update(ctx, current))
					}
				}
				if current, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
					switch name {
					case "replaced parent":
						current.UID = "replacement"
					case "deleting parent":
						current.DeletionTimestamp = new(metav1.Now())
					}
				}
				return nil
			}})
			result := inspector.Inspect(t.Context(), parent)
			if name != "healthy control" {
				assert.Equal(t, "Unknown", result.State)
				if name == "takeover during class read" {
					assert.Equal(t, "UpgradeInProgress", result.Reason)
				}
				assert.Zero(t, sql.calls, "fresh parent observation must authorize advisory SQL")
			} else {
				assert.Equal(t, "Ready", result.State)
				assert.Equal(t, 1, sql.calls)
			}
		})
	}
}
