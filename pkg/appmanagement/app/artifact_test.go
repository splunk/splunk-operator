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

package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func artifactResolutionClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

type artifactLookupErrorClient struct {
	client.Client
	err error
}

func (c artifactLookupErrorClient) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return c.err
}

func TestResolveAppSourceReadiness(t *testing.T) {
	readErr := errors.New("API unavailable")
	tests := []struct {
		name    string
		reason  string
		exists  bool
		ready   bool
		readErr error
	}{
		{name: "ready source", exists: true, ready: true, reason: appsv1alpha1.ReasonAppSourceReady},
		{name: "source not ready", exists: true, reason: appsv1alpha1.ReasonAppSourceNotReady},
		{name: "missing source", reason: appsv1alpha1.ReasonAppSourceNotFound},
		{name: "API read failure", readErr: readErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &appsv1alpha1.App{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: appsv1alpha1.AppSpec{
					SourceRef: appsv1alpha1.AppSourceRef{Name: "source"},
				},
			}
			source := &appsv1alpha1.AppSource{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: app.Namespace},
			}
			if tt.ready {
				source.Status.Conditions = []metav1.Condition{{Type: appsv1alpha1.AppSourceConditionReady, Status: metav1.ConditionTrue}}
			}
			var objects []client.Object
			if tt.exists {
				objects = append(objects, source)
			}
			r := &Reconciler{Client: artifactResolutionClient(t, objects...)}
			if tt.readErr != nil {
				r.Client = artifactLookupErrorClient{Client: r.Client, err: tt.readErr}
			}
			got, ok, err := r.resolveAppSource(context.Background(), app, slog.New(slog.DiscardHandler))
			if !errors.Is(err, tt.readErr) {
				t.Fatalf("resolveAppSource error = %v, want %v", err, tt.readErr)
			}
			if ok != tt.ready {
				t.Errorf("resolveAppSource ok = %t, want %t", ok, tt.ready)
			}
			if (got != nil) != tt.ready {
				t.Errorf("resolveAppSource source = %v, want source present = %t", got, tt.ready)
			}
			if tt.readErr != nil {
				return
			}
			condition := meta.FindStatusCondition(app.Status.Conditions, appsv1alpha1.AppConditionSourceReady)
			if condition == nil || condition.Reason != tt.reason || (condition.Status == metav1.ConditionTrue) != tt.ready {
				t.Errorf("SourceReady condition = %+v, want %s", condition, tt.reason)
			}
			if !tt.ready {
				ready := meta.FindStatusCondition(app.Status.Conditions, appsv1alpha1.AppConditionReady)
				if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != tt.reason {
					t.Errorf("Ready condition = %+v, want False/%s", ready, tt.reason)
				}
			}
		})
	}
}

type artifactFactoryFunc func(context.Context, *appsv1alpha1.AppSource, *corev1.Secret) (providers.Provider, error)

func (f artifactFactoryFunc) New(ctx context.Context, source *appsv1alpha1.AppSource, secret *corev1.Secret) (providers.Provider, error) {
	return f(ctx, source, secret)
}

type artifactResolutionProvider struct {
	artifactPackageProvider
	artifact   *appsv1alpha1.ResolvedArtifact
	resolveErr error
	requested  providers.PackageSpec
	closed     bool
}

func (p *artifactResolutionProvider) Resolve(_ context.Context, spec providers.PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	p.requested = spec
	return p.artifact, p.resolveErr
}

func (p *artifactResolutionProvider) Close() error { p.closed = true; return nil }

type artifactRetryError struct{ delay time.Duration }

func (e artifactRetryError) Error() string             { return "backend throttled" }
func (e artifactRetryError) RetryAfter() time.Duration { return e.delay }

