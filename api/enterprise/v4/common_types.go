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

package v4

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (

	// APIVersion is a string representation of this API
	APIVersion = "enterprise.splunk.com/v4"

	// TotalWorker concurrent workers to reconcile
	TotalWorker int = 15

	// SplunkProvisionAnnotation enables `splunk-provision` based provisioning when set to "true" on any CR.
	SplunkProvisionAnnotation = "enterprise.splunk.com/splunk-provision"
)

// default all fields to being optional
// +kubebuilder:validation:Optional

// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.
// Add custom validation using kubebuilder tags: https://book-v1.book.kubebuilder.io/beyond_basics/generating_crd.html
// see also https://book.kubebuilder.io/reference/markers/crd.html

// CAUTION: Do not change json field tags, otherwise the configuration will not be backward compatible with the existing CRs

// AppRepoState represent the App state on remote store
type AppRepoState uint8

// Values to represent the App Repo status
const (
	RepoStateActive AppRepoState = iota + 1
	RepoStateDeleted
	RepoStatePassive
)

// ScopeType represent the scope of the App Source
type ScopeType string

// Values to represent the App Source scope
const (
	ScopeLocal                = "local"
	ScopeCluster              = "cluster"
	ScopeClusterWithPreConfig = "clusterWithPreConfig"
	ScopePremiumApps          = "premiumApps"
)

// Values to represent the properties for the scope premiumApps
const (
	PremiumAppsTypeEs = "enterpriseSecurity"
)

// Values to represent the defaults of enterprise security app
const (
	SslEnablementStrict = "strict"
	SslEnablementAuto   = "auto"
	SslEnablementIgnore = "ignore"
)

// AppDeploymentStatus represents the status of an App on the Pod
type AppDeploymentStatus uint8

// Values to represent the Pod App deployment status
const (
	// Indicates there is a change on remote store, but yet to start propagating that to the Pod
	DeployStatusPending AppDeploymentStatus = iota + 1

	// App update on the Pod is in progress
	// ToDo: Mostly transient state for Phase-2, more of Phase-3 status
	DeployStatusInProgress

	// App is update is complete on the Pod
	DeployStatusComplete

	// Failed to update the App on the Pod
	DeployStatusError
)

// Spec defines a subset of the desired state of parameters that are common across all CRD types
type Spec struct {
	// Image to use for Splunk pod containers (overrides RELATED_IMAGE_SPLUNK_ENTERPRISE environment variables)
	Image string `json:"image"`

	// Sets pull policy for all images ("Always", "Never", or the default: "IfNotPresent")
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +kubebuilder:default=IfNotPresent
	// +optional
	ImagePullPolicy string `json:"imagePullPolicy,omitempty"`

	// Name of Scheduler to use for pod placement (defaults to “default-scheduler”)
	// +optional
	SchedulerName string `json:"schedulerName,omitempty"`

	// RuntimeClassName refers to a RuntimeClass object in the node.k8s.io group, which is
	// used to run the pods created for this resource. If no RuntimeClass resource matches the
	// named class, the pods will not run. If left unset, the cluster's default runtime handler
	// is used.
	// More info: https://kubernetes.io/docs/concepts/containers/runtime-class/
	// +optional
	RuntimeClassName *string `json:"runtimeClassName,omitempty"`

	// Kubernetes Affinity rules that control how pods are assigned to particular nodes.
	Affinity corev1.Affinity `json:"affinity"`

	// Pod's tolerations for Kubernetes node's taint
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// DisableResourceDefaults prevents the operator from filling in default CPU and memory requests and limits.
	// +kubebuilder:default=false
	// +optional
	DisableResourceDefaults bool `json:"disableResourceDefaults,omitempty"`

	// resource requirements for the pod containers
	Resources corev1.ResourceRequirements `json:"resources"`

	// ServiceTemplate is a template used to create Kubernetes services
	ServiceTemplate corev1.Service `json:"serviceTemplate"`

	// TopologySpreadConstraint https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// PodAnnotations is a map of annotations applied to Splunk instance pods.
	// These annotations override operator-provided pod annotations when keys overlap.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`
}

// Phase is used to represent the current phase of a custom resource
// +kubebuilder:validation:Enum=Pending;Ready;Updating;ScalingUp;ScalingDown;Terminating;Error
type Phase string

const (
	// PhasePending means a custom resource has just been created and is not yet ready
	PhasePending Phase = "Pending"

	// PhaseReady means a custom resource is ready and up to date
	PhaseReady Phase = "Ready"

	// PhaseUpdating means a custom resource is in the process of updating to a new desired state (spec)
	PhaseUpdating Phase = "Updating"

	// PhaseScalingUp means a custom resource is in the process of scaling up
	PhaseScalingUp Phase = "ScalingUp"

	// PhaseScalingDown means a custom resource is in the process of scaling down
	PhaseScalingDown Phase = "ScalingDown"

	// PhaseTerminating means a custom resource is in the process of being removed
	PhaseTerminating Phase = "Terminating"

	// PhaseError means an error occurred with custom resource management
	PhaseError Phase = "Error"
)

// ConditionType represents the type of condition for Splunk Enterprise CRs
type ConditionType string

