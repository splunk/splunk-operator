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

package resources

import (
	"strconv"
	"strings"
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestWithLegacyKVStoreDefaultRoles(t *testing.T) {
	for _, tc := range []struct {
		role splcommon.InstanceType
		want bool
	}{
		{splcommon.SplunkStandalone, true},
		{splcommon.SplunkIndexer, true},
		{splcommon.SplunkSearchHead, true},
		{splcommon.SplunkClusterManager, true},
		{splcommon.SplunkClusterMaster, true},
		{splcommon.SplunkLicenseManager, true},
		{splcommon.SplunkLicenseMaster, true},
		{splcommon.SplunkMonitoringConsole, true},
		{splcommon.SplunkDeployer, true},
		{splcommon.SplunkIngestor, false},
		{splcommon.SplunkKVService, false},
		{splcommon.SplunkQueue, false},
		{splcommon.SplunkObjectStorage, false},
		{"future-role", false},
		{"", false},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			unrelated := corev1.EnvVar{Name: "UNRELATED", Value: "kept"}
			sts := &appsv1.StatefulSet{}
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "splunk", Env: []corev1.EnvVar{unrelated}}}
			ApplyStatefulSetOptions(sts, WithLegacyKVStoreDefault(tc.role))
			want := []corev1.EnvVar{unrelated}
			if tc.want {
				want = append([]corev1.EnvVar{{Name: splcommon.KVStoreDefaultTypeEnvName, Value: "local"}}, want...)
			}
			require.Equal(t, want, sts.Spec.Template.Spec.Containers[0].Env)
		})
	}
}

func TestWithLegacyKVStoreDefaultOverrides(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			overrides := []corev1.EnvVar{
				{Name: splcommon.KVStoreDefaultTypeEnvName, Value: "external"},
				{Name: splcommon.KVStoreDefaultTypeEnvName, ValueFrom: &corev1.EnvVarSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "override"}, Key: "type",
					},
				}},
				{Name: "UNRELATED", Value: "kept"},
			}
			sts := &appsv1.StatefulSet{}
			sts.Spec.Template.Spec.Containers = []corev1.Container{
				{Name: "splunk", Env: overrides},
				{Name: "sidecar", Env: overrides},
			}
			sts.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Env: overrides}}
			opts := []StatefulSetOption{WithLegacyKVStoreDefault(splcommon.SplunkStandalone), WithKVServiceEnabled(enabled)}
			ApplyStatefulSetOptions(sts, opts...)
			require.Equal(t, []corev1.EnvVar{
				{Name: splcommon.KVServiceEnabledEnvName, Value: strconv.FormatBool(enabled)},
				{Name: splcommon.KVStoreDefaultTypeEnvName, Value: "local"},
				{Name: "UNRELATED", Value: "kept"},
			}, sts.Spec.Template.Spec.Containers[0].Env)
			require.Equal(t, overrides, sts.Spec.Template.Spec.Containers[1].Env)
			require.Equal(t, overrides, sts.Spec.Template.Spec.InitContainers[0].Env)
			before := sts.DeepCopy()
			ApplyStatefulSetOptions(sts, opts...)
			require.Equal(t, before, sts, "repeated application must not duplicate managed variables")
		})
	}
}

func TestGetStandardK8sServiceForKVServiceDeployment(t *testing.T) {
	cr := &servicesApi.KVService{
		TypeMeta: metav1.TypeMeta{
			Kind: "KVService",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
			Labels: map[string]string{
				"parent": "true",
			},
			Annotations: map[string]string{
				"note": "from-parent",
			},
		},
	}
	cr.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "services.splunk.com",
		Version: "v1",
		Kind:    "KVService",
	})

	spec := &servicesApi.KVServiceSpec{
		CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
			Spec: enterpriseApi.Spec{
				ServiceTemplate: corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"existing": "label",
						},
						Annotations: map[string]string{
							"existing-annotation": "true",
						},
					},
				},
			},
		},
	}

	service := GetKVServiceService(cr, spec)
	if service.Name != splcommon.GetSplunkServiceName(splcommon.SplunkKVService, cr.GetName(), false) {
		t.Errorf("service name=%s; want %s", service.Name, splcommon.GetSplunkServiceName(splcommon.SplunkKVService, cr.GetName(), false))
	}
	if service.Namespace != cr.GetNamespace() {
		t.Errorf("service namespace=%s; want %s", service.Namespace, cr.GetNamespace())
	}
	if service.Spec.Selector["app.kubernetes.io/instance"] != "splunk-stack1-kvservice" {
		t.Errorf("service selector instance=%s; want %s", service.Spec.Selector["app.kubernetes.io/instance"], "splunk-stack1-kvservice")
	}
	if service.Labels["parent"] != "true" {
		t.Errorf("service label parent missing")
	}
	if service.Labels["existing"] != "label" {
		t.Errorf("service label existing missing")
	}
	if service.Annotations["note"] != "from-parent" {
		t.Errorf("service annotation note missing")
	}
	if service.Annotations["existing-annotation"] != "true" {
		t.Errorf("service annotation existing-annotation missing")
	}
	if len(service.OwnerReferences) != 1 {
		t.Errorf("owner references=%d; want 1", len(service.OwnerReferences))
	}
	foundPort := false
	for _, port := range service.Spec.Ports {
		if port.Port == 8066 {
			foundPort = true
			break
		}
	}
	if !foundPort {
		t.Errorf("service port 8066 not found")
	}
}

