// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v4

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseInlineDefaultsRemainSupported(t *testing.T) {
	const manifest = `{"defaults":"splunk:\n  hec:\n    enable: false\n"}`
	var spec CommonSplunkSpec
	require.NoError(t, json.Unmarshal([]byte(manifest), &spec))
	assert.Equal(t, "splunk:\n  hec:\n    enable: false\n", spec.Defaults)
	encoded, err := json.Marshal(spec)
	require.NoError(t, err)
	var actual map[string]any
	require.NoError(t, json.Unmarshal(encoded, &actual))
	assert.Equal(t, spec.Defaults, actual["defaults"])
}
