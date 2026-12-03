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

package authorization

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const managerAccount = "splunk-operator-controller-manager"

func renderOperatorRBAC(ctx context.Context, tempDir, installer string, clusterWide bool) (string, []unstructured.Unstructured, error) {
	const namespace = "authorization-system"
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return "", nil, fmt.Errorf("locate repository root: %w", err)
	}
	var rendered []byte
	switch installer {
	case "helm":
		rendered, err = runRBACRenderer(ctx, "helm", "template", "authorization", filepath.Join(root, "helm-chart", "splunk-operator"),
			"--namespace", namespace, "--set", "splunkOperator.clusterWideAccess="+strconv.FormatBool(clusterWide))
	case "kustomize":
		rendered, err = renderKustomizeRBAC(ctx, root, filepath.Join(tempDir, "config"), namespace, clusterWide)
	default:
		return "", nil, fmt.Errorf("unknown RBAC installer %q", installer)
	}
	if err != nil {
		return "", nil, err
	}
	objects, err := decodeOperatorRBAC(rendered, installer, namespace)
	if err != nil {
		return "", nil, err
	}
	return namespace, objects, nil
}

func renderKustomizeRBAC(ctx context.Context, root, config, namespace string, clusterWide bool) ([]byte, error) {
	binary := os.Getenv("SOK_RBAC_TEST_KUSTOMIZE")
	if binary == "" {
		return nil, errors.New("set SOK_RBAC_TEST_KUSTOMIZE to the pinned Kustomize v5.4.3 binary")
	}
	if !filepath.IsAbs(binary) {
		binary = filepath.Join(root, binary)
	}
	if err := os.CopyFS(config, os.DirFS(filepath.Join(root, "config"))); err != nil {
		return nil, fmt.Errorf("copy Kustomize config: %w", err)
	}
	if err := prepareKustomizeConfig(config, namespace, clusterWide); err != nil {
		return nil, err
	}
	return runRBACRenderer(ctx, binary, "build", filepath.Join(config, "default"))
}

func prepareKustomizeConfig(config, namespace string, clusterWide bool) error {
	variant := "namespace"
	if clusterWide {
		variant = "cluster"
	}
	// Mirror the release target's variant selection in the disposable copy.
	for _, directory := range []string{"default", "rbac"} {
		data, err := os.ReadFile(filepath.Join(config, directory, "kustomization-"+variant+".yaml"))
		if err != nil {
			return err
		}
		if directory == "default" {
			data = bytes.ReplaceAll(data, []byte("namespace: splunk-operator"), []byte("namespace: "+namespace))
		}
		if err := os.WriteFile(filepath.Join(config, directory, "kustomization.yaml"), data, 0600); err != nil {
			return err
		}
	}
	if clusterWide {
		return nil
	}
	for _, name := range []string{"role.yaml", "role_binding.yaml"} {
		path := filepath.Join(config, "rbac", name)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		data = bytes.ReplaceAll(data, []byte("ClusterRole"), []byte("Role"))
		if err := os.WriteFile(path, data, 0600); err != nil {
			return err
		}
	}
	return nil
}

func decodeOperatorRBAC(rendered []byte, installer, namespace string) ([]unstructured.Unstructured, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(rendered), 4096)
	var objects []unstructured.Unstructured
	foundManager := false
	for {
		var object unstructured.Unstructured
		if err := decoder.Decode(&object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode %s manifests: %w", installer, err)
		}
		switch object.GetKind() {
		case "Deployment":
			if object.GetName() != managerAccount {
				continue
			}
			setHelmReleaseNamespace(&object, installer, namespace)
			if err := checkManagerIdentity(&object, installer, namespace); err != nil {
				return nil, err
			}
			foundManager = true
			continue
		case "Role", "RoleBinding", "ServiceAccount":
			setHelmReleaseNamespace(&object, installer, namespace)
		case "ClusterRole", "ClusterRoleBinding":
		default:
			continue
		}
		objects = append(objects, object)
	}
	if len(objects) == 0 {
		return nil, fmt.Errorf("%s rendered no RBAC objects", installer)
	}
	if !foundManager {
		return nil, fmt.Errorf("%s rendered no controller manager Deployment", installer)
	}
	return objects, nil
}

func setHelmReleaseNamespace(object *unstructured.Unstructured, installer, namespace string) {
	if installer == "helm" && object.GetNamespace() == "" {
		object.SetNamespace(namespace)
	}
}

func checkManagerIdentity(deployment *unstructured.Unstructured, installer, namespace string) error {
	deploymentNamespace := deployment.GetNamespace()
	account, _, err := unstructured.NestedString(deployment.Object, "spec", "template", "spec", "serviceAccountName")
	if err != nil {
		return fmt.Errorf("read %s controller Deployment ServiceAccount: %w", installer, err)
	}
	if deploymentNamespace != namespace || account != managerAccount {
		return fmt.Errorf("%s controller Deployment uses namespace %q and ServiceAccount %q, want %s/%s", installer, deploymentNamespace, account, namespace, managerAccount)
	}
	return nil
}

func runRBACRenderer(ctx context.Context, binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	output, err := exec.CommandContext(ctx, binary, args...).Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return nil, fmt.Errorf("render with %s %v: %w\n%s", binary, args, err, exitError.Stderr)
		}
		return nil, fmt.Errorf("render with %s %v: %w", binary, args, err)
	}
	return output, nil
}
