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
	"bytes"
	"encoding/json"
	"fmt"
	htmltemplate "html/template"
	"io"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	texttemplate "text/template"
	"time"

	"github.com/prometheus/common/model"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"gopkg.in/yaml.v2"
)

// Pair is a key/value label or annotation entry.
type Pair struct {
	Name, Value string
}

// Pairs is a list of key/value pairs.
type Pairs []Pair

func (ps Pairs) Names() []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Name
	}
	return out
}

func (ps Pairs) Values() []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Value
	}
	return out
}

// KV is a string key/value map with deterministic template helpers.
type KV map[string]string

// SortedPairs returns a sorted slice of key/value pairs.
func (kv KV) SortedPairs() Pairs {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(Pairs, len(keys))
	for i, k := range keys {
		out[i] = Pair{Name: k, Value: kv[k]}
	}
	return out
}

// Remove returns a copy of kv without the specified keys.
func (kv KV) Remove(keys []string) KV {
	skip := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		skip[k] = struct{}{}
	}
	out := make(KV, len(kv))
	for k, v := range kv {
		if _, rm := skip[k]; !rm {
			out[k] = v
		}
	}
	return out
}

func (kv KV) Names() []string  { return kv.SortedPairs().Names() }
func (kv KV) Values() []string { return kv.SortedPairs().Values() }

// TemplateAlert is the per-alert payload exposed to Go templates and webhook JSON.
type TemplateAlert struct {
	Status       string    `json:"status"`
	Labels       KV        `json:"labels"`
	Annotations  KV        `json:"annotations"`
	StartsAt     time.Time `json:"startsAt"`
	EndsAt       time.Time `json:"endsAt"`
	GeneratorURL string    `json:"generatorURL"`
	Fingerprint  string    `json:"fingerprint"`
}

// TemplateAlerts is a slice of TemplateAlert with Firing/Resolved filters.
type TemplateAlerts []TemplateAlert

func (as TemplateAlerts) Firing() []TemplateAlert {
	var out []TemplateAlert
	for _, a := range as {
		if a.Status == string(model.AlertFiring) {
			out = append(out, a)
		}
	}
	return out
}

func (as TemplateAlerts) Resolved() []TemplateAlert {
	var out []TemplateAlert
	for _, a := range as {
		if a.Status == string(model.AlertResolved) {
			out = append(out, a)
		}
	}
	return out
}

// TemplateData is the top-level data struct passed to notification templates and webhooks.
type TemplateData struct {
	Receiver string         `json:"receiver"`
	Status   string         `json:"status"`
	Alerts   TemplateAlerts `json:"alerts"`

	GroupLabels       KV `json:"groupLabels"`
	CommonLabels      KV `json:"commonLabels"`
	CommonAnnotations KV `json:"commonAnnotations"`

	ExternalURL string `json:"externalURL"`
}

// TemplateOption customizes the underlying text and HTML templates.
type TemplateOption func(*texttemplate.Template, *htmltemplate.Template)

// Template renders text and HTML alert notifications.
type Template struct {
	text        *texttemplate.Template
	html        *htmltemplate.Template
	ExternalURL *url.URL
}

var (
	alertRegexCacheMu sync.RWMutex
	alertRegexCache   = make(map[string]*regexp.Regexp)
)

const maxAlertRegexCache = 256

func mustCompileAlertRegexp(pattern string) *regexp.Regexp {
	alertRegexCacheMu.RLock()
	re, ok := alertRegexCache[pattern]
	alertRegexCacheMu.RUnlock()
	if ok {
		return re
	}
	compiled := regexp.MustCompile(pattern)
	alertRegexCacheMu.Lock()
	if len(alertRegexCache) >= maxAlertRegexCache {
		clear(alertRegexCache)
	}
	alertRegexCache[pattern] = compiled
	alertRegexCacheMu.Unlock()
	return compiled
}

// DefaultFuncs returns the standard Alertmanager template function map.
func DefaultFuncs() texttemplate.FuncMap {
	return texttemplate.FuncMap{
		"toUpper": strings.ToUpper,
		"toLower": strings.ToLower,
		"title": func(s string) string {
			return cases.Title(language.AmericanEnglish).String(s)
		},
		"join": func(sep string, s []string) string {
			return strings.Join(s, sep)
		},
		"match": regexp.MatchString,
		"safeHtml": func(text string) htmltemplate.HTML {
			return htmltemplate.HTML(text)
		},
		"stringSlice": func(s ...string) []string {
			return s
		},
		"reReplaceAll": func(pattern, repl, text string) string {
			re := mustCompileAlertRegexp(pattern)
			return re.ReplaceAllString(text, repl)
		},
		"toJson": func(v any) string {
			b, err := json.Marshal(v)
			if err != nil {
				return ""
			}
			return string(b)
		},
		"since": time.Since,
		"tz": func(name string, t time.Time) (time.Time, error) {
			loc, err := time.LoadLocation(name)
			if err != nil {
				return time.Time{}, err
			}
			return t.In(loc), nil
		},
	}
}

