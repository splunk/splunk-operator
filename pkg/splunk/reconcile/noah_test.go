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

package reconcile

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	configworkflow "github.com/splunk/splunk-operator/pkg/splunk/workflow/config"
)

func TestResolveNoahDependency(t *testing.T) {
	t.Run("missing dependency is retryable", func(t *testing.T) {
		client := spltest.NewMockClient()
		cr := noahDependencyTestIndexer("missing", 3)

		result := ResolveNoahDependency(t.Context(), client, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)

		assert.Nil(t, result.Runtime)
		assert.Equal(t, enterpriseApi.PhasePending, result.Phase)
		assert.True(t, result.StateKnown)
		assert.NoError(t, result.ReconcileErr)
		assertNoahDependencyCondition(t, cr, metav1.ConditionUnknown, enterpriseApi.ReasonNoahDependencyMissing, 3)
	})

	t.Run("invalid dependency is terminal", func(t *testing.T) {
		client := noahDependencyTestClient(t, map[string][]byte{"wrong-key": []byte(t.Name())})
		cr := noahDependencyTestIndexer("noah", 4)

		result := ResolveNoahDependency(t.Context(), client, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)

		assert.Nil(t, result.Runtime)
		assert.Equal(t, enterpriseApi.PhaseError, result.Phase)
		assert.True(t, result.StateKnown)
		assert.Error(t, result.ReconcileErr)
		assert.ErrorIs(t, result.ReconcileErr, ctrlreconcile.TerminalError(nil))
		assertNoahDependencyCondition(t, cr, metav1.ConditionFalse, enterpriseApi.ReasonNoahConfigurationInvalid, 4)
	})

	t.Run("resolved dependency is ready", func(t *testing.T) {
		client := noahDependencyTestClient(t, nil)
		cr := noahDependencyTestIndexer("noah", 5)

		result := ResolveNoahDependency(t.Context(), client, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)

		require.NotNil(t, result.Runtime)
		assert.True(t, result.StateKnown)
		assert.NoError(t, result.ReconcileErr)
		assertNoahDependencyCondition(t, cr, metav1.ConditionTrue, enterpriseApi.ReasonNoahDependencyResolved, 5)
	})

	for _, test := range []struct {
		name string
		ref  *corev1.LocalObjectReference
	}{
		{name: "nil reference"},
		{name: "empty reference", ref: &corev1.LocalObjectReference{}},
	} {
		t.Run(test.name+" is invalid", func(t *testing.T) {
			cr := noahDependencyTestIndexer("", 6)

			result := ResolveNoahDependency(t.Context(), spltest.NewMockClient(), cr, &cr.Status.Conditions, test.ref)

			assert.Nil(t, result.Runtime)
			assert.Equal(t, enterpriseApi.PhaseError, result.Phase)
			assert.True(t, result.StateKnown)
			assert.ErrorIs(t, result.ReconcileErr, ctrlreconcile.TerminalError(nil))
			assertNoahDependencyCondition(t, cr, metav1.ConditionFalse, enterpriseApi.ReasonNoahConfigurationInvalid, 6)
		})
	}
}

func TestResolveNoahDependencyClearsStaleSuccessOnReadError(t *testing.T) {
	marker := "noah-read-" + rand.Text()
	for _, resource := range []struct{ name, key string }{
		{"NoahCluster", "noah"}, {"Noah auth Secret", "noah-auth"},
	} {
		for _, failure := range []struct {
			name    string
			err     error
			missing bool
		}{
			{name: "Forbidden", err: k8serrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, resource.key, errors.New(marker))},
			{name: "unclassified", err: errors.New(marker)},
			{name: "untrusted reason", err: &k8serrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReason(marker), Message: marker}}},
			{name: "NotFound", err: &k8serrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonNotFound, Message: marker}}, missing: true},
		} {
			t.Run(resource.name+"/"+failure.name, func(t *testing.T) {
				client := noahReadErrorClient{MockClient: noahDependencyTestClient(t, nil), key: resource.key, err: failure.err}
				cr := noahDependencyTestIndexer("noah", 6)
				cr.Status.Conditions = splcommon.UpsertCondition(cr.Status.Conditions, metav1.Condition{
					Type: string(enterpriseApi.ConditionNoahDependencyResolved), Status: metav1.ConditionTrue,
					Reason: string(enterpriseApi.ReasonNoahDependencyResolved), Message: "resolved",
				})

				result := ResolveNoahDependency(t.Context(), client, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)

				assert.Nil(t, result.Runtime)
				assert.Equal(t, failure.missing, result.StateKnown)
				reason := enterpriseApi.ReasonNoahDependencyUnknown
				messages := []string{result.Message}
				if failure.missing {
					assert.Equal(t, enterpriseApi.PhasePending, result.Phase)
					assert.NoError(t, result.ReconcileErr)
					reason = enterpriseApi.ReasonNoahDependencyMissing
				} else {
					assert.Equal(t, enterpriseApi.PhaseError, result.Phase)
					require.Error(t, result.ReconcileErr)
					assert.ErrorIs(t, result.ReconcileErr, failure.err)
					assert.NotErrorIs(t, result.ReconcileErr, ctrlreconcile.TerminalError(nil))
					if statusErr, ok := failure.err.(*k8serrors.StatusError); ok {
						var original *k8serrors.StatusError
						require.ErrorAs(t, result.ReconcileErr, &original)
						assert.Same(t, statusErr, original)
					}
					if failure.name == "Forbidden" {
						assert.True(t, k8serrors.IsForbidden(result.ReconcileErr))
					}
					messages = append(messages, result.ReconcileErr.Error())
				}
				condition := assertNoahDependencyCondition(t, cr, metav1.ConditionUnknown, reason, 6)
				messages = append(messages, condition.Message)
				for _, message := range messages {
					assert.NotContains(t, message, marker)
					assert.NotContains(t, message, "resolved")
					assert.Contains(t, message, resource.name+" test/"+resource.key)
					if failure.name == "Forbidden" || failure.missing {
						assert.Contains(t, message, failure.name)
					}
				}
			})
		}
	}
}