func TestResolveArtifactOutcomes(t *testing.T) {
	tests := []struct {
		name         string
		secretName   string
		reason       string
		secretExists bool
		noPackage    bool
		factoryErr   error
		resolveErr   error
		wantDelay    time.Duration
	}{
		{name: "anonymous source"},
		{name: "credential secret", secretName: " credentials ", secretExists: true},
		{name: "empty secret reference", secretName: " "},
		{name: "package selected by app ID", noPackage: true},
		{name: "missing secret", secretName: "missing", reason: appsv1alpha1.ReasonAppSourceNotReady},
		{name: "factory error", factoryErr: errors.New("unsupported backend"), reason: appsv1alpha1.ReasonAppSourceTypeUnsupported},
		{name: "artifact not found", resolveErr: errors.New("package missing"), reason: appsv1alpha1.ReasonArtifactNotFound},
		{name: "throttled", resolveErr: fmt.Errorf("resolve: %w", artifactRetryError{delay: 12 * time.Second}), reason: appsv1alpha1.ReasonArtifactThrottled, wantDelay: 12 * time.Second},
		{name: "throttled without delay", resolveErr: artifactRetryError{}, reason: appsv1alpha1.ReasonArtifactThrottled, wantDelay: defaultThrottleBackoff},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			packagePath := "apps/sample.spl"
			app := &appsv1alpha1.App{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: appsv1alpha1.AppSpec{
					AppID:   "sample",
					Version: "1.0.0",
					Package: &appsv1alpha1.AppPackageSpec{Path: &packagePath},
				},
			}
			if tt.noPackage {
				app.Spec.Package = nil
				packagePath = ""
			}
			source := &appsv1alpha1.AppSource{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: app.Namespace},
			}
			if tt.secretName != "" {
				source.Spec.Auth = &appsv1alpha1.AppSourceAuth{SecretRef: corev1.LocalObjectReference{Name: tt.secretName}}
			}
			var objects []client.Object
			if tt.secretExists {
				objects = append(objects, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: app.Namespace},
					Data:       map[string][]byte{"token": []byte("test-token")},
				})
			}
			provider := &artifactResolutionProvider{
				artifact:   &appsv1alpha1.ResolvedArtifact{Name: "sample.spl", ETag: "opaque/revision"},
				resolveErr: tt.resolveErr,
			}
			factoryCalls := 0
			factory := artifactFactoryFunc(func(_ context.Context, gotSource *appsv1alpha1.AppSource, secret *corev1.Secret) (providers.Provider, error) {
				factoryCalls++
				if gotSource != source {
					t.Error("factory did not receive the referenced source")
				}
				if (secret != nil) != tt.secretExists {
					t.Errorf("factory received secret = %v, want secret present = %t", secret, tt.secretExists)
				}
				if secret != nil && string(secret.Data["token"]) != "test-token" {
					t.Error("factory did not receive the referenced credential data")
				}
				return provider, tt.factoryErr
			})
			r := &Reconciler{
				Client:          artifactResolutionClient(t, objects...),
				ProviderFactory: factory,
			}
			app.Status.ResolvedArtifact = &appsv1alpha1.ResolvedArtifact{ETag: "stale"}
			app.Status.Conditions = []metav1.Condition{
				{Type: appsv1alpha1.AppConditionArtifactDrift, Status: metav1.ConditionTrue},
				{Type: appsv1alpha1.AppConditionPackageVerified, Status: metav1.ConditionTrue},
			}
			artifact, returnedProvider, ok, delay := r.resolveArtifact(context.Background(), slog.New(slog.DiscardHandler), source, app)
			if ok != (tt.reason == "") {
				t.Errorf("resolveArtifact ok = %t, want %t", ok, tt.reason == "")
			}
			if delay != tt.wantDelay {
				t.Errorf("resolveArtifact delay = %s, want %s", delay, tt.wantDelay)
			}
			missingSecret := tt.secretName == "missing"
			if missingSecret && factoryCalls != 0 {
				t.Error("factory was called before credentials were available")
			}
			if !missingSecret && factoryCalls != 1 {
				t.Errorf("factory called %d times, want once", factoryCalls)
			}
			if missingSecret || tt.factoryErr != nil {
				if returnedProvider != nil || artifact != nil {
					t.Error("failed initialization returned an artifact or provider")
				}
			} else {
				if returnedProvider != provider || provider.closed {
					t.Error("provider must remain open for caller-owned verification and cleanup")
				}
				if provider.requested != (providers.PackageSpec{Path: packagePath, AppID: app.Spec.AppID, Version: app.Spec.Version}) {
					t.Errorf("provider package request = %+v", provider.requested)
				}
			}
			if tt.resolveErr != nil {
				if artifact != nil || app.Status.ResolvedArtifact != nil {
					t.Error("resolution failure retained a stale artifact")
				}
				for _, conditionType := range []string{appsv1alpha1.AppConditionArtifactDrift, appsv1alpha1.AppConditionPackageVerified} {
					if condition := meta.FindStatusCondition(app.Status.Conditions, conditionType); condition != nil {
						t.Errorf("resolution failure retained stale condition %s", conditionType)
					}
				}
			}
			if ok && (artifact != provider.artifact || app.Status.ResolvedArtifact != artifact) {
				t.Error("resolved artifact was not returned and stored in status")
			}
			if tt.reason != "" {
				ready := meta.FindStatusCondition(app.Status.Conditions, appsv1alpha1.AppConditionReady)
				if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != tt.reason {
					t.Errorf("Ready condition = %+v, want False/%s", ready, tt.reason)
				}
			}
		})
	}
}

