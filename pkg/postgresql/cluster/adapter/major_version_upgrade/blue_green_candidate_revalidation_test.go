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
	"fmt"
	"slices"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	cnpgutils "github.com/cloudnative-pg/cloudnative-pg/pkg/utils"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	pgconninfo "github.com/splunk/splunk-operator/pkg/postgresql/shared/connectioninfo"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type changingCandidateVerifier struct {
	candidateSourceVerifiedStub
	afterCatchUp func()
}

func (v changingCandidateVerifier) VerifyReplication(context.Context, *cnpgv1.Cluster, *cnpgv1.Cluster, []declaredDatabase, *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	v.afterCatchUp()
	return true, nil
}

type incompleteCandidateVerifier struct {
	candidateSourceVerifiedStub
	verify func(*platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error)
}

func (v incompleteCandidateVerifier) VerifyReplication(_ context.Context, _, _ *cnpgv1.Cluster, _ []declaredDatabase, status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
	return v.verify(status)
}

func TestCandidateReadinessWithholdsReceiptsUntilReplicationSucceeds(t *testing.T) {
	verificationErr := fmt.Errorf("%w: replication verification failed", mvutypes.ErrUpgradeFlowFailed)
	for _, priorReceipt := range []bool{false, true} {
		for _, result := range []string{"pending", "error"} {
			for _, side := range []string{"r", "ro"} {
				for _, change := range []string{"deleted", "misrouted"} {
					t.Run(fmt.Sprintf("priorReceipt=%t/%s/%s/%s", priorReceipt, result, side, change), func(t *testing.T) {
						p, intent, green, _ := readyCandidateForRevalidation(t)
						if priorReceipt {
							p.verifier = changingCandidateVerifier{afterCatchUp: func() {}}
							ready, err := p.PrepareCandidate(t.Context(), intent)
							require.NoError(t, err)
							require.NotNil(t, ready.Green.AvailableAt)
							require.NotNil(t, ready.CandidateEndpoints)
							intent.State[0].BlueGreen = ready
						}
						calls := 0
						p.verifier = incompleteCandidateVerifier{verify: func(status *platformv1alpha1.PostgresBlueGreenUpgradeStatus) (bool, error) {
							calls++
							if calls > 1 {
								return true, nil
							}
							require.Nil(t, status.Green.AvailableAt, "discovery must not publish availability before replication verification")
							require.Nil(t, status.CandidateEndpoints, "discovery must not publish an unproved endpoint receipt")
							service := &corev1.Service{}
							require.NoError(t, p.client.Get(t.Context(), client.ObjectKey{Namespace: green.Namespace, Name: green.Name + "-" + side}, service))
							if change == "deleted" {
								require.NoError(t, p.client.Delete(t.Context(), service))
							} else {
								service.Spec.Selector["cnpg.io/cluster"] = "blue"
								require.NoError(t, p.client.Update(t.Context(), service))
							}
							status.DatabaseReplication[0].InitialCopyComplete = new(true)
							if result == "error" {
								return false, verificationErr
							}
							return false, nil
						}}
						status, err := p.PrepareCandidate(t.Context(), intent)
						require.Equal(t, 1, calls, "the Service must change during replication verification; early error: %v", err)
						if result == "error" {
							require.ErrorIs(t, err, verificationErr)
							require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
						} else {
							require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending)
						}
						require.Nil(t, status.Green.AvailableAt)
						require.Nil(t, status.CandidateEndpoints)
						require.Equal(t, green.UID, status.Green.Ref.UID)
						require.Equal(t, new(true), status.DatabaseReplication[0].SchemaImported, "withdrawal must preserve schema progress")
						require.Equal(t, new(true), status.DatabaseReplication[0].InitialCopyComplete, "withdrawal must preserve verifier progress")
						if priorReceipt {
							prior := intent.State[0].BlueGreen
							require.NotNil(t, prior.Green.AvailableAt, "the prior input must remain immutable")
							require.NotNil(t, prior.CandidateEndpoints)
						}
						if change == "misrouted" {
							service := &corev1.Service{}
							require.NoError(t, p.client.Get(t.Context(), client.ObjectKey{Namespace: green.Namespace, Name: green.Name + "-" + side}, service))
							service.Spec.Selector["cnpg.io/cluster"] = green.Name
							require.NoError(t, p.client.Update(t.Context(), service))
							intent.State[0].BlueGreen = status
							recovered, err := p.PrepareCandidate(t.Context(), intent)
							require.NoError(t, err)
							require.Equal(t, green.UID, recovered.Green.Ref.UID)
							require.NotNil(t, recovered.Green.AvailableAt)
							require.NotNil(t, recovered.CandidateEndpoints)
						}
					})
				}
			}
		}
	}
}

