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

package cnpg

import (
	"context"
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	cnpginfra "github.com/splunk/splunk-operator/pkg/postgresql/database/infrastructure/cnpg"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDatabaseProvisionerBlocksLateTermination(t *testing.T) {
	for _, ownership := range []string{"owned", "ownerless", "retained"} {
		for _, state := range []string{"active", "terminating", "terminating removal"} {
			t.Run(ownership+"/"+state, func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformv1alpha1.AddToScheme(scheme))
				require.NoError(t, cnpgv1.AddToScheme(scheme))
				owner := &platformv1alpha1.PostgresDatabase{Name: "primary", Namespace: "dbs", UID: "owner-uid"}
				actual := &cnpgv1.Database{Name: "primary-payments", Namespace: "dbs", UID: "instance", Finalizers: []string{"test.example/hold"}, Spec: cnpgv1.DatabaseSpec{Name: "payments", Owner: "payments_admin", ClusterRef: corev1.LocalObjectReference{Name: "cnpg-primary"}, AllowConnections: new(true)}}
				switch ownership {
				case "owned":
					actual.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, platformv1alpha1.GroupVersion.WithKind("PostgresDatabase"))}
				case "retained":
					actual.Annotations = map[string]string{cnpginfra.AnnotationRetainedFrom: owner.Name}
				}
				sibling := actual.DeepCopy()
				sibling.Name, sibling.UID, sibling.Spec.Name, sibling.Spec.Owner = "primary-archive", "sibling-instance", "archive", "archive_admin"
				base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(actual, sibling).Build()
				target := dbtypes.ProvisionerTarget{Namespace: "dbs", PostgresDatabaseName: "primary", PostgresDatabaseUID: "owner-uid", ProviderClusterName: "cnpg-primary"}
				inspected, err := NewDatabaseProvisioner(base, scheme).Inspect(t.Context(), target, []dbtypes.DatabaseIdentity{{Name: "payments", ResourceName: actual.Name}})
				require.NoError(t, err)
				require.False(t, inspected.Databases[0].Terminating)
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
				if state == "terminating removal" {
					actual.Spec.Ensure = cnpgv1.EnsureAbsent
					require.NoError(t, base.Update(t.Context(), actual))
				}
				if state != "active" {
					require.NoError(t, base.Delete(t.Context(), actual))
				}
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
				before := actual.DeepCopy()
				writes := make(map[string]int)
				tracked := interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes[obj.GetName()]++
					return next.Update(ctx, obj, opts...)
				}})
				result, err := NewDatabaseProvisioner(tracked, scheme).Apply(t.Context(), target, []dbtypes.DesiredDatabase{
					{Name: "payments", ResourceName: actual.Name, Owner: "payments_admin", BootstrapUID: string(actual.UID), Mutable: dbtypes.DatabaseMutableOptions{AllowConnections: new(false)}},
					{Name: "archive", ResourceName: sibling.Name, Owner: "archive_admin", Mutable: dbtypes.DatabaseMutableOptions{AllowConnections: new(false)}},
				})
				if state == "active" {
					require.NoError(t, err)
					require.Equal(t, 1, writes[actual.Name])
					require.Len(t, result.Expected, 2)
				} else {
					require.Error(t, err)
					require.Zero(t, writes[actual.Name], "late termination must prevent spec and adoption writes")
					require.Len(t, result.Expected, 1)
					require.Equal(t, "archive", result.Expected[0].Name)
					require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
					require.Equal(t, before, actual)
					if state == "terminating removal" {
						require.Len(t, result.BootstrapInvalidations, 1, "destruction proof must survive the termination guard")
					}
				}
				require.Equal(t, 1, writes[sibling.Name], "a blocked terminating resource must not prevent independent sibling work")
			})
		}
	}
}

