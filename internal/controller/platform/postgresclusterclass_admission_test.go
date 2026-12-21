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

package controller

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	platform "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	pgfixture "github.com/splunk/splunk-operator/internal/testutil/postgres"
	"github.com/splunk/splunk-operator/pkg/config"
	"github.com/splunk/splunk-operator/pkg/splunk/validation"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

const (
	classLifecycleNamespace = "class-lifecycle"
	outsideWatchNamespace   = "outside-watch"
	classTestFinalizer      = "example.com/test-cleanup"
)

func loadPostgresCRD(t *testing.T, resourceName string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "crd", "bases", "platform.splunk.com_"+resourceName+".yaml"))
	require.NoError(t, err)
	crd := new(apiextensionsv1.CustomResourceDefinition)
	require.NoError(t, yaml.Unmarshal(data, crd))
	return crd
}

func startPostgresClassEnvtest(t *testing.T, crds ...*apiextensionsv1.CustomResourceDefinition) (client.Client, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the local API-server regression")
	}
	environment := &envtest.Environment{CRDs: crds, ErrorIfCRDPathMissing: true}
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, platform.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, authorizationv1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return c, cfg
}

func newClassFixture(name string) *platform.PostgresClusterClass {
	return &platform.PostgresClusterClass{
		Name: name,
		Spec: platform.PostgresClusterClassSpec{
			Provisioner: "postgresql.cnpg.io",
			CNPG:        &platform.CNPGConfig{},
			Config: &platform.PostgresClusterClassConfig{
				Instances:       new(int32(3)),
				Storage:         new(resource.MustParse("1Gi")),
				PostgresVersion: new("17"),
			},
		},
	}
}

func newClassClusterFixture(namespace, name, className string) *platform.PostgresCluster {
	return &platform.PostgresCluster{
		Name:      name,
		Namespace: namespace,
		Spec:      platform.PostgresClusterSpec{Class: className, Images: pgfixture.Images()},
	}
}

func installPostgresClassWebhook(t *testing.T, c client.Client, createNamespace string) *admissionv1.ValidatingWebhookConfiguration {
	t.Helper()
	featuregatetesting.SetFeatureGatesDuringTest(t, config.DefaultMutableFeatureGate, featuregatetesting.FeatureOverrides{
		config.PostgresController: true, config.ValidationWebhook: true,
	})
	handler := validation.NewWebhookServer(validation.WebhookServerOptions{
		ValidatorLayers: []validation.ValidatorLayer{validation.DefaultValidators},
		Client:          c,
	})
	server := httptest.NewTLSServer(http.HandlerFunc(handler.HandleValidate))
	t.Cleanup(server.Close)
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "webhook", "manifests.yaml"))
	require.NoError(t, err)
	webhook := new(admissionv1.ValidatingWebhookConfiguration)
	require.NoError(t, yaml.Unmarshal(data, webhook))
	webhook.Name = "postgres-class-lifecycle-test"
	for i := range webhook.Webhooks {
		webhook.Webhooks[i].ClientConfig = testWebhookClientConfig(server)
		// Mirror namespace-scoped Helm: CREATE is selected, class DELETE is global.
		webhook.Webhooks[i].NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": createNamespace}}
	}
	require.NoError(t, c.Create(t.Context(), webhook))
	return webhook
}

func testWebhookClientConfig(server *httptest.Server) admissionv1.WebhookClientConfig {
	return admissionv1.WebhookClientConfig{
		URL:      new(server.URL + "/validate"),
		CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
	}
}