const (
	// ConditionReady indicates the resource is fully operational and serving
	ConditionReady ConditionType = "Ready"

	// ConditionProgressing indicates actual state change is in progress (scaling, upgrading)
	ConditionProgressing ConditionType = "Progressing"

	// ConditionPaused indicates reconciliation is paused via annotation
	ConditionPaused ConditionType = "Paused"

	// ConditionStalled indicates the resource is stalled due to a failure that will not self-recover
	ConditionStalled ConditionType = "Stalled"

	// ConditionRestarting indicates a rolling restart of pods is in progress, gated by PDB
	ConditionRestarting ConditionType = "Restarting"

	// ConditionNoahPeersReady indicates that every expected peer for a workload is up in Noah.
	ConditionNoahPeersReady ConditionType = "NoahPeersReady"

	// ConditionNoahDependencyResolved indicates whether the referenced NoahCluster and its
	// authentication Secret were both found and usable.
	ConditionNoahDependencyResolved ConditionType = "NoahDependencyResolved"

	// ConditionVersionPrerequisitesMet reports whether prerequisites for the requested Splunk version are met.
	ConditionVersionPrerequisitesMet ConditionType = "VersionPrerequisitesMet"
)

// ConditionReason represents the reason for a condition's status
type ConditionReason string

const (
	// Ready=True reasons
	ReasonAllReplicasReady ConditionReason = "AllReplicasReady"

	// Ready=False reasons
	ReasonReplicasNotReady   ConditionReason = "ReplicasNotReady"
	ReasonReconcileFailed    ConditionReason = "ReconcileFailed"
	ReasonDependencyNotReady ConditionReason = "DependencyNotReady"
	ReasonConfigurationError ConditionReason = "ConfigurationError"

	// Progressing=True reasons
	ReasonScaling   ConditionReason = "Scaling"
	ReasonUpgrading ConditionReason = "Upgrading"

	// Progressing=False reasons
	ReasonStable ConditionReason = "Stable"

	// Paused=True reasons
	ReasonPausedByAnnotation ConditionReason = "PausedByAnnotation"

	// Paused=False reasons
	ReasonNotPaused ConditionReason = "NotPaused"

	// Stalled reasons
	ReasonStalled    ConditionReason = "Stalled"
	ReasonNotStalled ConditionReason = "NotStalled"

	// Restarting reasons
	ReasonRollingRestartInProgress ConditionReason = "RollingRestartInProgress"
	ReasonRollingRestartComplete   ConditionReason = "RollingRestartComplete"
	ReasonRestartBlockedByPDB      ConditionReason = "RestartBlockedByPDB"
	ReasonRestartCheckIncomplete   ConditionReason = "RestartCheckIncomplete"

	// NoahDependencyResolved reasons
	ReasonNoahDependencyResolved   ConditionReason = "NoahDependencyResolved"
	ReasonNoahDependencyMissing    ConditionReason = "NoahDependencyMissing"
	ReasonNoahConfigurationInvalid ConditionReason = "NoahConfigurationInvalid"
	ReasonNoahDependencyUnknown    ConditionReason = "NoahDependencyUnknown"

	// NoahPeersReady reasons
	ReasonNoahPeersReady            ConditionReason = "NoahPeersReady"
	ReasonNoahPeersNotReady         ConditionReason = "NoahPeersNotReady"
	ReasonNoahPeerObservationFailed ConditionReason = "NoahPeerObservationFailed"
	ReasonNoahOperationFailed       ConditionReason = "NoahOperationFailed"
	ReasonNoahCacheWarmTimeout      ConditionReason = "NoahCacheWarmTimeout"

	// VersionPrerequisitesMet reasons
	ReasonVersionPolicyEvaluationFailed ConditionReason = "VersionPolicyEvaluationFailed"
	ReasonKVMigrationIncomplete         ConditionReason = "KVMigrationIncomplete"
	ReasonKVServiceNotReady             ConditionReason = "KVServiceNotReady"

	// Ready=False causes specific to SearchHeadCluster, promoted onto the
	// generic Ready reason above when applicable (see
	// pkg/splunk/reconcile/searchheadcluster's refineReadyReason)
	ReasonNoCaptainElected  ConditionReason = "NoCaptainElected"
	ReasonBelowMinimumPeers ConditionReason = "BelowMinimumPeers"
	ReasonDeployerNotReady  ConditionReason = "DeployerNotReady"

	// Progressing=True cause specific to SearchHeadCluster: a member has an
	// in-flight lifecycle operation (Detaining/Draining/Recycling/Removing).
	ReasonMemberOperationInProgress ConditionReason = "MemberOperationInProgress"
)