func TestBuildDatabaseSpecMapsEveryOption(t *testing.T) {
	desired := dbtypes.DesiredDatabase{
		Name:       "payments",
		Owner:      "tenant_owner",
		Reclaim:    dbtypes.ReclaimRetain,
		Extensions: []string{"pg_trgm"},
		Creation: dbtypes.DatabaseCreationOptions{
			Template: "template0", Encoding: "UTF8", Locale: "en_US.UTF-8",
			LocaleProvider: "icu", LocaleCollate: "en_US.UTF-8", LocaleCType: "en_US.UTF-8",
			ICULocale: "en-US", ICURules: "&V << w", CollationVersion: "153.120",
		},
		Mutable: dbtypes.DatabaseMutableOptions{
			IsTemplate: new(false), AllowConnections: new(true),
			ConnectionLimit: new(int32(0)), Tablespace: "fastspace",
		},
	}

	got, err := buildDatabaseSpec("cnpg-primary", desired, cnpgv1.Database{Spec: cnpgv1.DatabaseSpec{
		Extensions: []cnpgv1.ExtensionSpec{{
			DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "unaccent", Ensure: cnpgv1.EnsurePresent},
		}},
	}})
	require.NoError(t, err)

	assert.Equal(t, "payments", got.Name)
	assert.Equal(t, "tenant_owner", got.Owner)
	assert.Equal(t, corev1.LocalObjectReference{Name: "cnpg-primary"}, got.ClusterRef)
	assert.Equal(t, cnpgv1.DatabaseReclaimRetain, got.ReclaimPolicy)
	assert.Equal(t, "template0", got.Template)
	assert.Equal(t, "UTF8", got.Encoding)
	assert.Equal(t, "en_US.UTF-8", got.Locale)
	assert.Equal(t, "icu", got.LocaleProvider)
	assert.Equal(t, "en_US.UTF-8", got.LcCollate)
	assert.Equal(t, "en_US.UTF-8", got.LcCtype)
	assert.Equal(t, "en-US", got.IcuLocale)
	assert.Equal(t, "&V << w", got.IcuRules)
	assert.Equal(t, "153.120", got.CollationVersion)
	require.NotNil(t, got.IsTemplate)
	assert.False(t, *got.IsTemplate)
	require.NotNil(t, got.AllowConnections)
	assert.True(t, *got.AllowConnections)
	require.NotNil(t, got.ConnectionLimit)
	assert.Zero(t, *got.ConnectionLimit)
	assert.Equal(t, "fastspace", got.Tablespace)
	assert.Equal(t, []cnpgv1.ExtensionSpec{
		{DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "pg_trgm", Ensure: cnpgv1.EnsurePresent}},
		{DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "unaccent", Ensure: cnpgv1.EnsureAbsent}},
	}, got.Extensions)
}

func TestBuildDatabaseSpecMapsBuiltinLocaleAndOmittedMutableValues(t *testing.T) {
	got, err := buildDatabaseSpec("cnpg-primary", dbtypes.DesiredDatabase{
		Name: "analytics", Owner: "analytics_admin",
		Creation: dbtypes.DatabaseCreationOptions{LocaleProvider: "builtin", BuiltinLocale: "C.UTF-8"},
	}, cnpgv1.Database{})
	require.NoError(t, err)

	assert.Equal(t, "builtin", got.LocaleProvider)
	assert.Equal(t, "C.UTF-8", got.BuiltinLocale)
	assert.Nil(t, got.IsTemplate)
	assert.Nil(t, got.AllowConnections)
	assert.Nil(t, got.ConnectionLimit)
	assert.Nil(t, got.Extensions)
}

func TestBuildDatabaseSpecRejectsDesiredClosedDatabaseWithManagedExtensions(t *testing.T) {
	_, err := buildDatabaseSpec("cnpg-primary", dbtypes.DesiredDatabase{
		Name: "payments", Extensions: []string{"pg_trgm"},
		Mutable: dbtypes.DatabaseMutableOptions{AllowConnections: new(false)},
	}, cnpgv1.Database{})

	require.ErrorIs(t, err, errClosedDatabaseWithManagedExtensions)
}

