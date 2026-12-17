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

package reconcile

import (
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RecordCNPGAvailability publishes controller health independently of serving readiness.
func RecordCNPGAvailability(ctx context.Context, c client.Client, object client.Object, conditions *[]metav1.Condition, dependencyErr error) error {
	return RecordCNPGAvailabilityFrom(ctx, c, object.DeepCopyObject().(client.Object), object, conditions, dependencyErr)
}

// RecordCNPGAvailabilityFrom batches domain-prepared status changes and controller
// health against the same optimistic snapshot.
func RecordCNPGAvailabilityFrom(ctx context.Context, c client.Client, before, object client.Object, conditions *[]metav1.Condition, dependencyErr error) error {
	condition := metav1.Condition{Type: "CNPGAvailable", Status: metav1.ConditionTrue, Reason: "CNPGAvailable", Message: "CNPG controller is available", ObservedGeneration: object.GetGeneration()}
	if dependencyErr != nil {
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "CNPGUnavailable", dependencyErr.Error()
	}
	meta.SetStatusCondition(conditions, condition)
	if equality.Semantic.DeepEqual(before, object) {
		return nil
	}
	return c.Status().Patch(ctx, object, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
