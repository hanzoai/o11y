<p align="center"><img src=".github/hero.svg" alt="o11y" width="880"></p>

# o11y

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/o11y&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/o11y&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/o11y&ref=main&action=deploy)

Metrics, traces and logs for the Hanzo platform, in one place. OpenTelemetry and native
Pure-PQ binary ZAP on the wire, [Hanzo Datastore](https://github.com/hanzoai/datastore)
(`datastore.zt`) — an OLAP column store — on disk.

[hanzo.ai/o11y](https://hanzo.ai/o11y) · [docs.hanzo.ai/docs/o11y](https://docs.hanzo.ai/docs/o11y) · [platform.hanzo.ai](https://platform.hanzo.ai)

[![License](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

## Run it

```bash
cd deploy/docker
docker compose up -d
```

Open <http://localhost:8080>. `deploy/install.sh` does the same thing with a few more
checks, and `deploy/docker/docker-compose.ha.yaml` is the multi-replica variant.

## Send it data

In production over the `.zt` Zero-Trust fabric, telemetry flows over Pure-PQ mTLS 1.3
(`MLKEM1024` + `ML-DSA-65`, CA `/etc/hanzo/pki/ca.crt`) via native binary ZAP
(`zap+pq://o11y.zt:9655`) or OTLP HTTPS (`https://o11y.zt:4318`), writing into
Hanzo Datastore (`datastore.zt`):

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=https://o11y.zt:4318
export OTEL_EXPORTER_OTLP_CERTIFICATE=/etc/hanzo/pki/ca.crt
export OTEL_EXPORTER_OTLP_PROTOCOL=http/json
export OTEL_SERVICE_NAME=hanzo-cloud
export OTEL_RESOURCE_ATTRIBUTES=deployment.environment=production
export OTEL_EXPORTER_OTLP_HEADERS="X-Org-Id=<org-id>"
```

For local development, the collector also listens for OTLP on `localhost:4318` (HTTP)
and `localhost:4317`. Run the OTLP ingest and query round-trip smoke check against a
running stack (or `--self-test` in isolation):

```bash
node scripts/otlp-smoke.mjs --otlp-endpoint http://localhost:4318 --query-url http://localhost:8080
node scripts/otlp-smoke.mjs --self-test
```

Traces, metrics and logs land in Datastore and show up under APM, Logs, Traces, Metrics
and Exceptions in the UI. Dashboards and alerting are built on the same queries.

## What it is for

Every Hanzo service emits here. It is multi-tenant by design: queries scope by org from
the `X-Org-Id` claim in the JWT, on every panel. It sits behind `gateway` like the other
Hanzo subsystems, and mounts under the unified cloud binary per HIP-0106.

```
   instrumented app  ->  OTLP  ->  o11y collector
                                       |
                                 Hanzo Datastore
                                       |
                             APM | logs | traces | metrics
                                       |
                          queries scoped by X-Org-Id from JWT
                                       |
                          dashboards | alerting | exceptions
```

## Docs & Links

- [hanzo.ai/o11y](https://hanzo.ai/o11y) — Hanzo Observability product page
- [docs.hanzo.ai/docs/o11y](https://docs.hanzo.ai/docs/o11y) — Hanzo Observability documentation
- [platform.hanzo.ai](https://platform.hanzo.ai) — Hanzo Platform console
- [`deploy/README.md`](deploy/README.md) — every deployment path in detail
- [`docs/`](docs/) — configuration, contributing notes, the OTel demo walkthrough
- [`LLM.md`](LLM.md) — architecture and the conventions that apply in this repo
- [`CONTRIBUTING.md`](CONTRIBUTING.md)

## License

MIT — see [LICENSE](LICENSE) and [NOTICE](NOTICE) for full license terms and third-party
copyright notices.
