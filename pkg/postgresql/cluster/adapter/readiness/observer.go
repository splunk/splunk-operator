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
	"maps"
	"sync"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	readinesscore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/blue_green_readiness"
	clusteridentity "github.com/splunk/splunk-operator/pkg/postgresql/cluster/ports/identity"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Observer owns immutable observation receipts and advisory status publication.
// Poller performs SQL; the controller invokes Apply only to publish or invalidate.
type Observer struct {
	client.Client
	APIReader        client.Reader
	IdentityResolver clusteridentity.ClusterCardResolver
	Inspector        readinesscore.Inspector
	Now              func() time.Time
	// Schedule wakes background discovery after a relevant parent event.
	Schedule     func(types.NamespacedName)
	mu           sync.Mutex
	sequence     uint64
	revisions    map[observationIdentity]uint64
	handled      map[observationIdentity]uint64
	dependencies map[types.NamespacedName]dependencyReceipt
	pending      map[types.NamespacedName]*pendingReadinessObservation
	active       *activeObservation
}

type activeObservation struct {
	identity observationIdentity
	cancel   context.CancelCauseFunc
}

// observationContext belongs only to the serial advisory worker. Watch callbacks
// can cancel it without cancelling the poller's manager/deadline control context.
func (r *Observer) observationContext(ctx context.Context, parent *platformv1alpha1.PostgresCluster) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	active := &activeObservation{identity: identity(parent), cancel: cancel}
	r.mu.Lock()
	r.active = active
	r.mu.Unlock()
	return ctx, func() {
		r.mu.Lock()
		if r.active == active {
			r.active = nil
		}
		r.mu.Unlock()
		cancel(nil)
	}
}

func (r *Observer) cancelOwnedObservation(parent *platformv1alpha1.PostgresCluster) {
	r.mu.Lock()
	active := r.active
	r.mu.Unlock()
	if active != nil && active.identity == identity(parent) &&
		(!parent.DeletionTimestamp.IsZero() || mvutypes.ReadinessSuspended(parent)) {
		active.cancel(readinesscore.ErrObservationSuspended)
	}
}

type observationIdentity struct {
	key types.NamespacedName
	uid types.UID
}

type dependencyReceipt struct {
	uid    types.UID
	inputs map[string]bool
}

// Result and snapshot are immutable after registration. Revisions are separate
// from value comparison so an observed A-to-B-to-A change cannot revive evidence.
type pendingReadinessObservation struct {
	parent   *platformv1alpha1.PostgresCluster
	result   *platformv1alpha1.PostgresBlueGreenReadinessStatus
	snapshot *readinessSnapshotClient
	revision uint64
	id       uint64
	scan     *scanPublicationState
}

// scanPublicationState survives suspension-only mailbox replacements for the
// same completed scan. All access, including pointer binding, uses Observer.mu.
type scanPublicationState struct {
	withdrawn *platformv1alpha1.PostgresBlueGreenReadinessStatus
}

func sameCompletedScan(a, b *pendingReadinessObservation) bool {
	return identity(a.parent) == identity(b.parent) && !readinesscore.NewerCompletion(a.result, b.result) && !readinesscore.NewerCompletion(b.result, a.result)
}

func (r *Observer) resultForPublication(pending *pendingReadinessObservation) *platformv1alpha1.PostgresBlueGreenReadinessStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pending.scan == nil {
		return pending.result.DeepCopy()
	}
	return readinesscore.MostRecentStatus(pending.result, pending.scan.withdrawn)
}

func (r *Observer) rememberWithdrawal(pending *pendingReadinessObservation, status *platformv1alpha1.PostgresBlueGreenReadinessStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rememberWithdrawalLocked(pending, status)
}

func (r *Observer) rememberWithdrawalLocked(pending *pendingReadinessObservation, status *platformv1alpha1.PostgresBlueGreenReadinessStatus) {
	if pending.scan == nil {
		pending.scan = &scanPublicationState{}
	}
	pending.scan.withdrawn = readinesscore.MostRecentStatus(pending.scan.withdrawn, status)
}

func identity(parent *platformv1alpha1.PostgresCluster) observationIdentity {
	return observationIdentity{key: client.ObjectKeyFromObject(parent), uid: parent.UID}
}

