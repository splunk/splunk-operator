/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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

	"github.com/splunk/splunk-operator/internal/controller/testutils"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"

	"fmt"

	"github.com/pkg/errors"
	splclient "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	searchheadcluster "github.com/splunk/splunk-operator/pkg/splunk/reconcile/searchheadcluster"
	shcworkflow "github.com/splunk/splunk-operator/pkg/splunk/workflow/shc"
)

var defaultSearchHeadClusterApply = searchheadcluster.Apply
var defaultSearchHeadClusterApplySearchHeadCluster = searchheadcluster.ApplySearchHeadCluster

var _ = Describe("SearchHeadCluster Controller", Label("integration"), func() {

	AfterEach(func() {
		searchheadcluster.Apply = defaultSearchHeadClusterApply
		searchheadcluster.ApplySearchHeadCluster = defaultSearchHeadClusterApplySearchHeadCluster
	})

	Context("SearchHeadCluster Management", func() {

		It("Get SearchHeadCluster custom resource should failed", func() {
			namespace := "ns-splunk-shc-1"
			searchheadcluster.Apply = func(ctx context.Context, client splcommon.ControllerClient, namespacedName types.NamespacedName, _ record.EventRecorder, _ splcommon.SplunkVersionPolicy, _ shcworkflow.NewSplunkClientFunc) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}
			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			// check when resource not found
			_, err := GetSearchHeadCluster("test", nsSpecs.Name)
			Expect(err.Error()).Should(Equal("searchheadclusters.enterprise.splunk.com \"test\" not found"))
			Expect(k8sClient.Delete(context.Background(), nsSpecs)).Should(Succeed())
		})

		It("Create SearchHeadCluster custom resource with annotations should pause", func() {
			namespace := "ns-splunk-shc-2"
			searchheadcluster.Apply = func(ctx context.Context, client splcommon.ControllerClient, namespacedName types.NamespacedName, _ record.EventRecorder, _ splcommon.SplunkVersionPolicy, _ shcworkflow.NewSplunkClientFunc) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}
			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			annotations := make(map[string]string)
			annotations[enterpriseApi.SearchHeadClusterPausedAnnotation] = "true"
			CreateSearchHeadCluster("test", nsSpecs.Name, annotations, enterpriseApi.PhaseReady)
			ssSpec, _ := GetSearchHeadCluster("test", nsSpecs.Name)
			annotations = map[string]string{}
			ssSpec.Annotations = annotations
			ssSpec.Status.DeployerPhase = "Ready"
			ssSpec.Status.Phase = "Ready"
			UpdateSearchHeadCluster(ssSpec, enterpriseApi.PhaseReady)
			DeleteSearchHeadCluster("test", nsSpecs.Name)
			Expect(k8sClient.Delete(context.Background(), nsSpecs)).Should(Succeed())
		})

		It("Create SearchHeadCluster custom resource should succeeded", func() {
			namespace := "ns-splunk-shc-3"
			searchheadcluster.Apply = func(ctx context.Context, client splcommon.ControllerClient, namespacedName types.NamespacedName, _ record.EventRecorder, _ splcommon.SplunkVersionPolicy, _ shcworkflow.NewSplunkClientFunc) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}
			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			annotations := make(map[string]string)
			CreateSearchHeadCluster("test", nsSpecs.Name, annotations, enterpriseApi.PhaseReady)
			DeleteSearchHeadCluster("test", nsSpecs.Name)
			Expect(k8sClient.Delete(context.Background(), nsSpecs)).Should(Succeed())
		})

		It("preserves the injected observation client across unpaused reconciles", func() {
			namespace := "ns-splunk-shc-4"
			observationHTTPClient := splclient.NewSearchHeadObservationHTTPClient()
			DeferCleanup(observationHTTPClient.CloseIdleConnections)
			dispatches := 0
			applySearchHeadCluster := searchheadcluster.ApplySearchHeadCluster
			searchheadcluster.ApplySearchHeadCluster = func(ctx context.Context, c splcommon.ControllerClient, cr *enterpriseApi.SearchHeadCluster, policy splcommon.SplunkVersionPolicy, newObservationClient shcworkflow.NewSplunkClientFunc) (reconcile.Result, error) {
				if cr.Namespace != namespace || cr.Name != "test" {
					return applySearchHeadCluster(ctx, c, cr, policy, newObservationClient)
				}
				Expect(newObservationClient).NotTo(BeNil())
				Expect(newObservationClient("", "", "").Client).To(BeIdenticalTo(observationHTTPClient))
				dispatches++
				return reconcile.Result{}, nil
			}
			ctx := context.TODO()
			builder := fake.NewClientBuilder().WithStatusSubresource(&enterpriseApi.SearchHeadCluster{})
			c := builder.Build()
			instance := SearchHeadClusterReconciler{
				Client:               c,
				Scheme:               scheme.Scheme,
				NewObservationClient: splclient.NewSearchHeadObservationClientFactory(observationHTTPClient),
			}
			request := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test",
					Namespace: namespace,
				},
			}
			// reconcile for the first time err is resource not found
			_, err := instance.Reconcile(ctx, request)
			Expect(err).ToNot(HaveOccurred())
			// create resource first and then reconcile for the first time
			ssSpec := testutils.NewSearchHeadCluster("test", namespace, "image")
			Expect(c.Create(ctx, ssSpec)).Should(Succeed())
			// reconcile with updated annotations for pause
			annotations := make(map[string]string)
			annotations[enterpriseApi.SearchHeadClusterPausedAnnotation] = "true"
			ssSpec.Annotations = annotations
			Expect(c.Update(ctx, ssSpec)).Should(Succeed())
			_, err = instance.Reconcile(ctx, request)
			Expect(err).ToNot(HaveOccurred())
			// verify Paused=True condition was written
			Expect(c.Get(ctx, request.NamespacedName, ssSpec)).Should(Succeed())
			pausedCond := meta.FindStatusCondition(ssSpec.Status.Conditions, string(enterpriseApi.ConditionPaused))
			Expect(pausedCond).ToNot(BeNil())
			Expect(pausedCond.Status).To(Equal(metav1.ConditionTrue))
			// reconcile after removing annotations for pause
			annotations = map[string]string{}
			ssSpec.Annotations = annotations
			Expect(c.Update(ctx, ssSpec)).Should(Succeed())
			_, err = instance.Reconcile(ctx, request)
			Expect(err).ToNot(HaveOccurred())
			// verify Paused=False condition was written
			Expect(c.Get(ctx, request.NamespacedName, ssSpec)).Should(Succeed())
			pausedCond = meta.FindStatusCondition(ssSpec.Status.Conditions, string(enterpriseApi.ConditionPaused))
			Expect(pausedCond).ToNot(BeNil())
			Expect(pausedCond.Status).To(Equal(metav1.ConditionFalse))
			_, err = instance.Reconcile(ctx, request)
			Expect(err).ToNot(HaveOccurred())
			Expect(dispatches).To(Equal(2))
		})

		It("Reconcile emits Stalled Warning on every terminal failure reconcile", func() {
			namespace := "ns-splunk-shc-stalled"
			ctx := context.TODO()
			builder := fake.NewClientBuilder().WithStatusSubresource(&enterpriseApi.SearchHeadCluster{})
			c := builder.Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := SearchHeadClusterReconciler{
				Client:   c,
				Scheme:   scheme.Scheme,
				Recorder: recorder,
			}
			ssSpec := testutils.NewSearchHeadCluster("test", namespace, "image")
			Expect(c.Create(ctx, ssSpec)).Should(Succeed())

			searchheadcluster.ApplySearchHeadCluster = func(ctx context.Context, cl splcommon.ControllerClient, instance *enterpriseApi.SearchHeadCluster, _ splcommon.SplunkVersionPolicy, _ shcworkflow.NewSplunkClientFunc) (reconcile.Result, error) {
				return reconcile.Result{}, splcommon.NewTerminalError("ValidateSpecFailed", "test terminal failure", fmt.Errorf("test"))
			}

			request := reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "test", Namespace: namespace},
			}

			// First reconcile: Stalled=False → Stalled=True — Stalled event expected
			_, err := reconciler.Reconcile(ctx, request)
			Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
			Eventually(recorder.Events).Should(Receive(MatchRegexp(`^Warning ` + splcommon.EventReasonStalled + ` `)))

			// Second reconcile: Stalled=True → Stalled=True — Warning fires on every stalled reconcile
			_, err = reconciler.Reconcile(ctx, request)
			Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
			Eventually(recorder.Events).Should(Receive(MatchRegexp(`^Warning ` + splcommon.EventReasonStalled + ` `)))
		})

	})
})

