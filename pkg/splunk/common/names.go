// Copyright (c) 2018-2022 Splunk Inc. All rights reserved.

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

package common

import "fmt"

type contextKey string

const (
	// KVServiceCrName is the fixed name for the shared KVService CR.
	KVServiceCrName = "splunk-kvservice"

	// KVServiceEnabledEnvName carries the namespace-selected KVService policy to the image.
	KVServiceEnabledEnvName = "SPLUNK_KVSERVICE_ENABLED"

	// KVStoreDefaultTypeEnvName retains the local default for older 10.6 Ansible images.
	KVStoreDefaultTypeEnvName = "SPLUNK_KVSTORE_DEFAULT_TYPE"

	// namespace scoped secret name
	namespaceScopedSecretNameTemplateStr = "splunk-%s-secret"

	// versionedSecretIdentifier based secret name
	versionedSecretNameTemplateStr = "%s-secret-v%s"

	// FirstVersion represents the first version of versioned secrets
	FirstVersion = "1"

	// SecretBytes used to generate Splunk secrets
	SecretBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	// HexBytes used to generate random hexadecimal strings (e.g. HEC tokens)
	HexBytes = "ABCDEF01234567890"

	// MinimumVersionedSecrets holds the minimum number of secrets to be held per version
	MinimumVersionedSecrets = 3

	// NumberOfLicenseManagerReplicas is the fixed number of LicenseManager replicas.
	NumberOfLicenseManagerReplicas int32 = 1

	// IdxcSecret represents indexer cluster pass4Symmkey secret token
	IdxcSecret = "idxc_secret"

	// PvcNamePrefix is a helper string representing prefix for persistent volume claim names
	PvcNamePrefix = "pvc-%s"

	// SplunkMountNamePrefix is a helper string representing Splunk Volume mount names
	SplunkMountNamePrefix = "mnt-splunk-%s"

	// PostgresDatabaseVolumeName is reserved for the projected connection bundle.
	PostgresDatabaseVolumeName = "sok-postgresok"

	// SplunkMountDirecPrefix is a helper string representing Splunk Volume mount directory
	SplunkMountDirecPrefix = "/opt/splunk/%s"

	// EtcVolumeStorage indicates /opt/splunk/etc volume mounted on Pods
	EtcVolumeStorage = "etc"

	// VarVolumeStorage indicates /opt/splunk/etc volume mounted on Pods
	VarVolumeStorage = "var"

	// DefaultEtcVolumeStorageCapacity represents default storage capacity for etc volume
	DefaultEtcVolumeStorageCapacity = "10Gi"

	// DefaultVarVolumeStorageCapacity represents default storage capacity for var volume
	DefaultVarVolumeStorageCapacity = "100Gi"

	// DefaultSingleVolumeStorageCapacity is the default PVC request for the single layout.
	DefaultSingleVolumeStorageCapacity = "110Gi"

	// SingleVolumeStorage is the volume type for the shared Splunk PVC.
	SingleVolumeStorage = "splunk"

	// SortFieldContainerPort represents field name ContainerPort for sorting
	SortFieldContainerPort = "ContainerPort"

	// SortFieldPort represents field name Port for sorting
	SortFieldPort = "Port"

	// SortFieldName represents field name Name for sorting
	SortFieldName = "Name"

	// SortFieldKey represents field name Key for sorting
	SortFieldKey = "Key"

	// SortFieldTopologyKey represents field name TopologyKey for sorting
	SortFieldTopologyKey = "TopologyKey"

	// Appframework specific polling intervals
	// Need to make sure to change the comment in
	// the spec section for AppFramework about the polling intervals.

	// DefaultAppsRepoPollInterval sets the polling interval to one hour
	DefaultAppsRepoPollInterval int64 = 60 * 60

	// MinAppsRepoPollInterval sets the polling interval to one minute
	MinAppsRepoPollInterval int64 = 60

	// MaxAppsRepoPollInterval sets the polling interval to one day
	MaxAppsRepoPollInterval int64 = 60 * 60 * 24

	// DefaultMaxConcurrentAppDownloads sets the default value for maximum concurrent app downloads
	DefaultMaxConcurrentAppDownloads int64 = 5

	// MockClientInduceErrorGet represents an error for get Api
	MockClientInduceErrorGet = "mockClientGetError"

	// MockClientInduceErrorCreate represents an error for create Api
	MockClientInduceErrorCreate = "mockClientCreateError"

	// MockClientInduceErrorList represents an error for list Api
	MockClientInduceErrorList = "mockClientListError"

	// MockClientInduceErrorUpdate represents an error for update Api
	MockClientInduceErrorUpdate = "mockClientUpdateError"

	// MockClientInduceErrorDelete represents an error for delete Api
	MockClientInduceErrorDelete = "mockClientDeleteError"

	// MockClientInduceErrorApply represents an error for apply Api (controller-runtime v0.22+ / k8s v0.34+)
	MockClientInduceErrorApply = "mockClientApplyError"

	// Rerr represents a random error strting
	Rerr = "randomError"
)

// AppDownloadVolume is the default mount volume on the operator pod to temporarily download apps.
// It is a const: the resolved path (which may fall back to a tmp dir when this volume isn't
// mounted) is tracked per-process in operatorResourceTracker.storage, not by mutating this value.
const AppDownloadVolume string = "/opt/splunk/appframework/"

var EventPublisherKey contextKey = "eventPublisher"
var EventRecorderKey contextKey = "eventRecorder"

// GetVersionedSecretName returns a versioned secret name
func GetVersionedSecretName(versionedSecretIdentifier string, version string) string {
	return fmt.Sprintf(versionedSecretNameTemplateStr, versionedSecretIdentifier, version)
}

// GetNamespaceScopedSecretName gets namespace scoped secret name
func GetNamespaceScopedSecretName(namespace string) string {
	return fmt.Sprintf(namespaceScopedSecretNameTemplateStr, namespace)
}

// GetSplunkSecretTokenTypes returns all types of Splunk secret tokens
func GetSplunkSecretTokenTypes() []string {
	return []string{"hec_token", "password", "pass4SymmKey", "splunk_secret", "idxc_secret", "shc_secret"}
}

// GetLabelTypes returns a map of label types to strings
func GetLabelTypes() map[string]string {
	// Assigning each type of label to string
	return map[string]string{"manager": "app.kubernetes.io/managed-by",
		"component": "app.kubernetes.io/component",
		"name":      "app.kubernetes.io/name",
		"partof":    "app.kubernetes.io/part-of",
		"instance":  "app.kubernetes.io/instance",
	}
}

// KVServicePort is the KVService HTTP port.
const KVServicePort = 8066

// KVServiceTenantVerificationKeysName is the generated multi-tenant request keyring.
const KVServiceTenantVerificationKeysName = "tenant-verification-keys"

// KVServiceSystemDatabase is reserved for service startup and system state.
const KVServiceSystemDatabase = "kvservicesystem"

// KVServiceSystemDatabaseResource is stable across KVService replacement.
const KVServiceSystemDatabaseResource = "kvservice-service-database"
