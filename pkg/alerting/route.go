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
	"sort"
	"time"

	"github.com/prometheus/common/model"
)

const (
	DefaultGroupWait      = 30 * time.Second
	DefaultGroupInterval  = 5 * time.Minute
	DefaultRepeatInterval = 4 * time.Hour
)

// Limits caps dispatcher resource usage.
type Limits interface {
	MaxNumberOfAggregationGroups() int
}

// RouteOpts holds the resolved routing options inherited down a route tree.
type RouteOpts struct {
	Receiver            string
	GroupBy             map[model.LabelName]struct{}
	GroupByAll          bool
	GroupWait           time.Duration
	GroupInterval       time.Duration
	RepeatInterval      time.Duration
	MuteTimeIntervals   []string
	ActiveTimeIntervals []string
}

// DispatchRoute is a compiled node in the alert routing tree.
type DispatchRoute struct {
	parent    *DispatchRoute
	RouteOpts RouteOpts
	Matchers  Matchers
	Continue  bool
	Routes    []*DispatchRoute
	idx       int
}

// NewDispatchRoute compiles a config Route tree into a DispatchRoute tree.
func NewDispatchRoute(cr *Route, parent *DispatchRoute) *DispatchRoute {
	var opts RouteOpts
	if parent != nil {
		opts = parent.RouteOpts
		// Child routes do not inherit mute/active time intervals unless set explicitly.
		opts.MuteTimeIntervals = nil
		opts.ActiveTimeIntervals = nil
	} else {
		opts = RouteOpts{
			GroupWait:      DefaultGroupWait,
			GroupInterval:  DefaultGroupInterval,
			RepeatInterval: DefaultRepeatInterval,
		}
	}

	if cr != nil {
		if cr.Receiver != "" {
			opts.Receiver = cr.Receiver
		}
		if cr.GroupByAll {
			opts.GroupBy = nil
			opts.GroupByAll = true
		} else if len(cr.GroupBy) > 0 {
			opts.GroupByAll = false
			opts.GroupBy = make(map[model.LabelName]struct{}, len(cr.GroupBy))
			for _, ln := range cr.GroupBy {
				opts.GroupBy[ln] = struct{}{}
			}
		} else if len(cr.GroupByStr) > 0 {
			opts.GroupByAll = false
			opts.GroupBy = make(map[model.LabelName]struct{}, len(cr.GroupByStr))
			for _, s := range cr.GroupByStr {
				if s == "..." {
					opts.GroupBy = nil
					opts.GroupByAll = true
					break
				}
				opts.GroupBy[model.LabelName(s)] = struct{}{}
			}
		}
		if cr.GroupWait != nil {
			opts.GroupWait = time.Duration(*cr.GroupWait)
		}
		if cr.GroupInterval != nil {
			opts.GroupInterval = time.Duration(*cr.GroupInterval)
		}
		if cr.RepeatInterval != nil {
			opts.RepeatInterval = time.Duration(*cr.RepeatInterval)
		}
		if len(cr.MuteTimeIntervals) > 0 {
			opts.MuteTimeIntervals = append([]string(nil), cr.MuteTimeIntervals...)
		}
		if len(cr.ActiveTimeIntervals) > 0 {
			opts.ActiveTimeIntervals = append([]string(nil), cr.ActiveTimeIntervals...)
		}
	}

	route := &DispatchRoute{
		parent:    parent,
		RouteOpts: opts,
	}
	if cr != nil {
		ms := make(Matchers, len(cr.Matchers))
		copy(ms, cr.Matchers)
		sort.Sort(ms)
		route.Matchers = ms
		route.Continue = cr.Continue
		for i, child := range cr.Routes {
			c := NewDispatchRoute(child, route)
			c.idx = i
			route.Routes = append(route.Routes, c)
		}
	}
	return route
}

// Match returns all matching leaf/fallback routes for lset in tree order.
func (r *DispatchRoute) Match(lset model.LabelSet) []*DispatchRoute {
	if r == nil || !r.Matchers.Matches(lset) {
		return nil
	}

	var matched []*DispatchRoute
	for _, child := range r.Routes {
		childMatches := child.Match(lset)
		matched = append(matched, childMatches...)
		if len(childMatches) > 0 && !child.Continue {
			break
		}
	}
	if len(matched) == 0 {
		matched = append(matched, r)
	}
	return matched
}

// Walk traverses the route tree depth-first.
func (r *DispatchRoute) Walk(visit func(*DispatchRoute)) {
	if r == nil {
		return
	}
	visit(r)
	for _, c := range r.Routes {
		c.Walk(visit)
	}
}

// Key returns a deterministic string identifying this route path (matches upstream Format: "{m1,m2}").
func (r *DispatchRoute) Key() string {
	if r == nil {
		return "{}"
	}
	if r.parent == nil {
		return r.Matchers.String()
	}
	return fmt.Sprintf("%s/%s", r.parent.Key(), r.Matchers.String())
}

// ID returns a unique route identifier (matches upstream Route.ID() when parent is nil).
func (r *DispatchRoute) ID() string {
	if r == nil {
		return "{}"
	}
	if r.parent == nil {
		return r.Matchers.String()
	}
	return fmt.Sprintf("%s/%s[%d]", r.parent.ID(), r.Matchers.String(), r.idx)
}
