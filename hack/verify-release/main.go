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

// Portable DataSmithOS release-manifest verifier (schema v2 and v3 / DS-31..DS-43)
// replacing host PyYAML dependencies in `make verify-release`.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

type releaseManifest struct {
	Kind                string                    `json:"kind"`
	Version             int                       `json:"version"`
	Release             releaseMeta               `json:"release"`
	VerifyCommand       string                    `json:"verify_command"`
	EvidenceRef         string                    `json:"evidence_ref"`
	Artifacts           []artifactEntry           `json:"artifacts"`
	ConfigurationPoints []configPointEntry        `json:"configuration_points"`
	Infrastructure      []infrastructureEntry     `json:"infrastructure"`
	Upgrade             *upgradeBlock             `json:"upgrade,omitempty"`
	Lifecycle           map[string]lifecycleEntry `json:"lifecycle"`
	Recovery            *recoveryBlock            `json:"recovery,omitempty"`
	KnownLimitations    []string                  `json:"known_limitations"`
}

type configPointEntry struct {
	Name   string             `json:"name"`
	Kind   string             `json:"kind"`
	Target *configPointTarget `json:"target,omitempty"`
	Path   string             `json:"path,omitempty"`
	Asset  string             `json:"asset,omitempty"`
}

type configPointTarget struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type upgradeBlock struct {
	From        []string          `json:"from"`
	OneWayFrom  []string          `json:"one_way_from,omitempty"`
	TestedPaths []testedPathEntry `json:"tested_paths"`
}

type testedPathEntry struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type releaseMeta struct {
	Tag     string `json:"tag"`
	Version string `json:"version"`
}

type artifactEntry struct {
	Kind            string            `json:"kind"`
	Ref             string            `json:"ref"`
	Digest          string            `json:"digest"`
	Signature       *signatureBlock   `json:"signature"`
	PlatformDigests map[string]string `json:"platform_digests"`
}

type infrastructureEntry struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type signatureBlock struct {
	Identity  string `json:"identity"`
	Issuer    string `json:"issuer"`
	BundleRef string `json:"bundle_ref"`
}

type lifecycleEntry struct {
	Entrypoint string `json:"entrypoint"`
	TestedBy   string `json:"tested_by"`
}

type recoveryBlock struct {
	ClusterLoss      string            `json:"cluster_loss"`
	Listing          *listingBlock     `json:"listing,omitempty"`
	BeyondData       []beyondDataEntry `json:"beyond_data"`
	DrillEvidenceRef string            `json:"drill_evidence_ref,omitempty"`
}

type listingBlock struct {
	Kind         string `json:"kind"`
	DocumentedAt string `json:"documented_at"`
}

type beyondDataEntry struct {
	Item   string `json:"item"`
	Source string `json:"source"`
}

type evidenceMeta struct {
	ArtifactIdentity string                `json:"artifact_identity"`
	Recovery         *evidenceRecoveryMeta `json:"recovery,omitempty"`
}

type evidenceRecoveryMeta struct {
	SuiteID          string                `json:"suite_id"`
	Store            string                `json:"store"`
	LossStep         *evidenceLossStepMeta `json:"loss_step"`
	Survivors        []string              `json:"survivors"`
	RestoreInterface string                `json:"restore_interface"`
	Verification     *evidenceVerifyMeta   `json:"verification"`
	ConsumerChanges  []string              `json:"consumer_changes"`
	EvidenceRef      string                `json:"evidence_ref"`
}

type evidenceLossStepMeta struct {
	DestroyedCluster string `json:"destroyed_cluster"`
	NewCluster       string `json:"new_cluster"`
	EvidenceRef      string `json:"evidence_ref"`
}

type evidenceVerifyMeta struct {
	Result      string `json:"result"`
	EvidenceRef string `json:"evidence_ref"`
}

func main() {
	manifestPath := flag.String("manifest", "", "path to release-manifest.yaml")
	tag := flag.String("tag", "", "expected release tag (e.g. v0.8.0-rc.1)")
	installPath := flag.String("install", "", "path to dist/install.yaml")
	lifecyclePath := flag.String("lifecycle", "", "path to dist/lifecycle.sh")
	imagePinPath := flag.String("image-pin", "", "path to dist/image-pin.terzo-operator.txt")
	evidencePath := flag.String("evidence", "", "path to evidence bundle YAML")
	sbomPath := flag.String("sbom", "", "optional path to SPDX 2.3 JSON SBOM")
	pinnedImage := flag.String("pinned-image", "", "digest-pinned manager image from install.yaml")
	flag.Parse()

	err := verify(
		*manifestPath, *tag, *installPath, *lifecyclePath, *imagePinPath, *evidencePath, *sbomPath, *pinnedImage,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify-release error: %v\n", err)
		os.Exit(1)
	}
}

