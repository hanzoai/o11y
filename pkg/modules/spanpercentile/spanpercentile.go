package spanpercentile

import (
	"context"
	"net/http"

	"hanzo.ai/o11y/pkg/types/spanpercentiletypes"
	"hanzo.ai/o11y/pkg/valuer"
)

type Module interface {
	GetSpanPercentile(ctx context.Context, orgID valuer.UUID, req *spanpercentiletypes.SpanPercentileRequest) (*spanpercentiletypes.SpanPercentileResponse, error)
}

type Handler interface {
	GetSpanPercentileDetails(http.ResponseWriter, *http.Request)
}
