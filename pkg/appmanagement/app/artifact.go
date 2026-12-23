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
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/ini.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/appmanagement/providers"
	"github.com/splunk/splunk-operator/pkg/logging"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	splutil "github.com/splunk/splunk-operator/pkg/splunk/util"
	"github.com/splunk/splunk-operator/pkg/splunk/workflow/appframework"
)

// MaxAppConfBytes caps the in-memory read of the default/app.conf tar entry
// during package verification.
const MaxAppConfBytes int64 = 1024 * 1024 // 1 MiB

// MaxPackageBytes limits the compressed package downloaded to operator storage.
const MaxPackageBytes int64 = 1 << 30 // 1 GiB

// MaxExpandedPackageBytes limits all expanded archive data, including skipped
// members and padding after the tar end marker.
const MaxExpandedPackageBytes int64 = 4 << 30 // 4 GiB

// Verification uses variables so tests can override the limits with small fixtures.
var (
	maxAppConfBytes         = MaxAppConfBytes
	maxPackageBytes         = MaxPackageBytes
	maxExpandedPackageBytes = MaxExpandedPackageBytes
)

// resolveAppSource fetches the App's references AppSource and gates on it being ready.
// It returns ok=false when the reconciler loop should stop and persist the status (conditions mutated by the function).
// A non-nil error mean the AppSource lookup failed.
func (r *Reconciler) resolveAppSource(
	ctx context.Context,
	appInstance *appsv1alpha1.App,
	logger *slog.Logger,
) (*appsv1alpha1.AppSource, bool, error) {
	// retrieve AppSource
	appSourceInstance := &appsv1alpha1.AppSource{}
	appSourceKey := types.NamespacedName{
		Name:      appInstance.Spec.SourceRef.Name,
		Namespace: appInstance.Namespace,
	}

	if err := r.Get(ctx, appSourceKey, appSourceInstance); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.ErrorContext(ctx, "Failed to get AppSource", "error", err)
			return nil, false, err
		}
		message := "referenced AppSource not found: " + appInstance.Spec.SourceRef.Name
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonAppSourceNotFound, message)
		r.failConditionAndReady(
			appInstance,
			appsv1alpha1.AppConditionSourceReady,
			appsv1alpha1.ReasonAppSourceNotFound,
			message,
		)
		return nil, false, nil
	}

	// check if AppSource is ready
	if !meta.IsStatusConditionTrue(
		appSourceInstance.Status.Conditions,
		appsv1alpha1.AppSourceConditionReady,
	) {
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonAppSourceNotReady, "waiting for AppSource to become Ready")
		r.failConditionAndReady(
			appInstance,
			appsv1alpha1.AppConditionSourceReady,
			appsv1alpha1.ReasonAppSourceNotReady,
			"waiting for AppSource to become Ready",
		)
		return nil, false, nil
	}

	r.setCondition(appInstance, appsv1alpha1.AppConditionSourceReady, metav1.ConditionTrue,
		appsv1alpha1.ReasonAppSourceReady, "AppSource is Ready")

	// appSourceInstance is found, ready, and supported
	return appSourceInstance, true, nil
}