// Probe defines set of configurable values for Startup, Readiness, and Liveness probes
type Probe struct {
	// Number of seconds after the container has started before liveness probes are initiated.
	// More info: https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle#container-probes
	// +optional
	InitialDelaySeconds int32 `json:"initialDelaySeconds,omitempty"`
	// Number of seconds after which the probe times out.
	// More info: https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle#container-probes
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// How often (in seconds) to perform the probe.
	// +optional
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`
	// Minimum consecutive failures for the probe to be considered failed after having succeeded.
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// CommonWorkloadSpec defines workload settings shared by KVService and Splunk Enterprise CRD types.
type CommonWorkloadSpec struct {
	Spec `json:",inline"`

	// List of one or more Kubernetes volumes. These will be mounted in all pod containers as as /mnt/<name>
	// +optional
	Volumes []corev1.Volume `json:"volumes,omitempty"`

	// ServiceAccount is the service account used by the pods deployed by the CRD.
	// If not specified uses the default serviceAccount for the namespace as per
	// https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#use-the-default-service-account-to-access-the-api-server
	// +optional
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// ExtraEnv refers to extra environment variables to be passed to the Splunk instance containers
	// WARNING: Setting environment variables used by Splunk or Ansible will affect Splunk installation and operation
	// +optional
	ExtraEnv []corev1.EnvVar `json:"extraEnv,omitempty"`

	// Sets imagePullSecrets if image is being pulled from a private registry.
	// See https://kubernetes.io/docs/tasks/configure-pod-container/pull-image-private-registry/
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// ReadinessInitialDelaySeconds defines initialDelaySeconds(See https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-readiness-probes) for Readiness probe
	// Note: If needed, Operator overrides with a higher value
	// +kubebuilder:validation:Minimum=0
	ReadinessInitialDelaySeconds int32 `json:"readinessInitialDelaySeconds"`

	// LivenessInitialDelaySeconds defines initialDelaySeconds(See https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-a-liveness-command) for the Liveness probe
	// Note: If needed, Operator overrides with a higher value
	// +kubebuilder:validation:Minimum=0
	LivenessInitialDelaySeconds int32 `json:"livenessInitialDelaySeconds"`

	// Certs lists TLS certificates to mount into Splunk pods.
	// Each entry references a Kubernetes Secret containing tls.crt and tls.key.
	// When role is set, the cert is mounted at the fixed platform path
	// /mnt/tls/splunk-<role>-tls-cert/. When role is unset, the cert is mounted
	// as-is at /mnt/tls/<secretRef.name>/. At most one entry per role is allowed.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:XValidation:rule="self.filter(c, has(c.role) && c.role == 'server').size() <= 1 && self.filter(c, has(c.role) && c.role == 'input').size() <= 1",message="at most one entry per role is allowed"
	// +optional
	Certs []CertSpec `json:"certs,omitempty"`
}

// StorageLayout selects how persistent storage is allocated to each Splunk pod.
// +kubebuilder:validation:Enum=Separate;Single
type StorageLayout string

const (
	// StorageLayoutSeparate uses separate persistent volumes for each pod.
	StorageLayoutSeparate StorageLayout = "Separate"

	// StorageLayoutSingle uses one shared persistent volume for each pod.
	StorageLayoutSingle StorageLayout = "Single"
)

// CommonSplunkSpec defines the desired state of parameters that are common across all Splunk Enterprise CRD types
// +kubebuilder:validation:XValidation:rule="has(self.singleVolumeStorageConfig) == has(oldSelf.singleVolumeStorageConfig)",message="singleVolumeStorageConfig is immutable after creation"
// +kubebuilder:validation:XValidation:rule="!has(self.singleVolumeStorageConfig) || self.storageLayout == 'Single'",message="singleVolumeStorageConfig requires storageLayout to be Single"
// +kubebuilder:validation:XValidation:rule="self.storageLayout != 'Single' || !has(self.etcVolumeStorageConfig) || (!has(self.etcVolumeStorageConfig.storageClassName) && !has(self.etcVolumeStorageConfig.storageCapacity) && (!has(self.etcVolumeStorageConfig.ephemeralStorage) || !self.etcVolumeStorageConfig.ephemeralStorage))",message="etcVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName or storageCapacity when storageLayout is Single"
// +kubebuilder:validation:XValidation:rule="self.storageLayout != 'Single' || !has(self.varVolumeStorageConfig) || (!has(self.varVolumeStorageConfig.storageClassName) && !has(self.varVolumeStorageConfig.storageCapacity) && (!has(self.varVolumeStorageConfig.ephemeralStorage) || !self.varVolumeStorageConfig.ephemeralStorage))",message="varVolumeStorageConfig cannot enable ephemeralStorage or set storageClassName or storageCapacity when storageLayout is Single"
type CommonSplunkSpec struct {
	CommonWorkloadSpec `json:",inline"`

	// StorageLayout selects separate volumes or a single shared PVC per pod.
	// Defaults to Separate. The layout is immutable after creation.
	// +kubebuilder:validation:Required
	// +kubebuilder:default=Separate
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storageLayout is immutable after creation"
	StorageLayout StorageLayout `json:"storageLayout,omitempty"`

	// SingleVolumeStorageConfig configures the shared PVC when StorageLayout is Single.
	// The configuration cannot be added, removed, or changed after creation.
	// +optional
	SingleVolumeStorageConfig *SingleVolumeStorageConfig `json:"singleVolumeStorageConfig,omitempty"`

	// Storage configuration for /opt/splunk/etc volume
	// +optional
	EtcVolumeStorageConfig StorageClassSpec `json:"etcVolumeStorageConfig,omitempty"`

	// Storage configuration for /opt/splunk/var volume
	// +optional
	VarVolumeStorageConfig StorageClassSpec `json:"varVolumeStorageConfig,omitempty"`

	// Inline map of default.yml overrides used to initialize the environment
	Defaults string `json:"defaults"`

	// Full path or URL for one or more default.yml files, separated by commas
	DefaultsURL string `json:"defaultsUrl"`

	// Full path or URL for one or more defaults.yml files specific
	// to App install, separated by commas.  The defaults listed here
	// will be installed on the CM, standalone, search head deployer
	// or license manager instance.
	DefaultsURLApps string `json:"defaultsUrlApps"`

	// Full path or URL for a Splunk Enterprise license file
	LicenseURL string `json:"licenseUrl"`

	// LicenseMasterRef refers to a Splunk Enterprise license manager managed by the operator within Kubernetes
	// +optional
	LicenseMasterRef corev1.ObjectReference `json:"licenseMasterRef,omitempty"`

	// LicenseManagerRef refers to a Splunk Enterprise license manager managed by the operator within Kubernetes
	// +optional
	LicenseManagerRef corev1.ObjectReference `json:"licenseManagerRef,omitempty"`

	// ClusterMasterRef refers to a Splunk Enterprise indexer cluster managed by the operator within Kubernetes
	ClusterMasterRef corev1.ObjectReference `json:"clusterMasterRef"`

	// ClusterManagerRef refers to a Splunk Enterprise indexer cluster managed by the operator within Kubernetes
	ClusterManagerRef corev1.ObjectReference `json:"clusterManagerRef"`

	// MonitoringConsoleRef refers to a Splunk Enterprise monitoring console managed by the operator within Kubernetes
	MonitoringConsoleRef corev1.ObjectReference `json:"monitoringConsoleRef"`

	// Mock to differentiate between UTs and actual reconcile
	Mock bool `json:"Mock"`

	// LivenessProbe as defined in https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-a-liveness-command
	// +optional
	// +kubebuilder:default:={"initialDelaySeconds":30,"timeoutSeconds":30,"periodSeconds":30,"failureThreshold":3}
	LivenessProbe *Probe `json:"livenessProbe,omitempty"`

	// ReadinessProbe as defined in https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-readiness-probes
	// +optional
	// +kubebuilder:default:={"initialDelaySeconds":10,"timeoutSeconds":5,"periodSeconds":5,"failureThreshold":3}
	ReadinessProbe *Probe `json:"readinessProbe,omitempty"`

	// StartupProbe as defined in https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-startup-probes
	// +optional
	// +kubebuilder:default:={"initialDelaySeconds":40,"timeoutSeconds":30,"periodSeconds":30,"failureThreshold":12}
	StartupProbe *Probe `json:"startupProbe,omitempty"`
}

// SplunkUser declares a Splunk user whose password is read from a Secret in
// the same namespace as the custom resource.
// +kubebuilder:validation:XValidation:rule="self.name != 'admin'",message="name must not be admin"
type SplunkUser struct {
	// Name is the Splunk username. Splunk usernames are case-insensitive, so only lowercase names are accepted.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9_-]+$`
	Name string `json:"name"`

	// Roles assigned to the user. They must already exist in Splunk.
	// +kubebuilder:validation:Required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	Roles []string `json:"roles"`

	// PasswordSecretRef names a Secret, in the same namespace, whose
	// "password" key holds the user's password.
	// +kubebuilder:validation:Required
	PasswordSecretRef corev1.LocalObjectReference `json:"passwordSecretRef"`
}