func verify(
	manifestPath, tag, installPath, lifecyclePath, imagePinPath, evidencePath, sbomPath, pinnedImage string,
) error {
	raw, err := os.ReadFile(manifestPath) // #nosec G304 -- CLI verifier path from Makefile
	if err != nil {
		return fmt.Errorf("read manifest %s: %w", manifestPath, err)
	}
	var rm releaseManifest
	if err := yaml.Unmarshal(raw, &rm); err != nil {
		return fmt.Errorf("parse manifest %s: %w", manifestPath, err)
	}
	if err := validateHeader(&rm, tag); err != nil {
		return err
	}
	byKind, err := validateArtifacts(&rm, pinnedImage, imagePinPath, installPath, lifecyclePath, evidencePath, sbomPath)
	if err != nil {
		return err
	}
	if err := validateLifecycle(&rm, byKind["lifecycle"].Ref); err != nil {
		return err
	}
	if err := validateConfigPoints(&rm, byKind); err != nil {
		return err
	}
	if err := validateUpgradeOneWay(&rm); err != nil {
		return err
	}
	ev, err := validateEvidence(evidencePath, pinnedImage)
	if err != nil {
		return err
	}
	if rm.Version == 3 {
		return validateRecoveryV3(&rm, byKind, ev)
	}
	return nil
}

func validateHeader(rm *releaseManifest, tag string) error {
	if rm.Kind != "data_service_release_manifest" {
		return fmt.Errorf("unexpected kind %q", rm.Kind)
	}
	if rm.Version != 2 && rm.Version != 3 {
		return fmt.Errorf("expected release-manifest schema version 2 or 3, got %d", rm.Version)
	}
	for _, lim := range rm.KnownLimitations {
		if strings.HasPrefix(strings.TrimSpace(lim), "UNPUBLISHED_CANDIDATE:") {
			return fmt.Errorf("DS-35 Q-H: final release manifest must not carry UNPUBLISHED_CANDIDATE marker")
		}
	}
	if rm.Release.Tag != tag {
		return fmt.Errorf("release.tag %q != expected %q", rm.Release.Tag, tag)
	}
	wantVer := strings.TrimPrefix(tag, "v")
	if rm.Release.Version != wantVer {
		return fmt.Errorf("release.version %q != expected %q", rm.Release.Version, wantVer)
	}
	wantCmd := "make verify-release TAG=" + tag
	if rm.VerifyCommand != wantCmd {
		return fmt.Errorf("verify_command %q != expected %q", rm.VerifyCommand, wantCmd)
	}
	return nil
}

func validateArtifacts(
	rm *releaseManifest,
	pinnedImage, imagePinPath, installPath, lifecyclePath, evidencePath, sbomPath string,
) (map[string]artifactEntry, error) {
	byKind := make(map[string]artifactEntry, len(rm.Artifacts))
	for _, a := range rm.Artifacts {
		if a.Signature == nil || a.Signature.Identity == "" || a.Signature.Issuer == "" || a.Signature.BundleRef == "" {
			return nil, fmt.Errorf("artifact %q missing signature identity/issuer/bundle_ref", a.Kind)
		}
		byKind[a.Kind] = a
	}

	img, ok := byKind["image"]
	if !ok || img.Ref+"@"+img.Digest != pinnedImage {
		return nil, fmt.Errorf("image artifact %s@%s does not match pinned image %s", img.Ref, img.Digest, pinnedImage)
	}
	pin, ok := byKind["image-pin"]
	if !ok || img.Signature.BundleRef != pin.Ref {
		return nil, fmt.Errorf("image signature bundle_ref must match image-pin ref %q", pin.Ref)
	}
	if err := validateImagePinFile(imagePinPath, pinnedImage, img.PlatformDigests); err != nil {
		return nil, err
	}

	checks := []struct {
		kind string
		path string
	}{
		{"image-pin", imagePinPath},
		{"install-manifest", installPath},
		{"lifecycle", lifecyclePath},
		{"evidence", evidencePath},
	}
	for _, c := range checks {
		entry, exists := byKind[c.kind]
		if !exists {
			return nil, fmt.Errorf("missing required artifact kind %q", c.kind)
		}
		got, err := fileSHA256(c.path)
		if err != nil {
			return nil, err
		}
		if entry.Digest != got {
			return nil, fmt.Errorf("artifact %q digest mismatch: manifest=%s actual=%s", c.kind, entry.Digest, got)
		}
	}
	if rm.EvidenceRef != byKind["evidence"].Ref {
		return nil, fmt.Errorf("evidence_ref %q != evidence artifact ref %q", rm.EvidenceRef, byKind["evidence"].Ref)
	}
	if sbomEntry, hasSBOM := byKind["sbom"]; hasSBOM {
		if sbomPath == "" {
			return nil, fmt.Errorf(
				"release manifest declares artifacts[kind=sbom] (%s) without -sbom flag",
				sbomEntry.Ref,
			)
		}
		if err := validateSBOMFile(sbomPath, sbomEntry.Digest); err != nil {
			return nil, err
		}
	} else if sbomPath != "" {
		if _, statErr := os.Stat(sbomPath); statErr == nil {
			if err := validateSBOMFile(sbomPath, ""); err != nil {
				return nil, err
			}
		}
	}
	return byKind, nil
}

