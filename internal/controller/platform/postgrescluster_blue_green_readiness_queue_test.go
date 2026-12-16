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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgtestfixture "github.com/splunk/splunk-operator/internal/testutil/postgres"
	readinessadapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/readiness"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/workqueue"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type readinessInspectFunc func(context.Context, *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus

func (f readinessInspectFunc) Inspect(ctx context.Context, parent *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
	return f(ctx, parent)
}

type readinessQueuePublicationClient struct {
	client.Client
	fail      atomic.Bool
	failures  atomic.Int32
	block     atomic.Bool
	blockOnce sync.Once
	started   chan struct{}
	release   chan struct{}
}

func (c *readinessQueuePublicationClient) Status() client.SubResourceWriter {
	return &readinessQueuePublicationWriter{SubResourceWriter: c.Client.Status(), owner: c}
}

type readinessQueuePublicationWriter struct {
	client.SubResourceWriter
	owner *readinessQueuePublicationClient
}

func (w *readinessQueuePublicationWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if obj.GetName() == "blocked-publication" && w.owner.block.Load() {
		w.owner.blockOnce.Do(func() { close(w.owner.started) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.owner.release:
		}
	}
	if obj.GetName() == "publication" && w.owner.fail.Load() {
		w.owner.failures.Add(1)
		return apierrors.NewServiceUnavailable("fixture publication unavailable")
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

var _ = Describe("Blue/green readiness independent queue", Label("postgres"), func() {
	It("polls through a channel across startup, periodic scans, publication failure and restart while leaving reconciliation available", func() {
		ctx := context.Background()
		ns := &corev1.Namespace{GenerateName: "advisory-queue-"}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ns)).To(Succeed()) })
		existing := &platformv1alpha1.PostgresCluster{Name: "existing", Namespace: ns.Name, Spec: platformv1alpha1.PostgresClusterSpec{Class: "queue-fixture", Images: pgtestfixture.Images()}}
		Expect(k8sClient.Create(ctx, existing)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, existing)).To(Succeed()) })
		outside := &platformv1alpha1.PostgresCluster{GenerateName: "outside-poller-", Namespace: "default", Spec: platformv1alpha1.PostgresClusterSpec{Class: "queue-fixture", Images: pgtestfixture.Images()}}
		Expect(k8sClient.Create(ctx, outside)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, outside)).To(Succeed()) })
		clock := clocktesting.NewFakeClock(time.Now().UTC().Truncate(time.Second))
		var mu sync.Mutex
		observations := map[string]int{}
		count := func(name string) int { mu.Lock(); defer mu.Unlock(); return observations[name] }
		stalled := make(chan struct{})
		release := make(chan struct{})
		var stallOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		DeferCleanup(unblock)
		recovered := make(chan struct{}, 1)
		observer := readinessInspectFunc(func(ctx context.Context, parent *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
			mu.Lock()
			observations[parent.Name]++
			mu.Unlock()
			if parent.Name == "slow" {
				stallOnce.Do(func() { close(stalled) })
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return platformv1alpha1.PostgresBlueGreenReadinessStatus{State: "Ready", SourceVersion: "17", TargetVersion: "18", Reason: "PrerequisitesPassed", Message: "Fixture observer passed."}
		})
		var stop context.CancelFunc
		var done chan error
		var writer *readinessQueuePublicationClient
		var delays chan readinessQueueSchedule
		start := func() {
			GinkgoHelper()
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"},
				Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{ns.Name: {}}},
				Controller: controllerconfig.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			writer = &readinessQueuePublicationClient{Client: mgr.GetClient(), started: make(chan struct{}), release: make(chan struct{})}
			delays = make(chan readinessQueueSchedule, 128)
			monitor := &PostgresBlueGreenReadinessReconciler{pollerClock: clock, Observer: &readinessadapter.Observer{Client: writer, Inspector: observer, Now: clock.Now},
				newQueue: func(name string, limiter workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
					queue := workqueue.NewTypedRateLimitingQueueWithConfig(limiter, workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{Clock: clock})
					return &readinessDelayQueue{TypedRateLimitingInterface: queue, delays: delays, now: clock.Now}
				},
			}
			Expect(monitor.SetupWithManager(mgr)).To(Succeed())
			// A distinct running controller models ordinary errors and recovery
			// progress while using the same API/cache and manager process.
			Expect(ctrl.NewControllerManagedBy(mgr).Named("advisory-test-ordinary").For(&platformv1alpha1.PostgresCluster{}).
				WithOptions(controller.Options{MaxConcurrentReconciles: 2}).Complete(reconcile.Func(func(_ context.Context, req reconcile.Request) (reconcile.Result, error) {
				switch req.Name {
				case "matrix-0":
					return reconcile.Result{}, fmt.Errorf("fixture ordinary persistent error")
				case "matrix-1":
					return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("fixture ordinary terminal error"))
				case "recovery":
					select {
					case recovered <- struct{}{}:
					default:
					}
				}
				return reconcile.Result{}, nil
			}))).To(Succeed())
			var mgrCtx context.Context
			mgrCtx, stop = context.WithCancel(ctx)
			done = make(chan error, 1)
			go func() { done <- mgr.Start(mgrCtx) }()
			syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			Expect(mgr.GetCache().WaitForCacheSync(syncCtx)).To(BeTrue())
		}
		shutdown := func() {
			GinkgoHelper()
			if stop != nil {
				stop()
				Eventually(done, 15*time.Second).Should(Receive(BeNil()))
				stop = nil
			}
		}
		DeferCleanup(func() { unblock(); shutdown() })
		start()
		create := func(name string, config *platformv1alpha1.PostgresMajorUpgradeConfig) *platformv1alpha1.PostgresCluster {
			GinkgoHelper()
			parent := &platformv1alpha1.PostgresCluster{Name: name, Namespace: ns.Name,
				Spec: platformv1alpha1.PostgresClusterSpec{Class: "queue-fixture", Images: pgtestfixture.Images(), PostgresMajorUpgradeConfig: config},
			}
			Expect(k8sClient.Create(ctx, parent)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, parent)).To(Succeed()) })
			return parent
		}
		parents := []*platformv1alpha1.PostgresCluster{existing, create("unconfigured", nil)}
		for si, strategy := range []*string{nil, new("pgUpgrade"), new("blueGreen")} {
			for ai, allow := range []*bool{nil, new(false), new(true)} {
				parents = append(parents, create(fmt.Sprintf("matrix-%d", si*3+ai), &platformv1alpha1.PostgresMajorUpgradeConfig{Strategy: strategy, Allow: allow}))
			}
		}
		for _, parent := range parents {
			Eventually(func() int { return count(parent.Name) }, 10*time.Second).Should(Equal(1))
		}
		awaitSchedules := func() {
			GinkgoHelper()
			seen := map[string]bool{}
			expected := clock.Now()
			Eventually(func() int {
				for {
					select {
					case event := <-delays:
						if event.when.Equal(expected) && event.delay == 15*time.Minute {
							seen[event.name] = true
						}
					default:
						total := 0
						for _, p := range parents {
							if seen[p.Name] {
								total++
							}
						}
						return total
					}
				}
			}, 5*time.Second).Should(Equal(len(parents)), "wait for actual delayed-queue insertion before advancing its clock")
		}
		awaitSchedules()
		for _, p := range parents {
			Eventually(func() bool {
				current := &platformv1alpha1.PostgresCluster{}
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(p), current) == nil && current.Status.BlueGreenReadiness != nil && current.Status.BlueGreenReadiness.LastCheckedAt != nil && current.Status.BlueGreenReadiness.State == "Ready"
			}, 10*time.Second).Should(BeTrue(), "wait for asynchronous initial publication before using its timestamps")
		}
		Consistently(func() int { return count(outside.Name) }, 200*time.Millisecond).Should(BeZero(), "startup discovery respects manager cache namespace scope")
		Consistently(func() int { return count("unconfigured") }, 200*time.Millisecond).Should(Equal(1), "monitor-only status events must not execute SQL again")

		// An early dependency/spec event must invalidate freshness without moving
		// the regular deadline or executing the expensive observer again.
		clock.Step(time.Minute)
		parent := &platformv1alpha1.PostgresCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parents[0]), parent)).To(Succeed())
		checked := parent.Status.BlueGreenReadiness.LastCheckedAt.DeepCopy()
		parent.Spec.Instances = new(int32(2))
		Expect(k8sClient.Update(ctx, parent)).To(Succeed())
		Eventually(func() string {
			current := &platformv1alpha1.PostgresCluster{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), current); err != nil || current.Status.BlueGreenReadiness == nil {
				return ""
			}
			return current.Status.BlueGreenReadiness.State
		}, 5*time.Second).Should(Equal("Unknown"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
		Expect(parent.Status.BlueGreenReadiness.LastCheckedAt).To(Equal(checked))
		Expect(count(parent.Name)).To(Equal(1))
		clock.Step(14 * time.Minute)
		for _, p := range parents {
			Eventually(func() int { return count(p.Name) }, 10*time.Second).Should(Equal(2))
		}
		awaitSchedules()
		Eventually(func() bool {
			current := &platformv1alpha1.PostgresCluster{}
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(parents[0]), current) == nil && current.Status.BlueGreenReadiness != nil && current.Status.BlueGreenReadiness.LastCheckedAt != nil && current.Status.BlueGreenReadiness.LastCheckedAt.Time.Equal(clock.Now())
		}, 5*time.Second).Should(BeTrue(), "periodic channel notifications reach the status reconciler without parent events")
		clock.Step(45 * time.Minute)
		for _, p := range parents {
			Eventually(func() int { return count(p.Name) }, 10*time.Second).Should(Equal(3))
		}
		awaitSchedules()
		Consistently(func() int { return count(parent.Name) }, 200*time.Millisecond).Should(Equal(3), "missed ticks are not replayed")

		create("slow", nil)
		Eventually(stalled, 5*time.Second).Should(BeClosed())
		invalidated := &platformv1alpha1.PostgresCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parents[0]), invalidated)).To(Succeed())
		invalidated.Spec.Instances = new(int32(3))
		Expect(k8sClient.Update(ctx, invalidated)).To(Succeed())
		Eventually(func() string {
			current := &platformv1alpha1.PostgresCluster{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(invalidated), current); err != nil || current.Status.BlueGreenReadiness == nil {
				return ""
			}
			return current.Status.BlueGreenReadiness.State
		}, 5*time.Second).Should(Equal("Unknown"), "status invalidation stays available while the SQL worker is blocked")
		Expect(count(parents[0].Name)).To(Equal(3))
		create("recovery", nil)
		Eventually(recovered, 5*time.Second).Should(Receive(), "ordinary recovery worker must progress while monitor worker is stalled")
		Expect(count("recovery")).To(BeZero(), "single advisory worker remains occupied until the scan ends")
		slow := &platformv1alpha1.PostgresCluster{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "slow"}, slow)).To(Succeed())
		slow.Status.PostgresMajorUpgradeStatus = []platformv1alpha1.PostgresMajorUpgradeStatus{{Phase: new("Upgrading")}}
		Expect(k8sClient.Status().Update(ctx, slow)).To(Succeed())
		Eventually(func() int { return count("recovery") }, 5*time.Second).Should(Equal(1), "the actual parent watch cancels owned SQL and frees its worker")
		Eventually(func() string {
			current := &platformv1alpha1.PostgresCluster{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(slow), current); err != nil || current.Status.BlueGreenReadiness == nil {
				return ""
			}
			return current.Status.BlueGreenReadiness.Reason
		}, 5*time.Second).Should(Equal("UpgradeInProgress"))

		writer.fail.Store(true)
		publication := create("publication", nil)
		Eventually(writer.failures.Load, 5*time.Second).Should(BeNumerically(">", 0))
		clock.Step(2 * time.Second)
		Eventually(writer.failures.Load, 5*time.Second).Should(BeNumerically(">", 1))
		Expect(count("publication")).To(Equal(1), "publication retries must reuse the completed scan")
		create("publication-peer", nil)
		Eventually(func() int { return count("publication-peer") }, 5*time.Second).Should(Equal(1), "API publication failure cannot occupy the SQL worker")
		writer.fail.Store(false)
		clock.Step(10 * time.Second)
		Eventually(func() string {
			current := &platformv1alpha1.PostgresCluster{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(publication), current); err != nil || current.Status.BlueGreenReadiness == nil {
				return ""
			}
			return current.Status.BlueGreenReadiness.State
		}, 5*time.Second).Should(Equal("Ready"))
		Expect(count("publication")).To(Equal(1))
		blockedWriter := writer
		blockedWriter.block.Store(true)
		DeferCleanup(func() {
			select {
			case <-blockedWriter.release:
			default:
				close(blockedWriter.release)
			}
		})
		create("blocked-publication", nil)
		Eventually(blockedWriter.started, 5*time.Second).Should(BeClosed())
		create("sql-while-publication-blocked", nil)
		Eventually(func() int { return count("sql-while-publication-blocked") }, 5*time.Second).Should(Equal(1), "a genuinely blocked publication cannot occupy the SQL worker")
		close(blockedWriter.release)

		shutdown()
		clock.Step(30 * time.Minute)
		start()
		for _, p := range parents {
			Eventually(func() int { return count(p.Name) }, 10*time.Second).Should(Equal(4))
		}
		Consistently(func() int { return count(parent.Name) }, 200*time.Millisecond).Should(Equal(4), "overdue restart executes once and schedules from its latest observation")
	})
})

type readinessDelayQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	delays chan<- readinessQueueSchedule
	now    func() time.Time
}

func (q *readinessDelayQueue) AddAfter(req reconcile.Request, delay time.Duration) {
	q.TypedRateLimitingInterface.AddAfter(req, delay)
	select {
	case q.delays <- readinessQueueSchedule{name: req.Name, delay: delay, when: q.now()}:
	default:
	}
}

type readinessQueueSchedule struct {
	name  string
	delay time.Duration
	when  time.Time
}
