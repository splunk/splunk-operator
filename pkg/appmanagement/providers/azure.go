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

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"
	corev1 "k8s.io/api/core/v1"
)

// AzureBlobProvider accesses application packages in one configured Azure Blob
// container. Package paths are resolved relative to AppSource.spec.azureBlob.path.
type AzureBlobProvider struct {
	source *appsv1alpha1.AppSource
	bucket *blob.Bucket
}

var _ Provider = (*AzureBlobProvider)(nil)

// NewAzureBlobProvider validates the Azure configuration and shared-key
// credentials, then opens the configured container. Call Check to verify that
// the credentials can list the configured source path.
func NewAzureBlobProvider(
	ctx context.Context,
	source *appsv1alpha1.AppSource,
	secret *corev1.Secret,
) (*AzureBlobProvider, error) {
	if source == nil || source.Spec.AzureBlob == nil {
		return nil, fmt.Errorf("azure Blob configuration is missing")
	}
	if secret == nil {
		return nil, fmt.Errorf("azure Blob credential secret is missing")
	}

	accountName := string(secret.Data["azure_sa_name"])
	accountKey := string(secret.Data["azure_sa_secret_key"])
	if accountName == "" || accountKey == "" {
		return nil, fmt.Errorf("azure Blob credentials are missing")
	}

	credential, err := azblob.NewSharedKeyCredential(accountName, accountKey)
	if err != nil {
		return nil, fmt.Errorf("create Azure shared key credential: %w", err)
	}

	endpoint := strings.TrimSuffix(strings.TrimSpace(source.Spec.AzureBlob.Endpoint), "/")
	containerName := strings.TrimSpace(source.Spec.AzureBlob.Container)
	containerClient, err := container.NewClientWithSharedKeyCredential(
		fmt.Sprintf("%s/%s", endpoint, containerName),
		credential,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("create Azure container client: %w", err)
	}

	bucket, err := azureblob.OpenBucket(ctx, containerClient, nil)
	if err != nil {
		return nil, fmt.Errorf("open Azure container %q: %w", containerName, err)
	}

	return &AzureBlobProvider{
		source: source.DeepCopy(),
		bucket: bucket,
	}, nil
}

// Check verifies that the configured Azure container and path can be listed.
func (p *AzureBlobProvider) Check(ctx context.Context) error {
	if err := checkBlobPrefix(ctx, p.bucket, p.source.Spec.AzureBlob.Path); err != nil {
		return fmt.Errorf("check Azure container %q: %w", p.source.Spec.AzureBlob.Container, err)
	}
	return nil
}

// Resolve returns Azure blob metadata for packagePath without downloading it.
func (p *AzureBlobProvider) Resolve(ctx context.Context, packageSpec PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	return resolveBlobArtifact(ctx, p.bucket, p.source.Spec.AzureBlob.Path, packageSpec.Path)
}

// Open streams the resolved Azure blob. The caller must close the returned reader.
func (p *AzureBlobProvider) Open(ctx context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	return openBlobArtifact(ctx, p.bucket, p.source.Spec.AzureBlob.Path, artifact)
}

// Close releases the underlying blob container.
func (p *AzureBlobProvider) Close() error {
	if p.bucket == nil {
		return nil
	}
	return p.bucket.Close()
}
