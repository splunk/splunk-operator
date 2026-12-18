// Copyright (c) 2018-2026 Splunk Inc. All rights reserved.
//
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

package searchheadcluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/k8sops"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const searchHeadPeerListEnv = "SPLUNK_SEARCH_HEAD_URL"

func noahSearchHeadRevisionMatcher(c splcommon.ControllerClient, cr *enterpriseApi.SearchHeadCluster) k8sops.StatefulSetPodRevisionMatcher {
	for _, env := range cr.Spec.ExtraEnv {
		if env.Name == searchHeadPeerListEnv {
			// An explicit override is workload configuration.
			return nil
		}
	}

	// Cache each immutable revision once for this reconcile. Existing Pods can
	// legitimately span several revisions after multiple replica changes.
	revisions := make(map[string]map[string]any)
	load := func(ctx context.Context, sts *appsv1.StatefulSet, name string) (map[string]any, error) {
		if patch, ok := revisions[name]; ok {
			return patch, nil
		}
		var revision appsv1.ControllerRevision
		key := client.ObjectKey{Namespace: sts.Namespace, Name: name}
		if err := c.Get(ctx, key, &revision); err != nil {
			return nil, fmt.Errorf("read Noah search-head ControllerRevision %s: %w", key, err)
		}
		if !metav1.IsControlledBy(&revision, sts) {
			return nil, fmt.Errorf("ControllerRevision %s is not controlled by StatefulSet %s", key, sts.Name)
		}
		patch, err := noahSearchHeadRevisionWithoutPeerList(revision.Data.Raw, cr)
		if err != nil {
			return nil, fmt.Errorf("decode Noah search-head ControllerRevision %s: %w", key, err)
		}
		revisions[name] = patch
		return patch, nil
	}

	return func(ctx context.Context, sts *appsv1.StatefulSet, podRevision string) (bool, error) {
		targetRevision := sts.Status.UpdateRevision
		if targetRevision == "" || sts.Status.ObservedGeneration < sts.Generation {
			return false, nil
		}
		if podRevision == "" {
			return false, fmt.Errorf("search-head Pod revision is missing for StatefulSet %s/%s", sts.Namespace, sts.Name)
		}
		if podRevision == targetRevision {
			return true, nil
		}
		target, err := load(ctx, sts, targetRevision)
		if err != nil {
			return false, err
		}
		current, err := load(ctx, sts, podRevision)
		if err != nil {
			return false, err
		}
		return current != nil && target != nil && reflect.DeepEqual(current, target), nil
	}
}

// StatefulSet ControllerRevisions store a full Pod template replacement patch.
// Ignore the generated peer-list value and order-independent Splunk environment
// ordering. Preserve all fields, including those unknown to the operator.
func noahSearchHeadRevisionWithoutPeerList(raw []byte, cr *enterpriseApi.SearchHeadCluster) (map[string]any, error) {
	var patch map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&patch); err != nil {
		return nil, err
	}
	spec, _ := patch["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	if template["$patch"] != "replace" {
		return nil, fmt.Errorf("expected a full StatefulSet Pod template replacement")
	}
	podSpec, _ := template["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)

	var peerEnv, peerContainer map[string]any
	for _, item := range containers {
		container, _ := item.(map[string]any)
		if container["name"] != "splunk" {
			continue
		}
		env, _ := container["env"].([]any)
		for _, item := range env {
			entry, _ := item.(map[string]any)
			if entry["name"] != searchHeadPeerListEnv {
				continue
			}
			if peerEnv != nil {
				return nil, nil
			}
			peerEnv = entry
			peerContainer = container
		}
	}
	peers, ok := peerEnv["value"].(string)
	if !ok || peers == "" || peerEnv["valueFrom"] != nil {
		return nil, nil
	}
	replicas := int32(strings.Count(peers, ",") + 1)
	if peers != splutil.GetSplunkStatefulsetUrls(cr.Namespace, splcommon.SplunkSearchHead, cr.Name, replicas, false) {
		return nil, nil
	}
	peerEnv["value"] = ""
	normalizeNoahPeerRevisionEnv(peerContainer)
	return patch, nil
}

// StatefulSet updates can sort an existing environment by name. Compare
// full entries by name when ordering cannot affect the container's environment.
func normalizeNoahPeerRevisionEnv(container map[string]any) {
	env, _ := container["env"].([]any)
	byName := make(map[string]any, len(env))
	for _, item := range env {
		entry, _ := item.(map[string]any)
		name, _ := entry["name"].(string)
		if _, duplicate := byName[name]; name == "" || duplicate {
			return
		}
		if value, exists := entry["value"]; exists {
			literal, ok := value.(string)
			if !ok || strings.Contains(literal, "$(") {
				return
			}
		}
		byName[name] = entry
	}
	container["env"] = byName
}
