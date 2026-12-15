// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

func TestGeneratedManagerWorkloadRBAC(t *testing.T) {
	t.Run("Kustomize manager policy", func(t *testing.T) {
		// Both Kustomize install modes bind the manager and leader-election policies.
		// Namespace mode renders the manager policy as a Role.
		data, err := os.ReadFile("../../../config/rbac/role.yaml")
		require.NoError(t, err)
		var role rbacv1.ClusterRole
		require.NoError(t, yaml.Unmarshal(data, &role))
		data, err = os.ReadFile("../../../config/rbac/leader_election_role.yaml")
		require.NoError(t, err)
		var electionRole rbacv1.Role
		require.NoError(t, yaml.Unmarshal(data, &electionRole))
		checkManagerRules(t, role.Rules, electionRole.Rules)
	})

	t.Run("OLM manager policy", func(t *testing.T) {
		data, err := os.ReadFile("../../../bundle/manifests/splunk-operator.clusterserviceversion.yaml")
		require.NoError(t, err)
		type permissions struct {
			ServiceAccountName string              `json:"serviceAccountName"`
			Rules              []rbacv1.PolicyRule `json:"rules"`
		}
		var bundle struct {
			Spec struct {
				Install struct {
					Spec struct {
						ClusterPermissions []permissions `json:"clusterPermissions"`
						Permissions        []permissions `json:"permissions"`
					} `json:"spec"`
				} `json:"install"`
			} `json:"spec"`
		}
		require.NoError(t, yaml.Unmarshal(data, &bundle))
		managerRules := func(entries []permissions) []rbacv1.PolicyRule {
			var rules []rbacv1.PolicyRule
			for _, entry := range entries {
				if entry.ServiceAccountName == "splunk-operator-controller-manager" {
					rules = append(rules, entry.Rules...)
				}
			}
			return rules
		}
		install := bundle.Spec.Install.Spec
		checkManagerRules(t, managerRules(install.ClusterPermissions), managerRules(install.Permissions))
	})
}

func checkManagerRules(t *testing.T, managerRules, electionRules []rbacv1.PolicyRule) {
	t.Helper()
	allRules := append(slices.Clone(managerRules), electionRules...)
	for _, check := range []struct {
		rules            []rbacv1.PolicyRule
		group            string
		resource         string
		resourceWildcard string
		requiredVerbs    []string
	}{
		{rules: allRules, resource: "serviceaccounts", requiredVerbs: []string{"get", "list", "watch"}},
		{rules: allRules, resource: "pods/exec", resourceWildcard: "*/exec", requiredVerbs: []string{"create", "get"}},
		{rules: allRules, resource: "endpoints"},
		{rules: managerRules, group: "coordination.k8s.io", resource: "leases"},
		{rules: electionRules, group: "coordination.k8s.io", resource: "leases", requiredVerbs: []string{"get", "create", "update"}},
	} {
		unrestricted := make(map[string]bool)
		for _, rule := range check.rules {
			if !slices.Contains(rule.APIGroups, check.group) && !slices.Contains(rule.APIGroups, rbacv1.APIGroupAll) {
				continue
			}
			if !slices.Contains(rule.Resources, check.resource) && !slices.Contains(rule.Resources, rbacv1.ResourceAll) &&
				(check.resourceWildcard == "" || !slices.Contains(rule.Resources, check.resourceWildcard)) {
				continue
			}
			for _, verb := range rule.Verbs {
				require.Contains(t, check.requiredVerbs, verb, "unexpected manager permission on %s", check.resource)
				if len(rule.ResourceNames) == 0 {
					unrestricted[verb] = true
				}
			}
		}
		for _, verb := range check.requiredVerbs {
			require.True(t, unrestricted[verb], "missing unrestricted manager permission to %s %s", verb, check.resource)
		}
	}
}
