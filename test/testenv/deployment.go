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

package testenv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	ginkgotypes "github.com/onsi/ginkgo/v2/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	wait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	enterpriseApiV3 "github.com/splunk/splunk-operator/api/enterprise/v3"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
)

// Deployment simply represents the deployment (Standalone, clustered, etc.) we create on the testenv
type Deployment struct {
	name         string
	testenv      *TestCaseEnv
	cleanupFuncs []cleanupFunc
	testTimeout  time.Duration
	// teardownCtx is an optional parent context for cleanup operations.
	// When set (typically to a Ginkgo SpecContext via SetTeardownContext),
	// per-cleanup deadlines derive from it so that NodeTimeout cancellation
	// propagates cleanly into in-flight Delete/poll calls.
	teardownCtx context.Context
}

// SetTeardownContext sets the parent context used by subsequent Teardown
// cleanup operations. Callers (typically AfterEach blocks) should pass the
// Ginkgo SpecContext so cleanup respects NodeTimeout.
func (d *Deployment) SetTeardownContext(ctx context.Context) {
	d.teardownCtx = ctx
}

// cleanupParentCtx returns the parent context for cleanup operations.
// Falls back to context.Background() when SetTeardownContext was not called.
func (d *Deployment) cleanupParentCtx() context.Context {
	if d.teardownCtx != nil {
		return d.teardownCtx
	}
	return context.Background()
}

// GetName returns this deployment name
func (d *Deployment) GetName() string {
	return d.name
}

// GetTimeout returns deployment name
func (d *Deployment) GetTimeout() time.Duration {
	return d.testTimeout
}

func (d *Deployment) pushCleanupFunc(fn cleanupFunc) {
	d.cleanupFuncs = append(d.cleanupFuncs, fn)
}

func (d *Deployment) popCleanupFunc() (cleanupFunc, error) {
	if len(d.cleanupFuncs) == 0 {
		return nil, fmt.Errorf("cleanupFuncs is empty")
	}

	fn := d.cleanupFuncs[len(d.cleanupFuncs)-1]
	d.cleanupFuncs = d.cleanupFuncs[:len(d.cleanupFuncs)-1]

	return fn, nil
}

// writeKubectlDiag runs a kubectl command and writes its combined output to
// fileName. It is best-effort: a non-zero exit (e.g. no previous container to
// dump) still records whatever kubectl printed plus the error, so the artifact
// documents the attempt rather than silently vanishing. Errors are logged, never
// returned, so diagnostic collection never blocks teardown.
func (d *Deployment) writeKubectlDiag(fileName string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), KubectlExecTimeout)
	defer cancel()
	// CombinedOutput so kubectl's stderr (the actual reason, e.g. "previous
	// terminated container not found") lands in the artifact too.
	output, err := exec.CommandContext(ctx, "kubectl", args...).CombinedOutput()
	if err != nil {
		output = append(output, []byte(fmt.Sprintf("\n[kubectl %s exited with error: %v]\n", strings.Join(args, " "), err))...)
	}
	d.writeDiagnostic(fileName, output)
}

// writeDiagnosticFile publishes only complete, closed diagnostic output. The
// owner-only temporary file shares the destination directory so rename is atomic
// and never follows a destination symlink. A failed capture cannot publish a
// partial log. Hidden temporary files are excluded by the artifact collector.
func writeDiagnosticFile(fileName string, output io.Reader) error {
	file, err := os.CreateTemp(filepath.Dir(fileName), ".diagnostic-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := io.Copy(file, output); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), fileName)
}

// writeDiagnostic records publication failures without interrupting teardown.
func (d *Deployment) writeDiagnostic(fileName string, output []byte) {
	if err := writeDiagnosticFile(fileName, bytes.NewReader(output)); err != nil {
		d.testenv.Log.Error(err, fmt.Sprintf("Failed to write log file %s", fileName))
		return
	}
	d.testenv.Log.Info(fmt.Sprintf("Finished writing log to file %s", fileName))
}

// Keep this command on one line in the diagnostic error footer. Each required
// capture contributes to its final status while later captures still run. The
// stderr log is optional until Splunk starts; a present but unreadable file is
// still a failed capture.
const containerArtifactDiagnosticCommand = "collection_rc=0; echo '===== splunk-container.state ====='; " +
	"cat \"${CONTAINER_ARTIFACT_DIR:-/opt/container_artifact}/splunk-container.state\" 2>&1 || collection_rc=1; " +
	"echo; echo '===== ansible logs (tail) ====='; " +
	"tail -n 500 \"${CONTAINER_ARTIFACT_DIR:-/opt/container_artifact}\"/*.log 2>&1 || collection_rc=1; " +
	"echo; echo '===== splunkd_stderr.log (tail) ====='; " +
	"if [ -e /opt/splunk/var/log/splunk/splunkd_stderr.log ]; then " +
	"tail -n 200 /opt/splunk/var/log/splunk/splunkd_stderr.log 2>&1 || collection_rc=1; " +
	"else echo 'splunkd_stderr.log has not been produced'; fi; exit \"${collection_rc}\""

// Teardown teardowns the deployment resources
func (d *Deployment) Teardown() error {

	// Formatted string for pod logs
	podLogFile := "%s-%s.log"
	splunkdLogFile := "%s-%s-splunkd.log"

	// On a failed/timed-out spec, collect crash diagnostics (previous-container
	// logs, pod describe, namespace events) that plain `kubectl logs` on the
	// current container can't show. Gated on the spec's failure state — which
	// includes SpecStateTimedout, the state a NodeTimeout produces — so passing
	// specs don't pay the extra wall clock. These *.log files are picked up by
	// the CI artifact collector alongside the regular pod logs.
	collectDiag := ginkgotypes.SpecState(ginkgo.CurrentSpecReport().State).Is(ginkgotypes.SpecStateFailureStates)
	ns := d.testenv.GetName()

	// Saving Operator and Splunk Pod Logs to File
	podNames := DumpGetPods(d.testenv.GetName())
	//podNames = append(podNames, GetOperatorPodName(d.testenv.GetName()))
	for _, podName := range podNames {
		if len(podName) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), KubectlExecTimeout)
		output, err := exec.CommandContext(ctx, "kubectl", "logs", "-n", d.testenv.GetName(), podName).Output()
		cancel()
		if err != nil {
			d.testenv.Log.Error(err, fmt.Sprintf("Failed to get logs from Pod %s", podName))
		} else {
			logFileName := fmt.Sprintf(podLogFile, d.GetName(), podName)
			d.testenv.Log.Info(fmt.Sprintf("Writing %s Pod logs to file %s ", podName, logFileName))
			d.writeDiagnostic(logFileName, output)
		}

		// splunkd.log lives inside the container filesystem and is never
		// written to stdout, so `kubectl logs` above never captures it.
		// Pull it separately via exec -- best-effort, since a crash-looping
		// pod may not have a live container to exec into.
		splunkdCtx, splunkdCancel := context.WithTimeout(context.Background(), KubectlExecTimeout)
		splunkdOutput, splunkdErr := exec.CommandContext(splunkdCtx, "kubectl", "exec", "-n", d.testenv.GetName(), podName, "--", "cat", "/opt/splunk/var/log/splunk/splunkd.log").Output()
		splunkdCancel()
		if splunkdErr != nil {
			d.testenv.Log.Error(splunkdErr, fmt.Sprintf("Failed to get splunkd.log from Pod %s", podName))
		} else {
			splunkdLogFileName := fmt.Sprintf(splunkdLogFile, d.GetName(), podName)
			d.testenv.Log.Info(fmt.Sprintf("Writing %s splunkd.log to file %s ", podName, splunkdLogFileName))
			d.writeDiagnostic(splunkdLogFileName, splunkdOutput)
		}

		if collectDiag {
			// Previous-container logs reveal why a crash-looping pod's prior
			// container instance exited (the current `kubectl logs` only shows
			// the latest, still-starting attempt).
			d.writeKubectlDiag(fmt.Sprintf("%s-%s.previous.log", d.GetName(), podName),
				"logs", "-n", ns, podName, "--previous")
			// Pod describe carries restart counts, Last State (exit code /
			// OOMKilled) and probe-failure events per container.
			d.writeKubectlDiag(fmt.Sprintf("%s-%s.describe.log", d.GetName(), podName),
				"describe", "pod", "-n", ns, podName)
			// In-container provisioning artifacts, none of which reach stdout or
			// the API server: splunk-container.state (the startup probe gates on
			// this reaching running|started before it even curls 8089), the tail
			// of the ansible provisioning logs, and splunkd_stderr.log (a splunkd
			// start/bind failure often lands here and nowhere else). Best-effort
			// exec -- needs a live container.
			d.writeKubectlDiag(fmt.Sprintf("%s-%s.container-artifact.log", d.GetName(), podName),
				"exec", "-n", ns, podName, "--", "bash", "-c", containerArtifactDiagnosticCommand)
		}
	}

	if collectDiag {
		// Namespace events capture kubelet Unhealthy/Killing/BackOff messages
		// (with the offending probe named) that no single pod log records.
		d.writeKubectlDiag(fmt.Sprintf("%s-events.log", d.GetName()),
			"get", "events", "-n", ns, "--sort-by=.lastTimestamp")
	}

	// adding operator pod for each test case, currently this log contains previously run test case operator log
	// we can enhance this to only collect log for this test case

	var err error
	var output []byte
	podName := d.testenv.GetOperatorPodName()
	ctx, cancel := context.WithTimeout(context.Background(), KubectlExecTimeout)
	defer cancel()
	if d.testenv.clusterWideOperator != "true" {
		output, err = exec.CommandContext(ctx, "kubectl", "logs", "-n", d.testenv.GetName(), podName).Output()
	} else {
		output, err = exec.CommandContext(ctx, "kubectl", "logs", "-n", "splunk-operator", podName, "manager").Output()
	}
	if err != nil {
		d.testenv.Log.Error(err, fmt.Sprintf("Failed to get operator logs from Pod %s", podName))
	} else {
		logFileName := fmt.Sprintf(podLogFile, d.GetName(), podName)
		d.testenv.Log.Info(fmt.Sprintf("Writing %s Operator Pod logs to file %s ", podName, logFileName))
		d.writeDiagnostic(logFileName, output)
	}

	if d.testenv.SkipTeardown && d.testenv.debug == "True" {
		d.testenv.Log.Info("deployment teardown is skipped!\n")
		return nil
	}

	// Run cleanups sequentially in LIFO order so dependent CRs are deleted
	// before their dependencies (e.g. SHC/MC before IDX, IDX before CM, CM
	// before LM). Parallel teardown would race finalizers and frequently
	// leave dangling resources when a child CR's deletion depends on its
	// parent still being reconciled.
	var cleanupErr error
	for fn, err := d.popCleanupFunc(); err == nil; fn, err = d.popCleanupFunc() {
		if err := fn(); err != nil {
			d.testenv.Log.Error(err, "Deployment cleanupFunc returns an error. Attempt to continue.\n")
			if cleanupErr == nil {
				cleanupErr = err
			}
		}
	}
	d.testenv.Log.Info("deployment deleted.\n", "name", d.name)
	return cleanupErr
}