func (r *Observer) pendingObservation(key types.NamespacedName) *pendingReadinessObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pending[key]
	if pending != nil && (pending.result.LastCheckedAt == nil || r.now().Before(pending.result.LastCheckedAt.Add(readinesscore.Interval))) {
		return pending
	}
	delete(r.pending, key)
	return nil
}

func (r *Observer) retainObservation(pending *pendingReadinessObservation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := client.ObjectKeyFromObject(pending.parent)
	if r.dependencies == nil {
		r.dependencies = make(map[types.NamespacedName]dependencyReceipt)
	}
	if previous := r.pending[key]; previous != nil && sameCompletedScan(previous, pending) {
		if previous.scan == nil {
			previous.scan = &scanPublicationState{}
		}
		pending.scan = previous.scan
	}
	if pending.scan == nil {
		pending.scan = &scanPublicationState{}
	}
	if pending.result.State == "Unknown" {
		r.rememberWithdrawalLocked(pending, pending.result)
	}
	r.storePendingLocked(pending)
	r.dependencies[key] = dependencyReceipt{uid: pending.parent.UID, inputs: maps.Clone(pending.snapshot.dependencies)}
}

func (r *Observer) storePendingLocked(pending *pendingReadinessObservation) {
	if r.pending == nil {
		r.pending = make(map[types.NamespacedName]*pendingReadinessObservation)
	}
	r.sequence++
	pending.id = r.sequence
	r.pending[client.ObjectKeyFromObject(pending.parent)] = pending
}

// retainInvalidation preserves a withdrawal reconstructed from API status before
// any publication read/write can fail. It never replaces a newer scan/UID or
// resets the dependency index with the synthetic receipt's empty snapshot.
func (r *Observer) retainInvalidation(pending *pendingReadinessObservation) *pendingReadinessObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.pending[client.ObjectKeyFromObject(pending.parent)]; current != nil {
		if identity(current.parent) != identity(pending.parent) || readinesscore.NewerCompletion(current.result, pending.result) {
			return nil
		}
		if sameCompletedScan(current, pending) {
			r.rememberWithdrawalLocked(current, pending.result)
			return current
		}
	}
	r.rememberWithdrawalLocked(pending, pending.result)
	r.storePendingLocked(pending)
	return pending
}

func (r *Observer) acknowledge(pending *pendingReadinessObservation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := client.ObjectKeyFromObject(pending.parent)
	if r.pending[key] == pending {
		delete(r.pending, key)
	}
	// The published receipt covers its own input revision, even if it arrived
	// after Apply read invalidation state. A later event remains unhandled.
	r.handledRevisionLocked(pending.parent, pending.revision)
}

// forget is identity-conditional: an old delete or publisher cannot erase a
// replacement parent's newer receipt, dependencies or invalidation revision.
func (r *Observer) forget(key types.NamespacedName, uid types.UID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pending := r.pending[key]; pending != nil && pending.parent.UID == uid {
		delete(r.pending, key)
	}
	if deps, ok := r.dependencies[key]; ok && deps.uid == uid {
		delete(r.dependencies, key)
	}
	id := observationIdentity{key: key, uid: uid}
	if r.active != nil && r.active.identity == id {
		r.active.cancel(readinesscore.ErrObservationSuspended)
	}
	delete(r.revisions, id)
	delete(r.handled, id)
}

func (r *Observer) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Observer) revision(parent *platformv1alpha1.PostgresCluster) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.revisions[identity(parent)]
}

// registerParent notices a UID once per process. A persisted advisory is
// invalidated on restart as before; a late initial cache Create cannot invalidate
// a new observation that this process already started for the same UID.
func (r *Observer) registerParent(parent *platformv1alpha1.PostgresCluster) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerParentLocked(parent)
}

func (r *Observer) registerParentLocked(parent *platformv1alpha1.PostgresCluster) uint64 {
	if r.revisions == nil {
		r.revisions = make(map[observationIdentity]uint64)
	}
	id := identity(parent)
	if revision, known := r.revisions[id]; known {
		return revision
	}
	revision := uint64(0)
	if parent.Status.BlueGreenReadiness != nil {
		revision = 1
	}
	r.revisions[id] = revision
	return revision
}

