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

package webhook_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	platform "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/config"
	"github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type unavailableClassReferences struct{ client.Reader }

func (unavailableClassReferences) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return apierrors.NewInternalError(errors.New("unable to transform key /registry/platform.splunk.com/postgresclusters/private-tenant/hidden-cluster"))
}

func TestPostgresClusterClassDeletionReferences(t *testing.T) {
	class := &platform.PostgresClusterClass{Name: "shared"}
	for _, tt := range []struct {
		name     string
		clusters []client.Object
		blocked  bool
	}{
		{name: "unused"},
		{name: "other class", clusters: []client.Object{&platform.PostgresCluster{Name: "orders", Namespace: "payments", Spec: platform.PostgresClusterSpec{Class: "other"}}}},
		{name: "reference in another namespace", clusters: []client.Object{&platform.PostgresCluster{Name: "orders", Namespace: "other-namespace", Spec: platform.PostgresClusterSpec{Class: "shared"}}}, blocked: true},
		{name: "finalizing reference", clusters: []client.Object{&platform.PostgresCluster{Name: "orders", Namespace: "payments", DeletionTimestamp: new(metav1.Now()), Finalizers: []string{"platform.splunk.com/cleanup"}, Spec: platform.PostgresClusterSpec{Class: "shared"}}}, blocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := classReferenceReader(tt.clusters...)
			errs := webhook.ValidatePostgresClusterClassDelete(t.Context(), class, reader)
			if !tt.blocked {
				require.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.NotContains(t, errs[0].Detail, "orders")
			assert.Contains(t, errs[0].Detail, "a PostgresCluster still references this class")
			assert.Contains(t, errs[0].Detail, "wait for finalization")
		})
	}
	t.Run("unavailable reader", func(t *testing.T) {
		errs := webhook.ValidatePostgresClusterClassDelete(t.Context(), class, nil)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0].Detail, "without a Kubernetes reader")
	})
	t.Run("failed reference list", func(t *testing.T) {
		errs := webhook.ValidatePostgresClusterClassDelete(t.Context(), class, unavailableClassReferences{})
		require.Len(t, errs, 1)
		assert.Equal(t, field.ErrorTypeInternal, errs[0].Type)
		assert.Equal(t, "could not verify PostgresCluster references", errs[0].Detail)
	})
	t.Run("feature gate disabled", func(t *testing.T) {
		before := config.DefaultMutableFeatureGate.Enabled(config.PostgresController)
		require.NoError(t, config.DefaultMutableFeatureGate.SetFromMap(map[string]bool{string(config.PostgresController): false}))
		t.Cleanup(func() {
			require.NoError(t, config.DefaultMutableFeatureGate.SetFromMap(map[string]bool{string(config.PostgresController): before}))
		})
		reader := classReferenceReader(&platform.PostgresCluster{Name: "orders", Namespace: "payments", Spec: platform.PostgresClusterSpec{Class: "shared"}})
		require.NotEmpty(t, webhook.ValidatePostgresClusterClassDelete(t.Context(), class, reader))
	})
}

func classReferenceReader(objects ...client.Object) client.Reader {
	return newFakeReader().WithIndex(&platform.PostgresCluster{}, "spec.class", func(obj client.Object) []string {
		return []string{obj.(*platform.PostgresCluster).Spec.Class}
	}).WithObjects(objects...).Build()
}

func TestPostgresClusterClassMetadataDoesNotReadIssuer(t *testing.T) {
	class := &platform.PostgresClusterClass{Spec: platform.PostgresClusterClassSpec{Provisioner: "postgresql.cnpg.io", TLS: &platform.PostgresClusterClassTLS{Certificates: &platform.PostgresCertificateConfig{Mode: new(platform.PostgresCertificateModeCertManager), IssuerRef: &platform.CertificateIssuerReference{Name: "removed", Kind: "ClusterIssuer"}}}}}
	updated := class.DeepCopy()
	updated.Finalizers = []string{"example.com/cleanup"}
	require.Empty(t, webhook.ValidatePostgresClusterClassUpdate(updated, class))
}