func TestPostgresClusterClassSchema(t *testing.T) {
	ctx := t.Context()
	c, _ := startPostgresClassEnvtest(t, loadPostgresCRD(t, "postgresclusters"), loadPostgresCRD(t, "postgresclusterclasses"))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{Name: classLifecycleNamespace}))
	class := newClassFixture("schema-class")
	cluster := newClassClusterFixture(classLifecycleNamespace, "orders", class.Name)
	require.NoError(t, c.Create(ctx, class))
	require.NoError(t, c.Create(ctx, cluster))

	t.Run("CRD requires outer spec even without admission", func(t *testing.T) {
		for _, kind := range []string{"PostgresClusterClass", "PostgresCluster"} {
			for _, null := range []bool{false, true} {
				obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": platform.GroupVersion.String(), "kind": kind, "metadata": map[string]any{"name": "missing-spec"}}}
				if kind == "PostgresCluster" {
					obj.SetNamespace(cluster.Namespace)
				}
				if null {
					obj.Object["spec"] = nil
				}
				err := c.Create(ctx, obj)
				require.ErrorContains(t, err, "spec: Required value")
			}
		}
	})
	t.Run("CRD rejects whole spec removal", func(t *testing.T) {
		for _, original := range []client.Object{class, cluster} {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(platform.GroupVersion.WithKind("PostgresCluster"))
			if original == class {
				obj.SetKind("PostgresClusterClass")
			} else {
				obj.SetKind("PostgresCluster")
			}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), obj))
			unstructured.RemoveNestedField(obj.Object, "spec")
			require.ErrorContains(t, c.Update(ctx, obj), "spec: Required value")
		}
	})
	t.Run("CRD rejects clearing and switching cluster class", func(t *testing.T) {
		for _, value := range []any{"", "replacement", nil} {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(platform.GroupVersion.WithKind("PostgresCluster"))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), obj))
			require.NoError(t, unstructured.SetNestedField(obj.Object, value, "spec", "class"))
			require.Error(t, c.Update(ctx, obj))
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(platform.GroupVersion.WithKind("PostgresCluster"))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), obj))
		unstructured.RemoveNestedField(obj.Object, "spec", "class")
		require.ErrorContains(t, c.Update(ctx, obj), "spec.class: Required value")
	})
	t.Run("CRD rejects class spec edits", func(t *testing.T) {
		updated := class.DeepCopy()
		updated.Spec.Config.Instances = new(int32(1))
		require.ErrorContains(t, c.Update(ctx, updated), "immutable")
	})
}

func TestPostgresClusterClassRBAC(t *testing.T) {
	ctx := t.Context()
	c, cfg := startPostgresClassEnvtest(t)
	require.NoError(t, c.Create(ctx, &corev1.Namespace{Name: classLifecycleNamespace}))
	installReaderRole := func(directory, name string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", directory, name))
		require.NoError(t, err)
		documents := strings.Split(string(data), "---")
		require.Len(t, documents, 2)
		role := new(rbacv1.ClusterRole)
		require.NoError(t, yaml.Unmarshal([]byte(documents[0]), role))
		require.NoError(t, c.Create(ctx, role))
		binding := new(rbacv1.ClusterRoleBinding)
		require.NoError(t, yaml.Unmarshal([]byte(documents[1]), binding))
		binding.Subjects[0].Namespace = classLifecycleNamespace
		require.NoError(t, c.Create(ctx, binding))
	}
	readerConfig := rest.CopyConfig(cfg)
	readerConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + classLifecycleNamespace + ":controller-manager"}
	reader, err := client.New(readerConfig, client.Options{Scheme: c.Scheme()})
	require.NoError(t, err)
	// A namespaced Role cannot grant access to a cluster-scoped ClusterIssuer.
	require.NoError(t, c.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "issuer-reads", Namespace: classLifecycleNamespace}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"cert-manager.io"}, Resources: []string{"clusterissuers"}, Verbs: []string{"get", "list", "watch"}}}}))
	require.NoError(t, c.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "issuer-reads", Namespace: classLifecycleNamespace}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "issuer-reads"}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "controller-manager", Namespace: classLifecycleNamespace}}}))
	readAllowed := func(group, resource, verb string) bool {
		t.Helper()
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{Group: group, Resource: resource, Verb: verb},
			},
		}
		require.NoError(t, reader.Create(ctx, review))
		return review.Status.Allowed
	}
	require.False(t, readAllowed("cert-manager.io", "clusterissuers", "get"))
	installReaderRole("rbac", "namespace_reader.yaml")
	for _, verb := range []string{"get", "list", "watch"} {
		require.Eventually(t, func() bool {
			return readAllowed("cert-manager.io", "clusterissuers", verb)
		}, 15*time.Second, 100*time.Millisecond, "namespace-scoped reconciliation needs cluster-scoped %s access to ClusterIssuer", verb)
	}
	require.Eventually(t, func() bool {
		return readAllowed(platform.GroupVersion.Group, "postgresclusterclasses", "get")
	}, 15*time.Second, 100*time.Millisecond, "reconciliation and admission need to read the referenced class")
	// The standard namespace-scoped release must not expose full clusters globally.
	require.False(t, readAllowed(platform.GroupVersion.Group, "postgresclusters", "list"))
	installReaderRole("webhook", "class_reference_reader.yaml")
	require.Eventually(t, func() bool {
		return readAllowed(platform.GroupVersion.Group, "postgresclusters", "list")
	}, 15*time.Second, 100*time.Millisecond, "opt-in admission must be able to inspect every namespace")
}

