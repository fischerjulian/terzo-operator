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
	"path/filepath"
	"testing"
)

func TestUpstreamWatchRepoVerification(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	rep, err := runCheck(repoRoot, false)
	if err != nil {
		t.Fatalf("runCheck failed against repo surfaces: %v", err)
	}
	if rep.Status != "PASS" || rep.DependenciesVerified < 7 || rep.EventsValidated < 4 || rep.PinDriftCount != 0 {
		t.Fatalf("unexpected upstream-watch report: %+v", rep)
	}
}

func TestUpstreamEventValidationRejectsInventedStage(t *testing.T) {
	const testDepID = "terzo"
	deps := map[string]dependencyEntry{
		testDepID: {ID: testDepID},
	}
	ev := upstreamEvent{
		ID:                   "URR-TEST-1",
		DependencyID:         testDepID,
		EventKind:            "release-published",
		ChangeClass:          "patch",
		DetectedAt:           "2026-12-06T00:00:00Z",
		LagHours:             1,
		AffectedProductLines: []string{"v0.8"},
		ImpactAssessment:     eventImpact{DirectOrMediated: "direct", BlastRadius: "none"},
		AutoProgression:      eventAutoProgression{RuleApplied: "test"},
		Disposition:          "no-release-recorded",
		LifecycleStage:       "RC",
		Rationale:            "test",
	}
	if err := validateEvent(ev, deps); err == nil {
		t.Fatalf("expected URR-9 error when non-release disposition invents lifecycle_stage")
	}
}
