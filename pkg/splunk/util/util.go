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

package util

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"

	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	corev1 "k8s.io/api/core/v1"
	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/kubectl/pkg/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/splunk/splunk-operator/pkg/logging"
)

// ReadFile reads the contents of location.
func ReadFile(_ context.Context, location string) (string, error) {
	data, err := os.ReadFile(location)
	return string(data), err
}

// ConfigDataHash returns a deterministic SHA-256 hex digest of ConfigMap data.
func ConfigDataHash(data map[string]string) string {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, key := range keys {
		_, _ = fmt.Fprintf(h, "%d:%s%d:%s", len(key), key, len(data[key]), data[key])
	}
	return hex.EncodeToString(h.Sum(nil))
}

const (
	deploymentTemplateStr         = "splunk-%s-%s"
	statefulSetTemplateStr        = "splunk-%s-%s"
	statefulSetPodTemplateStr     = "splunk-%s-%s-%d"
	defaultsTemplateStr           = "splunk-%s-%s-defaults"
	smartstoreTemplateStr         = "splunk-%s-%s-smartstore"
	probeConfigMapTemplateStr     = "splunk-%s-probe-configmap"
	perCrConfigMapNameTemplateStr = "splunk-%s-%s-configmap"
	defaultSplunkImage            = "splunk/splunk"
	portNameTemplateStr           = "%s-%s"
	readinessScriptName           = "readinessProbe.sh"
	livenessScriptName            = "livenessProbe.sh"
	startupScriptName             = "startupProbe.sh"
	readinessScriptLocation       = "tools/k8_probes/" + readinessScriptName
	livenessScriptLocation        = "tools/k8_probes/" + livenessScriptName
	startupScriptLocation         = "tools/k8_probes/" + startupScriptName
	livenessDriverLocation        = "/tmp/splunk_operator_k8s/probes/"
	livenessDriverFile            = "k8_liveness_driver.sh"
	probeMountDirectory           = "/mnt/probes"
	probeVolumePermission         = int32(0555)
)

// GetSplunkDeploymentName returns the deployment name for a Splunk instance.
func GetSplunkDeploymentName(instanceType splcommon.InstanceType, identifier string) string {
	return fmt.Sprintf(deploymentTemplateStr, identifier, instanceType)
}

// GetSplunkStatefulsetName returns the StatefulSet name for a Splunk instance.
func GetSplunkStatefulsetName(instanceType splcommon.InstanceType, identifier string) string {
	return fmt.Sprintf(statefulSetTemplateStr, identifier, instanceType)
}

// GetSplunkStatefulsetPodName returns the name of a specific Splunk pod.
func GetSplunkStatefulsetPodName(instanceType splcommon.InstanceType, identifier string, index int32) string {
	return fmt.Sprintf(statefulSetPodTemplateStr, identifier, instanceType, index)
}

// GetSplunkDefaultsName returns the defaults ConfigMap name for a Splunk instance.
func GetSplunkDefaultsName(identifier string, instanceType splcommon.InstanceType) string {
	return fmt.Sprintf(defaultsTemplateStr, identifier, instanceType.ToKind())
}

// GetSplunkMonitoringconsoleConfigMapName returns the Monitoring Console ConfigMap name.
func GetSplunkMonitoringconsoleConfigMapName(identifier string, instanceType splcommon.InstanceType) string {
	return fmt.Sprintf(statefulSetTemplateStr, identifier, instanceType.ToKind())
}

// GetSplunkSmartstoreConfigMapName returns the SmartStore ConfigMap name.
func GetSplunkSmartstoreConfigMapName(identifier, crKind string) string {
	return fmt.Sprintf(smartstoreTemplateStr, identifier, strings.ToLower(crKind))
}

// GetSplunkManualAppUpdateConfigMapName returns the manual app update ConfigMap name.
func GetSplunkManualAppUpdateConfigMapName(namespace string) string {
	return fmt.Sprintf("splunk-%s-manual-app-update", namespace)
}

// GetSplunkPerCRConfigMapName returns the ConfigMap name for a Splunk CR.
func GetSplunkPerCRConfigMapName(instanceType, identifier string) string {
	return fmt.Sprintf(perCrConfigMapNameTemplateStr, instanceType, identifier)
}

// GetSplunkStatefulsetUrls returns the URLs for all pods in a Splunk StatefulSet.
func GetSplunkStatefulsetUrls(namespace string, instanceType splcommon.InstanceType, identifier string, replicas int32, hostnameOnly bool) string {
	urls := make([]string, replicas)
	for i := int32(0); i < replicas; i++ {
		urls[i] = GetSplunkStatefulsetURL(namespace, instanceType, identifier, i, hostnameOnly)
	}
	return strings.Join(urls, ",")
}