func TestBuildDatabaseSpecStagesExtensionRemovalBeforeClose(t *testing.T) {
	desired := dbtypes.DesiredDatabase{
		Name:    "payments",
		Mutable: dbtypes.DatabaseMutableOptions{AllowConnections: new(false)},
	}
	database := cnpgv1.Database{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Spec: cnpgv1.DatabaseSpec{
			AllowConnections: new(true),
			Extensions: []cnpgv1.ExtensionSpec{{
				DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "pg_trgm", Ensure: cnpgv1.EnsurePresent},
			}},
		},
		Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 1},
	}
	wantAbsent := []cnpgv1.ExtensionSpec{{
		DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: "pg_trgm", Ensure: cnpgv1.EnsureAbsent},
	}}

	removing, err := buildDatabaseSpec("cnpg-primary", desired, database)
	require.NoError(t, err)
	require.NotNil(t, removing.AllowConnections)
	assert.True(t, *removing.AllowConnections)
	assert.Equal(t, wantAbsent, removing.Extensions)

	database.Generation = 2
	database.Spec = removing
	waiting, err := buildDatabaseSpec("cnpg-primary", desired, database)
	require.NoError(t, err)
	require.NotNil(t, waiting.AllowConnections)
	assert.True(t, *waiting.AllowConnections)
	assert.Equal(t, wantAbsent, waiting.Extensions)

	database.Status.ObservedGeneration = database.Generation
	closing, err := buildDatabaseSpec("cnpg-primary", desired, database)
	require.NoError(t, err)
	require.NotNil(t, closing.AllowConnections)
	assert.False(t, *closing.AllowConnections)
	assert.Empty(t, closing.Extensions)
}

func TestDatabaseProvisionerAppliesAndObservesExactGeneration(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&cnpgv1.Database{}).Build()
	provisioner := NewDatabaseProvisioner(c, scheme)
	target := dbtypes.ProvisionerTarget{
		Namespace: "dbs", PostgresDatabaseName: "primary",
		PostgresDatabaseUID: "owner-uid", ProviderClusterName: "cnpg-primary",
	}

	applied, err := provisioner.Apply(t.Context(), target, []dbtypes.DesiredDatabase{{
		ResourceName: "primary-payments", Name: "payments", Owner: "payments_admin",
	}})
	require.NoError(t, err)
	require.Len(t, applied.Expected, 1)

	database := &cnpgv1.Database{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "primary-payments", Namespace: "dbs"}, database))
	require.Len(t, database.OwnerReferences, 1)
	assert.Equal(t, types.UID("owner-uid"), database.OwnerReferences[0].UID)
	database.Status.Applied = new(true)
	database.Status.ObservedGeneration = applied.Expected[0].Generation
	require.NoError(t, c.Status().Update(t.Context(), database))

	observation, err := provisioner.Observe(t.Context(), target, applied.Expected)
	require.NoError(t, err)
	require.Len(t, observation.Databases, 1)
	assert.True(t, observation.Databases[0].Found)
	assert.Equal(t, string(database.UID), observation.Databases[0].UID)
	assert.True(t, observation.Databases[0].Applied)
	assert.Equal(t, applied.Expected[0].Generation, observation.Databases[0].ObservedGeneration)
}

func TestDatabaseProvisionerObservationPreservesStaleGeneration(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	database := &cnpgv1.Database{
		ObjectMeta: metav1.ObjectMeta{Name: "primary-payments", Namespace: "dbs", Generation: 2},
		Status:     cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 1},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&cnpgv1.Database{}).WithObjects(database).Build()
	provisioner := NewDatabaseProvisioner(c, scheme)

	observation, err := provisioner.Observe(t.Context(), dbtypes.ProvisionerTarget{Namespace: "dbs"}, []dbtypes.ExpectedDatabase{{
		Name: "payments", ResourceName: "primary-payments", Generation: 2,
	}})

	require.NoError(t, err)
	require.Len(t, observation.Databases, 1)
	assert.False(t, observation.Databases[0].Applied)
	assert.Equal(t, int64(1), observation.Databases[0].ObservedGeneration)
}

