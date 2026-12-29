---
nav: OpenTelemetry (OTel)
summary: See where a request is slow or fails. How to turn it on, connect your program, find slow requests and errors, set alerts, and send data to Grafana and other platforms
---
# OpenTelemetry (OTel)

A user says "the page is slow", but the logs show nothing. OTel draws every step of a request on a timeline: which service it reached first, how many database queries it made, and which step took 3 seconds.

Once it is on, you can see:

- requests, error rate and response time for each service
- everything a single request did, and its slowest step
- which service calls which
- the errors your program raises, with identical ones grouped together

You do not need to run Grafana or Sentry. The data stays in your own panel.

```diagram:sequence
title: From one visit to a timeline
actors: Visitor | Your program | OTel plugin on the server | Berth panel
Visitor -> Your program: Open a page
Your program -> Your program: Query data, call services
Your program --> Visitor: Return the page
Your program -> OTel plugin on the server: Send the time of each step
OTel plugin on the server -> OTel plugin on the server: Hide secrets, pick slow ones
OTel plugin on the server -> Berth panel: Save
note: Open it in the panel to see which step was slow
```

## Turn it on and connect {#workflow}

### 1. Turn on the plugin and the project switch

1. A platform administrator turns on the plugin under **Plugins → OpenTelemetry**. This is needed once for the whole platform.
2. Turn on OpenTelemetry under **Project settings → Capabilities**.

An **OTEL** tab appears at the top of the project.

### 2. Connect your program

Install the OpenTelemetry SDK for your language. **You do not fill in an address or key.** Berth passes them to your program as environment variables.

:::tabs Choose a language
### Node.js

```bash
npm install @opentelemetry/sdk-node @opentelemetry/auto-instrumentations-node
```

```js
// telemetry.mjs
import { NodeSDK } from '@opentelemetry/sdk-node'
import { getNodeAutoInstrumentations } from '@opentelemetry/auto-instrumentations-node'

new NodeSDK({ instrumentations: [getNodeAutoInstrumentations()] }).start()
```

```bash
node --import ./telemetry.mjs server.mjs
```

### Python

```bash
pip install opentelemetry-distro opentelemetry-exporter-otlp
opentelemetry-bootstrap -a install
opentelemetry-instrument uvicorn app:app --host 0.0.0.0 --port 8000
```

### Go

```go
exp, err := otlptracehttp.New(ctx)
if err != nil {
	return err
}
tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
otel.SetTracerProvider(tp)
defer tp.Shutdown(ctx)
```
:::

### 3. Deploy again, then visit the site a few times

The variables take effect with the next deployment. Click around your site. A few seconds later the status under **Project → OTEL → Services** becomes "Receiving".

