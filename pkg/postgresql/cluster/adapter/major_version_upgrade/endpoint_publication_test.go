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
package majorupgradeadapter

import (
	"context"
	"errors"
	"testing"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	endpointpublication "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/endpoint_publication"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestEndpointProofResolverUsesGreenWithoutBlueAfterCommit(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))

	green := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "green", Namespace: "ns", UID: "green-uid"},
		Spec:       cnpgv1.ClusterSpec{Instances: 1},
		Status:     cnpgv1.ClusterStatus{Phase: cnpgv1.PhaseHealthy, ReadyInstances: 1, WriteService: "green-rw", Certificates: cnpgv1.CertificatesStatus{ServerCASecret: "shared-ca"}},
	}
	objects := []client.Object{green}
	portName := "postgres"
	portNumber := int32(5432)
	protocol := corev1.ProtocolTCP
	for _, side := range []string{"rw", "r"} {
		name := "green-" + side
		selector := map[string]string{"cnpg.io/cluster": "green"}
		if side == "rw" {
			selector["cnpg.io/instanceRole"] = "primary"
		} else {
			selector["cnpg.io/podRole"] = "instance"
		}
		uid := types.UID(name + "-uid")
		objects = append(objects,
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: uid}, Spec: corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Name: portName, Protocol: protocol, Port: portNumber, TargetPort: intstr.FromInt32(portNumber)}}}},
		)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	resolver := &EndpointProofResolver{Reader: reader}
	parent := &platformv1alpha1.PostgresCluster{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "ns"}}
	bg := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
		Blue:               &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue", UID: "blue-uid"}},
		Green:              &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "green", UID: green.UID}},
		CandidateEndpoints: &platformv1alpha1.BlueGreenCandidateEndpointsStatus{DirectService: &corev1.ObjectReference{Name: "green-rw", Namespace: "ns", UID: "green-rw-uid"}},
	}
	data, uid, err := resolver.ResolveGreen(t.Context(), parent, bg)
	require.NoError(t, err)
	require.Equal(t, green.UID, uid)
	require.Equal(t, "green-rw.ns.svc.cluster.local", data[pgconninfo.KeyClusterRWEndpoint])
	_, err = resolver.Resolve(t.Context(), parent, bg)
	require.Error(t, err, "precommit proof still requires blue")
	blue := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "ns", UID: "blue-uid"},
		Status:     cnpgv1.ClusterStatus{WriteService: "blue-rw", ReadyInstances: 1},
	}
	require.NoError(t, reader.Create(t.Context(), blue))
	proof, err := resolver.Resolve(t.Context(), parent, bg)
	require.NoError(t, err)
	require.Equal(t, "blue-rw.ns.svc.cluster.local", proof.Blue[pgconninfo.KeyClusterRWEndpoint])
	require.Equal(t, green.UID, proof.GreenUID)
	require.Equal(t, data, proof.Green)

	bg.Green.Ref.Name = "missing"
	_, err = resolver.Resolve(t.Context(), parent, bg)
	require.Error(t, err, "a missing target Cluster must block a combined proof")
	bg.Green.Ref.Name = "green"
	bg.CandidateEndpoints.DirectService = nil
	_, _, err = resolver.ResolveGreen(t.Context(), parent, bg)
	require.ErrorContains(t, err, "direct Service reference are required")
	bg.CandidateEndpoints.DirectService = &corev1.ObjectReference{Name: "green-rw", Namespace: "ns", UID: "green-rw-uid"}
	parent.Status.ConnectionPoolerStatus = &platformv1alpha1.ConnectionPoolerStatus{Enabled: true}
	poolerData, _, err := resolver.ResolveGreen(t.Context(), parent, bg)
	require.NoError(t, err)
	require.Contains(t, poolerData, pgconninfo.KeyPoolerRWEndpoint)
	require.Contains(t, poolerData, pgconninfo.KeyPoolerROEndpoint)

	bg.Green.Ref.UID = "recreated-uid"
	_, _, err = resolver.ResolveGreen(t.Context(), parent, bg)
	require.ErrorContains(t, err, "identity or health changed")
	_, _, err = (&EndpointProofResolver{}).ResolveGreen(t.Context(), parent, bg)
	require.ErrorContains(t, err, "API reader")
}

