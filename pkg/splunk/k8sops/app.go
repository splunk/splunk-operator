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

package k8sops

import (
	"context"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GetAppIfPresent returns an App by key. A missing App is returned as (nil, nil)
// so callers can treat deletion that already completed as a successful no-op.
func GetAppIfPresent(
	ctx context.Context,
	c client.Reader,
	key client.ObjectKey,
) (*appsv1alpha1.App, error) {
	app := &appsv1alpha1.App{}
	if err := c.Get(ctx, key, app); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	return app, nil
}

// GetLatestAppForDeletion refetches an App so deletion-time status and metadata
// writes use its latest resource version. A missing App means deletion has
// already completed and is returned as (nil, nil).
func GetLatestAppForDeletion(
	ctx context.Context,
	c client.Reader,
	app *appsv1alpha1.App,
) (*appsv1alpha1.App, error) {
	return GetAppIfPresent(ctx, c, client.ObjectKeyFromObject(app))
}
