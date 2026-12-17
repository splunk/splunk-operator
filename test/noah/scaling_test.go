// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noah

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	noahclient "github.com/splunk/splunk-operator/pkg/splunk/client/noah"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	"github.com/splunk/splunk-operator/test/testenv"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Noah scaling", Serial,
	Label("tier:noah-e2e", "sva:c3", "cloud:kraken", "variant:noah", "feature:noah", "feature:scaling", "scenario:scaling"),
	func() {
		It("adds and removes one peer without restarting existing Pods", NodeTimeout(testenv.MediumLongTimeout), func(ctx SpecContext) {
			topology := waitForC3Ready(ctx)
			idxc := getIndexerCluster(ctx)
			Expect(idxc.Status.Lifecycle).To(BeNil(), "start scaling only when no lifecycle is active")
			original := idxc.Spec.Replicas
			Expect(original).To(BeNumerically(">", 0))
			noah := newNoahClient(ctx)
			waitForMembership(ctx, noah, topology.IndexerPods)

			// Mutations use uncached reads so cleanup sees even an immediately failed scale-up.
			kubeClient := uncachedClient()
			statefulSet := &appsv1.StatefulSet{}
			Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace,
				Name: splutil.GetSplunkStatefulsetName(splcommon.SplunkIndexer, clusterName)}, statefulSet)).To(Succeed())
			addedPodKey := client.ObjectKey{Namespace: operatorNamespace,
				Name: splutil.GetSplunkStatefulsetPodName(splcommon.SplunkIndexer, clusterName, original)}
			Expect(apierrors.IsNotFound(kubeClient.Get(ctx, addedPodKey, &corev1.Pod{}))).To(BeTrue(), "extra ordinal must not already exist")
			for _, template := range statefulSet.Spec.VolumeClaimTemplates {
				key := client.ObjectKey{Namespace: operatorNamespace, Name: template.Name + "-" + addedPodKey.Name}
				Expect(apierrors.IsNotFound(kubeClient.Get(ctx, key, &corev1.PersistentVolumeClaim{}))).To(BeTrue(), "refuse to consume pre-existing PVC %s", key)
			}
			sourceUIDs := make(map[string]types.UID, len(topology.IndexerPods))
			for _, name := range topology.IndexerPods {
				pod := &corev1.Pod{}
				Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: name}, pod)).To(Succeed())
				sourceUIDs[name] = pod.UID
			}

			DeferCleanup(func(cleanupCtx SpecContext) {
				Expect(setIndexerReplicas(cleanupCtx, kubeClient, client.ObjectKeyFromObject(idxc), idxc.UID, original+1, original)).To(Succeed())
				waitForScaledC3(cleanupCtx, noah, original)
			}, NodeTimeout(testenv.MediumTimeout))

			By(fmt.Sprintf("scaling from %d to %d indexers", original, original+1))
			Expect(setIndexerReplicas(ctx, kubeClient, client.ObjectKeyFromObject(idxc), idxc.UID, original, original+1)).To(Succeed())
			waitForScaledC3(ctx, noah, original+1)
			verifyPodUIDs(ctx, kubeClient, sourceUIDs)
			addedPod := &corev1.Pod{}
			Expect(kubeClient.Get(ctx, addedPodKey, addedPod)).To(Succeed())
			removedPeerID := indexerPeerID(addedPod)

			By(fmt.Sprintf("scaling back to %d indexers", original))
			Expect(setIndexerReplicas(ctx, kubeClient, client.ObjectKeyFromObject(idxc), idxc.UID, original+1, original)).To(Succeed())
			waitForScaledC3(ctx, noah, original)
			verifyPodUIDs(ctx, kubeClient, sourceUIDs)
			removed := []client.Object{addedPod.DeepCopy()}
			for _, template := range statefulSet.Spec.VolumeClaimTemplates {
				removed = append(removed, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
					Namespace: operatorNamespace, Name: template.Name + "-" + addedPod.Name,
				}})
			}
			// Noah's peer list is eventually consistent, so poll the removed peer with
			// its Pod and PVCs rather than reading it once.
			Eventually(func() error {
				for _, object := range removed {
					key := client.ObjectKeyFromObject(object)
					err := kubeClient.Get(ctx, key, object)
					if err == nil {
						return fmt.Errorf("removed resource %s still exists", key)
					}
					if !apierrors.IsNotFound(err) {
						return err
					}
				}
				peers, err := noah.ListPeers(ctx)
				stopOnTerminalNoahError(err, "Noah rejected the removed-peer observation")
				if err != nil {
					return err
				}
				return verifyRemovedPeer(peers, removedPeerID)
			}).WithContext(ctx).WithTimeout(testenv.ShortTimeout).
				WithPolling(testenv.PollInterval).Should(Succeed())
		})
	})