func TestEndpointProofResolverRejectsBlueIdentityAndIncompleteRouting(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	blue := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "ns", UID: "live-uid"},
		Status:     cnpgv1.ClusterStatus{WriteService: "blue-rw", ReadyInstances: 2},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(blue).Build()
	resolver := &EndpointProofResolver{Reader: reader}
	parent := &platformv1alpha1.PostgresCluster{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "ns"}}
	bg := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{
		Blue: &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue", UID: blue.UID}},
	}
	_, err := resolver.ResolveBlue(t.Context(), parent, bg)
	require.ErrorContains(t, err, "read service name is required")

	bg.Blue.Ref.UID = "stale-uid"
	_, err = resolver.ResolveBlue(t.Context(), parent, bg)
	require.ErrorContains(t, err, "UID changed")

	bg.Blue.Ref.Name = "missing"
	_, err = resolver.ResolveBlue(t.Context(), parent, bg)
	require.Error(t, err, "a missing source Cluster cannot produce proof")

	bg.Blue = nil
	_, err = resolver.ResolveBlue(t.Context(), parent, bg)
	require.ErrorContains(t, err, "identity and API reader")

	bg.Blue = &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: "blue", UID: blue.UID}}
	blue.Status.ReadService = "blue-ro"
	require.NoError(t, reader.Update(t.Context(), blue))
	parent.Status.ConnectionPoolerStatus = &platformv1alpha1.ConnectionPoolerStatus{Enabled: true, ReadWriteEnabled: true, ReadOnlyEnabled: true}
	data, err := resolver.ResolveBlue(t.Context(), parent, bg)
	require.NoError(t, err)
	require.Equal(t, "blue-ro.ns.svc.cluster.local", data[pgconninfo.KeyClusterROEndpoint])
	require.Equal(t, "blue-pooler-rw.ns.svc.cluster.local", data[pgconninfo.KeyPoolerRWEndpoint])
	require.Equal(t, "blue-pooler-ro.ns.svc.cluster.local", data[pgconninfo.KeyPoolerROEndpoint])
}

func TestEndpointCoordinatorStoreReadsObjectsAndWritesStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "ns", UID: "parent-uid"}}
	child := &platformv1alpha1.PostgresDatabase{ObjectMeta: metav1.ObjectMeta{Name: "database", Namespace: "ns", UID: "db-uid"}}
	other := &platformv1alpha1.PostgresDatabase{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "other-ns"}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "database-conn", Namespace: "ns", UID: "cm-uid"}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, child, other, cm).WithStatusSubresource(parent).Build()
	store := &EndpointCoordinatorStore{Writer: client, Reader: client}
	ctx := t.Context()

	gotParent, err := store.ReadParent(ctx, types.NamespacedName{Namespace: "ns", Name: "parent"})
	require.NoError(t, err)
	require.Equal(t, parent.UID, gotParent.UID)
	children, err := store.ListChildren(ctx, "ns")
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.Equal(t, child.UID, children[0].UID)
	gotCM, err := store.ReadConfigMap(ctx, types.NamespacedName{Namespace: "ns", Name: "database-conn"})
	require.NoError(t, err)
	require.Equal(t, cm.UID, gotCM.UID)

	gotParent.Status.ConnectionPoolerStatus = &platformv1alpha1.ConnectionPoolerStatus{Enabled: true}
	require.NoError(t, store.WriteParentStatus(ctx, gotParent))
	stored, err := store.ReadParent(ctx, types.NamespacedName{Namespace: "ns", Name: "parent"})
	require.NoError(t, err)
	require.Equal(t, gotParent.Status.ConnectionPoolerStatus, stored.Status.ConnectionPoolerStatus)

	_, err = store.ReadParent(ctx, types.NamespacedName{Namespace: "ns", Name: "missing"})
	require.Error(t, err)
	_, err = store.ReadConfigMap(ctx, types.NamespacedName{Namespace: "ns", Name: "missing"})
	require.Error(t, err)
}

func TestEndpointCoordinatorRejectsMissingClients(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	for _, ports := range []struct {
		writer client.Client
		reader client.Reader
	}{{nil, c}, {c, nil}} {
		coordinator, err := NewEndpointCoordinator(ports.writer, ports.reader)
		require.Error(t, err)
		require.Nil(t, coordinator)
	}
	coordinator, err := NewEndpointCoordinator(c, c)
	require.NoError(t, err)
	require.NotNil(t, coordinator)
}

