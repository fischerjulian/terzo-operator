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

// Portable pure-Go SPDX 2.3 JSON SBOM generator (`make sbom`).
// Zero external dependencies beyond stdlib and sigs.k8s.io/yaml already in go.mod.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	spdxVersion23        = "SPDX-2.3"
	cc0License           = "CC0-1.0"
	noAssertion          = "NOASSERTION"
	rootPkgID            = "SPDXRef-Package-terzo-operator"
	refCatPackageManager = "PACKAGE-MANAGER"
	refTypePURL          = "purl"
)

type spdxDocument struct {
	SPDXVersion       string             `json:"spdxVersion"`
	DataLicense       string             `json:"dataLicense"`
	SPDXID            string             `json:"SPDXID"`
	Name              string             `json:"name"`
	DocumentNamespace string             `json:"documentNamespace"`
	CreationInfo      spdxCreationInfo   `json:"creationInfo"`
	Packages          []spdxPackage      `json:"packages"`
	Relationships     []spdxRelationship `json:"relationships"`
}

type spdxCreationInfo struct {
	Created  string   `json:"created"`
	Creators []string `json:"creators"`
}

type spdxPackage struct {
	Name             string            `json:"name"`
	SPDXID           string            `json:"SPDXID"`
	VersionInfo      string            `json:"versionInfo"`
	DownloadLocation string            `json:"downloadLocation"`
	FilesAnalyzed    bool              `json:"filesAnalyzed"`
	LicenseConcluded string            `json:"licenseConcluded"`
	LicenseDeclared  string            `json:"licenseDeclared"`
	CopyrightText    string            `json:"copyrightText"`
	Checksums        []spdxChecksum    `json:"checksums,omitempty"`
	ExternalRefs     []spdxExternalRef `json:"externalRefs,omitempty"`
}

type spdxChecksum struct {
	Algorithm     string `json:"algorithm"`
	ChecksumValue string `json:"checksumValue"`
}

type spdxExternalRef struct {
	ReferenceCategory string `json:"referenceCategory"`
	ReferenceType     string `json:"referenceType"`
	ReferenceLocator  string `json:"referenceLocator"`
}

type spdxRelationship struct {
	SPDXElementID      string `json:"spdxElementId"`
	RelationshipType   string `json:"relationshipType"`
	RelatedSPDXElement string `json:"relatedSpdxElement"`
}

type goModuleJSON struct {
	Path    string `json:"Path"`
	Version string `json:"Version"`
	Main    bool   `json:"Main"`
}

type manifestHint struct {
	Release struct {
		Tag     string `json:"tag"`
		Version string `json:"version"`
		BuiltAt string `json:"built_at"`
	} `json:"release"`
	Components []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Digest  string `json:"digest"`
		Role    string `json:"role"`
	} `json:"components"`
}

var (
	sanitizeIDRe = regexp.MustCompile(`[^A-Za-z0-9.-]+`)
	fromImageRe  = regexp.MustCompile(`^FROM\s+(?:--platform=\S+\s+)?(\S+)`)
)

func main() {
	repoRoot := flag.String("repo", ".", "repository root")
	outPath := flag.String("out", "dist/sbom.spdx.json", "output SPDX 2.3 JSON path")
	created := flag.String("created", "", "optional RFC 3339 creation timestamp (defaults to release-manifest built_at)")
	flag.Parse()

	doc, err := buildSBOM(*repoRoot, *created)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-sbom error: %v\n", err)
		os.Exit(1)
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal sbom: %v\n", err)
		os.Exit(1)
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o750); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir output dir: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outPath, raw, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", *outPath, err)
		os.Exit(1)
	}
	sum := sha256.Sum256(raw)
	fmt.Printf("generated %s (%d packages, sha256:%s)\n", *outPath, len(doc.Packages), hex.EncodeToString(sum[:]))
}

