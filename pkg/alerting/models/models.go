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

package models

import "github.com/go-openapi/strfmt"

// LabelSet is the JSON wire representation of alert labels/annotations.
type LabelSet map[string]string

// Alert is the base wire alert embedded in PostableAlert and GettableAlert.
type Alert struct {
	GeneratorURL strfmt.URI `json:"generatorURL,omitempty"`
	Labels       LabelSet   `json:"labels"`
}

// PostableAlert is the Alertmanager v2 POST /alerts payload item.
type PostableAlert struct {
	Alert
	Annotations LabelSet        `json:"annotations,omitempty"`
	EndsAt      strfmt.DateTime `json:"endsAt,omitempty"`
	StartsAt    strfmt.DateTime `json:"startsAt,omitempty"`
}

// PostableAlerts is a slice of PostableAlert.
type PostableAlerts []*PostableAlert

// Receiver is the Alertmanager v2 wire receiver reference.
type Receiver struct {
	Name *string `json:"name"`
}

// AlertStatus is the Alertmanager v2 wire status object.
type AlertStatus struct {
	InhibitedBy []string `json:"inhibitedBy"`
	MutedBy     []string `json:"mutedBy"`
	SilencedBy  []string `json:"silencedBy"`
	State       *string  `json:"state"`
}

// GettableAlert is the Alertmanager v2 GET /alerts response item.
type GettableAlert struct {
	Alert
	Annotations LabelSet         `json:"annotations"`
	EndsAt      *strfmt.DateTime `json:"endsAt"`
	Fingerprint *string          `json:"fingerprint"`
	Receivers   []*Receiver      `json:"receivers"`
	StartsAt    *strfmt.DateTime `json:"startsAt"`
	Status      *AlertStatus     `json:"status"`
	UpdatedAt   *strfmt.DateTime `json:"updatedAt"`
}

// GettableAlerts is a slice of GettableAlert.
type GettableAlerts []*GettableAlert
