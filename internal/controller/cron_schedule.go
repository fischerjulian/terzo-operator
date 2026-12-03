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
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone database so distroless containers resolve spec.timeZone reliably.
)

const (
	maxCronSearchYears = 5
	defaultTimeZone    = "UTC"
)

// cronSchedule represents a parsed 5-field POSIX cron expression evaluated in a
// validated IANA timezone (SBK-1 / SBK-2).
type cronSchedule struct {
	minute      uint64 // bits 0..59
	hour        uint32 // bits 0..23
	dom         uint32 // bits 1..31
	month       uint16 // bits 1..12
	dow         uint8  // bits 0..6 (0 = Sunday)
	domWildcard bool
	dowWildcard bool
	loc         *time.Location
}

func parseCronSchedule(expr, timeZone string) (*cronSchedule, error) {
	tz := strings.TrimSpace(timeZone)
	if tz == "" {
		tz = defaultTimeZone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid timeZone %q: %w", tz, err)
	}

	normalized := expandCronPreset(strings.TrimSpace(expr))
	fields := strings.Fields(normalized)
	if len(fields) != 5 {
		return nil, fmt.Errorf("invalid cron schedule %q: expected 5 fields (minute hour dom month dow) or preset (@hourly/@daily/@weekly/@monthly)", expr)
	}

	minuteMask, _, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return nil, fmt.Errorf("invalid minute field %q: %w", fields[0], err)
	}
	hourMask, _, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return nil, fmt.Errorf("invalid hour field %q: %w", fields[1], err)
	}
	domMask, domWild, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return nil, fmt.Errorf("invalid day-of-month field %q: %w", fields[2], err)
	}
	monthMask, _, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return nil, fmt.Errorf("invalid month field %q: %w", fields[3], err)
	}
	dowMask, dowWild, err := parseCronField(fields[4], 0, 7, true)
	if err != nil {
		return nil, fmt.Errorf("invalid day-of-week field %q: %w", fields[4], err)
	}

	sched := &cronSchedule{
		minute:      minuteMask,
		hour:        uint32(hourMask),  // #nosec G115 -- bounded to bits 0..23
		dom:         uint32(domMask),   // #nosec G115 -- bounded to bits 1..31
		month:       uint16(monthMask), // #nosec G115 -- bounded to bits 1..12
		dow:         uint8(dowMask),    // #nosec G115 -- bounded to bits 0..6
		domWildcard: domWild,
		dowWildcard: dowWild,
		loc:         loc,
	}

	// Verify the schedule actually matches at least one calendar date within 5 years
	// (rejects impossible expressions like "0 0 31 2 *").
	probeStart := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)
	if _, ok := sched.Next(probeStart); !ok {
		return nil, fmt.Errorf("cron schedule %q matches no valid calendar date within %d years", expr, maxCronSearchYears)
	}
	return sched, nil
}

func expandCronPreset(expr string) string {
	switch expr {
	case "@hourly":
		return "0 * * * *"
	case "@daily", "@midnight":
		return "0 0 * * *"
	case "@weekly":
		return "0 0 * * 0"
	case "@monthly":
		return "0 0 1 * *"
	default:
		return expr
	}
}

func parseCronField(field string, minVal, maxVal int, wrapSevenToZero bool) (uint64, bool, error) {
	if field == "" {
		return 0, false, fmt.Errorf("empty field")
	}
	isWildcard := field == "*"
	var mask uint64
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return 0, false, fmt.Errorf("empty list entry")
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			pieces := strings.Split(part, "/")
			if len(pieces) != 2 {
				return 0, false, fmt.Errorf("malformed step %q", part)
			}
			rangePart = pieces[0]
			parsedStep, err := strconv.Atoi(pieces[1])
			if err != nil || parsedStep <= 0 {
				return 0, false, fmt.Errorf("step must be a positive integer in %q", part)
			}
			step = parsedStep
		}

		start, end, err := parseCronRange(rangePart, minVal, maxVal, strings.Contains(part, "/"))
		if err != nil {
			return 0, false, err
		}
		for v := start; v <= end; v += step {
			bit := v
			if wrapSevenToZero && bit == 7 {
				bit = 0
			}
			mask |= 1 << uint(bit) // #nosec G115 -- bit is validated within [minVal, maxVal] <= 59
		}
	}
	if mask == 0 {
		return 0, false, fmt.Errorf("matches no values")
	}
	return mask, isWildcard, nil
}

func parseCronRange(rangePart string, minVal, maxVal int, hasStep bool) (int, int, error) {
	if rangePart == "*" {
		return minVal, maxVal, nil
	}
	if strings.Contains(rangePart, "-") {
		bounds := strings.Split(rangePart, "-")
		if len(bounds) != 2 {
			return 0, 0, fmt.Errorf("malformed range %q", rangePart)
		}
		start, err := parseCronInt(bounds[0], minVal, maxVal)
		if err != nil {
			return 0, 0, err
		}
		end, err := parseCronInt(bounds[1], minVal, maxVal)
		if err != nil {
			return 0, 0, err
		}
		if start > end {
			return 0, 0, fmt.Errorf("range start %d exceeds end %d", start, end)
		}
		return start, end, nil
	}
	val, err := parseCronInt(rangePart, minVal, maxVal)
	if err != nil {
		return 0, 0, err
	}
	if hasStep {
		return val, maxVal, nil
	}
	return val, val, nil
}

