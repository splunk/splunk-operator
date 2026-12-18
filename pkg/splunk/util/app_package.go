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

package util

import (
	"crypto/sha256"
	"fmt"
)

// AppPackageFileName derives a filesystem-safe cache key from an opaque ETag.
// The hash encodes the filename only; it does not verify package integrity.
// name must be a basename. Callers retain the original ETag for backend requests
// and revision comparisons.
func AppPackageFileName(name, etag string) string {
	return fmt.Sprintf("%s_%x", name, sha256.Sum256([]byte(etag)))
}
