/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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

package validation

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"
	pgclusterwebhook "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/webhook"
	pgdbwebhook "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter/webhook"
)

// GVR constants for all CRDs handled by the shared validation webhook.
var (
	KVServiceGVR = servicesApi.GroupVersion.WithResource("kvservices")

	StandaloneGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "standalones",
	}

	IndexerClusterGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "indexerclusters",
	}

	SearchHeadClusterGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "searchheadclusters",
	}

	ClusterManagerGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "clustermanagers",
	}

	ClusterMasterGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "clustermasters",
	}

	LicenseManagerGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "licensemanagers",
	}

	LicenseMasterGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "licensemasters",
	}

	MonitoringConsoleGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "monitoringconsoles",
	}

	IngestorClusterGVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v4",
		Resource: "ingestorclusters",
	}

	StandaloneV3GVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v3",
		Resource: "standalones",
	}

	IndexerClusterV3GVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v3",
		Resource: "indexerclusters",
	}

	SearchHeadClusterV3GVR = schema.GroupVersionResource{
		Group:    "enterprise.splunk.com",
		Version:  "v3",
		Resource: "searchheadclusters",
	}

	PostgresClusterGVR = schema.GroupVersionResource{
		Group:    "platform.splunk.com",
		Version:  "v1alpha1",
		Resource: "postgresclusters",
	}

	PostgresClusterClassGVR = schema.GroupVersionResource{
		Group:    "platform.splunk.com",
		Version:  "v1alpha1",
		Resource: "postgresclusterclasses",
	}

	PostgresDatabaseGVR = schema.GroupVersionResource{
		Group:    "platform.splunk.com",
		Version:  "v1alpha1",
		Resource: "postgresdatabases",
	}

	AppGVR = schema.GroupVersionResource{
		Group:    "apps.splunk.com",
		Version:  "v1alpha1",
		Resource: "apps",
	}
)

