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

package controller

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	flagStreamTier0MaxMB      = "--stream-tier0-max-mb"
	flagStreamCompactInterval = "--stream-compact-interval"
)

var streamingCompactIntervalPattern = regexp.MustCompile(`^([0-9]+)(ms|s|m|h)?$`)

// validateStreamingSpec validates optional spec.streaming values strictly before
// rendering CLI arguments (including HA shell-wrapper scripts).
func validateStreamingSpec(instance *databasev1alpha1.Terzo) string {
	s := instance.Spec.Streaming
	if s == nil {
		return ""
	}
	if s.Tier0MaxMB != nil && *s.Tier0MaxMB < 0 {
		return fmt.Sprintf("spec.streaming.tier0MaxMB (%d) must be >= 0", *s.Tier0MaxMB)
	}
	if trimmed := strings.TrimSpace(s.CompactInterval); trimmed != "" {
		matches := streamingCompactIntervalPattern.FindStringSubmatch(trimmed)
		if matches == nil {
			return fmt.Sprintf("spec.streaming.compactInterval %q must be a positive duration (e.g. 500ms, 5s, 1m) or milliseconds", s.CompactInterval)
		}
		num, err := strconv.ParseInt(matches[1], 10, 64)
		if err != nil || num <= 0 {
			return fmt.Sprintf("spec.streaming.compactInterval %q must be > 0", s.CompactInterval)
		}
	}
	return ""
}

// appendStreamingFlags appends `--stream-tier0-max-mb` and `--stream-compact-interval`
// to Terzo server CLI arguments when configured on spec.streaming.
func appendStreamingFlags(instance *databasev1alpha1.Terzo, args []string) []string {
	s := instance.Spec.Streaming
	if s == nil {
		return args
	}
	if s.Tier0MaxMB != nil {
		args = append(args, flagStreamTier0MaxMB, strconv.FormatInt(int64(*s.Tier0MaxMB), 10))
	}
	if trimmed := strings.TrimSpace(s.CompactInterval); trimmed != "" {
		args = append(args, flagStreamCompactInterval, trimmed)
	}
	return args
}