type spdxHeader struct {
	SPDXVersion string            `json:"spdxVersion"`
	DataLicense string            `json:"dataLicense"`
	SPDXID      string            `json:"SPDXID"`
	Packages    []json.RawMessage `json:"packages"`
}

func validateSBOMFile(sbomPath, expectedDigest string) error {
	raw, err := os.ReadFile(sbomPath) // #nosec G304 -- CLI verifier path from Makefile
	if err != nil {
		return fmt.Errorf("read sbom %s: %w", sbomPath, err)
	}
	var hdr spdxHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return fmt.Errorf("parse sbom %s as JSON: %w", sbomPath, err)
	}
	if hdr.SPDXVersion != "SPDX-2.3" || hdr.DataLicense != "CC0-1.0" || hdr.SPDXID != "SPDXRef-DOCUMENT" {
		return fmt.Errorf(
			"sbom %s invalid SPDX-2.3 header: version=%q license=%q id=%q",
			sbomPath, hdr.SPDXVersion, hdr.DataLicense, hdr.SPDXID,
		)
	}
	if len(hdr.Packages) < 2 {
		return fmt.Errorf("sbom %s must list at least 2 packages, got %d", sbomPath, len(hdr.Packages))
	}
	if expectedDigest != "" {
		sum := sha256.Sum256(raw)
		got := "sha256:" + hex.EncodeToString(sum[:])
		if got != expectedDigest {
			return fmt.Errorf("artifact %q digest mismatch: manifest=%s actual=%s", "sbom", expectedDigest, got)
		}
	}
	return nil
}