// resolveArtifact resolves the package reference against the AppSource backend and
// saves its metadata to app.status.resolvedArtifact. The returned provider stays open
// for a possible package verification and must be closed by the caller.
func (r *Reconciler) resolveArtifact(
	ctx context.Context,
	logger *slog.Logger,
	appSourceInstance *appsv1alpha1.AppSource,
	appInstance *appsv1alpha1.App,
) (*appsv1alpha1.ResolvedArtifact, providers.Provider, bool, time.Duration) {
	var secret *corev1.Secret
	secretRefName := ""
	if appSourceInstance.Spec.Auth != nil {
		secretRefName = strings.TrimSpace(appSourceInstance.Spec.Auth.SecretRef.Name)
	}
	if secretRefName != "" {
		secret = &corev1.Secret{}
		err := r.Get(ctx, types.NamespacedName{
			Name:      secretRefName,
			Namespace: appSourceInstance.Namespace,
		}, secret)
		if err != nil {
			message := fmt.Sprintf("failed to read AppSource Secret: %v", err)
			logger.ErrorContext(ctx, message, "error", err)
			r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonAppSourceNotReady, message)
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionReady,
				metav1.ConditionFalse,
				appsv1alpha1.ReasonAppSourceNotReady,
				message,
			)

			return nil, nil, false, 0
		}
	}

	provider, err := r.providerFactory().New(
		ctx,
		appSourceInstance,
		secret,
	)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to create AppSource provider", "error", err)

		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonAppSourceTypeUnsupported, err.Error())
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonAppSourceTypeUnsupported,
			err.Error(),
		)

		return nil, nil, false, 0
	}

	packagePath := ""
	if appInstance.Spec.Package != nil && appInstance.Spec.Package.Path != nil {
		packagePath = *appInstance.Spec.Package.Path
	}
	packageSpec := providers.PackageSpec{
		Path:    packagePath,
		AppID:   appInstance.Spec.AppID,
		Version: appInstance.Spec.Version,
	}

	matchedApp, err := provider.Resolve(ctx, packageSpec)

	if err != nil {
		logger.ErrorContext(
			ctx,
			"Package artifact could not be resolved",
			"error",
			err,
			"packagePath",
			packageSpec.Path,
			"appID",
			packageSpec.AppID,
			"version",
			packageSpec.Version,
			"appSource",
			appSourceInstance.Name,
		)

		appInstance.Status.ResolvedArtifact = nil
		// in case the artifact was drifted and removed, remove the drift condition from status
		meta.RemoveStatusCondition(
			&appInstance.Status.Conditions,
			appsv1alpha1.AppConditionArtifactDrift,
		)
		// verification didn't run this cycle, so PackageVerified can no longer be confirmed; remove the stale value
		meta.RemoveStatusCondition(
			&appInstance.Status.Conditions,
			appsv1alpha1.AppConditionPackageVerified,
		)
		var retryErr retryAfterError
		if errors.As(err, &retryErr) {
			retryAfter := retryErr.RetryAfter()
			if retryAfter <= 0 {
				retryAfter = defaultThrottleBackoff
			}
			message := fmt.Sprintf(
				"package artifact resolution throttled; retrying in %s: %v",
				retryAfter,
				err,
			)
			r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonArtifactThrottled, message)
			r.setCondition(
				appInstance,
				appsv1alpha1.AppConditionReady,
				metav1.ConditionFalse,
				appsv1alpha1.ReasonArtifactThrottled,
				message,
			)
			return nil, provider, false, retryAfter
		}
		message := fmt.Sprintf(
			"package artifact for app ID %q and version %q could not be resolved: %v",
			packageSpec.AppID,
			packageSpec.Version,
			err,
		)
		r.warningEvent(ctx, appInstance, appsv1alpha1.ReasonArtifactNotFound, message)
		r.setCondition(
			appInstance,
			appsv1alpha1.AppConditionReady,
			metav1.ConditionFalse,
			appsv1alpha1.ReasonArtifactNotFound,
			message,
		)
		return nil, provider, false, 0

	}

	// populate app.status.artifact
	logger.InfoContext(ctx,
		"Found matching artifact",
		"path",
		matchedApp.ResolvedPath,
		"appID",
		packageSpec.AppID,
		"checksum",
		matchedApp.ETag,
		"size",
		matchedApp.Size,
	)

	appInstance.Status.ResolvedArtifact = matchedApp

	return matchedApp, provider, true, 0
}