// TestCapReader guards against the download-size cap getting lost (letting
// an oversized package fill the operator's staging volume) or firing on
// legitimate, within-limit content.
func TestCapReader(t *testing.T) {
	t.Run("exceeds limit", func(t *testing.T) {
		src := strings.NewReader(strings.Repeat("x", 20))
		capped, exceeded := capReader(src, 10)

		n, err := io.Copy(io.Discard, capped)
		if err != nil {
			t.Errorf("io.Copy returned error: %v", err)
		}
		if n != 11 {
			t.Errorf("copied %d bytes, want 11 (limit+1)", n)
		}
		if !exceeded() {
			t.Error("exceeded() = false, want true for a 20-byte stream capped at 10")
		}
	})

	t.Run("exactly at limit", func(t *testing.T) {
		src := strings.NewReader(strings.Repeat("x", 10))
		capped, exceeded := capReader(src, 10)

		if _, err := io.Copy(io.Discard, capped); err != nil {
			t.Errorf("io.Copy returned error: %v", err)
		}
		if exceeded() {
			t.Error("exceeded() = true, want false for a 10-byte stream capped at 10")
		}
	})

	t.Run("well under limit", func(t *testing.T) {
		src := strings.NewReader("short")
		capped, exceeded := capReader(src, 1<<20)

		if _, err := io.Copy(io.Discard, capped); err != nil {
			t.Errorf("io.Copy returned error: %v", err)
		}
		if exceeded() {
			t.Error("exceeded() = true, want false for a 5-byte stream capped at 1MiB")
		}
	})
}

// buildTestAppPackage returns a gzip-compressed tar archive containing one
// "default/app.conf" entry with the given content.
func buildTestAppPackage(t *testing.T, appConfContent string) []byte {
	t.Helper()

	pkg, err := buildAppConfPackage(appConfContent)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return pkg
}

// buildAppConfPackage returns a gzip-compressed tar archive containing one
// "default/app.conf" entry with the given content. It returns an error
// instead of failing a *testing.T so Ginkgo specs (which have no *testing.T)
// can build packages too.
func buildAppConfPackage(appConfContent string) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	content := []byte(appConfContent)
	if err := tw.WriteHeader(&tar.Header{
		Name: "sample-app/default/app.conf",
		Mode: 0o644,
		Size: int64(len(content)),
	}); err != nil {
		return nil, fmt.Errorf("WriteHeader: %w", err)
	}
	if _, err := tw.Write(content); err != nil {
		return nil, fmt.Errorf("Write: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("tar Close: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("gzip Close: %w", err)
	}
	return buf.Bytes(), nil
}

// TestVerifyAppManifest_RejectsOversizedAppConf guards against an
// oversized default/app.conf tar entry making the operator allocate
// unbounded memory during package verification (header.Size is an
// untrusted, attacker-controlled field; the cap applies regardless of what
// it claims).
func TestVerifyAppManifest_RejectsOversizedAppConf(t *testing.T) {
	original := maxAppConfBytes
	maxAppConfBytes = 10
	defer func() { maxAppConfBytes = original }()

	pkg := buildTestAppPackage(t, strings.Repeat("x", 20))

	err := verifyAppManifest(bytes.NewReader(pkg), "sample-app", "1.0.0")
	if err == nil {
		t.Fatal("verifyAppManifest returned nil, want an error for an oversized app.conf")
	}
	if !strings.Contains(err.Error(), "exceeds the") {
		t.Errorf("error = %q, want it to call out the size limit", err.Error())
	}
}

