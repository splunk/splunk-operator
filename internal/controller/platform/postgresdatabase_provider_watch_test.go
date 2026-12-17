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

package controller

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

type servingArtifactWatchClient struct {
	client.Client
	configMapKey client.ObjectKey
	observations atomic.Int64
}

func (c *servingArtifactWatchClient) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	err := c.Client.Get(ctx, key, object, options...)
	if _, ok := object.(*corev1.ConfigMap); ok && key == c.configMapKey && err == nil {
		c.observations.Add(1)
	}
	return err
}

func TestCNPGDatabasePredicate(t *testing.T) {
	original := &cnpgv1.Database{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 3}}
	for _, tc := range []struct {
		name   string
		change func(*cnpgv1.Database)
		want   bool
	}{
		{"unchanged", func(*cnpgv1.Database) {}, false},
		{"resource version only", func(db *cnpgv1.Database) { db.ResourceVersion = "2" }, false},
		{"unrelated labels", func(db *cnpgv1.Database) { db.Labels = map[string]string{"example.com/note": "updated"} }, false},
		{"spec generation", func(db *cnpgv1.Database) { db.Generation++ }, true},
		{"deletion starts", func(db *cnpgv1.Database) { db.DeletionTimestamp = new(metav1.Now()) }, true},
		{"controller owner", func(db *cnpgv1.Database) {
			db.OwnerReferences = []metav1.OwnerReference{{APIVersion: "platform.splunk.com/v1alpha1", Kind: "PostgresDatabase", Name: "another", UID: "another-uid", Controller: new(true)}}
		}, true},
		{"applied false", func(db *cnpgv1.Database) { db.Status.Applied = new(false) }, true},
		{"applied absent", func(db *cnpgv1.Database) { db.Status.Applied = nil }, true},
		{"observed generation", func(db *cnpgv1.Database) { db.Status.ObservedGeneration-- }, true},
		{"provider message", func(db *cnpgv1.Database) { db.Status.Message = "database rejected" }, true},
		{"extension status", func(db *cnpgv1.Database) {
			db.Status.Extensions = []cnpgv1.DatabaseObjectStatus{{Name: "pg_trgm", Message: "extension rejected"}}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := original.DeepCopy()
			tc.change(updated)
			pred := cnpgDatabasePredicator()
			require.Equal(t, tc.want, pred.Update(event.UpdateEvent{ObjectOld: original, ObjectNew: updated}))
			require.Equal(t, tc.want, pred.Update(event.UpdateEvent{ObjectOld: updated, ObjectNew: original}), "recovery must trigger too")
		})
	}
	pred := cnpgDatabasePredicator()
	require.True(t, pred.Create(event.CreateEvent{Object: original}))
	require.True(t, pred.Delete(event.DeleteEvent{Object: original}))
	require.False(t, pred.Update(event.UpdateEvent{}))
	require.False(t, pred.Update(event.UpdateEvent{ObjectOld: original, ObjectNew: new(corev1.Secret)}))
}