func TestCandidateReadinessWithdrawsStoredReceiptsBeforeEarlyFailure(t *testing.T) {
	for _, failure := range []string{"source drift", "candidate drift", "missing endpoint"} {
		t.Run(failure, func(t *testing.T) {
			p, intent, green, _ := readyCandidateForRevalidation(t)
			p.verifier = changingCandidateVerifier{afterCatchUp: func() {}}
			prior, err := p.PrepareCandidate(t.Context(), intent)
			require.NoError(t, err)
			require.NotNil(t, prior.Green.AvailableAt)
			require.NotNil(t, prior.CandidateEndpoints)
			intent.State[0].BlueGreen = prior
			wantErr := mvutypes.ErrCandidateInvalid
			switch failure {
			case "source drift":
				source := &cnpgv1.Cluster{}
				require.NoError(t, p.client.Get(t.Context(), client.ObjectKey{Namespace: prior.Blue.Ref.Namespace, Name: prior.Blue.Ref.Name}, source))
				source.Spec.ImageName = "postgres:19"
				require.NoError(t, p.client.Update(t.Context(), source))
			case "candidate drift":
				current := green.DeepCopy()
				current.Spec.ImageName = "postgres:19"
				require.NoError(t, p.client.Update(t.Context(), current))
			case "missing endpoint":
				wantErr = mvutypes.ErrUpgradeFlowPending
				require.NoError(t, p.client.Delete(t.Context(), &corev1.Service{Name: green.GetServiceReadWriteName(), Namespace: green.Namespace}))
			}
			status, err := p.PrepareCandidate(t.Context(), intent)
			require.ErrorIs(t, err, wantErr)
			require.Equal(t, prior.Green.Ref, status.Green.Ref)
			require.Equal(t, prior.DatabaseReplication, status.DatabaseReplication)
			require.Nil(t, status.Green.AvailableAt)
			require.Nil(t, status.CandidateEndpoints)
			require.NotNil(t, prior.Green.AvailableAt, "withdrawal must not mutate the input receipt")
			require.NotNil(t, prior.CandidateEndpoints)
		})
	}
}

