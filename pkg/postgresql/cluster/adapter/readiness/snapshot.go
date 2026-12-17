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
	"fmt"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// readinessSnapshotClient exposes fresh reads while retaining the existing
// client capability required by the shared read-only validators. The observer
// never calls its embedded mutation methods.
type readinessSnapshotClient struct {
	client.Client
	reader       client.Reader
	parentKey    client.ObjectKey
	checks       []func(context.Context) (bool, error)
	dependencies map[string]bool
	onDependency func(string)
}

func newReadinessSnapshotClient(c client.Client, reader client.Reader) *readinessSnapshotClient {
	return &readinessSnapshotClient{Client: c, reader: reader, dependencies: make(map[string]bool)}
}
func readinessDependency(obj client.Object) string {
	return fmt.Sprintf("%T/%s/%s", obj, obj.GetNamespace(), obj.GetName())
}

func (c *readinessSnapshotClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	dependency := fmt.Sprintf("%T/%s/%s", obj, key.Namespace, key.Name)
	c.trackDependency(dependency)
	err := c.reader.Get(ctx, key, obj, opts...)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	expected := readinessDependencyInputs(obj)
	c.checks = append(c.checks, func(ctx context.Context) (bool, error) {
		fresh := expected.DeepCopyObject().(client.Object)
		observedErr := c.reader.Get(ctx, key, fresh, opts...)
		if observedErr != nil && !apierrors.IsNotFound(observedErr) {
			return false, observedErr
		}
		if apierrors.IsNotFound(err) {
			return apierrors.IsNotFound(observedErr), nil
		}
		return observedErr == nil && equality.Semantic.DeepEqual(expected, readinessDependencyInputs(fresh)), nil
	})
	return err
}
func (c *readinessSnapshotClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.reader.List(ctx, list, opts...); err != nil {
		return err
	}
	expected := list.DeepCopyObject().(client.ObjectList)
	c.checks = append(c.checks, func(ctx context.Context) (bool, error) {
		fresh := expected.DeepCopyObject().(client.ObjectList)
		if err := c.reader.List(ctx, fresh, opts...); err != nil {
			return false, err
		}
		before, err := c.listInputs(expected)
		if err != nil {
			return false, err
		}
		after, err := c.listInputs(fresh)
		if err != nil {
			return false, err
		}
		return equality.Semantic.DeepEqual(before, after), nil
	})
	items, _ := meta.ExtractList(list)
	for _, item := range items {
		if obj, ok := item.(client.Object); ok {
			c.trackDependency(readinessDependency(obj))
		}
	}
	return nil
}

func (c *readinessSnapshotClient) trackDependency(dependency string) {
	c.dependencies[dependency] = true
	if c.onDependency != nil {
		c.onDependency(dependency)
	}
}

// Lists are sets; collection resource versions and unrelated database parents
// are not inputs to this cluster's managed database inventory.
func (c *readinessSnapshotClient) listInputs(list client.ObjectList) (map[string]client.Object, error) {
	items, err := meta.ExtractList(list)
	if err != nil {
		return nil, err
	}
	result := make(map[string]client.Object, len(items))
	for _, item := range items {
		obj, ok := item.(client.Object)
		if !ok {
			return nil, fmt.Errorf("unexpected observation list item")
		}
		if database, ok := obj.(*platformv1alpha1.PostgresDatabase); ok && c.parentKey.Name != "" && database.Spec.ClusterRef.Name != c.parentKey.Name {
			continue
		}
		result[obj.GetNamespace()+"/"+obj.GetName()] = readinessDependencyInputs(obj)
	}
	return result, nil
}

func (c *readinessSnapshotClient) current(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, check := range c.checks {
		current, err := check(ctx)
		if err != nil || !current {
			return current, err
		}
	}
	return ctx.Err() == nil, ctx.Err()
}

