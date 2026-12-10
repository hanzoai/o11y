import assert from 'node:assert/strict'
import http from 'node:http'
import { describe, it } from 'node:test'
import {
  buildLogPayload,
  buildMetricPayload,
  buildTracePayload,
  runSelfTest,
  runSmoke,
} from './otlp-smoke.mjs'

describe('otlp-smoke', () => {
  it('builds valid OTLP trace, metric, and log payloads', () => {
    const traceId = '0123456789abcdef0123456789abcdef'
    const spanId = '0123456789abcdef'

    const trace = buildTracePayload('hanzo-cloud', traceId, spanId, '1700000000000000000')
    assert.equal(trace.resourceSpans[0].scopeSpans[0].spans[0].traceId, traceId)
    assert.equal(trace.resourceSpans[0].scopeSpans[0].spans[0].spanId, spanId)

    const metric = buildMetricPayload('hanzo-cloud', 'smoke.counter', 42, '1700000000000000000')
    assert.equal(metric.resourceMetrics[0].scopeMetrics[0].metrics[0].name, 'smoke.counter')
    assert.equal(
      metric.resourceMetrics[0].scopeMetrics[0].metrics[0].sum.dataPoints[0].asInt,
      '42',
    )

    const log = buildLogPayload('hanzo-cloud', traceId, 'hello o11y', '1700000000000000000')
    assert.equal(log.resourceLogs[0].scopeLogs[0].logRecords[0].traceId, traceId)
    assert.equal(log.resourceLogs[0].scopeLogs[0].logRecords[0].body.stringValue, 'hello o11y')
  })

  it('completes full trace, metric, and log round-trip with org and auth headers', async () => {
    const { result, received } = await runSelfTest()

    assert.equal(result.serviceName, 'hanzo-cloud')
    assert.equal(result.ingest.tracesStatus, 200)
    assert.equal(result.ingest.metricsStatus, 200)
    assert.equal(result.ingest.logsStatus, 200)
    assert.equal(result.health.status, 'ok')
    assert.equal(result.traceQuery.traceId, result.traceId)
    assert.equal(result.traceQuery.spans.length, 1)
    assert.equal(received.traces.length, 1)
    assert.equal(received.metrics.length, 1)
    assert.equal(received.logs.length, 1)
    assert.equal(received.queryHeaders[0].authorization, 'Bearer smoke-token')
    assert.equal(received.queryHeaders[0].orgId, 'org-smoke')
  })

  it('fails cleanly when collector returns HTTP 500 or endpoint is unreachable', async () => {
    const failingServer = http.createServer((_req, res) => {
      res.writeHead(500)
      res.end('collector error')
    })
    await new Promise((resolve) => failingServer.listen(0, '127.0.0.1', resolve))
    const failingPort = failingServer.address().port

    try {
      await assert.rejects(
        () =>
          runSmoke({
            otlpEndpoint: `http://127.0.0.1:${failingPort}`,
            verifyQuery: false,
          }),
        /OTLP POST .*\/v1\/traces failed \(500\)/,
      )
    } finally {
      await new Promise((resolve) => failingServer.close(resolve))
    }

    await assert.rejects(
      () =>
        runSmoke({
          otlpEndpoint: `http://127.0.0.1:${failingPort}`,
          verifyQuery: false,
          timeoutMs: 1000,
        }),
    )
  })
})