// beginObservation retains the preceding input set until this scan completes.
// It runs only when Monitor invokes the inspector, never for a skipped check.
func (r *Observer) beginObservation(parent *platformv1alpha1.PostgresCluster) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	revision := r.registerParentLocked(parent)
	if r.dependencies == nil {
		r.dependencies = make(map[types.NamespacedName]dependencyReceipt)
	}
	key := client.ObjectKeyFromObject(parent)
	inputs := make(map[string]bool)
	if previous, ok := r.dependencies[key]; ok && previous.uid == parent.UID {
		maps.Copy(inputs, previous.inputs)
	}
	r.dependencies[key] = dependencyReceipt{uid: parent.UID, inputs: inputs}
	return revision
}

func (r *Observer) registerDependency(parent *platformv1alpha1.PostgresCluster, dependency string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if observed, ok := r.dependencies[client.ObjectKeyFromObject(parent)]; ok && observed.uid == parent.UID {
		observed.inputs[dependency] = true
	}
}

func (r *Observer) markInvalid(parent *platformv1alpha1.PostgresCluster) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.revisions == nil {
		r.revisions = make(map[observationIdentity]uint64)
	}
	r.revisions[identity(parent)]++
}

func (r *Observer) invalid(parent *platformv1alpha1.PostgresCluster) (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := identity(parent)
	rev := r.revisions[id]
	return rev, rev > r.handled[id]
}

func (r *Observer) handledRevision(parent *platformv1alpha1.PostgresCluster, revision uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handledRevisionLocked(parent, revision)
}

func (r *Observer) handledRevisionLocked(parent *platformv1alpha1.PostgresCluster, revision uint64) {
	id := identity(parent)
	if _, known := r.revisions[id]; !known {
		return
	}
	if r.handled == nil {
		r.handled = make(map[observationIdentity]uint64)
	}
	r.handled[id] = max(r.handled[id], revision)
}

func (r *Observer) schedule(key types.NamespacedName) {
	if r.Schedule != nil {
		r.Schedule(key)
	}
}

// Apply performs bounded Kubernetes publication only. Periodic scheduling and
// SQL observation belong exclusively to Poller, including publication retries.
func (r *Observer) Apply(ctx context.Context, key types.NamespacedName) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, readinesscore.ObservationTimeout)
	defer cancel()
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	// An earlier read must not invalidate a receipt produced after that read.
	pending := r.pendingObservation(key)
	parent := &platformv1alpha1.PostgresCluster{}
	if err := reader.Get(ctx, key, parent); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !parent.DeletionTimestamp.IsZero() {
		r.forget(key, parent.UID)
		return ctrl.Result{}, nil
	}
	revision, invalid := r.invalid(parent)
	if pending != nil && pending.parent.UID != parent.UID {
		pending = nil
	}
	observed := parent.Status.BlueGreenReadiness
	if pending != nil && !equality.Semantic.DeepEqual(parentReadinessInputs(pending.parent), parentReadinessInputs(parent)) {
		r.rememberWithdrawal(pending, readinesscore.Invalidate(r.resultForPublication(pending), r.now(), "InputsChanged", "Relevant observation inputs changed; the next regular observation will recheck prerequisites."))
	}
	withdraw := pending == nil && invalid
	if advisoryInputsInvalid(parent) && (pending == nil || !readinesscore.NewerCompletion(r.resultForPublication(pending), observed)) {
		withdraw = true
	}
	reason, message := "InputsChanged", "Relevant observation inputs changed; the next regular observation will recheck prerequisites."
	if mvutypes.ReadinessSuspended(parent) {
		if pending != nil {
			observed = readinesscore.MostRecentStatus(observed, r.resultForPublication(pending))
		}
		withdraw = true
		reason, message = "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment."
	}
	if withdraw {
		pending = &pendingReadinessObservation{
			parent:   parent,
			result:   readinesscore.Invalidate(observed, r.now(), reason, message),
			snapshot: newReadinessSnapshotClient(r.Client, reader), revision: revision,
		}
		pending = r.retainInvalidation(pending)
		if pending == nil {
			return ctrl.Result{}, nil // A concurrent newer scan/UID owns the mailbox.
		}
	}
	if pending == nil {
		return ctrl.Result{}, nil
	}
	published, err := r.publish(ctx, reader, pending)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.acknowledge(published)
	// Only acknowledge the revision seen before publication. Any event racing
	// the API write remains pending for the controller's dirty-key follow-up.
	r.handledRevision(parent, revision)
	return ctrl.Result{}, nil
}

