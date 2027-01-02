package telemetrystorehook

import (
	"context"
	"testing"

	"hanzo.ai/o11y/pkg/telemetrystore"
)

// An insert's own settings, its deduplication token among them, must reach the
// datastore: the hook leaves its context alone.
func TestSettingsLeaveInsertsAlone(t *testing.T) {
	h := &provider{}
	ctx := context.Background()
	if got := h.BeforeQuery(ctx, telemetrystore.NewQueryEvent("INSERT INTO event.series (env) VALUES (?)", nil)); got != ctx {
		t.Fatal("an insert's context was replaced")
	}
	if got := h.BeforeQuery(ctx, telemetrystore.NewQueryEvent("SELECT 1", nil)); got == ctx {
		t.Fatal("a read got no settings")
	}
}
