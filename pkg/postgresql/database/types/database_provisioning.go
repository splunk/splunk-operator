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

// Package types defines provider-neutral data exchanged by the
// PostgresDatabase bounded context and its adapters.
package types

type ReclaimPolicy string

const (
	ReclaimDelete ReclaimPolicy = "Delete"
	ReclaimRetain ReclaimPolicy = "Retain"
)

// DatabaseCreationOptions contains PostgreSQL properties fixed when a logical
// database is created.
type DatabaseCreationOptions struct {
	Template         string
	Encoding         string
	Locale           string
	LocaleProvider   string
	LocaleCollate    string
	LocaleCType      string
	ICULocale        string
	ICURules         string
	BuiltinLocale    string
	CollationVersion string
}

// DatabaseMutableOptions contains PostgreSQL properties that remain desired
// state after database creation.
type DatabaseMutableOptions struct {
	IsTemplate       *bool
	AllowConnections *bool
	ConnectionLimit  *int32
	Tablespace       string
}

// DesiredDatabase is the provider-neutral desired state for one logical
// database. ResourceName is its Kubernetes identity; Name is its PostgreSQL
// identity.
type DesiredDatabase struct {
	// BootstrapUID identifies the provider instance with durable privilege proof.
	BootstrapUID string
	ResourceName string
	Name         string
	Owner        string
	Reclaim      ReclaimPolicy
	Extensions   []string
	Creation     DatabaseCreationOptions
	Mutable      DatabaseMutableOptions
}

// ProvisionerTarget identifies the SOK owner and provider cluster without
// exposing provider resources to core.
type ProvisionerTarget struct {
	Namespace            string
	PostgresDatabaseName string
	PostgresDatabaseUID  string
	ProviderClusterName  string
}

// DatabaseIdentity correlates a logical database with its provider resource.
type DatabaseIdentity struct {
	Name         string
	ResourceName string
}

// ExpectedDatabase identifies the resource instance and generation validated by
// Apply, which core matches against the subsequent observation.
type ExpectedDatabase struct {
	Name         string
	ResourceName string
	UID          string
	Generation   int64
}

// DatabaseInstance identifies one observed provider resource.
type DatabaseInstance struct {
	Name         string
	ResourceName string
	UID          string
}

type ApplyResult struct {
	// BootstrapInvalidations reports removal observed while applying desired state.
	BootstrapInvalidations []DatabaseInstance
	// Failures retains each failed identity when independent writes continue.
	Failures map[string]string
	Expected []ExpectedDatabase
	Adopted  []string
}

// ObservedDatabase reports provider convergence for one expected database.
// Applied reports provider convergence. Core additionally matches UID and
// ObservedGeneration against the instance and generation validated by Apply.
type ObservedDatabase struct {
	Name              string
	ResourceName      string
	UID               string
	Found             bool
	Applied           bool
	Generation        int64
	ResourceVersion   string
	IdentityValid     bool
	Owned             bool
	Terminating       bool
	ConnectionsClosed bool
	// RemovalRequested invalidates bootstrap proof even if the provider UID survives.
	RemovalRequested   bool
	ObservedGeneration int64
	Message            string
}

type Observation struct {
	Databases []ObservedDatabase
}

// CloseDatabase identifies one existing instance and the request authorizing
// its closure. It carries no creation, adoption, grant or reclaim intent.
type CloseDatabase struct {
	Instance          DatabaseInstance
	ResourceVersion   string
	RequestGeneration int64
	ProviderUID       string
}

type CloseResult struct {
	Observed               ObservedDatabase
	Pending                bool
	BootstrapInvalidations []DatabaseInstance
}

// DatabaseOperationError preserves the logical identity of a failed provider
// operation so status can invalidate that database without parsing diagnostics.
type DatabaseOperationError struct {
	Database string
	Err      error
}

func (e *DatabaseOperationError) Error() string { return e.Err.Error() }
func (e *DatabaseOperationError) Unwrap() error { return e.Err }

// ProviderObservationError preserves provider destruction separately from an
// unreadable provider so core can invalidate only obsolete privilege proof.
type ProviderObservationError struct {
	Err       error
	Destroyed bool
}

func (e *ProviderObservationError) Error() string { return e.Err.Error() }
func (e *ProviderObservationError) Unwrap() error { return e.Err }

// BootstrapInvalidationRequired prevents erasing observed removal before core
// has durably revoked the affected provider instance's privilege proof.
type BootstrapInvalidationRequired struct{ Instance DatabaseInstance }

func (*BootstrapInvalidationRequired) Error() string {
	return "database removal requires durable bootstrap invalidation"
}
