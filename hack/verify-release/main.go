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

// Portable DataSmithOS release-manifest verifier (schema v2 and v3 / DS-31..DS-33)
// replacing host PyYAML dependencies in `make verify-release`.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

type releaseManifest struct {
	Kind          string                    `json:"kind"`
	Version       int                       `json:"version"`
	Release       releaseMeta               `json:"release"`
	VerifyCommand string                    `json:"verify_command"`
	EvidenceRef   string                    `json:"evidence_ref"`
	Artifacts     []artifactEntry           `json:"artifacts"`
	Lifecycle     map[string]lifecycleEntry `json:"lifecycle"`
	Recovery      *recoveryBlock            `json:"recovery,omitempty"`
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
	ClusterLoss string `json:"cluster_loss"`
}

type evidenceMeta struct {
	ArtifactIdentity string `json:"artifact_identity"`
}

func main() {
	manifestPath := flag.String("manifest", "", "path to release-manifest.yaml")
	tag := flag.String("tag", "", "expected release tag (e.g. v0.7.0-rc.1)")
	installPath := flag.String("install", "", "path to dist/install.yaml")
	lifecyclePath := flag.String("lifecycle", "", "path to dist/lifecycle.sh")
	imagePinPath := flag.String("image-pin", "", "path to dist/image-pin.terzo-operator.txt")
	evidencePath := flag.String("evidence", "", "path to evidence bundle YAML")
	pinnedImage := flag.String("pinned-image", "", "digest-pinned manager image from install.yaml")
	flag.Parse()

	err := verify(
		*manifestPath, *tag, *installPath, *lifecyclePath, *imagePinPath, *evidencePath, *pinnedImage,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify-release error: %v\n", err)
		os.Exit(1)
	}
}

func verify(manifestPath, tag, installPath, lifecyclePath, imagePinPath, evidencePath, pinnedImage string) error {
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
	byKind, err := validateArtifacts(&rm, pinnedImage, imagePinPath, installPath, lifecyclePath, evidencePath)
	if err != nil {
		return err
	}
	if err := validateLifecycle(&rm, byKind["lifecycle"].Ref); err != nil {
		return err
	}
	return validateEvidence(evidencePath, pinnedImage)
}

func validateHeader(rm *releaseManifest, tag string) error {
	if rm.Kind != "data_service_release_manifest" {
		return fmt.Errorf("unexpected kind %q", rm.Kind)
	}
	if rm.Version != 2 && rm.Version != 3 {
		return fmt.Errorf("expected release-manifest schema version 2 or 3, got %d", rm.Version)
	}
	if rm.Version == 3 {
		if rm.Recovery == nil || (rm.Recovery.ClusterLoss != "claimed" && rm.Recovery.ClusterLoss != "not-claimed") {
			return fmt.Errorf("schema v3 requires recovery.cluster_loss to be claimed or not-claimed")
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
	pinnedImage, imagePinPath, installPath, lifecyclePath, evidencePath string,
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
	return byKind, nil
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

func validateEvidence(evidencePath, pinnedImage string) error {
	raw, err := os.ReadFile(evidencePath) // #nosec G304 -- CLI verifier path from Makefile
	if err != nil {
		return fmt.Errorf("read evidence %s: %w", evidencePath, err)
	}
	var ev evidenceMeta
	if err := yaml.Unmarshal(raw, &ev); err != nil {
		return fmt.Errorf("parse evidence %s: %w", evidencePath, err)
	}
	if ev.ArtifactIdentity != pinnedImage {
		return fmt.Errorf("evidence artifact_identity %q != pinned image %q", ev.ArtifactIdentity, pinnedImage)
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