func TestCandidateReadinessRefreshesGreenAfterReplicationWait(t *testing.T) {
	for _, change := range []string{"none", "standby status", "standby pod", "pooler", "direct service", "terminating service", "terminating", "deleted", "replaced", "spec drift", "attempt ownership", "parent ownership"} {
		t.Run(change, func(t *testing.T) {
			p, intent, green, pooler := readyCandidateForRevalidation(t)
			c := p.client
			calls := 0
			p.verifier = changingCandidateVerifier{afterCatchUp: func() {
				calls++
				if calls > 1 {
					return
				}
				switch change {
				case "standby status":
					current := green.DeepCopy()
					current.Status.ReadyInstances = 1
					current.Status.InstancesStatus[cnpgv1.PodHealthy] = []string{green.Name + "-1"}
					require.NoError(t, c.Update(t.Context(), current))
				case "standby pod":
					pod := &corev1.Pod{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: green.Namespace, Name: green.Name + "-2"}, pod))
					pod.Status.Conditions[0].Status = corev1.ConditionFalse
					require.NoError(t, c.Status().Update(t.Context(), pod))
				case "pooler":
					deployment := &appsv1.Deployment{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pooler), deployment))
					deployment.Status.AvailableReplicas = 0
					deployment.Status.ReadyReplicas = 0
					require.NoError(t, c.Status().Update(t.Context(), deployment))
				case "direct service":
					require.NoError(t, c.Delete(t.Context(), &corev1.Service{Name: green.GetServiceReadWriteName(), Namespace: green.Namespace}))
				case "terminating service":
					service := &corev1.Service{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: green.Namespace, Name: green.GetServiceReadWriteName()}, service))
					service.Finalizers = []string{"test/hold"}
					require.NoError(t, c.Update(t.Context(), service))
					require.NoError(t, c.Delete(t.Context(), service))
				case "terminating":
					current := green.DeepCopy()
					current.Finalizers = []string{"test/hold"}
					require.NoError(t, c.Update(t.Context(), current))
					require.NoError(t, c.Delete(t.Context(), current))
				case "deleted", "replaced":
					require.NoError(t, c.Delete(t.Context(), green))
					if change == "replaced" {
						replacement := green.DeepCopy()
						replacement.ResourceVersion = ""
						replacement.UID = "replacement-uid"
						require.NoError(t, c.Create(t.Context(), replacement))
					}
				case "spec drift":
					current := green.DeepCopy()
					current.Spec.ImageName = "postgres:19"
					require.NoError(t, c.Update(t.Context(), current))
				case "attempt ownership", "parent ownership":
					current := green.DeepCopy()
					if change == "attempt ownership" {
						current.Labels[blueGreenAttemptLabel] = "other-attempt"
					} else {
						current.OwnerReferences[0].UID = "other-parent"
					}
					require.NoError(t, c.Update(t.Context(), current))
				}
			}}
			status, err := p.PrepareCandidate(t.Context(), intent)
			require.Equal(t, 1, calls, "the mutation must occur after the initial Kubernetes readiness checks; early error: %v", err)
			if change == "none" {
				require.NoError(t, err)
				require.NotNil(t, status.Green.AvailableAt)
				require.NotNil(t, status.CandidateEndpoints)
				return
			}
			if change == "replaced" || change == "spec drift" || change == "attempt ownership" || change == "parent ownership" {
				require.ErrorIs(t, err, mvutypes.ErrCandidateInvalid)
			} else {
				require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending)
			}
			require.Nil(t, status.Green.AvailableAt, "stale green availability must not authorize switchover")
			require.Nil(t, status.CandidateEndpoints)
			if change == "standby status" {
				current := &cnpgv1.Cluster{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(green), current))
				current.Status = green.Status
				require.NoError(t, c.Update(t.Context(), current))
				intent.State[0].BlueGreen = status
				recovered, err := p.PrepareCandidate(t.Context(), intent)
				require.NoError(t, err)
				require.Equal(t, green.UID, recovered.Green.Ref.UID, "a temporary topology failure must reuse the candidate")
				require.NotNil(t, recovered.Green.AvailableAt)
			}
		})
	}
}

func TestCandidateReadinessRefreshesPublisherAfterReplicationWait(t *testing.T) {
	for _, change := range []string{"changed", "pending"} {
		t.Run(change, func(t *testing.T) {
			p, intent, green, _ := readyCandidateForRevalidation(t)
			source := new(cnpgv1.Cluster)
			require.NoError(t, p.client.Get(t.Context(), p.key, source))
			calls := 0
			p.verifier = changingCandidateVerifier{afterCatchUp: func() {
				calls++
				current := source.DeepCopy()
				if change == "changed" {
					reportTestPublisher(current, source.Name+"-2", 2)
				} else {
					current.Status.TargetPrimary = source.Name + "-2"
				}
				require.NoError(t, p.client.Update(t.Context(), current))
			}}
			status, err := p.PrepareCandidate(t.Context(), intent)
			require.Equal(t, 1, calls, "publisher changes must happen during replication verification")
			if change == "changed" {
				require.ErrorIs(t, err, mvutypes.ErrCandidateInvalid)
			} else {
				require.ErrorIs(t, err, mvutypes.ErrSourcePublisherPending)
			}
			require.Equal(t, green.UID, status.Green.Ref.UID)
			require.Nil(t, status.Green.AvailableAt)
			require.Nil(t, status.CandidateEndpoints)
			if change == "pending" {
				current := new(cnpgv1.Cluster)
				require.NoError(t, p.client.Get(t.Context(), p.key, current))
				current.Status = source.Status
				require.NoError(t, p.client.Update(t.Context(), current))
				p.verifier = changingCandidateVerifier{afterCatchUp: func() {}}
				intent.State[0].BlueGreen = status
				recovered, err := p.PrepareCandidate(t.Context(), intent)
				require.NoError(t, err)
				require.Equal(t, green.UID, recovered.Green.Ref.UID)
				require.NotNil(t, recovered.Green.AvailableAt)
				require.NotNil(t, recovered.CandidateEndpoints)
			}
		})
	}
}

