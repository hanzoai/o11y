// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alerting

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TimeRange represents an inclusive-start, exclusive-end minute range within a day (0..1440).
type TimeRange struct {
	StartMinute int `yaml:"start_time" json:"start_time"`
	EndMinute   int `yaml:"end_time" json:"end_time"`
}

func (tr *TimeRange) UnmarshalYAML(unmarshal func(any) error) error {
	var raw struct {
		Start string `yaml:"start_time"`
		End   string `yaml:"end_time"`
	}
	if err := unmarshal(&raw); err != nil {
		return err
	}
	s, err := parseHHMM(raw.Start)
	if err != nil {
		return fmt.Errorf("invalid start_time %q: %w", raw.Start, err)
	}
	e, err := parseHHMM(raw.End)
	if err != nil {
		return fmt.Errorf("invalid end_time %q: %w", raw.End, err)
	}
	if s >= e {
		return fmt.Errorf("start_time %q must be before end_time %q", raw.Start, raw.End)
	}
	tr.StartMinute = s
	tr.EndMinute = e
	return nil
}

func parseHHMM(s string) (int, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("expected HH:MM")
	}
	h, err := strconv.Atoi(parts[0])
	if err != nil || h < 0 || h > 24 {
		return 0, fmt.Errorf("invalid hour")
	}
	m, err := strconv.Atoi(parts[1])
	if err != nil || m < 0 || m > 59 || (h == 24 && m != 0) {
		return 0, fmt.Errorf("invalid minute")
	}
	return h*60 + m, nil
}

// IntRange represents an inclusive integer range [Start, End].
type IntRange struct {
	Start int
	End   int
}

func (r IntRange) contains(v int) bool {
	if r.Start > r.End {
		return v >= r.Start || v <= r.End
	}
	return v >= r.Start && v <= r.End
}

// TimeInterval defines a recurring calendar window for mute/active time intervals.
type TimeInterval struct {
	Times       []TimeRange `yaml:"times,omitempty" json:"times,omitempty"`
	Weekdays    []string    `yaml:"weekdays,omitempty" json:"weekdays,omitempty"`
	DaysOfMonth []string    `yaml:"days_of_month,omitempty" json:"days_of_month,omitempty"`
	Months      []string    `yaml:"months,omitempty" json:"months,omitempty"`
	Years       []string    `yaml:"years,omitempty" json:"years,omitempty"`
	Location    string      `yaml:"location,omitempty" json:"location,omitempty"`
}