func TestCanonicalCommitChecksPublisherOnEveryWriteAttempt(t *testing.T) {
	for _, scenario := range []string{"unchanged publisher", "promotion on conflict", "promotion without conflict", "pending at final authorization"} {
		t.Run(scenario, func(t *testing.T) {
			f, canonical, blue := preparedCanonicalFixture(t, 1)
			underlying := f.runtime.client.(client.WithWatch)
			authorizationReads, writes := 0, 0
			ports := interceptor.NewClient(underlying, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if cluster, ok := obj.(*cnpgv1.Cluster); ok && cluster.Name == blue.Name {
						if _, bounded := ctx.Deadline(); bounded {
							authorizationReads++
							if scenario == "pending at final authorization" && authorizationReads == 2 {
								cluster.Status.TargetPrimary = "blue-2"
							}
						}
					}
					return nil
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if cm, ok := obj.(*corev1.ConfigMap); ok && cm.Name == canonical.Name {
						writes++
						if writes == 1 && (scenario == "promotion on conflict" || scenario == "promotion without conflict") {
							reportTestPublisher(blue, "blue-2", 2)
							require.NoError(t, c.Update(ctx, blue))
							if scenario == "promotion on conflict" {
								return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, cm.Name, errors.New("concurrent endpoint update"))
							}
						}
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			coordinator, err := NewEndpointCoordinator(ports, ports)
			require.NoError(t, err)
			err = coordinator.CommitCanonical(t.Context(), f.runtime.key, "attempt")

			live := new(corev1.ConfigMap)
			require.NoError(t, underlying.Get(t.Context(), client.ObjectKeyFromObject(canonical), live))
			switch scenario {
			case "promotion without conflict":
				latestBlue := new(cnpgv1.Cluster)
				require.NoError(t, underlying.Get(t.Context(), client.ObjectKeyFromObject(blue), latestBlue))
				require.Equal(t, "blue-2", latestBlue.Status.CurrentPrimary)
				committed, observeErr := coordinator.ObserveCommit(t.Context(), f.runtime.key, "attempt")
				require.NoError(t, observeErr)
				require.True(t, committed)
				require.ErrorContains(t, coordinator.RestoreUncommittedCanonical(t.Context(), f.runtime.key, "attempt"), "cannot restore blue after endpoint commit")
				fallthrough
			case "unchanged publisher":
				require.NoError(t, err)
				require.Equal(t, 1, writes)
				require.Equal(t, "green", live.Annotations[pgconninfo.AnnotationActiveEnvironment])
				require.NotNil(t, f.status().CommitReceipt)
			case "promotion on conflict":
				require.ErrorIs(t, err, mvutypes.ErrCandidateInvalid)
				require.Equal(t, 1, writes, "the retry must not attempt a canonical write")
			case "pending at final authorization":
				require.ErrorIs(t, err, mvutypes.ErrSourcePublisherPending)
				require.Zero(t, writes)
			}
			if scenario == "promotion on conflict" || scenario == "pending at final authorization" {
				require.Equal(t, canonical.Data, live.Data)
				require.Equal(t, canonical.Annotations, live.Annotations)
				require.Nil(t, f.status().CommitReceipt)
			}
		})
	}
}

func preparedCanonicalFixture(t *testing.T, blueReady int) (*cutoverFixture, *corev1.ConfigMap, *cnpgv1.Cluster) {
	t.Helper()
	f := newCutoverFixture(t)
	f.until(func(bg *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
		return bg.Switchover.FinalParityVerifiedAt != nil
	})
	c := f.runtime.client
	ctx := t.Context()
	blue := new(cnpgv1.Cluster)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: f.runtime.key.Namespace, Name: "blue"}, blue))
	blue.Status.WriteService = blue.GetServiceReadWriteName()
	blue.Status.ReadService = blue.GetServiceReadOnlyName()
	blue.Status.ReadyInstances = blueReady
	require.NoError(t, c.Update(ctx, blue))
	green := new(cnpgv1.Cluster)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: f.runtime.key.Namespace, Name: "green"}, green))
	green.Status.Certificates.ServerCASecret = "green-ca"
	require.NoError(t, c.Update(ctx, green))

	f.mutate(func(parent *platformv1alpha1.PostgresCluster, _ *platformv1alpha1.PostgresBlueGreenUpgradeStatus) {
		parent.Status.Resources = &platformv1alpha1.PostgresClusterResources{ConfigMapRef: &corev1.LocalObjectReference{Name: "access"}}
	})
	parent, bg, err := f.runtime.readAttempt(ctx, "attempt")
	require.NoError(t, err)
	proof, err := (&EndpointProofResolver{Reader: c}).Resolve(ctx, parent, bg)
	require.NoError(t, err)
	canonical := pgconninfo.NewClusterConfigMap(parent, "access", proof.Blue)
	canonical.UID = "canonical-uid"
	canonical.Annotations = map[string]string{pgconninfo.AnnotationActiveEnvironment: "blue"}
	require.NoError(t, c.Create(ctx, canonical))
	coordinator, err := NewEndpointCoordinator(c, c)
	require.NoError(t, err)
	require.NoError(t, coordinator.PublishPreparationIntent(ctx, f.runtime.key, "attempt"))

	prep := f.status().EndpointPreparation
	child := new(platformv1alpha1.PostgresDatabase)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: "orders-database"}, child))
	child.Status.EndpointPreparation = &platformv1alpha1.PostgresDatabaseEndpointAcknowledgementStatus{
		AttemptID: bg.AttemptID, IntentGeneration: prep.Generation,
		ObservedDatabaseGeneration: child.Generation, GreenClusterUID: green.UID,
		Databases: []platformv1alpha1.DatabaseEndpointAcknowledgementStatus{{
			DatabaseName: "orders", EndpointFingerprint: *prep.EndpointFingerprint, AcknowledgedAt: new(metav1.Now()),
		}},
	}
	require.NoError(t, c.Update(ctx, child))
	require.NoError(t, c.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "orders-database-orders-config", Namespace: parent.Namespace, UID: "database-config-uid",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(child, platformv1alpha1.GroupVersion.WithKind("PostgresDatabase"))}},
		Data: proof.Blue,
	}))
	complete, err := coordinator.PreparationComplete(ctx, f.runtime.key, "attempt")
	require.NoError(t, err)
	require.True(t, complete)
	return f, canonical, blue
}