func buildSBOM(repoRoot, createdOverride string) (*spdxDocument, error) {
	hint, err := loadManifestHint(filepath.Join(repoRoot, "release-manifest.yaml"))
	if err != nil {
		return nil, err
	}
	created := createdOverride
	if created == "" {
		created = hint.Release.BuiltAt
	}
	if created == "" {
		created = "2026-12-06T00:00:00Z"
	}
	version := hint.Release.Version
	if version == "" {
		version = "0.0.0-dev"
	}

	pkgs := []spdxPackage{{
		Name:             "github.com/fischerjulian/terzo-operator",
		SPDXID:           rootPkgID,
		VersionInfo:      version,
		DownloadLocation: "https://github.com/fischerjulian/terzo-operator",
		FilesAnalyzed:    false,
		LicenseConcluded: "Apache-2.0",
		LicenseDeclared:  "Apache-2.0",
		CopyrightText:    "Copyright 2026 Terzo Operator Authors",
		ExternalRefs: []spdxExternalRef{{
			ReferenceCategory: refCatPackageManager,
			ReferenceType:     refTypePURL,
			ReferenceLocator:  fmt.Sprintf("pkg:golang/github.com/fischerjulian/terzo-operator@v%s", version),
		}},
	}}
	rels := []spdxRelationship{{
		SPDXElementID:      "SPDXRef-DOCUMENT",
		RelationshipType:   "DESCRIBES",
		RelatedSPDXElement: rootPkgID,
	}}

	mods, err := collectGoModules(repoRoot)
	if err != nil {
		return nil, err
	}
	for _, m := range mods {
		if m.Main || m.Path == "" {
			continue
		}
		id := makeSPDXID("GoMod", m.Path+"-"+m.Version)
		pkgs = append(pkgs, spdxPackage{
			Name:             m.Path,
			SPDXID:           id,
			VersionInfo:      m.Version,
			DownloadLocation: "https://proxy.golang.org/" + m.Path + "/@v/" + m.Version + ".zip",
			FilesAnalyzed:    false,
			LicenseConcluded: noAssertion,
			LicenseDeclared:  noAssertion,
			CopyrightText:    noAssertion,
			ExternalRefs: []spdxExternalRef{{
				ReferenceCategory: "PACKAGE-MANAGER",
				ReferenceType:     "purl",
				ReferenceLocator:  fmt.Sprintf("pkg:golang/%s@%s", m.Path, m.Version),
			}},
		})
		rels = append(rels, spdxRelationship{
			SPDXElementID:      rootPkgID,
			RelationshipType:   "DEPENDS_ON",
			RelatedSPDXElement: id,
		})
	}

	imgPkgs, imgRels, err := collectDockerfileImages(filepath.Join(repoRoot, "Dockerfile"))
	if err != nil {
		return nil, err
	}
	pkgs = append(pkgs, imgPkgs...)
	rels = append(rels, imgRels...)

	for _, c := range hint.Components {
		if c.Role != "operand" {
			continue
		}
		id := makeSPDXID("Operand", c.Name+"-"+c.Version)
		var checksums []spdxChecksum
		if strings.HasPrefix(c.Digest, "sha256:") {
			checksums = append(checksums, spdxChecksum{
				Algorithm:     "SHA256",
				ChecksumValue: strings.TrimPrefix(c.Digest, "sha256:"),
			})
		}
		pkgs = append(pkgs, spdxPackage{
			Name:             c.Name,
			SPDXID:           id,
			VersionInfo:      c.Version,
			DownloadLocation: "https://github.com/fischerjulian/terzo",
			FilesAnalyzed:    false,
			LicenseConcluded: noAssertion,
			LicenseDeclared:  noAssertion,
			CopyrightText:    noAssertion,
			Checksums:        checksums,
			ExternalRefs: []spdxExternalRef{{
				ReferenceCategory: "PACKAGE-MANAGER",
				ReferenceType:     "purl",
				ReferenceLocator:  fmt.Sprintf("pkg:oci/%s@%s?repository_url=ghcr.io/fischerjulian", c.Name, c.Digest),
			}},
		})
		rels = append(rels, spdxRelationship{
			SPDXElementID:      rootPkgID,
			RelationshipType:   "RUNTIME_DEPENDENCY_OF",
			RelatedSPDXElement: id,
		})
	}

	// Deterministic sort of non-root packages and relationships for reproducible digests.
	if len(pkgs) > 1 {
		rest := pkgs[1:]
		slices.SortFunc(rest, func(a, b spdxPackage) int {
			return strings.Compare(a.SPDXID, b.SPDXID)
		})
	}
	if len(rels) > 1 {
		rest := rels[1:]
		slices.SortFunc(rest, func(a, b spdxRelationship) int {
			if c := strings.Compare(a.SPDXElementID, b.SPDXElementID); c != 0 {
				return c
			}
			if c := strings.Compare(a.RelationshipType, b.RelationshipType); c != 0 {
				return c
			}
			return strings.Compare(a.RelatedSPDXElement, b.RelatedSPDXElement)
		})
	}

	return &spdxDocument{
		SPDXVersion:       spdxVersion23,
		DataLicense:       cc0License,
		SPDXID:            "SPDXRef-DOCUMENT",
		Name:              fmt.Sprintf("terzo-operator-%s", version),
		DocumentNamespace: fmt.Sprintf("https://github.com/fischerjulian/terzo-operator/spdx/%s", version),
		CreationInfo: spdxCreationInfo{
			Created:  created,
			Creators: []string{"Tool: terzo-operator-hack-gen-sbom-1.0"},
		},
		Packages:      pkgs,
		Relationships: rels,
	}, nil
}

