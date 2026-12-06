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

// Portable DataSmithOS UC-URR upstream dependency inventory, pin-drift, and
// upstream-event ledger verifier (`make upstream-check`). Zero external deps.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

type dependencyInventory struct {
	Kind         string            `json:"kind"`
	Version      int               `json:"version"`
	DataSmithOS  inventoryCanonRef `json:"datasmithos"`
	Dependencies []dependencyEntry `json:"dependencies"`
}

type inventoryCanonRef struct {
	ReleaseRef string `json:"release_ref"`
}

type dependencyEntry struct {
	ID                  string         `json:"id"`
	Name                string         `json:"name"`
	Category            string         `json:"category"`
	ReleaseDriving      bool           `json:"release_driving"`
	CurrentVersion      string         `json:"current_version"`
	PinnedRef           string         `json:"pinned_ref,omitempty"`
	PinnedDigest        string         `json:"pinned_digest,omitempty"`
	GoModule            string         `json:"go_module,omitempty"`
	AuthoritativeSource string         `json:"authoritative_source"`
	PinSurface          string         `json:"pin_surface"`
	ImpactPath          string         `json:"impact_path"`
	CVESLAHours         map[string]int `json:"cve_sla_hours"`
}

type eventLedger struct {
	Kind        string            `json:"kind"`
	Version     int               `json:"version"`
	DataSmithOS inventoryCanonRef `json:"datasmithos"`
	Heartbeat   heartbeatRecord   `json:"watcher_heartbeat"`
	Events      []upstreamEvent   `json:"events"`
}

type heartbeatRecord struct {
	CheckedAt       string `json:"checked_at"`
	Status          string `json:"status"`
	SourcesChecked  int    `json:"sources_checked"`
	LiveCanonLatest string `json:"live_canon_latest"`
}

type upstreamEvent struct {
	ID                   string               `json:"id"`
	DependencyID         string               `json:"dependency_id"`
	EventKind            string               `json:"event_kind"`
	ChangeClass          string               `json:"change_class"`
	UpstreamVersion      string               `json:"upstream_version"`
	DetectedAt           string               `json:"detected_at"`
	ResolvedAt           string               `json:"resolved_at,omitempty"`
	LagHours             int                  `json:"lag_hours"`
	AffectedProductLines []string             `json:"affected_product_lines"`
	ImpactAssessment     eventImpact          `json:"impact_assessment"`
	AutoProgression      eventAutoProgression `json:"auto_progression_decision"`
	CVEHandling          eventCVEHandling     `json:"cve_handling"`
	Disposition          string               `json:"disposition"`
	LifecycleStage       string               `json:"lifecycle_stage,omitempty"`
	DownstreamRelease    string               `json:"downstream_release,omitempty"`
	EvidenceRef          string               `json:"evidence_ref,omitempty"`
	Rationale            string               `json:"rationale"`
}

type eventImpact struct {
	ChangelogReviewed bool   `json:"changelog_reviewed"`
	DirectOrMediated  string `json:"direct_or_mediated"`
	BlastRadius       string `json:"blast_radius"`
}

type eventAutoProgression struct {
	Eligible    bool   `json:"eligible"`
	RuleApplied string `json:"rule_applied"`
}

type eventCVEHandling struct {
	Applicable     bool   `json:"applicable"`
	SLATargetHours int    `json:"sla_target_hours,omitempty"`
	Path           string `json:"path"`
}

type checkReport struct {
	Status               string   `json:"status"`
	DependenciesVerified int      `json:"dependencies_verified"`
	EventsValidated      int      `json:"events_validated"`
	OpenEvents           int      `json:"open_events"`
	PinDriftCount        int      `json:"pin_drift_count"`
	CanonPinned          string   `json:"canon_pinned"`
	LiveCanonLatest      string   `json:"live_canon_latest,omitempty"`
	Warnings             []string `json:"warnings,omitempty"`
}

const dispositionReleasePublished = "release-published"

var (
	validEventKinds = []string{
		dispositionReleasePublished, "release-revoked", "security-advisory",
		"actively-exploited", "support-policy-changed", "end-of-life-announced",
		"artifact-digest-changed", "environment-released", "canon-released",
		"source-health-failed",
	}
	validChangeClasses = []string{
		"patch", "minor", "major", "security", "revocation",
		"compatibility", "end-of-life", "policy", "rebuild", "unknown",
	}
	validDispositions = []string{
		dispositionReleasePublished, "superseded", "no-release-recorded", "open",
	}
	validLifecycleStages = []string{"BETA", "RC", "GA"}
)

