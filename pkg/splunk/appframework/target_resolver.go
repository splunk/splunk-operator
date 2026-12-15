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

package appframework

import (
	"context"
	"fmt"

	enterpriseApiV4 "github.com/splunk/splunk-operator/api/enterprise/v4"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ResolveTarget gets the topology CR references by the kind and name
// from the given namespace, and returns the corresponding topology object.
// This function is similar to fetchCurrentCRWithStatusUpdate but simplified
func ResolveTarget(ctx context.Context, client client.Client, namespace, kind, name string) (splcommon.MetaObject, error) {
	key := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}
	switch kind {
	case "Standalone":
		obj := &enterpriseApiV4.Standalone{}
		if err := client.Get(ctx, key, obj); err != nil {
			return nil, fmt.Errorf("failed to get Standalone %s: %w", key, err)
		}
		return obj, nil
	default:
		return nil, fmt.Errorf("unsupported target kind: %s", kind)
	}
}

func GetDesiredReplicas(resolvedTarget splcommon.MetaObject) int32 {
	switch cr := resolvedTarget.(type) {
	case *enterpriseApiV4.Standalone:
		return cr.Spec.Replicas
	default:
		return 0
	}
}

func GetReadyReplicas(resolvedTarget splcommon.MetaObject) int32 {
	switch cr := resolvedTarget.(type) {
	case *enterpriseApiV4.Standalone:
		return cr.Status.ReadyReplicas
	default:
		return 0
	}
}
