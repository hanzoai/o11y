package alertmanagertypes

import (
	"github.com/prometheus/common/model"
	"hanzo.ai/o11y/pkg/alerting"
)

func NewRouteFromRouteConfig(route *alerting.Route, cfg RouteConfig) (*alerting.Route, error) {
	if route == nil {
		route = &alerting.Route{
			Receiver:       DefaultReceiverName,
			GroupByStr:     cfg.GroupByStr,
			GroupInterval:  (*model.Duration)(&cfg.GroupInterval),
			GroupWait:      (*model.Duration)(&cfg.GroupWait),
			RepeatInterval: (*model.Duration)(&cfg.RepeatInterval),
		}
	} else {
		// Reset parsed GroupBy state before UnmarshalYAML appends GroupByStr again.
		route.GroupBy = nil
		route.GroupByAll = false
		route.GroupByStr = cfg.GroupByStr
		route.GroupInterval = (*model.Duration)(&cfg.GroupInterval)
		route.GroupWait = (*model.Duration)(&cfg.GroupWait)
		route.RepeatInterval = (*model.Duration)(&cfg.RepeatInterval)
	}

	if err := route.UnmarshalYAML(func(i interface{}) error { return nil }); err != nil {
		return nil, err
	}

	return route, nil
}

func NewRouteFromReceiver(receiver *Receiver) (*alerting.Route, error) {
	route := &alerting.Route{Receiver: receiver.Name, Continue: true, Matchers: alerting.Matchers{noRuleIDMatcher}}
	if err := route.UnmarshalYAML(func(i interface{}) error { return nil }); err != nil {
		return nil, err
	}

	return route, nil
}