func TestResolveNoahDependencyRedactsCredential(t *testing.T) {
	credential := t.Name() + "+/=-synthetic-credential"
	forms := map[string]string{
		"plaintext":  credential,
		"base64":     base64.StdEncoding.EncodeToString([]byte(credential)),
		"hex":        hex.EncodeToString([]byte(credential)),
		"urlencoded": url.QueryEscape(credential),
	}
	for name, value := range forms {
		t.Run(name, func(t *testing.T) {
			client := noahDependencyTestClient(t, map[string][]byte{
				configworkflow.NoahAuthSecretKey: []byte(value + "\nsecond-line"),
			})
			cr := noahDependencyTestIndexer("noah", 7)

			result := ResolveNoahDependency(t.Context(), client, cr, &cr.Status.Conditions, cr.Spec.NoahClusterRef)

			require.Error(t, result.ReconcileErr)
			assert.ErrorIs(t, result.ReconcileErr, ctrlreconcile.TerminalError(nil))
			assert.Nil(t, result.Runtime)
			assert.True(t, result.StateKnown)
			assert.Equal(t, enterpriseApi.PhaseError, result.Phase)
			condition := assertNoahDependencyCondition(t, cr, metav1.ConditionFalse, enterpriseApi.ReasonNoahConfigurationInvalid, 7)
			assert.Equal(t, result.Message, condition.Message)
			// ResolveNoahDependency mutates the in-memory CR condition and returns the
			// phase message; API status persistence belongs to its workload caller.
			for _, message := range []string{result.Message, condition.Message, result.ReconcileErr.Error()} {
				for _, form := range forms {
					assert.NotContains(t, message, form)
				}
				assert.Contains(t, message, "Noah")
				assert.Contains(t, message, "auth Secret")
				assert.Contains(t, message, configworkflow.NoahAuthSecretKey)
				assert.Contains(t, message, "must be a single line")
			}
		})
	}
}

func noahDependencyTestIndexer(noahName string, generation int64) *enterpriseApi.IndexerCluster {
	return &enterpriseApi.IndexerCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "idx", Namespace: "test", Generation: generation},
		Spec: enterpriseApi.IndexerClusterSpec{
			NoahClusterRef: &corev1.LocalObjectReference{Name: noahName},
		},
	}
}

func noahDependencyTestClient(t *testing.T, secretData map[string][]byte) *spltest.MockClient {
	t.Helper()
	if secretData == nil {
		secretData = map[string][]byte{configworkflow.NoahAuthSecretKey: []byte(t.Name())}
	}
	client := spltest.NewMockClient()
	client.AddObject(&enterpriseApi.NoahCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "noah", Namespace: "test"},
		Spec: enterpriseApi.NoahClusterSpec{
			Endpoint:      "http://noah.example:8080",
			Tenant:        "linus-dev",
			AuthSecretRef: corev1.LocalObjectReference{Name: "noah-auth"},
		},
	})
	client.AddObject(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "noah-auth", Namespace: "test"},
		Data:       secretData,
	})
	return client
}

func assertNoahDependencyCondition(t *testing.T, cr *enterpriseApi.IndexerCluster, status metav1.ConditionStatus, reason enterpriseApi.ConditionReason, generation int64) *metav1.Condition {
	t.Helper()
	condition := splcommon.GetCondition(cr.Status.Conditions, enterpriseApi.ConditionNoahDependencyResolved)
	require.NotNil(t, condition)
	assert.Equal(t, status, condition.Status)
	assert.Equal(t, string(reason), condition.Reason)
	assert.Equal(t, generation, condition.ObservedGeneration)
	return condition
}

type noahReadErrorClient struct {
	*spltest.MockClient
	key string
	err error
}

func (reader noahReadErrorClient) Get(ctx context.Context, key k8sclient.ObjectKey, obj k8sclient.Object, opts ...k8sclient.GetOption) error {
	if key.Name == reader.key {
		return reader.err
	}
	return reader.MockClient.Get(ctx, key, obj, opts...)
}
