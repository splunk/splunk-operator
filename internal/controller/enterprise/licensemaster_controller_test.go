// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"

	"github.com/splunk/splunk-operator/internal/controller/testutils"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/reconcile/licensemaster"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	enterpriseApiV3 "github.com/splunk/splunk-operator/api/enterprise/v3"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
)

var defaultLicenseMasterApply = licensemaster.Apply
var defaultLicenseMasterApplyLicenseMaster = licensemaster.ApplyLicenseMaster

var _ = Describe("LicenseMaster Controller", Label("integration"), func() {

	AfterEach(func() {
		licensemaster.Apply = defaultLicenseMasterApply
		licensemaster.ApplyLicenseMaster = defaultLicenseMasterApplyLicenseMaster
	})

	Context("LicenseMaster Management", func() {

		It("Get LicenseMaster custom resource should failed", func() {
			namespace := "ns-splunk-lmaster-1"
			licensemaster.ApplyLicenseMaster = func(ctx context.Context, client splcommon.ControllerClient, instance *enterpriseApiV3.LicenseMaster, _ splcommon.SplunkVersionPolicy) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}
			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			// check when resource not found
			_, err := GetLicenseMaster("test", nsSpecs.Name)
			Expect(err.Error()).Should(Equal("licensemasters.enterprise.splunk.com \"test\" not found"))
			Expect(k8sClient.Delete(context.Background(), nsSpecs)).Should(Succeed())
		})

		It("Create LicenseMaster custom resource with annotations should pause", func() {
			namespace := "ns-splunk-lmaster-2"
			licensemaster.ApplyLicenseMaster = func(ctx context.Context, client splcommon.ControllerClient, instance *enterpriseApiV3.LicenseMaster, _ splcommon.SplunkVersionPolicy) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}
			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			annotations := make(map[string]string)
			annotations[enterpriseApiV3.LicenseMasterPausedAnnotation] = "true"
			CreateLicenseMaster("test", nsSpecs.Name, annotations, enterpriseApi.PhaseReady)
			ssSpec, _ := GetLicenseMaster("test", nsSpecs.Name)
			annotations = map[string]string{}
			ssSpec.Annotations = annotations
			ssSpec.Status.Phase = "Ready"
			UpdateLicenseMaster(ssSpec, enterpriseApi.PhaseReady)
			DeleteLicenseMaster("test", nsSpecs.Name)
			Expect(k8sClient.Delete(context.Background(), nsSpecs)).Should(Succeed())
		})

		It("Create LicenseMaster custom resource should succeeded", func() {
			namespace := "ns-splunk-lmaster-3"
			licensemaster.ApplyLicenseMaster = func(ctx context.Context, client splcommon.ControllerClient, instance *enterpriseApiV3.LicenseMaster, _ splcommon.SplunkVersionPolicy) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}

			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			annotations := make(map[string]string)
			CreateLicenseMaster("test", nsSpecs.Name, annotations, enterpriseApi.PhaseReady)
			DeleteLicenseMaster("test", nsSpecs.Name)
			Expect(k8sClient.Delete(context.Background(), nsSpecs)).Should(Succeed())
		})
		It("Cover Unused methods", func() {
			namespace := "ns-splunk-lmaster-4"
			licensemaster.ApplyLicenseMaster = func(ctx context.Context, client splcommon.ControllerClient, instance *enterpriseApiV3.LicenseMaster, _ splcommon.SplunkVersionPolicy) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}
			nsSpecs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(context.Background(), nsSpecs)).Should(Succeed())
			ctx := context.TODO()
			builder := fake.NewClientBuilder()
			c := builder.Build()
			instance := LicenseMasterReconciler{
				Client: c,
				Scheme: scheme.Scheme,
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
			ssSpec := testutils.NewLicenseMaster("test", namespace, "image")
			Expect(c.Create(ctx, ssSpec)).Should(Succeed())
			// reconcile with updated annotations for pause
			annotations := make(map[string]string)
			annotations[enterpriseApiV3.LicenseMasterPausedAnnotation] = "true"
			ssSpec.Annotations = annotations
			Expect(c.Update(ctx, ssSpec)).Should(Succeed())
			_, err = instance.Reconcile(ctx, request)
			Expect(err).ToNot(HaveOccurred())
			// reconcile after removing annotations for pause
			annotations = map[string]string{}
			ssSpec.Annotations = annotations
			Expect(c.Update(ctx, ssSpec)).Should(Succeed())
			_, err = instance.Reconcile(ctx, request)
			// reconcile after adding delete timestamp
			Expect(err).ToNot(HaveOccurred())
			ssSpec.DeletionTimestamp = &metav1.Time{}
			_, err = instance.Reconcile(ctx, request)
			Expect(err).ToNot(HaveOccurred())
		})

	})
})

func GetLicenseMaster(name string, namespace string) (*enterpriseApiV3.LicenseMaster, error) {
	key := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}
	By("Expecting LicenseMaster custom resource to be created successfully")
	ss := &enterpriseApiV3.LicenseMaster{}
	err := k8sClient.Get(context.Background(), key, ss)
	if err != nil {
		return nil, err
	}
	return ss, err
}

func CreateLicenseMaster(name string, namespace string, annotations map[string]string, status enterpriseApi.Phase) *enterpriseApiV3.LicenseMaster {
	key := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}
	ssSpec := testutils.NewLicenseMaster(name, namespace, "image")
	Expect(k8sClient.Create(context.Background(), ssSpec)).Should(Succeed())

	By("Expecting LicenseMaster custom resource to be created successfully")
	ss := &enterpriseApiV3.LicenseMaster{}
	Eventually(func() error {
		if err := k8sClient.Get(context.Background(), key, ss); err != nil {
			return err
		}
		if status != "" {
			ss.Status.Phase = status
			return k8sClient.Status().Update(context.Background(), ss)
		}
		return nil
	}, timeout, interval).Should(Succeed())

	return ss
}

func UpdateLicenseMaster(instance *enterpriseApiV3.LicenseMaster, status enterpriseApi.Phase) *enterpriseApiV3.LicenseMaster {
	key := types.NamespacedName{
		Name:      instance.Name,
		Namespace: instance.Namespace,
	}

	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &enterpriseApiV3.LicenseMaster{}
		if err := k8sClient.Get(context.Background(), key, current); err != nil {
			return err
		}
		ssSpec := testutils.NewLicenseMaster(instance.Name, instance.Namespace, "image")
		ssSpec.ResourceVersion = current.ResourceVersion
		return k8sClient.Update(context.Background(), ssSpec)
	})).Should(Succeed())

	By("Expecting LicenseMaster custom resource to be updated successfully")
	ss := &enterpriseApiV3.LicenseMaster{}
	Eventually(func() error {
		if err := k8sClient.Get(context.Background(), key, ss); err != nil {
			return err
		}
		if status != "" {
			ss.Status.Phase = status
			return k8sClient.Status().Update(context.Background(), ss)
		}
		return nil
	}, timeout, interval).Should(Succeed())

	return ss
}

func DeleteLicenseMaster(name string, namespace string) {
	key := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}

	By("Expecting LicenseMaster Deleted successfully")
	Eventually(func() error {
		ssys := &enterpriseApiV3.LicenseMaster{}
		_ = k8sClient.Get(context.Background(), key, ssys)
		err := k8sClient.Delete(context.Background(), ssys)
		return err
	}, timeout, interval).Should(Succeed())
}
