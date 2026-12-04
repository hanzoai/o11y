<p align="center"><img src=".github/hero.svg" alt="o11y" width="880"></p>

# o11y

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/o11y&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/o11y&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/o11y&ref=main&action=deploy)

Metrics, traces and logs for the Hanzo platform, in one place. OpenTelemetry on the wire,
[Hanzo Datastore](https://github.com/hanzoai/datastore) — an OLAP column store — on disk.

[![License](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

## Run it

```bash
cd deploy/docker
docker compose up -d
```

Open <http://localhost:8080>. `deploy/install.sh` does the same thing with a few more
checks, and `deploy/docker/docker-compose.ha.yaml` is the multi-replica variant.

## Send it data

The collector listens for OTLP on `4317` (gRPC) and `4318` (HTTP). Point any
OpenTelemetry SDK or the OTel Collector at it:

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
export OTEL_EXPORTER_OTLP_PROTOCOL=http/json
export OTEL_SERVICE_NAME=hanzo-cloud
export OTEL_RESOURCE_ATTRIBUTES=deployment.environment=local
export OTEL_EXPORTER_OTLP_HEADERS="X-Org-Id=<org-id>"
```

Run the OTLP ingest and query round-trip smoke check against a running stack (or `--self-test` in isolation):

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

## Docs

- [`deploy/README.md`](deploy/README.md) — every deployment path in detail
- [`docs/`](docs/) — configuration, contributing notes, the OTel demo walkthrough
- [`LLM.md`](LLM.md) — architecture and the conventions that apply in this repo
- [`CONTRIBUTING.md`](CONTRIBUTING.md)

## Lineage

Forked from [SigNoz](https://github.com/SigNoz/signoz) (MIT Expat, copyright
2020–present SigNoz Inc.), synced to upstream `main` at commit `3e6339019`. The import
history was squashed, so the root commit here is a Hanzo branding commit rather than
upstream's history. See [`NOTICE`](NOTICE).

## License

MIT — see [LICENSE](LICENSE).
