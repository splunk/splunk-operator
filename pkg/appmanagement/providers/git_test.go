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
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// initLocalGitRepo creates a throwaway local git repository with one commit
// containing the given file, and returns its file:// clone URL and the
// reference name of the branch the commit landed on.
func initLocalGitRepo(t *testing.T, fileName, fileContents string) (repoURL string, ref plumbing.ReferenceName) {
	t.Helper()

	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte(fileContents), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := worktree.Add(fileName); err != nil {
		t.Fatalf("Add: %v", err)
	}
	_, err = worktree.Commit("init", &git.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com"},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	head, err := repo.Head()
	if err != nil {
		t.Fatalf("Head: %v", err)
	}

	return "file://" + dir, head.Name()
}

func TestNewGitProviderValidatesConfigurationAndCredentials(t *testing.T) {
	ctx := context.Background()
	repoURL, ref := initLocalGitRepo(t, "app.conf", "version = 1.0.0\n")
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
		Type: "git",
		Git:  &appsv1alpha1.AppSourceGitSpec{Repo: repoURL, Ref: ref.String()},
	}}
	credentialURLSource := source.DeepCopy()
	credentialURLSource.Spec.Git.Repo = "https://user:token@example.test/repo.git"

	tests := []struct {
		name    string
		source  *appsv1alpha1.AppSource
		secret  *corev1.Secret
		wantErr string
	}{
		{name: "nil source", wantErr: "git configuration is missing"},
		{name: "missing configuration", source: &appsv1alpha1.AppSource{}, wantErr: "git configuration is missing"},
		{name: "URL contains credentials", source: credentialURLSource, wantErr: "must not contain credentials"},
		{name: "incomplete credentials", source: source, secret: &corev1.Secret{Data: map[string][]byte{"username": []byte("user")}}, wantErr: "git credentials are missing"},
		{name: "valid configuration", source: source},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := NewGitProvider(ctx, tt.source, tt.secret)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("NewGitProvider() error = %v, want error containing %q", err, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("NewGitProvider() returned error: %v", err)
				}
				if err := provider.Close(); err != nil {
					t.Errorf("Close() returned error: %v", err)
				}
			}
		})
	}
}

// TestGitProviderMethods exercises the same provider lifecycle as the S3, GCS,
// and Azure Blob tests and verifies that resolution clones to disk and Close
// removes the clone directory.
func TestGitProviderMethods(t *testing.T) {
	ctx := context.Background()
	const packageContents = "version = 1.0.0\n"
	repoURL, ref := initLocalGitRepo(t, "app.conf", packageContents)
	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
		Type: "git",
		Git:  &appsv1alpha1.AppSourceGitSpec{Repo: repoURL, Ref: ref.String()},
	}}
	provider, err := NewGitProvider(ctx, source, nil)
	if err != nil {
		t.Fatalf("NewGitProvider() returned error: %v", err)
	}
	t.Cleanup(func() {
		if err := provider.Close(); err != nil {
			t.Errorf("cleanup Close() returned error: %v", err)
		}
	})

	if err := provider.Check(ctx); err != nil {
		t.Errorf("Check() returned error: %v", err)
	}
	if provider.cloneDir != "" {
		t.Errorf("Check() cloned the repository to %q, want lazy clone", provider.cloneDir)
	}

	artifact, err := provider.Resolve(ctx, PackageSpec{Path: "app.conf"})
	if err != nil {
		t.Fatalf("Resolve() returned error: %v", err)
	}
	if artifact.Name != "app.conf" || artifact.ResolvedPath != "app.conf" || artifact.Size != int64(len(packageContents)) || artifact.ETag == "" {
		t.Errorf("Resolve() returned unexpected artifact: %+v", artifact)
	}
	if provider.cloneDir == "" {
		t.Fatalf("Resolve() did not create an on-disk clone")
	}
	cloneDir := provider.cloneDir
	entries, err := os.ReadDir(cloneDir)
	if err != nil {
		t.Fatalf("clone directory %q is not a real directory on disk: %v", cloneDir, err)
	}
	if len(entries) == 0 {
		t.Errorf("clone directory %q exists but is empty", cloneDir)
	}

	reader, err := provider.Open(ctx, artifact)
	if err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		t.Errorf("reading Open() result returned error: %v", err)
		_ = reader.Close()
		return
	}
	if err := reader.Close(); err != nil {
		t.Errorf("closing Open() result returned error: %v", err)
	}
	if string(content) != packageContents {
		t.Errorf("Open() returned %q, want %q", content, packageContents)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("Close() returned error: %v", err)
	}
	if _, err := os.Stat(cloneDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("clone directory %q still exists after Close() (stat err: %v)", cloneDir, err)
	}
}

