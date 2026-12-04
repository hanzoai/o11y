package meterreporter

import (
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
)

var (
	ErrCodeInvalidInput = errors.MustNewCode("meterreporter_invalid_input")
)

type Reporter interface {
	factory.ServiceWithHealthy
}