func main() {
	repoRoot := flag.String("repo", ".", "path to repository root")
	live := flag.Bool("live", false, "query live upstream git tags for DataSmithOS canon currency")
	flag.Parse()

	report, err := runCheck(*repoRoot, *live)
	if err != nil {
		fmt.Fprintf(os.Stderr, "upstream-watch error: %v\n", err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		fmt.Fprintf(os.Stderr, "encode report: %v\n", err)
		os.Exit(1)
	}
}

func runCheck(repoRoot string, live bool) (*checkReport, error) {
	invPath := filepath.Join(repoRoot, ".datasmith", "dependency-inventory.yaml")
	invRaw, err := os.ReadFile(invPath) // #nosec G304 -- repo-relative governance file
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", invPath, err)
	}
	var inv dependencyInventory
	if err := yaml.Unmarshal(invRaw, &inv); err != nil {
		return nil, fmt.Errorf("parse %s: %w", invPath, err)
	}
	if inv.Kind != "data_service_dependency_inventory" || inv.Version != 1 {
		return nil, fmt.Errorf("unexpected dependency inventory kind=%q version=%d", inv.Kind, inv.Version)
	}
	if len(inv.Dependencies) == 0 {
		return nil, fmt.Errorf("dependency inventory must list at least one dependency")
	}

	depByID := make(map[string]dependencyEntry, len(inv.Dependencies))
	for _, dep := range inv.Dependencies {
		if err := verifyDependencyPin(repoRoot, dep); err != nil {
			return nil, err
		}
		depByID[dep.ID] = dep
	}

	ledgerPath := filepath.Join(repoRoot, ".datasmith", "upstream-events.yaml")
	ledgerRaw, err := os.ReadFile(ledgerPath) // #nosec G304 -- repo-relative governance file
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", ledgerPath, err)
	}
	var ledger eventLedger
	if err := yaml.Unmarshal(ledgerRaw, &ledger); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ledgerPath, err)
	}
	if ledger.Kind != "data_service_upstream_event_ledger" || ledger.Version != 1 {
		return nil, fmt.Errorf("unexpected upstream event ledger kind=%q version=%d", ledger.Kind, ledger.Version)
	}
	if ledger.DataSmithOS.ReleaseRef != inv.DataSmithOS.ReleaseRef {
		return nil, fmt.Errorf(
			"upstream-events datasmithos.release_ref %q != dependency-inventory %q",
			ledger.DataSmithOS.ReleaseRef, inv.DataSmithOS.ReleaseRef,
		)
	}
	if err := validateHeartbeat(ledger.Heartbeat, len(inv.Dependencies)); err != nil {
		return nil, err
	}

	openCount := 0
	for _, ev := range ledger.Events {
		if err := validateEvent(ev, depByID); err != nil {
			return nil, err
		}
		if ev.Disposition == "open" {
			openCount++
		}
	}

	rep := &checkReport{
		Status:               "PASS",
		DependenciesVerified: len(inv.Dependencies),
		EventsValidated:      len(ledger.Events),
		OpenEvents:           openCount,
		PinDriftCount:        0,
		CanonPinned:          inv.DataSmithOS.ReleaseRef,
		LiveCanonLatest:      ledger.Heartbeat.LiveCanonLatest,
	}

	if live {
		latest, liveErr := queryLatestCanonTag()
		if liveErr != nil {
			return nil, fmt.Errorf("live upstream canon check failed (URR-1): %w", liveErr)
		}
		rep.LiveCanonLatest = latest
		if latest != inv.DataSmithOS.ReleaseRef {
			rep.Warnings = append(rep.Warnings,
				fmt.Sprintf("upstream DataSmithOS tag %s is newer than pinned %s", latest, inv.DataSmithOS.ReleaseRef))
		}
	}

	return rep, nil
}

func verifyDependencyPin(repoRoot string, dep dependencyEntry) error {
	if dep.ID == "" || dep.AuthoritativeSource == "" || dep.ImpactPath == "" || dep.PinSurface == "" {
		return fmt.Errorf("dependency %q missing required metadata (id/authoritative_source/impact_path/pin_surface)", dep.ID)
	}
	for _, sev := range []string{"kev", "critical", "high", "medium"} {
		if dep.CVESLAHours[sev] <= 0 {
			return fmt.Errorf("dependency %q missing positive cve_sla_hours.%s (URR-10)", dep.ID, sev)
		}
	}
	surfacePath := filepath.Join(repoRoot, dep.PinSurface)
	content, err := os.ReadFile(surfacePath) // #nosec G304 -- repo-relative pin surface
	if err != nil {
		return fmt.Errorf("dependency %q pin_surface %s unreadable: %w", dep.ID, dep.PinSurface, err)
	}
	text := string(content)

	if dep.GoModule != "" {
		want := dep.GoModule + " " + dep.CurrentVersion
		if !containsGoModRequire(text, dep.GoModule, dep.CurrentVersion) {
			return fmt.Errorf("dependency %q pin drift in %s: expected %q", dep.ID, dep.PinSurface, want)
		}
		return nil
	}
	if dep.PinnedDigest != "" && !strings.Contains(text, dep.PinnedDigest) {
		return fmt.Errorf("dependency %q digest %s not found in %s", dep.ID, dep.PinnedDigest, dep.PinSurface)
	}
	if dep.CurrentVersion != "" && dep.CurrentVersion != "nonroot" && !strings.Contains(text, dep.CurrentVersion) {
		return fmt.Errorf("dependency %q version %s not found in %s", dep.ID, dep.CurrentVersion, dep.PinSurface)
	}
	return nil
}

