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
	"errors"
	"sync"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	majorupgradeadapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/major_version_upgrade"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// PollerOptions supplies manager-scoped discovery and scheduling dependencies.
// Fresh named observations always use Observer.APIReader.
type PollerOptions struct {
	Reader           client.Reader
	WaitForCacheSync func(context.Context) bool
	Clock            clock.WithTicker
	NewQueue         func() workqueue.TypedRateLimitingInterface[reconcile.Request]
}

// Poller owns a single SQL worker and delivers metadata-only wakeups to the
// publication controller. All cadence state is private to its serial worker.
type Poller struct {
	observer     *Observer
	options      PollerOptions
	queue        workqueue.TypedRateLimitingInterface[reconcile.Request]
	queueMu      sync.Mutex
	beforeStart  map[types.NamespacedName]bool
	events       chan event.GenericEvent
	completed    map[types.NamespacedName]completedObservation
	notified     map[types.NamespacedName]uint64
	newInspector func(client.Client) readinesscore.Inspector
}

type completedObservation struct {
	uid    types.UID
	status *platformv1alpha1.PostgresBlueGreenReadinessStatus
}

func NewPoller(observer *Observer, options PollerOptions) *Poller {
	if options.Clock == nil {
		options.Clock = clock.RealClock{}
	}
	if options.Reader == nil {
		options.Reader = observer.Client
	}
	return &Poller{observer: observer, options: options, events: make(chan event.GenericEvent, 1), completed: make(map[types.NamespacedName]completedObservation), notified: make(map[types.NamespacedName]uint64), beforeStart: make(map[types.NamespacedName]bool), newInspector: func(c client.Client) readinesscore.Inspector {
		return majorupgradeadapter.NewBlueGreenReadinessInspector(c, observer.IdentityResolver)
	}}
}

func (*Poller) NeedLeaderElection() bool { return true }

func (p *Poller) Events() <-chan event.GenericEvent { return p.events }

func (p *Poller) Schedule(key types.NamespacedName) {
	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	if p.queue == nil {
		p.beforeStart[key] = true
		return
	}
	p.queue.Add(reconcile.Request{NamespacedName: key})
}

func (p *Poller) startQueue() {
	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	if p.options.NewQueue != nil {
		p.queue = p.options.NewQueue()
	} else {
		p.queue = workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](), workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{Clock: p.options.Clock})
	}
	for key := range p.beforeStart {
		p.queue.Add(reconcile.Request{NamespacedName: key})
	}
	p.beforeStart = nil
}

// Start waits for the scoped manager cache, discovers existing objects and owns
// one worker until manager shutdown. Transient discovery failures are retried.
func (p *Poller) Start(ctx context.Context) error {
	p.startQueue()
	stop := context.AfterFunc(ctx, p.queue.ShutDown)
	defer stop()
	defer p.queue.ShutDown()
	if p.options.WaitForCacheSync != nil && !p.options.WaitForCacheSync(ctx) {
		return nil
	}
	for {
		if err := p.discover(ctx); err == nil {
			break
		} else if ctx.Err() == nil {
			log.FromContext(ctx).Error(err, "Unable to discover PostgresClusters for readiness observation")
		}
		timer := p.options.Clock.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C():
		}
	}
	for p.process(ctx) {
	}
	return nil
}

func (p *Poller) discover(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, readinesscore.ObservationTimeout)
	defer cancel()
	parents := &platformv1alpha1.PostgresClusterList{}
	if err := p.options.Reader.List(ctx, parents); err != nil {
		return err
	}
	for i := range parents.Items {
		p.Schedule(client.ObjectKeyFromObject(&parents.Items[i]))
	}
	return nil
}

func (p *Poller) process(ctx context.Context) bool {
	request, shutdown := p.queue.Get()
	if shutdown {
		return false
	}
	defer p.queue.Done(request)
	delay, err := p.observe(ctx, request.NamespacedName)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "Unable to observe PostgresCluster readiness", "namespace", request.Namespace, "name", request.Name)
		p.queue.AddRateLimited(request)
		return true
	}
	p.queue.Forget(request)
	if !p.notify(request.NamespacedName) {
		if delay == 0 || delay > time.Second {
			delay = time.Second
		}
	}
	if delay > 0 {
		p.queue.AddAfter(request, delay)
	}
	return true
}

