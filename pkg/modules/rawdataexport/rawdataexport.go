package rawdataexport

import (
	"context"
	"net/http"

	qbtypes "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/valuer"
)

type Module interface {
	ExportRawData(ctx context.Context, orgID valuer.UUID, rangeRequest *qbtypes.QueryRangeRequest, doneChan chan any) (chan *qbtypes.RawRow, chan error)
}

type Handler interface {
	ExportRawData(http.ResponseWriter, *http.Request)
}