func TestDatabaseProvisionerReAdoptsRetainedDatabase(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	database := &cnpgv1.Database{
		ObjectMeta: metav1.ObjectMeta{
			Name: "primary-payments", Namespace: "dbs",
			Annotations: map[string]string{cnpginfra.AnnotationRetainedFrom: "primary"},
		},
		Spec: cnpgv1.DatabaseSpec{Name: "payments", ClusterRef: corev1.LocalObjectReference{Name: "cnpg-primary"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(database).Build()
	provisioner := NewDatabaseProvisioner(c, scheme)
	target := dbtypes.ProvisionerTarget{
		Namespace: "dbs", PostgresDatabaseName: "primary",
		PostgresDatabaseUID: "owner-uid", ProviderClusterName: "cnpg-primary",
	}

	result, err := provisioner.Apply(t.Context(), target, []dbtypes.DesiredDatabase{{
		ResourceName: "primary-payments", Name: "payments", Owner: "payments_admin",
	}})

	require.NoError(t, err)
	assert.Equal(t, []string{"payments"}, result.Adopted)
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: database.Name, Namespace: database.Namespace}, database))
	assert.NotContains(t, database.Annotations, cnpginfra.AnnotationRetainedFrom)
	require.Len(t, database.OwnerReferences, 1)
	assert.Equal(t, types.UID("owner-uid"), database.OwnerReferences[0].UID)
}

func TestDatabaseProvisionerAdoptsAndVerifiesSchemaImportedGreenDatabase(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	database := &cnpgv1.Database{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "primary-primary-green-payments",
			Namespace:   "dbs",
			Annotations: map[string]string{cnpginfra.AnnotationRetainedFrom: "primary"},
		},
		Spec: cnpgv1.DatabaseSpec{
			Name:       "payments",
			ClusterRef: corev1.LocalObjectReference{Name: "primary-green"},
		},
		Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 1},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&cnpgv1.Database{}).WithObjects(database).Build()
	provisioner := NewDatabaseProvisioner(c, scheme)
	target := dbtypes.ProvisionerTarget{
		Namespace: "dbs", PostgresDatabaseName: "primary",
		PostgresDatabaseUID: "owner-uid", ProviderClusterName: "primary-green",
	}

	result, err := provisioner.Apply(t.Context(), target, []dbtypes.DesiredDatabase{{
		ResourceName: database.Name, Name: "payments", Owner: "payments_admin",
	}})

	require.NoError(t, err)
	assert.Equal(t, []string{"payments"}, result.Adopted)
	require.Len(t, result.Expected, 1)
	assert.Equal(t, database.Name, result.Expected[0].ResourceName)
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: database.Name, Namespace: database.Namespace}, database))
	assert.Equal(t, "primary-green", database.Spec.ClusterRef.Name)
	assert.NotContains(t, database.Annotations, cnpginfra.AnnotationRetainedFrom)
	require.Len(t, database.OwnerReferences, 1)
	assert.Equal(t, types.UID("owner-uid"), database.OwnerReferences[0].UID)

	database.Status.Applied = new(true)
	database.Status.ObservedGeneration = result.Expected[0].Generation
	require.NoError(t, c.Status().Update(t.Context(), database))
	observation, err := provisioner.Observe(t.Context(), target, result.Expected)
	require.NoError(t, err)
	require.Len(t, observation.Databases, 1)
	assert.True(t, observation.Databases[0].Found)
	assert.True(t, observation.Databases[0].Applied)
	assert.Equal(t, result.Expected[0].Generation, observation.Databases[0].ObservedGeneration)
}

