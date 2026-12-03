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
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("SOK API authorization failures", func() {
	It("preserves a ConfigMap after denied UPDATE and recovers with a named grant", func(ctx SpecContext) {
		namespace, role, actorConfig := newRBACDenialFixture(ctx, []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"settings"}, Verbs: []string{"get"},
		}})
		actor, err := client.NewWithWatch(actorConfig, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		current := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: namespace}, Data: map[string]string{"revision": "before"}}
		unrelated := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: namespace}, Data: map[string]string{"revision": "before"}}
		for _, object := range []client.Object{current, unrelated} {
			Expect(k8sClient.Create(ctx, object)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, object)).To(Succeed()) })
		}
		Eventually(func() error {
			return actor.Get(ctx, client.ObjectKeyFromObject(current), &corev1.ConfigMap{})
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

		desired := current.DeepCopy()
		desired.Data["revision"] = "after"
		updated, err := k8sops.ApplyConfigMap(ctx, actor, desired)
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("cannot update"))
		Expect(err.Error()).To(ContainSubstring(namespace))
		Expect(err.Error()).To(ContainSubstring(current.Name))
		Expect(updated).To(BeFalse())
		persisted := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(current), persisted)).To(Succeed())
		Expect(persisted.Data).To(Equal(current.Data))
		Expect(persisted.ResourceVersion).To(Equal(current.ResourceVersion))

		role.Rules[0].Verbs = append(role.Rules[0].Verbs, "update")
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, err := k8sops.ApplyConfigMap(ctx, actor, desired)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(updated).To(BeTrue())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(current), persisted)).To(Succeed())
		Expect(persisted.Data).To(Equal(desired.Data))
		unrelated.Data["revision"] = "after"
		Expect(apierrors.IsForbidden(actor.Update(ctx, unrelated))).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unrelated), persisted)).To(Succeed())
		Expect(persisted.Data["revision"]).To(Equal("before"))
	}, SpecTimeout(60*time.Second))

	It("checks Secret LIST and fresh WATCH separately and observes recovery", func(ctx SpecContext) {
		namespace, role, actorConfig := newRBACDenialFixture(ctx, nil)
		actor, err := client.NewWithWatch(actorConfig, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "observed", Namespace: namespace, Annotations: map[string]string{"revision": "before"}}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })

		listed := &corev1.SecretList{}
		err = actor.List(ctx, listed, client.InNamespace(namespace))
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("cannot list"))
		role.Rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list"}}}
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(actor.List(ctx, listed, client.InNamespace(namespace))).To(Succeed())
			g.Expect(listed.Items).To(HaveLen(1))
			g.Expect(listed.Items[0].Name).To(Equal(secret.Name))
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

		watchOptions := []client.ListOption{
			client.InNamespace(namespace),
			client.MatchingFields{"metadata.name": secret.Name},
			&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: listed.ResourceVersion}},
		}
		deniedWatch, err := actor.Watch(ctx, &corev1.SecretList{}, watchOptions...)
		if deniedWatch != nil {
			deniedWatch.Stop()
		}
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("cannot watch"))
		role.Rules[0].Verbs = append(role.Rules[0].Verbs, "watch")
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		var stream watch.Interface
		Eventually(func(g Gomega) {
			stream, err = actor.Watch(ctx, &corev1.SecretList{}, watchOptions...)
			g.Expect(err).NotTo(HaveOccurred())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(stream).NotTo(BeNil())
		DeferCleanup(stream.Stop)

		secret.Annotations["revision"] = "after"
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		Eventually(func(g Gomega) {
			var event watch.Event
			g.Expect(stream.ResultChan()).To(Receive(&event))
			g.Expect(event.Type).To(Equal(watch.Modified))
			observed, ok := event.Object.(*corev1.Secret)
			g.Expect(ok).To(BeTrue())
			g.Expect(observed.Name).To(Equal(secret.Name))
			g.Expect(observed.Annotations["revision"]).To(Equal("after"))
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())
		Expect(apierrors.IsForbidden(actor.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}))).To(BeTrue())
	}, SpecTimeout(60*time.Second))

	It("keeps a cold Secret cache unsynced after denied LIST and recovers the same cache", func(ctx SpecContext) {
		namespace, role, actorConfig := newRBACDenialFixture(ctx, nil)
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cached", Namespace: namespace, Annotations: map[string]string{"revision": "before"}}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })

		forbiddenList := make(chan struct{}, 1)
		actorConfig.Wrap(func(base http.RoundTripper) http.RoundTripper {
			return rbacDenialRoundTripper(func(request *http.Request) (*http.Response, error) {
				response, err := base.RoundTrip(request)
				if err == nil && response != nil && response.StatusCode == http.StatusForbidden && request.Method == http.MethodGet &&
					request.URL.Path == "/api/v1/namespaces/"+namespace+"/secrets" && request.URL.Query().Get("watch") != "true" {
					select {
					case forbiddenList <- struct{}{}:
					default:
					}
				}
				return response, err
			})
		})
		secretCache, err := cache.New(actorConfig, cache.Options{
			Scheme: k8sClient.Scheme(), DefaultNamespaces: map[string]cache.Config{namespace: {}},
		})
		Expect(err).NotTo(HaveOccurred())
		runCtx, stop := context.WithCancel(ctx)
		informer, err := secretCache.GetInformer(runCtx, &corev1.Secret{}, cache.BlockUntilSynced(false))
		Expect(err).NotTo(HaveOccurred())
		done := make(chan error, 1)
		go func() { done <- secretCache.Start(runCtx) }()
		DeferCleanup(func(ctx SpecContext) {
			stop()
			Eventually(done, 5*time.Second).WithContext(ctx).Should(Receive(BeNil()))
		}, NodeTimeout(5*time.Second))

		Eventually(forbiddenList, 15*time.Second).Should(Receive())
		Expect(informer.HasSynced()).To(BeFalse())
		role.Rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list", "watch"}}}
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		syncCtx, cancelSync := context.WithTimeout(ctx, 15*time.Second)
		defer cancelSync()
		Expect(secretCache.WaitForCacheSync(syncCtx)).To(BeTrue())
		Expect(informer.HasSynced()).To(BeTrue())
		cached := &corev1.Secret{}
		Expect(secretCache.Get(ctx, client.ObjectKeyFromObject(secret), cached)).To(Succeed())
		Expect(cached.Annotations["revision"]).To(Equal("before"))

		secret.Annotations["revision"] = "after"
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		Eventually(func(g Gomega) {
			observed := &corev1.Secret{}
			g.Expect(secretCache.Get(ctx, client.ObjectKeyFromObject(secret), observed)).To(Succeed())
			g.Expect(observed.Annotations["revision"]).To(Equal("after"))
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())
	}, SpecTimeout(60*time.Second))
})

// Each spec uses a unique identity and disposable policy, independent of shipped grants.
func newRBACDenialFixture(ctx SpecContext, rules []rbacv1.PolicyRule) (string, *rbacv1.Role, *rest.Config) {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "rbac-denial-"}}
	Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "actor", Namespace: namespace.Name}}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "actor", Namespace: namespace.Name}, Rules: rules}
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "actor", Namespace: namespace.Name},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: account.Name, Namespace: namespace.Name}},
	}
	for _, object := range []client.Object{account, role, binding} {
		Expect(k8sClient.Create(ctx, object)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, object)).To(Succeed()) })
	}
	actorConfig := rest.CopyConfig(cfg)
	actorConfig.Timeout = 10 * time.Second
	actorConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + namespace.Name + ":" + account.Name,
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + namespace.Name},
	}
	return namespace.Name, role, actorConfig
}

type rbacDenialRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip rbacDenialRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}
