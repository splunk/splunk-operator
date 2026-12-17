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
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgtestfixture "github.com/splunk/splunk-operator/internal/testutil/postgres"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	clusterk8s "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/k8s"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type readinessInspectFunc func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus

func (f readinessInspectFunc) Inspect(ctx context.Context, parent *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
	return f(ctx, parent)
}

type readinessGetRaceReader struct {
	client.Reader
	get func(context.Context, client.Reader, client.ObjectKey, client.Object, ...client.GetOption) error
}

func (r readinessGetRaceReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return r.get(ctx, r.Reader, key, obj, opts...)
}

type readinessPatchRaceClient struct {
	client.Client
	beforePatch      func()
	beforePatchError error
	afterPatch       func(error) error
	conflicts        int
}

func (c *readinessPatchRaceClient) Status() client.SubResourceWriter {
	return &readinessPatchRaceWriter{SubResourceWriter: c.Client.Status(), owner: c}
}

type readinessPatchRaceWriter struct {
	client.SubResourceWriter
	owner *readinessPatchRaceClient
}

func (w *readinessPatchRaceWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if hook := w.owner.beforePatch; hook != nil {
		w.owner.beforePatch = nil
		hook()
	}
	if err := w.owner.beforePatchError; err != nil {
		w.owner.beforePatchError = nil
		return err
	}
	err := w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
	if apierrors.IsConflict(err) {
		w.owner.conflicts++
	}
	if w.owner.afterPatch != nil {
		return w.owner.afterPatch(err)
	}
	return err
}