func TestGitProviderLoadsExactNonBranchRef(t *testing.T) {
	ctx := context.Background()
	const packageContents = "release = stable\n"
	repoURL, _ := initLocalGitRepo(t, "app.conf", packageContents)
	repository, err := git.PlainOpen(strings.TrimPrefix(repoURL, "file://"))
	if err != nil {
		t.Fatalf("PlainOpen() returned error: %v", err)
	}
	head, err := repository.Head()
	if err != nil {
		t.Fatalf("Head() returned error: %v", err)
	}
	refName := plumbing.ReferenceName("refs/releases/stable")
	if err := repository.Storer.SetReference(plumbing.NewHashReference(refName, head.Hash())); err != nil {
		t.Fatalf("SetReference() returned error: %v", err)
	}

	source := &appsv1alpha1.AppSource{Spec: appsv1alpha1.AppSourceSpec{
		Type: "git",
		Git:  &appsv1alpha1.AppSourceGitSpec{Repo: repoURL, Ref: refName.String()},
	}}
	provider, err := NewGitProvider(ctx, source, nil)
	if err != nil {
		t.Fatalf("NewGitProvider() returned error: %v", err)
	}
	t.Cleanup(func() {
		if err := provider.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})

	artifact, err := provider.Resolve(ctx, PackageSpec{Path: "app.conf"})
	if err != nil {
		t.Fatalf("Resolve() returned error for %q: %v", refName, err)
	}
	reader, err := provider.Open(ctx, artifact)
	if err != nil {
		t.Fatalf("Open() returned error for %q: %v", refName, err)
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		t.Errorf("reading Open() result returned error: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Errorf("closing Open() result returned error: %v", err)
	}
	if string(content) != packageContents {
		t.Errorf("Open() returned %q, want %q", content, packageContents)
	}
}

func TestGitHTTPSRedirectRejectsDowngradeBeforeSendingCredentials(t *testing.T) {
	var requests atomic.Int32
	testHTTPClient := &http.Client{
		CheckRedirect: rejectGitHTTPSDowngrade,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://example.test/info/refs"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}),
	}
	previousHTTPSClient := gitclient.Protocols["https"]
	defer gitclient.InstallProtocol("https", previousHTTPSClient)
	gitclient.InstallProtocol("https", githttp.NewClient(testHTTPClient))

	remote := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{"https://example.test/repo.git"},
	})
	_, err := remote.ListContext(context.Background(), &git.ListOptions{
		Auth: &githttp.BasicAuth{Username: "user", Password: "secret"},
	})
	if err == nil {
		t.Fatal("ListContext() succeeded despite HTTPS downgrade redirect")
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("HTTP transport sent %d requests, want only the initial HTTPS request", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestWrapGitDiskError verifies that wrapGitDiskError reports ENOSPC as
// insufficient disk space naming the affected directory, and leaves other
// errors unlabeled.
func TestWrapGitDiskError(t *testing.T) {
	t.Run("ENOSPC is called out explicitly", func(t *testing.T) {
		underlying := &os.PathError{Op: "write", Path: "/staging/objects/pack/tmp_pack_1", Err: syscall.ENOSPC}
		err := wrapGitDiskError("clone Git ref \"main\"", "/staging", underlying)

		if !errors.Is(err, syscall.ENOSPC) {
			t.Error("wrapped error lost the underlying ENOSPC (errors.Is no longer matches)")
		}
		if !strings.Contains(err.Error(), "insufficient disk space") {
			t.Errorf("error = %q, want it to call out insufficient disk space", err.Error())
		}
		if !strings.Contains(err.Error(), "/staging") {
			t.Errorf("error = %q, want it to name the directory that filled up", err.Error())
		}
	})

	t.Run("falls back to the OS temp dir name when dir is empty", func(t *testing.T) {
		underlying := &os.PathError{Op: "write", Path: "/tmp/x", Err: syscall.ENOSPC}
		err := wrapGitDiskError("create Git clone directory", "", underlying)

		if !strings.Contains(err.Error(), os.TempDir()) {
			t.Errorf("error = %q, want it to name the resolved OS temp dir %q", err.Error(), os.TempDir())
		}
	})

	t.Run("non-disk errors are not relabeled", func(t *testing.T) {
		underlying := fmt.Errorf("authentication required")
		err := wrapGitDiskError("clone Git ref \"main\"", "/staging", underlying)

		if strings.Contains(err.Error(), "insufficient disk space") {
			t.Errorf("error = %q, non-disk errors should not claim insufficient disk space", err.Error())
		}
		if !errors.Is(err, underlying) {
			t.Error("wrapped error lost the underlying cause")
		}
	})
}