func advisoryInputsInvalid(parent *platformv1alpha1.PostgresCluster) bool {
	status := parent.Status.BlueGreenReadiness
	if status == nil {
		return false
	}
	if status.ObservedGeneration == nil || *status.ObservedGeneration != parent.Generation || status.LastCheckedAt == nil || status.ValidUntil == nil {
		return true
	}
	if ref := parent.Status.ProvisionerRef; ref != nil && ref.UID != "" && string(ref.UID) != status.ObservedProvisionerUID {
		return true
	}
	return status.TargetVersion != "" && mvutypes.NextSupportedMajor(status.SourceVersion) != status.TargetVersion
}

func (r *Observer) publish(ctx context.Context, reader client.Reader, pending *pendingReadinessObservation) (*pendingReadinessObservation, error) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		parent, snapshot := pending.parent, pending.snapshot
		result := r.resultForPublication(pending)
		fresh := &platformv1alpha1.PostgresCluster{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(parent), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !fresh.DeletionTimestamp.IsZero() || fresh.UID != parent.UID {
			return nil
		}
		latest := fresh.Status.BlueGreenReadiness
		newest := readinesscore.MostRecentStatus(result, latest)
		var next *platformv1alpha1.PostgresBlueGreenReadinessStatus
		newer := readinesscore.NewerCompletion(latest, result)
		owned := mvutypes.ReadinessSuspended(fresh)
		if owned || newest.State == "Unknown" && newest.Reason == "UpgradeInProgress" {
			// Lifecycle work already makes the scan inapplicable. Derive its
			// current explanation after merging concurrent withdrawal evidence.
			next = newest
		} else if newer {
			// An obsolete mailbox must neither replace newer status nor swallow
			// a pending invalidation of that newer status.
			_, invalid := r.invalid(fresh)
			if !invalid && !advisoryInputsInvalid(fresh) {
				return nil
			}
			next = readinesscore.Invalidate(newest, r.now(), "InputsChanged", "Relevant observation inputs changed; the next regular observation will recheck prerequisites.")
		} else {
			next = newest
			changed := r.revision(parent) != pending.revision || !equality.Semantic.DeepEqual(parentReadinessInputs(parent), parentReadinessInputs(fresh))
			if !changed && newest.State != "Unknown" {
				current, err := snapshot.current(ctx)
				if err != nil {
					return err
				}
				changed = !current
			}
			if changed {
				next = readinesscore.Invalidate(newest, r.now(), "InputsChanged", "Observation inputs changed while checking prerequisites; readiness could not be established.")
			}
		}
		if next.State == "Ready" && r.revision(parent) != pending.revision {
			next = readinesscore.Invalidate(newest, r.now(), "InputsChanged", "Observation inputs changed while checking prerequisites; readiness could not be established.")
		}
		// The producer can retain a suspension-only derivative while receipts
		// are being read. Preserve that same scan's newest withdrawal too.
		next = readinesscore.MostRecentStatus(r.resultForPublication(pending), next)
		if owned {
			next = readinesscore.Invalidate(next, r.now(), "UpgradeInProgress", "Upgrade, recovery or cleanup work owns this environment.")
		} else if next.State == "Unknown" && next.Reason == "UpgradeInProgress" {
			next = readinesscore.Invalidate(next, r.now(), "InputsChanged", "Lifecycle work has released ownership; the next regular observation will recheck prerequisites.")
		}
		if next.State == "Ready" && (next.ValidUntil == nil || !r.now().Before(next.ValidUntil.Truncate(time.Second))) {
			next = readinesscore.Invalidate(next, r.now(), "ObservationExpired", "Read-only prerequisite observation expired; the next regular observation will recheck prerequisites.")
		}
		next = publicationStatus(next)
		if next.State == "Unknown" {
			// Remember before the API call: rejected writes and lost responses
			// cannot make a scan we already know is stale eligible again.
			if readinesscore.NewerCompletion(next, pending.result) {
				promoted := r.retainInvalidation(&pendingReadinessObservation{
					parent: fresh.DeepCopy(), result: next,
					snapshot: newReadinessSnapshotClient(r.Client, reader), revision: pending.revision,
				})
				if promoted == nil {
					return nil // A concurrent newer scan/UID owns the mailbox.
				}
				pending = promoted
			} else {
				r.rememberWithdrawal(pending, next)
			}
			next = publicationStatus(readinesscore.MostRecentStatus(r.resultForPublication(pending), next))
		}
		if equality.Semantic.DeepEqual(fresh.Status.BlueGreenReadiness, next) {
			return nil
		}
		original := fresh.DeepCopy()
		// Client response decoding may mutate its object; never expose the
		// immutable mailbox's result through that writable publication target.
		fresh.Status.BlueGreenReadiness = next.DeepCopy()
		return r.Status().Patch(ctx, fresh, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
	return pending, err
}

// publicationStatus compares and sends timestamps at metav1.Time's wire
// precision. Keep the immutable mailbox's finer completion clock unchanged.
func publicationStatus(status *platformv1alpha1.PostgresBlueGreenReadinessStatus) *platformv1alpha1.PostgresBlueGreenReadinessStatus {
	result := status.DeepCopy()
	if result.LastCheckedAt != nil {
		result.LastCheckedAt.Time = result.LastCheckedAt.UTC().Truncate(time.Second)
	}
	if result.ValidUntil != nil {
		result.ValidUntil.Time = result.ValidUntil.UTC().Truncate(time.Second)
	}
	return result
}

// ParentPredicate ignores advisory-only updates to prevent a status feedback loop.
func (r *Observer) ParentPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			if parent, ok := e.Object.(*platformv1alpha1.PostgresCluster); ok {
				r.cancelOwnedObservation(parent)
				r.registerParent(parent)
				r.schedule(client.ObjectKeyFromObject(parent))
			}
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			if e.Object != nil {
				r.forget(client.ObjectKeyFromObject(e.Object), e.Object.GetUID())
				r.schedule(client.ObjectKeyFromObject(e.Object))
			}
			return false
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, ok := e.ObjectOld.(*platformv1alpha1.PostgresCluster)
			if !ok {
				return false
			}
			after, ok := e.ObjectNew.(*platformv1alpha1.PostgresCluster)
			if !ok {
				return false
			}
			r.cancelOwnedObservation(after)
			changed := !equality.Semantic.DeepEqual(parentReadinessInputs(before), parentReadinessInputs(after))
			if changed {
				r.markInvalid(after)
				r.schedule(client.ObjectKeyFromObject(after))
			}
			return changed
		},
	}
}

