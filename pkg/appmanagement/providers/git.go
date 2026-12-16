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
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"

	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/object"
	gittransport "github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"
	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GitProvider exposes application packages from an immutable on-disk snapshot
// of one Git commit selected by AppSource.spec.git.ref. The snapshot is cloned
// lazily when package contents are first needed.
type GitProvider struct {
	source  *appsv1alpha1.AppSource
	refName plumbing.ReferenceName
	auth    gittransport.AuthMethod

	mu       sync.Mutex
	commit   *object.Commit
	cloneDir string
}

var _ Provider = (*GitProvider)(nil)

func init() {
	// go-git's post-redirect endpoint validation runs after net/http has already
	// sent the redirected request. Reject HTTPS downgrades in CheckRedirect so
	// an authenticated request can never be sent over plain HTTP. Installing
	// this transport for the https protocol covers both reference listing and
	// snapshot fetches.
	gitclient.InstallProtocol("https", githttp.NewClient(&http.Client{
		CheckRedirect: rejectGitHTTPSDowngrade,
	}))
}

func rejectGitHTTPSDowngrade(req *http.Request, _ []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("git HTTPS redirect to non-HTTPS URL %q is not allowed", req.URL)
	}
	return nil
}

// NewGitProvider validates the HTTPS repository URL and resolves the requested
// ref without downloading repository objects. The optional Secret supplies HTTP
// basic-auth username and token credentials. The selected ref is cloned lazily
// by Resolve or Open when repository contents are needed.
func NewGitProvider(
	ctx context.Context,
	source *appsv1alpha1.AppSource,
	secret *corev1.Secret,
) (*GitProvider, error) {
	if source == nil || source.Spec.Git == nil {
		return nil, fmt.Errorf("git configuration is missing")
	}
	if err := validateGitRepoURL(source.Spec.Git.Repo); err != nil {
		return nil, err
	}

	auth, err := gitAuthMethod(secret)
	if err != nil {
		return nil, err
	}

	refName, err := resolveRemoteGitReference(ctx, source.Spec.Git.Repo, source.Spec.Git.Ref, auth)
	if err != nil {
		return nil, err
	}

	return &GitProvider{
		source:  source.DeepCopy(),
		refName: refName,
		auth:    auth,
	}, nil
}