// StorageClassSpec defines storage class configuration
// +kubebuilder:validation:XValidation:rule="!(has(self.storageClassName) && size(self.storageClassName) > 0 && self.ephemeralStorage == true)",message="storageClassName and ephemeralStorage are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!(has(self.storageCapacity) && size(self.storageCapacity) > 0 && self.ephemeralStorage == true)",message="storageCapacity and ephemeralStorage are mutually exclusive"
type StorageClassSpec struct {
	// Name of StorageClass to use for persistent volume claims
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// Storage capacity to request persistent volume claims (default="10Gi" for etc and "100Gi" for var)
	// +optional
	StorageCapacity string `json:"storageCapacity,omitempty"`

	// If true, ephemeral (emptyDir) storage will be used
	// +optional
	// +kubebuilder:default=false
	EphemeralStorage bool `json:"ephemeralStorage,omitempty"`
}

// SingleVolumeStorageConfig defines the persistent storage for the single layout.
// +kubebuilder:validation:XValidation:rule="(has(self.storageClassName) ? self.storageClassName : \"\") == (has(oldSelf.storageClassName) ? oldSelf.storageClassName : \"\") && (has(self.storageCapacity) ? self.storageCapacity : \"\") == (has(oldSelf.storageCapacity) ? oldSelf.storageCapacity : \"\")",message="singleVolumeStorageConfig is immutable after creation"
type SingleVolumeStorageConfig struct {
	// StorageClassName is the name of the StorageClass to use for the shared PVC.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == '' || !format.dns1123Subdomain().validate(self).hasValue()",message="storageClassName must be a valid DNS-1123 subdomain"
	StorageClassName *string `json:"storageClassName,omitempty"`

	// StorageCapacity is the capacity to request for the shared PVC.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == '' || (isQuantity(self) && quantity(self).isGreaterThan(quantity('0')))",message="storageCapacity must be a positive Kubernetes storage quantity"
	StorageCapacity *string `json:"storageCapacity,omitempty"`
}