var _ = Describe("Noah SearchHeadCluster lifecycle", Serial,
	Label("tier:noah-e2e", "sva:c3", "cloud:kraken", "variant:noah", "feature:noah", "feature:shc", "feature:scaling"),
	func() {
		It("reuses the retained PVC and rejoins after a 4-to-3-to-4 scale", NodeTimeout(testenv.MediumLongTimeout), func(ctx SpecContext) {
			waitForC3Ready(ctx)
			shc := getSearchHeadCluster(ctx)
			originalReplicas := shc.Spec.Replicas
			if originalReplicas > 4 {
				Skip(fmt.Sprintf("4-to-3-to-4 SHC lifecycle test requires a baseline of four replicas or fewer; found %d", originalReplicas))
			}
			shcKey := client.ObjectKeyFromObject(shc)
			shcUID := shc.UID
			kubeClient := uncachedClient()
			statefulSetName := splutil.GetSplunkStatefulsetName(splcommon.SplunkSearchHead, clusterName)
			statefulSet := &appsv1.StatefulSet{}
			Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: statefulSetName}, statefulSet)).To(Succeed())

			DeferCleanup(func(cleanupCtx SpecContext) {
				current := getSearchHeadCluster(cleanupCtx)
				if current.Spec.Replicas != originalReplicas {
					Expect(setSearchHeadReplicas(cleanupCtx, kubeClient, shcKey, shcUID, current.Spec.Replicas, originalReplicas)).To(Succeed())
					waitForSearchHeadScaleComplete(cleanupCtx, originalReplicas)
				}
			}, NodeTimeout(testenv.MediumTimeout))

			// Establish an exact four-member starting point, independent of the
			// deployment's configured baseline, then exercise ordinal 3 removal and
			// re-addition. The original replica count is restored by DeferCleanup.
			if originalReplicas != 4 {
				Expect(setSearchHeadReplicas(ctx, kubeClient, shcKey, shcUID, originalReplicas, 4)).To(Succeed())
				waitForSearchHeadScaleComplete(ctx, 4)
			}

			shc = getSearchHeadCluster(ctx)
			statefulSet = &appsv1.StatefulSet{}
			Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: statefulSetName}, statefulSet)).To(Succeed())
			Expect(statefulSet.Spec.Replicas).NotTo(BeNil())
			Expect(*statefulSet.Spec.Replicas).To(Equal(int32(4)))
			targetPodName := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, clusterName, 3)
			targetPod := &corev1.Pod{}
			Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: targetPodName}, targetPod)).To(Succeed())
			originalTargetPodUID := targetPod.UID
			retainedPVCs := make([]*corev1.PersistentVolumeClaim, 0, len(statefulSet.Spec.VolumeClaimTemplates))
			for _, template := range statefulSet.Spec.VolumeClaimTemplates {
				pvc := &corev1.PersistentVolumeClaim{}
				key := client.ObjectKey{Namespace: operatorNamespace, Name: template.Name + "-" + targetPodName}
				Expect(kubeClient.Get(ctx, key, pvc)).To(Succeed(), "expected ordinal 3 PVC %s to exist before scale-in", key)
				retainedPVCs = append(retainedPVCs, pvc.DeepCopy())
			}

			// A captain-created saved search is a config-sync marker: after re-add,
			// running it locally on ordinal 3 proves the replicated configuration is
			// present as well as proving that the rejoined member can execute searches.
			captainLabel := shc.Status.Captain
			Expect(captainLabel).NotTo(BeEmpty(), "expected a current SHC captain before scale-in")
			captainPod := shcLifecycleCaptainPod(captainLabel, shc.Status.Members)
			Expect(captainPod).NotTo(BeEmpty(), "expected the current SHC captain to match a member Pod")
			marker := "shclifecycle" + testenv.RandomDNSName(10)
			savedSearchName := marker
			createSHCLifecycleSavedSearch(ctx, captainPod, savedSearchName, marker)
			syncWitnessPod := splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, clusterName, 0)
			if syncWitnessPod == targetPodName {
				syncWitnessPod = splutil.GetSplunkStatefulsetPodName(splcommon.SplunkSearchHead, clusterName, 1)
			}
			DeferCleanup(func(cleanupCtx SpecContext) {
				deleteSHCLifecycleSavedSearch(cleanupCtx, syncWitnessPod, savedSearchName)
			}, NodeTimeout(testenv.ShortTimeout))
			// Confirm the marker reached a surviving member before ordinal 3 is
			// removed. This makes the post-rejoin check exercise configuration sync
			// from the remaining cluster, not just local state on the removed Pod.
			waitForSHCLifecycleSearch(ctx, syncWitnessPod, savedSearchName, marker)

			By("scaling the Noah SHC from four members to three")
			Expect(setSearchHeadReplicas(ctx, kubeClient, shcKey, shcUID, 4, 3)).To(Succeed())
			waitForSearchHeadScaleComplete(ctx, 3)
			Eventually(func() error {
				pod := &corev1.Pod{}
				err := kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: targetPodName}, pod)
				if err == nil {
					return fmt.Errorf("scaled-in Pod %s still exists", targetPodName)
				}
				if !apierrors.IsNotFound(err) {
					return err
				}
				for _, oldPVC := range retainedPVCs {
					currentPVC := &corev1.PersistentVolumeClaim{}
					if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(oldPVC), currentPVC); err != nil {
						return fmt.Errorf("retained PVC %s was not preserved: %w", oldPVC.Name, err)
					}
					if currentPVC.UID != oldPVC.UID {
						return fmt.Errorf("retained PVC %s changed UID from %s to %s", oldPVC.Name, oldPVC.UID, currentPVC.UID)
					}
				}
				return nil
			}).WithContext(ctx).WithTimeout(testenv.ShortTimeout).WithPolling(testenv.PollInterval).Should(Succeed())

			By("scaling the Noah SHC back to four members using the retained PVC")
			Expect(setSearchHeadReplicas(ctx, kubeClient, shcKey, shcUID, 3, 4)).To(Succeed())
			rejoinedPod := &corev1.Pod{}
			Eventually(func() error {
				if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: targetPodName}, rejoinedPod); err != nil {
					return err
				}
				if rejoinedPod.Status.Phase != corev1.PodRunning {
					return fmt.Errorf("re-created Pod %s is in phase %s", targetPodName, rejoinedPod.Status.Phase)
				}
				return nil
			}).WithContext(ctx).WithTimeout(readyTimeout).WithPolling(testenv.PollInterval).Should(Succeed())
			Expect(rejoinedPod.UID).NotTo(Equal(originalTargetPodUID), "ordinal 3 must be recreated")
			for _, oldPVC := range retainedPVCs {
				currentPVC := &corev1.PersistentVolumeClaim{}
				Expect(kubeClient.Get(ctx, client.ObjectKeyFromObject(oldPVC), currentPVC)).To(Succeed())
				Expect(currentPVC.UID).To(Equal(oldPVC.UID), "scale-out must reuse the same PVC %s", oldPVC.Name)
			}

			By("waiting for ordinal 3 to register and become a ready SHC member")
			Eventually(func() error {
				current := getSearchHeadCluster(ctx)
				if current.Status.Lifecycle != nil {
					return fmt.Errorf("SHC lifecycle is still active: %s/%s", current.Status.Lifecycle.Kind, current.Status.Lifecycle.Checkpoint)
				}
				if len(current.Status.Members) != 4 {
					return fmt.Errorf("expected four SHC members in status, got %d", len(current.Status.Members))
				}
				member := current.Status.Members[3]
				if member.Name != targetPodName || !member.Registered || member.Status != "Up" || member.CurrentOperation != "" {
					return fmt.Errorf("ordinal 3 has not rejoined: %+v", member)
				}
				return nil
			}).WithContext(ctx).WithTimeout(readyTimeout).WithPolling(testenv.PollInterval).Should(Succeed())

			// Search directly against the rejoined Pod, bypassing the client-facing
			// Service. The test only considers the lifecycle successful after both
			// replicated configuration and a real search work on the restored member.
			By("verifying replicated configuration and search execution on ordinal 3 before declaring the test complete")
			waitForSHCLifecycleSearch(ctx, targetPodName, savedSearchName, marker)
			By("restoring normal SHC readiness only after the rejoined member passes registration, config-sync, and search checks")
			waitForSearchHeadScaleComplete(ctx, 4)
		})
	})

