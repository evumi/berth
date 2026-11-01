# Planned panel HTTP handoff

`berth-panel handoff-proxy --config /etc/berth/handoff/config.json` runs a separate process that
holds new HTTP requests while an operator moves the panel's single SQLite writer. Traefik must
already send the panel hostname to this process before the old panel stops. This is an optional
operator tool, not automatic failover and not an upgrade of the existing recovery procedure.

The helper preserves the request method, body, cookies, host and forwarded metadata. An already
dispatched request drains on its original upstream; a queued request is dispatched once after
resume. Upstream errors remain errors. No maintenance page, synthetic success or automatic
request replay is used. Transport keep-alive reuse is disabled to prevent implicit retries.

## Built-in ingress relay

Upgraded ingress agents also run a panel relay that uses `/api/v1/healthz` and the configured
standby HTTP origins (`/nodes/panel-backends`). Traefik uses it automatically when the agent
advertises the capability. The first healthy origin in configured order wins: primary before
standbys, without round-robin between panels. This order does not fence a second SQLite writer.
It can bridge a bounded readiness gap without separate helper routing. It does not provide an operator pause or drain acknowledgment, copy SQLite, or allow
two writers. Use the explicit helper workflow below when the final snapshot needs a confirmed
pause/drain barrier. Keep ingress and Headscale running independently of the panel move.
Listener handover reduces connection refusals during agent self-update; existing long-lived
connections can still require reconnecting.

## Private configuration

The config is a regular private file (0600), in a directory writable only by the operator.
Example for one node; reverse the peer IP and initial target on the second node:

```json
{
  "listen": "127.0.0.1:17000",
  "admin_socket": "/run/berth-handoff/admin.sock",
  "state_file": "/etc/berth/handoff/state.json",
  "initial_target": "local",
  "max_waiting": 1024,
  "max_wait_seconds": 90,
  "targets": {
    "local": { "url": "http://127.0.0.1:7000" },
    "peer": {
      "url": "https://panel.example.com",
      "dial_address": "192.0.2.2:443",
      "bridge_token": "operator-generated-private-value"
    }
  }
}
```

Targets are fixed origins, without credentials, paths, query strings or fragments. Plain HTTP
is allowed only to a loopback IP. Remote targets require HTTPS; a pinned dial IP does not alter
certificate hostname verification. No insecure TLS option exists. The target readiness probe
uses `/api/v1/setup` and requires HTTP 200.

Use a dedicated systemd unit with `RuntimeDirectoryMode=0700`, `UMask=0077`, and a private state
directory. Keep this unit running while restarting or moving the panel. State persists the
chosen target and pause state, so a restart does not silently resume an unfinished migration.
An orphaned Unix socket after a process crash is reclaimed only after claiming the ingress
port and confirming the socket refuses connections; live sockets and ordinary files are kept.

## Ingress routing

Each ingress needs a panel-only HTTPS route pointing to its local helper. Its priority must be
higher than the generated panel route (currently `1073741824`); a lower-priority route leaves
traffic going directly to the panel and provides no protection during shutdown.

When both helpers can forward to each other, create a second, still higher priority HTTPS
route matching the panel hostname plus `X-Berth-Handoff-Bridge` with the private token. Point
it directly to the local panel and strip that header before forwarding. Otherwise a peer
request enters the second paused queue and can deadlock the readiness probe. Keep this rule
and token in a private operator-owned Traefik file. It bypasses only the queue, never panel
authentication. The helper removes incoming bridge headers and sets only its configured peer
token. Never log or expose the token in tenant configuration.

Do not change application, protected-preview, agent gRPC or Headscale routes as part of this
HTTP rule. Verify both ingress IPs with normal TLS verification before proceeding.

## Cutover

The administrative API is served only over the mode-0600 Unix socket:

```sh
curl --unix-socket /run/berth-handoff/admin.sock http://localhost/status
curl --unix-socket /run/berth-handoff/admin.sock -X POST http://localhost/pause
curl --unix-socket /run/berth-handoff/admin.sock \
  -H 'Content-Type: application/json' -d '{"target":"local"}' http://localhost/resume
```

1. Pre-stage matching binaries, private identity/configuration, certificates, snapshot transport
   and a rollback procedure. Publish the candidate gRPC address and wait for all agents to save
   it. Verify the candidate ingress, including its protected-preview edge proxy.
2. Pause both helpers, then poll `/status` until both report `active: 0`. Queued requests appear
   as `waiting`. Long-lived SSE/WebSocket requests remain active and prevent a safe drain; do
   not stop the old panel or force a switch while it still has in-flight work.
3. Follow the final-snapshot migration in [RECOVERY.md](RECOVERY.md). Stop the old writer before
   copying its final state; never start two panels with the same identity. Keep application
   agents, edge proxies and Traefik running. If migrating Headscale, verify its TLS/API readiness
   before starting the destination panel.
4. Confirm destination HTTP readiness, fresh agent connections and required routes. Resume the
   destination helper with `local`, then the old helper with `peer`. Resume refuses a helper
   that is not paused, has active requests, or whose selected target fails readiness.
5. Update DNS only after both pinned ingress paths work. Keep the old ingress forwarding through
   DNS cache expiry. Disable the old writer's autostart and enable the new writer. For a return
   migration, use a fresh snapshot from the current writer and reverse the two helper targets.

The default queue holds at most 1024 requests for 90 seconds each. A full queue returns 503;
an exceeded wait budget returns 504. Client/CDN/ingress timeouts may be shorter. Finish or roll
back well within the smallest deadline. The helper itself must remain running and healthy;
its restart interrupts existing requests. This mechanism trades a brief increase in latency
for panel availability during a bounded planned move; it cannot promise uninterrupted service
during arbitrary faults, exhausted limits, or lost client connections.

Headscale TLS and the agent's in-process protected-preview edge listener are independent of
this helper. Stopping Headscale can interrupt mesh control connections; restarting the only
active ingress agent can interrupt protected-preview connections. Upgraded agents persist the
edge table and inherit its listener across supported self-updates, preserving queued new
connections; existing connections may need to reconnect. Existing direct mesh data connections
and application containers are separate again. Record these observations separately from
panel HTTP results; a successful panel handoff does not prove every protocol stayed connected.

### Mesh data path during a control-node move

Headscale's embedded DERP is the mesh's only relay, and it stops with Headscale. A node pair
whose traffic is relayed (the node page's "relayed through DERP" warning, or `tailscale ping`
answering via DERP) loses its data path while Headscale is down: cross-node health checks
fail, a service whose replicas are all on the other node is withdrawn from routes, and its
domains answer 503. This helper does not cover that. A move without application interruption
needs, before Headscale stops, a data path that does not stop with the control plane: direct
UDP verified for every node pair that carries traffic (check each pair, both directions; the
node warning covers the paths the agent checks, not every worker pair), or a relay that runs
elsewhere. Without one, plan the move as a maintenance window. Relaxed health checks, a
substituted 200 or 503, or replayed requests do not make it zero-downtime.

## Verification

The Go tests use real HTTP servers to check drain-before-switch, queued POST delivery once,
request metadata preservation, cancellation, capacity, readiness failure, persisted pause,
honest upstream errors and crash-orphaned socket recovery. Production validation must also
continuously probe real panel/API, application, protected-preview and mesh endpoints, check
authenticated database reads and subsequent scheduled jobs, and retain timestamps and latency.