// DeployStandalone deploys a Standalone Splunk Enterprise instance on the specified testenv
func (d *Deployment) DeployStandalone(ctx context.Context, name string, LicenseManager string) (*enterpriseApi.Standalone, error) {
	standalone := newStandalone(name, d.testenv.namespace, d.testenv.splunkImage)

	// If license file specified, deploy License Manager
	if LicenseManager != "" && d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return nil, err
		}
		LicenseManager = name

	}
	deployed, err := d.deployCR(ctx, name, standalone)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.Standalone), err
}

// DeployMonitoringConsole deploys MC instance on specified testenv,
// LicenseManagerRef is optional, pass empty string if MC should not be attached to a LM
func (d *Deployment) DeployMonitoringConsole(ctx context.Context, name string, LicenseManagerRef string) (*enterpriseApi.MonitoringConsole, error) {
	mc := newMonitoringConsoleSpec(name, d.testenv.namespace, LicenseManagerRef, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, mc)
	if err != nil {
		return nil, err
	}
	d.testenv.VerifyMonitoringConsoleReady(ctx, d, name, mc)
	return deployed.(*enterpriseApi.MonitoringConsole), err
}

// DeployMonitoringConsoleWithGivenSpec deploys MC instance on specified testenv with given spec
func (d *Deployment) DeployMonitoringConsoleWithGivenSpec(ctx context.Context, ns string, name string, mcSpec enterpriseApi.MonitoringConsoleSpec) (*enterpriseApi.MonitoringConsole, error) {
	mc := newMonitoringConsoleSpecWithGivenSpec(name, ns, mcSpec)
	deployed, err := d.deployCR(ctx, name, mc)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.MonitoringConsole), err
}

// GetInstance retrieves the Standalone, Indexer, Search Head, or License Manager instance
func (d *Deployment) GetInstance(ctx context.Context, name string, instance client.Object) error {
	key := client.ObjectKey{Name: name, Namespace: d.testenv.namespace}

	err := d.testenv.GetKubeClient().Get(ctx, key, instance)
	if err != nil {
		return err
	}
	return nil
}