func getSearchHeadCluster(ctx context.Context) *enterpriseApi.SearchHeadCluster {
	GinkgoHelper()
	shc := &enterpriseApi.SearchHeadCluster{}
	Expect(uncachedClient().Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: clusterName}, shc)).To(Succeed())
	return shc
}

func waitForSearchHeadScaleComplete(ctx context.Context, replicas int32) {
	GinkgoHelper()
	Eventually(func() error {
		if _, err := inspectC3Ready(ctx, uncachedClient(), operatorNamespace, clusterName, operatorName, noahDeployment); err != nil {
			if isTerminalReadinessError(err) {
				StopTrying("Noah C3 reported a terminal readiness condition").Wrap(err).Now()
			}
			return err
		}
		shc := &enterpriseApi.SearchHeadCluster{}
		if err := uncachedClient().Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: clusterName}, shc); err != nil {
			return err
		}
		if shc.Spec.Replicas != replicas || shc.Status.ReadyReplicas != replicas || int32(len(shc.Status.Members)) != replicas || shc.Status.Lifecycle != nil {
			return fmt.Errorf("waiting for SHC scale completion at %d replicas: spec=%d ready=%d members=%d lifecycle=%+v",
				replicas, shc.Spec.Replicas, shc.Status.ReadyReplicas, len(shc.Status.Members), shc.Status.Lifecycle)
		}
		statefulSet := &appsv1.StatefulSet{}
		if err := uncachedClient().Get(ctx, client.ObjectKey{Namespace: operatorNamespace,
			Name: splutil.GetSplunkStatefulsetName(splcommon.SplunkSearchHead, clusterName)}, statefulSet); err != nil {
			return err
		}
		if statefulSet.Spec.Replicas == nil || *statefulSet.Spec.Replicas != replicas ||
			statefulSet.Status.ObservedGeneration != statefulSet.Generation ||
			statefulSet.Status.Replicas != replicas || statefulSet.Status.ReadyReplicas != replicas {
			return fmt.Errorf("waiting for SHC StatefulSet at %d replicas: spec=%v replicas=%d ready=%d observedGeneration=%d/%d",
				replicas, statefulSet.Spec.Replicas, statefulSet.Status.Replicas, statefulSet.Status.ReadyReplicas,
				statefulSet.Status.ObservedGeneration, statefulSet.Generation)
		}
		return nil
	}).WithContext(ctx).WithTimeout(readyTimeout).WithPolling(testenv.PollInterval).Should(Succeed())
}

