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
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const otherNamespace = "authorization-other"

func TestRenderedOperatorAuthorization(t *testing.T) {
	if os.Getenv("SOK_RBAC_TEST_KUSTOMIZE") == "" {
		t.Skip("run make test-rbac-authorization")
	}
	for _, installer := range []string{"helm", "kustomize"} {
		for _, mode := range []struct {
			name        string
			clusterWide bool
		}{
			{name: "namespace"},
			{name: "cluster", clusterWide: true},
		} {
			t.Run(installer+"/"+mode.name, func(t *testing.T) {
				namespace, objects, err := renderOperatorRBAC(t.Context(), t.TempDir(), installer, mode.clusterWide)
				require.NoError(t, err)
				cfg := startAuthorizationEnvtest(t)
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				admin, err := kubernetes.NewForConfig(cfg)
				require.NoError(t, err)
				installOperatorPolicy(t, ctx, cfg, admin, namespace, objects)

				subject := rest.ImpersonationConfig{
					UserName: "system:serviceaccount:" + namespace + ":" + managerAccount,
					Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + namespace},
				}
				checkManagerAccess(t, ctx, admin, subject, namespace, mode.clusterWide, policyResourceNames(t, objects))
				checkSecretScope(t, ctx, cfg, admin, subject, mode.clusterWide)
			})
		}
	}
}

func startAuthorizationEnvtest(t *testing.T) *rest.Config {
	t.Helper()
	useExistingCluster := false
	environment := &envtest.Environment{UseExistingCluster: &useExistingCluster}
	environment.ControlPlane.GetAPIServer().Configure().Set("authorization-mode", "RBAC")
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	address, err := url.Parse(cfg.Host)
	require.NoError(t, err)
	require.True(t, net.ParseIP(address.Hostname()).IsLoopback(), "expected a local envtest API server")
	cfg.QPS, cfg.Burst = 100, 200
	return cfg
}

