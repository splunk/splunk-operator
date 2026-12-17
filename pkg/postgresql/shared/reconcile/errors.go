/*
Copyright 2026.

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

package reconcile

import (
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// IsPureConflict reports whether err is non-nil and every non-nil error
// within it is a 409 Conflict. When a business error and a status-write
// conflict are joined together the business error takes priority and this
// returns false, preserving exponential backoff for real failures.
func IsPureConflict(err error) bool {
	if err == nil {
		return false
	}
	// IsConflict searches the whole tree; inspect each leaf so a conflict
	// cannot hide a joined business failure.
	if wrapped, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, child := range wrapped.Unwrap() {
			if child == nil {
				continue
			}
			if !IsPureConflict(child) {
				return false
			}
			found = true
		}
		return found
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return IsPureConflict(wrapped.Unwrap())
	}
	return apierrors.IsConflict(err)
}
