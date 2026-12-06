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

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateSBOMFile(t *testing.T) {
	dir := t.TempDir()
	validPath := filepath.Join(dir, "sbom.spdx.json")
	raw := []byte(
		`{"spdxVersion":"SPDX-2.3","dataLicense":"CC0-1.0",` +
			`"SPDXID":"SPDXRef-DOCUMENT","packages":[{"name":"a"},{"name":"b"}]}`,
	)
	if err := os.WriteFile(validPath, raw, 0o600); err != nil {
		t.Fatalf("write valid sbom: %v", err)
	}
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if err := validateSBOMFile(validPath, digest); err != nil {
		t.Fatalf("expected valid SPDX-2.3 SBOM to pass, got %v", err)
	}
	if err := validateSBOMFile(validPath, "sha256:0000"); err == nil {
		t.Fatalf("expected digest mismatch error")
	}

	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"spdxVersion":"SPDX-1.0"}`), 0o600); err != nil {
		t.Fatalf("write bad sbom: %v", err)
	}
	if err := validateSBOMFile(badPath, ""); err == nil {
		t.Fatalf("expected invalid SPDX header error")
	}
}