func (r *Reconciler) verifyPackage(
	ctx context.Context,
	provider providers.Provider,
	resolvedTarget splcommon.MetaObject,
	appInstance *appsv1alpha1.App,
	matchedApp *appsv1alpha1.ResolvedArtifact,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	logger := logging.FromContext(ctx)
	kind := resolvedTarget.GetObjectKind().GroupVersionKind().Kind

	if matchedApp.ETag == "" {
		return "", fmt.Errorf("resolved artifact ETag must not be empty")
	}
	if matchedApp.Size > maxPackageBytes {
		return "", fmt.Errorf("compressed package exceeds the %d byte limit", maxPackageBytes)
	}

	// to keep the pipeline working as is, create the staging area as such:
	// /opt/splunk/appframework/downloadedApps/<namespace>/<target_king>/<target_name>/<scope>/<app-name>/
	// App has no scope field of its own (targetRef.kind is Standalone-only
	// today); the legacy engine's directory layout still expects a scope
	// segment, and a Standalone install is always local scope in its terms.
	downloadRoot := r.DownloadRoot
	if downloadRoot == "" {
		downloadRoot = appframework.GetResolvedAppDownloadVolume()
	}
	localOperatorAppPath := filepath.Join(
		downloadRoot,
		"downloadedApps",
		appInstance.Namespace,
		kind,
		resolvedTarget.GetName(),
		enterpriseApi.ScopeLocal,
		appInstance.Name,
	) + "/" + splutil.AppPackageFileName(matchedApp.Name, matchedApp.ETag)

	if fileInfo, err := os.Stat(
		localOperatorAppPath,
	); err == nil &&
		fileInfo.Size() == matchedApp.Size {
		logger.InfoContext(ctx, "App package already download on operator pod", "path", localOperatorAppPath)
		file, err := os.Open(localOperatorAppPath)
		if err != nil {
			return "", fmt.Errorf("failed to open downloaded package %q: %w", localOperatorAppPath, err)
		}
		defer file.Close()

		// the package was found, check for app.conf and the [id] stanza
		return verifyAppManifestAndTopFolder(ctx, file, appInstance.Spec.AppID, appInstance.Spec.Version)
	}

	// the path for the operator download directory doesn't exists, create it now
	if err := os.MkdirAll(filepath.Dir(localOperatorAppPath), 0o700); err != nil {
		return "", fmt.Errorf(
			"failed to create operator download directory for %q: %w",
			localOperatorAppPath,
			err,
		)
	}

	reader, err := provider.Open(ctx, matchedApp)
	if err != nil {
		return "", err
	}

	defer reader.Close()

	// create the package file
	file, err := os.Create(localOperatorAppPath)
	if err != nil {
		return "", fmt.Errorf("failed to create local package %q: %w", localOperatorAppPath, err)
	}

	// pass in TeeReader into verifyManifest so the package is fetched once. inspect and write at same time
	topFolder, verifyErr := verifyAppManifestAndTopFolder(
		ctx,
		io.TeeReader(reader, file),
		appInstance.Spec.AppID,
		appInstance.Spec.Version,
	)
	closeErr := file.Close() // explicitly check for close error
	if closeErr != nil {
		closeErr = fmt.Errorf("failed to close download package %q: %w", localOperatorAppPath, closeErr)
	}
	if verifyErr != nil || closeErr != nil {
		// Failed verification, size limits, and cancellation must not leave a
		// partial package for the scheduler or a later reconcile to reuse.
		verifyErr = errors.Join(verifyErr, closeErr)
		if err := os.Remove(localOperatorAppPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", errors.Join(verifyErr, fmt.Errorf("failed to remove partial package %q: %w", localOperatorAppPath, err))
		}
		return "", verifyErr
	}

	logger.InfoContext(ctx, "Downloaded and verified package", "path", localOperatorAppPath)
	return topFolder, nil
}

// capReader enforces a hard ceiling of limit bytes read from src: read from
// capped exactly as you would src. Once capped has been read to EOF (or to
// an error), call exceeded to find out whether src actually had more than
// limit bytes available; calling exceeded before fully draining capped
// gives a meaningless result.
func capReader(src io.Reader, limit int64) (capped io.Reader, exceeded func() bool) {
	limited := &io.LimitedReader{R: src, N: limit + 1}
	return limited, func() bool { return limited.N == 0 }
}

// verifyAppManifest takes in the localOperatorAppPath, a compressed app package, and checks that [id] name
// and [id] version (default/app.conf) matches the expected values
func verifyAppManifest(r io.Reader, expectedAppID, expectedVersion string) error {
	return verifyAppManifestWithContext(context.Background(), r, expectedAppID, expectedVersion)
}

func verifyAppManifestWithContext(ctx context.Context, r io.Reader, expectedAppID, expectedVersion string) error {
	_, err := verifyAppManifestAndTopFolder(ctx, r, expectedAppID, expectedVersion)
	return err
}

