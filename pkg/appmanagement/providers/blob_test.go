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
	"io"
	"strings"
	"testing"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	"gocloud.dev/blob/memblob"
)

func TestCheckBlobPrefix(t *testing.T) {
	ctx := context.Background()

	t.Run("nil bucket", func(t *testing.T) {
		if err := checkBlobPrefix(ctx, nil, ""); err == nil || !strings.Contains(err.Error(), "blob bucket is nil") {
			t.Errorf("checkBlobPrefix(nil) error = %v, want nil-bucket error", err)
		}
	})

	t.Run("empty root is accessible", func(t *testing.T) {
		bucket := memblob.OpenBucket(nil)
		defer bucket.Close()
		if err := checkBlobPrefix(ctx, bucket, "  "); err != nil {
			t.Errorf("checkBlobPrefix(empty root) error = %v", err)
		}
	})

	t.Run("non-empty prefix requires an object", func(t *testing.T) {
		bucket := memblob.OpenBucket(nil)
		defer bucket.Close()
		if err := bucket.WriteAll(ctx, "apps-backup/package.tgz", []byte("outside"), nil); err != nil {
			t.Errorf("writing sibling-prefix test object returned error: %v", err)
			return
		}
		if err := checkBlobPrefix(ctx, bucket, " apps "); err == nil || !strings.Contains(err.Error(), `no objects found under prefix "apps/"`) {
			t.Errorf("checkBlobPrefix(sibling prefix only) error = %v, want missing-object error", err)
		}
		if err := bucket.WriteAll(ctx, "apps/package.tgz", []byte("package"), nil); err != nil {
			t.Errorf("writing test object returned error: %v", err)
			return
		}
		if err := checkBlobPrefix(ctx, bucket, "apps/"); err != nil {
			t.Errorf("checkBlobPrefix(populated prefix) error = %v", err)
		}
	})

}

func TestResolveBlobArtifact(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()
	if err := bucket.WriteAll(ctx, "apps/nested/package.tgz", []byte("package data"), nil); err != nil {
		t.Errorf("writing test object returned error: %v", err)
		return
	}
	// memblob computes object attributes, including size and modification time.
	artifact, err := resolveBlobArtifact(ctx, bucket, "apps", "nested/../nested/package.tgz")
	if err != nil {
		t.Errorf("resolveBlobArtifact returned error: %v", err)
		return
	}
	if artifact.Name != "package.tgz" || artifact.ResolvedPath != "nested/package.tgz" || artifact.Size != int64(len("package data")) {
		t.Errorf("unexpected resolved artifact: %+v", artifact)
	}
	if artifact.ETag == "" || strings.Contains(artifact.ETag, `"`) {
		t.Errorf("ETag = %q, want non-empty value without quotes", artifact.ETag)
	}
	if artifact.LastFetchedTime.IsZero() {
		t.Error("LastFetchedTime is zero, want backend modification time")
	}

	for _, packagePath := range []string{"", ".", "../outside.tgz", "/absolute.tgz"} {
		t.Run("invalid path "+packagePath, func(t *testing.T) {
			if _, err := resolveBlobArtifact(ctx, bucket, "apps", packagePath); err == nil {
				t.Errorf("resolveBlobArtifact(%q) succeeded, want validation error", packagePath)
			}
		})
	}
	if _, err := resolveBlobArtifact(ctx, bucket, "apps", "missing.tgz"); err == nil || !strings.Contains(err.Error(), "fetch attributes") {
		t.Errorf("missing-object resolve error = %v, want wrapped attributes error", err)
	}
}

func TestOpenBlobArtifact(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()
	if err := bucket.WriteAll(ctx, "apps/package.tgz", []byte("package data"), nil); err != nil {
		t.Errorf("writing test object returned error: %v", err)
		return
	}

	reader, err := openBlobArtifact(ctx, bucket, "apps", &appsv1alpha1.ResolvedArtifact{ResolvedPath: "package.tgz"})
	if err != nil {
		t.Errorf("openBlobArtifact returned error: %v", err)
		return
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	if err != nil {
		t.Errorf("reading artifact returned error: %v", err)
		return
	}
	if string(content) != "package data" {
		t.Errorf("artifact content = %q, want %q", content, "package data")
	}

	invalidArtifacts := []struct {
		name     string
		artifact *appsv1alpha1.ResolvedArtifact
	}{
		{name: "nil artifact"},
		{name: "path traversal", artifact: &appsv1alpha1.ResolvedArtifact{ResolvedPath: "../outside.tgz"}},
		{name: "absolute path", artifact: &appsv1alpha1.ResolvedArtifact{ResolvedPath: "/absolute.tgz"}},
	}
	for _, tt := range invalidArtifacts {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := openBlobArtifact(ctx, bucket, "apps", tt.artifact); err == nil {
				t.Errorf("openBlobArtifact(%+v) succeeded, want validation error", tt.artifact)
			}
		})
	}
	if _, err := openBlobArtifact(ctx, bucket, "apps", &appsv1alpha1.ResolvedArtifact{ResolvedPath: "missing.tgz"}); err == nil || !strings.Contains(err.Error(), "open object") {
		t.Errorf("missing-object open error = %v, want wrapped open error", err)
	}
}