// streamWithContextGuard runs exec.StreamWithContext in a goroutine so the
// caller returns promptly when ctx is cancelled, even if the underlying SPDY
// connection is stuck in a TLS IO wait that does not respond to context
// cancellation.
func streamWithContextGuard(ctx context.Context, executor remotecommand.Executor, opts remotecommand.StreamOptions) error {
	ch := make(chan error, 1)
	go func() {
		ch <- executor.StreamWithContext(ctx, opts)
	}()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newPodExecExecutor(restConfig *rest.Config, execURL *url.URL) (remotecommand.Executor, error) {
	spdyExecutor, err := remotecommand.NewSPDYExecutor(restConfig, http.MethodPost, execURL)
	if err != nil {
		return nil, err
	}
	websocketExecutor, err := remotecommand.NewWebSocketExecutor(restConfig, http.MethodGet, execURL.String())
	if err != nil {
		return nil, err
	}
	return remotecommand.NewFallbackExecutor(websocketExecutor, spdyExecutor, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
}

// PodExecCommand execute a shell command in the specified pod
func (d *Deployment) PodExecCommand(ctx context.Context, podName string, cmd []string, stdin string, tty bool) (string, string, error) {
	return d.PodExecCommandInNamespace(ctx, podName, d.testenv.namespace, "", cmd, stdin, tty)
}

// PodExecCommandInNamespace executes a shell command in the specified pod within the given
// namespace, rather than the Deployment's own testenv namespace. Needed when attaching to an
// existing environment (see AttachToExistingEnv) where the target pod (e.g. a tenant
// IngestorCluster pod) lives in a different namespace than the operator/testenv.
// PodExecCommandInNamespace execs cmd in a pod. container may be empty on a single-container pod,
// but is mandatory when the pod has sidecars — a real SCS tenant ingestor runs skynet-uf and
// otc-container alongside splunk, and the API server rejects an exec that names no container.
func (d *Deployment) PodExecCommandInNamespace(ctx context.Context, podName string, namespace string, container string, cmd []string, stdin string, tty bool) (string, string, error) {
	pod := &corev1.Pod{}
	key := client.ObjectKey{Name: podName, Namespace: namespace}
	if err := d.testenv.GetKubeClient().Get(ctx, key, pod); err != nil {
		return "", "", err
	}
	gvk, _ := apiutil.GVKForObject(pod, scheme.Scheme)
	restConfig, err := config.GetConfig()
	if err != nil {
		return "", "", err
	}
	//FIXME
	restClient, err := apiutil.RESTClientForGVK(gvk, false, false, restConfig, serializer.NewCodecFactory(scheme.Scheme), http.DefaultClient)
	if err != nil {
		return "", "", err
	}
	execReq := restClient.Post().Resource("pods").Name(podName).Namespace(namespace).SubResource("exec")
	option := &corev1.PodExecOptions{
		Command:   cmd,
		Container: container,
		Stdin:     true,
		Stdout:    true,
		Stderr:    true,
		TTY:       tty,
	}
	if stdin == "" {
		option.Stdin = false
	}
	execReq.VersionedParams(
		option,
		scheme.ParameterCodec,
	)
	exec, err := newPodExecExecutor(restConfig, execReq.URL())
	if err != nil {
		return "", "", err
	}
	stdinReader := strings.NewReader(stdin)
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	err = streamWithContextGuard(ctx, exec, remotecommand.StreamOptions{
		Stdin:  stdinReader,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return stdout.String(), stderr.String(), err
	}
	return stdout.String(), stderr.String(), nil
}

// OperatorPodExecCommand execute a shell command in the specified pod
func (d *Deployment) OperatorPodExecCommand(ctx context.Context, podName string, cmd []string, stdin string, tty bool, containerName string) (string, string, error) {
	pod := &corev1.Pod{}
	d.GetInstance(ctx, podName, pod)
	gvk, _ := apiutil.GVKForObject(pod, scheme.Scheme)
	restConfig, err := config.GetConfig()
	if err != nil {
		return "", "", err
	}
	//FIXME
	restClient, err := apiutil.RESTClientForGVK(gvk, false, false, restConfig, serializer.NewCodecFactory(scheme.Scheme), http.DefaultClient)
	if err != nil {
		return "", "", err
	}

	var execReq *rest.Request
	var option *corev1.PodExecOptions
	var opNamespace string

	if d.testenv.clusterWideOperator != "true" {
		opNamespace = d.testenv.GetName()
		execReq = restClient.Post().Resource("pods").Name(podName).Namespace(opNamespace).SubResource("exec")
		option = &corev1.PodExecOptions{
			Command: cmd,
			Stdin:   true,
			Stdout:  true,
			Stderr:  true,
			TTY:     tty,
		}
	} else {
		opNamespace = "splunk-operator"
		execReq = restClient.Post().
			Resource("pods").
			Name(podName).
			Namespace(opNamespace).
			Param("container", containerName).
			SubResource("exec")
		option = &corev1.PodExecOptions{
			Container: "manager",
			Command:   cmd,
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
			TTY:       tty,
		}
	}

	if stdin == "" {
		option.Stdin = false
	}
	execReq.VersionedParams(
		option,
		scheme.ParameterCodec,
	)
	exec, err := remotecommand.NewSPDYExecutor(restConfig, http.MethodPost, execReq.URL())
	if err != nil {
		return "", "", err
	}
	stdinReader := strings.NewReader(stdin)
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	err = streamWithContextGuard(ctx, exec, remotecommand.StreamOptions{
		Stdin:  stdinReader,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return "", "", err
	}
	return stdout.String(), stderr.String(), nil
}

// DeployLicenseManager deploys the License Manager instance
func (d *Deployment) DeployLicenseManager(ctx context.Context, name string) (*enterpriseApi.LicenseManager, error) {

	if d.testenv.licenseFilePath == "" {
		return nil, fmt.Errorf("no license file path specified")
	}

	lm := newLicenseManager(name, d.testenv.namespace, d.testenv.licenseCMName, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, lm)
	if err != nil {
		return nil, err
	}
	// Verify standalone goes to ready state
	d.testenv.VerifyLicenseManagerReady(ctx, d)

	return deployed.(*enterpriseApi.LicenseManager), err
}

// DeployLicenseMaster deploys the License Master instance
func (d *Deployment) DeployLicenseMaster(ctx context.Context, name string) (*enterpriseApiV3.LicenseMaster, error) {

	if d.testenv.licenseFilePath == "" {
		return nil, fmt.Errorf("no license file path specified")
	}

	lm := newLicenseMaster(name, d.testenv.namespace, d.testenv.licenseCMName, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, lm)
	if err != nil {
		return nil, err
	}
	// Verify standalone goes to ready state
	d.testenv.VerifyLicenseMasterReady(ctx, d)

	return deployed.(*enterpriseApiV3.LicenseMaster), err
}

// DeployClusterManager deploys the Cluster Manager
func (d *Deployment) DeployClusterManager(ctx context.Context, name, LicenseManagerName string, ansibleConfig string) (*enterpriseApi.ClusterManager, error) {
	d.testenv.Log.Info("Deploying Cluster Manager", "name", name, "LicenseRef", LicenseManagerName)
	cm := newClusterManager(name, d.testenv.namespace, LicenseManagerName, ansibleConfig, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, cm)
	if err != nil {
		return nil, err
	}

	// Verify standalone goes to ready state
	d.testenv.VerifyClusterManagerReady(ctx, d)

	return deployed.(*enterpriseApi.ClusterManager), err
}

// DeployClusterMaster deploys the Cluster Master
func (d *Deployment) DeployClusterMaster(ctx context.Context, name, LicenseManagerName string, ansibleConfig string) (*enterpriseApiV3.ClusterMaster, error) {
	d.testenv.Log.Info("Deploying Cluster Master", "name", name, "LicenseRef", LicenseManagerName)
	cm := newClusterMaster(name, d.testenv.namespace, LicenseManagerName, ansibleConfig, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, cm)
	if err != nil {
		return nil, err
	}

	// Verify standalone goes to ready state
	d.testenv.VerifyClusterMasterReady(ctx, d)

	return deployed.(*enterpriseApiV3.ClusterMaster), err
}

// DeployClusterManagerWithSmartStoreIndexes deploys the Cluster Manager with SmartStore indexes
func (d *Deployment) DeployClusterManagerWithSmartStoreIndexes(ctx context.Context, name, LicenseManagerName string, ansibleConfig string, smartstorespec enterpriseApi.SmartStoreSpec) (*enterpriseApi.ClusterManager, error) {
	d.testenv.Log.Info("Deploying Cluster Manager", "name", name)
	cm := newClusterManagerWithGivenIndexes(name, d.testenv.namespace, LicenseManagerName, ansibleConfig, d.testenv.splunkImage, smartstorespec)
	deployed, err := d.deployCR(ctx, name, cm)
	if err != nil {
		return nil, err
	}
	// Verify standalone goes to ready state
	//ClusterManagerReady(ctx, d, d.testenv)

	return deployed.(*enterpriseApi.ClusterManager), err
}

// DeployClusterMasterWithSmartStoreIndexes deploys the Cluster Master with SmartStore indexes
func (d *Deployment) DeployClusterMasterWithSmartStoreIndexes(ctx context.Context, name, LicenseManagerName, ansibleConfig string, smartstorespec enterpriseApi.SmartStoreSpec) (*enterpriseApiV3.ClusterMaster, error) {
	d.testenv.Log.Info("Deploying Cluster Manager", "name", name)
	cm := newClusterMasterWithGivenIndexes(name, d.testenv.namespace, LicenseManagerName, ansibleConfig, d.testenv.splunkImage, smartstorespec)
	deployed, err := d.deployCR(ctx, name, cm)
	if err != nil {
		return nil, err
	}
	// Verify standalone goes to ready state
	//ClusterManagerReady(ctx, d, d.testenv)

	return deployed.(*enterpriseApiV3.ClusterMaster), err
}

// DeployIndexerCluster deploys the Indexer Cluster
func (d *Deployment) DeployIndexerCluster(ctx context.Context, name, LicenseManagerName string, count int, clusterManagerRef string, ansibleConfig string, queue, os corev1.ObjectReference, serviceAccountName string) (*enterpriseApi.IndexerCluster, error) {
	d.testenv.Log.Info("Deploying Indexer Cluster", "name", name, "CM", clusterManagerRef)
	indexer := newIndexerCluster(name, d.testenv.namespace, LicenseManagerName, count, clusterManagerRef, ansibleConfig, d.testenv.splunkImage, queue, os, serviceAccountName)
	pdata, _ := json.Marshal(indexer)
	d.testenv.Log.Info("Indexer Cluster spec", "cr", string(pdata))
	deployed, err := d.deployCR(ctx, name, indexer)
	if err != nil {
		return nil, err
	}

	return deployed.(*enterpriseApi.IndexerCluster), err
}

// DeployIndexerClusterWithGivenSpec deploys an Indexer Cluster with a fully specified spec.
func (d *Deployment) DeployIndexerClusterWithGivenSpec(ctx context.Context, name string, spec enterpriseApi.IndexerClusterSpec) (*enterpriseApi.IndexerCluster, error) {
	d.testenv.Log.Info("Deploying Indexer Cluster with given spec", "name", name)
	idxc := newIndexerClusterWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, idxc)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.IndexerCluster), err
}

// DeployIngestorCluster deploys the Ingestor Cluster
func (d *Deployment) DeployIngestorCluster(ctx context.Context, name string, count int, queue, os corev1.ObjectReference, serviceAccountName string) (*enterpriseApi.IngestorCluster, error) {
	d.testenv.Log.Info("Deploying Ingestor Cluster", "name", name)

	ingestor := newIngestorCluster(name, d.testenv.namespace, count, d.testenv.splunkImage, queue, os, serviceAccountName)
	pdata, _ := json.Marshal(ingestor)

	d.testenv.Log.Info("Ingestor Cluster spec", "cr", string(pdata))
	deployed, err := d.deployCR(ctx, name, ingestor)
	if err != nil {
		return nil, err
	}

	return deployed.(*enterpriseApi.IngestorCluster), err
}

// DeployQueue deploys the queue
func (d *Deployment) DeployQueue(ctx context.Context, name string, queue enterpriseApi.QueueSpec) (*enterpriseApi.Queue, error) {
	d.testenv.Log.Info("Deploying queue", "name", name)

	queueCfg := newQueue(name, d.testenv.namespace, queue)
	pdata, _ := json.Marshal(queueCfg)

	d.testenv.Log.Info("queue spec", "cr", string(pdata))
	deployed, err := d.deployCR(ctx, name, queueCfg)
	if err != nil {
		return nil, err
	}

	return deployed.(*enterpriseApi.Queue), err
}

// DeployObjectStorage deploys the object storage
func (d *Deployment) DeployObjectStorage(ctx context.Context, name string, objStorage enterpriseApi.ObjectStorageSpec) (*enterpriseApi.ObjectStorage, error) {
	d.testenv.Log.Info("Deploying object storage", "name", name)

	objStorageCfg := newObjectStorage(name, d.testenv.namespace, objStorage)
	pdata, _ := json.Marshal(objStorageCfg)

	d.testenv.Log.Info("object storage spec", "cr", string(pdata))
	deployed, err := d.deployCR(ctx, name, objStorageCfg)
	if err != nil {
		return nil, err
	}

	return deployed.(*enterpriseApi.ObjectStorage), err
}

// DeployIngestorClusterWithAdditionalConfiguration deploys the Ingestor Cluster with additional configuration
func (d *Deployment) DeployIngestorClusterWithAdditionalConfiguration(ctx context.Context, ic *enterpriseApi.IngestorCluster) (*enterpriseApi.IngestorCluster, error) {
	d.testenv.Log.Info("Deploying Ingestor Cluster with additional configuration", "name", ic.Name)

	pdata, _ := json.Marshal(ic)

	d.testenv.Log.Info("Ingestor Cluster spec", "cr", string(pdata))
	deployed, err := d.deployCR(ctx, ic.Name, ic)
	if err != nil {
		return nil, err
	}

	return deployed.(*enterpriseApi.IngestorCluster), err
}

// DeploySearchHeadCluster deploys a Search Head Cluster
func (d *Deployment) DeploySearchHeadCluster(ctx context.Context, name, ClusterManagerRef, LicenseManagerName string, ansibleConfig string) (*enterpriseApi.SearchHeadCluster, error) {
	d.testenv.Log.Info("Deploying Search Head Cluster", "name", name)
	sh := newSearchHeadCluster(name, d.testenv.namespace, ClusterManagerRef, LicenseManagerName, ansibleConfig, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, sh)
	if err != nil {
		return deployed.(*enterpriseApi.SearchHeadCluster), err
	}
	//SearchHeadClusterReady(ctx, d, d.testenv)
	return deployed.(*enterpriseApi.SearchHeadCluster), err
}

func (d *Deployment) deployCR(ctx context.Context, name string, cr client.Object) (client.Object, error) {
	d.testenv.injectAWSCredentials(cr)

	// Apply splunk-provision annotations when SPLUNK_PROVISION_ENABLED=true
	if len(d.testenv.splunkProvisionAnnotations) > 0 {
		annotations := cr.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		for k, v := range d.testenv.splunkProvisionAnnotations {
			annotations[k] = v
		}
		cr.SetAnnotations(annotations)
	}

	err := d.testenv.GetKubeClient().Create(ctx, cr)
	if err != nil {
		return nil, err
	}

	// Push the clean up func to delete the cr when done
	d.pushCleanupFunc(func() error {
		d.testenv.Log.Info("Deleting cr", "name", name)
		cleanupCtx, cleanupCancel := context.WithTimeout(d.cleanupParentCtx(), time.Duration(float64(SetupTeardownTimeout)*CleanupGraceFraction))
		defer cleanupCancel()
		err := d.testenv.GetKubeClient().Delete(cleanupCtx, cr)
		if err != nil {
			return err
		}
		if err = wait.PollUntilContextCancel(cleanupCtx, PollInterval, true, func(ctx context.Context) (bool, error) {
			key := client.ObjectKey{Name: name, Namespace: d.testenv.namespace}
			err := d.testenv.GetKubeClient().Get(ctx, key, cr)

			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}); err != nil {
			return err
		}

		return nil
	})

	// Returns once we can retrieve the lm instance
	if err := wait.PollUntilContextTimeout(ctx, PollInterval, DefaultTimeout, true, func(ctx context.Context) (bool, error) {
		key := client.ObjectKey{Name: name, Namespace: d.testenv.namespace}
		err := d.testenv.GetKubeClient().Get(ctx, key, cr)
		if err != nil {

			// Try again
			if errors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}

		return true, nil
	}); err != nil {
		return nil, err
	}

	return cr, nil
}

// UpdateCR method to update existing CR spec
// this function retries CR update for CRUpdateRetryCount (10) times. if it fails it will throw error
// it waits for a second everytime it fails.
func (d *Deployment) UpdateCR(ctx context.Context, cr client.Object) error {

	var err error
	for i := 0; i < CRUpdateRetryCount; i++ {
		namespacedName := types.NamespacedName{Name: cr.GetName(), Namespace: cr.GetNamespace()}
		var cobject client.Object
		kind := cr.GetObjectKind()
		switch kind.GroupVersionKind().Kind {
		case "ConfigMap":
			current := &corev1.ConfigMap{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*corev1.ConfigMap)
			current.Data = ucr.Data
			cobject = current
		case "Secret":
			current := &corev1.Secret{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*corev1.Secret)
			current.Data = ucr.Data
			cobject = current
		case "Standalone":
			current := &enterpriseApi.Standalone{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.Standalone)
			current.Spec = ucr.Spec
			cobject = current
		case "LicenseMaster":
			current := &enterpriseApiV3.LicenseMaster{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApiV3.LicenseMaster)
			current.Spec = ucr.Spec
			cobject = current
		case "LicenseManager":
			current := &enterpriseApi.LicenseManager{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.LicenseManager)
			current.Spec = ucr.Spec
			cobject = current
		case "IndexerCluster":
			current := &enterpriseApi.IndexerCluster{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.IndexerCluster)
			current.Spec = ucr.Spec
			cobject = current
		case "IngestorCluster":
			current := &enterpriseApi.IngestorCluster{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.IngestorCluster)
			current.Spec = ucr.Spec
			cobject = current
		case "Queue":
			current := &enterpriseApi.Queue{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.Queue)
			current.Spec = ucr.Spec
			cobject = current
		case "ObjectStorage":
			current := &enterpriseApi.ObjectStorage{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.ObjectStorage)
			current.Spec = ucr.Spec
			cobject = current
		case "ClusterMaster":
			current := &enterpriseApiV3.ClusterMaster{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApiV3.ClusterMaster)
			current.Spec = ucr.Spec
			cobject = current
		case "ClusterManager":
			current := &enterpriseApi.ClusterManager{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.ClusterManager)
			current.Spec = ucr.Spec
			cobject = current
		case "MonitoringConsole":
			current := &enterpriseApi.MonitoringConsole{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.MonitoringConsole)
			current.Spec = ucr.Spec
			cobject = current
		case "SearchHeadCluster":
			current := &enterpriseApi.SearchHeadCluster{}
			err = d.testenv.GetKubeClient().Get(ctx, namespacedName, current)
			if err != nil {
				return err
			}
			ucr := cr.(*enterpriseApi.SearchHeadCluster)
			current.Spec = ucr.Spec
			cobject = current
		default:
			return fmt.Errorf("unknown custom resource")
		}
		cobject.SetFinalizers(cr.GetFinalizers())
		cobject.SetAnnotations(cr.GetAnnotations())
		cobject.SetLabels(cr.GetLabels())
		err = d.testenv.GetKubeClient().Update(ctx, cobject)
		if err != nil {
			time.Sleep(10 * time.Microsecond)
		} else {
			return nil
		}
	}
	return err
}

// DeleteCR deletes the given CR
func (d *Deployment) DeleteCR(ctx context.Context, cr client.Object) error {

	err := d.testenv.GetKubeClient().Delete(ctx, cr)
	return err
}

// DeploySingleSiteCluster deploys a LM and Indexer Cluster (SHC optional)
func (d *Deployment) DeploySingleSiteCluster(ctx context.Context, name string, indexerReplicas int, shc bool) error {

	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Enable LM to be tested
		if strings.Contains(name, "master") {
			// Deploy the License Master
			_, err := d.DeployLicenseMaster(ctx, name)
			if err != nil {
				return err
			}
		} else {
			// Deploy the License Manager
			_, err := d.DeployLicenseManager(ctx, name)
			if err != nil {
				return err
			}
		}

		LicenseManager = name
	}

	if strings.Contains(name, "master") {
		// Deploy the Cluster Master
		_, err := d.DeployClusterMaster(ctx, name, LicenseManager, "")
		if err != nil {
			return err
		}
	} else {
		// Deploy the Cluster Manager
		_, err := d.DeployClusterManager(ctx, name, LicenseManager, "")
		if err != nil {
			return err
		}
	}

	// Deploy the Indexer Cluster
	_, err := d.DeployIndexerCluster(ctx, name+"-idxc", LicenseManager, indexerReplicas, name, "", corev1.ObjectReference{}, corev1.ObjectReference{}, "")
	if err != nil {
		return err
	}

	// Deploy the SH Cluster
	if shc {
		_, err = d.DeploySearchHeadCluster(ctx, name+"-shc", name, LicenseManager, "")
		if err != nil {
			return err
		}
	}

	return nil
}

// DeployMultisiteClusterMasterWithSearchHead deploys a LM, Cluster Manager, indexers in multiple sites and SH Clusters
func (d *Deployment) DeployMultisiteClusterMasterWithSearchHead(ctx context.Context, name string, indexerReplicas int, siteCount int) error {

	var LicenseMaster string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Enable LM to be tested
		_, err := d.DeployLicenseMaster(ctx, name)
		if err != nil {
			return err
		}
		LicenseMaster = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`
	_, err := d.DeployClusterMaster(ctx, name, LicenseMaster, defaults)
	if err != nil {
		return err
	}

	d.testenv.VerifyClusterMasterReady(ctx, d)

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-master", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, LicenseMaster, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
		//IndexersReady(ctx, d, d.testenv, site)
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-master")
	_, err = d.DeploySearchHeadCluster(ctx, name+"-shc", name, LicenseMaster, siteDefaults)
	if err != nil {
		return err
	}
	//SearchHeadClusterReady(ctx, d, d.testenv)

	return nil
}

// DeployMultisiteClusterWithSearchHead deploys a LM, Cluster Manager, indexers in multiple sites and SH Clusters
func (d *Deployment) DeployMultisiteClusterWithSearchHead(ctx context.Context, name string, indexerReplicas int, siteCount int) error {

	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Enable LM to be tested
		if strings.Contains(name, "master") {
			// Deploy the License Master
			_, err := d.DeployLicenseMaster(ctx, name)
			if err != nil {
				return err
			}
		} else {
			// Deploy the License Manager
			_, err := d.DeployLicenseManager(ctx, name)
			if err != nil {
				return err
			}
		}

		LicenseManager = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`
	_, err := d.DeployClusterManager(ctx, name, LicenseManager, defaults)
	if err != nil {
		return err
	}

	d.testenv.VerifyClusterManagerReady(ctx, d)

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-manager", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, LicenseManager, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
		//IndexersReady(ctx, d, d.testenv, site)
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-manager")
	_, err = d.DeploySearchHeadCluster(ctx, name+"-shc", name, LicenseManager, siteDefaults)
	if err != nil {
		return err
	}
	//SearchHeadClusterReady(ctx, d, d.testenv)

	return nil
}

// DeployMultisiteCluster deploys a LM, Cluster Manager, and indexers in multiple sites
func (d *Deployment) DeployMultisiteCluster(ctx context.Context, name string, indexerReplicas int, siteCount int) error {

	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return err
		}

		LicenseManager = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`
	_, err := d.DeployClusterManager(ctx, name, LicenseManager, defaults)
	if err != nil {
		return err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-manager", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, LicenseManager, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
	}

	return nil
}

// DeployStandaloneWithLMaster deploys a Standalone Splunk Enterprise instance with License Master on the specified testenv
func (d *Deployment) DeployStandaloneWithLMaster(ctx context.Context, name string) (*enterpriseApi.Standalone, error) {
	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseMaster(ctx, name)
		if err != nil {
			return nil, err
		}
		LicenseManager = name
	}

	standalone := newStandaloneWithLM(name, d.testenv.namespace, LicenseManager, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, standalone)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.Standalone), err
}

// DeployStandaloneWithLM deploys a Standalone Splunk Enterprise instance with License Manager on the specified testenv
func (d *Deployment) DeployStandaloneWithLM(ctx context.Context, name string) (*enterpriseApi.Standalone, error) {
	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return nil, err
		}
		LicenseManager = name
	}

	standalone := newStandaloneWithLM(name, d.testenv.namespace, LicenseManager, d.testenv.splunkImage)
	deployed, err := d.deployCR(ctx, name, standalone)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.Standalone), err
}

// DeployStandaloneWithGivenSpec deploys a Standalone with the given spec
func (d *Deployment) DeployStandaloneWithGivenSpec(ctx context.Context, name string, spec enterpriseApi.StandaloneSpec) (*enterpriseApi.Standalone, error) {
	standalone := newStandaloneWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, standalone)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.Standalone), err
}

// DeployStandaloneWithGivenSmartStoreSpec deploys a Standalone with the given SmartStore spec
func (d *Deployment) DeployStandaloneWithGivenSmartStoreSpec(ctx context.Context, name string, smartStoreSpec enterpriseApi.SmartStoreSpec) (*enterpriseApi.Standalone, error) {

	spec := enterpriseApi.StandaloneSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "IfNotPresent",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
		},
		SmartStore: smartStoreSpec,
	}

	standalone := newStandaloneWithSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, standalone)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.Standalone), err
}

// DeployMultisiteClusterWithSearchHeadAndIndexes deploys a LM, Cluster Manager, indexers in multiple sites and SH Clusters
func (d *Deployment) DeployMultisiteClusterWithSearchHeadAndIndexes(ctx context.Context, name string, indexerReplicas int, siteCount int, indexesSecret string, smartStoreSpec enterpriseApi.SmartStoreSpec) error {

	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return err
		}

		LicenseManager = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`
	_, err := d.DeployClusterManagerWithSmartStoreIndexes(ctx, name, LicenseManager, defaults, smartStoreSpec)
	if err != nil {
		return err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-manager", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, LicenseManager, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-manager")
	_, err = d.DeploySearchHeadCluster(ctx, name+"-shc", name, LicenseManager, siteDefaults)
	return err
}

