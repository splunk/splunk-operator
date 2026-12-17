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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splreconcile "github.com/splunk/splunk-operator/pkg/splunk/reconcile"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Noah dependency authorization", func() {
	It("clears stale success after a forbidden auth Secret read and recovers with a named grant", func(ctx SpecContext) {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "noah-authorization-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "resolver", Namespace: namespace.Name}}
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "resolver", Namespace: namespace.Name}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{enterpriseApi.GroupVersion.Group}, Resources: []string{"noahclusters"}, ResourceNames: []string{"noah"}, Verbs: []string{"get"},
		}}}
		binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "resolver", Namespace: namespace.Name},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: account.Name, Namespace: namespace.Name}},
		}
		noah := &enterpriseApi.NoahCluster{ObjectMeta: metav1.ObjectMeta{Name: "noah", Namespace: namespace.Name}, Spec: enterpriseApi.NoahClusterSpec{
			Endpoint: "https://noah.invalid", Tenant: "authorization-test", AuthSecretRef: corev1.LocalObjectReference{Name: "noah-auth"},
		}}
		auth := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "noah-auth", Namespace: namespace.Name}, StringData: map[string]string{"pass4SymmKey": "disposable-test-credential"}}
		unrelated := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: namespace.Name}}
		for _, object := range []client.Object{account, role, binding, noah, auth, unrelated} {
			Expect(k8sClient.Create(ctx, object)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, object)).To(Succeed()) })
		}

		actorConfig := rest.CopyConfig(cfg)
		actorConfig.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + namespace.Name + ":" + account.Name,
			Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + namespace.Name},
		}
		actor, err := client.New(actorConfig, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(actor.Get(ctx, client.ObjectKeyFromObject(noah), &enterpriseApi.NoahCluster{})).To(Succeed())
			g.Expect(apierrors.IsForbidden(actor.Get(ctx, client.ObjectKeyFromObject(auth), &corev1.Secret{}))).To(BeTrue())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

		// This exercises dependency resolution directly, without starting a workload reconciler.
		cr := &enterpriseApi.IndexerCluster{ObjectMeta: metav1.ObjectMeta{Name: "indexer", Namespace: namespace.Name, Generation: 7}, Spec: enterpriseApi.IndexerClusterSpec{NoahClusterRef: &corev1.LocalObjectReference{Name: noah.Name}}}
		cr.Status.Conditions = []metav1.Condition{{Type: string(enterpriseApi.ConditionNoahDependencyResolved), Status: metav1.ConditionTrue, Reason: string(enterpriseApi.ReasonNoahDependencyResolved), Message: "stale success", ObservedGeneration: 6}}
		result := splreconcile.ResolveNoahDependency(ctx, actor, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)
		Expect(apierrors.IsForbidden(result.ReconcileErr)).To(BeTrue())
		Expect(result.Runtime).To(BeNil())
		Expect(result.StateKnown).To(BeFalse())
		Expect(result.Phase).To(Equal(enterpriseApi.PhaseError))
		condition := splcommon.GetCondition(cr.Status.Conditions, enterpriseApi.ConditionNoahDependencyResolved)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionUnknown))
		Expect(condition.Reason).To(Equal(string(enterpriseApi.ReasonNoahDependencyUnknown)))
		Expect(condition.ObservedGeneration).To(Equal(cr.Generation))
		Expect(condition.Message).To(ContainSubstring(namespace.Name + "/" + auth.Name))
		Expect(condition.Message).To(ContainSubstring(string(metav1.StatusReasonForbidden)))
		Expect(condition.Message).NotTo(ContainSubstring("stale success"))

		role.Rules = append(role.Rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{auth.Name}, Verbs: []string{"get"}})
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		Eventually(func(g Gomega) {
			result := splreconcile.ResolveNoahDependency(ctx, actor, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)
			g.Expect(result.ReconcileErr).NotTo(HaveOccurred())
			g.Expect(result.Runtime).NotTo(BeNil())
			g.Expect(result.StateKnown).To(BeTrue())
			condition := splcommon.GetCondition(cr.Status.Conditions, enterpriseApi.ConditionNoahDependencyResolved)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(condition.Reason).To(Equal(string(enterpriseApi.ReasonNoahDependencyResolved)))
			g.Expect(condition.ObservedGeneration).To(Equal(cr.Generation))
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(apierrors.IsForbidden(actor.Get(ctx, client.ObjectKeyFromObject(unrelated), &corev1.Secret{}))).To(BeTrue())
	}, SpecTimeout(60*time.Second))
})
