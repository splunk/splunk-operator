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

package core_test

import (
	adapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/major_version_upgrade"
	core "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	upgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case"
	clusterk8s "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/k8s"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRestoredCutoverSchedulesOrdinarySourceHealthPass(t *testing.T) {
	core.CheckRestoredCutoverRetry(t, func(t *testing.T, store *clusterk8s.ClusterStateStore) (mvutypes.Intent, *upgrade.MajorUpgradeUseCase) {
		reader := adapter.NewMajorUpgradeStateStore(store)
		intent, enabled, err := reader.ReadMajorUpgradeIntent(t.Context())
		require.NoError(t, err)
		require.True(t, enabled)
		return intent, upgrade.NewMajorUpgradeUseCase(reader, nil, nil, nil, nil, nil, nil)
	})
}
