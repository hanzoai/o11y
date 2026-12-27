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
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/common/model"
)

// MatchType describes how a Matcher compares a label value.
type MatchType int

const (
	MatchEqual MatchType = iota
	MatchNotEqual
	MatchRegexp
	MatchNotRegexp
)

func (m MatchType) String() string {
	switch m {
	case MatchEqual:
		return "="
	case MatchNotEqual:
		return "!="
	case MatchRegexp:
		return "=~"
	case MatchNotRegexp:
		return "!~"
	default:
		return "?"
	}
}

// Matcher matches a label name against a literal value or anchored regular expression.
type Matcher struct {
	Type  MatchType
	Name  string
	Value string
	regex *regexp.Regexp
}

// NewMatcher creates and validates a Matcher.
func NewMatcher(t MatchType, name, value string) (*Matcher, error) {
	m := &Matcher{
		Type:  t,
		Name:  name,
		Value: value,
	}
	if t == MatchRegexp || t == MatchNotRegexp {
		re, err := regexp.Compile("^(?s:" + value + ")$")
		if err != nil {
			return nil, fmt.Errorf("invalid regexp %q: %w", value, err)
		}
		m.regex = re
	}
	return m, nil
}

// Matches reports whether s satisfies the matcher.
func (m *Matcher) Matches(s string) bool {
	switch m.Type {
	case MatchEqual:
		return s == m.Value
	case MatchNotEqual:
		return s != m.Value
	case MatchRegexp:
		if m.regex == nil {
			re, err := regexp.Compile("^(?s:" + m.Value + ")$")
			if err != nil {
				return false
			}
			m.regex = re
		}
		return m.regex.MatchString(s)
	case MatchNotRegexp:
		if m.regex == nil {
			re, err := regexp.Compile("^(?s:" + m.Value + ")$")
			if err != nil {
				return false
			}
			m.regex = re
		}
		return !m.regex.MatchString(s)
	default:
		return false
	}
}

// String formats the matcher in canonical alertmanager syntax (e.g. ruleId=~"-1|1").
func (m *Matcher) String() string {
	name := m.Name
	if needsQuoting(name) {
		name = strconv.Quote(name)
	}
	return fmt.Sprintf("%s%s%q", name, m.Type.String(), m.Value)
}

func needsQuoting(name string) bool {
	if name == "" {
		return true
	}
	for i, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (r >= '0' && r <= '9' && i > 0) {
			continue
		}
		return true
	}
	return false
}

// MarshalJSON encodes the matcher as its canonical string representation.
func (m *Matcher) MarshalJSON() ([]byte, error) {
	return json.Marshal(m.String())
}

// UnmarshalJSON parses a matcher string.
func (m *Matcher) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	parsed, err := ParseMatcher(s)
	if err != nil {
		return err
	}
	*m = *parsed
	return nil
}

// MarshalYAML encodes the matcher as its canonical string representation.
func (m *Matcher) MarshalYAML() (any, error) {
	return m.String(), nil
}

// UnmarshalYAML parses a matcher string.
func (m *Matcher) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	parsed, err := ParseMatcher(s)
	if err != nil {
		return err
	}
	*m = *parsed
	return nil
}

// Matchers is a slice of label matchers evaluated conjunctively (AND).
type Matchers []*Matcher

// Matches reports whether all matchers match the given label set.
func (ms Matchers) Matches(lset model.LabelSet) bool {
	for _, m := range ms {
		if !m.Matches(string(lset[model.LabelName(m.Name)])) {
			return false
		}
	}
	return true
}

// Len, Less, Swap implement sort.Interface for deterministic ordering.
func (ms Matchers) Len() int      { return len(ms) }
func (ms Matchers) Swap(i, j int) { ms[i], ms[j] = ms[j], ms[i] }
func (ms Matchers) Less(i, j int) bool {
	if ms[i].Name != ms[j].Name {
		return ms[i].Name < ms[j].Name
	}
	if ms[i].Value != ms[j].Value {
		return ms[i].Value < ms[j].Value
	}
	return ms[i].Type < ms[j].Type
}

// String renders the matchers in brace notation matching upstream dispatch.Route.Key().
func (ms Matchers) String() string {
	var b strings.Builder
	b.WriteByte('{')
	for i, m := range ms {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(m.String())
	}
	b.WriteByte('}')
	return b.String()
}

// UnmarshalYAML parses a YAML list of matcher strings.
func (ms *Matchers) UnmarshalYAML(unmarshal func(any) error) error {
	var raw []string
	if err := unmarshal(&raw); err != nil {
		return err
	}
	out := make(Matchers, 0, len(raw))
	for _, s := range raw {
		m, err := ParseMatcher(s)
		if err != nil {
			return err
		}
		out = append(out, m)
	}
	sort.Sort(out)
	*ms = out
	return nil
}

// UnmarshalJSON parses a JSON array of matcher strings.
func (ms *Matchers) UnmarshalJSON(data []byte) error {
	var raw []string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := make(Matchers, 0, len(raw))
	for _, s := range raw {
		m, err := ParseMatcher(s)
		if err != nil {
			return err
		}
		out = append(out, m)
	}
	*ms = out
	return nil
}

// ParseMatcher parses an alertmanager matcher expression like:
//
//	alertname="HighCPU"
//	ruleId=~"-1|1"
//	severity!=info
//	"a.b.c"=~"foo.*"
func ParseMatcher(s string) (*Matcher, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty matcher")
	}

	var name string
	var rest string

	if s[0] == '"' {
		// Quoted label name.
		end := findQuotedEnd(s)
		if end < 0 {
			return nil, fmt.Errorf("unterminated quoted label name in %q", s)
		}
		unquoted, err := strconv.Unquote(s[:end+1])
		if err != nil {
			return nil, fmt.Errorf("invalid quoted label name in %q: %w", s, err)
		}
		name = unquoted
		rest = strings.TrimSpace(s[end+1:])
	} else {
		// Scan until operator characters '=' or '!'.
		idx := strings.IndexAny(s, "=!")
		if idx <= 0 {
			return nil, fmt.Errorf("missing operator in matcher %q", s)
		}
		name = strings.TrimSpace(s[:idx])
		rest = strings.TrimSpace(s[idx:])
	}

	if name == "" {
		return nil, fmt.Errorf("empty label name in matcher %q", s)
	}

	var mt MatchType
	switch {
	case strings.HasPrefix(rest, "=~"):
		mt = MatchRegexp
		rest = strings.TrimSpace(rest[2:])
	case strings.HasPrefix(rest, "!~"):
		mt = MatchNotRegexp
		rest = strings.TrimSpace(rest[2:])
	case strings.HasPrefix(rest, "!="):
		mt = MatchNotEqual
		rest = strings.TrimSpace(rest[2:])
	case strings.HasPrefix(rest, "="):
		mt = MatchEqual
		rest = strings.TrimSpace(rest[1:])
	default:
		return nil, fmt.Errorf("invalid matcher operator in %q", s)
	}

	var value string
	if len(rest) >= 2 && rest[0] == '"' && rest[len(rest)-1] == '"' {
		unquoted, err := strconv.Unquote(rest)
		if err != nil {
			return nil, fmt.Errorf("invalid quoted value in matcher %q: %w", s, err)
		}
		value = unquoted
	} else if len(rest) >= 2 && rest[0] == '`' && rest[len(rest)-1] == '`' {
		value = rest[1 : len(rest)-1]
	} else {
		value = rest
	}

	return NewMatcher(mt, name, value)
}

func findQuotedEnd(s string) int {
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}
