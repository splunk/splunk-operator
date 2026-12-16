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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgfixture "github.com/splunk/splunk-operator/internal/testutil/postgres"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	readiness "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	identityadapter "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/identity"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type readinessPreflight struct {
	successfulSourcePreflight
	calls   int
	err     error
	attempt string
}

func (p *readinessPreflight) Inspect(ctx context.Context, source *cnpgv1.Cluster, databases []declaredDatabase, attempt string) ([]databasePreflight, error) {
	p.calls++
	p.attempt = attempt
	if p.err != nil {
		return nil, p.err
	}
	return p.successfulSourcePreflight.Inspect(ctx, source, databases, attempt)
}

func readinessInspectorFixture(t *testing.T) (*platformv1alpha1.PostgresCluster, client.Client, *BlueGreenReadinessInspector, *readinessPreflight) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent", Generation: 7, Spec: platformv1alpha1.PostgresClusterSpec{Class: "class", Images: pgfixture.Images()}, Status: platformv1alpha1.PostgresClusterStatus{Phase: new("Ready"), ObservedGeneration: new(int64(7)), Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 7}}, ProvisionerRef: &corev1.ObjectReference{Name: "current-green", UID: "current"}}}
	source := &cnpgv1.Cluster{Name: "current-green", Namespace: "default", UID: "current", Spec: cnpgv1.ClusterSpec{Instances: 3, SuperuserSecret: &cnpgv1.LocalObjectReference{Name: "superuser"}, StorageConfiguration: cnpgv1.StorageConfiguration{Size: "10Gi"}}, Status: cnpgv1.ClusterStatus{Phase: cnpgv1.PhaseHealthy, Instances: 3, ReadyInstances: 3, CurrentPrimary: "green-1", InstancesStatus: map[cnpgv1.PodStatus][]string{cnpgv1.PodHealthy: {"green-1", "green-2", "green-3"}}, PGDataImageInfo: &cnpgv1.ImageInfo{MajorVersion: 17}, Certificates: cnpgv1.CertificatesStatus{ServerCASecret: "server-ca"}}}
	class := &platformv1alpha1.PostgresClusterClass{Name: "class", Spec: platformv1alpha1.PostgresClusterClassSpec{Config: &platformv1alpha1.PostgresClusterClassConfig{Storage: new(resource.MustParse("10Gi")), Instances: new(int32(3)), Backup: &platformv1alpha1.BackupConfig{Enabled: new(true)}}, CNPG: &platformv1alpha1.CNPGConfig{Backup: &platformv1alpha1.CNPGBackupConfig{BarmanObjectStore: &platformv1alpha1.CNPGBarmanObjectStoreConfig{}}}}}
	database := &platformv1alpha1.PostgresDatabase{Name: "db", Namespace: "default", UID: "db-owner", Spec: platformv1alpha1.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: "orders"}, Databases: []platformv1alpha1.DatabaseDefinition{{Name: "app"}}}, Status: platformv1alpha1.PostgresDatabaseStatus{Databases: []platformv1alpha1.DatabaseInfo{{Name: "app", AdminUserSecretRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "app-admin"}, Key: "password"}, RWUserSecretRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "app-rw"}, Key: "password"}}}}}
	objects := []client.Object{parent, source, class, database, &corev1.Pod{Name: "green-1", Namespace: "default", Labels: map[string]string{"cnpg.io/cluster": "current-green"}}}
	for _, name := range []string{"superuser", "server-ca", "app-admin", "app-rw"} {
		secret := &corev1.Secret{Name: name, Namespace: "default", UID: types.UID(name), Data: map[string][]byte{"password": []byte("fixture-value")}}
		if name == "app-admin" || name == "app-rw" {
			secret.Labels = map[string]string{"cnpg.io/reload": "true"}
			secret.Data["username"] = []byte(strings.ReplaceAll(name, "-", "_"))
		}
		objects = append(objects, secret)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(parent, source).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("observer attempted Create")
			return nil
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			t.Fatal("observer attempted Update")
			return nil
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			t.Fatal("observer attempted Patch")
			return nil
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			t.Fatal("observer attempted Delete")
			return nil
		},
	}).Build()
	preflight := &readinessPreflight{}
	inspector := NewBlueGreenReadinessInspector(c, identityadapter.NewIdentityResolver())
	inspector.newPreflight = func(client.Client, *platformv1alpha1.PostgresCluster) sourcePreflight { return preflight }
	return parent, c, inspector, preflight
}