func TestKVServicePodSettings(t *testing.T) {
	cr := &servicesApi.KVService{ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "test", Annotations: map[string]string{"sidecar.istio.io/inject": "true", "parent": "kept"}}}
	cr.Spec.PodAnnotations = map[string]string{"sidecar.istio.io/inject": "false", "custom": "value"}
	cr.Spec.LivenessInitialDelaySeconds = 90
	cr.Spec.ReadinessInitialDelaySeconds = 75
	cr.Spec.LivenessProbe = &enterpriseApi.Probe{TimeoutSeconds: 9, PeriodSeconds: 12, FailureThreshold: 8}
	cr.Spec.ReadinessProbe = &enterpriseApi.Probe{InitialDelaySeconds: 65, TimeoutSeconds: 7, PeriodSeconds: 10, FailureThreshold: 6}
	deployment := NewKVServiceDeployment(cr)
	annotations := deployment.Spec.Template.Annotations
	if annotations["sidecar.istio.io/inject"] != "false" || annotations["parent"] != "kept" || annotations["custom"] != "value" {
		t.Errorf("pod annotation precedence is incorrect: %v", annotations)
	}
	if len(deployment.Spec.Template.Spec.Containers) == 0 {
		t.Fatal("deployment containers empty")
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	liveness, readiness := container.LivenessProbe, container.ReadinessProbe
	if liveness == nil || readiness == nil {
		t.Fatal("liveness and readiness probes must be present")
	}
	if liveness.InitialDelaySeconds != 90 || liveness.TimeoutSeconds != 9 || liveness.PeriodSeconds != 12 || liveness.FailureThreshold != 8 {
		t.Errorf("liveness settings ignored: %+v", liveness)
	}
	if readiness.InitialDelaySeconds != 65 || readiness.TimeoutSeconds != 7 || readiness.PeriodSeconds != 10 || readiness.FailureThreshold != 6 {
		t.Errorf("readiness settings ignored: %+v", readiness)
	}
	if container.StartupProbe != nil {
		t.Errorf("KVService must not configure a startup probe: %+v", container.StartupProbe)
	}
	for i, probe := range []*corev1.Probe{liveness, readiness} {
		path := []string{"/service/liveness", "/service/readiness"}[i]
		if probe.HTTPGet == nil || probe.HTTPGet.Path != path || probe.HTTPGet.Port.IntValue() != 8066 || probe.Exec != nil || probe.SuccessThreshold != 1 {
			t.Errorf("HTTP health endpoint lost: %+v", probe)
		}
	}
}

func TestKVServiceDeploymentVolumesPortsAndSecurity(t *testing.T) {
	cr := &servicesApi.KVService{ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "test"}}
	mode := int32(0400)
	cr.Spec.Volumes = []corev1.Volume{
		{Name: "db-tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "db-tls"}}},
		{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "config"}, DefaultMode: &mode}}},
	}
	cr.Spec.ExtraEnv = []corev1.EnvVar{{Name: "KVSERVICE_DB_PASSWORD", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "postgres"}, Key: "password"},
	}}}
	cr.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
	cr.Spec.ServiceTemplate.Spec.Ports = []corev1.ServicePort{{Name: "metrics", Port: 9090, TargetPort: intstr.FromInt(9091), Protocol: corev1.ProtocolTCP}}
	SetKVServiceVolumeDefaults(&cr.Spec)
	assert.Equal(t, corev1.SecretVolumeSourceDefaultMode, *cr.Spec.Volumes[0].Secret.DefaultMode)
	assert.Equal(t, mode, *cr.Spec.Volumes[1].ConfigMap.DefaultMode, "explicit volume permissions must be preserved")
	before := cr.DeepCopy()
	deployment := NewKVServiceDeployment(cr)
	pod := &deployment.Spec.Template.Spec
	require.Len(t, pod.Containers, 1)
	container := &pod.Containers[0]
	assert.Equal(t, cr.Spec.ExtraEnv, container.Env)
	assert.Equal(t, cr.Spec.Resources, container.Resources)
	assert.Contains(t, container.Ports, corev1.ContainerPort{Name: "http-kvservice", ContainerPort: splcommon.KVServicePort, Protocol: corev1.ProtocolTCP})
	assert.Contains(t, container.Ports, corev1.ContainerPort{Name: "metrics", ContainerPort: 9091, Protocol: corev1.ProtocolTCP})
	assert.Equal(t, cr.Spec.Volumes, pod.Volumes)
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "db-tls", MountPath: "/mnt/db-tls"})
	require.NotNil(t, pod.SecurityContext)
	assert.Equal(t, int64(41812), *pod.SecurityContext.RunAsUser)
	assert.Equal(t, int64(41812), *pod.SecurityContext.FSGroup)
	require.NotNil(t, container.SecurityContext)
	assert.True(t, *container.SecurityContext.RunAsNonRoot)
	assert.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
	assert.False(t, *container.SecurityContext.Privileged)
	assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, container.SecurityContext.SeccompProfile.Type)
	assert.Contains(t, container.SecurityContext.Capabilities.Drop, corev1.Capability("ALL"))
	assert.Equal(t, before, cr, "building the Deployment must not mutate the CR")
	container.Env[0].ValueFrom.SecretKeyRef.Name = "changed"
	assert.Equal(t, "postgres", cr.Spec.ExtraEnv[0].ValueFrom.SecretKeyRef.Name)
	pod.Volumes[0].Secret.SecretName = "changed"
	assert.Equal(t, "db-tls", cr.Spec.Volumes[0].Secret.SecretName)
}