// ensureCommit lazily clones the selected ref into a bounded on-disk snapshot.
// Even a depth-1 shallow clone fetches every blob reachable from the ref's
// tip commit, so cloning into memory (as opposed to disk) would let a large
// repository tree exhaust operator process memory; disk is bounded by the
// node's actual capacity instead. Successful loads are cached so Resolve and
// Open share one clone during a reconciliation. Failed loads are not cached
// (and their clone directory is removed), allowing a later call with a fresh
// context to retry.
func (p *GitProvider) ensureCommit(ctx context.Context) error {
	if p == nil {
		return fmt.Errorf("git repository reference is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.commit != nil {
		return nil
	}
	if p.source == nil || p.source.Spec.Git == nil || p.refName == "" {
		return fmt.Errorf("git repository reference is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	baseDir := gitCloneBaseDir()
	cloneDir, err := os.MkdirTemp(baseDir, "appsource-git-*")
	if err != nil {
		return wrapGitDiskError("create Git clone directory", baseDir, err)
	}
	storer := filesystem.NewStorageWithOptions(osfs.New(cloneDir), cache.NewObjectLRUDefault(), filesystem.Options{
		LargeObjectThreshold: 1 << 20,
	})

	repository, err := git.Init(storer, nil)
	if err != nil {
		_ = os.RemoveAll(cloneDir)
		return fmt.Errorf("initialize Git snapshot: %w", err)
	}
	refSpec := gitconfig.RefSpec(fmt.Sprintf("+%s:%s", p.refName, p.refName))
	remote, err := repository.CreateRemote(&gitconfig.RemoteConfig{
		Name:  "origin",
		URLs:  []string{p.source.Spec.Git.Repo},
		Fetch: []gitconfig.RefSpec{refSpec},
	})
	if err != nil {
		_ = os.RemoveAll(cloneDir)
		return fmt.Errorf("configure Git snapshot remote: %w", err)
	}
	err = remote.FetchContext(ctx, &git.FetchOptions{
		Auth:     p.auth,
		Depth:    1,
		RefSpecs: []gitconfig.RefSpec{refSpec},
		Tags:     git.NoTags,
	})
	if err != nil {
		_ = os.RemoveAll(cloneDir)
		return wrapGitDiskError(fmt.Sprintf("fetch Git ref %q", p.refName), baseDir, err)
	}

	commitHash, err := repository.ResolveRevision(plumbing.Revision(p.refName.String()))
	if err != nil {
		_ = os.RemoveAll(cloneDir)
		return fmt.Errorf("resolve Git ref %q: %w", p.refName, err)
	}
	commit, err := repository.CommitObject(*commitHash)
	if err != nil {
		_ = os.RemoveAll(cloneDir)
		return fmt.Errorf("load commit for Git ref %q: %w", p.refName, err)
	}

	p.cloneDir = cloneDir
	p.commit = commit
	return nil
}

// Check verifies that the configured Git repository and ref were reachable
// during provider construction. Repository objects are intentionally not loaded
// here because backend checks should not clone the repository.
func (p *GitProvider) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p == nil || p.source == nil || p.source.Spec.Git == nil || p.refName == "" {
		return fmt.Errorf("git repository reference is unavailable")
	}
	return nil
}

// Resolve returns file metadata from the provider's commit snapshot. The Git
// blob hash is used as the artifact ETag and the commit time as LastFetchedTime.
func (p *GitProvider) Resolve(ctx context.Context, packageSpec PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	cleanPackagePath, err := validatePackagePath(packageSpec.Path)
	if err != nil {
		return nil, err
	}
	if err := p.ensureCommit(ctx); err != nil {
		return nil, err
	}

	file, err := p.commit.File(cleanPackagePath)
	if err != nil {
		return nil, fmt.Errorf("find package %q in Git ref %q: %w", cleanPackagePath, p.source.Spec.Git.Ref, err)
	}

	return &appsv1alpha1.ResolvedArtifact{
		Name:            path.Base(cleanPackagePath),
		ResolvedPath:    cleanPackagePath,
		ETag:            file.Hash.String(),
		Size:            file.Size,
		LastFetchedTime: metav1.NewTime(p.commit.Committer.When),
	}, nil
}

// Open streams a file from the commit snapshot and rejects it if its Git blob
// hash no longer matches the resolved artifact metadata.
func (p *GitProvider) Open(ctx context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	if artifact == nil {
		return nil, fmt.Errorf("resolved artifact is nil")
	}
	cleanPackagePath, err := validatePackagePath(artifact.ResolvedPath)
	if err != nil {
		return nil, err
	}
	if err := p.ensureCommit(ctx); err != nil {
		return nil, err
	}

	file, err := p.commit.File(cleanPackagePath)
	if err != nil {
		return nil, fmt.Errorf("open package %q from Git: %w", cleanPackagePath, err)
	}
	if file.Hash.String() != artifact.ETag {
		return nil, fmt.Errorf("git package %q changed after resolution", cleanPackagePath)
	}

	return file.Reader()
}

// Close removes the on-disk clone directory, if one was created.
func (p *GitProvider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.cloneDir == "" {
		return nil
	}
	err := os.RemoveAll(p.cloneDir)
	p.cloneDir = ""
	return err
}

// gitCloneBaseDir prefers the shared app staging volume (bounded, tracked
// disk space) for Git clone directories, since even a depth-1 shallow clone
// fetches every blob reachable from the ref's tip commit. The staging volume
// is only mounted inside the deployed operator pod; falling back to the OS
// default temp dir keeps this working under `go test`/`make run` and other
// environments where it isn't present.
func gitCloneBaseDir() string {
	if info, err := os.Stat(splcommon.AppDownloadVolume); err == nil && info.IsDir() {
		return splcommon.AppDownloadVolume
	}
	return ""
}

// wrapGitDiskError makes disk exhaustion in dir unambiguous, instead of
// leaving callers to notice "no space left on device" buried inside an
// otherwise generic clone/mkdir error.
func wrapGitDiskError(op, dir string, err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		if dir == "" {
			dir = os.TempDir()
		}
		return fmt.Errorf("%s: insufficient disk space in %q: %w", op, dir, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// validateGitRepoURL rejects inline credentials. The CRD's CEL validation
// already guarantees the URL is a well-formed https:// URL with no whitespace;
// this only catches what CEL can't: embedded userinfo (e.g. https://user:pass@host).
func validateGitRepoURL(repoURL string) error {
	parsedURL, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return fmt.Errorf("git repository must be a valid HTTPS URL")
	}
	if parsedURL.User != nil {
		return fmt.Errorf("git repository URL must not contain credentials")
	}
	return nil
}

// buildGitAuthMethod translates the referenced Secret into go-git basic auth.
func gitAuthMethod(secret *corev1.Secret) (gittransport.AuthMethod, error) {
	if secret == nil {
		return nil, nil
	}
	username := string(secret.Data["username"])
	token := string(secret.Data["token"])
	if username == "" || token == "" {
		return nil, fmt.Errorf("git credentials are missing")
	}
	return &githttp.BasicAuth{Username: username, Password: token}, nil
}

// resolveGitReference finds the requested ref by exact name, branch short name, or tag short name.
func resolveRemoteGitReference(
	ctx context.Context,
	repoURL string,
	requestedRef string,
	auth gittransport.AuthMethod,
) (plumbing.ReferenceName, error) {
	remote := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{repoURL},
	})
	refs, err := remote.ListContext(ctx, &git.ListOptions{
		Auth:          auth,
		PeelingOption: git.AppendPeeled,
	})
	if err != nil {
		return "", fmt.Errorf("list Git references: %w", err)
	}

	requestedRef = strings.TrimSpace(requestedRef)
	if requestedRef == "" {
		requestedRef = "main"
	}
	exact := plumbing.ReferenceName(requestedRef)
	for _, ref := range refs {
		if !isPeeledGitReference(ref) && ref.Name() == exact {
			return ref.Name(), nil
		}
	}
	for _, ref := range refs {
		if !isPeeledGitReference(ref) && ref.Name().IsBranch() && ref.Name().Short() == requestedRef {
			return ref.Name(), nil
		}
	}
	for _, ref := range refs {
		if !isPeeledGitReference(ref) && ref.Name().IsTag() && ref.Name().Short() == requestedRef {
			return ref.Name(), nil
		}
	}
	return "", fmt.Errorf("git ref %q was not found", requestedRef)
}

// isPeeledGitReference reports whether ref is a peeled annotated-tag companion
// ref, e.g. refs/tags/v1.2.3^{}; callers ignore these synthetic refs when
// matching user-supplied refs.
func isPeeledGitReference(ref *plumbing.Reference) bool {
	return ref != nil && strings.HasSuffix(ref.Name().String(), "^{}")
}