func TestDatabaseProvisionerRejectsIdentityChangesForOwnedAndRetainedResources(t *testing.T) {
	for _, ownership := range []string{"owned", "retained"} {
		for _, mismatch := range []string{"database", "cluster"} {
			t.Run(ownership+"/"+mismatch, func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, platformv1alpha1.AddToScheme(scheme))
				require.NoError(t, cnpgv1.AddToScheme(scheme))
				database := &cnpgv1.Database{
					Name: "primary-payments", Namespace: "dbs",
					Spec: cnpgv1.DatabaseSpec{Name: "payments", ClusterRef: corev1.LocalObjectReference{Name: "cnpg-primary"}},
				}
				if ownership == "owned" {
					database.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "PostgresDatabase", Name: "primary", UID: "owner-uid", Controller: new(true),
					}}
				} else {
					database.Annotations = map[string]string{cnpginfra.AnnotationRetainedFrom: "primary"}
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(database).Build()
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: database.Name, Namespace: database.Namespace}, database))
				before := database.DeepCopy()
				target := dbtypes.ProvisionerTarget{
					Namespace: "dbs", PostgresDatabaseName: "primary", PostgresDatabaseUID: "owner-uid", ProviderClusterName: "cnpg-primary",
				}
				desired := dbtypes.DesiredDatabase{ResourceName: database.Name, Name: "payments", Owner: "payments_admin"}
				if mismatch == "database" {
					desired.Name = "other"
				} else {
					target.ProviderClusterName = "other"
				}
				_, err := NewDatabaseProvisioner(c, scheme).Apply(t.Context(), target, []dbtypes.DesiredDatabase{desired})
				require.ErrorContains(t, err, "conflicting database identity")
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: database.Name, Namespace: database.Namespace}, database))
				assert.Equal(t, before, database)
			})
		}
	}
}

func TestDatabaseOperationFailureRetainsIdentityAndPartialFacts(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, platformv1alpha1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	denied := errors.New("provider operation rejected")
	failRead := false
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&cnpgv1.Database{Name: "healthy", Namespace: "dbs", Generation: 2, Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 2}}).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			if object.GetName() == "failed" {
				return denied
			}
			return c.Create(ctx, object, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if key.Name == "failed" && failRead {
				return denied
			}
			return c.Get(ctx, key, object, opts...)
		},
	}).Build()
	p := NewDatabaseProvisioner(c, scheme)
	_, err := p.Apply(t.Context(), dbtypes.ProvisionerTarget{Namespace: "dbs", PostgresDatabaseName: "primary", PostgresDatabaseUID: "owner"}, []dbtypes.DesiredDatabase{{Name: "app", ResourceName: "failed"}})
	require.ErrorIs(t, err, denied)
	failure, ok := errors.AsType[*dbtypes.DatabaseOperationError](err)
	require.True(t, ok)
	require.Equal(t, "app", failure.Database)
	failRead = true
	observed, err := p.Inspect(t.Context(), dbtypes.ProvisionerTarget{Namespace: "dbs"}, []dbtypes.DatabaseIdentity{{Name: "healthy", ResourceName: "healthy"}, {Name: "app", ResourceName: "failed"}})
	require.ErrorIs(t, err, denied)
	failure, ok = errors.AsType[*dbtypes.DatabaseOperationError](err)
	require.True(t, ok)
	require.Equal(t, "app", failure.Database)
	require.Len(t, observed.Databases, 1)
	require.Equal(t, "healthy", observed.Databases[0].Name)
	require.True(t, observed.Databases[0].Applied)
}