func TestCandidateReadinessRevalidatesServiceRoutingAfterReplicationWait(t *testing.T) {
	for _, side := range []string{"rw", "r", "ro"} {
		for _, change := range []string{"missing", "terminating", "different cluster", "different role", "wrong port"} {
			t.Run(side+"/"+change, func(t *testing.T) {
				p, intent, green, _ := readyCandidateForRevalidation(t)
				key := client.ObjectKey{Namespace: green.Namespace, Name: green.Name + "-" + side}
				original := &corev1.Service{}
				require.NoError(t, p.client.Get(t.Context(), key, original))
				calls := 0
				p.verifier = changingCandidateVerifier{afterCatchUp: func() {
					calls++
					if calls > 1 {
						return
					}
					current := original.DeepCopy()
					switch change {
					case "missing":
						require.NoError(t, p.client.Delete(t.Context(), current))
					case "terminating":
						current.Finalizers = []string{"test/hold"}
						require.NoError(t, p.client.Update(t.Context(), current))
						require.NoError(t, p.client.Delete(t.Context(), current))
					case "different cluster":
						current.Spec.Selector["cnpg.io/cluster"] = "blue"
						require.NoError(t, p.client.Update(t.Context(), current))
					case "different role":
						for label := range current.Spec.Selector {
							if label != "cnpg.io/cluster" {
								current.Spec.Selector[label] = "wrong-role"
							}
						}
						require.NoError(t, p.client.Update(t.Context(), current))
					case "wrong port":
						current.Spec.Ports[0].TargetPort = intstr.FromInt32(5433)
						require.NoError(t, p.client.Update(t.Context(), current))
					}
				}}
				status, err := p.PrepareCandidate(t.Context(), intent)
				require.Equal(t, 1, calls, "the Service must change during replication verification; early error: %v", err)
				require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending)
				require.Nil(t, status.Green.AvailableAt)
				require.Nil(t, status.CandidateEndpoints)
				if change == "terminating" {
					return
				}

				if change == "missing" {
					original.ResourceVersion = ""
					original.UID = "recovered-service-uid"
					require.NoError(t, p.client.Create(t.Context(), original))
				} else {
					current := &corev1.Service{}
					require.NoError(t, p.client.Get(t.Context(), key, current))
					current.Spec = original.Spec
					require.NoError(t, p.client.Update(t.Context(), current))
				}
				intent.State[0].BlueGreen = status
				recovered, err := p.PrepareCandidate(t.Context(), intent)
				require.NoError(t, err)
				require.Equal(t, green.UID, recovered.Green.Ref.UID, "Service recovery must reuse the candidate")
				require.NotNil(t, recovered.Green.AvailableAt)
				require.NotNil(t, recovered.CandidateEndpoints)
			})
		}
	}
}