// parentReadinessInputs retains configuration, operational eligibility, source
// identity and lifecycle ownership, excluding scheduling/status bookkeeping.
func parentReadinessInputs(parent *platformv1alpha1.PostgresCluster) *platformv1alpha1.PostgresCluster {
	result := parent.DeepCopy()
	result.TypeMeta = metav1.TypeMeta{}
	result.ObjectMeta = metav1.ObjectMeta{Name: parent.Name, Namespace: parent.Namespace, UID: parent.UID, Generation: parent.Generation, DeletionTimestamp: parent.DeletionTimestamp.DeepCopy()}
	status := result.Status
	result.Status = platformv1alpha1.PostgresClusterStatus{Phase: status.Phase, ObservedGeneration: status.ObservedGeneration, ProvisionerRef: status.ProvisionerRef, PostgresMajorUpgradeStatus: status.PostgresMajorUpgradeStatus}
	if condition := meta.FindStatusCondition(status.Conditions, "Ready"); condition != nil {
		result.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: condition.Status, ObservedGeneration: condition.ObservedGeneration}}
	}
	return result
}

// readinessDependencyInputs is shared by event filtering and publication
// receipts. Keep only fields consumed by the shared read-only preflight.
func readinessDependencyInputs(obj client.Object) client.Object {
	if obj == nil {
		return nil
	}
	if parent, ok := obj.(*platformv1alpha1.PostgresCluster); ok {
		return parentReadinessInputs(parent)
	}
	normalized := obj.DeepCopyObject().(client.Object)
	normalized.SetResourceVersion("")
	normalized.SetManagedFields(nil)
	switch source := normalized.(type) {
	case *cnpgv1.Cluster:
		source.Status = cnpgv1.ClusterStatus{Phase: source.Status.Phase, Instances: source.Status.Instances, ReadyInstances: source.Status.ReadyInstances, CurrentPrimary: source.Status.CurrentPrimary, InstancesStatus: source.Status.InstancesStatus, PGDataImageInfo: source.Status.PGDataImageInfo, Certificates: cnpgv1.CertificatesStatus{ServerCASecret: source.Status.Certificates.ServerCASecret}}
	case *corev1.Pod:
		source.Spec = corev1.PodSpec{}
		source.Status = corev1.PodStatus{}
	case *platformv1alpha1.PostgresDatabase:
		source.Status = platformv1alpha1.PostgresDatabaseStatus{Databases: source.Status.Databases}
	}
	// Object identity and termination matter. Pod labels drive network-policy
	// selection; the Secret reload label is consumed by external credential validation.
	metadata := metav1.ObjectMeta{Name: normalized.GetName(), Namespace: normalized.GetNamespace(), UID: normalized.GetUID(), DeletionTimestamp: normalized.GetDeletionTimestamp()}
	if _, ok := normalized.(*corev1.Pod); ok {
		metadata.Labels = normalized.GetLabels()
	}
	if _, ok := normalized.(*corev1.Secret); ok {
		if reload, exists := normalized.GetLabels()["cnpg.io/reload"]; exists {
			metadata.Labels = map[string]string{"cnpg.io/reload": reload}
		}
	}
	normalized.SetAnnotations(nil)
	normalized.SetLabels(metadata.Labels)
	normalized.SetGeneration(0)
	normalized.SetCreationTimestamp(metav1.Time{})
	normalized.SetOwnerReferences(nil)
	normalized.SetFinalizers(nil)
	normalized.SetGenerateName("")
	normalized.SetDeletionGracePeriodSeconds(nil)
	return normalized
}

// DependencyPredicate ignores bookkeeping fields that do not affect preflight.
func DependencyPredicate() predicate.Predicate {
	return predicate.Funcs{GenericFunc: func(event.GenericEvent) bool { return false }, UpdateFunc: func(e event.UpdateEvent) bool {
		return !equality.Semantic.DeepEqual(readinessDependencyInputs(e.ObjectOld), readinessDependencyInputs(e.ObjectNew))
	}}
}
