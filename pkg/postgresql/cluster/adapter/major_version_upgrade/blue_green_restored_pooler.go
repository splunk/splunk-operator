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

package majorupgradeadapter

import (
	"context"
	"errors"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/logging"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	pgcnpg "github.com/splunk/splunk-operator/pkg/postgresql/shared/cnpg"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	pgendpointprotocol "github.com/splunk/splunk-operator/pkg/postgresql/shared/endpointprotocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (s *BlueGreenSwitchover) observeRestoredWritePooler(ctx context.Context, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (changed, pending bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host, parent, err := s.publishedBlueWritePooler(ctx, status)
	condition := metav1.Condition{Type: mvutypes.ConditionRestoredWritePoolerReady, LastTransitionTime: metav1.NewTime(s.now())}
	switch {
	case err != nil:
		logging.FromContext(ctx).DebugContext(ctx, "Could not read published blue write pooler", "error", err)
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "PoolerPublicationUnknown", "Direct blue write access is restored. The published write pooler could not be determined."
	case host == "":
		return meta.RemoveStatusCondition(&status.Conditions, condition.Type), false
	default:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "PoolerNotReady", "Direct blue write access is restored. The published PgBouncer endpoint is not ready for writes."
		ready, err := s.verifyRestoredWritePooler(ctx, parent, status, host)
		switch {
		case err != nil:
			logging.FromContext(ctx).DebugContext(ctx, "Could not verify published blue write pooler", "error", err)
			condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "PoolerVerificationPending", "Direct blue write access is restored. The operator could not verify a writable backend through the published PgBouncer endpoint."
		case ready:
			condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "PoolerReady", "The published PgBouncer endpoint reaches a writable blue backend."
		}
	}
	return meta.SetStatusCondition(&status.Conditions, condition), condition.Status != metav1.ConditionTrue
}

func (s *BlueGreenSwitchover) publishedBlueWritePooler(ctx context.Context, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (string, *platformv1alpha1.PostgresCluster, error) {
	parent, current, err := s.readAttempt(ctx, status.AttemptID)
	if err != nil {
		return "", nil, err
	}
	if mvutypes.CutoverStageOfStatus(current) != mvutypes.CutoverRestored || current.Switchover.Sequence != status.Switchover.Sequence {
		return "", nil, errors.New("blue restoration status changed")
	}
	if parent.Status.Resources == nil || parent.Status.Resources.ConfigMapRef == nil || parent.Status.Resources.ConfigMapRef.Name == "" {
		return "", parent, nil
	}
	cm := new(corev1.ConfigMap)
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: parent.Status.Resources.ConfigMapRef.Name}, cm); err != nil {
		return "", nil, err
	}
	active := cm.Annotations[pgconninfo.AnnotationActiveEnvironment]
	if !pgendpointprotocol.CanonicalOwnedByParent(parent, cm) || status.Blue == nil || active != "" && active != status.Blue.Ref.Name {
		return "", nil, errors.New("canonical ConfigMap does not identify the restored blue environment")
	}
	return cm.Data[pgconninfo.KeyPoolerRWEndpoint], parent, nil
}

func (s *BlueGreenSwitchover) verifyRestoredWritePooler(ctx context.Context, parent *platformv1alpha1.PostgresCluster, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus, host string) (bool, error) {
	blue, err := readCutoverEnvironment(ctx, s.reader, parent, status.Blue)
	if err != nil {
		return false, err
	}
	ready, err := pgcnpg.PublishedWritePoolerReady(ctx, s.reader, parent, blue, host)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil || !ready {
		return false, err
	}
	return s.sql.VerifyRestoredWritePooler(ctx, blue, host)
}
