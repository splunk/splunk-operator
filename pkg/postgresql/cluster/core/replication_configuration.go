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
	"fmt"
	"maps"
	"strings"
)

type replicationField string

const (
	replicationHA       replicationField = "enabled"
	replicationLogical  replicationField = "synchronizeLogicalDecoding"
	replicationFeedback replicationField = "hot_standby_feedback"
	replicationSlots    replicationField = "sync_replication_slots"
)

var replicationFields = [...]replicationField{replicationHA, replicationLogical, replicationFeedback, replicationSlots}

// Value=nil is absence, distinct from an explicit false. Raw preserves GUC aliases.
// Operator and External can both be populated for shared ownership.
type replicationValue struct {
	Value    *bool    `json:"value,omitempty"`
	Raw      string   `json:"raw,omitempty"`
	Operator bool     `json:"operator,omitempty"`
	External []string `json:"external,omitempty"`
}

type replicationConfiguration map[replicationField]replicationValue

type replicationRequirements struct{ Active, FailoverSlots bool }

func replicationBoolean(value bool, operator bool, external ...string) replicationValue {
	return replicationValue{Value: &value, Operator: operator, External: external}
}

// resolveReplicationConfiguration has no Kubernetes side effects. Temporary
// requirements change operator-owned values, never external ownership or intent.
func resolveReplicationConfiguration(base, declarations replicationConfiguration, requirements replicationRequirements) (replicationConfiguration, error) {
	effective := map[replicationField]replicationValue{}
	maps.Copy(effective, base)
	for _, key := range []replicationField{replicationFeedback, replicationSlots} {
		original := base[key]
		declared, present := declarations[key]
		if present {
			if len(original.External) > 0 {
				if !sameReplicationValue(original, declared) {
					return nil, replicationConflict(key, original)
				}
				declared.Raw = original.Raw
			}
			declared.Operator, declared.External = true, original.External
			effective[key] = declared
		} else {
			current := original
			current.Operator = false
			if original.Operator && len(original.External) == 0 {
				current.Value, current.Raw = nil, ""
			}
			effective[key] = current
		}
	}
	required := map[replicationField]bool{}
	if requirements.Active {
		required[replicationHA], required[replicationLogical] = true, true
	}
	logical := requirements.Active || replicationEnabled(effective[replicationLogical])
	if logical || requirements.FailoverSlots {
		required[replicationFeedback] = true
	}
	if requirements.Active || logical && !requirements.FailoverSlots {
		required[replicationHA], required[replicationSlots] = true, true
	}
	for _, key := range replicationFields {
		value := effective[key]
		if required[key] && !replicationEnabled(value) {
			if len(value.External) > 0 {
				return nil, replicationConflict(key, value)
			}
			value.Value, value.Raw, value.Operator = new(true), "", true
		}
		effective[key] = value
	}
	return effective, nil
}

func replicationEnabled(value replicationValue) bool { return value.Value != nil && *value.Value }
func sameReplicationValue(a, b replicationValue) bool {
	return a.Value == nil && b.Value == nil || a.Value != nil && b.Value != nil && *a.Value == *b.Value
}
func replicationConflict(key replicationField, value replicationValue) error {
	return fmt.Errorf("replication setting %s conflicts with external managers [%s]; change or remove their declaration before preparation", key, strings.Join(value.External, ", "))
}