func TestReadinessInspectorUsesAuthorityAndCompleteSharedChecksWithoutAnAttempt(t *testing.T) {
	parent, _, inspector, preflight := readinessInspectorFixture(t)
	before := parent.DeepCopy()
	result := inspector.Inspect(t.Context(), parent)
	require.Equal(t, "Ready", result.State, "%+v", result)
	require.Equal(t, "17", result.SourceVersion)
	require.Equal(t, "18", result.TargetVersion)
	require.Equal(t, "current", result.ObservedProvisionerUID)
	require.Equal(t, 1, preflight.calls)
	require.Empty(t, preflight.attempt)
	require.Equal(t, before, parent)
}

func TestReadinessInspectorRejectsTerminatingSource(t *testing.T) {
	for _, terminatingRead := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("terminatingRead=%d", terminatingRead), func(t *testing.T) {
			parent, c, inspector, preflight := readinessInspectorFixture(t)
			reads := 0
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if source, ok := obj.(*cnpgv1.Cluster); ok {
					reads++
					source.Finalizers = []string{"test.splunk.com/hold"}
					if terminatingRead > 0 && reads >= terminatingRead {
						source.DeletionTimestamp = new(metav1.Now())
					}
				}
				return nil
			}})
			result := inspector.Inspect(t.Context(), parent)
			if terminatingRead > 0 {
				require.Equal(t, "Unknown", result.State)
				require.Equal(t, "ObservationUnavailable", result.Reason)
				require.Zero(t, preflight.calls, "a terminating source must be rejected before SQL inspection")
			} else {
				require.Equal(t, "Ready", result.State, "matched healthy source control")
				require.Equal(t, 1, preflight.calls)
			}
		})
	}
}

func TestSharedSourcePreflightWaitsForTerminatingProvider(t *testing.T) {
	parent, c, _, _ := readinessInspectorFixture(t)
	reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if source, ok := obj.(*cnpgv1.Cluster); ok {
			source.DeletionTimestamp = new(metav1.Now())
		}
		return nil
	}})
	preparer := NewBlueGreenPreparer(reader, client.ObjectKeyFromObject(parent), parent, identityadapter.NewIdentityResolver(), BlueGreenPreflightPlan{})
	_, err := preparer.readySource(t.Context(), mvutypes.Intent{SourcePgVersion: "17", TargetPgVersion: "18"})
	require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending)
	require.NotErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
}

func TestReadinessInspectorDistinguishesVerifiedBlockersFromUnavailableObservations(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mutate        func(*platformv1alpha1.PostgresCluster, *readinessPreflight)
		state, reason string
	}{
		{"missing next image", func(p *platformv1alpha1.PostgresCluster, _ *readinessPreflight) {
			delete(p.Spec.Images.PostgreSQL, "18")
		}, "Unknown", "TargetImageUnavailable"},
		{"stale parent generation", func(p *platformv1alpha1.PostgresCluster, _ *readinessPreflight) { p.Generation++ }, "Unknown", "SourceObservationUnavailable"},
		{"parent not ready", func(p *platformv1alpha1.PostgresCluster, _ *readinessPreflight) {
			p.Status.Conditions[0].Status = metav1.ConditionFalse
		}, "NotReady", "SourceNotReady"},
		{"authority changed", func(p *platformv1alpha1.PostgresCluster, _ *readinessPreflight) {
			p.Status.ProvisionerRef.UID = "recreated"
		}, "Unknown", "ObservationUnavailable"},
		{"verified SQL blocker", func(_ *platformv1alpha1.PostgresCluster, p *readinessPreflight) {
			p.err = sourcePrerequisiteFailure("relation without replica identity: app.orders")
		}, "NotReady", mvutypes.ReasonSourcePrerequisiteFailed},
		{"generic failed sentinel", func(_ *platformv1alpha1.PostgresCluster, p *readinessPreflight) {
			p.err = mvutypes.ErrUpgradeFlowFailed
		}, "Unknown", "ObservationUnavailable"},
		{"SQL transport error", func(_ *platformv1alpha1.PostgresCluster, p *readinessPreflight) {
			p.err = errors.New("secret DSN postgres://superuser:private@example/app")
		}, "Unknown", "ObservationUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, _, inspector, preflight := readinessInspectorFixture(t)
			tc.mutate(parent, preflight)
			result := inspector.Inspect(t.Context(), parent)
			require.Equal(t, tc.state, result.State)
			require.Equal(t, tc.reason, result.Reason)
			require.NotContains(t, result.Message, "private")
		})
	}
}