// GetSplunkStatefulsetURL returns the URL for a specific Splunk StatefulSet pod.
func GetSplunkStatefulsetURL(namespace string, instanceType splcommon.InstanceType, identifier string, index int32, hostnameOnly bool) string {
	podName := GetSplunkStatefulsetPodName(instanceType, identifier, index)
	if hostnameOnly {
		return podName
	}
	return splcommon.GetServiceFQDN(namespace, fmt.Sprintf("%s.%s", podName, splcommon.GetSplunkServiceName(instanceType, identifier, true)))
}

// GetSplunkImage returns the configured or default Splunk image.
func GetSplunkImage(specImage string) string {
	if specImage != "" {
		return specImage
	}
	if image := os.Getenv("RELATED_IMAGE_SPLUNK_ENTERPRISE"); image != "" {
		return image
	}
	return defaultSplunkImage
}

// GetSplunkContainer returns the named Splunk container from a Pod spec, or nil
// when it is absent. The returned pointer refers to the container in the spec.
func GetSplunkContainer(spec *corev1.PodSpec) *corev1.Container {
	if spec == nil {
		return nil
	}
	for i := range spec.Containers {
		if spec.Containers[i].Name == "splunk" {
			return &spec.Containers[i]
		}
	}
	return nil
}

var splunkReleaseTag = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))?$`)

// SplunkImageFromReference pairs the image reference with its inferred version.
func SplunkImageFromReference(image string) splcommon.SplunkImage {
	return splcommon.SplunkImage{
		Reference: image,
		Version:   SplunkVersionFromImage(image),
	}
}

// SplunkVersionFromImage infers a normalized release version from an image tag.
// It returns nil when the version is unknown.
func SplunkVersionFromImage(image string) *splcommon.SplunkVersion {
	// A digest takes precedence over any attached tag, which might describe
	// a different build. A registry port also carries no version information.
	separator := strings.LastIndexByte(image, ':')
	if separator < 0 || separator < strings.LastIndexByte(image, '/') || strings.Contains(image, "@") {
		return nil
	}
	tag := image[separator+1:]
	if !splunkReleaseTag.MatchString(tag) {
		return nil
	}
	if strings.Count(tag, ".") == 1 {
		tag += ".0"
	}
	return new(splcommon.SplunkVersion(tag))
}

// GetPortName enriches a port name with protocol information.
func GetPortName(port, protocol string) string {
	return fmt.Sprintf(portNameTemplateStr, protocol, port)
}

// GetProbeConfigMapName returns the probe ConfigMap name.
func GetProbeConfigMapName(identifier string) string {
	return fmt.Sprintf(probeConfigMapTemplateStr, identifier)
}

var GetReadinessScriptLocation = func() string { return readinessScriptLocation }
var GetLivenessScriptLocation = func() string { return livenessScriptLocation }
var GetStartupScriptLocation = func() string { return startupScriptLocation }
var GetReadinessScriptName = func() string { return readinessScriptName }
var GetLivenessScriptName = func() string { return livenessScriptName }
var GetStartupScriptName = func() string { return startupScriptName }
var GetProbeMountDirectory = func() string { return probeMountDirectory }

// GetProbeVolumePermission returns the permission for the probe volume mount.
func GetProbeVolumePermission() int32 { return probeVolumePermission }

// GetLivenessDriverFilePath returns the path to the liveness driver file.
func GetLivenessDriverFilePath() string {
	return filepath.Join(livenessDriverLocation, livenessDriverFile)
}

func GetLivenessDriverFileDir() string { return livenessDriverLocation }

const (
	livenessProbeLevelDefault = iota
	livenessProbeLevelOne
	livenessProbeLevelName = "K8_OPERATOR_LIVENESS_LEVEL"
)

// SetProbeLevelOnSplunkPod sets K8_OPERATOR_LIVENESS_LEVEL in the
// k8_liveness_driver.sh script on a Splunk pod.
func SetProbeLevelOnSplunkPod(ctx context.Context, podExecClient PodExecClientImpl, probeLevel int) error {
	return setProbeLevelOnSplunkPod(ctx, podExecClient, probeLevel, "Command", true)
}

// SetIndexerProbeLevelOnSplunkPod preserves the IndexerCluster probe logging
// used by the former IndexerCluster-specific helper.
func SetIndexerProbeLevelOnSplunkPod(ctx context.Context, podExecClient PodExecClientImpl, probeLevel int) error {
	return setProbeLevelOnSplunkPod(ctx, podExecClient, probeLevel, "command", false)
}

func setProbeLevelOnSplunkPod(ctx context.Context, podExecClient PodExecClientImpl, probeLevel int, commandLogKey string, logSuccess bool) error {
	var err error
	var stdOut string
	var command string

	scopedLog := logging.FromContext(ctx).With("func", "setProbeLevelOnSplunkPod", "podName", podExecClient.GetTargetPodName(), "probeLevel", probeLevel)
	switch probeLevel {
	case livenessProbeLevelDefault:
		command = fmt.Sprintf("[[ -f %s ]] && > %s", GetLivenessDriverFilePath(), GetLivenessDriverFilePath())

	case livenessProbeLevelOne:
		command = fmt.Sprintf("mkdir -p %s; echo \"export %s=%d\" > %s", GetLivenessDriverFileDir(), livenessProbeLevelName, probeLevel, GetLivenessDriverFilePath())

	default:
		return fmt.Errorf("invalid probe Level %d", probeLevel)
	}
	streamOptions := NewStreamOptionsObject(command)
	podExecClient.SetTargetPodName(ctx, podExecClient.GetTargetPodName())
	ResetStringReader(streamOptions, command)
	stdOut, _, err = podExecClient.RunPodExecCommand(ctx, streamOptions, []string{"/bin/sh"})
	if err != nil {
		err = fmt.Errorf("unable to run command %s. stdout: %s, err: %s", command, stdOut, err)
		scopedLog.ErrorContext(ctx, "failed to set probe level", commandLogKey, command, "error", err)
		return err
	}

	if logSuccess {
		scopedLog.InfoContext(ctx, "successfully set probe level on pod", commandLogKey, command)
	}
	return err
}

// SetProbeLevelOnCRPods sets K8_OPERATOR_LIVENESS_LEVEL in the
// k8_liveness_driver.sh script on all pods of a CR.
func SetProbeLevelOnCRPods(ctx context.Context, cr splcommon.MetaObject, replicas int32, podExecClient PodExecClientImpl, probeLevel int) error {
	var err error
	for replicaIndex := 0; replicaIndex < int(replicas); replicaIndex++ {
		podName := GetApplicablePodNameForK8Probes(cr, int32(replicaIndex))
		podExecClient.SetTargetPodName(ctx, podName)
		err = SetProbeLevelOnSplunkPod(ctx, podExecClient, probeLevel)
		if err != nil {
			return err
		}
	}
	return err
}

// GetApplicablePodNameForK8Probes gets the pod name relevant for the CR under work.
func GetApplicablePodNameForK8Probes(cr splcommon.MetaObject, ordinalIdx int32) string {
	var podType string
	switch cr.GetObjectKind().GroupVersionKind().Kind {
	case "Standalone":
		podType = "standalone"
	case "LicenseMaster":
		podType = "license-master"
	case "SearchHeadCluster":
		podType = "search-head"
	case "IndexerCluster":
		podType = "indexer"
	case "ClusterMaster":
		podType = "cluster-master"
	case "ClusterManager":
		podType = "cluster-manager"
	case "MonitoringConsole":
		podType = "monitoring-console"
	case "IngestorCluster":
		podType = "ingestor"
	case "KVService":
		podType = "kvservice"
	}
	return fmt.Sprintf("splunk-%s-%s-%d", cr.GetName(), podType, ordinalIdx)
}

// kubernetes logger used by splunk.reconcile package
//var log = logf.Log.WithName("splunk.reconcile")

// TestResource defines a simple custom resource, used to test the Spec
type TestResource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              enterpriseApi.Spec `json:"spec,omitempty"`
}

// DeepCopyInto is an autogenerated deepcopy function, copying the receiver, writing into out. in must be non-nil.
func (cr *TestResource) DeepCopyInto(out *TestResource) {
	*out = *cr
	out.TypeMeta = cr.TypeMeta
	cr.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	cr.Spec.DeepCopyInto(&out.Spec)
}

// DeepCopy is an autogenerated deepcopy function, copying the receiver, creating a new TestResource.
func (cr *TestResource) DeepCopy() *TestResource {
	if cr == nil {
		return nil
	}
	out := new(TestResource)
	cr.DeepCopyInto(out)
	return out
}

// DeepCopyObject copies the receiver, creating a new runtime.Object.
func (cr *TestResource) DeepCopyObject() runtime.Object {
	if c := cr.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// CreateResource creates a new Kubernetes resource using the REST API.
func CreateResource(ctx context.Context, client splcommon.ControllerClient, obj splcommon.MetaObject) error {
	scopedLog := logging.FromContext(ctx).With("func", "CreateResource",
		"name", obj.GetObjectMeta().GetName(),
		"namespace", obj.GetObjectMeta().GetNamespace())

	err := client.Create(ctx, obj)

	if err != nil && !errors.IsAlreadyExists(err) {
		scopedLog.ErrorContext(ctx, "failed to create resource", "kind", obj.GetObjectKind(), "error", err)
		return err
	}

	scopedLog.InfoContext(ctx, "created resource", "kind", obj.GetObjectKind())

	return nil
}

// UpdateResource updates an existing Kubernetes resource using the REST API.
func UpdateResource(ctx context.Context, client splcommon.ControllerClient, obj splcommon.MetaObject) error {
	scopedLog := logging.FromContext(ctx).With("func", "UpdateResource",
		"name", obj.GetObjectMeta().GetName(),
		"namespace", obj.GetObjectMeta().GetNamespace())
	err := client.Update(ctx, obj)

	if err != nil && !errors.IsAlreadyExists(err) {
		scopedLog.ErrorContext(ctx, "failed to update resource", "kind", obj.GetObjectKind(), "error", err)
		return err
	}
	scopedLog.InfoContext(ctx, "updated resource", "kind", obj.GetObjectKind())

	return nil
}

// DeleteResource deletes an existing Kubernetes resource using the REST API.
func DeleteResource(ctx context.Context, client splcommon.ControllerClient, obj splcommon.MetaObject) error {
	scopedLog := logging.FromContext(ctx).With("func", "DeleteResource",
		"name", obj.GetObjectMeta().GetName(),
		"namespace", obj.GetObjectMeta().GetNamespace())
	err := client.Delete(ctx, obj)

	if err != nil && !errors.IsAlreadyExists(err) {
		scopedLog.ErrorContext(ctx, "failed to delete resource", "kind", obj.GetObjectKind(), "error", err)
		return err
	}

	scopedLog.InfoContext(ctx, "deleted resource", "kind", obj.GetObjectKind())

	return nil
}

// generateHECToken returns a randomly generated HEC token formatted like a UUID.
// Note that it is not strictly a UUID, but rather just looks like one.
func generateHECToken() []byte {
	hecToken := splcommon.GenerateSecret(splcommon.HexBytes, 36)
	hecToken[8] = '-'
	hecToken[13] = '-'
	hecToken[18] = '-'
	hecToken[23] = '-'
	return hecToken
}

// ValidateHECToken validates the HEC token format
// HEC token should be in UUID-like format: XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX (36 characters with dashes at specific positions)
func ValidateHECToken(tokenValue []byte) error {
	const hecTokenLen = 36
	if len(tokenValue) != hecTokenLen {
		return fmt.Errorf("hec token length must be %d", hecTokenLen)
	}

	for i, c := range tokenValue {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return fmt.Errorf("invalid char %c at position %d", c, i)
			}
		} else {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return fmt.Errorf("invalid char %c at position %d", c, i)
			}
		}
	}

	return nil
}

// ValidateSecret validates a generic secret token
// Secrets generated by splcommon.GenerateSecret(splcommon.SecretBytes, 24) should not be empty and have minimum length
// Used for: password, pass4SymmKey, idxc_secret, shc_secret
func ValidateSecret(tokenValue []byte) error {
	if len(tokenValue) == 0 {
		return fmt.Errorf("secret is empty")
	}

	// Minimum length for secrets (at least 12 characters)
	const minLength = 12
	if len(tokenValue) < minLength {
		return fmt.Errorf("secret is too short: minimum %d characters required, got %d", minLength, len(tokenValue))
	}

	return nil
}

// Help for unit testing
var podExecGetConfig = config.GetConfig
var podExecRESTClientForGVK = apiutil.RESTClientForGVK
var podExecNewSPDYExecutor = remotecommand.NewSPDYExecutor

// PodExecCommand execute a shell command in the specified pod
func PodExecCommand(ctx context.Context, c splcommon.ControllerClient, podName string, namespace string, cmd []string, streamOptions *remotecommand.StreamOptions, tty bool, mock bool, mockKubPath string) (string, string, error) {
	var pod corev1.Pod

	// Get Pod
	namespacedName := types.NamespacedName{Namespace: namespace, Name: podName}
	err := c.Get(ctx, namespacedName, &pod)
	if err != nil {
		return "", "", err
	}

	gvk, _ := apiutil.GVKForObject(&pod, scheme.Scheme)
	var restConfig *rest.Config
	if !mock {
		restConfig, err = podExecGetConfig()
		if err != nil {
			return "", "", err
		}
	} else {
		restConfig, err = clientcmd.BuildConfigFromFlags("", mockKubPath)
		if err != nil {
			return "", "", err
		}
	}
	restClient, err := podExecRESTClientForGVK(gvk, false, false, restConfig, serializer.NewCodecFactory(scheme.Scheme), http.DefaultClient)
	if err != nil {
		return "", "", err
	}
	execReq := restClient.Post().Resource("pods").Name(podName).Namespace(namespace).SubResource("exec")
	option := &corev1.PodExecOptions{
		Container: "splunk",
		Command:   cmd,
		Stdin:     true,
		Stdout:    true,
		Stderr:    true,
		TTY:       tty,
	}
	if streamOptions.Stdin == nil {
		option.Stdin = false
	}
	execReq.VersionedParams(
		option,
		scheme.ParameterCodec,
	)
	exec, err := podExecNewSPDYExecutor(restConfig, http.MethodPost, execReq.URL())
	if err != nil {
		return "", "", err
	}
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)

	streamOptions.Stdout = stdout
	streamOptions.Stderr = stderr

	// Use StreamWithContext so the exec session is aborted as soon as ctx is
	// cancelled (e.g. on SIGTERM), instead of holding the pod connection open
	// for the full command duration regardless of shutdown. Run it in a
	// goroutine and select on ctx.Done(): the SPDY connection can be stuck in
	// a TLS IO wait that does not itself respond to context cancellation, so
	// calling StreamWithContext synchronously can still block here even
	// though ctx is already cancelled (see streamWithContextGuard in
	// test/testenv/deployment.go for the same pattern).
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- exec.StreamWithContext(ctx, *streamOptions)
	}()
	select {
	case err = <-streamDone:
	case <-ctx.Done():
		err = ctx.Err()
	}

	// If Stdin is a pipe (e.g. CopyFileToPod's tar stream), a cancelled context can
	// return here while the feeding goroutine is still writing; close the reader so
	// that goroutine doesn't block forever on an abandoned pipe.
	if pipeReader, ok := streamOptions.Stdin.(interface{ CloseWithError(error) error }); ok {
		closeErr := err
		if closeErr == nil {
			closeErr = io.ErrClosedPipe
		}
		_ = pipeReader.CloseWithError(closeErr)
	}

	return stdout.String(), stderr.String(), err
}

// PodExecClientImpl is an interface which is used to implement
// PodExecClient to run pod exec commands
// NOTE: This client will be helpful in UTs since we can create
// our own mock client and pass it to the tests to work correctly.
type PodExecClientImpl interface {
	RunPodExecCommand(context.Context, *remotecommand.StreamOptions, []string) (string, string, error)
	SetTargetPodName(context.Context, string)
	GetTargetPodName() string
	GetCR() splcommon.MetaObject
	SetCR(splcommon.MetaObject)
	GetClient() splcommon.ControllerClient
}

// blank assignment to implement PodExecClientImpl
var _ PodExecClientImpl = &PodExecClient{}

// PodExecClient implements PodExecClientImpl
type PodExecClient struct {
	client        splcommon.ControllerClient
	cr            splcommon.MetaObject
	name          string
	targetPodName string
}

// getPodExecClientImpl is the actual implementation that creates a real PodExecClient
func getPodExecClientImpl(client splcommon.ControllerClient, cr splcommon.MetaObject, targetPodName string) PodExecClientImpl {
	return &PodExecClient{
		client:        client,
		cr:            cr,
		name:          "splunk",
		targetPodName: targetPodName,
	}
}

// GetPodExecClient is a var that can be mocked in tests to return a mock PodExecClient
// By default it returns a real PodExecClient
var GetPodExecClient = getPodExecClientImpl

// suppressHarmlessErrorMessages suppresses harmless error messages
func suppressHarmlessErrorMessages(values ...*string) {
	for _, val := range values {
		// Replace each input string if it contains suppressions strings
		for _, replStr := range splunkCliSuppressionStrings {
			// Runs per suppression string
			if strings.Contains(*val, replStr) {
				*val = strings.ReplaceAll(*val, replStr, "")
			}
		}
	}
}

type sensitivePodExecKey struct{}

// RunSensitivePodExecCommand runs a command whose arguments, output and errors may contain credentials.
func RunSensitivePodExecCommand(ctx context.Context, runner PodExecClientImpl, streamOptions *remotecommand.StreamOptions, cmd []string) error {
	_, _, err := runner.RunPodExecCommand(context.WithValue(ctx, sensitivePodExecKey{}, true), streamOptions, cmd)
	return err
}

// RunPodExecCommand runs the specific pod exec command
func (podExecClient *PodExecClient) RunPodExecCommand(ctx context.Context, streamOptions *remotecommand.StreamOptions, baseCmd []string) (string, string, error) {
	scopedLog := logging.FromContext(ctx)
	stdOut, stdErr, err := PodExecCommand(ctx, podExecClient.client, podExecClient.targetPodName, podExecClient.cr.GetNamespace(), baseCmd, streamOptions, false, false, "")
	if ctx.Value(sensitivePodExecKey{}) == true {
		scopedLog.InfoContext(ctx, "sensitive podexec call returned", "pod", podExecClient.targetPodName, "failed", err != nil)
	} else {
		errmsg := ""
		if err != nil {
			errmsg = err.Error()
		}
		scopedLog.InfoContext(ctx, "podexec call returned", "cmd", strings.Join(baseCmd, " "), "stdout", stdOut, "stderr", stdErr, "err", errmsg)
	}

	// Note: splunk 9.0 throws a few harmless warning error messages, suppress it!
	suppressHarmlessErrorMessages(&stdErr, &stdOut)

	return stdOut, stdErr, err
}

// SetTargetPodName sets the targetPodName field for podExecClient
func (podExecClient *PodExecClient) SetTargetPodName(ctx context.Context, targetPodName string) {
	podExecClient.targetPodName = targetPodName
}

// GetTargetPodName returns the target pod name
func (podExecClient *PodExecClient) GetTargetPodName() string {
	return podExecClient.targetPodName
}

// GetCR returns the CR from the PodExecClient
func (podExecClient *PodExecClient) GetCR() splcommon.MetaObject {
	return podExecClient.cr
}

// SetCR sets the PodExecClient CR
func (podExecClient *PodExecClient) SetCR(cr splcommon.MetaObject) {
	podExecClient.cr = cr
}

// GetClient returns the ControllerClient from the PodExecClient
func (podExecClient *PodExecClient) GetClient() splcommon.ControllerClient {
	return podExecClient.client
}

// CheckIfVolumeExists checks if the volume is configured or not
func CheckIfVolumeExists(volumeList []enterpriseApi.VolumeSpec, volName string) (int, error) {
	for i, volume := range volumeList {
		if volume.Name == volName {
			return i, nil
		}
	}

	return -1, fmt.Errorf("volume: %s, doesn't exist", volName)
}

// GetAppSrcVolume gets the volume definition for an app source
func GetAppSrcVolume(ctx context.Context, appSource enterpriseApi.AppSourceSpec, appFrameworkRef *enterpriseApi.AppFrameworkSpec) (enterpriseApi.VolumeSpec, error) {
	var volName string
	var index int
	var err error
	var vol enterpriseApi.VolumeSpec

	scopedLog := logging.FromContext(ctx).With("func", "GetAppSrcVolume")

	if appSource.VolName != "" {
		volName = appSource.VolName
	} else {
		volName = appFrameworkRef.Defaults.VolName
	}

	index, err = CheckIfVolumeExists(appFrameworkRef.VolList, volName)
	if err != nil {
		scopedLog.ErrorContext(ctx, "invalid volume name provided. Please specify a valid volume name", "appSource", appSource.Name, "volumeName", volName, "error", err)
		return vol, err
	}

	vol = appFrameworkRef.VolList[index]
	return vol, err
}

// NewStreamOptionsObject return a new streamoptions object for the given command
func NewStreamOptionsObject(command string) *remotecommand.StreamOptions {
	return &remotecommand.StreamOptions{
		Stdin: strings.NewReader(command),
	}
}

// ResetStringReader resets the Stdin (of strings.Reader type) of the remotecommand.StreamOptions
func ResetStringReader(streamOptions *remotecommand.StreamOptions, command string) {
	// convert Stdin of type io.Reader to strings.Reader type
	stdInReader, ok := streamOptions.Stdin.(*strings.Reader)
	if !ok {
		return
	}
	// reset the offset of the Reader
	stdInReader.Reset(command)
}