// DeployMultisiteClusterMasterWithSearchHeadAndIndexes deploys a LM, Cluster Master, indexers in multiple sites and SH Clusters
func (d *Deployment) DeployMultisiteClusterMasterWithSearchHeadAndIndexes(ctx context.Context, name string, indexerReplicas int, siteCount int, indexesSecret string, smartStoreSpec enterpriseApi.SmartStoreSpec) error {

	var LicenseManager string

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseMaster(ctx, name)
		if err != nil {
			return err
		}

		LicenseManager = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`
	_, err := d.DeployClusterMasterWithSmartStoreIndexes(ctx, name, LicenseManager, defaults, smartStoreSpec)
	if err != nil {
		return err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-master", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, LicenseManager, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-master")
	_, err = d.DeploySearchHeadCluster(ctx, name+"-shc", name, LicenseManager, siteDefaults)
	return err
}

// DeployClusterManagerWithGivenSpec deploys the Cluster Manager with given SPEC
func (d *Deployment) DeployClusterManagerWithGivenSpec(ctx context.Context, name string, spec enterpriseApi.ClusterManagerSpec) (*enterpriseApi.ClusterManager, error) {
	d.testenv.Log.Info("Deploying Cluster Manager", "name", name)
	cm := newClusterManagerWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, cm)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.ClusterManager), err
}

// DeployClusterMasterWithGivenSpec deploys the Cluster Master with given SPEC
func (d *Deployment) DeployClusterMasterWithGivenSpec(ctx context.Context, name string, spec enterpriseApiV3.ClusterMasterSpec) (*enterpriseApiV3.ClusterMaster, error) {
	d.testenv.Log.Info("Deploying Cluster Master", "name", name)
	cm := newClusterMasterWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, cm)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApiV3.ClusterMaster), err
}

// DeploySearchHeadClusterWithGivenSpec deploys a Search Head Cluster
func (d *Deployment) DeploySearchHeadClusterWithGivenSpec(ctx context.Context, name string, spec enterpriseApi.SearchHeadClusterSpec) (*enterpriseApi.SearchHeadCluster, error) {
	d.testenv.Log.Info("Deploying Search Head Cluster", "name", name)
	indexer := newSearchHeadClusterWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, indexer)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.SearchHeadCluster), err
}

// DeployLicenseManagerWithGivenSpec deploys the License Manager with given SPEC
func (d *Deployment) DeployLicenseManagerWithGivenSpec(ctx context.Context, name string, spec enterpriseApi.LicenseManagerSpec) (*enterpriseApi.LicenseManager, error) {
	d.testenv.Log.Info("Deploying License Manager", "name", name)
	lm := newLicenseManagerWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, lm)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApi.LicenseManager), err
}

// DeployLicenseMasterWithGivenSpec deploys the License Master with given SPEC
func (d *Deployment) DeployLicenseMasterWithGivenSpec(ctx context.Context, name string, spec enterpriseApiV3.LicenseMasterSpec) (*enterpriseApiV3.LicenseMaster, error) {
	d.testenv.Log.Info("Deploying License Master", "name", name)
	lm := newLicenseMasterWithGivenSpec(name, d.testenv.namespace, spec)
	deployed, err := d.deployCR(ctx, name, lm)
	if err != nil {
		return nil, err
	}
	return deployed.(*enterpriseApiV3.LicenseMaster), err
}

// DeploySingleSiteClusterWithGivenAppFrameworkSpec deploys Indexer Cluster (LM, SHC optional) with app framework spec
func (d *Deployment) DeploySingleSiteClusterWithGivenAppFrameworkSpec(ctx context.Context, name string, indexerReplicas int, shc bool, appFrameworkSpecIdxc enterpriseApi.AppFrameworkSpec, appFrameworkSpecShc enterpriseApi.AppFrameworkSpec, mcName string, licenseManager string) (*enterpriseApi.ClusterManager, *enterpriseApi.IndexerCluster, *enterpriseApi.SearchHeadCluster, error) {

	cm := &enterpriseApi.ClusterManager{}
	idxc := &enterpriseApi.IndexerCluster{}
	sh := &enterpriseApi.SearchHeadCluster{}

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	// Deploy the Cluster Manager
	cmSpec := enterpriseApi.ClusterManagerSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
		},
		AppFrameworkConfig: appFrameworkSpecIdxc,
	}
	cm, err := d.DeployClusterManagerWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return cm, idxc, sh, err
	}

	// Deploy the Indexer Cluster
	idxc, err = d.DeployIndexerCluster(ctx, name+"-idxc", licenseManager, indexerReplicas, name, "", corev1.ObjectReference{}, corev1.ObjectReference{}, "")
	if err != nil {
		return cm, idxc, sh, err
	}

	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterManagerRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
		},
		Replicas:           3,
		AppFrameworkConfig: appFrameworkSpecShc,
	}

	pdata, _ := json.Marshal(shSpec)
	d.testenv.Log.Info("Search Head Spec", "cr", pdata)

	if shc {
		sh, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	return cm, idxc, sh, nil
}

// DeploySingleSiteClusterMasterWithGivenAppFrameworkSpec deploys Indexer Cluster (LM, SHC optional) with app framework spec
func (d *Deployment) DeploySingleSiteClusterMasterWithGivenAppFrameworkSpec(ctx context.Context, name string, indexerReplicas int, shc bool, appFrameworkSpecIdxc enterpriseApi.AppFrameworkSpec, appFrameworkSpecShc enterpriseApi.AppFrameworkSpec, mcName string, licenseMaster string) (*enterpriseApiV3.ClusterMaster, *enterpriseApi.IndexerCluster, *enterpriseApi.SearchHeadCluster, error) {

	cm := &enterpriseApiV3.ClusterMaster{}
	idxc := &enterpriseApi.IndexerCluster{}
	sh := &enterpriseApi.SearchHeadCluster{}

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseMaster(ctx, name)
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	// Deploy the Cluster Master
	cmSpec := enterpriseApiV3.ClusterMasterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseMasterRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
		},
		AppFrameworkConfig: appFrameworkSpecIdxc,
	}
	cm, err := d.DeployClusterMasterWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return cm, idxc, sh, err
	}

	// Deploy the Indexer Cluster
	idxc, err = d.DeployIndexerCluster(ctx, name+"-idxc", licenseMaster, indexerReplicas, name, "", corev1.ObjectReference{}, corev1.ObjectReference{}, "")
	if err != nil {
		return cm, idxc, sh, err
	}

	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterMasterRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseMasterRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
		},
		Replicas:           3,
		AppFrameworkConfig: appFrameworkSpecShc,
	}

	pdata, _ := json.Marshal(shSpec)
	d.testenv.Log.Info("Search Head Spec", "cr", pdata)

	if shc {
		sh, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	return cm, idxc, sh, nil
}

// DeployMultisiteClusterWithSearchHeadAndAppFramework deploys cluster-manager, indexers in multiple sites (SHC LM Optional) with app framework spec
func (d *Deployment) DeployMultisiteClusterWithSearchHeadAndAppFramework(ctx context.Context, name string, indexerReplicas int, siteCount int, appFrameworkSpecIdxc enterpriseApi.AppFrameworkSpec, appFrameworkSpecShc enterpriseApi.AppFrameworkSpec, shc bool, mcName string, licenseManager string) (*enterpriseApi.ClusterManager, *enterpriseApi.IndexerCluster, *enterpriseApi.SearchHeadCluster, error) {

	cm := &enterpriseApi.ClusterManager{}
	idxc := &enterpriseApi.IndexerCluster{}
	sh := &enterpriseApi.SearchHeadCluster{}

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, licenseManager)
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`

	// Cluster Manager Spec
	cmSpec := enterpriseApi.ClusterManagerSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: defaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
		},
		AppFrameworkConfig: appFrameworkSpecIdxc,
	}

	cm, err := d.DeployClusterManagerWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return cm, idxc, sh, err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-manager", siteName)
		idxc, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, licenseManager, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-manager")
	// Deploy the SH Cluster
	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: siteDefaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterManagerRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
			// LivenessInitialDelaySeconds:  int32(delaySeconds),
			// ReadinessInitialDelaySeconds: int32(delaySeconds),
		},
		Replicas:           3,
		AppFrameworkConfig: appFrameworkSpecShc,
	}
	if shc {
		sh, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return cm, idxc, sh, err
		}
	}
	return cm, idxc, sh, nil
}

