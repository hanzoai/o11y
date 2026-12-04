package client

import "hanzo.ai/o11y/pkg/valuer"

var (
	ContentTypeText = ContentType{valuer.NewString("text/plain")}
	ContentTypeHTML = ContentType{valuer.NewString("text/html")}
)

type ContentType struct{ valuer.String }