func TestCandidateReadinessUsesSharedEndpointTopology(t *testing.T) {
	for _, instances := range []int{1, 2} {
		for _, sides := range [][]cnpgv1.PoolerType{nil, {cnpgv1.PoolerTypeRW}, {cnpgv1.PoolerTypeRO}, {cnpgv1.PoolerTypeRW, cnpgv1.PoolerTypeRO}} {
			t.Run(fmt.Sprintf("instances=%d/poolers=%v", instances, sides), func(t *testing.T) {
				p, intent, green, _ := readyCandidateTopologyForRevalidation(t, instances, sides...)
				calls := 0
				p.verifier = changingCandidateVerifier{afterCatchUp: func() {
					calls++
					if instances == 1 {
						require.NoError(t, p.client.Delete(t.Context(), &corev1.Service{Name: green.GetServiceReadOnlyName(), Namespace: green.Namespace}))
						current := green.DeepCopy()
						current.Status.ReadService = ""
						require.NoError(t, p.client.Update(t.Context(), current))
					}
				}}
				status, err := p.PrepareCandidate(t.Context(), intent)
				require.Equal(t, 1, calls, "topology must be checked after replication verification; early error: %v", err)
				require.NoError(t, err, "a single instance does not require the optional read-only Service")
				require.NotNil(t, status.Green.AvailableAt)
				require.NotNil(t, status.CandidateEndpoints)
				data, uid, err := (&EndpointProofResolver{Reader: p.client}).ResolveGreen(t.Context(), p.cluster, status)
				require.NoError(t, err, "a prepared candidate must satisfy cutover's endpoint proof")
				require.Equal(t, green.UID, uid)
				require.Equal(t, instances > 1, data[pgconninfo.KeyClusterROEndpoint] != "")
				require.Equal(t, slices.Contains(sides, cnpgv1.PoolerTypeRW), data[pgconninfo.KeyPoolerRWEndpoint] != "")
				require.Equal(t, instances > 1 && slices.Contains(sides, cnpgv1.PoolerTypeRO), data[pgconninfo.KeyPoolerROEndpoint] != "")
			})
		}
	}
}

func TestCandidateReadinessRequiresReadServiceWithSingleInstance(t *testing.T) {
	p, intent, green, _ := readyCandidateTopologyForRevalidation(t, 1)
	p.verifier = changingCandidateVerifier{afterCatchUp: func() {
		require.NoError(t, p.client.Delete(t.Context(), &corev1.Service{Name: green.GetServiceReadName(), Namespace: green.Namespace}))
	}}
	status, err := p.PrepareCandidate(t.Context(), intent)
	require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending, "the read Service is required even when read-only routing is unavailable")
	require.Nil(t, status.Green.AvailableAt)
	require.Nil(t, status.CandidateEndpoints)
}

func TestCandidateReadinessRevalidatesPoolerServicePortAfterReplicationWait(t *testing.T) {
	for _, side := range []cnpgv1.PoolerType{cnpgv1.PoolerTypeRW, cnpgv1.PoolerTypeRO} {
		t.Run(string(side), func(t *testing.T) {
			p, intent, _, pooler := readyCandidateTopologyForRevalidation(t, 2, side)
			p.verifier = changingCandidateVerifier{afterCatchUp: func() {
				service := &corev1.Service{}
				require.NoError(t, p.client.Get(t.Context(), client.ObjectKeyFromObject(pooler), service))
				service.Spec.Ports[0].TargetPort = intstr.FromString("wrong-port")
				require.NoError(t, p.client.Update(t.Context(), service))
			}}
			status, err := p.PrepareCandidate(t.Context(), intent)
			require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending, "a ready Pooler Deployment cannot mask a misrouted Service port")
			require.Nil(t, status.Green.AvailableAt)
			require.Nil(t, status.CandidateEndpoints)
		})
	}
}

func TestCandidateReadinessRejectsChangedServiceStatusAfterReplicationWait(t *testing.T) {
	for _, side := range []string{"write", "read"} {
		t.Run(side, func(t *testing.T) {
			p, intent, green, _ := readyCandidateForRevalidation(t)
			p.verifier = changingCandidateVerifier{afterCatchUp: func() {
				current := green.DeepCopy()
				if side == "write" {
					current.Status.WriteService = "blue-rw"
				} else {
					current.Status.ReadService = "blue-r"
				}
				require.NoError(t, p.client.Update(t.Context(), current))
			}}
			status, err := p.PrepareCandidate(t.Context(), intent)
			require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowPending)
			require.Nil(t, status.Green.AvailableAt)
			require.Nil(t, status.CandidateEndpoints)
		})
	}
}

func readyCandidateForRevalidation(t *testing.T) (*BlueGreenCandidatePreparer, mvutypes.Intent, *cnpgv1.Cluster, *cnpgv1.Pooler) {
	t.Helper()
	return readyCandidateTopologyForRevalidation(t, 2, cnpgv1.PoolerTypeRW)
}

