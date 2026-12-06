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
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestBuildSBOMDeterministicSPDX23(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	doc1, err := buildSBOM(repoRoot, "")
	if err != nil {
		t.Fatalf("buildSBOM #1: %v", err)
	}
	doc2, err := buildSBOM(repoRoot, "")
	if err != nil {
		t.Fatalf("buildSBOM #2: %v", err)
	}
	if doc1.SPDXVersion != spdxVersion23 || doc1.DataLicense != cc0License || doc1.SPDXID != "SPDXRef-DOCUMENT" {
		t.Fatalf("unexpected SPDX header: %+v", doc1)
	}
	if len(doc1.Packages) < 10 || len(doc1.Relationships) < 10 {
		t.Fatalf("expected >=10 packages & relationships, got pkgs=%d rels=%d", len(doc1.Packages), len(doc1.Relationships))
	}
	b1, err := json.Marshal(doc1)
	if err != nil {
		t.Fatalf("marshal #1: %v", err)
	}
	b2, err := json.Marshal(doc2)
	if err != nil {
		t.Fatalf("marshal #2: %v", err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("SPDX 2.3 SBOM generation must be deterministic")
	}
}
