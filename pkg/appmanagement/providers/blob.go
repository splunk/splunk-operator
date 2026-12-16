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

package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// checkBlobPrefix confirms that a blob bucket can be listed at prefix. An empty
// bucket is considered accessible only when checking its root; a configured
// non-empty prefix must contain at least one object. Non-empty prefixes are
// normalized and suffixed with a slash so sibling names do not match.
func checkBlobPrefix(ctx context.Context, bucket *blob.Bucket, prefix string) error {
	if bucket == nil {
		return fmt.Errorf("blob bucket is nil")
	}

	cleanPrefix := strings.TrimSpace(prefix)
	if cleanPrefix != "" {
		cleanPrefix = path.Clean(cleanPrefix)
		if cleanPrefix == "." {
			cleanPrefix = ""
		} else {
			cleanPrefix = strings.TrimSuffix(cleanPrefix, "/") + "/"
		}
	}
	iter := bucket.List(&blob.ListOptions{Prefix: cleanPrefix})
	_, err := iter.Next(ctx)
	if errors.Is(err, io.EOF) {
		// Successfully listing an empty bucket proves that its root is accessible.
		if cleanPrefix == "" {
			return nil
		}
		return fmt.Errorf("no objects found under prefix %q", cleanPrefix)
	}
	if err != nil {
		return fmt.Errorf("list prefix %q: %w", cleanPrefix, err)
	}

	return nil
}

// resolveBlobArtifact resolves a package relative to prefix and converts the
// backend attributes into the API status representation without opening the
// object payload.
func resolveBlobArtifact(
	ctx context.Context,
	bucket *blob.Bucket,
	prefix string,
	packagePath string,
) (*appsv1alpha1.ResolvedArtifact, error) {
	cleanPackagePath, err := validatePackagePath(packagePath)
	if err != nil {
		return nil, err
	}

	objectKey := path.Join(strings.TrimSpace(prefix), cleanPackagePath)
	attrs, err := bucket.Attributes(ctx, objectKey)
	if err != nil {
		return nil, fmt.Errorf("fetch attributes for %q: %w", objectKey, err)
	}

	return &appsv1alpha1.ResolvedArtifact{
		Name:            path.Base(cleanPackagePath),
		ResolvedPath:    cleanPackagePath,
		ETag:            strings.Trim(attrs.ETag, `"`),
		Size:            attrs.Size,
		LastFetchedTime: metav1.NewTime(attrs.ModTime),
	}, nil
}

// openBlobArtifact opens a streaming reader for an artifact below prefix after
// revalidating its resolved path.
func openBlobArtifact(
	ctx context.Context,
	bucket *blob.Bucket,
	prefix string,
	artifact *appsv1alpha1.ResolvedArtifact,
) (io.ReadCloser, error) {
	if artifact == nil {
		return nil, fmt.Errorf("resolved artifact is nil")
	}

	cleanPackagePath, err := validatePackagePath(artifact.ResolvedPath)
	if err != nil {
		return nil, err
	}

	objectKey := path.Join(prefix, cleanPackagePath)
	reader, err := bucket.NewReader(ctx, objectKey, nil)
	if err != nil {
		return nil, fmt.Errorf("open object %q: %w", objectKey, err)
	}

	return reader, nil
}
