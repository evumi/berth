# Log drains (OTLP)

A log drain sends your services' logs to an OpenTelemetry-compatible backend as they happen.
Drains belong to an organization: **Settings → Log drains**. Owners create, edit, test and
delete them; members can see them and their delivery status. The API is in
[API: Log drains](API.md#log-drains).

What is sent:

- Runtime output (stdout and stderr) of every service in the organization, or only of the
  projects you select.
- Optionally, deployment logs (build output, image pull and start-up output).
- Only redacted text: the values of your private variables are replaced with `***` on the node
  before a line ever reaches the panel, so a drain receives exactly what the log viewer shows.

Each record keeps the line's original timestamp and carries resource attributes you can filter
on: `service.name`, `service.instance.id`, `berth.org`, `berth.project`,
`berth.project.name`, `berth.environment`, `berth.environment.name`, `berth.service`,
`berth.deployment`, `berth.instance`, `berth.node`, plus `berth.log.source` (`runtime`,
`build`, or `berth` for Berth's own "lines were dropped" notices) and `log.iostream` on the
record. Text that is not valid UTF-8 is sent with U+FFFD in place of the bad bytes. The severity is read from JSON (`"level": "warn"`,
pino numbers), logfmt (`level=error`) or a level word at the start of the line; other lines
are INFO on stdout and ERROR on stderr.

## Requirements

- The endpoint must be `https://` and reachable on the public internet. Private, loopback,
  link-local (cloud metadata), CGNAT/mesh and the panel's own addresses are refused, when you
  save and again on every connection.
- Put credentials in **headers**, never in the URL. Header values are encrypted and never shown
  again; the page shows only their last characters. If you change the endpoint's host, port or
  protocol, enter the header values again. Members see the endpoint without its query string;
  only owners see the full URL.
- OTLP/HTTP: give the full logs URL (usually ending in `/v1/logs`). A URL without a path gets
  `/v1/logs` added. OTLP/gRPC: give `https://host:port` without a path.

Use **Send test log** after saving: it sends one record right away and shows the result
(`auth` usually means a wrong or missing header, `blocked` an address that is not public).
Each drain can be tested up to 10 times a minute.

## Example: your own OpenTelemetry Collector

Run a collector with a public HTTPS address (for example behind a TLS-terminating proxy) and an
OTLP receiver. Protect it with a bearer token:

```yaml
extensions:
  bearertokenauth:
    token: "${env:BERTH_DRAIN_TOKEN}"

receivers:
  otlp:
    protocols:
      http:
        endpoint: 0.0.0.0:4318
        auth:
          authenticator: bearertokenauth
      grpc:
        endpoint: 0.0.0.0:4317
        auth:
          authenticator: bearertokenauth

exporters:
  debug: {}

service:
  extensions: [bearertokenauth]
  pipelines:
    logs:
      receivers: [otlp]
      exporters: [debug]
```

Drain settings:

| Field | Value |
|---|---|
| Protocol | OTLP/HTTP |
| Endpoint | `https://otel.example.com/v1/logs` |
| Header | `Authorization` = `Bearer <BERTH_DRAIN_TOKEN>` |

For OTLP/gRPC use protocol OTLP/gRPC and endpoint `https://otel.example.com:4317` with the same
header.

## Example: Grafana Cloud

In Grafana Cloud open **Connections → OpenTelemetry (OTLP)** for your stack. It shows the OTLP
endpoint, an instance ID and lets you create an API token with the `logs:write` scope.

| Field | Value |
|---|---|
| Protocol | OTLP/HTTP |
| Endpoint | `https://otlp-gateway-<region>.grafana.net/otlp/v1/logs` |
| Header | `Authorization` = `Basic <base64 of "<instance id>:<token>">` |

Create the header value with `printf '%s:%s' '<instance id>' '<token>' | base64 -w0`. Logs
appear in Loki with `service_name` set to the Berth service name; filter further with labels such
as `berth_environment_name`.

## Example: an ingest API that takes an Authorization header

Many log services accept OTLP/HTTP with an API key in a standard header, sometimes with an
extra header that picks the dataset or tenant. For example:

| Field | Value |
|---|---|
| Protocol | OTLP/HTTP |
| Endpoint | `https://api.logs.example.com/v1/logs` |
| Header | `Authorization` = `Bearer <ingest API key>` |
| Header | `X-Dataset` = `berth-production` |

Check your provider's OTLP documentation for the exact URL and header names.

## Delivery and limits

- Records are batched (up to 512 records or 2 seconds). Rate limits and temporary failures
  (HTTP 429, 502, 503, 504 and the matching gRPC codes, network errors) are retried up to six
  times with exponential backoff and jitter; other errors are not retried.
- Each drain queues at most 10,000 records or 16 MB. When the backend is down for long, newer
  records are dropped and counted rather than slowing the panel down. The drain's status shows records
  sent, failed, dropped and queued since the panel started, and the time and kind of the last
  success and error.
- Each service and environment can send about 256 KB/s of logs (bursts of 4 MB) into history and
  drains, and the whole panel about 4 MB/s; the panel operator can change these with
  `--runtime-log-rate-kb` and `--runtime-log-global-kb`. Lines over a limit are dropped and a
  `[berth] N log lines were dropped` record marks the gap.
- Drains receive output as it is collected. When the panel first collects a container (a new
  instance, or the first start after a panel upgrade) it starts at most about a minute back,
  so a drain never receives a running container's whole earlier history.
- An organization can have up to 10 drains.