func TestReadinessInspectorObservesApplicationCredentialSecrets(t *testing.T) {
	for _, secret := range []string{"app-admin", "app-rw"} {
		t.Run(secret, func(t *testing.T) {
			parent, c, inspector, _ := readinessInspectorFixture(t)
			// Build a read-only client view where only this credential is unavailable.
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && key.Name == secret {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, secret)
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			result := inspector.Inspect(t.Context(), parent)
			require.Equal(t, "Unknown", result.State)
		})
	}
}

func TestReadinessInspectorRequiresAllReplicasAndUsesObservedCurrentMajor(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mutate        func(*cnpgv1.Cluster)
		state, reason string
	}{
		{"unavailable replica", func(source *cnpgv1.Cluster) { source.Status.ReadyInstances = 2 }, "NotReady", "SourceNotReady"},
		{"no current version", func(source *cnpgv1.Cluster) { source.Status.PGDataImageInfo = nil }, "Unknown", "SourceVersionUnknown"},
		{"new authority already on 18", func(source *cnpgv1.Cluster) { source.Status.PGDataImageInfo.MajorVersion = 18 }, "Unknown", "NoSupportedTarget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, c, inspector, _ := readinessInspectorFixture(t)
			parent.Spec.PostgresVersion = new("18")
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if source, ok := obj.(*cnpgv1.Cluster); ok {
					tc.mutate(source)
				}
				return nil
			}})
			result := inspector.Inspect(t.Context(), parent)
			require.Equal(t, tc.state, result.State)
			require.Equal(t, tc.reason, result.Reason)
		})
	}
}

func TestReadinessNoAttemptDoesNotAuthorizeImaginaryPublication(t *testing.T) {
	parent, c, _, _ := readinessInspectorFixture(t)
	p := newPostgresSourcePreflight(c, parent.Name, parent)
	allowed, err := p.attemptPublication(t.Context(), &cnpgv1.Cluster{Name: "current-green", Namespace: "default"}, "app", "")
	require.NoError(t, err)
	require.Empty(t, allowed, "no attempt may authorize any attempt-owned publication")
}

