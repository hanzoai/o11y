import crypto from 'node:crypto'
import http from 'node:http'
import { fileURLToPath } from 'node:url'

export function randomHex(byteLength) {
  return crypto.randomBytes(byteLength).toString('hex')
}

export function nowUnixNano() {
  return (BigInt(Date.now()) * 1000000n).toString()
}

export function buildTracePayload(serviceName, traceId, spanId, nowNano = nowUnixNano()) {
  const endNano = (BigInt(nowNano) + 12000000n).toString()
  return {
    resourceSpans: [
      {
        resource: {
          attributes: [
            { key: 'service.name', value: { stringValue: serviceName } },
            { key: 'telemetry.sdk.language', value: { stringValue: 'nodejs' } },
          ],
        },
        scopeSpans: [
          {
            scope: { name: 'hanzo.o11y.smoke', version: '1.0.0' },
            spans: [
              {
                traceId,
                spanId,
                name: 'otlp.smoke.roundtrip',
                kind: 2,
                startTimeUnixNano: nowNano,
                endTimeUnixNano: endNano,
                attributes: [
                  { key: 'http.method', value: { stringValue: 'POST' } },
                  { key: 'hanzo.smoke', value: { boolValue: true } },
                ],
                status: { code: 1 },
              },
            ],
          },
        ],
      },
    ],
  }
}

export function buildMetricPayload(
  serviceName,
  metricName = 'hanzo.o11y.smoke.counter',
  value = 1,
  nowNano = nowUnixNano(),
) {
  return {
    resourceMetrics: [
      {
        resource: {
          attributes: [
            { key: 'service.name', value: { stringValue: serviceName } },
          ],
        },
        scopeMetrics: [
          {
            scope: { name: 'hanzo.o11y.smoke', version: '1.0.0' },
            metrics: [
              {
                name: metricName,
                description: 'OTLP ingest smoke test counter',
                unit: '1',
                sum: {
                  aggregationTemporality: 2,
                  isMonotonic: true,
                  dataPoints: [
                    {
                      asInt: String(value),
                      startTimeUnixNano: nowNano,
                      timeUnixNano: nowNano,
                      attributes: [
                        { key: 'smoke.kind', value: { stringValue: 'ingest' } },
                      ],
                    },
                  ],
                },
              },
            ],
          },
        ],
      },
    ],
  }
}

export function buildLogPayload(
  serviceName,
  traceId,
  body = 'hanzo o11y OTLP ingest smoke log',
  nowNano = nowUnixNano(),
) {
  return {
    resourceLogs: [
      {
        resource: {
          attributes: [
            { key: 'service.name', value: { stringValue: serviceName } },
          ],
        },
        scopeLogs: [
          {
            scope: { name: 'hanzo.o11y.smoke', version: '1.0.0' },
            logRecords: [
              {
                timeUnixNano: nowNano,
                severityNumber: 9,
                severityText: 'INFO',
                body: { stringValue: body },
                traceId,
                attributes: [
                  { key: 'smoke.check', value: { boolValue: true } },
                ],
              },
            ],
          },
        ],
      },
    ],
  }
}

function buildHeaders({ token, orgId, contentType }) {
  const headers = {}
  if (contentType) headers['content-type'] = contentType
  if (token) headers.authorization = `Bearer ${token}`
  if (orgId) headers['x-org-id'] = orgId
  return headers
}

async function postOtlp(baseUrl, path, payload, options) {
  const target = `${baseUrl.replace(/\/+$/, '')}${path}`
  const res = await fetch(target, {
    method: 'POST',
    headers: buildHeaders({
      token: options.token,
      orgId: options.orgId,
      contentType: 'application/json',
    }),
    body: JSON.stringify(payload),
    signal: AbortSignal.timeout(options.timeoutMs ?? 10000),
  })
  if (!res.ok) {
    const text = await res.text().catch(() => '')
    throw new Error(`OTLP POST ${target} failed (${res.status}): ${text}`)
  }
  return res.status
}

async function queryEndpoint(queryUrl, path, options) {
  const target = `${queryUrl.replace(/\/+$/, '')}${path}`
  const res = await fetch(target, {
    method: 'GET',
    headers: buildHeaders({ token: options.token, orgId: options.orgId }),
    signal: AbortSignal.timeout(options.timeoutMs ?? 10000),
  })
  const text = await res.text().catch(() => '')
  if (!res.ok) {
    throw new Error(`Query GET ${target} failed (${res.status}): ${text}`)
  }
  try {
    return JSON.parse(text)
  } catch {
    return text
  }
}

