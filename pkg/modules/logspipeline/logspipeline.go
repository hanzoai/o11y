package logspipeline

import "hanzo.ai/o11y/pkg/statsreporter"

type Module interface {
	statsreporter.StatsCollector
}