// DeployMultisiteClusterMasterWithSearchHeadAndAppFramework deploys cluster-master in multiple sites (SHC LM Optional) with app framework spec
func (d *Deployment) DeployMultisiteClusterMasterWithSearchHeadAndAppFramework(ctx context.Context, name string, indexerReplicas int, siteCount int, appFrameworkSpecIdxc enterpriseApi.AppFrameworkSpec, appFrameworkSpecShc enterpriseApi.AppFrameworkSpec, shc bool, mcName string, licenseMaster string) (*enterpriseApiV3.ClusterMaster, *enterpriseApi.IndexerCluster, *enterpriseApi.SearchHeadCluster, error) {

	cm := &enterpriseApiV3.ClusterMaster{}
	idxc := &enterpriseApi.IndexerCluster{}
	sh := &enterpriseApi.SearchHeadCluster{}

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseMaster(ctx, licenseMaster)
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`

	// Cluster Manager Spec
	cmSpec := enterpriseApiV3.ClusterMasterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: defaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseMasterRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
		},
		AppFrameworkConfig: appFrameworkSpecIdxc,
	}

	cm, err := d.DeployClusterMasterWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return cm, idxc, sh, err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-master", siteName)
		idxc, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, licenseMaster, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return cm, idxc, sh, err
		}
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-master")
	// Deploy the SH Cluster
	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: siteDefaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterMasterRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseMasterRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: mcName,
			},
			// LivenessInitialDelaySeconds:  int32(delaySeconds),
			// ReadinessInitialDelaySeconds: int32(delaySeconds),
		},
		Replicas:           3,
		AppFrameworkConfig: appFrameworkSpecShc,
	}
	if shc {
		sh, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return cm, idxc, sh, err
		}
	}
	return cm, idxc, sh, nil
}

// DeploySingleSiteClusterWithGivenMonitoringConsole deploys Indexer Cluster (LM, SHC optional) with given Monitoring Console
func (d *Deployment) DeploySingleSiteClusterWithGivenMonitoringConsole(ctx context.Context, name string, indexerReplicas int, shc bool, monitoringConsoleName string) error {

	licenseManager := ""

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return err
		}

		licenseManager = name
	}

	// Deploy the Cluster Manager
	cmSpec := enterpriseApi.ClusterManagerSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
	}
	_, err := d.DeployClusterManagerWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return err
	}

	// Deploy the Indexer Cluster
	_, err = d.DeployIndexerCluster(ctx, name+"-idxc", licenseManager, indexerReplicas, name, "", corev1.ObjectReference{}, corev1.ObjectReference{}, "")
	if err != nil {
		return err
	}

	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterManagerRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
		Replicas: 3,
	}
	if shc {
		_, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return err
		}
	}

	return nil
}

// DeploySingleSiteClusterMasterWithGivenMonitoringConsole deploys Indexer Cluster (LM, SHC optional) with given Monitoring Console
func (d *Deployment) DeploySingleSiteClusterMasterWithGivenMonitoringConsole(ctx context.Context, name string, indexerReplicas int, shc bool, monitoringConsoleName string) error {

	licenseMaster := ""

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseMaster(ctx, name)
		if err != nil {
			return err
		}

		licenseMaster = name
	}

	// Deploy the Cluster Master
	cmSpec := enterpriseApiV3.ClusterMasterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseMasterRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
	}
	_, err := d.DeployClusterMasterWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return err
	}

	// Deploy the Indexer Cluster
	_, err = d.DeployIndexerCluster(ctx, name+"-idxc", licenseMaster, indexerReplicas, name, "", corev1.ObjectReference{}, corev1.ObjectReference{}, "")
	if err != nil {
		return err
	}

	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterMasterRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseMasterRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
		Replicas: 3,
	}
	if shc {
		_, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return err
		}
	}

	return nil
}

// DeployMultisiteClusterWithMonitoringConsole deploys Cluster Manager, Indexers in multiple sites (SHC LM Optional) with Monitoring Console
func (d *Deployment) DeployMultisiteClusterWithMonitoringConsole(ctx context.Context, name string, indexerReplicas int, siteCount int, monitoringConsoleName string, shc bool) error {

	licenseManager := ""

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseManager(ctx, name)
		if err != nil {
			return err
		}

		licenseManager = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`

	// Cluster Manager Spec
	cmSpec := enterpriseApi.ClusterManagerSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: defaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
	}

	_, err := d.DeployClusterManagerWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-manager", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, licenseManager, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-manager")
	// Deploy the SH Cluster
	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: siteDefaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterManagerRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseManager,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
		Replicas: 3,
	}
	if shc {
		_, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return err
		}
	}
	return nil
}

