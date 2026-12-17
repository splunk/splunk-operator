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
package core

import (
	"testing"

	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	dbtypes "github.com/splunk/splunk-operator/pkg/postgresql/database/types"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestDatabaseDecisionUsesSharedFactsWithRestrictedTerminalActions(t *testing.T) {
	for _, test := range []struct {
		name             string
		change           func(*databaseFacts)
		normal, terminal databaseAction
		ready            bool
		terminalReady    bool
	}{
		{name: "verified", normal: applyDatabase, terminal: closeExistingDatabase, ready: true, terminalReady: true},
		{name: "requested closure pending", change: func(f *databaseFacts) { f.provider.ConnectionsClosed = false }, normal: applyDatabase, terminal: closeExistingDatabase},
		{name: "unreadable", change: func(f *databaseFacts) { f.read = false }, normal: blockDatabase, terminal: blockDatabase},
		{name: "missing", change: func(f *databaseFacts) { f.provider.Found = false; f.provider.Applied = false }, normal: applyDatabase, terminal: blockDatabase},
		{name: "terminating", change: func(f *databaseFacts) { f.provider.Terminating = true }, normal: blockDatabase, terminal: blockDatabase},
		{name: "foreign", change: func(f *databaseFacts) { f.provider.IdentityValid = false; f.provider.Owned = false }, normal: blockDatabase, terminal: blockDatabase},
		{name: "adoptable", change: func(f *databaseFacts) { f.provider.Owned = false }, normal: applyDatabase, terminal: blockDatabase, ready: true},
		{name: "removed", change: func(f *databaseFacts) { f.provider.RemovalRequested = true }, normal: invalidateDatabase, terminal: invalidateDatabase},
		{name: "known replacement", change: func(f *databaseFacts) { f.provider.UID = "replacement" }, normal: applyDatabase, terminal: blockDatabase},
		{name: "first grant failure", change: func(f *databaseFacts) { f.recorded.DatabaseUID = "" }, normal: applyDatabase, terminal: closeExistingDatabase},
		{name: "unapplied", change: func(f *databaseFacts) { f.provider.Applied = false }, normal: applyDatabase, terminal: closeExistingDatabase},
		{name: "role loss", change: func(f *databaseFacts) { f.roleFailure = "role missing" }, normal: applyDatabase, terminal: closeExistingDatabase},
		{name: "credential loss", change: func(f *databaseFacts) { f.credentialFailure = "credential missing" }, normal: applyDatabase, terminal: closeExistingDatabase},
		{name: "bundle loss", change: func(f *databaseFacts) { f.bundleFailure = "bundle missing" }, normal: applyDatabase, terminal: closeExistingDatabase},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := databaseFacts{definition: platformApi.DatabaseDefinition{Name: "payments", AllowConnections: new(false)}, recorded: platformApi.DatabaseInfo{Name: "payments", DatabaseRef: &corev1.LocalObjectReference{Name: "provider-payments"}, DatabaseUID: "instance"}, resourceName: "provider-payments", read: true, servingEligible: true, provider: dbtypes.ObservedDatabase{Name: "payments", UID: "instance", Found: true, Applied: true, IdentityValid: true, Owned: true, ConnectionsClosed: true}}
			if test.change != nil {
				test.change(&facts)
			}
			normal, terminal := decideDatabase(facts, normalDatabaseMode), decideDatabase(facts, terminalDatabaseMode)
			require.Equal(t, test.normal, normal.action)
			require.Equal(t, test.terminal, terminal.action)
			require.Equal(t, test.ready, normal.ready)
			require.Equal(t, test.terminalReady, terminal.ready)
		})
	}
}

func TestDatabaseProjectionInvalidationOverridesCompletion(t *testing.T) {
	db := scopedTerminalFixture()
	name := db.Spec.Databases[0].Name
	before := db.Status.Databases[0].DeepCopy()
	projectDatabaseRows(db, databaseRowProjection{readiness: databaseReadiness{verified: map[string]bool{name: true}, invalidateBootstrap: []dbtypes.DatabaseInstance{recordedBootstrapInstance(*before)}}, bootstrap: db.Spec.Databases[:1], uids: map[string]types.UID{name: before.DatabaseUID}})
	require.False(t, db.Status.Databases[0].Ready)
	require.Empty(t, db.Status.Databases[0].DatabaseUID, "destructive evidence wins over an earlier completion in the same publication")
	require.Equal(t, before.DatabaseRef, db.Status.Databases[0].DatabaseRef)
}