func validateImagePinFile(imagePinPath, pinnedImage string, platformDigests map[string]string) error {
	raw, err := os.ReadFile(imagePinPath) // #nosec G304 -- CLI verifier path from Makefile
	if err != nil {
		return fmt.Errorf("read image-pin %s: %w", imagePinPath, err)
	}
	var lines []string
	for _, ln := range strings.Split(string(raw), "\n") {
		if trimmed := strings.TrimSpace(ln); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 || lines[0] != pinnedImage {
		return fmt.Errorf("image-pin first line does not match pinned image %s", pinnedImage)
	}
	for platform, digest := range platformDigests {
		want := platform + " " + digest
		if !slices.Contains(lines[1:], want) {
			return fmt.Errorf("image-pin missing platform_digest line %q", want)
		}
	}
	return nil
}

func validateLifecycle(rm *releaseManifest, lifecycleRef string) error {
	reqVerbs := []string{"diagnostics", "health", "install", "rollback", "service-round-trip", "uninstall", "upgrade"}
	gotVerbs := make([]string, 0, len(rm.Lifecycle))
	for k := range rm.Lifecycle {
		gotVerbs = append(gotVerbs, k)
	}
	slices.Sort(gotVerbs)
	if !slices.Equal(gotVerbs, reqVerbs) {
		return fmt.Errorf("lifecycle verbs %v != required %v", gotVerbs, reqVerbs)
	}
	for _, verb := range reqVerbs {
		want := lifecycleRef + " " + verb
		if rm.Lifecycle[verb].Entrypoint != want {
			return fmt.Errorf("lifecycle.%s.entrypoint %q != %q", verb, rm.Lifecycle[verb].Entrypoint, want)
		}
	}
	if rm.Lifecycle["install"].TestedBy != "install-smoke" {
		return fmt.Errorf("lifecycle.install.tested_by must be install-smoke")
	}
	if rm.Lifecycle["service-round-trip"].TestedBy != "service-round-trip" {
		return fmt.Errorf("lifecycle.service-round-trip.tested_by must be service-round-trip")
	}
	return nil
}

const configPointKindPlans = "plans"

// validateConfigPoints enforces DS-43 configuration_points shape rules:
// a point of kind `plans` names a `kind: plans` release asset in `asset` and
// carries no `target` or `path`; every other point carries both and no `asset`.
func validateConfigPoints(rm *releaseManifest, byKind map[string]artifactEntry) error {
	seen := make(map[string]bool, len(rm.ConfigurationPoints))
	for _, pt := range rm.ConfigurationPoints {
		if pt.Name == "" || pt.Kind == "" {
			return fmt.Errorf("configuration_points entry missing required name or kind")
		}
		if seen[pt.Name] {
			return fmt.Errorf("duplicate configuration_points name %q", pt.Name)
		}
		seen[pt.Name] = true
		if pt.Kind == configPointKindPlans {
			if pt.Target != nil || pt.Path != "" {
				return fmt.Errorf("DS-43: configuration_points %q (kind: plans) must not set target or path", pt.Name)
			}
			if pt.Asset == "" {
				return fmt.Errorf("DS-43: configuration_points %q (kind: plans) requires asset ref", pt.Name)
			}
			plansArt, ok := byKind[configPointKindPlans]
			if !ok || plansArt.Ref != pt.Asset {
				return fmt.Errorf(
					"DS-43: configuration_points %q asset %q must match a kind: plans artifact ref",
					pt.Name, pt.Asset,
				)
			}
			continue
		}
		if pt.Asset != "" {
			return fmt.Errorf("DS-43: configuration_points %q (kind: %s) must not set asset", pt.Name, pt.Kind)
		}
		if pt.Target == nil || pt.Target.Kind == "" || pt.Target.Name == "" || pt.Path == "" {
			return fmt.Errorf("configuration_points %q (kind: %s) requires target (kind/name) and path", pt.Name, pt.Kind)
		}
	}
	return nil
}

// validateUpgradeOneWay enforces DS-41 declared one-way move rules on schema v3:
// every tag listed in upgrade.one_way_from must appear in upgrade.from, keep a
// tested_paths entry, and have a known_limitations entry `one-way from <tag>: <reason>`.
func validateUpgradeOneWay(rm *releaseManifest) error {
	if rm.Upgrade == nil || len(rm.Upgrade.OneWayFrom) == 0 {
		return nil
	}
	for _, tag := range rm.Upgrade.OneWayFrom {
		if !slices.Contains(rm.Upgrade.From, tag) {
			return fmt.Errorf("DS-41: upgrade.one_way_from tag %q must also appear in upgrade.from", tag)
		}
		hasTestedPath := false
		for _, tp := range rm.Upgrade.TestedPaths {
			if tp.From == tag {
				hasTestedPath = true
				break
			}
		}
		if !hasTestedPath {
			return fmt.Errorf("DS-41: upgrade.one_way_from tag %q requires a matching upgrade.tested_paths entry", tag)
		}
		wantPrefix := "one-way from " + tag + ":"
		hasLim := false
		for _, lim := range rm.KnownLimitations {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(lim), wantPrefix); ok && strings.TrimSpace(rest) != "" {
				hasLim = true
				break
			}
		}
		if !hasLim {
			return fmt.Errorf(
				"DS-41: upgrade.one_way_from tag %q requires known_limitations entry %q",
				tag, wantPrefix+" <reason>",
			)
		}
	}
	return nil
}

func validateEvidence(evidencePath, pinnedImage string) (*evidenceMeta, error) {
	raw, err := os.ReadFile(evidencePath) // #nosec G304 -- CLI verifier path from Makefile
	if err != nil {
		return nil, fmt.Errorf("read evidence %s: %w", evidencePath, err)
	}
	var ev evidenceMeta
	if err := yaml.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("parse evidence %s: %w", evidencePath, err)
	}
	if ev.ArtifactIdentity != pinnedImage {
		return nil, fmt.Errorf("evidence artifact_identity %q != pinned image %q", ev.ArtifactIdentity, pinnedImage)
	}
	return &ev, nil
}

func validateRecoveryV3(rm *releaseManifest, byKind map[string]artifactEntry, ev *evidenceMeta) error {
	if rm.Recovery == nil {
		return fmt.Errorf("DS-33 schema v3 requires top-level recovery block")
	}
	rec := rm.Recovery
	if rec.ClusterLoss != "claimed" && rec.ClusterLoss != "not-claimed" {
		return fmt.Errorf("recovery.cluster_loss must be claimed or not-claimed, got %q", rec.ClusterLoss)
	}
	rebindItems, err := validateBeyondData(rec.BeyondData, rm.KnownLimitations)
	if err != nil {
		return err
	}
	if rec.ClusterLoss == "not-claimed" {
		return validateNotClaimedLimitations(rm.KnownLimitations)
	}
	return validateClaimedRecovery(rm, byKind, ev, rebindItems)
}