Only 10% of requests are collected by default, so you may need several visits at first. To see every request while testing, read [how much to collect](#sampling).

## Track down a slow request {#slow}

1. Open **OTEL → Cross-service traces** and choose **Slow**, or enter a minimum duration.
2. Open one to see its timeline. The longest bar is the slowest step.
3. Select **View related logs** to jump to the logs of that request. This needs your program to write the `trace_id` in its logs.

When a user reports an error, ask for the `X-Berth-Id` response header and you can find that exact request. First turn on **Edge root spans & Request-ID correlation** in the service's OTEL settings.

To see how services call each other, open the **Service map**.

## Look into errors {#errors}

Open **OTEL → Errors**. Identical errors are grouped into one entry that shows how often it happened, which version it first appeared in, and the line of code.

Mark it as resolved when you are done. It reopens by itself if the error comes back. You can also assign it to someone or ignore it.

**Already using a Sentry SDK?** Your code stays as it is. Select **Generate DSN** in the service's **OTEL → Errors** and use it as the program's `SENTRY_DSN`.

**Minified front-end code hides the location?** Upload a source map and errors point to your original lines:

```bash
berth otel sourcemap-upload --service svc_example --release v1.4.0 \
  --file-path /assets/main.js --map-file dist/assets/main.js.map
```

## Tell me when something breaks {#alerts}

Turn these on under **Alerts → Rules**. All are off by default:

| Alert | When it fires by default |
|---|---|
| Error rate too high | More than 5% errors within 5 minutes, with at least 20 requests |
| Responses got slow | P95 above 1 second within 5 minutes, with at least 20 requests |
| A new error | An error not seen before, or a resolved one that came back |
| A sudden rise in errors | 50 within 5 minutes |
| Data is being dropped | 10 items dropped within 5 minutes |

P95 means that 95% of requests were faster than this.

[Notification channels](/docs/platform/notifications) explains where alerts are sent.

## How much to collect {#sampling}

Change this under **Service → Settings → OTEL**:

| Setting | Default | Meaning |
|---|---|---|
| Collection mode | Same as the project | Turn it on or off for this service alone |
| SDK head sampling ratio | 0.1 | How many requests the program reports. `0.1` is 10%. Use `1` while debugging |
| Normal trace retention ratio | 0.1 | Of the reported normal requests, how many timelines are saved |
| Slow trace threshold | 500 ms | Of the reported requests, all that are slower than this or fail are saved |
| Include preview environments | Off | Only production is collected by default |

Requests that are not sampled are never reported, so with the defaults you may miss an error that happens only once. For a service with little traffic, set the sampling ratio to `1`.

You can also put it in `berth.json` in your repository:

```json
{
  "otel": {
    "mode": "on",
    "service_name": "checkout",
    "traces_sampler_ratio": 0.5,
    "slow_threshold_ms": 300,
    "store_normal_ratio": 0.2,
    "signals": ["traces", "metrics", "logs"],
    "include_previews": false,
    "edge_tracing": false
  }
}
```

Or use the command line:

```bash
berth service update --service svc_example --otel-mode on --otel-slow-ms 300
```

## Where data is kept, and for how long {#storage}

- Detailed data is kept for **90 days**, up to **100 MB** per organization. Whichever limit is reached first, the oldest data goes first.
- Daily summaries (requests, error rate, duration) are kept for **365 days**, and 3 years at most.
- Each organization's data is stored separately, and no organization sees another's.

100 MB is not much for a busy service. A platform administrator can raise it in the plugin's settings:

```bash
berth platform otel-set --enabled=true --retention-days 90 --max-storage-mb-per-org 2048
```

Secrets from your variables are replaced with `***` before anything leaves the server.

## Send data to Grafana and others {#export}

If you already use a monitoring platform, send it a copy. An organization owner adds it under **Project → OTEL → Export targets**:

- **Cloud services**: Grafana Cloud, Axiom, Datadog, Honeycomb, Better Stack, New Relic and SigNoz have presets, so you only enter the key. For any other platform that accepts OTLP, enter the address yourself.
- **Your own**: install Grafana LGTM, Jaeger or VictoriaTraces from a [template](/docs/apps/templates) and choose it as the target. It does not have to be public.

```bash
berth otel-destinations list
berth otel-destinations test --destination otd_example
```

## Collect from the browser {#browser}

To see what is slow in your users' browsers, turn on **Browser RUM edge ingestion** in the service's settings, and have the OpenTelemetry SDK in your page send to `/_berth/otel/v1/traces` on the same domain. No key is needed, and only requests from your own domains are accepted.

## Adjust it with scripts {#hooks-alerts}

With [JavaScript extensions](/docs/platform/plugins#moe) on, an organization owner can write three types of scripts and select them in the service's OTEL settings. If a script fails or takes too long, the default behavior is used.

| Type | When it runs | What it can do |
|---|---|---|
| `otel_sampling` | Every 60 seconds | Adjust sampling to traffic and errors, for example collect more right after a release |
| `otel_alert` | When an alert fires or resolves | Rewrite the title, text and severity, or not send it |
| `otel_error_group` | When a new error appears | Decide which errors count as the same |

## If you see no data {#troubleshooting}

| What you see | What to do |
|---|---|
| The status is "No data yet" | Check that you deployed again and the program has the SDK, then visit it a few times |
| The status is "Plugin offline" | Ask a platform administrator to look at this server under **Plugins → OpenTelemetry** |
| The status is "Rate limited" | Too much is being sent. Lower the sampling ratio |
| Some requests are missing | Only 10% are collected by default. See [how much to collect](#sampling) |
| You are not sure what the program receives | Look at the environment variables preview in the service's settings, or run `berth otel env-preview --service svc_example` |
| There is no OTEL tab | It is not turned on yet in the project's capabilities |

## Common commands {#cli-mcp}

AI tools can use these too, so you can simply ask one "why did the web service get slower?".

```bash
berth otel overview --project prj_example
berth otel traces --service svc_example --status error --range 24h
berth otel trace --trace 0123456789abcdef0123456789abcdef
berth otel errors --service svc_example --status open
berth otel service-map --project prj_example --range 1h
```

The [command reference](/docs/commands/otel-overview) lists them all.

## Reference: how it works inside {#architecture}

Read this if you want to understand the security design or are debugging the plugin itself.

```diagram:otel-architecture
Container --(:7300/v1/otel or :7303 gRPC)--> berth-agent
                                             (auth/limits, zero OTLP deps)
                                                │
     --listen-fd 3 (otel.sock: raw OTLP + verified X-Berth-* headers)
                                                ▼
                                            berth-otel
                                (CLONE_NEWNET + chroot + UID 65534)
                                decode protobuf/JSON/gzip · lock berth.*
                                redact secrets · 1m RED · retain traces
                                     │                        │
         compact RED + trace bundles │                        │--egress-fd 4
                                     │                        │(egress.sock)
                                     ▼                        ▼
                        berth-agent uplink queue     berth-agent egress relay
                       (OtelTelemetryBatch + Ack)   (RAM headers + PublicGuard)
                                     │                        │
                                     ▼                        ▼
                       berth-panel per-org SQLite    External / in-Berth OTLP
                   <DataDir>/otel/<org-slug>/*.db   (Axiom/Grafana/Jaeger/VT)
```

- **From program to server**: the program sends data to `berth-agent` on the same machine, on port 7300 (HTTP) or 7303 (gRPC), never over the internet. Each container has its own token and cannot pose as another service.
- **Processing**: done by a separate program, `berth-otel`. It has no network and talks to `berth-agent` only through two Unix sockets. Malicious data can at worst restart it, and does not affect your site.
- **To the panel**: compressed and uploaded every 5 seconds. If the panel cannot be reached, data waits on the server and is sent later. When that space is full, fast normal requests are dropped first to keep errors.
- **To external platforms**: sent by `berth-agent`. The keys exist only in its memory, and `berth-otel` does not see them.

## Reference: variables passed to your program {#reporting}

| Variable | Content |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | The receiving address on this machine |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` (default) or `grpc` |
| `OTEL_EXPORTER_OTLP_HEADERS` | This container's token, hidden in logs |
| `OTEL_SERVICE_NAME` | The service's name |
| `OTEL_RESOURCE_ATTRIBUTES` | IDs of the organization, project, environment and service |
| `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER` | `otlp` or `none` |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | How and how much to sample |

A container may send up to 50 requests and 2 MB per second, and an organization up to 200 requests and 8 MB per server. One request can be up to 1 MB uncompressed. Beyond that the answer is `429` or `413`.
