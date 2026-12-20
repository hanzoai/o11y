package telemetrystoretest

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"hanzo.ai/o11y/pkg/telemetrystore"
)

func TestNew(t *testing.T) {
	provider := New(telemetrystore.Config{Provider: "datastore"}, sqlmock.QueryMatcherRegexp)
	assert.NotNil(t, provider)
	assert.NotNil(t, provider.Mock())
	assert.NotNil(t, provider.Datastore())
}
