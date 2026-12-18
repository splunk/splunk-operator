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
	"path/filepath"
	"strings"
	"testing"
)

func TestAppPackageFileName(t *testing.T) {
	const expected = "package.tgz_ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := AppPackageFileName("package.tgz", "abc"); got != expected {
		t.Errorf("AppPackageFileName() = %q, want SHA-256 cache filename %q", got, expected)
	}
	seen := make(map[string]string)
	for _, tag := range []string{"abc", `"abc"`, "foo/bar", "foo_bar", `W/"abc"`, "../../outside"} {
		got := AppPackageFileName("package.tgz", tag)
		if filepath.Base(got) != got || strings.ContainsAny(got, "/\\\x00\"\r\n") {
			t.Errorf("ETag %q produced unsafe filename %q", tag, got)
		}
		if previous, exists := seen[got]; exists {
			t.Errorf("distinct ETags %q and %q share filename %q", previous, tag, got)
		}
		seen[got] = tag
	}
}
