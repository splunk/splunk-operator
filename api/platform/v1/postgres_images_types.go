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

package v1

import platform "github.com/splunk/splunk-operator/api/platform/v1alpha1"

// Share field definitions with v1alpha1 so both API versions use the same schema.
type (
	PinnedImageReference  = platform.PinnedImageReference
	PostgresClusterImages = platform.PostgresClusterImages
)

const (
	PostgresMajorVersion17 = platform.PostgresMajorVersion17
	PostgresMajorVersion18 = platform.PostgresMajorVersion18
	DefaultPostgresVersion = platform.DefaultPostgresVersion
)