func TestPostgresClusterClassAdmission(t *testing.T) {
	ctx := t.Context()
	c, cfg := startPostgresClassEnvtest(t, loadPostgresCRD(t, "postgresclusters"), loadPostgresCRD(t, "postgresclusterclasses"))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{Name: classLifecycleNamespace}))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{Name: outsideWatchNamespace}))
	class := newClassFixture("lifecycle-shared")
	class.Labels = map[string]string{"lifecycle": "used"}
	require.NoError(t, c.Create(ctx, class))
	cluster := newClassClusterFixture(classLifecycleNamespace, "orders", class.Name)
	require.NoError(t, c.Create(ctx, cluster))
	terminating := newClassFixture("terminating-class")
	terminating.Finalizers = []string{classTestFinalizer}
	require.NoError(t, c.Create(ctx, terminating))
	require.NoError(t, c.Delete(ctx, terminating))
	ownerWebhook := installPostgresClassWebhook(t, c, classLifecycleNamespace)
	require.Eventually(t, func() bool {
		err := c.Delete(ctx, class, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "still references this class")
	}, 15*time.Second, 100*time.Millisecond, "class DELETE admission must be active")

	t.Run("referenced class deletion and recreation blocked", func(t *testing.T) {
		require.ErrorContains(t, c.Delete(ctx, class), "still references this class")
		replacement := class.DeepCopy()
		replacement.ResourceVersion = ""
		replacement.UID = ""
		replacement.Spec.Config.Instances = new(int32(1))
		require.True(t, apierrors.IsAlreadyExists(c.Create(ctx, replacement)))
	})
	t.Run("collection deletion preserves referenced class", func(t *testing.T) {
		require.Error(t, c.DeleteAllOf(ctx, &platform.PostgresClusterClass{}, client.MatchingLabels{"lifecycle": "used"}))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(class), new(platform.PostgresClusterClass)))
	})
	t.Run("metadata changes allowed", func(t *testing.T) {
		current := new(platform.PostgresClusterClass)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(class), current))
		current.Annotations = map[string]string{"team": "payments"}
		require.NoError(t, c.Update(ctx, current))
	})
	t.Run("new reference needs a live class", func(t *testing.T) {
		for _, test := range []struct{ name, message string }{
			{"missing-class", "not found"}, {terminating.Name, "is terminating"},
		} {
			obj := newClassClusterFixture(classLifecycleNamespace, "new-"+test.name, test.name)
			err := c.Create(ctx, obj)
			require.ErrorContains(t, err, "spec.class")
			require.ErrorContains(t, err, test.message)
			obj.Spec.Class = class.Name
			require.NoError(t, c.Create(ctx, obj), "changing only the class must make the fixture valid")
			require.NoError(t, c.Delete(ctx, obj))
		}
	})
	t.Run("class deletion protects references outside the CREATE selector without identifying them", func(t *testing.T) {
		outsideClass := newClassFixture("outside-class")
		require.NoError(t, c.Create(ctx, outsideClass))
		outside := newClassClusterFixture(outsideWatchNamespace, "private-reference", outsideClass.Name)
		// Outside the selected namespace, the same missing-class CREATE bypasses admission.
		missing := outside.DeepCopy()
		missing.Spec.Class = "missing-class"
		require.NoError(t, c.Create(ctx, missing, client.DryRunAll))

		// A platform caller can delete classes without permission to read tenant clusters.
		const roleName = "class-deleter"
		require.NoError(t, c.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: roleName},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{platform.GroupVersion.Group}, Resources: []string{"postgresclusterclasses"}, Verbs: []string{"delete"}}},
		}))
		require.NoError(t, c.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: roleName},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: roleName},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: roleName}},
		}))
		callerConfig := rest.CopyConfig(cfg)
		callerConfig.Impersonate = rest.ImpersonationConfig{UserName: roleName}
		caller, err := client.New(callerConfig, client.Options{Scheme: c.Scheme()})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return caller.Delete(ctx, outsideClass, client.DryRunAll) == nil
		}, 15*time.Second, 100*time.Millisecond, "an unused class should be deletable by this caller")

		require.NoError(t, c.Create(ctx, outside))
		require.True(t, apierrors.IsForbidden(caller.Get(ctx, client.ObjectKeyFromObject(outside), new(platform.PostgresCluster))))
		matches := new(platform.PostgresClusterList)
		require.NoError(t, c.List(ctx, matches, client.MatchingFields{"spec.class": outsideClass.Name}, client.Limit(100)))
		require.Len(t, matches.Items, 1, "the unrelated cluster in the watched namespace must be filtered out")
		require.Equal(t, client.ObjectKeyFromObject(outside), client.ObjectKeyFromObject(&matches.Items[0]))
		denial := caller.Delete(ctx, outsideClass, client.DryRunAll)
		require.ErrorContains(t, denial, "a PostgresCluster still references this class")
		require.NotContains(t, denial.Error(), outside.Namespace)
		require.NotContains(t, denial.Error(), outside.Name)
		require.NoError(t, c.Delete(ctx, outside))
		require.NoError(t, caller.Delete(ctx, outsideClass))
	})
	t.Run("unused class can be deleted and recreated", func(t *testing.T) {
		unused := newClassFixture("unused-class")
		unused.Labels = map[string]string{"lifecycle": "unused"}
		require.NoError(t, c.Create(ctx, unused))
		changed := unused.DeepCopy()
		changed.Spec.Config.Instances = new(int32(1))
		require.ErrorContains(t, c.Update(ctx, changed), "immutable")
		oldUID := unused.UID
		require.NoError(t, c.Delete(ctx, unused, client.DryRunAll))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(unused), unused))
		require.NoError(t, c.DeleteAllOf(ctx, &platform.PostgresClusterClass{}, client.MatchingLabels{"lifecycle": "unused"}))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(unused), new(platform.PostgresClusterClass))))
		changed.ResourceVersion = ""
		changed.UID = ""
		require.NoError(t, c.Create(ctx, changed))
		require.NotEqual(t, oldUID, changed.UID)
	})
	t.Run("protection remains when reconciliation is disabled", func(t *testing.T) {
		featuregatetesting.SetFeatureGateDuringTest(t, config.DefaultMutableFeatureGate, config.PostgresController, false)
		require.ErrorContains(t, c.Delete(ctx, class), "still references")
	})
	t.Run("class remains in use until cluster finalization completes", func(t *testing.T) {
		class := newClassFixture("finalizing-class")
		require.NoError(t, c.Create(ctx, class))
		cluster := newClassClusterFixture(classLifecycleNamespace, "finalizing-cluster", class.Name)
		cluster.Finalizers = []string{classTestFinalizer}
		require.NoError(t, c.Create(ctx, cluster))
		require.NoError(t, c.Delete(ctx, cluster))
		require.ErrorContains(t, c.Delete(ctx, class), "still references")
		current := new(platform.PostgresCluster)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), current))
		require.NotNil(t, current.DeletionTimestamp)
		current.Finalizers = nil
		require.NoError(t, c.Update(ctx, current))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cluster), new(platform.PostgresCluster))))
		require.NoError(t, c.Delete(ctx, class))
	})
	t.Run("class deletion depends only on the owning release", func(t *testing.T) {
		unused := newClassFixture("unused-with-secondary-release")
		usedOutside := newClassFixture("used-by-secondary-release")
		require.NoError(t, c.Create(ctx, unused))
		require.NoError(t, c.Create(ctx, usedOutside))
		outside := newClassClusterFixture(outsideWatchNamespace, "secondary-cluster", usedOutside.Name)
		require.NoError(t, c.Create(ctx, outside))
		probe := newClassClusterFixture(outsideWatchNamespace, "secondary-probe", usedOutside.Name)
		require.NoError(t, c.Create(ctx, probe, client.DryRunAll))

		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "secondary webhook unavailable", http.StatusServiceUnavailable)
		}))
		t.Cleanup(server.Close)
		secondary := ownerWebhook.DeepCopy()
		secondary.ObjectMeta = metav1.ObjectMeta{Name: "secondary-postgres-class-test"}
		for i := range secondary.Webhooks {
			webhook := &secondary.Webhooks[i]
			webhook.ClientConfig = testWebhookClientConfig(server)
			webhook.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] = outsideWatchNamespace
			// Match the chart when the release opts out of class DELETE ownership.
			for j := range webhook.Rules {
				rule := &webhook.Rules[j]
				if slices.Contains(rule.Operations, admissionv1.Delete) {
					rule.Resources = slices.DeleteFunc(rule.Resources, func(resource string) bool {
						return resource == "postgresclusterclasses"
					})
				}
			}
		}
		require.NoError(t, c.Create(ctx, secondary))
		require.Eventually(t, func() bool {
			err := c.Create(ctx, probe, client.DryRunAll)
			return err != nil && strings.Contains(err.Error(), "failed calling webhook")
		}, 15*time.Second, 100*time.Millisecond, "the second release must be active and fail closed for its own CREATE requests")
		require.NoError(t, c.Delete(ctx, unused))
		require.ErrorContains(t, c.Delete(ctx, usedOutside), "still references this class")
	})
}

