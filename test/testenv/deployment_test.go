// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package testenv

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestNewPodExecExecutorUsesProtocolFallback(t *testing.T) {
	execURL := &url.URL{
		Scheme: "https",
		Host:   "example.invalid",
		Path:   "/api/v1/namespaces/test/pods/postgres/exec",
	}
	executor, err := newPodExecExecutor(&rest.Config{Host: "https://example.invalid"}, execURL)
	if err != nil {
		t.Fatalf("newPodExecExecutor() error = %v", err)
	}
	if _, ok := executor.(*remotecommand.FallbackExecutor); !ok {
		t.Fatalf("newPodExecExecutor() type = %T, want *remotecommand.FallbackExecutor", executor)
	}
}

// Base64 "dGVzdDpmaXh0dXJl" encodes the fake client fixture "test:fixture".
const proxyReaderConfig = `{"auths":{"registry.example":{"auth":"dGVzdDpmaXh0dXJl"}}}`

func TestProxyPullSecret(t *testing.T) {
	t.Setenv("TEST_IMAGE_PULL_REGISTRIES", "registry.example,enterprise.example")
	path := filepath.Join(t.TempDir(), "reader.json")
	for _, tc := range []struct {
		name, config string
		valid        bool
	}{
		{"reader", proxyReaderConfig, true},
		{"Enterprise reader", `{"auths":{"registry.example":{"auth":"fixture"},"enterprise.example":{"auth":"fixture-enterprise-reader"}}}`, true},
		{"empty Enterprise auth", `{"auths":{"registry.example":{"auth":"fixture"},"enterprise.example":{}}}`, false},
		{"wrong host", `{"auths":{"deployer.example":{"auth":"fixture"}}}`, false},
		{"extra deployer", `{"auths":{"registry.example":{"auth":"fixture"},"deployer.example":{"auth":"fixture"}}}`, false},
		{"missing auth", `{"auths":{"registry.example":{}}}`, false},
		{"invalid json", `{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_IMAGE_PULL_CONFIG", path)
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
			kubeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if sa, ok := obj.(*corev1.ServiceAccount); ok && len(sa.ImagePullSecrets) == 0 {
						t.Fatal("service account created without proxy pull secret")
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			env := &TestCaseEnv{kubeClient: kubeClient, kubeAPIReader: kubeClient, namespace: "case", serviceAccountName: "case"}
			err := env.installProxyPullSecret()
			require.Equal(t, tc.valid, err == nil, "install error: %v", err)
			if !tc.valid {
				return
			}
			require.NoError(t, env.createSA())
			require.NoError(t, env.installProxyPullSecret())
			require.NoError(t, env.CreateServiceAccount("smoke-service-account"))
			for _, name := range []string{"default", "case", "smoke-service-account"} {
				sa := &corev1.ServiceAccount{}
				require.NoError(t, env.kubeClient.Get(context.Background(), client.ObjectKey{Namespace: "case", Name: name}, sa))
				require.Equal(t, []corev1.LocalObjectReference{{Name: proxyPullSecret}}, sa.ImagePullSecrets)
			}
			env.SkipTeardown, env.debug = true, "True"
			require.NoError(t, env.Teardown())
			secrets := &corev1.SecretList{}
			require.NoError(t, env.kubeClient.List(context.Background(), secrets))
			require.Empty(t, secrets.Items, "reader Secret survived failed-test cleanup")
		})
	}
	env := &TestCaseEnv{}
	t.Setenv("TEST_IMAGE_PULL_CONFIG", "")
	require.NoError(t, env.installProxyPullSecret())
	t.Setenv("TEST_IMAGE_PULL_CONFIG", path+"-missing")
	require.Error(t, env.installProxyPullSecret(), "missing file accepted")
	require.NoError(t, os.WriteFile(path, []byte(`{"auths":{"":{"auth":"fixture"}}}`), 0600))
	t.Setenv("TEST_IMAGE_PULL_CONFIG", path)
	t.Setenv("TEST_IMAGE_PULL_REGISTRIES", "")
	require.Error(t, env.installProxyPullSecret(), "missing registry allowlist accepted")
}

func TestProxyPullSecretCacheLagAndRaces(t *testing.T) {
	t.Setenv("TEST_IMAGE_PULL_REGISTRIES", "registry.example,enterprise.example")
	path := filepath.Join(t.TempDir(), "reader.json")
	require.NoError(t, os.WriteFile(path, []byte(proxyReaderConfig), 0600))
	t.Setenv("TEST_IMAGE_PULL_CONFIG", path)
	for _, tc := range []struct {
		name, target, action  string
		persistent, forbidden bool
	}{
		{name: "stale cache"},
		{name: "secret creation race", target: proxyPullSecret, action: "create"},
		{name: "default account creation race", target: "default", action: "create"},
		{name: "secret update conflict", target: proxyPullSecret, action: "update"},
		{name: "default account update conflict", target: "default", action: "update"},
		{name: "bounded conflict retries", target: "default", action: "update", persistent: true},
		{name: "forbidden is not retried", target: "default", action: "update", forbidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "case"}, ImagePullSecrets: []corev1.LocalObjectReference{{Name: "existing-reader"}}}
			backing := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
			if tc.target != "default" || tc.action != "create" {
				require.NoError(t, backing.Create(ctx, account))
			}
			if tc.target == proxyPullSecret && tc.action == "update" {
				require.NoError(t, backing.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: proxyPullSecret, Namespace: "case"}}))
			}
			attempts, cachedReads := 0, 0
			race := func(obj client.Object, action string) error {
				if action != tc.action || obj.GetName() != tc.target {
					return nil
				}
				attempts++
				resource := schema.GroupResource{Resource: "fixture"}
				if tc.forbidden {
					return apierrors.NewForbidden(resource, obj.GetName(), nil)
				}
				if attempts > 1 && !tc.persistent {
					return nil
				}
				// Persist the competing write before returning its race/conflict error.
				current := obj.DeepCopyObject().(client.Object)
				if action == "update" {
					require.NoError(t, backing.Get(ctx, client.ObjectKeyFromObject(obj), current))
				}
				current.SetLabels(map[string]string{"actor": "concurrent"})
				if action == "create" {
					if sa, ok := current.(*corev1.ServiceAccount); ok {
						sa.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "concurrent-reader"}}
					}
					require.NoError(t, backing.Create(ctx, current))
					return apierrors.NewAlreadyExists(resource, obj.GetName())
				}
				require.NoError(t, backing.Update(ctx, current))
				return apierrors.NewConflict(resource, obj.GetName(), nil)
			}
			cached := interceptor.NewClient(backing, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if ns, ok := obj.(*corev1.Namespace); ok {
						ns.Status.Phase = corev1.NamespaceActive
						return nil
					}
					cachedReads++
					return apierrors.NewNotFound(schema.GroupResource{Resource: "stale-cache"}, key.Name)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if err := race(obj, "create"); err != nil {
						return err
					}
					return c.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if err := race(obj, "update"); err != nil {
						return err
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			env := &TestCaseEnv{kubeClient: cached, kubeAPIReader: backing, namespace: "case", serviceAccountName: "case"}
			var err error
			if tc.forbidden {
				env, err = NewTestCaseEnv(cached, backing, "case", "fixture", "fixture", "")
			} else {
				err = env.installProxyPullSecret()
			}
			if tc.forbidden {
				require.Nil(t, env)
				require.True(t, apierrors.IsForbidden(err), "error: %v", err)
				require.Equal(t, 1, attempts)
				require.True(t, apierrors.IsNotFound(backing.Get(ctx, client.ObjectKey{Namespace: "case", Name: proxyPullSecret}, &corev1.Secret{})), "failed setup leaked reader Secret")
			} else if tc.persistent {
				require.True(t, apierrors.IsConflict(err), "error: %v", err)
				require.Equal(t, retry.DefaultRetry.Steps, attempts)
			} else {
				require.NoError(t, err)
				sa := &corev1.ServiceAccount{}
				require.NoError(t, backing.Get(ctx, client.ObjectKey{Namespace: "case", Name: "default"}, sa))
				existing := "existing-reader"
				if tc.target == "default" && tc.action == "create" {
					existing = "concurrent-reader"
				}
				require.ElementsMatch(t, []corev1.LocalObjectReference{{Name: proxyPullSecret}, {Name: existing}}, sa.ImagePullSecrets)
				secret := &corev1.Secret{}
				require.NoError(t, backing.Get(ctx, client.ObjectKey{Namespace: "case", Name: proxyPullSecret}, secret))
				require.Equal(t, proxyReaderConfig, string(secret.Data[corev1.DockerConfigJsonKey]))
				if tc.target != "" {
					var obj client.Object = secret
					if tc.target != proxyPullSecret {
						obj = sa
					}
					require.Equal(t, "concurrent", obj.GetLabels()["actor"])
				}
			}
			require.Zero(t, cachedReads, "read/modify/write used the informer cache")
		})
	}
}

func TestProxyPullSecretCleanup(t *testing.T) {
	for _, owned := range []bool{false, true} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: proxyPullSecret, Namespace: "case"}}
		backing := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(secret).Build()
		env, err := AttachToExistingEnv(backing, backing, "case", "fixture")
		require.NoError(t, err)
		env.proxyPullSecretCreated = owned
		cleaned := false
		env.pushCleanupFunc(func() error { cleaned = true; return nil })
		env.kubeClient = interceptor.NewClient(backing, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, obj.GetName(), nil)
		}})
		t.Setenv("TEST_IMAGE_PULL_CONFIG", "fixture")
		if owned {
			t.Setenv("TEST_IMAGE_PULL_CONFIG", "")
		}
		err = env.Teardown()
		if !cleaned || (owned && !apierrors.IsForbidden(err)) || (!owned && err != nil) {
			t.Fatalf("owned=%t, cleanup=%t, err=%v", owned, cleaned, err)
		}
		require.NoError(t, backing.Get(context.Background(), client.ObjectKeyFromObject(secret), secret))
	}
}

func TestContainerArtifactDiagnosticRetainsComponentFailure(t *testing.T) {
	if strings.ContainsAny(containerArtifactDiagnosticCommand, "\r\n") {
		t.Error("diagnostic command must keep the generated error footer on one line")
	}
	for _, tc := range []struct {
		name           string
		missingState   bool
		missingAnsible bool
		stderrState    string
		wantFailure    bool
	}{
		{name: "complete", stderrState: "present"},
		{name: "optional stderr absent", stderrState: "absent"},
		{name: "state read fails before later successful captures", missingState: true, stderrState: "present", wantFailure: true},
		{name: "ansible read fails before later successful stderr", missingAnsible: true, stderrState: "present", wantFailure: true},
		{name: "present stderr read fails", stderrState: "failed", wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := t.TempDir()
			artifactDir := filepath.Join(fixture, "artifacts")
			if err := os.Mkdir(artifactDir, 0700); err != nil {
				t.Fatal(err)
			}
			tailPath, err := exec.LookPath("tail")
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(fixture, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			// The fake kubectl executes the producer's actual final command
			// locally; no Kubernetes API or cluster context is involved.
			if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!/bin/sh\nfor command do :; done\nexec bash -c \"$command\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			// Inject the present-file read error portably: some tail versions
			// accept a directory, and privileged test users can read mode 000.
			tailScript := fmt.Sprintf("#!/bin/sh\nfor last do :; done\nif [ \"$last\" = \"${MOCK_FAILED_TAIL:-}\" ]; then echo 'stderr read failed' >&2; exit 19; fi\nexec %q \"$@\"\n", tailPath)
			if err := os.WriteFile(filepath.Join(bin, "tail"), []byte(tailScript), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MOCK_FAILED_TAIL", "")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CONTAINER_ARTIFACT_DIR", artifactDir)
			if !tc.missingState {
				if err := os.WriteFile(filepath.Join(artifactDir, "splunk-container.state"), []byte("state context\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.missingAnsible {
				if err := os.WriteFile(filepath.Join(artifactDir, "ansible.log"), []byte("ansible context\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stderr := filepath.Join(fixture, "splunkd_stderr.log")
			switch tc.stderrState {
			case "present":
				if err := os.WriteFile(stderr, []byte("later stderr context\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "failed":
				if err := os.WriteFile(stderr, []byte("stderr source"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("MOCK_FAILED_TAIL", stderr)
			}
			// Substitute only the absolute container location to isolate the
			// filesystem while exercising the exact shell control flow.
			command := strings.ReplaceAll(containerArtifactDiagnosticCommand, "/opt/splunk/var/log/splunk/splunkd_stderr.log", stderr)
			diagnostic := filepath.Join(fixture, "diagnostic-output")
			d := &Deployment{testenv: &TestCaseEnv{Log: logr.Discard()}}
			d.writeKubectlDiag(diagnostic, "exec", "-n", "fixture", "pod", "--", "bash", "-c", command)
			content, err := os.ReadFile(diagnostic)
			if err != nil {
				t.Fatal(err)
			}
			text := string(content)
			footer := strings.HasSuffix(text, " exited with error: exit status 1]\n")
			if footer != tc.wantFailure {
				t.Errorf("failure footer = %v, want %v; output: %s", footer, tc.wantFailure, text)
			}
			if tc.stderrState == "present" && !strings.Contains(text, "later stderr context") {
				t.Errorf("later successful capture was lost: %s", text)
			}
			if !tc.missingAnsible && !strings.Contains(text, "ansible context") {
				t.Errorf("Ansible context was lost: %s", text)
			}
			if tc.stderrState == "absent" && !strings.Contains(text, "has not been produced") {
				t.Errorf("optional source disposition was lost: %s", text)
			}
			if tc.wantFailure {
				final := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
				if !strings.HasPrefix(final[len(final)-1], "[kubectl exec ") {
					t.Errorf("footer is not one final program-generated line: %s", text)
				}
			}
		})
	}
}

// diagnosticReadFailure models a capture interrupted after some bytes reached
// the temporary file, without relying on disk quotas or filesystem permissions.
type diagnosticReadFailure struct{}

func (diagnosticReadFailure) Read(p []byte) (int, error) {
	return copy(p, "partial diagnostic"), errors.New("capture interrupted")
}

func TestWriteDiagnosticFileDoesNotPublishPartialCapture(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%v", existing), func(t *testing.T) {
			dir := t.TempDir()
			destination := filepath.Join(dir, "required.log")
			if existing {
				if err := os.WriteFile(destination, []byte("last complete capture"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeDiagnosticFile(destination, diagnosticReadFailure{}); err == nil {
				t.Error("interrupted capture succeeded")
			}
			content, err := os.ReadFile(destination)
			if existing {
				if err != nil {
					t.Fatal(err)
				}
				if string(content) != "last complete capture" {
					t.Errorf("existing capture changed: %q", content)
				}
			} else if !os.IsNotExist(err) {
				t.Errorf("partial capture reached final path: content=%q err=%v", content, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".diagnostic-") {
					t.Errorf("temporary capture leaked: %s", entry.Name())
				}
			}
		})
	}
}

func TestWriteDiagnosticFileReplacesSymlinkWithoutFollowing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "required.log")
	if err := os.Symlink(target, destination); err != nil {
		t.Fatal(err)
	}
	if err := writeDiagnosticFile(destination, strings.NewReader("complete capture")); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "complete capture" {
		t.Errorf("published content = %q", content)
	}
	info, err := os.Lstat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Errorf("published mode = %v, want regular 0600", info.Mode())
	}
	content, err = os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "untouched" {
		t.Errorf("symlink target changed: %q", content)
	}
}

func TestWriteDiagnosticFileCleansUpPublishFailure(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "required.log")
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeDiagnosticFile(destination, strings.NewReader("complete capture")); err == nil {
		t.Error("publishing over a directory succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "required.log" || !entries[0].IsDir() {
		t.Errorf("failed publication left unexpected entries: %v", entries)
	}
}
