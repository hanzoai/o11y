package factorytest

import (
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
)

func NewSettings() factory.ProviderSettings {
	return instrumentationtest.New().ToProviderSettings()
}