func TestKVServiceTLSProtocolMetadata(t *testing.T) {
	tests := []struct {
		name         string
		scheme       string
		certs        []enterpriseApi.CertSpec
		wantPortName string
		wantScheme   corev1.URIScheme
	}{
		{name: "default", wantPortName: "http-kvservice", wantScheme: corev1.URISchemeHTTP},
		{name: "http with certs", scheme: "http", certs: []enterpriseApi.CertSpec{{SecretRef: corev1.LocalObjectReference{Name: "unused-cert"}}}, wantPortName: "http-kvservice", wantScheme: corev1.URISchemeHTTP},
		{
			name:         "https",
			scheme:       "https",
			certs:        []enterpriseApi.CertSpec{{SecretRef: corev1.LocalObjectReference{Name: "server-cert"}, Role: enterpriseApi.CertRoleServer}},
			wantPortName: "https-kvservice",
			wantScheme:   corev1.URISchemeHTTPS,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &servicesApi.KVService{Name: "kv", Namespace: "test"}
			cr.Spec.Certs = tt.certs
			cr.Spec.Scheme = tt.scheme
			service := GetKVServiceService(cr, &cr.Spec)
			deployment := NewKVServiceDeployment(cr)
			container := deployment.Spec.Template.Spec.Containers[0]
			if len(container.Command) != 1 || container.Command[0] != "kvstore-server" {
				t.Errorf("container command=%q, want [kvstore-server]", container.Command)
			}
			assert.Equal(t, []string{"--scheme", strings.ToLower(string(tt.wantScheme)), "--host", "0.0.0.0", "--port", "8066"}, container.Args)

			if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != splcommon.KVServicePort || service.Spec.Ports[0].Name != tt.wantPortName {
				t.Errorf("Service ports=%+v, want generated port %q on %d", service.Spec.Ports, tt.wantPortName, splcommon.KVServicePort)
			}
			if len(container.Ports) != 1 || container.Ports[0].Name != tt.wantPortName || container.Ports[0].ContainerPort != splcommon.KVServicePort {
				t.Errorf("container ports=%+v, want generated port %q on %d", container.Ports, tt.wantPortName, splcommon.KVServicePort)
			}
			if got := deployment.Spec.Template.Annotations[splcommon.IstioIncludeInboundPortsAnnotation]; got != "8066" {
				t.Errorf("Istio inbound ports=%q, want 8066", got)
			}
			for _, probe := range []*corev1.Probe{container.LivenessProbe, container.ReadinessProbe} {
				if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Scheme != tt.wantScheme {
					t.Errorf("health probe=%+v, want scheme %q", probe, tt.wantScheme)
				}
			}
		})
	}
}

// A RuntimeClassName set on the KVService spec must reach the Deployment pod template so
// kubelet runs the pods under that runtime.
func TestKVServiceDeploymentSetsRuntimeClassName(t *testing.T) {
	cr := &servicesApi.KVService{ObjectMeta: metav1.ObjectMeta{Name: "runtimeclass", Namespace: "test"}}
	cr.Spec.RuntimeClassName = ptr.To("isolated-sandbox")

	deployment := NewKVServiceDeployment(cr)

	got := deployment.Spec.Template.Spec.RuntimeClassName
	require.NotNil(t, got, "RuntimeClassName must be set on the pod template")
	assert.Equal(t, "isolated-sandbox", *got)
}

// An unset RuntimeClassName must leave the pod template field nil so the cluster's default
// runtime handler is used.
func TestKVServiceDeploymentLeavesRuntimeClassNameUnset(t *testing.T) {
	cr := &servicesApi.KVService{ObjectMeta: metav1.ObjectMeta{Name: "runtimeclass", Namespace: "test"}}

	deployment := NewKVServiceDeployment(cr)

	assert.Nil(t, deployment.Spec.Template.Spec.RuntimeClassName)
}