func validateBeyondData(entries []beyondDataEntry, knownLimitations []string) ([]string, error) {
	reqItems := []string{"bindings", "ca-and-certificates", "instance-spec", "store-credentials", "user-credentials"}
	validSources := []string{"backup", "platform", "rebind"}
	seen := make([]string, 0, len(entries))
	var rebindItems []string
	for _, entry := range entries {
		if !slices.Contains(validSources, entry.Source) {
			return nil, fmt.Errorf("recovery.beyond_data item %q has invalid source %q", entry.Item, entry.Source)
		}
		seen = append(seen, entry.Item)
		if entry.Source == "rebind" {
			rebindItems = append(rebindItems, entry.Item)
			wantLim := "recovery: rebind " + entry.Item
			if !slices.Contains(knownLimitations, wantLim) {
				return nil, fmt.Errorf("DS-34: beyond_data rebind item %q requires known_limitations entry %q", entry.Item, wantLim)
			}
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, reqItems) {
		return nil, fmt.Errorf("recovery.beyond_data items %v must equal %v exactly once", seen, reqItems)
	}
	return rebindItems, nil
}

func validateNotClaimedLimitations(knownLimitations []string) error {
	validProps := []string{"artifacts-outlive-objects", "complete-scope", "listing", "restore-from-store-alone"}
	for _, lim := range knownLimitations {
		if prop, ok := strings.CutPrefix(strings.TrimSpace(lim), "recovery: not yet "); ok {
			if !slices.Contains(validProps, strings.TrimSpace(prop)) {
				return fmt.Errorf("unknown recovery: not yet property %q", prop)
			}
		}
	}
	return nil
}

func validateClaimedRecovery(
	rm *releaseManifest,
	byKind map[string]artifactEntry,
	ev *evidenceMeta,
	rebindItems []string,
) error {
	rec := rm.Recovery
	validListing := []string{"documented-listing", "lifecycle-verb", "resource"}
	if rec.Listing == nil || !slices.Contains(validListing, rec.Listing.Kind) || rec.Listing.DocumentedAt == "" {
		return fmt.Errorf("DS-33 claimed recovery requires listing.kind and listing.documented_at")
	}
	if rec.DrillEvidenceRef == "" || rec.DrillEvidenceRef != byKind["evidence"].Ref {
		return fmt.Errorf("DS-33 claimed recovery requires drill_evidence_ref matching evidence artifact ref")
	}
	if ev.Recovery == nil {
		return fmt.Errorf("DS-33 claimed recovery requires evidence bundle recovery record")
	}
	er := ev.Recovery
	if er.SuiteID != "cluster-loss-drill" || er.Store == "" || er.RestoreInterface == "" || er.EvidenceRef == "" {
		return fmt.Errorf("evidence.recovery missing required suite_id/store/restore_interface/evidence_ref")
	}
	if er.LossStep == nil || er.LossStep.DestroyedCluster == "" ||
		er.LossStep.NewCluster == "" || er.LossStep.DestroyedCluster == er.LossStep.NewCluster {
		return fmt.Errorf("evidence.recovery.loss_step must name distinct destroyed_cluster and new_cluster")
	}
	if er.Verification == nil || er.Verification.Result != "PASS" {
		return fmt.Errorf("evidence.recovery.verification.result must be PASS")
	}
	infraNames := make([]string, 0, len(rm.Infrastructure))
	for _, inf := range rm.Infrastructure {
		infraNames = append(infraNames, inf.Name)
	}
	if len(er.Survivors) == 0 {
		return fmt.Errorf("evidence.recovery.survivors must list surviving declared infrastructure[] items")
	}
	for _, surv := range er.Survivors {
		if !slices.Contains(infraNames, surv) {
			return fmt.Errorf("DS-33: survivor %q is not a declared infrastructure[] name (%v)", surv, infraNames)
		}
	}
	if len(er.ConsumerChanges) != len(rebindItems) {
		return fmt.Errorf("DS-34: evidence.recovery.consumer_changes count (%d) != beyond_data rebind count (%d)",
			len(er.ConsumerChanges), len(rebindItems))
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- CLI verifier path from Makefile
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