func waitForSHCLifecycleSearch(ctx context.Context, podName, savedSearchName, marker string) {
	GinkgoHelper()
	search := fmt.Sprintf("savedsearch %s | table shc_lifecycle_marker", savedSearchName)
	Eventually(func() error {
		response, err := testenv.PerformSearchSync(ctx, deployment, podName, search)
		if err != nil {
			return err
		}
		rows, err := testenv.ParseSearchExportResults[struct {
			Marker string `json:"shc_lifecycle_marker"`
		}](response)
		if err != nil {
			var fatalErr *testenv.SearchExportFatalError
			if errors.As(err, &fatalErr) {
				StopTrying("Splunk rejected the SHC lifecycle saved search").Wrap(err).Now()
			}
			return err
		}
		for _, row := range rows {
			if row.Marker == marker {
				return nil
			}
		}
		return fmt.Errorf("saved search %s has not synced or returned marker %s on %s", savedSearchName, marker, podName)
	}).WithContext(ctx).WithTimeout(readyTimeout).WithPolling(testenv.PollInterval).Should(Succeed())
}

func setSearchHeadReplicas(ctx context.Context, kubeClient client.Client, key client.ObjectKey, uid types.UID, from, to int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		shc := &enterpriseApi.SearchHeadCluster{}
		if err := kubeClient.Get(ctx, key, shc); err != nil {
			return err
		}
		if shc.UID != uid || shc.DeletionTimestamp != nil {
			return fmt.Errorf("SearchHeadCluster %s was replaced or is being deleted", key)
		}
		if shc.Spec.Replicas == to {
			return nil
		}
		if shc.Spec.Replicas != from {
			return fmt.Errorf("SearchHeadCluster %s replicas changed externally to %d", key, shc.Spec.Replicas)
		}
		before := shc.DeepCopy()
		shc.Spec.Replicas = to
		return kubeClient.Patch(ctx, shc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

func createSHCLifecycleSavedSearch(ctx context.Context, podName, name, marker string) {
	GinkgoHelper()
	search := fmt.Sprintf("| makeresults | eval shc_lifecycle_marker=\"%s\"", marker)
	stdin := fmt.Sprintf("curl -ks --fail -u admin:$(cat /mnt/splunk-secrets/password) --data-urlencode 'name=%s' --data-urlencode 'search=%s' https://localhost:8089/servicesNS/nobody/search/saved/searches", name, search)
	_, stderr, err := deployment.PodExecCommand(ctx, podName, []string{"/bin/sh"}, stdin, false)
	Expect(err).NotTo(HaveOccurred(), "failed to create SHC config-sync marker saved search: %s", stderr)
}

func shcLifecycleCaptainPod(captain string, members []enterpriseApi.SearchHeadClusterMemberStatus) string {
	for _, member := range members {
		if captain == member.Name || strings.HasPrefix(captain, member.Name+".") {
			return member.Name
		}
	}
	return ""
}

func deleteSHCLifecycleSavedSearch(ctx context.Context, podName, name string) {
	GinkgoHelper()
	endpoint := "https://localhost:8089/servicesNS/nobody/search/saved/searches/" + url.PathEscape(name)
	stdin := fmt.Sprintf("curl -ks --fail -u admin:$(cat /mnt/splunk-secrets/password) -X DELETE '%s'", endpoint)
	_, stderr, err := deployment.PodExecCommand(ctx, podName, []string{"/bin/sh"}, stdin, false)
	if err != nil && !strings.Contains(stderr, "404") {
		Fail(fmt.Sprintf("failed to delete SHC config-sync marker saved search %s: %s: %v", name, stderr, err))
	}
}

// Patch only replicas, refusing to overwrite another user's scaling or a recreated CR.
func setIndexerReplicas(ctx context.Context, kubeClient client.Client, key client.ObjectKey, uid types.UID, from, to int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		idxc := &enterpriseApi.IndexerCluster{}
		if err := kubeClient.Get(ctx, key, idxc); err != nil {
			return err
		}
		if idxc.UID != uid || idxc.DeletionTimestamp != nil {
			return fmt.Errorf("IndexerCluster %s was replaced or is being deleted", key)
		}
		if idxc.Spec.Replicas == to {
			return nil
		}
		if idxc.Spec.Replicas != from {
			return fmt.Errorf("IndexerCluster %s replicas changed externally to %d", key, idxc.Spec.Replicas)
		}
		before := idxc.DeepCopy()
		idxc.Spec.Replicas = to
		return kubeClient.Patch(ctx, idxc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

func waitForScaledC3(ctx context.Context, noah *noahclient.Client, replicas int32) {
	GinkgoHelper()
	Eventually(func() error {
		topology, err := inspectC3Ready(ctx, testcaseEnvInstance.GetKubeClient(), operatorNamespace, clusterName, operatorName, noahDeployment)
		if isTerminalReadinessError(err) {
			StopTrying("Noah C3 reported a terminal readiness condition").Wrap(err).Now()
		}
		if err != nil {
			return err
		}
		idxc := &enterpriseApi.IndexerCluster{}
		if err := testcaseEnvInstance.GetKubeClient().Get(ctx,
			client.ObjectKey{Namespace: operatorNamespace, Name: clusterName}, idxc); err != nil {
			return err
		}
		if idxc.Spec.Replicas != replicas || idxc.Status.Lifecycle != nil {
			lifecycle := "none"
			if active := idxc.Status.Lifecycle; active != nil {
				lifecycle = fmt.Sprintf("%s/%s", active.Kind, active.Checkpoint)
			}
			return fmt.Errorf("waiting for %d replicas with no active lifecycle: spec replicas=%d, lifecycle=%s",
				replicas, idxc.Spec.Replicas, lifecycle)
		}
		statefulSet := &appsv1.StatefulSet{}
		if err := testcaseEnvInstance.GetKubeClient().Get(ctx, client.ObjectKey{Namespace: operatorNamespace,
			Name: splutil.GetSplunkStatefulsetName(splcommon.SplunkIndexer, clusterName)}, statefulSet); err != nil {
			return err
		}
		if statefulSet.Spec.Replicas == nil || *statefulSet.Spec.Replicas != replicas ||
			statefulSet.Status.ObservedGeneration != statefulSet.Generation ||
			statefulSet.Status.Replicas != replicas || statefulSet.Status.ReadyReplicas != replicas {
			specReplicas := "unset"
			if statefulSet.Spec.Replicas != nil {
				specReplicas = fmt.Sprint(*statefulSet.Spec.Replicas)
			}
			return fmt.Errorf("waiting for the indexer StatefulSet to converge at %d replicas: spec=%s status=%d ready=%d observedGeneration=%d/%d",
				replicas, specReplicas, statefulSet.Status.Replicas, statefulSet.Status.ReadyReplicas,
				statefulSet.Status.ObservedGeneration, statefulSet.Generation)
		}
		if len(topology.IndexerPods) != int(replicas) {
			return fmt.Errorf("expected %d indexer Pods, observed %d", replicas, len(topology.IndexerPods))
		}
		err = inspectMembership(ctx, noah, topology.IndexerPods)
		stopOnTerminalNoahError(err, "Noah rejected the scaled membership observation")
		return err
	}).WithContext(ctx).WithTimeout(readyTimeout).
		WithPolling(testenv.PollInterval).Should(Succeed())
}

func verifyPodUIDs(ctx context.Context, kubeClient client.Client, expected map[string]types.UID) {
	GinkgoHelper()
	for name, uid := range expected {
		pod := &corev1.Pod{}
		Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: name}, pod)).To(Succeed())
		Expect(pod.UID).To(Equal(uid), "scaling must not restart existing Pod %s", name)
	}
}

func verifyRemovedPeer(peers []noahclient.Peer, id string) error {
	for _, peer := range peers {
		if peer.ID == id && peer.Status != noahclient.PeerStatusDown {
			return fmt.Errorf("removed peer %s still reports %q", id, peer.Status)
		}
	}
	return nil
}

func TestNoahSetIndexerReplicas(t *testing.T) {
	idxc := &enterpriseApi.IndexerCluster{}
	idxc.Name, idxc.Namespace, idxc.UID = "c3", "test", "original"
	idxc.Spec.Replicas = 2
	idxc.Spec.Image = "unchanged-image"
	scheme := runtime.NewScheme()
	assert.NoError(t, enterpriseApi.AddToScheme(scheme))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(idxc).Build()
	key := client.ObjectKeyFromObject(idxc)
	ctx := t.Context()
	assert.NoError(t, setIndexerReplicas(ctx, kubeClient, key, idxc.UID, 2, 3))
	assert.NoError(t, setIndexerReplicas(ctx, kubeClient, key, idxc.UID, 2, 3), "idempotent retry")
	assert.NoError(t, kubeClient.Get(ctx, key, idxc))
	assert.Equal(t, int32(3), idxc.Spec.Replicas)
	assert.Equal(t, "unchanged-image", idxc.Spec.Image)
	assert.ErrorContains(t, setIndexerReplicas(ctx, kubeClient, key, "replacement", 3, 2), "replaced")
	assert.ErrorContains(t, setIndexerReplicas(ctx, kubeClient, key, idxc.UID, 4, 2), "externally")
	assert.NoError(t, setIndexerReplicas(ctx, kubeClient, key, idxc.UID, 3, 2), "restore original replicas")
}

func TestNoahSetIndexerReplicasRetriesConflict(t *testing.T) {
	idxc := &enterpriseApi.IndexerCluster{}
	idxc.Name, idxc.Namespace, idxc.UID = "c3", "test", "original"
	idxc.Spec.Replicas = 2
	idxc.Spec.Image = "unchanged-image"
	scheme := runtime.NewScheme()
	assert.NoError(t, enterpriseApi.AddToScheme(scheme))
	patches := 0
	// Another writer changes an unrelated field between the read and the first
	// patch, so the optimistic lock rejects that patch and the retry must keep
	// the concurrent change.
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(idxc).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
			patch client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				concurrent := &enterpriseApi.IndexerCluster{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), concurrent); err != nil {
					return err
				}
				concurrent.Labels = map[string]string{"concurrent": "edit"}
				if err := c.Update(ctx, concurrent); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	key := client.ObjectKeyFromObject(idxc)
	ctx := t.Context()

	assert.NoError(t, setIndexerReplicas(ctx, kubeClient, key, idxc.UID, 2, 3))
	assert.Equal(t, 2, patches, "the conflicting patch must be retried once")
	assert.NoError(t, kubeClient.Get(ctx, key, idxc))
	assert.Equal(t, int32(3), idxc.Spec.Replicas)
	assert.Equal(t, "edit", idxc.Labels["concurrent"], "the retry must not overwrite the concurrent change")
	assert.Equal(t, "unchanged-image", idxc.Spec.Image)
}

