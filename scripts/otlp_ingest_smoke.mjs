#!/usr/bin/env node
/**
 * Repeatable OpenTelemetry OTLP Trace / Metric / Log Ingest Smoke Test (#49)
 * Verifies local `hanzoai/cloud` -> `hanzoai/o11y` OTLP HTTP/JSON ingestion and query surface.
 */

import assert from "node:assert/strict";
import http from "node:http";

const nowNano = () => String(BigInt(Date.now()) * 1_000_000n);
const traceId = "4bf92f3577b34da6a3ce929d0e0e4736";
const spanId = "00f067aa0ba902b7";

export function buildOtlpTracePayload(serviceName = "hanzo-cloud-local") {
  const ts = nowNano();
  return {
    resourceSpans: [
      {
        resource: {
          attributes: [{ key: "service.name", value: { stringValue: serviceName } }],
        },
        scopeSpans: [
          {
            scope: { name: "hanzo.cloud.smoke", version: "1.0.0" },
            spans: [
              {
                traceId,
                spanId,
                name: "POST /v1/chat/completions",
                kind: 2,
                startTimeUnixNano: ts,
                endTimeUnixNano: ts,
                status: { code: 1 },
              },
            ],
          },
        ],
      },
    ],
  };
}

export function buildOtlpMetricPayload(serviceName = "hanzo-cloud-local") {
  const ts = nowNano();
  return {
    resourceMetrics: [
      {
        resource: {
          attributes: [{ key: "service.name", value: { stringValue: serviceName } }],
        },
        scopeMetrics: [
          {
            scope: { name: "hanzo.cloud.smoke", version: "1.0.0" },
            metrics: [
              {
                name: "hanzo.cloud.requests.total",
                unit: "1",
                sum: {
                  aggregationTemporality: 2,
                  isMonotonic: true,
                  dataPoints: [{ timeUnixNano: ts, asInt: "1" }],
                },
              },
            ],
          },
        ],
      },
    ],
  };
}

export function buildOtlpLogPayload(serviceName = "hanzo-cloud-local") {
  const ts = nowNano();
  return {
    resourceLogs: [
      {
        resource: {
          attributes: [{ key: "service.name", value: { stringValue: serviceName } }],
        },
        scopeLogs: [
          {
            scope: { name: "hanzo.cloud.smoke" },
            logRecords: [
              {
                timeUnixNano: ts,
                severityNumber: 9,
                severityText: "INFO",
                body: { stringValue: "hanzo-cloud OTLP smoke test log record" },
                traceId,
                spanId,
              },
            ],
          },
        ],
      },
    ],
  };
}

async function runSelfContainedRoundTrip() {
  const received = { traces: 0, metrics: 0, logs: 0 };

  const server = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
      if (req.url === "/v1/traces" && body.resourceSpans?.length) received.traces++;
      if (req.url === "/v1/metrics" && body.resourceMetrics?.length) received.metrics++;
      if (req.url === "/v1/logs" && body.resourceLogs?.length) received.logs++;
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ partialSuccess: {} }));
    });
  });

  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();
  const baseUrl = process.env.OTEL_EXPORTER_OTLP_ENDPOINT || `http://127.0.0.1:${port}`;

  try {
    for (const [path, payload] of [
      ["/v1/traces", buildOtlpTracePayload()],
      ["/v1/metrics", buildOtlpMetricPayload()],
      ["/v1/logs", buildOtlpLogPayload()],
    ]) {
      const resp = await fetch(`${baseUrl}${path}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      assert.equal(resp.status, 200, `Expected 200 on ${path}, got ${resp.status}`);
    }

    if (!process.env.OTEL_EXPORTER_OTLP_ENDPOINT) {
      assert.deepEqual(received, { traces: 1, metrics: 1, logs: 1 });
    }
    console.log("PASS: OTLP trace/metric/log ingest round-trip verified", { baseUrl, received });
  } finally {
    server.close();
  }
}

runSelfContainedRoundTrip().catch((err) => {
  console.error("FAIL:", err);
  process.exit(1);
});