func installOperatorPolicy(t *testing.T, ctx context.Context, cfg *rest.Config, admin kubernetes.Interface, namespace string, objects []unstructured.Unstructured) {
	t.Helper()
	namespaces := map[string]bool{namespace: true, otherNamespace: true}
	for _, object := range objects {
		if ns := object.GetNamespace(); ns != "" {
			namespaces[ns] = true
		}
	}
	for name := range namespaces {
		_, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	policyClient, err := client.New(cfg, client.Options{})
	require.NoError(t, err)
	for _, kind := range []string{"ServiceAccount", "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding"} {
		for i := range objects {
			if object := &objects[i]; object.GetKind() == kind {
				require.NoError(t, policyClient.Create(ctx, object), "install %s %s/%s", kind, object.GetNamespace(), object.GetName())
			}
		}
	}
	_, err = admin.CoreV1().ServiceAccounts(namespace).Get(ctx, managerAccount, metav1.GetOptions{})
	require.NoError(t, err, "find the rendered controller ServiceAccount")
}

func policyResourceNames(t *testing.T, objects []unstructured.Unstructured) []string {
	t.Helper()
	names := map[string]struct{}{"authorization-test": {}}
	for _, object := range objects {
		if object.GetKind() != "Role" && object.GetKind() != "ClusterRole" {
			continue
		}
		rules, _, err := unstructured.NestedSlice(object.Object, "rules")
		require.NoError(t, err)
		for _, rule := range rules {
			resourceNames, _, err := unstructured.NestedStringSlice(rule.(map[string]any), "resourceNames")
			require.NoError(t, err)
			for _, name := range resourceNames {
				names[name] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	slices.Sort(result)
	return result
}

func checkManagerAccess(t *testing.T, ctx context.Context, admin kubernetes.Interface, subject rest.ImpersonationConfig, namespace string, clusterWide bool, resourceNames []string) {
	t.Helper()
	// Independent of the rendered rules. Extra grants must not change these expectations.
	type permission struct {
		group       string
		resource    string
		subresource string
		namespaces  []string
		verbs       []string
		allowed     bool
	}
	checks := []permission{
		{resource: "secrets", namespaces: []string{namespace}, verbs: []string{"get", "list", "watch", "create", "update", "delete"}, allowed: true},
		{resource: "serviceaccounts", namespaces: []string{namespace}, verbs: []string{"get", "list", "watch"}, allowed: true},
		{group: "enterprise.splunk.com", resource: "noahclusters", namespaces: []string{namespace}, verbs: []string{"get", "list", "watch"}, allowed: true},
		{group: "enterprise.splunk.com", resource: "indexerclusters", subresource: "status", namespaces: []string{namespace}, verbs: []string{"get", "update", "patch"}, allowed: true},
		{group: "coordination.k8s.io", resource: "leases", namespaces: []string{namespace}, verbs: []string{"get", "create", "update"}, allowed: true},
		{resource: "events", namespaces: []string{namespace}, verbs: []string{"create", "patch"}, allowed: true},
		{resource: "secrets", namespaces: []string{otherNamespace}, verbs: []string{"get", "list", "watch", "create", "update", "delete"}, allowed: clusterWide},
		{resource: "serviceaccounts", namespaces: []string{otherNamespace}, verbs: []string{"get", "list", "watch"}, allowed: clusterWide},
		{group: "enterprise.splunk.com", resource: "noahclusters", namespaces: []string{otherNamespace}, verbs: []string{"get", "list", "watch"}, allowed: clusterWide},
		{resource: "secrets", namespaces: []string{metav1.NamespaceAll}, verbs: []string{"list", "watch"}, allowed: clusterWide},
		{resource: "serviceaccounts", namespaces: []string{metav1.NamespaceAll}, verbs: []string{"list", "watch"}, allowed: clusterWide},
		{group: "enterprise.splunk.com", resource: "noahclusters", namespaces: []string{metav1.NamespaceAll}, verbs: []string{"list", "watch"}, allowed: clusterWide},
		{group: "enterprise.splunk.com", resource: "noahclusters", namespaces: []string{namespace, otherNamespace}, verbs: []string{"create", "update", "patch", "delete"}},
		{group: rbacv1.GroupName, resource: "rolebindings", namespaces: []string{namespace, otherNamespace}, verbs: []string{"create", "patch", "update"}},
		{group: rbacv1.GroupName, resource: "clusterrolebindings", namespaces: []string{""}, verbs: []string{"create", "patch", "update"}},
		{resource: "serviceaccounts", subresource: "token", namespaces: []string{namespace, otherNamespace}, verbs: []string{"create"}},
		{resource: "endpoints", namespaces: []string{namespace, otherNamespace}, verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
		{resource: "endpoints", namespaces: []string{metav1.NamespaceAll}, verbs: []string{"list", "watch"}},
		{group: "coordination.k8s.io", resource: "leases", namespaces: []string{namespace}, verbs: []string{"list", "watch", "patch", "delete"}},
		{group: "coordination.k8s.io", resource: "leases", namespaces: []string{otherNamespace}, verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
		{group: "coordination.k8s.io", resource: "leases", namespaces: []string{metav1.NamespaceAll}, verbs: []string{"list", "watch"}},
	}
	var allows, denials []authorizationv1.ResourceAttributes
	for _, spec := range checks {
		for _, ns := range spec.namespaces {
			for _, verb := range spec.verbs {
				action := authorizationv1.ResourceAttributes{Namespace: ns, Group: spec.group, Resource: spec.resource, Subresource: spec.subresource, Verb: verb}
				if spec.allowed {
					allows = append(allows, action)
					continue
				}
				denials = append(denials, action)
				// A grant restricted by resourceNames can deny an unnamed request while allowing a named one.
				if verb != "create" || spec.subresource != "" {
					for _, name := range resourceNames {
						action.Name = name
						denials = append(denials, action)
					}
				}
			}
		}
	}
	for _, action := range allows {
		err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			return subjectAllowed(ctx, admin, subject, action)
		})
		require.NoError(t, err, "required access to %+v", action)
	}
	// Additional bindings can reach the authorizer after the required ones.
	stableUntil := time.Now().Add(500 * time.Millisecond)
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		for _, action := range denials {
			allowed, err := subjectAllowed(ctx, admin, subject, action)
			if err != nil {
				return false, err
			}
			if allowed {
				return false, fmt.Errorf("unexpected access to %+v", action)
			}
		}
		return time.Now().After(stableUntil), nil
	}))
}

func subjectAllowed(ctx context.Context, admin kubernetes.Interface, subject rest.ImpersonationConfig, action authorizationv1.ResourceAttributes) (bool, error) {
	result, err := admin.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: subject.UserName, Groups: subject.Groups, ResourceAttributes: &action,
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	if result.Status.EvaluationError != "" {
		return false, fmt.Errorf("evaluate subject access: %s", result.Status.EvaluationError)
	}
	return result.Status.Allowed, nil
}

func checkSecretScope(t *testing.T, ctx context.Context, cfg *rest.Config, admin kubernetes.Interface, subject rest.ImpersonationConfig, clusterWide bool) {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "authorization-test"}}
	_, err := admin.CoreV1().Secrets(otherNamespace).Create(ctx, secret, metav1.CreateOptions{})
	require.NoError(t, err)
	actorConfig := rest.CopyConfig(cfg)
	actorConfig.Impersonate = subject
	actor, err := kubernetes.NewForConfig(actorConfig)
	require.NoError(t, err)
	_, getErr := actor.CoreV1().Secrets(otherNamespace).Get(ctx, secret.Name, metav1.GetOptions{})
	listed, listErr := actor.CoreV1().Secrets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if clusterWide {
		require.NoError(t, getErr)
		require.NoError(t, listErr)
		require.True(t, slices.ContainsFunc(listed.Items, func(item corev1.Secret) bool {
			return item.Namespace == otherNamespace && item.Name == secret.Name
		}), "all-namespace Secret LIST must include the fixture in %s", otherNamespace)
	} else {
		require.True(t, apierrors.IsForbidden(getErr), "expected Forbidden from cross-namespace Secret GET, got %v", getErr)
		require.True(t, apierrors.IsForbidden(listErr), "expected Forbidden from all-namespace Secret LIST, got %v", listErr)
	}
}