export async function runSmoke(rawOptions = {}) {
  const options = {
    otlpEndpoint: rawOptions.otlpEndpoint || process.env.OTEL_EXPORTER_OTLP_ENDPOINT || 'http://127.0.0.1:4318',
    queryUrl: rawOptions.queryUrl || process.env.O11Y_QUERY_URL || 'http://127.0.0.1:8080',
    serviceName: rawOptions.serviceName || process.env.OTEL_SERVICE_NAME || 'hanzo-cloud',
    orgId: rawOptions.orgId ?? process.env.HANZO_ORG_ID ?? '',
    token: rawOptions.token ?? process.env.HANZO_TOKEN ?? '',
    verifyQuery: rawOptions.verifyQuery ?? true,
    timeoutMs: rawOptions.timeoutMs ?? 10000,
  }

  const traceId = randomHex(16)
  const spanId = randomHex(8)
  const metricName = 'hanzo.o11y.smoke.counter'

  const tracePayload = buildTracePayload(options.serviceName, traceId, spanId)
  const metricPayload = buildMetricPayload(options.serviceName, metricName, 1)
  const logPayload = buildLogPayload(options.serviceName, traceId)

  const tracesStatus = await postOtlp(options.otlpEndpoint, '/v1/traces', tracePayload, options)
  const metricsStatus = await postOtlp(options.otlpEndpoint, '/v1/metrics', metricPayload, options)
  const logsStatus = await postOtlp(options.otlpEndpoint, '/v1/logs', logPayload, options)

  let health = null
  let traceQuery = null
  if (options.verifyQuery && options.queryUrl) {
    try {
      health = await queryEndpoint(options.queryUrl, '/v1/o11y/v1/health', options)
    } catch {
      health = await queryEndpoint(options.queryUrl, '/api/v1/health', options)
    }
    traceQuery = await queryEndpoint(options.queryUrl, `/v1/o11y/traces/${traceId}`, options)
  }

  return {
    serviceName: options.serviceName,
    traceId,
    spanId,
    metricName,
    ingest: { tracesStatus, metricsStatus, logsStatus },
    health,
    traceQuery,
  }
}

export async function runSelfTest() {
  const received = {
    traces: [],
    metrics: [],
    logs: [],
    queryHeaders: [],
  }

  const readJsonBody = (req) =>
    new Promise((resolve, reject) => {
      const chunks = []
      req.on('data', (c) => chunks.push(c))
      req.on('end', () => {
        try {
          resolve(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}'))
        } catch (err) {
          reject(err)
        }
      })
      req.on('error', reject)
    })

  const collectorServer = http.createServer(async (req, res) => {
    try {
      const body = await readJsonBody(req)
      if (req.method === 'POST' && req.url === '/v1/traces') {
        received.traces.push(body)
        res.writeHead(200, { 'content-type': 'application/json' })
        res.end('{}')
        return
      }
      if (req.method === 'POST' && req.url === '/v1/metrics') {
        received.metrics.push(body)
        res.writeHead(200, { 'content-type': 'application/json' })
        res.end('{}')
        return
      }
      if (req.method === 'POST' && req.url === '/v1/logs') {
        received.logs.push(body)
        res.writeHead(200, { 'content-type': 'application/json' })
        res.end('{}')
        return
      }
      res.writeHead(404)
      res.end()
    } catch {
      res.writeHead(400)
      res.end()
    }
  })

  const queryServer = http.createServer((req, res) => {
    received.queryHeaders.push({
      url: req.url,
      authorization: req.headers.authorization,
      orgId: req.headers['x-org-id'],
    })
    if (req.method === 'GET' && (req.url === '/v1/o11y/v1/health' || req.url === '/api/v1/health')) {
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ status: 'ok' }))
      return
    }
    if (req.method === 'GET' && req.url?.startsWith('/v1/o11y/traces/')) {
      const traceId = req.url.slice('/v1/o11y/traces/'.length)
      const matchingSpans = received.traces.flatMap((t) =>
        (t.resourceSpans ?? []).flatMap((rs) =>
          (rs.scopeSpans ?? []).flatMap((ss) => (ss.spans ?? []).filter((s) => s.traceId === traceId)),
        ),
      )
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ traceId, spans: matchingSpans }))
      return
    }
    res.writeHead(404)
    res.end()
  })

  await new Promise((resolve) => collectorServer.listen(0, '127.0.0.1', resolve))
  await new Promise((resolve) => queryServer.listen(0, '127.0.0.1', resolve))

  try {
    const collectorPort = collectorServer.address().port
    const queryPort = queryServer.address().port
    const result = await runSmoke({
      otlpEndpoint: `http://127.0.0.1:${collectorPort}`,
      queryUrl: `http://127.0.0.1:${queryPort}`,
      serviceName: 'hanzo-cloud',
      orgId: 'org-smoke',
      token: 'smoke-token',
    })
    if (!result.traceQuery?.spans?.length) {
      throw new Error('Self-test round-trip did not return matching ingested span')
    }
    return { result, received }
  } finally {
    await new Promise((resolve) => collectorServer.close(resolve))
    await new Promise((resolve) => queryServer.close(resolve))
  }
}

function parseArgs(argv) {
  const args = {}
  for (let i = 0; i < argv.length; i += 1) {
    const cur = argv[i]
    if (cur === '--self-test') args.selfTest = true
    else if (cur === '--no-query') args.verifyQuery = false
    else if (cur === '--otlp-endpoint') args.otlpEndpoint = argv[++i]
    else if (cur === '--query-url') args.queryUrl = argv[++i]
    else if (cur === '--service') args.serviceName = argv[++i]
    else if (cur === '--org-id') args.orgId = argv[++i]
    else if (cur === '--token') args.token = argv[++i]
  }
  return args
}

const isMain = process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]
if (isMain) {
  const args = parseArgs(process.argv.slice(2))
  const run = args.selfTest ? runSelfTest() : runSmoke(args)
  run
    .then((output) => {
      console.log(JSON.stringify(output, null, 2))
    })
    .catch((err) => {
      console.error(err instanceof Error ? err.message : String(err))
      process.exit(1)
    })
}
