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

package resources_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/resources"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
)

func TestGetSplunkService(t *testing.T) {
	cr := &enterpriseApi.IndexerCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "stack1", Namespace: "test"},
	}

	service := resources.GetSplunkService(context.Background(), cr, &cr.Spec.CommonSplunkSpec, splcommon.SplunkIndexer, false)

	require.NotNil(t, service)
	assert.Equal(t, "test", service.Namespace)
	assert.Equal(t, splcommon.GetSplunkServiceName(splcommon.SplunkIndexer, "stack1", false), service.Name)
	assert.NotEmpty(t, service.Spec.Ports)
	assert.Equal(t, service.Spec.Selector, service.Labels)
}

func TestGetSplunkServiceForNoahIndexer(t *testing.T) {
	cr := &enterpriseApi.IndexerCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "stack1", Namespace: "test"},
		Spec: enterpriseApi.IndexerClusterSpec{
			NoahClusterRef: &corev1.LocalObjectReference{Name: "noah"},
		},
	}
	expectedSelector := resources.GetSplunkLabels(cr.Name, splcommon.SplunkIndexer, cr.Spec.NoahClusterRef.Name)

	regular := resources.GetSplunkService(t.Context(), cr, &cr.Spec.CommonSplunkSpec, splcommon.SplunkIndexer, false)
	headless := resources.GetSplunkService(t.Context(), cr, &cr.Spec.CommonSplunkSpec, splcommon.SplunkIndexer, true)

	assert.Equal(t, expectedSelector, regular.Spec.Selector)
	assert.False(t, regular.Spec.PublishNotReadyAddresses)
	assert.Equal(t, expectedSelector, headless.Spec.Selector)
	assert.True(t, headless.Spec.PublishNotReadyAddresses)
}

func TestGetStandaloneExtraEnv(t *testing.T) {
	cr := &enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{Name: "stack1", Namespace: "test"},
	}

	env := resources.GetStandaloneExtraEnv(cr, 2)

	require.Equal(t, []corev1.EnvVar{{
		Name:  "SPLUNK_STANDALONE_URL",
		Value: splutil.GetSplunkStatefulsetUrls("test", splcommon.SplunkStandalone, "stack1", 2, false),
	}}, env)
}

func TestGetClusterManagerExtraEnv(t *testing.T) {
	cr := &enterpriseApi.ClusterManager{
		ObjectMeta: metav1.ObjectMeta{Name: "stack1", Namespace: "test"},
	}

	env := resources.GetClusterManagerExtraEnv(cr)

	require.Equal(t, []corev1.EnvVar{{
		Name:  splcommon.ClusterManagerURL,
		Value: splcommon.GetSplunkServiceName(splcommon.SplunkClusterManager, cr.GetName(), false),
	}}, env)
}

func TestGetClusterMasterExtraEnv(t *testing.T) {
	cr := enterpriseApi.LicenseManager{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}
	got := resources.GetClusterMasterExtraEnv(&cr)
	want := []corev1.EnvVar{
		{
			Name:  splcommon.ClusterManagerURL,
			Value: splcommon.GetSplunkServiceName(splcommon.SplunkClusterMaster, cr.GetName(), false),
		},
	}
	result := splcommon.CompareEnvs(got, want)
	// if differ then CompareEnvs returns true
	if result == true {
		t.Errorf("getClusterMasterExtraEnv(\"%s\") = %s; want %s", splcommon.SplunkClusterManager, got, want)
	}
}

func TestGetSplunkDefaults(t *testing.T) {
	defaults := resources.GetSplunkDefaults("stack1", "test", splcommon.SplunkIndexer, "defaults_string")

	require.NotNil(t, defaults)
	assert.Equal(t, "test", defaults.Namespace)
	assert.Equal(t, "defaults_string", defaults.Data["default.yml"])
	assert.Equal(t, splutil.GetSplunkDefaultsName("stack1", splcommon.SplunkIndexer), defaults.Name)
}