// MapDependency invalidates only clusters whose observation can use this object.
func (r *Observer) MapDependency(ctx context.Context, obj client.Object) []reconcile.Request {
	var parents platformv1alpha1.PostgresClusterList
	opts := []client.ListOption{}
	if obj.GetNamespace() != "" {
		opts = append(opts, client.InNamespace(obj.GetNamespace()))
	}
	if err := r.List(ctx, &parents, opts...); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0)
	for _, parent := range parents.Items {
		key := client.ObjectKeyFromObject(&parent)
		relevant := false
		switch dependency := obj.(type) {
		case *platformv1alpha1.PostgresClusterClass:
			relevant = parent.Spec.Class == dependency.Name
		case *platformv1alpha1.PostgresDatabase:
			relevant = dependency.Spec.ClusterRef.Name == parent.Name
		case *cnpgv1.Cluster:
			name := parent.Name
			if parent.Status.ProvisionerRef != nil {
				name = parent.Status.ProvisionerRef.Name
			}
			relevant = name == dependency.Name
		case *networkingv1.NetworkPolicy:
			relevant = true
		case *corev1.Pod:
			name := parent.Name
			if parent.Status.ProvisionerRef != nil {
				name = parent.Status.ProvisionerRef.Name
			}
			relevant = dependency.Labels["cnpg.io/cluster"] == name
		default:
			r.mu.Lock()
			known, observed := r.dependencies[key]
			relevant = !observed || known.uid != parent.UID || known.inputs[readinessDependency(obj)]
			r.mu.Unlock()
		}
		if relevant {
			r.markInvalid(&parent)
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}
