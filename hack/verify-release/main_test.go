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

func TestValidateUpgradeOneWay_DS41(t *testing.T) {
	const testPriorTag = "v0.9.0-rc.1"
	valid := &releaseManifest{
		Upgrade: &upgradeBlock{
			From:       []string{testPriorTag},
			OneWayFrom: []string{testPriorTag},
			TestedPaths: []testedPathEntry{
				{From: testPriorTag, To: "v0.10.0-rc.1"},
			},
		},
		KnownLimitations: []string{
			"one-way from " + testPriorTag + ": API group migrated to terzo.a8s.anynines.com",
		},
	}
	if err := validateUpgradeOneWay(valid); err != nil {
		t.Fatalf("expected valid DS-41 one_way_from to pass, got %v", err)
	}

	missingLim := &releaseManifest{
		Upgrade: valid.Upgrade,
	}
	if err := validateUpgradeOneWay(missingLim); err == nil {
		t.Fatalf("expected DS-41 missing known_limitations error")
	}

	missingFrom := &releaseManifest{
		Upgrade: &upgradeBlock{
			From:       []string{"v0.8.0-rc.1"},
			OneWayFrom: []string{testPriorTag},
			TestedPaths: []testedPathEntry{
				{From: testPriorTag, To: "v0.10.0-rc.1"},
			},
		},
		KnownLimitations: valid.KnownLimitations,
	}
	if err := validateUpgradeOneWay(missingFrom); err == nil {
		t.Fatalf("expected DS-41 tag missing from upgrade.from error")
	}
}

func TestValidateConfigPointsPlans_DS43(t *testing.T) {
	const (
		testPlansPoint = "service-plans"
		testPlansAsset = "plans-default.yaml"
	)
	byKind := map[string]artifactEntry{
		configPointKindPlans: {Kind: configPointKindPlans, Ref: testPlansAsset},
	}
	valid := &releaseManifest{
		ConfigurationPoints: []configPointEntry{
			{Name: testPlansPoint, Kind: configPointKindPlans, Asset: testPlansAsset},
			{
				Name:   "storage-class",
				Kind:   "storage-class",
				Target: &configPointTarget{Kind: "ConfigMap", Name: "cfg"},
				Path:   "/data/storageClass",
			},
		},
	}
	if err := validateConfigPoints(valid, byKind); err != nil {
		t.Fatalf("expected valid DS-43 configuration_points to pass, got %v", err)
	}

	badPlansWithPath := &releaseManifest{
		ConfigurationPoints: []configPointEntry{
			{Name: testPlansPoint, Kind: configPointKindPlans, Asset: testPlansAsset, Path: "/spec"},
		},
	}
	if err := validateConfigPoints(badPlansWithPath, byKind); err == nil {
		t.Fatalf("expected DS-43 error when plans point declares path")
	}

	missingAsset := &releaseManifest{
		ConfigurationPoints: []configPointEntry{
			{Name: testPlansPoint, Kind: configPointKindPlans, Asset: "missing.yaml"},
		},
	}
	if err := validateConfigPoints(missingAsset, byKind); err == nil {
		t.Fatalf("expected DS-43 error when plans asset is absent")
	}
}