// SmartStoreSpec defines Splunk indexes and remote storage volume configuration
type SmartStoreSpec struct {
	// List of remote storage volumes
	// +optional
	// +listType=map
	// +listMapKey=name
	VolList []VolumeSpec `json:"volumes,omitempty"`

	// List of Splunk indexes
	// +optional
	// +listType=map
	// +listMapKey=name
	IndexList []IndexSpec `json:"indexes,omitempty"`

	// Default configuration for indexes
	// +optional
	Defaults IndexConfDefaultsSpec `json:"defaults,omitempty"`

	// Defines Cache manager settings
	// +optional
	CacheManagerConf CacheManagerSpec `json:"cacheManager,omitempty"`
}

// CacheManagerSpec defines cachemanager specific configuration
type CacheManagerSpec struct {
	IndexAndCacheManagerCommonSpec `json:",inline"`

	// Eviction policy to use
	// +optional
	EvictionPolicy string `json:"evictionPolicy,omitempty"`

	// Max cache size per partition
	// +optional
	MaxCacheSizeMB uint `json:"maxCacheSize,omitempty"`

	// Additional size beyond 'minFreeSize' before eviction kicks in
	// +optional
	EvictionPaddingSizeMB uint `json:"evictionPadding,omitempty"`

	// Maximum number of buckets that can be downloaded from remote storage in parallel
	// +optional
	MaxConcurrentDownloads uint `json:"maxConcurrentDownloads,omitempty"`

	// Maximum number of buckets that can be uploaded to remote storage in parallel
	// +optional
	MaxConcurrentUploads uint `json:"maxConcurrentUploads,omitempty"`
}

// IndexConfDefaultsSpec defines Splunk indexes.conf global/defaults
type IndexConfDefaultsSpec struct {
	IndexAndGlobalCommonSpec `json:",inline"`
}

