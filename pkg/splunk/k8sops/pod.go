// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8sops

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/splunk/splunk-operator/pkg/logging"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
)

// PatchPodLabel sets one label using the observed Pod's resource version.
func PatchPodLabel(ctx context.Context, c splcommon.ControllerClient, pod *corev1.Pod, key, value string) error {
	if current, found := pod.Labels[key]; found && current == value {
		return nil
	}
	before := pod.DeepCopy()
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[key] = value
	return c.Patch(ctx, pod, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// SortPodSlices sorts required slices in a Pod spec
func SortPodSlices(ctx context.Context, current *corev1.PodSpec, name string) error {
	scopedLog := logging.FromContext(ctx).With("func", "SortPodSlices", "name", name)

	// Sort tolerations
	splcommon.SortSlice(current.Tolerations, splcommon.SortFieldKey)

	// Sort TopologySpreadConstraints
	splcommon.SortSlice(current.TopologySpreadConstraints, splcommon.SortFieldTopologyKey)

	// Sort volumes
	splcommon.SortSlice(current.Volumes, splcommon.SortFieldName)

	// Sort ImagePullSecrets
	splcommon.SortSlice(current.ImagePullSecrets, splcommon.SortFieldName)

	// Sort slices inside container specs
	for idx := range current.Containers {
		// Sort container ports
		splcommon.SortSlice(current.Containers[idx].Ports, splcommon.SortFieldContainerPort)

		// Sort VolumeMounts
		splcommon.SortSlice(current.Containers[idx].VolumeMounts, splcommon.SortFieldName)

		// Sort env variables
		splcommon.SortSlice(current.Containers[idx].Env, splcommon.SortFieldName)
	}
	scopedLog.InfoContext(ctx, "successfully sorted slices in statefulSet")

	return nil
}

// ResetSymbolicLinks restores the manager-apps SmartStore links after a bundle push.
func ResetSymbolicLinks(ctx context.Context, cr splcommon.MetaObject, replicas int32, podExecClient splutil.PodExecClientImpl) error {
	crKind := cr.GetObjectKind().GroupVersionKind().Kind
	logger := logging.FromContext(ctx).With("func", "ResetSymbolicLinks", "kind", crKind, "name", cr.GetName(), "namespace", cr.GetNamespace())

	instanceType, err := getClusterManagerInstanceType(crKind)
	if err != nil {
		return err
	}

	if err := runCommandOnClusterManagerPods(ctx, cr, instanceType, replicas, splcommon.SetSymbolicLinkClusterManager, podExecClient); err != nil {
		logger.ErrorContext(ctx, "unable to run command on splunk pod", "error", err)
		return err
	}
	logger.InfoContext(ctx, "reset symbolic links successfully")
	return nil
}

func getClusterManagerInstanceType(crKind string) (splcommon.InstanceType, error) {
	switch crKind {
	case "ClusterManager":
		return splcommon.SplunkClusterManager, nil
	case "ClusterMaster":
		return splcommon.SplunkClusterMaster, nil
	default:
		return "", fmt.Errorf("invalid CR kind to reset symbolic links")
	}
}

func runCommandOnClusterManagerPods(ctx context.Context, cr splcommon.MetaObject, instanceType splcommon.InstanceType, replicas int32, command string, podExecClient splutil.PodExecClientImpl) error {
	var err error
	var stdOut string

	streamOptions := splutil.NewStreamOptionsObject(command)
	for replicaIndex := int32(0); replicaIndex < replicas; replicaIndex++ {
		podName := splutil.GetSplunkStatefulsetPodName(instanceType, cr.GetName(), replicaIndex)
		podExecClient.SetTargetPodName(ctx, podName)

		splutil.ResetStringReader(streamOptions, command)

		stdOut, _, err = podExecClient.RunPodExecCommand(ctx, streamOptions, []string{"/bin/sh"})
		if err != nil {
			return fmt.Errorf("unable to run command %s. stdout: %s, err: %s", command, stdOut, err)
		}
	}
	return nil
}

// MergePodUpdates looks for material differences between a Pod's current
// config and a revised config. It merges material changes from revised to
// current. This enables us to minimize updates. It returns true if there
// are material differences between them, or false otherwise.
func MergePodUpdates(ctx context.Context, current *corev1.PodTemplateSpec, revised *corev1.PodTemplateSpec, name string) bool {
	result := MergePodSpecUpdates(ctx, &current.Spec, &revised.Spec, name)
	if MergePodMetaUpdates(ctx, &current.ObjectMeta, &revised.ObjectMeta, name) {
		result = true
	}
	return result
}

// MergePodMetaUpdates looks for material differences between a Pod's current
// meta data and a revised meta data. It merges material changes from revised to
// current. This enables us to minimize updates. It returns true if there
// are material differences between them, or false otherwise.
func MergePodMetaUpdates(ctx context.Context, current *metav1.ObjectMeta, revised *metav1.ObjectMeta, name string) bool {
	scopedLog := logging.FromContext(ctx).With("func", "MergePodMetaUpdates", "name", name)
	result := false

	// check Annotations
	if !reflect.DeepEqual(current.Annotations, revised.Annotations) {
		scopedLog.InfoContext(ctx, "container Annotations differ", "current", current.Annotations, "revised", revised.Annotations)
		current.Annotations = revised.Annotations
		result = true
	}

	// check Labels
	if !reflect.DeepEqual(current.Labels, revised.Labels) {
		scopedLog.InfoContext(ctx, "container Labels differ", "current", current.Labels, "revised", revised.Labels)
		current.Labels = revised.Labels
		result = true
	}

	return result
}

// MergePodSpecUpdates looks for material differences between a Pod's current
// desired spec and a revised spec. It merges material changes from revised to
// current. This enables us to minimize updates. It returns true if there
// are material differences between them, or false otherwise.
func MergePodSpecUpdates(ctx context.Context, current *corev1.PodSpec, revised *corev1.PodSpec, name string) bool {
	scopedLog := logging.FromContext(ctx).With("func", "MergePodUpdates", "name", name)
	result := false

	// check for changes in ServiceAccount
	if splcommon.CompareByMarshall(current.ServiceAccountName, revised.ServiceAccountName) {
		scopedLog.InfoContext(ctx, "pod service account differs",
			"current", current.ServiceAccountName,
			"revised", revised.ServiceAccountName)
		current.ServiceAccountName = revised.ServiceAccountName
		result = true
	}

	// check for changes in Affinity
	if splcommon.CompareByMarshall(current.Affinity, revised.Affinity) {
		scopedLog.InfoContext(ctx, "pod Affinity differs",
			"current", current.Affinity,
			"revised", revised.Affinity)
		current.Affinity = revised.Affinity
		result = true
	}

	// check for changes in Tolerations
	if splcommon.CompareTolerations(current.Tolerations, revised.Tolerations) {
		scopedLog.InfoContext(ctx, "pod Tolerations differs",
			"current", current.Tolerations,
			"revised", revised.Tolerations)
		current.Tolerations = revised.Tolerations
		result = true
	}

	// check for changes in TopologySpreadConstraint
	if splcommon.CompareTopologySpreadConstraints(current.TopologySpreadConstraints, revised.TopologySpreadConstraints) {
		scopedLog.InfoContext(ctx, "pod TopologySpreadConstraint differs",
			"current", current.TopologySpreadConstraints,
			"revised", revised.TopologySpreadConstraints)
		current.TopologySpreadConstraints = revised.TopologySpreadConstraints
		result = true
	}

	// check for changes in ImagePullSecrets
	if splcommon.CompareImagePullSecrets(current.ImagePullSecrets, revised.ImagePullSecrets) {
		scopedLog.InfoContext(ctx, "pod ImagePullSecrets differs",
			"current", current.ImagePullSecrets,
			"revised", revised.ImagePullSecrets)
		current.ImagePullSecrets = revised.ImagePullSecrets
		result = true
	}

	// check for changes in SchedulerName
	if current.SchedulerName != revised.SchedulerName {
		scopedLog.InfoContext(ctx, "pod SchedulerName differs",
			"current", current.SchedulerName,
			"revised", revised.SchedulerName)
		current.SchedulerName = revised.SchedulerName
		result = true
	}

	// check for changes in RuntimeClassName
	if splcommon.CompareByMarshall(current.RuntimeClassName, revised.RuntimeClassName) {
		scopedLog.InfoContext(ctx, "pod RuntimeClassName differs",
			"current", current.RuntimeClassName,
			"revised", revised.RuntimeClassName)
		current.RuntimeClassName = revised.RuntimeClassName
		result = true
	}

	// Check for changes in Volumes
	if splcommon.CompareVolumes(current.Volumes, revised.Volumes) {
		scopedLog.InfoContext(ctx, "pod Volumes differ",
			"current", current.Volumes,
			"revised", revised.Volumes)
		current.Volumes = revised.Volumes
		result = true
	}

	// Init-container order and complete specifications determine startup behavior.
	if !initContainersEqual(current.InitContainers, revised.InitContainers) {
		// Do not log specifications, which can contain credential environment values.
		scopedLog.InfoContext(ctx, "pod init containers differ")
		current.InitContainers = make([]corev1.Container, len(revised.InitContainers))
		for i := range revised.InitContainers {
			revised.InitContainers[i].DeepCopyInto(&current.InitContainers[i])
		}
		result = true
	}

	// check for changes in container images; assume that the ordering is same for pods with > 1 container
	if len(current.Containers) != len(revised.Containers) {
		scopedLog.InfoContext(ctx, "pod Container counts differ",
			"current", len(current.Containers),
			"revised", len(revised.Containers))
		current.Containers = revised.Containers
		result = true
	} else {
		for idx := range current.Containers {
			// check Image
			if current.Containers[idx].Image != revised.Containers[idx].Image {
				scopedLog.InfoContext(ctx, "pod Container Images differ",
					"current", current.Containers[idx].Image,
					"revised", revised.Containers[idx].Image)
				current.Containers[idx].Image = revised.Containers[idx].Image
				result = true
			}

			if !slices.Equal(current.Containers[idx].Command, revised.Containers[idx].Command) ||
				!slices.Equal(current.Containers[idx].Args, revised.Containers[idx].Args) {
				scopedLog.InfoContext(ctx, "pod Container command or arguments differ")
				current.Containers[idx].Command = revised.Containers[idx].Command
				current.Containers[idx].Args = revised.Containers[idx].Args
				result = true
			}

			// check Ports
			if splcommon.CompareContainerPorts(current.Containers[idx].Ports, revised.Containers[idx].Ports) {
				scopedLog.InfoContext(ctx, "pod Container Ports differ",
					"current", current.Containers[idx].Ports,
					"revised", revised.Containers[idx].Ports)
				current.Containers[idx].Ports = revised.Containers[idx].Ports
				result = true
			}

			// check VolumeMounts
			if splcommon.CompareVolumeMounts(current.Containers[idx].VolumeMounts, revised.Containers[idx].VolumeMounts) {
				scopedLog.InfoContext(ctx, "pod Container VolumeMounts differ",
					"current", current.Containers[idx].VolumeMounts,
					"revised", revised.Containers[idx].VolumeMounts)
				current.Containers[idx].VolumeMounts = revised.Containers[idx].VolumeMounts
				result = true
			}

			// check Resources
			if splcommon.CompareByMarshall(&current.Containers[idx].Resources, &revised.Containers[idx].Resources) {
				scopedLog.InfoContext(ctx, "pod Container Resources differ",
					"current", current.Containers[idx].Resources,
					"revised", revised.Containers[idx].Resources)
				current.Containers[idx].Resources = revised.Containers[idx].Resources
				result = true
			}

			// check Env
			if splcommon.CompareEnvs(current.Containers[idx].Env, revised.Containers[idx].Env) {
				scopedLog.InfoContext(ctx, "pod Container Envs differ",
					"current", current.Containers[idx].Env,
					"revised", revised.Containers[idx].Env)
				current.Containers[idx].Env = revised.Containers[idx].Env
				result = true
			}

			// check probes
			if hasProbeChanged(current.Containers[idx].LivenessProbe, revised.Containers[idx].LivenessProbe) {
				scopedLog.InfoContext(ctx, "pod Container Liveness Probe differ",
					"current", current.Containers[idx].LivenessProbe,
					"revised", revised.Containers[idx].LivenessProbe)
				current.Containers[idx].LivenessProbe = revised.Containers[idx].LivenessProbe
				result = true
			}

			if hasProbeChanged(current.Containers[idx].ReadinessProbe, revised.Containers[idx].ReadinessProbe) {
				scopedLog.InfoContext(ctx, "pod Container ReadinessProbe Probe differ",
					"current", current.Containers[idx].ReadinessProbe,
					"revised", revised.Containers[idx].ReadinessProbe)
				current.Containers[idx].ReadinessProbe = revised.Containers[idx].ReadinessProbe
				result = true
			}

			if hasProbeChanged(current.Containers[idx].StartupProbe, revised.Containers[idx].StartupProbe) {
				scopedLog.InfoContext(ctx, "pod Container StartupProbe Probe differ",
					"current", current.Containers[idx].StartupProbe,
					"revised", revised.Containers[idx].StartupProbe)
				current.Containers[idx].StartupProbe = revised.Containers[idx].StartupProbe
				result = true
			}
		}
	}

	return result
}