func loadManifestHint(path string) (*manifestHint, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- repo-relative release-manifest.yaml
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var h manifestHint
	if err := yaml.Unmarshal(raw, &h); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &h, nil
}

func collectGoModules(repoRoot string) ([]goModuleJSON, error) {
	cmd := exec.Command("go", "list", "-m", "-json", "all")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return parseGoModFallback(filepath.Join(repoRoot, "go.mod"))
	}
	var mods []goModuleJSON
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var m goModuleJSON
		if decErr := dec.Decode(&m); decErr != nil {
			if decErr == io.EOF {
				break
			}
			return nil, fmt.Errorf("decode go list -m -json all: %w", decErr)
		}
		if m.Version != "" || m.Main {
			mods = append(mods, m)
		}
	}
	return mods, nil
}

func parseGoModFallback(goModPath string) ([]goModuleJSON, error) {
	raw, err := os.ReadFile(goModPath) // #nosec G304 -- repo-relative go.mod
	if err != nil {
		return nil, err
	}
	var mods []goModuleJSON
	inRequire := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "require (") {
			inRequire = true
			continue
		}
		if inRequire && line == ")" {
			inRequire = false
			continue
		}
		fields := strings.Fields(line)
		if inRequire && len(fields) >= 2 {
			mods = append(mods, goModuleJSON{Path: fields[0], Version: fields[1]})
		} else if len(fields) >= 3 && fields[0] == "require" {
			mods = append(mods, goModuleJSON{Path: fields[1], Version: fields[2]})
		}
	}
	return mods, nil
}

func collectDockerfileImages(dockerfilePath string) ([]spdxPackage, []spdxRelationship, error) {
	raw, err := os.ReadFile(dockerfilePath) // #nosec G304 -- repo-relative Dockerfile
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", dockerfilePath, err)
	}
	var pkgs []spdxPackage
	var rels []spdxRelationship
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		m := fromImageRe.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if len(m) < 2 {
			continue
		}
		ref := m[1]
		name, digest, hasDigest := strings.Cut(ref, "@")
		version := "unpinned"
		var checksums []spdxChecksum
		if hasDigest && strings.HasPrefix(digest, "sha256:") {
			version = digest
			checksums = append(checksums, spdxChecksum{
				Algorithm:     "SHA256",
				ChecksumValue: strings.TrimPrefix(digest, "sha256:"),
			})
		}
		id := makeSPDXID("ContainerImage", name)
		pkgs = append(pkgs, spdxPackage{
			Name:             name,
			SPDXID:           id,
			VersionInfo:      version,
			DownloadLocation: noAssertion,
			FilesAnalyzed:    false,
			LicenseConcluded: noAssertion,
			LicenseDeclared:  noAssertion,
			CopyrightText:    noAssertion,
			Checksums:        checksums,
		})
		rels = append(rels, spdxRelationship{
			SPDXElementID:      rootPkgID,
			RelationshipType:   "BUILD_TOOL_OF",
			RelatedSPDXElement: id,
		})
	}
	return pkgs, rels, nil
}

func makeSPDXID(prefix, raw string) string {
	clean := sanitizeIDRe.ReplaceAllString(raw, "-")
	clean = strings.Trim(clean, "-")
	if len(clean) > 64 {
		h := sha256.Sum256([]byte(raw))
		clean = clean[:48] + "-" + hex.EncodeToString(h[:6])
	}
	return "SPDXRef-" + prefix + "-" + clean
}