// TestVerifyAppManifest_AcceptsWithinLimitAppConf is the regression
// counterpart: a legitimately small app.conf must still verify normally.
func TestVerifyAppManifest_AcceptsWithinLimitAppConf(t *testing.T) {
	pkg := buildTestAppPackage(t, "[id]\nname = sample-app\nversion = 1.0.0\n")

	if err := verifyAppManifest(bytes.NewReader(pkg), "sample-app", "1.0.0"); err != nil {
		t.Errorf("verifyAppManifest returned error for a within-limit app.conf: %v", err)
	}
}

type artifactPackageProvider struct {
	data      []byte
	stream    *packageReadCloser
	opens     int
	openedTag string
}

func (p *artifactPackageProvider) Check(context.Context) error { return nil }
func (p *artifactPackageProvider) Close() error                { return nil }
func (p *artifactPackageProvider) Resolve(context.Context, providers.PackageSpec) (*appsv1alpha1.ResolvedArtifact, error) {
	return nil, fmt.Errorf("unexpected Resolve call")
}
func (p *artifactPackageProvider) Open(_ context.Context, artifact *appsv1alpha1.ResolvedArtifact) (io.ReadCloser, error) {
	p.opens++
	p.openedTag = artifact.ETag
	if p.stream != nil {
		return p.stream, nil
	}
	return io.NopCloser(bytes.NewReader(p.data)), nil
}

func TestVerifyPackageETagCache(t *testing.T) {
	pkg := buildTestAppPackage(t, "[id]\nname = sample-app\nversion = 1.0.0\n")
	for _, tag := range []string{"abc123", "foo/bar", `W/"abc"`, "../../outside", ""} {
		t.Run(tag, func(t *testing.T) {
			root := t.TempDir()
			r := &Reconciler{DownloadRoot: root}
			provider := &artifactPackageProvider{data: pkg}
			target := &enterpriseApi.Standalone{
				TypeMeta:   metav1.TypeMeta{Kind: "Standalone"},
				ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"},
			}
			app := &appsv1alpha1.App{
				ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
				Spec:       appsv1alpha1.AppSpec{AppID: "sample-app", Version: "1.0.0"},
			}
			artifact := &appsv1alpha1.ResolvedArtifact{Name: "package.tgz", ETag: tag, Size: int64(len(pkg))}
			app.Status.ResolvedArtifact = artifact
			dir := filepath.Join(root, "downloadedApps", "default", "Standalone", "standalone", "local", "test-app")
			if tag == "abc123" {
				// A valid package under the old filename must be a cache miss.
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "package.tgz_abc123"), pkg, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			topFolder, err := r.verifyPackage(context.Background(), provider, target, app, artifact)
			if tag == "" {
				if err == nil || provider.opens != 0 {
					t.Errorf("empty ETag: error=%v, provider opens=%d; want an error before download", err, provider.opens)
				}
				return
			}
			if err != nil {
				t.Fatalf("verifyPackage: %v", err)
			}
			if topFolder != "sample-app" {
				t.Errorf("verified folder = %q, want sample-app", topFolder)
			}
			filename := filepath.Join(dir, splutil.AppPackageFileName(artifact.Name, tag))
			if got, err := os.ReadFile(filename); err != nil || !bytes.Equal(got, pkg) {
				t.Errorf("staged package: error=%v, got %d bytes, want complete %d-byte package", err, len(got), len(pkg))
			}
			cachedFolder, err := r.verifyPackage(context.Background(), provider, target, app, artifact)
			if err != nil {
				t.Errorf("verifying cached package: %v", err)
			}
			if cachedFolder != topFolder {
				t.Errorf("cached folder = %q, want %q", cachedFolder, topFolder)
			}
			if provider.opens != 1 || provider.openedTag != tag || app.Status.ResolvedArtifact.ETag != tag {
				t.Errorf("provider opens=%d, backend ETag=%q, status ETag=%q; want one download with original ETag %q", provider.opens, provider.openedTag, app.Status.ResolvedArtifact.ETag, tag)
			}
		})
	}
}

