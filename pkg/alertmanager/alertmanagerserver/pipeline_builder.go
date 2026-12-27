// Copyright (c) 2026 O11y, Inc.
// Copyright 2015 Prometheus Team
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alertmanagerserver

import (
	"time"

	"hanzo.ai/o11y/pkg/alerting"
)

// pipelineBuilder constructs the notification stage pipeline for each receiver,
// injecting the maintenance mute stage immediately before receiver dispatch.
//
// Pipeline order:
// [first (HA gate)] -> Inhibit -> TimeActive -> TimeMute -> Silence -> Maintenance -> Receiver.
type pipelineBuilder struct{}

func newPipelineBuilder() *pipelineBuilder {
	return &pipelineBuilder{}
}

func (pb *pipelineBuilder) New(
	receivers map[string][]alerting.Integration,
	wait func() time.Duration,
	inhibitor *alerting.Inhibitor,
	silencer *alerting.Silencer,
	intervener *alerting.Intervener,
	marker alerting.GroupMarker,
	muter *MaintenanceMuter,
	notificationLog alerting.NotificationLog,
	first alerting.Stage,
) alerting.RoutingStage {
	rs := make(alerting.RoutingStage, len(receivers))

	is := alerting.NewMuteStage(inhibitor)
	tas := alerting.NewTimeActiveStage(intervener, marker)
	tms := alerting.NewTimeMuteStage(intervener, marker)
	ss := alerting.NewMuteStage(silencer)
	mms := alerting.NewMuteStage(muter)

	for name := range receivers {
		stages := alerting.MultiStage{is, tas, tms, ss, mms}
		if first != nil {
			stages = append(alerting.MultiStage{first}, stages...)
		}
		stages = append(stages, createReceiverStage(name, receivers[name], wait, notificationLog))
		rs[name] = stages
	}

	return rs
}

func createReceiverStage(
	name string,
	integrations []alerting.Integration,
	wait func() time.Duration,
	notificationLog alerting.NotificationLog,
) alerting.Stage {
	var fs alerting.FanoutStage
	for i := range integrations {
		recv := &alerting.ReceiverKey{
			GroupName:   name,
			Integration: integrations[i].Name(),
			Idx:         uint32(integrations[i].Index()),
		}
		var s alerting.MultiStage
		s = append(s, alerting.NewWaitStage(wait))
		s = append(s, alerting.NewDedupStage(&integrations[i], notificationLog, recv))
		s = append(s, alerting.NewRetryStage(integrations[i], name))
		s = append(s, alerting.NewSetNotifiesStage(notificationLog, recv))
		fs = append(fs, s)
	}
	return fs
}
