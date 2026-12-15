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

package common

const (
	// LabelKVService selects namespace tenant discovery and per-CR KVService policy.
	LabelKVService = "platform.splunk.com/kvservice"
	// LabelTenant optionally overrides the tenant name for a namespace.
	LabelTenant = "platform.splunk.com/tenant"
	// LabelKVServiceEnabled enables namespace tenant discovery; Enterprise CRs
	// inherit the namespace selection with this value.
	LabelKVServiceEnabled = "enabled"
	// LabelKVServiceDisabled opts one Enterprise CR out of namespace KVService selection.
	LabelKVServiceDisabled = "disabled"
)