// DefaultValidators is the admission layer for supported CRDs. Treat it as immutable.
var DefaultValidators = adaptValidators(map[schema.GroupVersionResource]resourceValidator{
	// Gate creation only; existing resources must remain editable for cleanup.
	KVServiceGVR: &GenericValidator[*servicesApi.KVService]{
		ValidateCreateFunc:            ValidateKVServiceCreate,
		ValidateCreateWithContextFunc: ValidateKVServiceCreateWithContext,
		ValidateUpdateFunc:            ValidateKVServiceUpdate,
		GroupKind: schema.GroupKind{
			Group: servicesApi.GroupVersion.Group,
			Kind:  "KVService",
		},
	},

	StandaloneGVR: &GenericValidator[*enterpriseApi.Standalone]{
		ValidateCreateFunc:            ValidateStandaloneCreate,
		ValidateUpdateFunc:            ValidateStandaloneUpdate,
		ValidateCreateWithContextFunc: ValidateStandaloneCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateStandaloneUpdateWithContext,
		WarningsOnCreateFunc:          GetStandaloneWarningsOnCreate,
		WarningsOnUpdateFunc:          GetStandaloneWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "Standalone",
		},
	},

	IndexerClusterGVR: &GenericValidator[*enterpriseApi.IndexerCluster]{
		ValidateCreateFunc:            ValidateIndexerClusterCreate,
		ValidateUpdateFunc:            ValidateIndexerClusterUpdate,
		ValidateCreateWithContextFunc: ValidateIndexerClusterCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateIndexerClusterUpdateWithContext,
		WarningsOnCreateFunc:          GetIndexerClusterWarningsOnCreate,
		WarningsOnUpdateFunc:          GetIndexerClusterWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "IndexerCluster",
		},
	},

	SearchHeadClusterGVR: &GenericValidator[*enterpriseApi.SearchHeadCluster]{
		ValidateCreateFunc:            ValidateSearchHeadClusterCreate,
		ValidateUpdateFunc:            ValidateSearchHeadClusterUpdate,
		ValidateCreateWithContextFunc: ValidateSearchHeadClusterCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateSearchHeadClusterUpdateWithContext,
		WarningsOnCreateFunc:          GetSearchHeadClusterWarningsOnCreate,
		WarningsOnUpdateFunc:          GetSearchHeadClusterWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "SearchHeadCluster",
		},
	},

	ClusterManagerGVR: &GenericValidator[*enterpriseApi.ClusterManager]{
		ValidateCreateFunc:            ValidateClusterManagerCreate,
		ValidateUpdateFunc:            ValidateClusterManagerUpdate,
		ValidateCreateWithContextFunc: ValidateClusterManagerCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateClusterManagerUpdateWithContext,
		WarningsOnCreateFunc:          GetClusterManagerWarningsOnCreate,
		WarningsOnUpdateFunc:          GetClusterManagerWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "ClusterManager",
		},
	},

	// ClusterMaster is an alias for ClusterManager (deprecated)
	ClusterMasterGVR: &GenericValidator[*enterpriseApi.ClusterManager]{
		ValidateCreateFunc:            ValidateClusterManagerCreate,
		ValidateUpdateFunc:            ValidateClusterManagerUpdate,
		ValidateCreateWithContextFunc: ValidateClusterManagerCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateClusterManagerUpdateWithContext,
		WarningsOnCreateFunc:          GetClusterManagerWarningsOnCreate,
		WarningsOnUpdateFunc:          GetClusterManagerWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "ClusterManager",
		},
	},

	LicenseManagerGVR: &GenericValidator[*enterpriseApi.LicenseManager]{
		ValidateCreateFunc:            ValidateLicenseManagerCreate,
		ValidateUpdateFunc:            ValidateLicenseManagerUpdate,
		ValidateCreateWithContextFunc: ValidateLicenseManagerCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateLicenseManagerUpdateWithContext,
		WarningsOnCreateFunc:          GetLicenseManagerWarningsOnCreate,
		WarningsOnUpdateFunc:          GetLicenseManagerWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "LicenseManager",
		},
	},

	// LicenseMaster is an alias for LicenseManager (deprecated)
	LicenseMasterGVR: &GenericValidator[*enterpriseApi.LicenseManager]{
		ValidateCreateFunc:            ValidateLicenseManagerCreate,
		ValidateUpdateFunc:            ValidateLicenseManagerUpdate,
		ValidateCreateWithContextFunc: ValidateLicenseManagerCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateLicenseManagerUpdateWithContext,
		WarningsOnCreateFunc:          GetLicenseManagerWarningsOnCreate,
		WarningsOnUpdateFunc:          GetLicenseManagerWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "LicenseManager",
		},
	},

	IngestorClusterGVR: &GenericValidator[*enterpriseApi.IngestorCluster]{
		ValidateCreateFunc:            ValidateIngestorClusterCreate,
		ValidateUpdateFunc:            ValidateIngestorClusterUpdate,
		ValidateCreateWithContextFunc: ValidateIngestorClusterCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateIngestorClusterUpdateWithContext,
		WarningsOnCreateFunc:          GetIngestorClusterWarningsOnCreate,
		WarningsOnUpdateFunc:          GetIngestorClusterWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "IngestorCluster",
		},
	},

	MonitoringConsoleGVR: &GenericValidator[*enterpriseApi.MonitoringConsole]{
		ValidateCreateFunc:            ValidateMonitoringConsoleCreate,
		ValidateUpdateFunc:            ValidateMonitoringConsoleUpdate,
		ValidateCreateWithContextFunc: ValidateMonitoringConsoleCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateMonitoringConsoleUpdateWithContext,
		WarningsOnCreateFunc:          GetMonitoringConsoleWarningsOnCreate,
		WarningsOnUpdateFunc:          GetMonitoringConsoleWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "enterprise.splunk.com",
			Kind:  "MonitoringConsole",
		},
	},

	PostgresClusterGVR: &GenericValidator[*platformApi.PostgresCluster]{
		ValidateCreateFunc: func(obj *platformApi.PostgresCluster) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterCreate(context.Background(), obj, nil)
		},
		ValidateUpdateFunc: func(obj, oldObj *platformApi.PostgresCluster) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterUpdate(context.Background(), obj, oldObj, nil)
		},
		ValidateCreateWithContextFunc: func(obj *platformApi.PostgresCluster, vc *ValidationContext) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterCreate(vc.Ctx, obj, vc.Client)
		},
		ValidateUpdateWithContextFunc: func(obj *platformApi.PostgresCluster, oldObj *platformApi.PostgresCluster, vc *ValidationContext) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterUpdate(vc.Ctx, obj, oldObj, vc.Client)
		},
		WarningsOnCreateFunc: pgclusterwebhook.GetPostgresClusterWarningsOnCreate,
		WarningsOnUpdateFunc: pgclusterwebhook.GetPostgresClusterWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "platform.splunk.com",
			Kind:  "PostgresCluster",
		},
	},

	PostgresClusterClassGVR: &GenericValidator[*platformApi.PostgresClusterClass]{
		ValidateCreateFunc: func(obj *platformApi.PostgresClusterClass) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterClassCreate(obj)
		},
		ValidateUpdateFunc: func(obj, oldObj *platformApi.PostgresClusterClass) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterClassUpdate(obj, oldObj)
		},
		ValidateCreateWithContextFunc: func(obj *platformApi.PostgresClusterClass, vc *ValidationContext) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterClassCreateWithContext(vc.Ctx, obj, vc.Client)
		},
		ValidateDeleteFunc: func(obj *platformApi.PostgresClusterClass) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterClassDelete(context.Background(), obj, nil)
		},
		ValidateDeleteWithContextFunc: func(obj *platformApi.PostgresClusterClass, vc *ValidationContext) field.ErrorList {
			return pgclusterwebhook.ValidatePostgresClusterClassDelete(vc.Ctx, obj, vc.Client)
		},
		WarningsOnCreateFunc: pgclusterwebhook.GetPostgresClusterClassWarningsOnCreate,
		WarningsOnUpdateFunc: pgclusterwebhook.GetPostgresClusterClassWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "platform.splunk.com",
			Kind:  "PostgresClusterClass",
		},
	},
	PostgresDatabaseGVR: &GenericValidator[*platformApi.PostgresDatabase]{
		ValidateCreateFunc: func(obj *platformApi.PostgresDatabase) field.ErrorList {
			return pgdbwebhook.ValidatePostgresDatabaseCreate(context.Background(), obj, nil)
		},
		ValidateUpdateFunc: func(obj, oldObj *platformApi.PostgresDatabase) field.ErrorList {
			return pgdbwebhook.ValidatePostgresDatabaseUpdate(context.Background(), obj, oldObj, nil)
		},
		ValidateCreateWithContextFunc: func(obj *platformApi.PostgresDatabase, vc *ValidationContext) field.ErrorList {
			return pgdbwebhook.ValidatePostgresDatabaseCreate(vc.Ctx, obj, vc.Client)
		},
		ValidateUpdateWithContextFunc: func(obj, oldObj *platformApi.PostgresDatabase, vc *ValidationContext) field.ErrorList {
			return pgdbwebhook.ValidatePostgresDatabaseUpdate(vc.Ctx, obj, oldObj, vc.Client)
		},
		ValidateDeleteFunc: func(obj *platformApi.PostgresDatabase) field.ErrorList {
			return pgdbwebhook.ValidatePostgresDatabaseDelete(context.Background(), obj, nil)
		},
		ValidateDeleteWithContextFunc: func(obj *platformApi.PostgresDatabase, vc *ValidationContext) field.ErrorList {
			return pgdbwebhook.ValidatePostgresDatabaseDelete(vc.Ctx, obj, vc.Client)
		},
		WarningsOnCreateFunc: pgdbwebhook.GetPostgresDatabaseWarningsOnCreate,
		WarningsOnUpdateFunc: pgdbwebhook.GetPostgresDatabaseWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "platform.splunk.com",
			Kind:  "PostgresDatabase",
		},
	},

	AppGVR: &GenericValidator[*appsv1alpha1.App]{
		ValidateCreateFunc:            ValidateAppCreate,
		ValidateUpdateFunc:            ValidateAppUpdate,
		ValidateCreateWithContextFunc: ValidateAppCreateWithContext,
		ValidateUpdateWithContextFunc: ValidateAppUpdateWithContext,
		WarningsOnCreateFunc:          GetAppWarningsOnCreate,
		WarningsOnUpdateFunc:          GetAppWarningsOnUpdate,
		GroupKind: schema.GroupKind{
			Group: "apps.splunk.com",
			Kind:  "App",
		},
	},
})