var _ = Describe("Blue/green readiness concurrent status publication", Label("postgres"), func() {
	var (
		ctx    context.Context
		parent *platformv1alpha1.PostgresCluster
		r      *Observer
		now    time.Time
	)
	BeforeEach(func() {
		ctx = context.Background()
		now = time.Now().UTC().Truncate(time.Second)
		parent = &platformv1alpha1.PostgresCluster{GenerateName: "advisory-concurrent-", Namespace: "default",
			Spec: platformv1alpha1.PostgresClusterSpec{Class: "advisory-fixture", Images: pgtestfixture.Images()},
		}
		Expect(k8sClient.Create(ctx, parent)).To(Succeed())
		DeferCleanup(func() {
			current := &platformv1alpha1.PostgresCluster{}
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), current)
			if apierrors.IsNotFound(err) {
				return
			}
			Expect(err).NotTo(HaveOccurred())
			current.Finalizers = nil
			Expect(k8sClient.Update(ctx, current)).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, current))).To(Succeed())
		})
		parent.Status.Phase = new("Ready")
		parent.Status.ObservedGeneration = new(parent.Generation)
		parent.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "FixtureReady", LastTransitionTime: metav1.NewTime(now)}}
		Expect(k8sClient.Status().Update(ctx, parent)).To(Succeed())
		r = &Observer{Client: k8sClient, APIReader: k8sClient, Now: func() time.Time { return now },
			Inspector: readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
				return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", ObservedProvisionerUID: "fixture-provider", Reason: "PrerequisitesPassed", Message: "Fixture observation passed."}
			}),
		}
	})

	read := func() *platformv1alpha1.PostgresCluster {
		GinkgoHelper()
		current := &platformv1alpha1.PostgresCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), current)).To(Succeed())
		return current
	}
	reconcile := func() {
		GinkgoHelper()
		p := NewPoller(r, PollerOptions{})
		_, err := p.observe(ctx, client.ObjectKeyFromObject(parent))
		Expect(err).NotTo(HaveOccurred())
		result, err := r.Apply(ctx, client.ObjectKeyFromObject(parent))
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
	}

	It("conflicts with a stale whole-status write after advisory publication and preserves advisory on a fresh ordinary write", func() {
		staleOrdinary := read()
		reconcile()
		staleOrdinary.Status.Phase = new("Provisioning")
		Expect(apierrors.IsConflict(k8sClient.Status().Update(ctx, staleOrdinary))).To(BeTrue())
		store, err := clusterk8s.NewClusterStateStoreWithReader(k8sClient, k8sClient, client.ObjectKeyFromObject(parent))
		Expect(err).NotTo(HaveOccurred())
		Expect(store.UpdateMajorUpgradeStatus(ctx, func(entries []platformv1alpha1.PostgresMajorUpgradeStatus, _ map[string]string) ([]platformv1alpha1.PostgresMajorUpgradeStatus, error) {
			return append(entries, platformv1alpha1.PostgresMajorUpgradeStatus{Phase: new("Completed"), SourcePgVersion: new("17"), TargetPgVersion: new("18")}), nil
		})).To(Succeed())
		current := read()
		Expect(current.Status.BlueGreenReadiness.State).To(Equal("Ready"))
		Expect(current.Status.PostgresMajorUpgradeStatus).To(HaveLen(1))
		Expect(current.Status.Phase).To(Equal(new("Ready")))
		Expect(current.Status.Conditions).To(Equal(parent.Status.Conditions))
	})

	It("refetches after a whole-status write wins the optimistic patch race and withdraws the stale positive result", func() {
		race := &readinessPatchRaceClient{Client: k8sClient}
		race.beforePatch = func() {
			ordinary := read()
			ordinary.Status.Phase = new("Provisioning")
			ordinary.Status.Instances = new(int32(3))
			Expect(k8sClient.Status().Update(ctx, ordinary)).To(Succeed())
		}
		r.Client = race
		reconcile()
		current := read()
		Expect(race.conflicts).To(Equal(1), "real API server must reject the stale optimistic patch")
		Expect(current.Status.Phase).To(Equal(new("Provisioning")))
		Expect(current.Status.Instances).To(Equal(new(int32(3))))
		Expect(current.Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		Expect(current.Status.BlueGreenReadiness.Reason).To(Equal("InputsChanged"))
	})

	It("does not publish Ready if the parent specification changes during inspection", func() {
		r.Inspector = readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			changed := read()
			changed.Spec.Instances = new(int32(2))
			Expect(k8sClient.Update(ctx, changed)).To(Succeed())
			return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18"}
		})
		reconcile()
		current := read()
		Expect(current.Generation).To(BeNumerically(">", parent.Generation))
		Expect(current.Spec.Instances).To(Equal(new(int32(2))))
		Expect(current.Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		Expect(current.Status.BlueGreenReadiness.Reason).To(Equal("InputsChanged"))
	})

	It("withdraws a completed positive observation that expires during a real conflict retry", func() {
		p := NewPoller(r, PollerOptions{})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		completed := r.pendingObservation(key).result.DeepCopy()
		race := &readinessPatchRaceClient{Client: k8sClient}
		race.beforePatch = func() {
			// Only advisory status changes, so the retry must detect expiry
			// independently of the parent-input invalidation guard.
			now = completed.ValidUntil.Add(time.Second)
			ordinary := read()
			ordinary.Status.BlueGreenReadiness = &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Unknown", Reason: "ObservationUnavailable"}
			Expect(k8sClient.Status().Update(ctx, ordinary)).To(Succeed())
		}
		r.Client = race
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		current := read().Status.BlueGreenReadiness
		Expect(race.conflicts).To(Equal(1), "the API server must reject the first stale patch")
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.Reason).To(Equal("ObservationExpired"))
		Expect(current.LastCheckedAt.Equal(completed.LastCheckedAt)).To(BeTrue())
		Expect(current.ValidUntil.Equal(completed.ValidUntil)).To(BeTrue())
	})

	It("preserves API-persisted withdrawal after a committed patch loses its response and ownership ends", func() {
		now = now.Add(250 * time.Millisecond)
		p := NewPoller(r, PollerOptions{})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		pending := r.pendingObservation(key)
		owned := read()
		owned.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		Expect(k8sClient.Status().Update(ctx, owned)).To(Succeed())
		patches := 0
		writer := &readinessPatchRaceClient{Client: k8sClient, afterPatch: func(err error) error {
			if err != nil {
				return err
			}
			patches++
			if patches == 1 {
				return apierrors.NewServiceUnavailable("fixture lost response after committed API patch")
			}
			return nil
		}}
		r.Client = writer
		_, err = r.Apply(ctx, key)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		Expect(r.pendingObservation(key)).To(BeIdenticalTo(pending))
		withdrawn := read()
		Expect(withdrawn.Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		expiry := withdrawn.Status.BlueGreenReadiness.ValidUntil.DeepCopy()
		// No watch is delivered; persisted withdrawal alone must prevent revival.
		now = now.Add(time.Minute)
		withdrawn.Status.PostgresMajorUpgradeStatus = nil
		Expect(k8sClient.Status().Update(ctx, withdrawn)).To(Succeed())
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		current := read().Status.BlueGreenReadiness
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.ValidUntil.Equal(expiry)).To(BeTrue())
		Expect(current.Reason).To(Equal("InputsChanged"))
		Expect(patches).To(Equal(2), "ownership release updates only the explanation of the committed withdrawal")
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(patches).To(Equal(2), "identical release reconciliation must not patch again")
	})

	It("keeps ownership release current through a rejected first write without a completed scan", func() {
		calls := 0
		inspector := r.Inspector
		r.Inspector = readinessInspectFunc(func(ctx context.Context, parent *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			calls++
			return inspector.Inspect(ctx, parent)
		})
		owned := read()
		owned.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		Expect(k8sClient.Status().Update(ctx, owned)).To(Succeed())
		p := NewPoller(r, PollerOptions{})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		pending := r.pendingObservation(key)
		original := pending.result.DeepCopy()
		Expect(original.LastCheckedAt).To(BeNil())
		Expect(calls).To(BeZero())
		now = now.Add(time.Minute)
		released := read()
		released.Status.PostgresMajorUpgradeStatus[0].Phase = new("Completed")
		Expect(k8sClient.Status().Update(ctx, released)).To(Succeed())
		committed := 0
		r.Client = &readinessPatchRaceClient{Client: k8sClient, beforePatchError: apierrors.NewServiceUnavailable("fixture rejected first unclocked status"), afterPatch: func(err error) error {
			if err == nil {
				committed++
			}
			return err
		}}
		_, err = r.Apply(ctx, key)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		Expect(read().Status.BlueGreenReadiness).To(BeNil())
		now = now.Add(time.Minute)
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		current := read().Status.BlueGreenReadiness
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.Reason).To(Equal("InputsChanged"))
		Expect(current.Message).To(Equal("Relevant observation inputs changed; the next regular observation will recheck prerequisites."))
		Expect(current.LastCheckedAt).To(BeNil())
		Expect(current.ValidUntil.Equal(original.ValidUntil)).To(BeTrue())
		Expect(pending.result).To(Equal(original))
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(committed).To(Equal(1), "an unchanged unclocked status must not rewrite its explanation")
		Expect(calls).To(BeZero())
		_, err = p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal(1), "the first genuine scan remains immediately due after release")
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Ready"))
		Expect(read().Status.BlueGreenReadiness.LastCheckedAt).NotTo(BeNil())
	})

	It("remembers withdrawal when the API rejects the write and restored inputs win the conflict race", func() {
		p := NewPoller(r, PollerOptions{})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		pending := r.pendingObservation(key)
		changed := read()
		changed.Status.Phase = new("Provisioning")
		Expect(k8sClient.Status().Update(ctx, changed)).To(Succeed())
		race := &readinessPatchRaceClient{Client: k8sClient}
		race.beforePatch = func() {
			Expect(r.resultForPublication(pending).State).To(Equal("Unknown"), "remember before any API write succeeds")
			restored := read()
			restored.Status.Phase = new("Ready")
			Expect(k8sClient.Status().Update(ctx, restored)).To(Succeed())
		}
		r.Client = race
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(race.conflicts).To(Equal(1), "the real API rejects the first optimistic withdrawal before commit")
		current := read().Status.BlueGreenReadiness
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.Reason).To(Equal("InputsChanged"))
		Expect(current.LastCheckedAt.Equal(pending.result.LastCheckedAt)).To(BeTrue())
		Expect(current.ValidUntil.Time.After(now)).To(BeFalse())
		Expect(pending.result.State).To(Equal("Ready"), "the completed scan result remains immutable")
	})

	It("retries a synthetic withdrawal after a rejected write even when provider identity is restored without a watch", func() {
		parent.Status.ProvisionerRef = &corev1.ObjectReference{Name: parent.Name, UID: "fixture-provider"}
		Expect(k8sClient.Status().Update(ctx, parent)).To(Succeed())
		p := NewPoller(r, PollerOptions{})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.pendingObservation(key)).To(BeNil())
		changed := read()
		Expect(advisoryInputsInvalid(changed)).To(BeFalse())
		now = now.Add(time.Second)
		changed.Status.ProvisionerRef.UID = "provider-new"
		Expect(k8sClient.Status().Update(ctx, changed)).To(Succeed())
		r.Client = &readinessPatchRaceClient{Client: k8sClient, beforePatchError: apierrors.NewServiceUnavailable("fixture rejected withdrawal before write")}
		_, err = r.Apply(ctx, key)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Ready"), "the first withdrawal did not commit")
		pending := r.pendingObservation(key)
		Expect(pending).NotTo(BeNil())
		firstExpiry := pending.result.ValidUntil.DeepCopy()
		now = now.Add(time.Minute)
		restored := read()
		restored.Status.ProvisionerRef.UID = "fixture-provider"
		Expect(k8sClient.Status().Update(ctx, restored)).To(Succeed())
		Expect(advisoryInputsInvalid(read())).To(BeFalse())
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		current := read().Status.BlueGreenReadiness
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.ValidUntil.Equal(firstExpiry)).To(BeTrue())
	})

	It("withdraws committed Ready despite unavailable dependencies after a rejected withdrawal", func() {
		secret := &corev1.Secret{GenerateName: "advisory-input-", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("A")}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, secret))).To(Succeed()) })
		unavailable, reads, sqlCalls := false, 0, 0
		r.APIReader = readinessGetRaceReader{Reader: k8sClient, get: func(ctx context.Context, reader client.Reader, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && unavailable {
				reads++
				return apierrors.NewServiceUnavailable("fixture dependency unavailable")
			}
			return reader.Get(ctx, key, obj, opts...)
		}}
		p := NewPoller(r, PollerOptions{})
		inspectSnapshot(p, r, func(ctx context.Context, snapshot client.Client) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			sqlCalls++
			Expect(snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
			return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18"}
		})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		completed := r.pendingObservation(key).result.DeepCopy()
		committed := 0
		writer := &readinessPatchRaceClient{Client: k8sClient, afterPatch: func(err error) error {
			if err == nil {
				committed++
				if committed == 1 {
					return apierrors.NewServiceUnavailable("fixture lost committed Ready response")
				}
			}
			return err
		}}
		r.Client = writer
		_, err = r.Apply(ctx, key)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Ready"))
		now = now.Add(time.Second)
		firstExpiry := now
		secret.Data["password"] = []byte("B")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		writer.beforePatchError = apierrors.NewServiceUnavailable("fixture rejected Unknown before write")
		_, err = r.Apply(ctx, key)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Ready"))
		unavailable = true
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		current := read().Status.BlueGreenReadiness
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.LastCheckedAt.Equal(completed.LastCheckedAt)).To(BeTrue())
		Expect(current.ValidUntil.Time.Equal(firstExpiry)).To(BeTrue())
		Expect(reads).To(BeZero())
		Expect(sqlCalls).To(Equal(1))
		Expect(r.dependencies[key].inputs[readinessDependency(secret)]).To(BeTrue())
	})

	It("retains first-read withdrawal of newer API completion beyond an older pending scan deadline", func() {
		p := NewPoller(r, PollerOptions{})
		key := client.ObjectKeyFromObject(parent)
		_, err := p.observe(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		old := r.pendingObservation(key)
		newer := old.result.DeepCopy()
		newer.LastCheckedAt = new(metav1.NewTime(now.Add(time.Minute)))
		newer.ValidUntil = new(metav1.NewTime(newer.LastCheckedAt.Add(readinesscore.Interval)))
		changed := read()
		changed.Status.BlueGreenReadiness = newer.DeepCopy()
		changed.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		Expect(k8sClient.Status().Update(ctx, changed)).To(Succeed())
		now = old.result.LastCheckedAt.Add(readinesscore.Interval - time.Second)
		firstExpiry := now
		reads := 0
		r.APIReader = readinessGetRaceReader{Reader: k8sClient, get: func(ctx context.Context, reader client.Reader, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
				reads++
				if reads == 2 {
					released := read()
					released.Status.PostgresMajorUpgradeStatus = nil
					Expect(k8sClient.Status().Update(ctx, released)).To(Succeed())
				}
			}
			return reader.Get(ctx, key, obj, opts...)
		}}
		r.Client = &readinessPatchRaceClient{Client: k8sClient, beforePatchError: apierrors.NewServiceUnavailable("fixture rejected newer withdrawal")}
		_, err = r.Apply(ctx, key)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Ready"))
		now = now.Add(2 * time.Second)
		r.acknowledge(old)
		pending := r.pendingObservation(key)
		Expect(pending).NotTo(BeNil())
		Expect(pending.result.LastCheckedAt.Equal(newer.LastCheckedAt)).To(BeTrue())
		_, err = r.Apply(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		current := read().Status.BlueGreenReadiness
		Expect(current.State).To(Equal("Unknown"))
		Expect(current.Reason).To(Equal("InputsChanged"))
		Expect(current.LastCheckedAt.Equal(newer.LastCheckedAt)).To(BeTrue())
		Expect(current.ValidUntil.Time.Equal(firstExpiry)).To(BeTrue())
		Expect(old.result.State).To(Equal("Ready"))
	})

	It("suspends publication when an upgrade starts during inspection", func() {
		r.Inspector = readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			changed := read()
			changed.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Preflight"), Strategy: new("blueGreen")}}
			Expect(k8sClient.Status().Update(ctx, changed)).To(Succeed())
			return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
		})
		reconcile()
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		Expect(read().Status.BlueGreenReadiness.Reason).To(Equal("UpgradeInProgress"))
	})

	It("does no status work if deletion starts during inspection", func() {
		current := read()
		current.Finalizers = []string{"test.splunk.com/hold"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		r.Inspector = readinessInspectFunc(func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			Expect(k8sClient.Delete(ctx, read())).To(Succeed())
			return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready"}
		})
		reconcile()
		Expect(read().Status.BlueGreenReadiness).To(BeNil())
	})

	DescribeTable("revalidates Secret reload-label changes without an event before publishing", func(labels map[string]string, expected string) {
		secret := &corev1.Secret{GenerateName: "advisory-reload-", Namespace: parent.Namespace, Labels: map[string]string{"cnpg.io/reload": "true"}, Data: map[string][]byte{"password": []byte("fixture")}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })
		snapshot := newReadinessSnapshotClient(k8sClient, k8sClient)
		Expect(snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
		secret.Labels = labels
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		result := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: new(metav1.NewTime(now)), ValidUntil: new(metav1.NewTime(now.Add(15 * time.Minute))), ObservedGeneration: new(parent.Generation)}
		Expect(publishFixture(ctx, r, k8sClient, parent, result, snapshot)).To(Succeed())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal(expected))
	}, Entry("unrelated label", map[string]string{"cnpg.io/reload": "true", "bookkeeping": "updated"}, "Ready"), Entry("removed", map[string]string(nil), "Unknown"), Entry("false", map[string]string{"cnpg.io/reload": "false"}, "Unknown"))

	It("revalidates a required Secret replacement against the real API before publishing", func() {
		secret := &corev1.Secret{GenerateName: "advisory-secret-", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("fixture")}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })
		snapshot := newReadinessSnapshotClient(k8sClient, k8sClient)
		Expect(snapshot.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
		originalUID := secret.UID
		Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		secret = &corev1.Secret{Name: secret.Name, Namespace: secret.Namespace, Data: map[string][]byte{"password": []byte("fixture")}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		Expect(secret.UID).NotTo(Equal(originalUID))
		checked := metav1.NewTime(now)
		expires := metav1.NewTime(now.Add(15 * time.Minute))
		result := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: &checked, ValidUntil: &expires, ObservedGeneration: new(parent.Generation)}
		Expect(publishFixture(ctx, r, k8sClient, parent, result, snapshot)).To(Succeed())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		Expect(read().Status.BlueGreenReadiness.Reason).To(Equal("InputsChanged"))
	})

	It("rejects evidence from a replaced authoritative provider even without a parent generation change", func() {
		source := &cnpgv1.Cluster{GenerateName: "advisory-provider-", Namespace: parent.Namespace,
			Spec: cnpgv1.ClusterSpec{Instances: 1, StorageConfiguration: cnpgv1.StorageConfiguration{Size: "10Gi"}},
		}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, source)).To(Succeed()) })
		snapshot := newReadinessSnapshotClient(k8sClient, k8sClient)
		Expect(snapshot.Get(ctx, client.ObjectKeyFromObject(source), &cnpgv1.Cluster{})).To(Succeed())
		uid := source.UID
		Expect(k8sClient.Delete(ctx, source)).To(Succeed())
		source = &cnpgv1.Cluster{Name: source.Name, Namespace: source.Namespace, Spec: source.Spec}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		Expect(source.UID).NotTo(Equal(uid))
		checked := metav1.NewTime(now)
		expires := metav1.NewTime(now.Add(15 * time.Minute))
		result := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: &checked, ValidUntil: &expires, ObservedGeneration: new(parent.Generation), ObservedProvisionerUID: string(uid)}
		Expect(publishFixture(ctx, r, k8sClient, parent, result, snapshot)).To(Succeed())
		current := read()
		Expect(current.Generation).To(Equal(parent.Generation))
		Expect(current.Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		Expect(current.Status.BlueGreenReadiness.Reason).To(Equal("InputsChanged"))
	})

	It("revalidates a replaced class and a changed database inventory before publishing", func() {
		class := &platformv1alpha1.PostgresClusterClass{GenerateName: "advisory-class-",
			Spec: platformv1alpha1.PostgresClusterClassSpec{Provisioner: "postgresql.cnpg.io", CNPG: &platformv1alpha1.CNPGConfig{}},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, class)).To(Succeed()) })
		snapshot := newReadinessSnapshotClient(k8sClient, k8sClient)
		Expect(snapshot.Get(ctx, client.ObjectKeyFromObject(class), &platformv1alpha1.PostgresClusterClass{})).To(Succeed())
		Expect(k8sClient.Delete(ctx, class)).To(Succeed())
		class = &platformv1alpha1.PostgresClusterClass{Name: class.Name, Spec: class.Spec}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		checked := metav1.NewTime(now)
		expires := metav1.NewTime(now.Add(15 * time.Minute))
		result := &platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", LastCheckedAt: &checked, ValidUntil: &expires, ObservedGeneration: new(parent.Generation)}
		Expect(publishFixture(ctx, r, k8sClient, parent, result, snapshot)).To(Succeed())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Unknown"))

		parent = read()
		parent.Status.BlueGreenReadiness = nil
		Expect(k8sClient.Status().Update(ctx, parent)).To(Succeed())
		snapshot = newReadinessSnapshotClient(k8sClient, k8sClient)
		Expect(snapshot.List(ctx, &platformv1alpha1.PostgresDatabaseList{}, client.InNamespace(parent.Namespace))).To(Succeed())
		database := &platformv1alpha1.PostgresDatabase{GenerateName: "advisory-db-", Namespace: parent.Namespace,
			Spec: platformv1alpha1.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: parent.Name}, Databases: []platformv1alpha1.DatabaseDefinition{{Name: "orders"}}},
		}
		Expect(k8sClient.Create(ctx, database)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, database)).To(Succeed()) })
		Expect(publishFixture(ctx, r, k8sClient, parent, result, snapshot)).To(Succeed())
		Expect(read().Status.BlueGreenReadiness.State).To(Equal("Unknown"))
		Expect(read().Status.BlueGreenReadiness.Reason).To(Equal("InputsChanged"))
	})
})