// ==== Reconcile: behavior tests ported from MR !2474 (commit 1e47fca19) ====
// Ported from logr.Logger to *slog.Logger (SPL-317274 migrated this package
// off logr after that commit was written). "marks PackageVerified false when
// the package app.conf does not match spec.appID" is intentionally not
// ported at the Reconcile level: it requires splcommon.AppDownloadVolume to
// be writable, and that is a const (not an overridable var) in the current
// codebase, so this scenario can no longer be exercised through a real
// Reconcile call hermetically. The underlying mismatch logic it exercised is
// covered instead by the new TestVerifyAppManifest cases below.

// TestVerifyAppManifest covers the mismatch/malformed-package cases from the
// old suite; the within-limit/oversized-app.conf cases already have their
// own dedicated tests above (TestVerifyAppManifest_AcceptsWithinLimitAppConf,
// TestVerifyAppManifest_RejectsOversizedAppConf), so they aren't repeated here.
func TestVerifyAppManifest(t *testing.T) {
	t.Run("rejects an appID mismatch", func(t *testing.T) {
		pkg := buildTestAppPackage(t, "[id]\nname = sample-app\nversion = 1.2.3\n")
		if err := verifyAppManifest(bytes.NewReader(pkg), "other-app", "1.2.3"); err == nil {
			t.Error("expected appID mismatch to fail verification")
		}
	})

	t.Run("rejects a version mismatch", func(t *testing.T) {
		pkg := buildTestAppPackage(t, "[id]\nname = sample-app\nversion = 1.2.3\n")
		if err := verifyAppManifest(bytes.NewReader(pkg), "sample-app", "9.9.9"); err == nil {
			t.Error("expected version mismatch to fail verification")
		}
	})

	t.Run("rejects a package without default/app.conf", func(t *testing.T) {
		var buf bytes.Buffer
		gzw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gzw)
		_ = tw.Close()
		_ = gzw.Close()

		if err := verifyAppManifest(bytes.NewReader(buf.Bytes()), "sample-app", "1.2.3"); err == nil {
			t.Error("expected missing app.conf to fail verification")
		}
	})
}

func TestVerifyAppManifestAndTopFolder(t *testing.T) {
	for _, tt := range []struct {
		name    string
		entries []string
		folder  string
	}{
		{name: "folder differs from app ID", entries: []string{"actual-folder/default/app.conf"}, folder: "actual-folder"},
		{name: "relative directory entries", entries: []string{"./", "./actual-folder/", "./actual-folder/default/app.conf"}, folder: "actual-folder"},
		{name: "folder with spaces", entries: []string{"actual folder/default/app.conf"}, folder: "actual folder"},
		{name: "missing app folder", entries: []string{"default/app.conf"}},
		{name: "absolute path", entries: []string{"/actual-folder/default/app.conf"}},
		{name: "parent traversal", entries: []string{"../actual-folder/default/app.conf"}},
		{name: "internal traversal", entries: []string{"actual-folder/../other/default/app.conf"}},
		{name: "multiple app folders", entries: []string{"actual-folder/default/app.conf", "other-folder/file"}},
		{name: "nested manifest", entries: []string{"actual-folder/nested/default/app.conf"}},
		{name: "option-like folder", entries: []string{"-actual-folder/default/app.conf"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			tarWriter := tar.NewWriter(gz)
			for _, name := range tt.entries {
				content := "[id]\nname = sample-app\nversion = 1.0.0\n"
				header := &tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, Size: int64(len(content))}
				if strings.HasSuffix(name, "/") {
					header.Typeflag, header.Size, content = tar.TypeDir, 0, ""
				}
				if err := tarWriter.WriteHeader(header); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(tarWriter, content); err != nil {
					t.Fatal(err)
				}
			}
			if err := tarWriter.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			folder, err := verifyAppManifestAndTopFolder(context.Background(), bytes.NewReader(compressed.Bytes()), "sample-app", "1.0.0")
			if (err == nil) != (tt.folder != "") || folder != tt.folder {
				t.Errorf("verified folder = (%q, %v), want %q with an error only for invalid packages", folder, err, tt.folder)
			}
		})
	}
}

func setPackageByteLimits(t *testing.T, compressed, expanded int64) {
	t.Helper()
	previousCompressed, previousExpanded := maxPackageBytes, maxExpandedPackageBytes
	maxPackageBytes, maxExpandedPackageBytes = compressed, expanded
	t.Cleanup(func() {
		maxPackageBytes, maxExpandedPackageBytes = previousCompressed, previousExpanded
	})
}