func TestNoahSetIndexerReplicasRefusesDeletingCR(t *testing.T) {
	idxc := &enterpriseApi.IndexerCluster{}
	idxc.Name, idxc.Namespace, idxc.UID = "c3", "test", "original"
	idxc.Spec.Replicas = 2
	// The fake client accepts a deletion timestamp only on an object that has a finalizer.
	idxc.Finalizers = []string{"enterprise.splunk.com/delete-pvc"}
	idxc.DeletionTimestamp = &metav1.Time{Time: time.Unix(100, 0)}
	scheme := runtime.NewScheme()
	assert.NoError(t, enterpriseApi.AddToScheme(scheme))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(idxc).Build()
	key := client.ObjectKeyFromObject(idxc)
	ctx := t.Context()

	assert.ErrorContains(t, setIndexerReplicas(ctx, kubeClient, key, idxc.UID, 2, 3), "being deleted")
	assert.NoError(t, kubeClient.Get(ctx, key, idxc))
	assert.Equal(t, int32(2), idxc.Spec.Replicas, "a deleting CR must not be scaled")
}

func TestNoahVerifyRemovedPeer(t *testing.T) {
	assert.NoError(t, verifyRemovedPeer(nil, "removed"))
	assert.NoError(t, verifyRemovedPeer([]noahclient.Peer{{ID: "other", Status: noahclient.PeerStatusUp}}, "removed"))
	assert.NoError(t, verifyRemovedPeer([]noahclient.Peer{{ID: "removed", Status: noahclient.PeerStatusDown}}, "removed"))
	assert.Error(t, verifyRemovedPeer([]noahclient.Peer{{ID: "removed", Status: noahclient.PeerStatusUp}}, "removed"))
	assert.Error(t, verifyRemovedPeer([]noahclient.Peer{{ID: "removed", Status: noahclient.PeerStatusDown},
		{ID: "removed", Status: noahclient.PeerStatusUp}}, "removed"))
}