type pagedClassReferences struct {
	client.Reader
	t                *testing.T
	pages            []platform.PostgresClusterList
	calls            int
	failPage         int
	failErr          error
	cancel           context.CancelFunc
	legacyCRD        bool
	selectorRejected bool
}

func (r *pagedClassReferences) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	r.t.Helper()
	opts := new(client.ListOptions).ApplyOptions(options)
	require.Positive(r.t, opts.Limit)
	require.LessOrEqual(r.t, opts.Limit, int64(100))
	require.Empty(r.t, opts.Namespace, "references must cover every namespace")
	if r.selectorRejected {
		require.Empty(r.t, opts.FieldSelector.String())
	} else {
		require.Equal(r.t, "spec.class=shared", opts.FieldSelector.String())
		if r.legacyCRD {
			require.Empty(r.t, opts.Continue)
			r.selectorRejected = true
			return apierrors.NewBadRequest("field label not supported: spec.class")
		}
	}
	if r.calls == 0 {
		require.Empty(r.t, opts.Continue)
	} else {
		require.Equal(r.t, r.pages[r.calls-1].Continue, opts.Continue)
	}
	r.calls++
	if r.cancel != nil {
		r.cancel()
		return ctx.Err()
	}
	if r.failPage == r.calls {
		return r.failErr
	}
	require.LessOrEqual(r.t, r.calls, len(r.pages), "must stop once a reference is found")
	*list.(*platform.PostgresClusterList) = r.pages[r.calls-1]
	return nil
}

func TestPostgresClusterClassDeletionPages(t *testing.T) {
	class := &platform.PostgresClusterClass{Name: "shared"}
	for _, test := range []struct {
		name      string
		matchPage int
		failPage  int
		failErr   error
		wantCalls int
		wantError string
		legacyCRD bool
	}{
		{name: "stop on first page", matchPage: 1, wantCalls: 1, wantError: "still references this class"},
		{name: "find reference after an empty page", matchPage: 2, wantCalls: 2, wantError: "still references this class"},
		{name: "exhaust every page", wantCalls: 3},
		{name: "fail closed on unrelated bad request", failPage: 1, failErr: apierrors.NewBadRequest("list page unavailable"), wantCalls: 1, wantError: "could not verify PostgresCluster references"},
		{name: "fail closed if selector disappears mid-list", failPage: 2, failErr: apierrors.NewBadRequest("field label not supported: spec.class"), wantCalls: 2, wantError: "could not verify PostgresCluster references"},
		{name: "find later reference before CRD upgrade", legacyCRD: true, matchPage: 2, wantCalls: 2, wantError: "still references this class"},
		{name: "allow unused class before CRD upgrade", legacyCRD: true, wantCalls: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &pagedClassReferences{t: t, failPage: test.failPage, failErr: test.failErr, legacyCRD: test.legacyCRD, pages: make([]platform.PostgresClusterList, 3)}
			for i := range reader.pages {
				if test.legacyCRD {
					reader.pages[i].Items = []platform.PostgresCluster{{Name: "unrelated", Namespace: "payments", Spec: platform.PostgresClusterSpec{Class: "other"}}}
				}
				if i < len(reader.pages)-1 {
					reader.pages[i].Continue = fmt.Sprintf("page-%d", i+2)
				}
			}
			if test.matchPage > 0 {
				reader.pages[test.matchPage-1].Items = append(reader.pages[test.matchPage-1].Items, platform.PostgresCluster{Name: "orders", Namespace: "other-namespace", Spec: platform.PostgresClusterSpec{Class: class.Name}})
			}
			errs := webhook.ValidatePostgresClusterClassDelete(t.Context(), class, reader)
			require.Equal(t, test.wantCalls, reader.calls)
			if test.wantError == "" {
				require.Empty(t, errs)
			} else {
				require.Len(t, errs, 1)
				require.Contains(t, errs[0].Detail, test.wantError)
			}
		})
	}
	t.Run("cancel reference discovery", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reader := &pagedClassReferences{t: t, cancel: cancel}
		errs := webhook.ValidatePostgresClusterClassDelete(ctx, class, reader)
		require.Len(t, errs, 1)
		require.Equal(t, "could not verify PostgresCluster references", errs[0].Detail)
	})
}
