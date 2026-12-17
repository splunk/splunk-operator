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

// +kubebuilder:rbac:groups=apps.splunk.com,resources=appsources,verbs=get
// +kubebuilder:rbac:groups=apps.splunk.com,resources=apps,verbs=list

package validation

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
)

// ValidateAppCreate validates an App on CREATE using only the object itself.
// App's checks (referenced AppSource exists, targetRef/appID uniqueness)
// inherently require Kubernetes API access, so there is nothing to check here;
// use ValidateAppCreateWithContext for the real validation.
func ValidateAppCreate(obj *appsv1alpha1.App) field.ErrorList {
	return nil
}

// ValidateAppCreateWithContext validates an App on CREATE with ValidationContext.
func ValidateAppCreateWithContext(obj *appsv1alpha1.App, vc *ValidationContext) field.ErrorList {
	allErrs := ValidateAppCreate(obj)
	allErrs = append(allErrs, validateAppSourceRef(vc.Ctx, vc.Client, obj)...)
	allErrs = append(allErrs, validateAppUniqueness(vc.Ctx, vc.Client, obj)...)
	return allErrs
}

// ValidateAppUpdate validates an App on UPDATE.
func ValidateAppUpdate(obj, oldObj *appsv1alpha1.App) field.ErrorList {
	return ValidateAppCreate(obj)
}

// ValidateAppUpdateWithContext validates an App on UPDATE with ValidationContext.
func ValidateAppUpdateWithContext(obj, oldObj *appsv1alpha1.App, vc *ValidationContext) field.ErrorList {
	if obj.Spec == oldObj.Spec {
		return nil
	}
	return ValidateAppCreateWithContext(obj, vc)
}

// GetAppWarningsOnCreate returns warnings for App CREATE.
func GetAppWarningsOnCreate(obj *appsv1alpha1.App) []string {
	return nil
}

// GetAppWarningsOnUpdate returns warnings for App UPDATE.
func GetAppWarningsOnUpdate(obj, oldObj *appsv1alpha1.App) []string {
	return nil
}

func validateAppSourceRef(ctx context.Context, reader client.Reader, app *appsv1alpha1.App) field.ErrorList {
	var allErrs field.ErrorList

	sourceRefPath := field.NewPath("spec").Child("sourceRef").Child("name")
	key := client.ObjectKey{Name: app.Spec.SourceRef.Name, Namespace: app.Namespace}

	var source appsv1alpha1.AppSource
	if err := reader.Get(ctx, key, &source); err != nil {
		if apierrors.IsNotFound(err) {
			allErrs = append(allErrs, field.NotFound(sourceRefPath, app.Spec.SourceRef.Name))
			return allErrs
		}

		allErrs = append(allErrs, field.InternalError(sourceRefPath, fmt.Errorf("failed to validate AppSource reference: %w", err)))
		return allErrs
	}

	allErrs = append(allErrs, ValidateAppPackageReference(app, &source)...)

	return allErrs
}

// ValidateAppPackageReference enforces the source-dependent spec.package.path
// contract that CEL cannot express. The App controller also calls it because
// the admission webhook is opt-in.
func ValidateAppPackageReference(app *appsv1alpha1.App, source *appsv1alpha1.AppSource) field.ErrorList {
	packagePath := field.NewPath("spec").Child("package").Child("path")
	hasPath := app.Spec.Package != nil && app.Spec.Package.Path != nil &&
		strings.TrimSpace(*app.Spec.Package.Path) != ""

	if source.Spec.Type == "splunkbase" {
		if hasPath {
			return field.ErrorList{field.Forbidden(packagePath, "must be omitted for Splunkbase AppSources")}
		}
		return nil
	}

	if !hasPath {
		return field.ErrorList{field.Required(packagePath, "required for non-Splunkbase AppSources")}
	}
	return nil
}

func validateAppUniqueness(ctx context.Context, reader client.Reader, app *appsv1alpha1.App) field.ErrorList {
	var allErrs field.ErrorList

	var appList appsv1alpha1.AppList
	if err := reader.List(ctx, &appList, client.InNamespace(app.Namespace)); err != nil {
		return field.ErrorList{field.InternalError(field.NewPath("spec"), fmt.Errorf("failed to validate App uniqueness: %w", err))}
	}

	for i := range appList.Items {
		other := &appList.Items[i]
		if other.Name == app.Name {
			continue
		}

		if other.Spec.AppID == app.Spec.AppID &&
			other.Spec.TargetRef == app.Spec.TargetRef {
			allErrs = append(allErrs, field.Invalid(
				field.NewPath("spec"),
				fmt.Sprintf("%s/%s:%s:%s/%s", app.Namespace, app.Name, app.Spec.AppID, app.Spec.TargetRef.Kind, app.Spec.TargetRef.Name),
				fmt.Sprintf("another App %q already exists in namespace %q with the same targetRef and appID", other.Name, app.Namespace)))
			break
		}
	}

	return allErrs
}