func containsGoModRequire(goModText, modPath, version string) bool {
	sc := bufio.NewScanner(strings.NewReader(goModText))
	for sc.Scan() {
		fields := strings.Fields(strings.TrimSpace(sc.Text()))
		if len(fields) >= 2 && fields[0] == modPath && fields[1] == version {
			return true
		}
		if len(fields) >= 3 && fields[0] == "require" && fields[1] == modPath && fields[2] == version {
			return true
		}
	}
	return false
}

func validateHeartbeat(hb heartbeatRecord, depCount int) error {
	if hb.Status != "ok" {
		return fmt.Errorf("watcher_heartbeat.status is %q (expected ok; URR-1)", hb.Status)
	}
	if _, err := time.Parse(time.RFC3339, hb.CheckedAt); err != nil {
		return fmt.Errorf("watcher_heartbeat.checked_at %q invalid RFC 3339: %w", hb.CheckedAt, err)
	}
	if hb.SourcesChecked < depCount {
		return fmt.Errorf("watcher_heartbeat.sources_checked=%d < inventoried dependencies=%d", hb.SourcesChecked, depCount)
	}
	return nil
}

func validateEvent(ev upstreamEvent, depByID map[string]dependencyEntry) error {
	if ev.ID == "" {
		return fmt.Errorf("upstream event missing id")
	}
	if _, ok := depByID[ev.DependencyID]; !ok {
		return fmt.Errorf("event %s references unknown dependency_id %q", ev.ID, ev.DependencyID)
	}
	if !slices.Contains(validEventKinds, ev.EventKind) {
		return fmt.Errorf("event %s has invalid event_kind %q (URR-3)", ev.ID, ev.EventKind)
	}
	if !slices.Contains(validChangeClasses, ev.ChangeClass) {
		return fmt.Errorf("event %s has invalid change_class %q (URR-3)", ev.ID, ev.ChangeClass)
	}
	if _, err := time.Parse(time.RFC3339, ev.DetectedAt); err != nil {
		return fmt.Errorf("event %s invalid detected_at %q: %w", ev.ID, ev.DetectedAt, err)
	}
	if ev.LagHours < 0 {
		return fmt.Errorf("event %s lag_hours must be >= 0 (URR-14)", ev.ID)
	}
	if len(ev.AffectedProductLines) == 0 {
		return fmt.Errorf("event %s must declare affected_product_lines (URR-4)", ev.ID)
	}
	if ev.ImpactAssessment.DirectOrMediated == "" || ev.ImpactAssessment.BlastRadius == "" {
		return fmt.Errorf("event %s missing impact_assessment fields (URR-4)", ev.ID)
	}
	if ev.AutoProgression.RuleApplied == "" {
		return fmt.Errorf("event %s missing auto_progression_decision.rule_applied (URR-5)", ev.ID)
	}
	if !slices.Contains(validDispositions, ev.Disposition) {
		return fmt.Errorf("event %s has invalid disposition %q", ev.ID, ev.Disposition)
	}
	if ev.Disposition == dispositionReleasePublished {
		if !slices.Contains(validLifecycleStages, ev.LifecycleStage) {
			return fmt.Errorf(
				"event %s release-published requires lifecycle_stage in %v (URR-9)",
				ev.ID, validLifecycleStages,
			)
		}
		if ev.DownstreamRelease == "" {
			return fmt.Errorf("event %s release-published requires downstream_release", ev.ID)
		}
	} else if ev.LifecycleStage != "" {
		return fmt.Errorf(
			"event %s disposition=%q must not invent lifecycle_stage %q (URR-9)",
			ev.ID, ev.Disposition, ev.LifecycleStage,
		)
	}
	if ev.ChangeClass == "security" && (!ev.CVEHandling.Applicable || ev.CVEHandling.SLATargetHours <= 0) {
		return fmt.Errorf("event %s security event must record positive cve_handling.sla_target_hours (URR-10)", ev.ID)
	}
	if strings.TrimSpace(ev.Rationale) == "" {
		return fmt.Errorf("event %s missing rationale (URR-15)", ev.ID)
	}
	return nil
}

func queryLatestCanonTag() (string, error) {
	cmd := exec.Command("git", "ls-remote", "--tags", "--refs", "https://github.com/anynines/DataSmithOS.git")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	var latest string
	var best [3]int
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		parts := strings.Fields(sc.Text())
		if len(parts) < 2 {
			continue
		}
		tag := strings.TrimPrefix(parts[1], "refs/tags/")
		var maj, minVer, pat int
		n, scanErr := fmt.Sscanf(tag, "v%d.%d.%d", &maj, &minVer, &pat)
		if scanErr == nil && n == 3 && tag == fmt.Sprintf("v%d.%d.%d", maj, minVer, pat) {
			cur := [3]int{maj, minVer, pat}
			if latest == "" || semverGreater(cur, best) {
				best = cur
				latest = tag
			}
		}
	}
	if latest == "" {
		return "", fmt.Errorf("no semver tags returned from upstream canon")
	}
	return latest, nil
}

func semverGreater(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