// DeployMultisiteClusterMasterWithMonitoringConsole deploys Cluster Master, Indexers in multiple sites (SHC LM Optional) with Monitoring Console
func (d *Deployment) DeployMultisiteClusterMasterWithMonitoringConsole(ctx context.Context, name string, indexerReplicas int, siteCount int, monitoringConsoleName string, shc bool) error {

	licenseMaster := ""

	// If license file specified, deploy License Manager
	if d.testenv.licenseFilePath != "" {
		// Deploy the License Manager
		_, err := d.DeployLicenseMaster(ctx, name)
		if err != nil {
			return err
		}

		licenseMaster = name
	}

	// Deploy the Cluster Manager
	defaults := `splunk:
  multisite_master: localhost
  all_sites: site1,site2,site3
  site: site1
  multisite_replication_factor_origin: 1
  multisite_replication_factor_total: 2
  multisite_search_factor_origin: 1
  multisite_search_factor_total: 2
  idxc:
    search_factor: 2
    replication_factor: 2
`

	// Cluster Master Spec
	cmSpec := enterpriseApiV3.ClusterMasterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: defaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
	}

	_, err := d.DeployClusterMasterWithGivenSpec(ctx, name, cmSpec)
	if err != nil {
		return err
	}

	// Deploy indexer sites
	for site := 1; site <= siteCount; site++ {
		siteName := fmt.Sprintf("site%d", site)
		siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: %s
`, name, "cluster-master", siteName)
		_, err := d.DeployIndexerCluster(ctx, name+"-"+siteName, licenseMaster, indexerReplicas, name, siteDefaults, corev1.ObjectReference{}, corev1.ObjectReference{}, "")
		if err != nil {
			return err
		}
	}

	siteDefaults := fmt.Sprintf(`splunk:
  multisite_master: splunk-%s-%s-service
  site: site0
`, name, "cluster-master")
	// Deploy the SH Cluster
	shSpec := enterpriseApi.SearchHeadClusterSpec{
		CommonSplunkSpec: enterpriseApi.CommonSplunkSpec{
			Defaults: siteDefaults,
			CommonWorkloadSpec: enterpriseApi.CommonWorkloadSpec{
				Spec: enterpriseApi.Spec{
					ImagePullPolicy: "Always",
					Image:           d.testenv.splunkImage,
				},
				Volumes: []corev1.Volume{},
			},
			ClusterMasterRef: corev1.ObjectReference{
				Name: name,
			},
			LicenseManagerRef: corev1.ObjectReference{
				Name: licenseMaster,
			},
			MonitoringConsoleRef: corev1.ObjectReference{
				Name: monitoringConsoleName,
			},
		},
		Replicas: 3,
	}
	if shc {
		_, err = d.DeploySearchHeadClusterWithGivenSpec(ctx, name+"-shc", shSpec)
		if err != nil {
			return err
		}
	}
	return nil
}

// GetConfigMap retrieves a ConfigMap by name in the deployment's namespace.
func (d *Deployment) GetConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := d.testenv.GetKubeClient().Get(ctx, client.ObjectKey{Name: name, Namespace: d.testenv.namespace}, cm)
	if err != nil {
		return nil, err
	}
	return cm, nil
}

// GetAndDeleteCR fetches a CR by name and deletes it, returning any error encountered.
func GetAndDeleteCR(ctx context.Context, deployment *Deployment, obj client.Object, instanceName string) error {
	if err := deployment.GetInstance(ctx, instanceName, obj); err != nil {
		return fmt.Errorf("unable to get instance %s: %w", instanceName, err)
	}
	if err := deployment.DeleteCR(ctx, obj); err != nil {
		return fmt.Errorf("unable to delete instance %s: %w", instanceName, err)
	}
	return nil
}
