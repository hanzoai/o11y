package user

import "hanzo.ai/o11y/pkg/factory"

type Service interface {
	factory.ServiceWithHealthy
}