func TestSetVolumeDefaults(t *testing.T) {
	mode := int32(644)
	spec := &enterpriseApi.CommonSplunkSpec{
		CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
			Volumes: []corev1.Volume{
				{Name: "secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "secret"}}},
				{Name: "configured-secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "secret", DefaultMode: &mode}}},
				{Name: "configmap", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
			},
		},
	}

	resources.SetVolumeDefaults(spec)

	require.NotNil(t, spec.Volumes[0].Secret.DefaultMode)
	assert.Equal(t, int32(corev1.SecretVolumeSourceDefaultMode), *spec.Volumes[0].Secret.DefaultMode)
	assert.Equal(t, mode, *spec.Volumes[1].Secret.DefaultMode)
	require.NotNil(t, spec.Volumes[2].ConfigMap.DefaultMode)
	assert.Equal(t, int32(corev1.ConfigMapVolumeSourceDefaultMode), *spec.Volumes[2].ConfigMap.DefaultMode)
}

func TestGetProbes(t *testing.T) {
	configured := &enterpriseApi.Probe{InitialDelaySeconds: 7, TimeoutSeconds: 8, PeriodSeconds: 9, FailureThreshold: 10}

	liveness := resources.GetLivenessProbe(configured, 11)
	assert.Equal(t, int32(7), liveness.InitialDelaySeconds)
	assert.Equal(t, int32(8), liveness.TimeoutSeconds)
	assert.Equal(t, int32(9), liveness.PeriodSeconds)
	assert.Equal(t, int32(10), liveness.FailureThreshold)

	readiness := resources.GetReadinessProbe(&enterpriseApi.Probe{}, 11)
	assert.Equal(t, int32(11), readiness.InitialDelaySeconds)

	startup := resources.GetStartupProbe(nil)
	require.NotNil(t, startup.Exec)
	assert.NotEmpty(t, startup.Exec.Command)

	probe := resources.GetProbe([]string{"check"}, 1, 2, 3)
	assert.Equal(t, []string{"check"}, probe.Exec.Command)
	assert.Equal(t, int32(1), probe.InitialDelaySeconds)
	assert.Equal(t, int32(2), probe.TimeoutSeconds)
	assert.Equal(t, int32(3), probe.PeriodSeconds)
}

func TestGetVolumeSourceMountFromConfigMapData(t *testing.T) {
	mode := int32(644)
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "defaults"}, Data: map[string]string{"z": "last", "a": "first"}}

	volumeSource := resources.GetVolumeSourceMountFromConfigMapData(configMap, &mode)

	require.NotNil(t, volumeSource.ConfigMap)
	assert.Equal(t, "defaults", volumeSource.ConfigMap.Name)
	require.Len(t, volumeSource.ConfigMap.Items, 2)
	assert.Equal(t, "a", volumeSource.ConfigMap.Items[0].Key)
	assert.Equal(t, "z", volumeSource.ConfigMap.Items[1].Key)
	assert.Equal(t, mode, *volumeSource.ConfigMap.Items[0].Mode)
}

func TestRemoveDuplicateEnvVars(t *testing.T) {
	got := resources.RemoveDuplicateEnvVars([]corev1.EnvVar{
		{Name: "A", Value: "first"},
		{Name: "B", Value: "value"},
		{Name: "A", Value: "second"},
	})

	assert.Equal(t, []corev1.EnvVar{{Name: "A", Value: "first"}, {Name: "B", Value: "value"}}, got)
}

