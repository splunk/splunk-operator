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

package kvservice

import (
	"github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/splunkconfig"
	"github.com/splunk/splunk-operator/pkg/splunk/util"
)

type feature struct {
	connectionString, tenant string
	allowMongoStartup        bool
}

var _ splunkconfig.ConfFeature = (*feature)(nil)

// Conf builds client settings from the resolved connection string and tenant.
// An empty connection string selects local KV Store.
// With a connection string, Splunk owns backend selection and startup migration.
// Connection settings use system/local; overridable lookup defaults use 100-sok.
func Conf(connectionString, tenant string) splunkconfig.ConfFeature {
	return &feature{connectionString: connectionString, tenant: tenant}
}

// LocalConf selects local KV Store and permits MongoDB startup after a per-CR
// opt-out. Data restoration remains a separate migration step.
func LocalConf() splunkconfig.ConfFeature {
	return &feature{allowMongoStartup: true}
}

func (*feature) Name() string { return "kvservice" }

func (f *feature) Contribute(role common.InstanceType) (splunkconfig.ConfSet, error) {
	switch role {
	case common.SplunkStandalone, common.SplunkIndexer, common.SplunkSearchHead,
		common.SplunkClusterManager, common.SplunkLicenseManager, common.SplunkMonitoringConsole,
		common.SplunkClusterMaster, common.SplunkLicenseMaster, common.SplunkDeployer:
		settings := common.StanzaFields{}
		stanzas := common.ConfFileStanzas{"kvstore": settings}
		lookupStanzas := common.ConfFileStanzas{}
		if f.connectionString != "" {
			endpoint, err := util.ParseKVServiceAddress(f.connectionString)
			if err != nil {
				return splunkconfig.ConfSet{}, err
			}
			settings["kvserviceConnectionString"] = endpoint.String()
			stanzas["scs"] = common.StanzaFields{"tenant": f.tenant, "mvl-enabled": "true"}
			// Cursor state is pod-local. Keep the multi-replica default below
			// customer system/local overrides until cursor routing is guaranteed.
			lookupStanzas["inputlookup"] = common.StanzaFields{"inputlookup_cursor": "false"}
		} else {
			// Preserve local KV Store startup behavior when KVService is disabled.
			settings["defaultKVStoreType"] = "local"
			settings["postgresMigrateOnStartup"] = "false"
			if f.allowMongoStartup {
				settings["shutDownMongo"] = "false"
			}
		}
		entries := []common.ConfFileEntry{{
			ConfFileName: "server",
			Value:        common.ConfFileValue{Stanzas: stanzas},
		}}
		if role != common.SplunkIndexer {
			entries = append(entries, common.ConfFileEntry{
				ConfFileName: "limits",
				Value: common.ConfFileValue{
					Directory: splunkconfig.SOKAppDir,
					// An empty target lets Ansible remove its previously owned
					// cursor default when namespace KVService enablement is removed.
					Stanzas: lookupStanzas,
				},
			})
		}
		return splunkconfig.ConfSet{NonSensitive: entries}, nil
	}
	return splunkconfig.ConfSet{}, nil
}