var _ = Describe("CNPG Database readiness watch", Label("postgres", "postgres-watch"), func() {
	for _, deletion := range []string{"database", "parent"} {
		It("reconciles status-only readiness changes and "+deletion+" deletion through the controller queue", func(ctx SpecContext) {
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "database-provider-watch-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(cleanupCtx SpecContext) { Expect(k8sClient.Delete(cleanupCtx, namespace)).To(Succeed()) }, NodeTimeout(10*time.Second))
			scenario := newReadyClusterScenario(namespace.Name, "tenant", "primary", "primary", "app")
			reconcilePostgresDatabaseToReady(ctx, scenario, false)
			providerKey := client.ObjectKey{Name: scenario.cnpgDatabaseName(), Namespace: namespace.Name}
			provider := new(cnpgv1.Database)
			Expect(k8sClient.Get(ctx, providerKey, provider)).To(Succeed())
			generation := provider.Generation

			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme: clientgoscheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
				Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace.Name: {}}},
				Controller: controllerconfig.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&PostgresDatabaseReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: record.NewFakeRecorder(100)}).SetupWithManager(mgr)).To(Succeed())
			managerCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- mgr.Start(managerCtx) }()
			DeferCleanup(func() {
				cancel()
				Eventually(done, 10*time.Second).Should(Receive(Succeed()))
			})
			Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())
			ready := func() bool {
				current := fetchPostgresDatabase(ctx, scenario.requestName)
				return current.Status.Databases[0].Ready
			}
			Consistently(ready, 300*time.Millisecond, 20*time.Millisecond).Should(BeTrue())

			By("withdrawing and restoring readiness on status-only Applied updates")
			for _, applied := range []bool{false, true} {
				Expect(k8sClient.Get(ctx, providerKey, provider)).To(Succeed())
				provider.Status.Applied = new(applied)
				Expect(k8sClient.Status().Update(ctx, provider)).To(Succeed())
				Expect(provider.Generation).To(Equal(generation))
				Eventually(func(g Gomega) {
					cached := new(cnpgv1.Database)
					g.Expect(mgr.GetClient().Get(ctx, providerKey, cached)).To(Succeed())
					g.Expect(cached.Status.Applied).To(Equal(new(applied)))
				}).Should(Succeed())
				Eventually(ready, 4*time.Second, 20*time.Millisecond).Should(Equal(applied), "the provider event must reconcile before the 15-second pending retry")
			}

			By("watching the provider's observed generation independently of its spec")
			for _, observed := range []int64{generation - 1, generation} {
				Expect(k8sClient.Get(ctx, providerKey, provider)).To(Succeed())
				provider.Status.ObservedGeneration = observed
				Expect(k8sClient.Status().Update(ctx, provider)).To(Succeed())
				Eventually(ready, 4*time.Second, 20*time.Millisecond).Should(Equal(observed == generation))
			}

			if deletion == "parent" {
				By("withdrawing readiness on a status-free parent deletion update")
				parent := new(platformApi.PostgresCluster)
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: scenario.clusterName, Namespace: namespace.Name}, parent)).To(Succeed())
				parent.Finalizers = []string{"example.com/hold"}
				Expect(k8sClient.Update(ctx, parent)).To(Succeed())
				Expect(k8sClient.Delete(ctx, parent)).To(Succeed())
				Eventually(ready, 4*time.Second, 20*time.Millisecond).Should(BeFalse())
				return
			}
			By("withdrawing readiness when deletion starts while the finalizer keeps the provider present")
			Expect(k8sClient.Get(ctx, providerKey, provider)).To(Succeed())
			provider.Finalizers = []string{"example.com/hold"}
			Expect(k8sClient.Update(ctx, provider)).To(Succeed())
			Expect(k8sClient.Delete(ctx, provider)).To(Succeed())
			Eventually(ready, 4*time.Second, 20*time.Millisecond).Should(BeFalse())
			Expect(k8sClient.Get(ctx, providerKey, provider)).To(Succeed())
			Expect(provider.DeletionTimestamp).NotTo(BeNil())
		}, NodeTimeout(45*time.Second))
	}
})