func GetSearchHeadCluster(name string, namespace string) (*enterpriseApi.SearchHeadCluster, error) {
	key := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}
	By("Expecting SearchHeadCluster custom resource to be created successfully")
	ss := &enterpriseApi.SearchHeadCluster{}
	err := k8sClient.Get(context.Background(), key, ss)
	if err != nil {
		return nil, err
	}
	return ss, err
}

func CreateSearchHeadCluster(name string, namespace string, annotations map[string]string, status enterpriseApi.Phase) *enterpriseApi.SearchHeadCluster {
	key := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}
	ssSpec := testutils.NewSearchHeadCluster(name, namespace, "image")
	Expect(k8sClient.Create(context.Background(), ssSpec)).Should(Succeed())

	By("Expecting SearchHeadCluster custom resource to be created successfully")
	ss := &enterpriseApi.SearchHeadCluster{}
	Eventually(func() error {
		if err := k8sClient.Get(context.Background(), key, ss); err != nil {
			return err
		}
		if status != "" {
			ss.Status.Phase = status
			ss.Status.DeployerPhase = status
			return k8sClient.Status().Update(context.Background(), ss)
		}
		return nil
	}, timeout, interval).Should(Succeed())

	return ss
}

func UpdateSearchHeadCluster(instance *enterpriseApi.SearchHeadCluster, status enterpriseApi.Phase) *enterpriseApi.SearchHeadCluster {
	key := types.NamespacedName{
		Name:      instance.Name,
		Namespace: instance.Namespace,
	}

	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &enterpriseApi.SearchHeadCluster{}
		if err := k8sClient.Get(context.Background(), key, current); err != nil {
			return err
		}
		ssSpec := testutils.NewSearchHeadCluster(instance.Name, instance.Namespace, "image")
		ssSpec.ResourceVersion = current.ResourceVersion
		return k8sClient.Update(context.Background(), ssSpec)
	})).Should(Succeed())

	By("Expecting SearchHeadCluster custom resource to be updated successfully")
	ss := &enterpriseApi.SearchHeadCluster{}
	Eventually(func() error {
		if err := k8sClient.Get(context.Background(), key, ss); err != nil {
			return err
		}
		if status != "" {
			ss.Status.Phase = status
			ss.Status.DeployerPhase = status
			return k8sClient.Status().Update(context.Background(), ss)
		}
		return nil
	}, timeout, interval).Should(Succeed())

	return ss
}

func DeleteSearchHeadCluster(name string, namespace string) {
	key := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}

	By("Expecting SearchHeadCluster Deleted successfully")
	Eventually(func() error {
		ssys := &enterpriseApi.SearchHeadCluster{}
		_ = k8sClient.Get(context.Background(), key, ssys)
		err := k8sClient.Delete(context.Background(), ssys)
		return err
	}, timeout, interval).Should(Succeed())
}