// FromGlobs builds a Template loaded with default templates and any files matching paths.
func FromGlobs(paths []string, opts ...TemplateOption) (*Template, error) {
	t := &Template{
		text: texttemplate.New("").Option("missingkey=zero").Funcs(DefaultFuncs()),
		html: htmltemplate.New("").Option("missingkey=zero").Funcs(htmltemplate.FuncMap(DefaultFuncs())),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(t.text, t.html)
		}
	}

	if err := t.Parse(strings.NewReader(defaultTemplates)); err != nil {
		return nil, fmt.Errorf("parse default templates: %w", err)
	}

	for _, pattern := range paths {
		files, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("glob %q: %w", pattern, err)
		}
		if len(files) == 0 {
			continue
		}
		if _, err := t.text.ParseFiles(files...); err != nil {
			return nil, fmt.Errorf("parse text template files %q: %w", pattern, err)
		}
		if _, err := t.html.ParseFiles(files...); err != nil {
			return nil, fmt.Errorf("parse html template files %q: %w", pattern, err)
		}
	}

	return t, nil
}

// Parse parses additional template definitions into both text and HTML engines.
func (t *Template) Parse(r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if _, err := t.text.Parse(string(b)); err != nil {
		return err
	}
	if _, err := t.html.Parse(string(b)); err != nil {
		return err
	}
	return nil
}

// Data constructs TemplateData for the given receiver, group labels, and alerts.
func (t *Template) Data(recv string, groupLabels model.LabelSet, alerts ...*Alert) *TemplateData {
	extURL := ""
	if t != nil && t.ExternalURL != nil {
		extURL = t.ExternalURL.String()
	}

	data := &TemplateData{
		Receiver:          recv,
		Status:            string(Alerts(alerts...).Status()),
		Alerts:            make(TemplateAlerts, 0, len(alerts)),
		GroupLabels:       make(KV, len(groupLabels)),
		CommonLabels:      make(KV),
		CommonAnnotations: make(KV),
		ExternalURL:       extURL,
	}

	for k, v := range groupLabels {
		data.GroupLabels[string(k)] = string(v)
	}

	if len(alerts) > 0 {
		commonLabels := make(model.LabelSet, len(alerts[0].Labels))
		for k, v := range alerts[0].Labels {
			commonLabels[k] = v
		}
		commonAnnotations := make(model.LabelSet, len(alerts[0].Annotations))
		for k, v := range alerts[0].Annotations {
			commonAnnotations[k] = v
		}

		for _, a := range alerts[1:] {
			for k, v := range commonLabels {
				if a.Labels[k] != v {
					delete(commonLabels, k)
				}
			}
			for k, v := range commonAnnotations {
				if a.Annotations[k] != v {
					delete(commonAnnotations, k)
				}
			}
		}

		for k, v := range commonLabels {
			data.CommonLabels[string(k)] = string(v)
		}
		for k, v := range commonAnnotations {
			data.CommonAnnotations[string(k)] = string(v)
		}
	}

	for _, a := range alerts {
		labels := make(KV, len(a.Labels))
		for k, v := range a.Labels {
			labels[string(k)] = string(v)
		}
		annotations := make(KV, len(a.Annotations))
		for k, v := range a.Annotations {
			annotations[string(k)] = string(v)
		}
		data.Alerts = append(data.Alerts, TemplateAlert{
			Status:       string(a.Status()),
			Labels:       labels,
			Annotations:  annotations,
			StartsAt:     a.StartsAt,
			EndsAt:       a.EndsAt,
			GeneratorURL: a.GeneratorURL,
			Fingerprint:  a.Fingerprint().String(),
		})
	}

	return data
}

// ExecuteTextString parses and executes a Go text/template string with the template's definitions.
func (t *Template) ExecuteTextString(text string, data any) (string, error) {
	if text == "" {
		return "", nil
	}
	tmpl, err := t.text.Clone()
	if err != nil {
		return "", err
	}
	tmpl, err = tmpl.New("").Option("missingkey=zero").Parse(text)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// ExecuteHTMLString parses and executes a Go html/template string with the template's definitions.
func (t *Template) ExecuteHTMLString(html string, data any) (string, error) {
	if html == "" {
		return "", nil
	}
	tmpl, err := t.html.Clone()
	if err != nil {
		return "", err
	}
	tmpl, err = tmpl.New("").Option("missingkey=zero").Parse(html)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// DeepCopyWithTemplate recursively copies maps/slices and templates every string leaf,
// decoding structured YAML/JSON values produced by templates (such as toJson or len).
func DeepCopyWithTemplate(value any, tmplText func(string) (string, error)) (any, error) {
	if value == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.String:
		parsed, err := tmplText(value.(string))
		if err != nil {
			return parsed, err
		}
		var inline any
		if uerr := yaml.Unmarshal([]byte(parsed), &inline); uerr != nil || (inline != nil && reflect.TypeOf(inline).Kind() == reflect.String) {
			return parsed, nil
		}
		if inline == nil {
			return parsed, nil
		}
		return DeepCopyWithTemplate(inline, tmplText)
	case reflect.Array, reflect.Slice:
		out := make([]any, rv.Len())
		for i := range rv.Len() {
			copied, err := DeepCopyWithTemplate(rv.Index(i).Interface(), tmplText)
			if err != nil {
				return nil, err
			}
			out[i] = copied
		}
		return out, nil
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			ks, ok := iter.Key().Interface().(string)
			if !ok {
				continue
			}
			tks, err := tmplText(ks)
			if err != nil {
				return nil, err
			}
			copied, err := DeepCopyWithTemplate(iter.Value().Interface(), tmplText)
			if err != nil {
				return nil, err
			}
			out[tks] = copied
		}
		return out, nil
	default:
		return value, nil
	}
}