var _ = Describe("Terminal serving artifact lifecycle watch", Label("postgres", "postgres-watch"), func() {
	for _, kind := range []string{"configmap", "managed secret", "external secret", "ownerless managed secret", "ownerless configmap", "managed admin owner", "managed rw owner"} {
		ownerChange := strings.HasSuffix(kind, " owner")
		change := "deletion starts for " + kind
		if ownerChange {
			change = "controller ownership changes for " + strings.TrimSuffix(kind, " owner")
		}
		It("withdraws serving readiness when "+change, func(ctx SpecContext) {
			namespace := &corev1.Namespace{GenerateName: "serving-artifact-delete-"}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(cleanupCtx SpecContext) { Expect(k8sClient.Delete(cleanupCtx, namespace)).To(Succeed()) }, NodeTimeout(10*time.Second))
			scenario := newReadyClusterScenario(namespace.Name, "tenant", "primary", "primary", "app")
			if kind == "external secret" {
				seedReadyClusterScenarioWithDatabase(ctx, scenario, false, platformApi.DatabaseDefinition{Name: scenario.dbName, PasswordConfig: &platformApi.PasswordConfig{
					ExternalAdminSecretRef: corev1.LocalObjectReference{Name: "external-admin"},
					ExternalRWSecretRef:    corev1.LocalObjectReference{Name: "external-rw"},
				}}, 2)
				for name, role := range map[string]string{"external-admin": adminRoleNameForTest(scenario.dbName), "external-rw": rwRoleNameForTest(scenario.dbName)} {
					Expect(k8sClient.Create(ctx, &corev1.Secret{Name: name, Namespace: namespace.Name, Labels: map[string]string{"cnpg.io/reload": "true"}, Data: map[string][]byte{"username": []byte(role), "password": []byte("test-password")}})).To(Succeed())
				}
				result, err := reconcilePostgresDatabase(ctx, scenario.requestName)
				expectImmediateReconcileResult(result, err)
				current := expectFinalizerAdded(ctx, scenario.requestName)
				seedExistingDatabaseStatus(ctx, current, scenario.dbName)
				result, err = reconcilePostgresDatabase(ctx, scenario.requestName)
				expectReconcileResult(result, err, 15*time.Second)
				expectManagedRolesPatched(ctx, scenario)
				result, err = reconcilePostgresDatabase(ctx, scenario.requestName)
				expectReconcileResult(result, err, 15*time.Second)
				provider := expectCNPGDatabaseCreated(ctx, scenario, current)
				markCNPGDatabaseAppliedWithBootstrap(ctx, provider)
				result, err = reconcilePostgresDatabase(ctx, scenario.requestName)
				expectEmptyReconcileResult(result, err)
			} else {
				reconcilePostgresDatabaseToReady(ctx, scenario, false)
			}
			current := fetchPostgresDatabase(ctx, scenario.requestName)
			Expect(current.Status.Databases[0].Ready).To(BeTrue())
			row := current.Status.Databases[0]
			current.Status.Phase, current.Status.ReconcileFailureType = new("Failed"), "Privileges"
			current.Status.ObservedGeneration = new(current.Generation)
			for _, condition := range []string{"Ready", "PrivilegesReady"} {
				meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: condition, Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailureScoped", Message: "Initial application privileges failed for another database", ObservedGeneration: current.Generation})
			}
			Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
			original := current.Status.DeepCopy()
			var artifact client.Object = &corev1.Secret{Name: row.RWUserSecretRef.Name, Namespace: namespace.Name}
			if strings.Contains(kind, "configmap") {
				artifact = &corev1.ConfigMap{Name: row.ConfigMapRef.Name, Namespace: namespace.Name}
			} else if strings.Contains(kind, "admin") {
				artifact.SetName(row.AdminUserSecretRef.Name)
			}
			key := client.ObjectKeyFromObject(artifact)
			Expect(k8sClient.Get(ctx, key, artifact)).To(Succeed())
			if strings.HasPrefix(kind, "ownerless") {
				artifact.SetOwnerReferences(nil)
			}
			artifact.SetFinalizers([]string{"test.example/hold-serving-artifact"})
			Expect(k8sClient.Update(ctx, artifact)).To(Succeed())

			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme: clientgoscheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
				Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace.Name: {}}},
				Controller: controllerconfig.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			tracked := &servingArtifactWatchClient{Client: mgr.GetClient(), configMapKey: client.ObjectKey{Namespace: namespace.Name, Name: row.ConfigMapRef.Name}}
			Expect((&PostgresDatabaseReconciler{Client: tracked, Scheme: mgr.GetScheme(), Recorder: record.NewFakeRecorder(100)}).SetupWithManager(mgr)).To(Succeed())
			managerCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- mgr.Start(managerCtx) }()
			DeferCleanup(func() { cancel(); Eventually(done, 10*time.Second).Should(Receive(Succeed())) })
			Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())
			ready := func() bool { return fetchPostgresDatabase(ctx, scenario.requestName).Status.Databases[0].Ready }
			Eventually(tracked.observations.Load, 5*time.Second, 20*time.Millisecond).Should(BeNumerically(">", 0), "the initial terminal pass must observe the healthy bundle")
			Consistently(ready, 400*time.Millisecond, 20*time.Millisecond).Should(BeTrue())

			owners := artifact.GetOwnerReferences()
			if ownerChange {
				artifact.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "another-owner", UID: "another-owner-uid", Controller: new(true)}})
				Expect(k8sClient.Update(ctx, artifact)).To(Succeed())
			} else {
				Expect(k8sClient.Delete(ctx, artifact)).To(Succeed())
			}
			Eventually(func() bool {
				if err := mgr.GetClient().Get(ctx, key, artifact); err != nil {
					return false
				}
				if ownerChange {
					owner := metav1.GetControllerOf(artifact)
					return owner != nil && owner.UID == "another-owner-uid"
				}
				return artifact.GetDeletionTimestamp() != nil
			}, 3*time.Second, 20*time.Millisecond).Should(BeTrue(), "the cache must observe the dependency change")
			Eventually(ready, 4*time.Second, 20*time.Millisecond).Should(BeFalse(), "the event must reach the production queue before the 15-second dependency retry")
			observed := fetchPostgresDatabase(ctx, scenario.requestName)
			Expect(observed.Status.Databases[0].DatabaseUID).To(Equal(original.Databases[0].DatabaseUID))
			Expect(observed.Status.ReconcileFailureType).To(Equal(original.ReconcileFailureType))
			Expect(meta.FindStatusCondition(observed.Status.Conditions, "PrivilegesReady")).To(Equal(meta.FindStatusCondition(original.Conditions, "PrivilegesReady")))
			Expect(k8sClient.Get(ctx, key, artifact)).To(Succeed())
			if ownerChange {
				Expect(metav1.GetControllerOf(artifact).UID).To(Equal(types.UID("another-owner-uid")), "terminal recovery must not steal ownership")
				artifact.SetOwnerReferences(owners)
				Expect(k8sClient.Update(ctx, artifact)).To(Succeed())
				Eventually(ready, 4*time.Second, 20*time.Millisecond).Should(BeTrue(), "the ownership restoration event must recover readiness before the pending retry")
				observed = fetchPostgresDatabase(ctx, scenario.requestName)
				Expect(observed.Status.Databases[0].DatabaseUID).To(Equal(original.Databases[0].DatabaseUID))
				Expect(observed.Status.ReconcileFailureType).To(Equal(original.ReconcileFailureType))
				Expect(meta.FindStatusCondition(observed.Status.Conditions, "PrivilegesReady")).To(Equal(meta.FindStatusCondition(original.Conditions, "PrivilegesReady")))
			} else {
				Expect(artifact.GetDeletionTimestamp()).NotTo(BeNil(), "a final removal event must not be needed")
			}
		}, NodeTimeout(35*time.Second))
	}
})