// VolumeSpec defines remote volume config
// +kubebuilder:validation:XValidation:rule="!has(self.provider) || self.provider != 'aws' || (has(self.region) && size(self.region) > 0)",message="region is required when provider is aws"
type VolumeSpec struct {
	// Remote volume name
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Remote volume URI
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Endpoint string `json:"endpoint"`

	// Remote volume path
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`

	// Secret object name
	// +optional
	SecretRef string `json:"secretRef,omitempty"`

	// Remote Storage type. Supported values: s3, blob, gcs. s3 works with aws or minio providers, whereas blob works with azure provider, gcs works for gcp.
	// +kubebuilder:validation:Enum=s3;blob;gcs
	Type string `json:"storageType"`

	// App Package Remote Store provider. Supported values: aws, minio, azure, gcp.
	// +optional
	// +kubebuilder:validation:Enum=aws;minio;azure;gcp
	Provider string `json:"provider,omitempty"`

	// Region of the remote storage volume where apps reside. Required for aws, optional for azure and gcp.
	// +optional
	Region string `json:"region,omitempty"`
}

// VolumeAndTypeSpec used to add any custom variables for volume implementation
type VolumeAndTypeSpec struct {
	VolumeSpec `json:",inline"`
}

// IndexSpec defines Splunk index name and storage path
type IndexSpec struct {
	// Splunk index name
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Index location relative to the remote volume path
	// +optional
	RemotePath string `json:"remotePath,omitempty"`

	IndexAndCacheManagerCommonSpec `json:",inline"`

	IndexAndGlobalCommonSpec `json:",inline"`
}

// IndexAndGlobalCommonSpec defines configurations that can be configured at index level or at global level
type IndexAndGlobalCommonSpec struct {
	// Remote Volume name
	// +optional
	VolName string `json:"volumeName,omitempty"`

	// MaxGlobalDataSizeMB defines the maximum amount of space for warm and cold buckets of an index
	// +optional
	MaxGlobalDataSizeMB uint `json:"maxGlobalDataSizeMB,omitempty"`

	// MaxGlobalDataSizeMB defines the maximum amount of cumulative space for warm and cold buckets of an index
	// +optional
	MaxGlobalRawDataSizeMB uint `json:"maxGlobalRawDataSizeMB,omitempty"`
}

// IndexAndCacheManagerCommonSpec defines configurations that can be configured at index level or at server level
type IndexAndCacheManagerCommonSpec struct {
	// Time period relative to the bucket's age, during which the bucket is protected from cache eviction
	// +optional
	HotlistRecencySecs uint `json:"hotlistRecencySecs,omitempty"`

	// Time period relative to the bucket's age, during which the bloom filter file is protected from cache eviction
	// +optional
	HotlistBloomFilterRecencyHours uint `json:"hotlistBloomFilterRecencyHours,omitempty"`
}

// AppSourceDefaultSpec defines config common for defaults and App Sources
type AppSourceDefaultSpec struct {
	// Remote Storage Volume name
	// +optional
	VolName string `json:"volumeName,omitempty"`

	// Scope of the App deployment: cluster, clusterWithPreConfig, local, premiumApps. Scope determines whether the App(s) is/are installed locally, cluster-wide or its a premium app
	// +optional
	Scope string `json:"scope,omitempty"`

	// Properties for premium apps, fill in when scope premiumApps is chosen
	// +optional
	PremiumAppsProps PremiumAppsProps `json:"premiumAppsProps,omitempty"`
}

// PremiumAppsProps represents properties for premium apps such as ES
type PremiumAppsProps struct {
	// Type: enterpriseSecurity for now, can accommodate itsi etc.. later
	// +optional
	// +kubebuilder:validation:Enum=enterpriseSecurity
	Type string `json:"type,omitempty"`

	// Enterpreise Security App defaults
	// +optional
	EsDefaults EsDefaults `json:"esDefaults,omitempty"`
}

// EsDefaults captures defaults for the Enterprise Security App
type EsDefaults struct {
	// Sets the sslEnablement value for ES app installation
	//     strict: Ensure that SSL is enabled
	//             in the web.conf configuration file to use
	//             this mode. Otherwise, the installer exists
	//	     	   with an error. This is the DEFAULT mode used
	//             by the operator if left empty.
	//     auto: Enables SSL in the etc/system/local/web.conf
	//           configuration file.
	//     ignore: Ignores whether SSL is enabled or disabled.
	//
	// +optional
	SslEnablement string `json:"sslEnablement,omitempty"`
}

// AppSourceSpec defines list of App package (*.spl, *.tgz) locations on remote volumes
type AppSourceSpec struct {
	// Logical name for the set of apps placed in this location. Logical name must be unique to the appRepo
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Location relative to the volume path
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Location string `json:"location"`

	AppSourceDefaultSpec `json:",inline"`
}

// AppFrameworkSpec defines the application package remote store repository
type AppFrameworkSpec struct {
	// Defines the default configuration settings for App sources
	Defaults AppSourceDefaultSpec `json:"defaults,omitempty"`

	// Interval in seconds to check the Remote Storage for App changes.
	// The default value for this config is 1 hour(3600 sec),
	// minimum value is 1 minute(60sec) and maximum value is 1 day(86400 sec).
	// We assign the value based on following conditions -
	//    1. If no value or 0 is specified then it means periodic polling is disabled.
	//    2. If anything less than min is specified then we set it to 1 min.
	//    3. If anything more than the max value is specified then we set it to 1 day.
	// +optional
	AppsRepoPollInterval int64 `json:"appsRepoPollIntervalSeconds,omitempty"`

	// App installation period within a reconcile. Apps will be installed during this period before the next reconcile is attempted.
	// Note: Do not change this setting unless instructed to do so by Splunk Support
	// +optional
	// +kubebuilder:validation:Minimum:=30
	// +kubebuilder:default:=90
	SchedulerYieldInterval int64 `json:"appInstallPeriodSeconds,omitempty"`

	// Maximum number of retries to install Apps
	// +optional
	// +kubebuilder:validation:Minimum:=0
	// +kubebuilder:default:=2
	PhaseMaxRetries uint32 `json:"installMaxRetries,omitempty"`

	// List of remote storage volumes
	VolList []VolumeSpec `json:"volumes,omitempty"`

	// List of App sources on remote storage
	// +optional
	// +listType=map
	// +listMapKey=name
	AppSources []AppSourceSpec `json:"appSources,omitempty"`

	// Maximum number of apps that can be downloaded at same time
	// +optional
	// +kubebuilder:validation:Minimum:=0
	MaxConcurrentAppDownloads int64 `json:"maxConcurrentAppDownloads,omitempty"`
}

// AppDeploymentInfo represents a single App deployment information
type AppDeploymentInfo struct {
	// AppName is the name of app archive retrieved from the
	// remote bucket e.g app1.tgz or app2.spl
	AppName          string              `json:"appName"`
	LastModifiedTime string              `json:"lastModifiedTime,omitempty"`
	ObjectHash       string              `json:"objectHash"`
	IsUpdate         bool                `json:"isUpdate"`
	Size             int64               `json:"Size,omitempty"`
	RepoState        AppRepoState        `json:"repoState"`
	DeployStatus     AppDeploymentStatus `json:"deployStatus"`

	// AppPackageTopFolder is the name of top folder when we untar the
	// app archive, which is also assumed to be same as the name of the
	// app after it is installed.
	AppPackageTopFolder string `json:"appPackageTopFolder"`

	// App phase info to track download, copy and install
	PhaseInfo PhaseInfo `json:"phaseInfo,omitempty"`

	// Used to track the copy and install status for each replica member.
	// Each Pod's phase info is mapped to its ordinal value.
	// Ignored, once the DeployStatus is marked as Complete
	AuxPhaseInfo []PhaseInfo `json:"auxPhaseInfo,omitempty"`
}

// AppSrcDeployInfo represents deployment info for list of Apps
type AppSrcDeployInfo struct {
	AppDeploymentInfoList []AppDeploymentInfo `json:"appDeploymentInfo,omitempty"`
}

// BundlePushStageType represents the bundle push status
type BundlePushStageType int

const (
	// BundlePushUninitialized indicates bundle push never happened
	BundlePushUninitialized BundlePushStageType = iota
	// BundlePushPending waiting for all the apps to be copied to the Pod
	BundlePushPending
	// BundlePushInProgress indicates bundle push in progress
	BundlePushInProgress
	// BundlePushComplete bundle push completed
	BundlePushComplete
)

// BundlePushTracker used to track the bundle push status
type BundlePushTracker struct {
	// Represents the current stage. Internal to the App framework
	BundlePushStage BundlePushStageType `json:"bundlePushStage,omitempty"`

	// defines the number of retries completed so far
	RetryCount int32 `json:"retryCount,omitempty"`
}

const (
	// AfwPhase2 represents Phase-2 app framework
	AfwPhase2 uint16 = iota

	// AfwPhase3 represents Phase-3 app framework
	AfwPhase3

	// LatestAfwVersion represents latest App framework version
	LatestAfwVersion = AfwPhase3
)

// AppDeploymentContext for storing the Apps deployment information
type AppDeploymentContext struct {
	// App Framework version info for future use
	Version uint16 `json:"version"`

	// IsDeploymentInProgress indicates if the Apps deployment is in progress
	IsDeploymentInProgress bool `json:"isDeploymentInProgress"`

	// List of App package (*.spl, *.tgz) locations on remote volume
	AppFrameworkConfig AppFrameworkSpec `json:"appRepo,omitempty"`

	// Represents the Apps deployment status
	AppsSrcDeployStatus map[string]AppSrcDeployInfo `json:"appSrcDeployStatus,omitempty"`

	// This is set to the time when we get the list of apps from remote storage.
	LastAppInfoCheckTime int64 `json:"lastAppInfoCheckTime"`

	// Interval in seconds to check the Remote Storage for App changes
	// This is introduced here so that we dont do spec validation in every reconcile just
	// because the spec and status are different.
	AppsRepoStatusPollInterval int64 `json:"appsRepoStatusPollIntervalSeconds,omitempty"`

	// Represents the Status field for maximum number of apps that can be downloaded at same time
	AppsStatusMaxConcurrentAppDownloads int64 `json:"appsStatusMaxConcurrentAppDownloads,omitempty"`

	// Internal to the App framework. Used in case of CM(IDXC) and deployer(SHC)
	BundlePushStatus BundlePushTracker `json:"bundlePushStatus,omitempty"`
}

// AppPhaseStatusType defines the Phase status
type AppPhaseStatusType uint32

// AppPhaseType defines the App Phase
type AppPhaseType string

const (
	// PhaseDownload identifies download phase
	PhaseDownload AppPhaseType = "download"

	// PhasePodCopy identifies pod copy phase
	PhasePodCopy = "podCopy"

	// PhaseInstall identifies install phase for local scoped apps
	PhaseInstall = "install"
)

// PhaseInfo defines the status to track the App framework installation phase
type PhaseInfo struct {
	// Phase type
	Phase AppPhaseType `json:"phase,omitempty"`
	// Status of the phase
	Status AppPhaseStatusType `json:"status,omitempty"`
	// represents number of failures
	FailCount uint32 `json:"failCount,omitempty"`
}

const (
	// AppPkgDownloadPending indicates pending
	AppPkgDownloadPending AppPhaseStatusType = 101
	// AppPkgDownloadInProgress indicates in progress
	AppPkgDownloadInProgress = 102
	// AppPkgDownloadComplete indicates complete
	AppPkgDownloadComplete = 103
	// AppPkgDownloadError indicates error after retries
	AppPkgDownloadError = 199
)

const (
	// AppPkgPodCopyPending indicates pending
	AppPkgPodCopyPending AppPhaseStatusType = 201
	// AppPkgPodCopyInProgress indicates in progress
	AppPkgPodCopyInProgress = 202
	// AppPkgPodCopyComplete indicates complete
	AppPkgPodCopyComplete = 203
	// AppPkgMissingFromOperator indicates the downloaded app package is missing
	AppPkgMissingFromOperator = 298
	// AppPkgPodCopyError indicates error after retries
	AppPkgPodCopyError = 299
)

const (
	// AppPkgInstallPending indicates pending
	AppPkgInstallPending AppPhaseStatusType = 301
	// AppPkgInstallInProgress  indicates in progress
	AppPkgInstallInProgress = 302
	// AppPkgInstallComplete indicates complete
	AppPkgInstallComplete = 303
	// AppPkgMissingOnPodError indicates app pkg is not available on Pod for install
	AppPkgMissingOnPodError = 398
	// AppPkgInstallError indicates error after retries
	AppPkgInstallError = 399
)

// StatefulSetScalingType determines if the statefulset is scaling up/down
type StatefulSetScalingType uint32

const (
	// StatefulSetNotScaling indicates sts is not scaling
	StatefulSetNotScaling StatefulSetScalingType = iota
	// StatefulSetScalingUp indicates sts is scaling up
	StatefulSetScalingUp
	// StatefulSetScalingDown indicates sts is scaling down
	StatefulSetScalingDown
)

// CertRole identifies an Ansible-handled Splunk cert. When set, the cert is
// mounted at the fixed path /mnt/tls/splunk-<role>-tls-cert/ so Ansible reads
// from a uniform location regardless of the secret name.
// When unset, the cert is mounted as-is at /mnt/tls/<secretName>/.
type CertRole string

const (
	CertRoleServer CertRole = "server"
	CertRoleInput  CertRole = "input"
)

// CertType identifies the type of certificate. Currently only "tls" is supported.
type CertType string

const (
	CertTypeTLS CertType = "tls"
)

// PrivateKeyRotationPolicy controls whether cert-manager reuses or
// regenerates a certificate's private key on renewal, mirroring
// cert-manager's own PrivateKeyRotationPolicy.
type PrivateKeyRotationPolicy string

const (
	// PrivateKeyRotationPolicyNever reuses the existing private key on renewal.
	PrivateKeyRotationPolicyNever PrivateKeyRotationPolicy = "Never"

	// PrivateKeyRotationPolicyAlways generates a new private key on renewal.
	PrivateKeyRotationPolicyAlways PrivateKeyRotationPolicy = "Always"
)

// IssuerReference identifies a cert-manager Issuer or ClusterIssuer that
// must already exist in the cluster. Unlike cert-manager's own
// cmmeta.ObjectReference, this type has no Group field: cert-manager treats
// an empty Group as its own API group (cert-manager.io), so a Splunk CR has
// no legitimate reason to reference an Issuer/ClusterIssuer from any other
// API group.
type IssuerReference struct {
	// Name of the Issuer or ClusterIssuer.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Kind of the resource being referred to, "Issuer" or "ClusterIssuer".
	// Defaults to "Issuer" when unset.
	// +kubebuilder:validation:Enum=Issuer;ClusterIssuer
	// +kubebuilder:default=Issuer
	// +optional
	Kind string `json:"kind,omitempty"`
}

// CertSpec declares one certificate that should be mounted into Splunk pods.
// IssuerRef/DNSNames: when the referenced Secret does not exist, the operator
// auto-generates it via cert-manager.
type CertSpec struct {
	// SecretRef references the Kubernetes Secret containing the cert material.
	// The Secret must contain tls.crt and tls.key; ca.crt is optional.
	// +kubebuilder:validation:Required
	SecretRef corev1.LocalObjectReference `json:"secretRef"`

	// Role identifies the cert type and determines the fixed platform mount path
	// /mnt/tls/splunk-<role>-tls-cert/. When unset, the cert is mounted as-is
	// at /mnt/tls/<secretRef.name>/.
	// +kubebuilder:validation:Enum=server;input
	// +optional
	Role CertRole `json:"role,omitempty"`

	// Type is the certificate type. Only "tls" is supported.
	// +kubebuilder:default=tls
	// +kubebuilder:validation:Enum=tls
	// +optional
	Type CertType `json:"type,omitempty"`

	// IssuerRef is the cert-manager Issuer or ClusterIssuer to use when
	// auto-generating this cert. The referenced Issuer/ClusterIssuer must
	// already exist in the namespace/cluster — the operator never creates
	// one, and reconciliation fails if it is not found. Required when
	// auto-generation is desired; ignored when secretRef already exists.
	// +optional
	IssuerRef *IssuerReference `json:"issuerRef,omitempty"`

	// DNSNames are the DNS SANs for the generated cert. If absent, SANs are
	// auto-derived from the CR's service and pod FQDNs. Ignored when
	// secretRef already exists.
	// +optional
	DNSNames []string `json:"dnsNames,omitempty"`

	// Duration is the requested validity period of the generated certificate.
	// Defaults to one year when unset. Ignored when secretRef already exists.
	// Note this is only a request — the issuer may choose to ignore it (e.g.
	// a public ACME issuer always issues its own fixed lifetime).
	// +kubebuilder:default:="8760h"
	// +optional
	Duration *metav1.Duration `json:"duration,omitempty"`

	// RenewBefore is how long before expiry cert-manager should renew the
	// generated certificate. Defaults to cert-manager's own default when
	// unset. Ignored when secretRef already exists.
	// No +kubebuilder:default is set here deliberately: cert-manager's own
	// fallback is proportional (2/3 through the cert's actual lifetime, see
	// pkg/util/pki/renewaltime.go), not a fixed value, so a static CRD
	// default would not scale with Duration.
	// +optional
	RenewBefore *metav1.Duration `json:"renewBefore,omitempty"`

	// RotationPolicy controls whether cert-manager reuses the existing
	// private key on renewal ("Never") or generates a new one ("Always").
	// Defaults to "Never" when unset — this mirrors cert-manager's own
	// default for its Certificate.Spec.PrivateKey.RotationPolicy field
	// (kept for backward compatibility upstream); see
	// pkg/controller/certificates/keymanager/keymanager_controller.go in
	// cert-manager, which treats a nil PrivateKey the same as
	// RotationPolicy: "Never". Ignored when secretRef already exists.
	// +kubebuilder:validation:Enum=Never;Always
	// +kubebuilder:default=Never
	// +optional
	RotationPolicy PrivateKeyRotationPolicy `json:"rotationPolicy,omitempty"`
}

// GetCerts returns the list of cert declarations from the CR spec.
// Implemented on each CR type so that the cert-secret watch mapper can
// retrieve spec.certs[] without importing CRD-specific types.

func (cr *Standalone) GetCerts() []CertSpec {
	return cr.Spec.Certs
}

func (cr *IndexerCluster) GetCerts() []CertSpec {
	return cr.Spec.Certs
}

func (cr *SearchHeadCluster) GetCerts() []CertSpec {
	return cr.Spec.Certs
}

func (cr *ClusterManager) GetCerts() []CertSpec {
	return cr.Spec.Certs
}

func (cr *LicenseManager) GetCerts() []CertSpec {
	return cr.Spec.Certs
}

func (cr *MonitoringConsole) GetCerts() []CertSpec {
	return cr.Spec.Certs
}

func (cr *IngestorCluster) GetCerts() []CertSpec {
	return cr.Spec.Certs
}