// notify never blocks the SQL worker. A full channel retains the mailbox and
// retries this coalesced key through the same scheduler without another scan.
func (p *Poller) notify(key types.NamespacedName) bool {
	pending := p.observer.pendingObservation(key)
	if pending == nil {
		delete(p.notified, key)
		return true
	}
	if p.notified[key] == pending.id {
		return true
	}
	select {
	case p.events <- event.GenericEvent{Object: &platformv1alpha1.PostgresCluster{Name: key.Name, Namespace: key.Namespace}}:
		p.notified[key] = pending.id
		return true
	default:
		return false
	}
}

func (p *Poller) observe(ctx context.Context, key types.NamespacedName) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, readinesscore.ObservationTimeout)
	defer cancel()
	reader := p.observer.APIReader
	if reader == nil {
		reader = p.observer.Client
	}
	parent := &platformv1alpha1.PostgresCluster{}
	err := reader.Get(ctx, key, parent)
	if err != nil || !parent.DeletionTimestamp.IsZero() {
		if apierrors.IsNotFound(err) || (err == nil && !parent.DeletionTimestamp.IsZero()) {
			if previous, ok := p.completed[key]; ok {
				p.observer.forget(key, previous.uid)
			}
			if parent.UID != "" {
				p.observer.forget(key, parent.UID)
			}
			delete(p.completed, key)
			delete(p.notified, key)
			return 0, nil
		}
		return 0, err
	}
	previous, known := p.completed[key]
	if known && previous.uid != parent.UID {
		p.observer.forget(key, previous.uid)
		delete(p.completed, key)
		delete(p.notified, key)
		known = false
	}
	expected := parent.DeepCopy()
	if known {
		parent.Status.BlueGreenReadiness = readinesscore.MostRecentStatus(parent.Status.BlueGreenReadiness, previous.status)
	}
	revision := p.observer.registerParent(expected)
	snapshot := newReadinessSnapshotClient(p.observer.Client, reader)
	snapshot.parentKey = key
	snapshot.onDependency = func(dependency string) { p.observer.registerDependency(expected, dependency) }
	inspector := p.observer.Inspector
	if inspector == nil {
		inspector = p.newInspector(snapshot)
	}
	inspector = receiptInspector{Inspector: inspector, snapshot: snapshot, observer: p.observer, onStart: func() { revision = p.observer.beginObservation(expected) }}
	result, delay := readinesscore.NewMonitor(inspector, p.observer.now).Observe(ctx, parent)
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return 0, ctx.Err()
	}
	// Retain identity even when no new SQL attempt is due or owned work has no
	// completion timestamp, so later deletion can clean up that UID's state.
	p.completed[key] = completedObservation{uid: parent.UID, status: parent.Status.BlueGreenReadiness.DeepCopy()}
	if result != nil {
		p.completed[key] = completedObservation{uid: parent.UID, status: result.DeepCopy()}
		p.observer.retainObservation(&pendingReadinessObservation{parent: expected, result: result, snapshot: snapshot, revision: revision})
	}
	return delay, nil
}

type receiptInspector struct {
	readinesscore.Inspector
	snapshot *readinessSnapshotClient
	observer *Observer
	onStart  func()
}

func (i receiptInspector) Inspect(ctx context.Context, parent *platformv1alpha1.PostgresCluster) platformv1alpha1.PostgresBlueGreenReadinessStatus {
	if i.observer != nil {
		var finish func()
		ctx, finish = i.observer.observationContext(ctx, parent)
		defer finish()
	}
	if i.onStart != nil {
		i.onStart()
	}
	result := i.Inspector.Inspect(ctx, parent)
	if ctx.Err() == nil && !(result.State == "Unknown" && result.Reason == "UpgradeInProgress") {
		current, err := i.snapshot.current(ctx)
		if err != nil {
			result.State, result.Reason, result.Message = "Unknown", "ObservationUnavailable", "Read-only prerequisite observation could not be completely validated."
		} else if !current {
			result.State, result.Reason, result.Message = "Unknown", "InputsChanged", "Observation inputs changed while checking prerequisites; readiness could not be established."
		}
	}
	if errors.Is(context.Cause(ctx), readinesscore.ErrObservationSuspended) {
		result.State, result.Reason, result.Message = "Unknown", "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment."
	}
	// Monitor retains its outer budget context, so a true deadline overrides
	// child-only ownership cancellation before completion is stamped.
	return result
}