func TestDatabaseObservationContinuesAfterIndependentReadErrors(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	firstErr, lastErr := errors.New("first read rejected"), errors.New("last read rejected")
	reads := []string{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&cnpgv1.Database{Name: "healthy", Namespace: "dbs", UID: "healthy-uid", Generation: 2, Status: cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 2}}).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			reads = append(reads, key.Name)
			switch key.Name {
			case "first":
				return firstErr
			case "last":
				return lastErr
			default:
				return next.Get(ctx, key, object, opts...)
			}
		},
	}).Build()
	observed, err := NewDatabaseProvisioner(c, scheme).Inspect(t.Context(), dbtypes.ProvisionerTarget{Namespace: "dbs"}, []dbtypes.DatabaseIdentity{{Name: "first", ResourceName: "first"}, {Name: "healthy", ResourceName: "healthy"}, {Name: "last", ResourceName: "last"}})
	require.ErrorIs(t, err, firstErr)
	require.ErrorIs(t, err, lastErr)
	require.Equal(t, []string{"first", "healthy", "last"}, reads)
	require.Len(t, observed.Databases, 1)
	require.NotEmpty(t, observed.Databases[0].ResourceVersion)
	observed.Databases[0].ResourceVersion = ""
	require.Equal(t, []dbtypes.ObservedDatabase{{Name: "healthy", ResourceName: "healthy", UID: "healthy-uid", Found: true, Applied: true, Generation: 2, IdentityValid: true, ObservedGeneration: 2}}, observed.Databases)
}

func TestDatabaseObservationChecksIdentityWithoutAdoption(t *testing.T) {
	for _, identity := range []string{"owned", "explicit present", "explicit absent", "adoptable", "retained self", "retained other", "foreign owner", "logical name", "cluster name"} {
		t.Run(identity, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, cnpgv1.AddToScheme(scheme))
			database := &cnpgv1.Database{Name: "provider-payments", Namespace: "dbs", UID: "provider-uid", Generation: 2,
				OwnerReferences: []metav1.OwnerReference{{APIVersion: platformv1alpha1.GroupVersion.String(), Kind: "PostgresDatabase", Name: "primary", UID: "request-uid", Controller: new(true)}},
				Spec:            cnpgv1.DatabaseSpec{Name: "payments", ClusterRef: corev1.LocalObjectReference{Name: "provider"}},
				Status:          cnpgv1.DatabaseStatus{Applied: new(true), ObservedGeneration: 2}}
			switch identity {
			case "explicit present":
				database.Spec.Ensure = cnpgv1.EnsurePresent
			case "explicit absent":
				database.Spec.Ensure = cnpgv1.EnsureAbsent
			case "adoptable":
				database.OwnerReferences = nil
			case "retained self", "retained other":
				database.OwnerReferences = nil
				database.Annotations = map[string]string{cnpginfra.AnnotationRetainedFrom: "primary"}
				if identity == "retained other" {
					database.Annotations[cnpginfra.AnnotationRetainedFrom] = "other"
				}
			case "foreign owner":
				database.OwnerReferences[0].Name, database.OwnerReferences[0].UID = "other", "other-uid"
			case "logical name":
				database.Spec.Name = "other"
			case "cluster name":
				database.Spec.ClusterRef.Name = "other"
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(database).Build()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(database), database))
			before := database.DeepCopy()
			observed, err := NewDatabaseProvisioner(c, scheme).Inspect(t.Context(), dbtypes.ProvisionerTarget{Namespace: database.Namespace, PostgresDatabaseName: "primary", PostgresDatabaseUID: "request-uid", ProviderClusterName: "provider"}, []dbtypes.DatabaseIdentity{{Name: "payments", ResourceName: database.Name}})
			require.NoError(t, err)
			require.Len(t, observed.Databases, 1)
			require.True(t, observed.Databases[0].Found)
			require.Equal(t, identity == "owned" || identity == "explicit present" || identity == "adoptable" || identity == "retained self", observed.Databases[0].Applied)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(database), database))
			require.Equal(t, before, database, "observation cannot adopt or mutate the provider")
		})
	}
}