func TestAddSinglePVCVolumesAdminManaged(t *testing.T) {
	cr := &enterpriseApi.Standalone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
			Annotations: map[string]string{
				"enterprise.splunk.com/admin-managed-pv": "true",
			},
		},
		Spec: enterpriseApi.StandaloneSpec{
			CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
				StorageLayout:             enterpriseApi.StorageLayoutSingle,
				SingleVolumeStorageConfig: &enterpriseApi.SingleVolumeStorageConfig{StorageClassName: new("fast")},
			},
		},
	}

	labels := resources.GetSplunkLabels(cr.Name, splcommon.SplunkStandalone, "")
	sts := &appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "splunk"}},
				},
			},
		},
	}
	require.NoError(t, resources.AddPVCVolumes(cr, &cr.Spec.CommonSplunkSpec, sts, labels, "splunk"))
	require.Len(t, sts.Spec.VolumeClaimTemplates, 1)

	claim := sts.Spec.VolumeClaimTemplates[0]
	assert.Equal(t, "pvc-splunk", claim.Name)
	assert.Equal(t, labels, claim.Labels)
	require.NotNil(t, claim.Spec.StorageClassName)
	assert.Equal(t, "fast", *claim.Spec.StorageClassName)
	require.NotNil(t, claim.Spec.Selector)
	assert.Equal(t, map[string]string{
		"app.kubernetes.io/name":     labels["app.kubernetes.io/name"],
		"app.kubernetes.io/instance": labels["app.kubernetes.io/instance"],
	}, claim.Spec.Selector.MatchLabels)
	assert.True(t, resource.MustParse("110Gi").Equal(claim.Spec.Resources.Requests[corev1.ResourceStorage]))
	require.Len(t, sts.Spec.Template.Spec.Containers[0].VolumeMounts, 2)

	cr.Spec.SingleVolumeStorageConfig.StorageClassName = nil
	defaultClassClaim, err := resources.GetSplunkVolumeClaims(cr, &cr.Spec.CommonSplunkSpec, labels, splcommon.SingleVolumeStorage, true)
	require.NoError(t, err)
	assert.Nil(t, defaultClassClaim.Spec.StorageClassName)
	assert.Equal(t, claim.Spec.Selector, defaultClassClaim.Spec.Selector)
}

func TestSinglePVCReturnsCapacityParseError(t *testing.T) {
	spec := &enterpriseApi.CommonSplunkSpec{
		StorageLayout:             enterpriseApi.StorageLayoutSingle,
		SingleVolumeStorageConfig: &enterpriseApi.SingleVolumeStorageConfig{StorageCapacity: new("invalid")},
	}
	_, err := resources.GetSplunkVolumeClaims(&enterpriseApi.Standalone{}, spec, nil, splcommon.SingleVolumeStorage, false)
	require.ErrorContains(t, err, "singleVolumeStorageConfig.storageCapacity")
}

func TestSetupInitContainerStorageMount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spec  enterpriseApi.CommonSplunkSpec
		mount corev1.VolumeMount
	}{
		{
			name: "persistent etc",
			spec: enterpriseApi.CommonSplunkSpec{},
			mount: corev1.VolumeMount{
				Name:      "pvc-etc",
				MountPath: "/opt/splk/etc",
			},
		},
		{
			name: "ephemeral etc",
			spec: enterpriseApi.CommonSplunkSpec{
				EtcVolumeStorageConfig: enterpriseApi.StorageClassSpec{
					EphemeralStorage: true,
				},
			},
			mount: corev1.VolumeMount{
				Name:      "mnt-splunk-etc",
				MountPath: "/opt/splk/etc",
			},
		},
		{
			name: "shared PVC",
			spec: enterpriseApi.CommonSplunkSpec{
				StorageLayout: enterpriseApi.StorageLayoutSingle,
			},
			mount: corev1.VolumeMount{
				Name:      "pvc-splunk",
				MountPath: "/opt/splk/etc",
				SubPath:   "etc",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var template corev1.PodTemplateSpec
			resources.SetupInitContainer(&template, "splunk/splunk", "IfNotPresent", "true", &tc.spec)
			require.Len(t, template.Spec.InitContainers, 1)
			init := template.Spec.InitContainers[0]
			require.Equal(t, []corev1.VolumeMount{tc.mount}, init.VolumeMounts)
			require.Equal(t, int64(41812), *init.SecurityContext.RunAsUser)
		})
	}
}
