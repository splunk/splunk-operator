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
	"fmt"
	"io"
	"strings"

	"cloud.google.com/go/storage"
	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/gcsblob"
	"google.golang.org/api/option"
	corev1 "k8s.io/api/core/v1"
)

// GCSProvider accesses application packages in one configured Google Cloud
// Storage bucket. Package paths are resolved relative to AppSource.spec.gcs.path.
type GCSProvider struct {
	source *appsv1alpha1.AppSource
	bucket *blob.Bucket
	client *storage.Client
}

var _ Provider = (*GCSProvider)(nil)

// NewGCSProvider validates the GCS configuration and service-account JSON,
// creates a storage client, and opens the configured bucket. A custom endpoint
// is honored when configured. Call Check to verify source-path access.
func NewGCSProvider(
	ctx context.Context,
	source *appsv1alpha1.AppSource,
	secret *corev1.Secret,
) (*GCSProvider, error) {
	if source == nil || source.Spec.GCS == nil {
		return nil, fmt.Errorf("GCS configuration is missing")
	}
	if secret == nil || len(secret.Data["key.json"]) == 0 {
		return nil, fmt.Errorf("GCS credential key.json is missing")
	}

	clientOptions := []option.ClientOption{
		option.WithCredentialsJSON(secret.Data["key.json"]),
	}
	if endpoint := strings.TrimSpace(source.Spec.GCS.Endpoint); endpoint != "" {
		clientOptions = append(clientOptions, option.WithEndpoint(endpoint))
	}

	client, err := storage.NewClient(ctx, clientOptions...)
	if err != nil {
		return nil, fmt.Errorf("create GCS client: %w", err)
	}

	bucket, err := gcsblob.OpenBucket(ctx, nil, source.Spec.GCS.Bucket, &gcsblob.Options{Client: client})
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("open GCS bucket %q: %w", source.Spec.GCS.Bucket, err)
	}

	return &GCSProvider{
		source: source.DeepCopy(),
		bucket: bucket,
		client: client,
	}, nil
}

// Check verifies that the configured GCS bucket and path can be listed.
func (p *GCSProvider) Check(ctx context.Context) error {
	if err := checkBlobPrefix(ctx, p.bucket, p.source.Spec.GCS.Path); err != nil {
		return fmt.Errorf("check GCS bucket %q: %w", p.source.Spec.GCS.Bucket, err)
	}
	return nil
}

// Resolve returns GCS object metadata for packagePath without downloading it.
func (p *GCSProvider) Resolve(ctx context.Context, packageSpec PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	return resolveBlobArtifact(ctx, p.bucket, p.source.Spec.GCS.Path, packageSpec.Path)
}

// Open streams the resolved GCS object. The caller must close the returned reader.
func (p *GCSProvider) Open(ctx context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	return openBlobArtifact(ctx, p.bucket, p.source.Spec.GCS.Path, artifact)
}

// Close releases both the blob bucket and the underlying GCS client, returning
// the first close error encountered.
func (p *GCSProvider) Close() error {
	var bucketErr error
	if p.bucket != nil {
		bucketErr = p.bucket.Close()
	}
	if p.client != nil {
		if err := p.client.Close(); bucketErr == nil {
			bucketErr = err
		}
	}
	return bucketErr
}