var _ = Describe("Terminal database managed Secret recovery", Label("postgres", "postgres-watch"), func() {
	It("recovers from an ownerless Secret repair through a read-only queue retry", func(ctx SpecContext) {
		namespace := &corev1.Namespace{GenerateName: "terminal-secret-retry-"}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(cleanupCtx SpecContext) { Expect(k8sClient.Delete(cleanupCtx, namespace)).To(Succeed()) }, NodeTimeout(10*time.Second))
		scenario := newReadyClusterScenario(namespace.Name, "tenant", "primary", "primary", "app")
		reconcilePostgresDatabaseToReady(ctx, scenario, false)
		current := fetchPostgresDatabase(ctx, scenario.requestName)
		current.Status.Phase = new("Failed")
		current.Status.ReconcileFailureType = "Privileges"
		for _, condition := range []string{"Ready", "PrivilegesReady"} {
			meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: condition, Status: metav1.ConditionFalse, Reason: "PrivilegesTerminalFailureScoped", Message: "Initial application privileges failed for another database", ObservedGeneration: current.Generation})
		}
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		original := current.Status.DeepCopy()
		secret := new(corev1.Secret)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: current.Status.Databases[0].AdminUserSecretRef.Name, Namespace: namespace.Name}, secret)).To(Succeed())
		Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: clientgoscheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0", Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{namespace.Name: {}}}, Controller: controllerconfig.Controller{SkipNameValidation: new(true)}})
		Expect(err).NotTo(HaveOccurred())
		Expect((&PostgresDatabaseReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: record.NewFakeRecorder(100)}).SetupWithManager(mgr)).To(Succeed())
		managerCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(managerCtx) }()
		DeferCleanup(func() { cancel(); Eventually(done, 10*time.Second).Should(Receive(Succeed())) })
		Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())
		Eventually(func() bool { return fetchPostgresDatabase(ctx, scenario.requestName).Status.Databases[0].Ready }, 5*time.Second, 20*time.Millisecond).Should(BeFalse())
		secret.ResourceVersion, secret.UID, secret.OwnerReferences = "", "", nil
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		Eventually(func() bool { return fetchPostgresDatabase(ctx, scenario.requestName).Status.Databases[0].Ready }, 25*time.Second, 100*time.Millisecond).Should(BeTrue(), "repair must recover without an unrelated provider update")
		recovered := fetchPostgresDatabase(ctx, scenario.requestName)
		Expect(recovered.Status.ReconcileFailureType).To(Equal(original.ReconcileFailureType))
		Expect(meta.FindStatusCondition(recovered.Status.Conditions, "PrivilegesReady")).To(Equal(meta.FindStatusCondition(original.Conditions, "PrivilegesReady")))
		Expect(recovered.Status.Databases[0].DatabaseUID).To(Equal(original.Databases[0].DatabaseUID))
	}, NodeTimeout(40*time.Second))
})