func TestDegradedBlueRestorationUsesRealEndpointCoordinator(t *testing.T) {
	for _, scenario := range []string{"restore blue", "reject wrong write route", "preserve green commit"} {
		t.Run(scenario, func(t *testing.T) {
			f, canonical, blue := preparedCanonicalFixture(t, 2)
			ctx, c := t.Context(), f.runtime.client
			coordinator, err := NewEndpointCoordinator(c, c)
			require.NoError(t, err)
			f.runtime.endpoints = coordinator
			require.NotEmpty(t, canonical.Data[pgconninfo.KeyClusterROEndpoint])
			if scenario == "preserve green commit" {
				require.NoError(t, coordinator.CommitCanonical(ctx, f.runtime.key, "attempt"))
			}
			if scenario == "reject wrong write route" {
				canonical.Data[pgconninfo.KeyClusterRWEndpoint] = "unrecognized.default.svc.cluster.local"
				require.NoError(t, c.Update(ctx, canonical))
			}
			reportTestPublisher(blue, "blue-2", 2)
			blue.Status.ReadyInstances = 1
			require.NoError(t, c.Update(ctx, blue))

			if scenario == "preserve green commit" {
				committed, err := coordinator.ObserveCommit(ctx, f.runtime.key, "attempt")
				require.NoError(t, err)
				require.True(t, committed)
				require.ErrorContains(t, coordinator.RestoreUncommittedCanonical(ctx, f.runtime.key, "attempt"), "cannot restore blue after endpoint commit")
				require.NotContains(t, f.calls, "restore-blue")
				return
			}
			f.clock = f.status().Switchover.DeadlineAt.Add(time.Second)
			if scenario == "reject wrong write route" {
				_, err := f.step()
				require.ErrorIs(t, err, endpointpublication.ErrCanonicalMismatch)
				require.NotContains(t, f.calls, "restore-blue")
				return
			}
			f.until(func(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) bool {
				return status.Switchover.SourceFenceRestoredAt != nil
			})
			require.Contains(t, f.calls, "restore-blue")
			require.NotContains(t, f.calls, "open-green")
			require.Nil(t, f.status().CommitReceipt)
			current := new(corev1.ConfigMap)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(canonical), current))
			require.Equal(t, canonical.UID, current.UID)
			require.NotEqual(t, canonical.ResourceVersion, current.ResourceVersion)
			require.NotEmpty(t, current.Annotations[pgconninfo.AnnotationSourceRestoreFence])
			require.Equal(t, canonical.Data[pgconninfo.KeyClusterRWEndpoint], current.Data[pgconninfo.KeyClusterRWEndpoint])
			require.Empty(t, current.Data[pgconninfo.KeyClusterROEndpoint])
			outcome, err := f.step()
			require.NoError(t, err)
			require.Equal(t, mvutypes.ReasonCandidateRebuildRequired, outcome.Report.Reason)
			require.Contains(t, *f.status().RebuildRequired, "blue-1 (timeline 1) to blue-2 (timeline 2)")
		})
	}
}