func TestReadinessMonitorRequiresCompleteApplicationCredentialObservations(t *testing.T) {
	for _, external := range []bool{false, true} {
		for _, role := range []string{"admin", "rw"} {
			for _, missing := range []string{"reference", "name", "key", "value"} {
				t.Run(fmt.Sprintf("external=%t/%s/%s", external, role, missing), func(t *testing.T) {
					parent, c, inspector, _ := readinessInspectorFixture(t)
					require.Equal(t, "Ready", inspector.Inspect(t.Context(), parent).State, "matched positive control")
					inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
						List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if err := c.List(ctx, list, opts...); err != nil {
								return err
							}
							if dbs, ok := list.(*platformv1alpha1.PostgresDatabaseList); ok {
								db := &dbs.Items[0]
								if external {
									db.Spec.Databases[0].PasswordConfig = &platformv1alpha1.PasswordConfig{ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "app-admin"}, ExternalRWSecretRef: corev1.LocalObjectReference{Name: "app-rw"}}
								}
								if missing == "reference" || missing == "name" || missing == "key" {
									if external {
										if missing == "reference" || missing == "name" {
											if role == "admin" {
												db.Spec.Databases[0].PasswordConfig.ExternalAdminSecretRef.Name = ""
											} else {
												db.Spec.Databases[0].PasswordConfig.ExternalRWSecretRef.Name = ""
											}
										}
									} else {
										selector := &db.Status.Databases[0].AdminUserSecretRef
										if role == "rw" {
											selector = &db.Status.Databases[0].RWUserSecretRef
										}
										switch missing {
										case "reference":
											*selector = nil
										case "name":
											(*selector).Name = ""
										case "key":
											(*selector).Key = ""
										}
									}
								}
							}
							return nil
						},
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if err := c.Get(ctx, key, obj, opts...); err != nil {
								return err
							}
							if secret, ok := obj.(*corev1.Secret); ok && key.Name == "app-"+role && (missing == "value" || external && missing == "key") {
								secret.Data = nil
							}
							return nil
						},
					})
					result, _ := readiness.NewMonitor(inspector, time.Now).Observe(t.Context(), parent)
					require.Equal(t, "Unknown", result.State, "incomplete credential observation cannot establish Ready")
				})
			}
		}
	}
}

func TestReadinessMonitorRequiresCurrentOperationalObservations(t *testing.T) {
	for name, mutate := range map[string]func(*platformv1alpha1.PostgresCluster){
		"stale generation":            func(p *platformv1alpha1.PostgresCluster) { p.Generation++ },
		"missing observed generation": func(p *platformv1alpha1.PostgresCluster) { p.Status.ObservedGeneration = nil },
		"missing phase":               func(p *platformv1alpha1.PostgresCluster) { p.Status.Phase = nil },
		"missing Ready condition":     func(p *platformv1alpha1.PostgresCluster) { p.Status.Conditions = nil },
		"stale Ready condition":       func(p *platformv1alpha1.PostgresCluster) { p.Status.Conditions[0].ObservedGeneration-- },
		"unknown Ready condition":     func(p *platformv1alpha1.PostgresCluster) { p.Status.Conditions[0].Status = metav1.ConditionUnknown },
	} {
		t.Run(name, func(t *testing.T) {
			parent, _, inspector, _ := readinessInspectorFixture(t)
			require.Equal(t, "Ready", inspector.Inspect(t.Context(), parent).State, "matched positive control")
			mutate(parent)
			result, _ := readiness.NewMonitor(inspector, time.Now).Observe(t.Context(), parent)
			require.Equal(t, "Unknown", result.State)
		})
	}
}

func TestReadinessInspectorObservesExternalCredentialsBeforeStatusPublication(t *testing.T) {
	parent, c, inspector, _ := readinessInspectorFixture(t)
	inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if err := c.List(ctx, list, opts...); err != nil {
			return err
		}
		if dbs, ok := list.(*platformv1alpha1.PostgresDatabaseList); ok {
			dbs.Items[0].Spec.Databases[0].PasswordConfig = &platformv1alpha1.PasswordConfig{
				ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "app-admin"},
				ExternalRWSecretRef:    corev1.LocalObjectReference{Name: "app-rw"},
			}
			dbs.Items[0].Status.Databases = nil
		}
		return nil
	}})
	require.Equal(t, "Ready", inspector.Inspect(t.Context(), parent).State)
}

func TestReadinessInspectorHonorsPublishedCredentialKeys(t *testing.T) {
	parent, c, inspector, _ := readinessInspectorFixture(t)
	inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if dbs, ok := list.(*platformv1alpha1.PostgresDatabaseList); ok {
				dbs.Items[0].Status.Databases[0].AdminUserSecretRef.Key = "selected-password"
			}
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if secret, ok := obj.(*corev1.Secret); ok && key.Name == "app-admin" {
				secret.Data = map[string][]byte{"selected-password": []byte("fixture-value")}
			}
			return nil
		},
	})
	require.Equal(t, "Ready", inspector.Inspect(t.Context(), parent).State)
}