func parseCronInt(raw string, minVal, maxVal int) (int, error) {
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q", raw)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d,%d]", v, minVal, maxVal)
	}
	return v, nil
}

// Next returns the first scheduled execution time strictly after `after` at
// minute precision, evaluated in the schedule's IANA timezone and returned in UTC.
func (s *cronSchedule) Next(after time.Time) (time.Time, bool) {
	// Advance to the next full minute boundary in UTC, then evaluate wall-clock in s.loc.
	t := after.UTC().Truncate(time.Minute).Add(time.Minute).In(s.loc)
	limit := after.UTC().AddDate(maxCronSearchYears, 0, 0)

	for !t.After(limit) {
		if !s.matchesMonth(t.Month()) {
			nextMonth := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, s.loc)
			if !nextMonth.After(t) {
				t = t.Add(time.Hour)
			} else {
				t = nextMonth
			}
			continue
		}
		if !s.matchesDay(t) {
			nextDay := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, s.loc)
			if !nextDay.After(t) {
				t = t.Add(time.Hour)
			} else {
				t = nextDay
			}
			continue
		}
		if !s.matchesHour(t.Hour()) {
			// Advance by remaining minutes in the current hour using UTC duration so
			// DST fall-back transitions remain strictly monotonic.
			skipMins := 60 - t.Minute()
			t = t.Add(time.Duration(skipMins) * time.Minute).In(s.loc)
			continue
		}
		if !s.matchesMinute(t.Minute()) {
			t = t.Add(time.Minute).In(s.loc)
			continue
		}
		return t.UTC(), true
	}
	return time.Time{}, false
}

func (s *cronSchedule) matchesMonth(m time.Month) bool {
	return s.month&(1<<uint(m)) != 0 // #nosec G115 -- time.Month is 1..12
}

func (s *cronSchedule) matchesDay(t time.Time) bool {
	domMatch := s.dom&(1<<uint(t.Day())) != 0     // #nosec G115 -- Day is 1..31
	dowMatch := s.dow&(1<<uint(t.Weekday())) != 0 // #nosec G115 -- Weekday is 0..6
	if !s.domWildcard && !s.dowWildcard {
		// POSIX / Vixie-cron rule: when both DOM and DOW are restricted, match either.
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

func (s *cronSchedule) matchesHour(h int) bool {
	return s.hour&(1<<uint(h)) != 0 // #nosec G115 -- Hour is 0..23
}

func (s *cronSchedule) matchesMinute(m int) bool {
	return s.minute&(1<<uint(m)) != 0 // #nosec G115 -- Minute is 0..59
}

// estimatedCadence computes the interval between the next two scheduled runs
// after ref, used to auto-derive the default backup freshness SLA (SBK-7).
func (s *cronSchedule) estimatedCadence(ref time.Time) time.Duration {
	t1, ok1 := s.Next(ref)
	if !ok1 {
		return 24 * time.Hour
	}
	t2, ok2 := s.Next(t1)
	if !ok2 {
		return 24 * time.Hour
	}
	if d := t2.Sub(t1); d > 0 {
		return d
	}
	return 24 * time.Hour
}

// collectDueWindows finds all scheduled timestamps in (since, now] and returns
// the count of due windows plus the most recent due timestamp. If a schedule has
// been un-reconciled for a very long period (> maxExactWalk windows), it caps the
// walk cleanly and still locates the exact most recent due window <= now in O(1).
func (s *cronSchedule) collectDueWindows(since, now time.Time) (latestDue time.Time, count int64) {
	const maxExactWalk = 1000
	cursor := since
	var firstDue time.Time
	for i := 0; i < maxExactWalk; i++ {
		next, ok := s.Next(cursor)
		if !ok || next.After(now) {
			return latestDue, count
		}
		if count == 0 {
			firstDue = next
		}
		latestDue = next
		count++
		cursor = next
	}

	// Long-outage fallback: estimate skipped count and advance close to now to find
	// the exact latest due timestamp <= now without scanning millions of minutes.
	cadence := s.estimatedCadence(firstDue)
	if cadence < time.Minute {
		cadence = time.Minute
	}
	lookback := 48 * time.Hour
	if twoCadences := 2 * cadence; twoCadences > lookback {
		lookback = twoCadences
	}
	remaining := now.Sub(cursor)
	if remaining > lookback {
		jumpTo := now.Add(-lookback)
		skippedEst := int64(jumpTo.Sub(cursor) / cadence)
		if skippedEst > 0 {
			count += skippedEst
		}
		cursor = jumpTo
	}
	for {
		next, ok := s.Next(cursor)
		if !ok || next.After(now) {
			break
		}
		latestDue = next
		count++
		cursor = next
	}
	return latestDue, count
}