// ContainsTime reports whether t falls within the time interval.
func (ti TimeInterval) ContainsTime(t time.Time) bool {
	if ti.Location != "" {
		if loc, err := time.LoadLocation(ti.Location); err == nil {
			t = t.In(loc)
		}
	}

	if len(ti.Times) > 0 {
		minute := t.Hour()*60 + t.Minute()
		matched := false
		for _, tr := range ti.Times {
			if minute >= tr.StartMinute && minute < tr.EndMinute {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	if len(ti.Weekdays) > 0 {
		wd := int(t.Weekday())
		matched := false
		for _, spec := range ti.Weekdays {
			if r, ok := parseWeekdayRange(spec); ok && r.contains(wd) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	if len(ti.DaysOfMonth) > 0 {
		day := t.Day()
		daysInMonth := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, t.Location()).Day()
		matched := false
		for _, spec := range ti.DaysOfMonth {
			if r, ok := parseIntRange(spec, func(v int) int {
				if v < 0 {
					return daysInMonth + v + 1
				}
				return v
			}); ok && r.contains(day) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	if len(ti.Months) > 0 {
		m := int(t.Month())
		matched := false
		for _, spec := range ti.Months {
			if r, ok := parseMonthRange(spec); ok && r.contains(m) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	if len(ti.Years) > 0 {
		y := t.Year()
		matched := false
		for _, spec := range ti.Years {
			if r, ok := parseIntRange(spec, nil); ok && r.contains(y) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	return true
}

func parseIntRange(spec string, norm func(int) int) (IntRange, bool) {
	parts := strings.Split(strings.TrimSpace(spec), ":")
	if len(parts) == 1 {
		v, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			return IntRange{}, false
		}
		if norm != nil {
			v = norm(v)
		}
		return IntRange{Start: v, End: v}, true
	}
	if len(parts) == 2 {
		a, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		b, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil {
			return IntRange{}, false
		}
		if norm != nil {
			a, b = norm(a), norm(b)
		}
		return IntRange{Start: a, End: b}, true
	}
	return IntRange{}, false
}

var weekdayNames = map[string]int{
	"sunday": 0, "sun": 0,
	"monday": 1, "mon": 1,
	"tuesday": 2, "tue": 2,
	"wednesday": 3, "wed": 3,
	"thursday": 4, "thu": 4,
	"friday": 5, "fri": 5,
	"saturday": 6, "sat": 6,
}

func parseWeekdayRange(spec string) (IntRange, bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(spec)), ":")
	parseOne := func(s string) (int, bool) {
		s = strings.TrimSpace(s)
		if v, ok := weekdayNames[s]; ok {
			return v, true
		}
		v, err := strconv.Atoi(s)
		return v, err == nil && v >= 0 && v <= 6
	}
	if len(parts) == 1 {
		v, ok := parseOne(parts[0])
		return IntRange{Start: v, End: v}, ok
	}
	if len(parts) == 2 {
		a, ok1 := parseOne(parts[0])
		b, ok2 := parseOne(parts[1])
		return IntRange{Start: a, End: b}, ok1 && ok2
	}
	return IntRange{}, false
}

var monthNames = map[string]int{
	"january": 1, "jan": 1,
	"february": 2, "feb": 2,
	"march": 3, "mar": 3,
	"april": 4, "apr": 4,
	"may": 5,
	"june": 6, "jun": 6,
	"july": 7, "jul": 7,
	"august": 8, "aug": 8,
	"september": 9, "sep": 9,
	"october": 10, "oct": 10,
	"november": 11, "nov": 11,
	"december": 12, "dec": 12,
}

func parseMonthRange(spec string) (IntRange, bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(spec)), ":")
	parseOne := func(s string) (int, bool) {
		s = strings.TrimSpace(s)
		if v, ok := monthNames[s]; ok {
			return v, true
		}
		v, err := strconv.Atoi(s)
		return v, err == nil && v >= 1 && v <= 12
	}
	if len(parts) == 1 {
		v, ok := parseOne(parts[0])
		return IntRange{Start: v, End: v}, ok
	}
	if len(parts) == 2 {
		a, ok1 := parseOne(parts[0])
		b, ok2 := parseOne(parts[1])
		return IntRange{Start: a, End: b}, ok1 && ok2
	}
	return IntRange{}, false
}

// Intervener evaluates named time intervals against a timestamp.
type Intervener struct {
	intervals map[string][]TimeInterval
}

// NewIntervener constructs an Intervener from named time intervals.
func NewIntervener(intervals map[string][]TimeInterval) *Intervener {
	cp := make(map[string][]TimeInterval, len(intervals))
	for k, v := range intervals {
		cp[k] = append([]TimeInterval(nil), v...)
	}
	return &Intervener{intervals: cp}
}

// Mutes reports whether now falls inside any of the named time intervals,
// returning the matching interval names.
func (in *Intervener) Mutes(names []string, now time.Time) (bool, []string, error) {
	if in == nil || len(names) == 0 {
		return false, nil, nil
	}
	var matched []string
	for _, name := range names {
		tis, ok := in.intervals[name]
		if !ok {
			return false, nil, fmt.Errorf("time interval %q does not exist", name)
		}
		for _, ti := range tis {
			if ti.ContainsTime(now) {
				matched = append(matched, name)
				break
			}
		}
	}
	return len(matched) > 0, matched, nil
}
