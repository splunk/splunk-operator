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

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/s3blob"

	corev1 "k8s.io/api/core/v1"
)

// S3Provider accesses application packages in one configured Amazon S3 bucket.
// Package paths are resolved relative to AppSource.spec.s3.path.
type S3Provider struct {
	source *appsv1alpha1.AppSource
	bucket *blob.Bucket
}

var _ Provider = (*S3Provider)(nil)

// NewS3Provider validates the S3 configuration and static credentials, creates
// an AWS client, and opens the configured bucket. Call Check to verify that the
// credentials can list the configured source path.
func NewS3Provider(
	ctx context.Context,
	source *appsv1alpha1.AppSource,
	secret *corev1.Secret,
) (*S3Provider, error) {
	if source == nil {
		return nil, fmt.Errorf("AppSource is nil")
	}
	if source.Spec.S3 == nil {
		return nil, fmt.Errorf("S3 configuration is missing")
	}
	if secret == nil {
		return nil, fmt.Errorf("S3 credential secret is missing")
	}

	accessKey := string(secret.Data["s3_access_key"])
	secretKey := string(secret.Data["s3_secret_key"])
	if accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("S3 credentials are missing")
	}

	cfg, err := config.LoadDefaultConfig(
		ctx,
		config.WithRegion(source.Spec.S3.Region),
		config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				accessKey,
				secretKey,
				"",
			),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}

	var s3Opts []func(*s3.Options)
	if endpoint := source.Spec.S3.Endpoint; endpoint != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.BaseEndpoint = &endpoint
			o.UsePathStyle = true
		})
	}
	s3Client := s3.NewFromConfig(cfg, s3Opts...)

	bucket, err := s3blob.OpenBucket(
		ctx,
		s3Client,
		source.Spec.S3.Bucket,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("open S3 bucket %q: %w", source.Spec.S3.Bucket, err)
	}

	return &S3Provider{
		source: source.DeepCopy(),
		bucket: bucket,
	}, nil
}

// Check verifies that the configured S3 bucket and path can be listed.
func (s *S3Provider) Check(ctx context.Context) error {
	if err := checkBlobPrefix(ctx, s.bucket, s.source.Spec.S3.Path); err != nil {
		return fmt.Errorf("check S3 bucket %q: %w", s.source.Spec.S3.Bucket, err)
	}
	return nil
}

// Resolve returns S3 object metadata for packagePath without downloading it.
func (s *S3Provider) Resolve(
	ctx context.Context,
	packageSpec PackageSpec,
) (*appsv1alpha1.ResolvedArtifact, error) {
	return resolveBlobArtifact(ctx, s.bucket, s.source.Spec.S3.Path, packageSpec.Path)
}

// Open streams the resolved S3 object. The caller must close the returned reader.
func (s *S3Provider) Open(
	ctx context.Context,
	artifact *appsv1alpha1.ResolvedArtifact,
) (io.ReadCloser, error) {
	return openBlobArtifact(ctx, s.bucket, s.source.Spec.S3.Path, artifact)
}

// Close releases the underlying blob bucket.
func (s *S3Provider) Close() error {
	if s.bucket == nil {
		return nil
	}

	return s.bucket.Close()
}