// verifyAppManifestAndTopFolder returns the package's app folder only after the
// complete archive and its app identity have passed verification.
func verifyAppManifestAndTopFolder(ctx context.Context, r io.Reader, expectedAppID, expectedVersion string) (string, error) {
	compressed := &packageReader{ctx: ctx, reader: r, remaining: maxPackageBytes, limit: maxPackageBytes, kind: "compressed"}
	gzr, err := gzip.NewReader(compressed)
	if err != nil {
		return "", err
	}
	defer gzr.Close()

	expanded := &packageReader{ctx: ctx, reader: gzr, remaining: maxExpandedPackageBytes, limit: maxExpandedPackageBytes, kind: "expanded"}
	tr := tar.NewReader(expanded)

	var defaultConf []byte
	var appConfPath string
	var topFolder string
	for {
		header, err := tr.Next()

		// Drain through the expanded limit even after tar EOF: padding and
		// other gzip data still count, and gzip must reach EOF to check its CRC.
		if err == io.EOF {
			if _, err := io.Copy(io.Discard, expanded); err != nil {
				return "", fmt.Errorf("failed to finish reading package: %w", err)
			}
			break
		}
		// return any other error
		if err != nil {
			return "", fmt.Errorf("failed to read package content: %w", err)
		}

		name := path.Clean(header.Name)
		if name == "." && header.Typeflag == tar.TypeDir {
			continue
		}
		if path.IsAbs(header.Name) || name == "." || name == ".." || strings.Contains("/"+header.Name+"/", "/../") {
			return "", fmt.Errorf("package contains an unsafe path %q", header.Name)
		}
		folder, _, nested := strings.Cut(name, "/")
		if strings.HasPrefix(folder, "-") || (!nested && header.Typeflag != tar.TypeDir) {
			return "", fmt.Errorf("package entry %q is not inside an app folder", header.Name)
		}
		if topFolder == "" {
			topFolder = folder
		} else if folder != topFolder {
			return "", fmt.Errorf("package contains multiple top-level app folders %q and %q", topFolder, folder)
		}

		// if the header is not a regular file and the file is not default/app.conf, continue
		if header.Typeflag != tar.TypeReg || path.Base(header.Name) != "app.conf" ||
			path.Base(path.Dir(header.Name)) != "default" {
			continue
		}

		// in the case that an app has more than one app.conf, reject the package
		if defaultConf != nil {
			return "", fmt.Errorf(
				"package contains multiple default/app.conf files (%q and %q)",
				appConfPath,
				header.Name,
			)
		}
		if name != path.Join(topFolder, "default", "app.conf") {
			return "", fmt.Errorf("package default/app.conf %q must be directly inside its app folder", header.Name)
		}

		// at this point we should be in default/app.conf. Cap the read
		// independent of header.Size (an untrusted, attacker-controlled tar
		// header field) so a maliciously crafted entry claiming to be a
		// small app.conf can't make the operator allocate unbounded memory.
		cappedEntry, exceededEntryLimit := capReader(tr, maxAppConfBytes)
		defaultConf, err = io.ReadAll(cappedEntry)
		if err != nil {
			return "", fmt.Errorf("failed to read 'default/app.conf' from package %q: %w", header.Name, err)
		}
		if exceededEntryLimit() {
			return "", fmt.Errorf("'default/app.conf' exceeds the %d byte limit", maxAppConfBytes)
		}
		appConfPath = header.Name

	}

	if len(defaultConf) == 0 || defaultConf == nil {
		return "", fmt.Errorf("package might not contain default/app.conf")
	}

	cfg, err := ini.Load(defaultConf)
	if err != nil {
		return "", fmt.Errorf("failed to parse app.conf: %w", err)
	}

	appID := cfg.Section("id").Key("name").String()
	if appID == "" {
		return "", fmt.Errorf("app.conf [id] section is missing 'name'")
	}
	if appID != expectedAppID {
		return "", fmt.Errorf(
			"package app name %q doesnt matches the spec.appID %q",
			appID,
			expectedAppID,
		)
	}

	version := cfg.Section("id").Key("version").String()
	if version == "" {
		return "", fmt.Errorf("app.conf [id] section is missing 'version'")
	}
	if version != expectedVersion {
		return "", fmt.Errorf(
			"package version %q doesnt matches the spec.version %q",
			version,
			expectedVersion,
		)
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	return topFolder, nil
}

// packageReader bounds every read, including reads that tar makes when skipping
// unrelated members. At most one byte beyond the limit is read to distinguish
// an exactly-sized stream from an oversized stream.
type packageReader struct {
	ctx       context.Context
	reader    io.Reader
	remaining int64
	limit     int64
	kind      string
}

func (r *packageReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.remaining < 0 {
		return 0, r.limitError()
	}
	if int64(len(p)) > r.remaining+1 {
		p = p[:r.remaining+1]
	}
	n, err := r.reader.Read(p)
	r.remaining -= int64(n)
	if r.remaining < 0 {
		return n, r.limitError()
	}
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}

func (r *packageReader) limitError() error {
	return fmt.Errorf("%s package exceeds the %d byte limit", r.kind, r.limit)
}
