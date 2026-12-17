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
	"path"

	"github.com/splunk/splunk-operator/api/apps/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// Provider exposes the lifecycle operations shared by every AppSource backend.
// Implementations are created for one AppSource and may retain backend clients or
// a source snapshot until Close is called.
type Provider interface {
	// Check verifies that the configured credentials can access the backend and
	// the configured source location. It does not resolve or download a package.
	Check(ctx context.Context) error

	// Resolve validates the package spec and returns its current backend
	// metadata without downloading the package payload.
	Resolve(ctx context.Context, packageSpec PackageSpec) (*v1alpha1.ResolvedArtifact, error)

	// Open returns a stream for a previously resolved artifact. The caller owns
	// the returned stream and must close it.
	Open(ctx context.Context, artifact *v1alpha1.ResolvedArtifact) (io.ReadCloser, error)

	// Close releases clients and other resources retained by the provider.
	Close() error
}

// PackageSpec contains the three App manifest values used during package
// resolution and verification. Private providers locate the artifact with
// Path; Splunkbase locates it with AppID and Version.
type PackageSpec struct {
	Path    string
	AppID   string
	Version string
}

// Factory creates a Provider from a validated AppSource and its optional
// credential Secret. Kubernetes Secret retrieval remains the caller's
// responsibility.
type Factory interface {
	// New selects and initializes the provider declared by source.Spec.Type.
	New(ctx context.Context, source *v1alpha1.AppSource, secret *corev1.Secret) (Provider, error)
}

// DefaultFactory constructs the built-in S3, GCS, Azure Blob, Git, and
// Splunkbase providers.
type DefaultFactory struct{}

// validatePackagePath normalizes a backend-relative package path and rejects
// absolute paths, empty paths, and traversal outside the configured source root.
func validatePackagePath(packagePath string) (string, error) {
	cleanPackagePath := path.Clean(packagePath)
	if path.IsAbs(cleanPackagePath) || cleanPackagePath == "." || cleanPackagePath == ".." ||
		(len(cleanPackagePath) >= 3 && cleanPackagePath[:3] == "../") {
		return "", fmt.Errorf("invalid package path %q", packagePath)
	}

	return cleanPackagePath, nil
}

// New returns the built-in Provider selected by source.Spec.Type.
func (DefaultFactory) New(
	ctx context.Context,
	source *v1alpha1.AppSource,
	secret *corev1.Secret,
) (Provider, error) {
	if source == nil {
		return nil, fmt.Errorf("AppSource must not be nil")
	}

	switch source.Spec.Type {
	case "s3":
		return NewS3Provider(ctx, source, secret)
	case "gcs":
		return NewGCSProvider(ctx, source, secret)
	case "azureBlob":
		return NewAzureBlobProvider(ctx, source, secret)

	case "git":
		return NewGitProvider(ctx, source, secret)
	case "splunkbase":
		return NewSplunkbaseProvider(ctx, source, secret)
	default:
		return nil, fmt.Errorf(
			"unsupported AppSource type %q", source.Spec.Type,
		)
	}
}