func readyCandidateTopologyForRevalidation(t *testing.T, instances int, sides ...cnpgv1.PoolerType) (*BlueGreenCandidatePreparer, mvutypes.Intent, *cnpgv1.Cluster, *cnpgv1.Pooler) {
	t.Helper()
	const attempt = "attempt-ready"
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	parent := &platformv1alpha1.PostgresCluster{Name: "orders", Namespace: "default", UID: "parent-uid"}
	parent.Status.ConnectionPoolerStatus = &platformv1alpha1.ConnectionPoolerStatus{
		Enabled: len(sides) > 0, ReadWriteEnabled: slices.Contains(sides, cnpgv1.PoolerTypeRW), ReadOnlyEnabled: slices.Contains(sides, cnpgv1.PoolerTypeRO),
	}
	owner := *metav1.NewControllerRef(parent, platformv1alpha1.GroupVersion.WithKind("PostgresCluster"))
	source := &cnpgv1.Cluster{Name: parent.Name, Namespace: parent.Namespace, UID: "source-uid",
		Spec:   cnpgv1.ClusterSpec{ImageName: "postgres:17", Instances: instances, SuperuserSecret: &cnpgv1.LocalObjectReference{Name: "blue-superuser"}},
		Status: cnpgv1.ClusterStatus{Certificates: cnpgv1.CertificatesStatus{ServerCASecret: "blue-ca"}},
	}
	reportTestPublisher(source, source.Name+"-1", 1)
	setLogicalSlotSynchronization(&source.Spec)
	db := &platformv1alpha1.PostgresDatabase{Name: "orders-db", Namespace: parent.Namespace, UID: "database-uid",
		Spec: platformv1alpha1.PostgresDatabaseSpec{ClusterRef: corev1.LocalObjectReference{Name: parent.Name}, Databases: []platformv1alpha1.DatabaseDefinition{{Name: "orders"}}}}
	secret := &corev1.Secret{Name: replicationSecretName(parent.Name, attempt), Namespace: parent.Namespace, Labels: map[string]string{blueGreenAttemptLabel: attempt}, OwnerReferences: []metav1.OwnerReference{owner},
		Data: map[string][]byte{replicationSecretUsernameKey: []byte(replicationRoleName(attempt)), replicationSecretPasswordKey: []byte("password")}}
	superuser := &corev1.Secret{Name: "blue-superuser", Namespace: parent.Namespace, Data: map[string][]byte{"password": []byte("password")}}
	ca := &corev1.Secret{Name: "blue-ca", Namespace: parent.Namespace, Data: map[string][]byte{"ca.crt": []byte("ca"), "ca.key": []byte("key")}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, source, db, secret, superuser, ca).Build()
	p := NewBlueGreenCandidatePreparer(c, client.ObjectKeyFromObject(parent), parent, BlueGreenCandidatePlan{TargetImage: "postgres:18", TargetInstances: instances, TargetStorage: new(resource.MustParse("10Gi"))})
	declarations, err := listManagedDatabases(t.Context(), c, p.key)
	require.NoError(t, err)
	baseline := &BlueGreenPreparer{client: c, key: p.key, cluster: parent, plan: BlueGreenPreflightPlan{TargetImage: p.plan.TargetImage}}
	green, err := p.buildCandidate(t.Context(), source, declarations, attempt)
	require.NoError(t, err)
	green.UID = "green-uid"
	green.Spec.Instances = instances
	green.Status = cnpgv1.ClusterStatus{Phase: cnpgv1.PhaseHealthy, CurrentPrimary: green.Name + "-1", Instances: instances, ReadyInstances: instances,
		WriteService: green.GetServiceReadWriteName(), ReadService: green.GetServiceReadName(), InstancesStatus: map[cnpgv1.PodStatus][]string{}}
	for i := range instances {
		green.Status.InstancesStatus[cnpgv1.PodHealthy] = append(green.Status.InstancesStatus[cnpgv1.PodHealthy], fmt.Sprintf("%s-%d", green.Name, i+1))
	}
	require.NoError(t, c.Create(t.Context(), green))
	for i := range instances {
		pod := &corev1.Pod{Name: fmt.Sprintf("%s-%d", green.Name, i+1), Namespace: green.Namespace, UID: types.UID(fmt.Sprintf("pod-%d", i)),
			Labels: map[string]string{"cnpg.io/cluster": green.Name}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(green, cnpgv1.SchemeGroupVersion.WithKind("Cluster"))},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: fmt.Sprintf("10.0.0.%d", i+1), Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
		require.NoError(t, c.Create(t.Context(), pod))
	}
	createCandidateDirectServices(t, c, green)
	subscription := p.buildCandidateSubscription(green.Name, "orders", subscriptionName(parent.Name, "orders"), attempt)
	subscription.Status.Applied = new(true)
	require.NoError(t, c.Create(t.Context(), subscription))
	var selectedPooler *cnpgv1.Pooler
	for _, side := range sides {
		sourcePooler := &cnpgv1.Pooler{Name: "blue-pooler-" + string(side), Namespace: parent.Namespace, OwnerReferences: []metav1.OwnerReference{owner},
			Spec: cnpgv1.PoolerSpec{Cluster: cnpgv1.LocalObjectReference{Name: source.Name}, Type: side}}
		require.NoError(t, c.Create(t.Context(), sourcePooler))
		pooler := p.buildCandidatePooler(sourcePooler, green.Name, candidatePoolerName(green.Name, string(side)), attempt)
		pooler.UID = types.UID(pooler.Name + "-uid")
		pooler.Status.Phase = cnpgv1.PoolerPhaseActive
		pooler.Status.Instances = 1
		require.NoError(t, c.Create(t.Context(), pooler))
		poolerOwner := []metav1.OwnerReference{*metav1.NewControllerRef(pooler, cnpgv1.SchemeGroupVersion.WithKind("Pooler"))}
		selector := map[string]string{cnpgutils.PgbouncerNameLabel: pooler.Name}
		require.NoError(t, c.Create(t.Context(), &corev1.Service{Name: pooler.Name, Namespace: pooler.Namespace, UID: types.UID(pooler.Name + "-service-uid"), OwnerReferences: poolerOwner,
			Spec: corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Name: "pgbouncer", Port: 5432, TargetPort: intstr.FromString("pgbouncer"), Protocol: corev1.ProtocolTCP}}}}))
		deployment := &appsv1.Deployment{Name: pooler.Name, Namespace: pooler.Namespace, UID: types.UID(pooler.Name + "-deployment-uid"), Generation: 1, OwnerReferences: poolerOwner,
			Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: selector}, Template: corev1.PodTemplateSpec{Labels: selector,
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pgbouncer", Ports: []corev1.ContainerPort{{Name: "pgbouncer", ContainerPort: 5432}}}}}}},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}}
		require.NoError(t, c.Create(t.Context(), deployment))
		if selectedPooler == nil || side == cnpgv1.PoolerTypeRW {
			selectedPooler = pooler
		}
	}
	fingerprint, err := baseline.configurationFingerprint(source, declarations)
	require.NoError(t, err)
	credentials, err := baseline.credentialFingerprints(t.Context(), source, declarations, secret.Name)
	require.NoError(t, err)
	status := &platformv1alpha1.PostgresBlueGreenUpgradeStatus{AttemptID: attempt, SubscriptionCreationAuthorized: new(true),
		SubscriptionPublisher: &platformv1alpha1.BlueGreenPublisherStatus{Primary: source.Status.CurrentPrimary, Timeline: source.Status.TimelineID},
		Blue:                  &platformv1alpha1.BlueGreenEnvironmentStatus{Ref: corev1.ObjectReference{Name: source.Name, Namespace: source.Namespace, UID: source.UID}},
		SourcePreparation:     &platformv1alpha1.BlueGreenSourcePreparationStatus{CompletedAt: new(metav1.Now())}, SourceConfigurationFingerprint: &fingerprint, CredentialFingerprints: credentials,
		DatabaseReplication: []platformv1alpha1.BlueGreenDatabaseReplicationStatus{{DatabaseName: "orders", SchemaImported: new(true)}}}
	intent := mvutypes.Intent{AttemptID: attempt, State: []platformv1alpha1.PostgresMajorUpgradeStatus{{BlueGreen: status}}}
	return p, intent, green, selectedPooler
}