func TestReadinessMonitorSuspendsDurableOwnersBeforeUnavailableClass(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name, phase string
		status      *platformv1alpha1.PostgresBlueGreenUpgradeStatus
		gates       *platformv1alpha1.PostgresBlueGreenUpgradeConfig
		resume      bool
	}{
		{"cutover recovery", "Failed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{StartedAt: &now}}, nil, false},
		{"restored diagnosis", "Failed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Switchover: &platformv1alpha1.BlueGreenSwitchoverStatus{SourceFenceRestoredAt: &now}}, nil, false},
		{"requested cancellation", "Failed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{}, &platformv1alpha1.PostgresBlueGreenUpgradeConfig{Cancel: new(true)}, false},
		{"latched cancellation", "Failed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Gates: &platformv1alpha1.BlueGreenGateStatus{Cancellation: &platformv1alpha1.BlueGreenCancellationStatus{RequestedAt: &now}}}, nil, false},
		{"requested cleanup", "Completed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{}, &platformv1alpha1.PostgresBlueGreenUpgradeConfig{Cleanup: new(true)}, false},
		{"latched cleanup", "Cancelled", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaning}}, nil, false},
		{"failed cleanup", "Completed", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleanupFailed}}, nil, false},
		{"cleaned cancellation history", "Cancelled", &platformv1alpha1.PostgresBlueGreenUpgradeStatus{Cleanup: &platformv1alpha1.BlueGreenCleanupStatus{State: platformv1alpha1.BlueGreenCleanupStateCleaned}, Gates: &platformv1alpha1.BlueGreenGateStatus{Cancellation: &platformv1alpha1.BlueGreenCancellationStatus{RequestedAt: &now, CompletedAt: &now}}}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, c, inspector, preflight := readinessInspectorFixture(t)
			tc.status.AttemptID = "owned-attempt"
			parent.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new(tc.phase), Strategy: new("blueGreen"), BlueGreen: tc.status}}
			if tc.gates != nil {
				parent.Spec.PostgresMajorUpgradeConfig = &platformv1alpha1.PostgresMajorUpgradeConfig{BlueGreen: tc.gates}
			}
			reads, classReads := 0, 0
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				reads++
				if _, ok := obj.(*platformv1alpha1.PostgresClusterClass); ok {
					classReads++
					return apierrors.NewNotFound(schema.GroupResource{Resource: "postgresclusterclasses"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			result, _ := readiness.NewMonitor(inspector, time.Now).Observe(t.Context(), parent)
			require.Equal(t, "Unknown", result.State)
			require.Zero(t, preflight.calls)
			if tc.resume {
				require.Equal(t, 1, classReads, "cleaned terminal history must resume ordinary advisory observation")
			} else {
				require.Equal(t, "UpgradeInProgress", result.Reason)
				require.Zero(t, reads, "owned work suspends advisory reads before class or SQL dependencies")
			}
		})
	}
}

