//go:build logwire

package zaplogreceiver_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	"zap-proto.io/zip"
)

// Run with the matching ZIP module. Exercise a real HTTP request through
// ZIP's shutdown flush into a typed-only ZAP receiver.
func TestZIPLogWire(t *testing.T) {
	ca, cert, key := generatePKI(t)
	server, err := zappqtls.LoadServerConfig(cert, key, ca)
	if err != nil {
		t.Fatal(err)
	}
	client, err := zappqtls.LoadClientConfig(ca, cert, key, "o11y-ingest.hanzo.svc.cluster.local")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"unix", "tcp", "env", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("O11Y_SPANS_ADDR", "")
			t.Setenv("O11Y_METRICS_ADDR", "")
			t.Setenv("O11Y_LOGS_BINARY", "")
			addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
			if mode == "unix" {
				addr = t.TempDir() + "/logs.sock"
			}
			got := make(chan *zaplogreceiver.LogBatch, 2)
			r, err := zaplogreceiver.New(zaplogreceiver.Config{Listen: addr, TLS: server, RequirePurePQ: true, BinaryOnly: mode != "legacy", OnBatch: func(_ context.Context, b *zaplogreceiver.LogBatch) error { got <- b; return nil }})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Stop()
			cfg := zip.Telemetry{Logs: addr, TLS: client, BinaryLogs: mode != "legacy"}
			if mode == "env" {
				t.Setenv("HANZO_ZAP_TLS_CERT", cert)
				t.Setenv("HANZO_ZAP_TLS_KEY", key)
				t.Setenv("HANZO_ZAP_TLS_CA", ca)
				t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", client.ServerName)
				t.Setenv("O11Y_LOGS_BINARY", "true")
				t.Setenv("O11Y_LOGS_ADDR", addr)
				cfg = zip.Telemetry{}
			}
			app := zip.New(zip.Config{AppName: "log-test", DisableStartupMessage: true, Telemetry: cfg})
			app.Raw("GET", "/wire", func(c *zip.Ctx) error { return c.String(500, "fixture") })
			h, err := zip.Serve(app, fmt.Sprintf("http://127.0.0.1:%d", freePort(t)))
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			resp, err := app.Test(httptest.NewRequest("GET", "/wire", nil))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if err := app.Shutdown(); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-got:
				if b.AppName != "log-test" || len(b.Records) != 1 {
					t.Fatalf("bad batch %+v", b)
				}
				x := b.Records[0]
				if x.Body != "request" || x.Severity != 17 || x.SeverityText != "error" || x.Attributes["url.path"] != "/wire" || fmt.Sprint(x.Attributes["http.response.status_code"]) != "500" || len(x.TraceID) != 32 || len(x.SpanID) != 16 || x.TimeUnixNs <= 0 {
					t.Fatalf("bad record %+v", x)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("missing log batch")
			}
		})
	}
}