// NoCompression keeps the gzip trailer after tar EOF, exercising validation
// that must finish reading instead of relying on decompressor read-ahead.
func buildLimitedTestPackage(t *testing.T, unrelatedBytes, trailingBytes int) ([]byte, int64) {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	entries := []struct{ name, content string }{
		{"sample-app/default/app.conf", "[id]\nname = sample-app\nversion = 1.0.0\n"},
	}
	if unrelatedBytes > 0 {
		entries = append(entries, struct{ name, content string }{"sample-app/data/payload", strings.Repeat("x", unrelatedBytes)})
	}
	for _, entry := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.content))}); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if _, err := io.WriteString(tw, entry.content); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	archive.Write(make([]byte, trailingBytes))
	var compressed bytes.Buffer
	gw, err := gzip.NewWriterLevel(&compressed, gzip.NoCompression)
	if err != nil {
		t.Fatalf("NewWriterLevel: %v", err)
	}
	if _, err := gw.Write(archive.Bytes()); err != nil {
		t.Fatalf("gzip Write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return compressed.Bytes(), int64(archive.Len())
}

func TestVerifyAppManifestPackageLimits(t *testing.T) {
	ordinary, expandedSize := buildLimitedTestPackage(t, 0, 0)
	unrelated, _ := buildLimitedTestPackage(t, 8192, 0)
	trailing, _ := buildLimitedTestPackage(t, 0, 8192)
	tests := []struct {
		name       string
		pkg        []byte
		compressed int64
		expanded   int64
		wantErr    string
	}{
		{name: "exact compressed and expanded limits", pkg: ordinary, compressed: int64(len(ordinary)), expanded: expandedSize},
		{name: "over compressed limit", pkg: ordinary, compressed: int64(len(ordinary) - 1), expanded: expandedSize, wantErr: "compressed package exceeds"},
		{name: "over expanded limit", pkg: ordinary, compressed: int64(len(ordinary)), expanded: expandedSize - 1, wantErr: "expanded package exceeds"},
		{name: "oversized unrelated member", pkg: unrelated, compressed: int64(len(unrelated)), expanded: 4096, wantErr: "expanded package exceeds"},
		{name: "expanded data after tar EOF", pkg: trailing, compressed: int64(len(trailing)), expanded: expandedSize, wantErr: "expanded package exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setPackageByteLimits(t, tt.compressed, tt.expanded)
			err := verifyAppManifestWithContext(context.Background(), bytes.NewReader(tt.pkg), "sample-app", "1.0.0")
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("verifyAppManifestWithContext returned error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

type cancelPackageReader struct {
	reader    io.Reader
	cancel    context.CancelFunc
	remaining int
}

func (r *cancelPackageReader) Read(p []byte) (int, error) {
	if r.remaining > 0 && len(p) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= n
	if r.remaining <= 0 {
		r.cancel()
	}
	return n, err
}

func TestVerifyAppManifestHonorsCancellation(t *testing.T) {
	pkg, _ := buildLimitedTestPackage(t, 8192, 0)
	for _, name := range []string{"already cancelled", "cancelled while reading"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var reader io.Reader = bytes.NewReader(pkg)
			if name == "already cancelled" {
				cancel()
			} else {
				reader = &cancelPackageReader{reader: reader, cancel: cancel, remaining: 512}
			}
			if err := verifyAppManifestWithContext(ctx, reader, "sample-app", "1.0.0"); !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want context.Canceled", err)
			}
		})
	}
}

func TestVerifyAppManifestValidatesGzipTrailer(t *testing.T) {
	pkg, _ := buildLimitedTestPackage(t, 0, 8192)
	corrupt := bytes.Clone(pkg)
	corrupt[len(corrupt)-8] ^= 0xff
	for _, tt := range []struct {
		name string
		pkg  []byte
		want error
	}{
		{name: "corrupt checksum", pkg: corrupt, want: gzip.ErrChecksum},
		{name: "truncated trailer", pkg: pkg[:len(pkg)-4], want: io.ErrUnexpectedEOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := verifyAppManifest(bytes.NewReader(tt.pkg), "sample-app", "1.0.0"); !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

type packageReadCloser struct {
	io.Reader
	closed bool
}

func (r *packageReadCloser) Close() error { r.closed = true; return nil }

type packageVerificationFixture struct {
	reconciler *Reconciler
	provider   *artifactPackageProvider
	target     *enterpriseApi.Standalone
	app        *appsv1alpha1.App
	artifact   *appsv1alpha1.ResolvedArtifact
}

func newPackageVerificationFixture(t *testing.T, pkg []byte, etag string) *packageVerificationFixture {
	t.Helper()
	return &packageVerificationFixture{
		reconciler: &Reconciler{DownloadRoot: t.TempDir()},
		provider:   &artifactPackageProvider{stream: &packageReadCloser{Reader: bytes.NewReader(pkg)}},
		target: &enterpriseApi.Standalone{
			TypeMeta:   metav1.TypeMeta{APIVersion: "enterprise.splunk.com/v4", Kind: "Standalone"},
			ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"},
		},
		app: &appsv1alpha1.App{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
			Spec:       appsv1alpha1.AppSpec{AppID: "sample-app", Version: "1.0.0"},
		},
		artifact: &appsv1alpha1.ResolvedArtifact{Name: "package.tgz", ETag: etag, Size: int64(len(pkg))},
	}
}

func (f *packageVerificationFixture) verify(ctx context.Context) error {
	_, err := f.reconciler.verifyPackage(ctx, f.provider, f.target, f.app, f.artifact)
	return err
}

func packageFiles(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, path)
		}
		return err
	}); err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	return paths
}

func TestVerifyPackageRemovesFailedDownloads(t *testing.T) {
	pkg, _ := buildLimitedTestPackage(t, 8192, 0)
	for _, name := range []string{"compressed limit", "expanded limit", "cancelled download"} {
		t.Run(name, func(t *testing.T) {
			fixture := newPackageVerificationFixture(t, pkg, "etag-1")
			// Underreported metadata must not bypass the actual stream limits.
			fixture.artifact.Size = 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wantErr := ""
			switch name {
			case "compressed limit":
				setPackageByteLimits(t, int64(len(pkg)-1), MaxExpandedPackageBytes)
				wantErr = "compressed package exceeds"
			case "expanded limit":
				setPackageByteLimits(t, int64(len(pkg)), 4096)
				wantErr = "expanded package exceeds"
			case "cancelled download":
				fixture.provider.stream.Reader = &cancelPackageReader{reader: bytes.NewReader(pkg), cancel: cancel, remaining: 512}
			}
			err := fixture.verify(ctx)
			if name == "cancelled download" {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("error = %v, want context.Canceled", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, wantErr)
			}
			if fixture.provider.opens != 1 || !fixture.provider.stream.closed {
				t.Errorf("provider opened %d times, stream closed=%t; want one closed download", fixture.provider.opens, fixture.provider.stream.closed)
			}
			if paths := packageFiles(t, fixture.reconciler.DownloadRoot); len(paths) != 0 {
				t.Errorf("failed download left files: %v", paths)
			}
		})
	}
}

func TestVerifyPackageChecksCachedPackageLimits(t *testing.T) {
	pkg, _ := buildLimitedTestPackage(t, 8192, 0)
	fixture := newPackageVerificationFixture(t, pkg, "etag-1")
	if err := fixture.verify(context.Background()); err != nil {
		t.Fatalf("initial verifyPackage: %v", err)
	}
	setPackageByteLimits(t, int64(len(pkg)), 4096)
	if err := fixture.verify(context.Background()); err == nil || !strings.Contains(err.Error(), "expanded package exceeds") {
		t.Errorf("cached verification error = %v, want an expanded-stream limit error", err)
	}
	if fixture.provider.opens != 1 {
		t.Errorf("provider opened %d times, want the cached file checked without re-downloading", fixture.provider.opens)
	}
}

func TestVerifyPackageStagesCompleteArchive(t *testing.T) {
	pkg, _ := buildLimitedTestPackage(t, 0, 8192)
	fixture := newPackageVerificationFixture(t, pkg, "etag-1")
	if err := fixture.verify(context.Background()); err != nil {
		t.Fatalf("verifyPackage: %v", err)
	}
	paths := packageFiles(t, fixture.reconciler.DownloadRoot)
	if len(paths) != 1 {
		t.Fatalf("staged files = %v, want exactly one", paths)
	}
	got, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, pkg) {
		t.Errorf("staged %d bytes, want the complete %d-byte archive", len(got), len(pkg))
	}
}