func TestReadinessRejectsInvalidExternalSecretIdentityAndReloadLabel(t *testing.T) {
	for _, custom := range []bool{false, true} {
		for _, role := range []string{"admin", "rw"} {
			for _, invalid := range []string{"username missing", "wrong username", "reload missing", "reload false", "secret missing", "password missing", "password empty"} {
				t.Run(fmt.Sprintf("custom=%t/%s/%s", custom, role, invalid), func(t *testing.T) {
					parent, c, inspector, _ := readinessInspectorFixture(t)
					broken := false
					inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
						List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if err := c.List(ctx, list, opts...); err != nil {
								return err
							}
							if dbs, ok := list.(*platformv1alpha1.PostgresDatabaseList); ok {
								db := &dbs.Items[0].Spec.Databases[0]
								db.PasswordConfig = &platformv1alpha1.PasswordConfig{ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "app-admin"}, ExternalRWSecretRef: corev1.LocalObjectReference{Name: "app-rw"}}
								if custom {
									db.AdminRoleName, db.RWRoleName = "custom_owner", "custom_writer"
								}
							}
							return nil
						},
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if err := c.Get(ctx, key, obj, opts...); err != nil {
								return err
							}
							if secret, ok := obj.(*corev1.Secret); ok && (key.Name == "app-admin" || key.Name == "app-rw") {
								secret.Labels = map[string]string{"cnpg.io/reload": "true"}
								username := "app_admin"
								if key.Name == "app-rw" {
									username = "app_rw"
								}
								if custom {
									if key.Name == "app-admin" {
										username = "custom_owner"
									} else {
										username = "custom_writer"
									}
								}
								secret.Data["username"] = []byte(username)
								if broken && key.Name == "app-"+role {
									switch invalid {
									case "username missing":
										delete(secret.Data, "username")
									case "wrong username":
										secret.Data["username"] = []byte("private-wrong-role")
									case "reload missing":
										delete(secret.Labels, "cnpg.io/reload")
									case "reload false":
										secret.Labels["cnpg.io/reload"] = "false"
									case "secret missing":
										return apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name)
									case "password missing":
										delete(secret.Data, "password")
									case "password empty":
										secret.Data["password"] = nil
									}
								}
							}
							return nil
						},
					})
					require.Equal(t, "Ready", inspector.Inspect(t.Context(), parent).State, "valid matched control")
					broken = true
					result := inspector.Inspect(t.Context(), parent)
					require.Equal(t, "Unknown", result.State)
					require.NotContains(t, result.Message, "private-wrong-role")
					require.NotContains(t, result.Message, "fixture-value")
				})
			}
		}
	}
}

func TestReadinessClassifiesKnownUnsupportedAndUnobservedSourceMajors(t *testing.T) {
	for _, tc := range []struct {
		major         int
		state, reason string
	}{{16, "NotReady", mvutypes.ReasonSourcePrerequisiteFailed}, {0, "Unknown", "SourceVersionUnknown"}} {
		t.Run(fmt.Sprint(tc.major), func(t *testing.T) {
			parent, c, inspector, preflight := readinessInspectorFixture(t)
			inspector.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if source, ok := obj.(*cnpgv1.Cluster); ok {
					source.Status.PGDataImageInfo.MajorVersion = tc.major
				}
				return nil
			}})
			result := inspector.Inspect(t.Context(), parent)
			require.Equal(t, tc.state, result.State)
			require.Equal(t, tc.reason, result.Reason)
			require.Zero(t, preflight.calls)
		})
	}
}

func TestReadinessCredentialCacheStillValidatesEveryExpectedRole(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Secret{Name: "admin", Namespace: "default", Labels: map[string]string{"cnpg.io/reload": "true"}, Data: map[string][]byte{"username": []byte("shared_owner"), "password": []byte("fixture")}},
		&corev1.Secret{Name: "rw", Namespace: "default", Labels: map[string]string{"cnpg.io/reload": "true"}, Data: map[string][]byte{"username": []byte("shared_writer"), "password": []byte("fixture")}},
	).Build()
	definition := platformv1alpha1.DatabaseDefinition{Name: "app", AdminRoleName: "shared_owner", RWRoleName: "shared_writer", PasswordConfig: &platformv1alpha1.PasswordConfig{ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "admin"}, ExternalRWSecretRef: corev1.LocalObjectReference{Name: "rw"}}}
	first := declaredDatabase{name: "app", definition: definition}
	second := first
	second.name, second.definition.Name = "another", "another"
	baseline := sourceBaseline{client: c, key: client.ObjectKey{Namespace: "default"}}
	require.NoError(t, baseline.observeApplicationCredentials(t.Context(), []declaredDatabase{first, second}), "both references expect the observed shared identities")
	for _, role := range []string{"admin", "rw"} {
		changed := second
		if role == "admin" {
			changed.definition.AdminRoleName = "different_owner"
		} else {
			changed.definition.RWRoleName = "different_writer"
		}
		require.ErrorContains(t, baseline.observeApplicationCredentials(t.Context(), []declaredDatabase{first, changed}), "username does not match", "cached Secret contents cannot prove a different expected role")
	}
}