func TestPostgresClusterClassCRDUpgrade(t *testing.T) {
	ctx := t.Context()
	clusterCRD := loadPostgresCRD(t, "postgresclusters")
	oldCRD := clusterCRD.DeepCopy()
	for i := range oldCRD.Spec.Versions {
		oldCRD.Spec.Versions[i].SelectableFields = nil
	}
	c, _ := startPostgresClassEnvtest(t, oldCRD, loadPostgresCRD(t, "postgresclusterclasses"))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{Name: classLifecycleNamespace}))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{Name: outsideWatchNamespace}))
	class := newClassFixture("paged-class")
	require.NoError(t, c.Create(ctx, class))
	for i := range 100 {
		padding := newClassClusterFixture(outsideWatchNamespace, fmt.Sprintf("padding-%03d", i), "other")
		require.NoError(t, c.Create(ctx, padding))
	}
	outside := newClassClusterFixture(outsideWatchNamespace, "zz-reference", class.Name)
	require.NoError(t, c.Create(ctx, outside))
	installPostgresClassWebhook(t, c, classLifecycleNamespace)

	selector := client.MatchingFields{"spec.class": class.Name}
	err := c.List(ctx, new(platform.PostgresClusterList), selector)
	require.True(t, apierrors.IsBadRequest(err), "the old CRD must reject the field selector: %v", err)
	firstPage := new(platform.PostgresClusterList)
	require.NoError(t, c.List(ctx, firstPage, client.Limit(100)))
	require.NotEmpty(t, firstPage.Continue)
	for _, item := range firstPage.Items {
		require.NotEqual(t, class.Name, item.Spec.Class)
	}
	require.Eventually(t, func() bool {
		err := c.Delete(ctx, class, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "still references this class")
	}, 15*time.Second, 100*time.Millisecond, "class DELETE must follow the continuation token before the upgrade")
	unused := newClassFixture("unpinned-class")
	require.NoError(t, c.Create(ctx, unused))
	require.NoError(t, c.Delete(ctx, unused), "deleting an unused class must complete the scan")

	storedCRD := new(apiextensionsv1.CustomResourceDefinition)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(clusterCRD), storedCRD))
	storedCRD.Spec = clusterCRD.Spec
	require.NoError(t, c.Update(ctx, storedCRD))
	matches := new(platform.PostgresClusterList)
	require.Eventually(t, func() bool {
		return c.List(ctx, matches, selector) == nil
	}, 15*time.Second, 100*time.Millisecond, "the generated CRD must support the class selector")
	require.Len(t, matches.Items, 1)
	require.Equal(t, outside.UID, matches.Items[0].UID, "the selector must find the reference persisted before the upgrade")
	require.ErrorContains(t, c.Delete(ctx, class, client.DryRunAll), "still references this class")
	require.NoError(t, c.Delete(ctx, outside))
	require.NoError(t, c.Delete(ctx, class))
}
