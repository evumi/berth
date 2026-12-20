# Control plane over the mesh

The agent → panel control stream (gRPC/mTLS, TCP 7001) moves from the panel's public address
to the panel's own mesh address once the node has joined the mesh. Public 7001 is then only
needed for first enrollment.

## Transport

- Nodes join the mesh with the **system tailscaled** (`tailscale up`, a TUN device; the agent
  shells out to the `tailscale` CLI with argv only, `internal/agent/mesh`). There is no
  in-process tsnet stack, so the control stream is an ordinary `net.Dial` of
  `<control mesh IP>:<gRPC port>` through the WireGuard tunnel. No new transport.
- The panel listens on `0.0.0.0:7001` by default (`--grpc`), which includes the host's own
  tailscale address. An operator who binds `--grpc` to one public IP must bind it to the mesh IP
  too (or keep `0.0.0.0`); DEPLOYMENT §8.6 says so.

## Discovery

- The control-plane mesh address is the panel host's **own** Headscale node: `mesh.Manager.Sync`
  already finds it (the Headscale node owning one of the panel host's interface addresses,
  `ControlIP`). It is never an ingress node. A panel host that only runs Headscale and is not
  joined to the tailnet has no such address: nothing is announced, every stream stays on the
  public entrance, and `GET /nodes/panel-endpoints` reports `mesh_control: {configured: true,
  address: ""}`, which the nodes page shows as "the control plane has no mesh address".
- ACL: the policy `internal/panel/mesh` renders already opens the control node's gRPC port to
  every node with a verified tailnet IP (`all → berth-control:<ControlPorts>`), and nothing
  else on the control node beyond the configured control ports (`TestPolicyOpensControlGRPCToEveryNode`).
  No operator edit is needed; the prober's "timed out (no mesh route, or the ACL denies it)"
  remains the diagnosis when a hand-edited policy dropped the rule.
- agentsrv polls that address (`Server.SetMeshControlAddr`, host = ControlIP, port = the gRPC
  listen port) on its 15 s tick. When it changes, the panel:
  1. reissues the listener certificate with the mesh IP as an extra SAN (`reissueCert`, same
     path endpoint hosts use; persisted, so a restart keeps it);
  2. stores it in the system setting `agent_mesh_control` (so a restarted panel serves the SAN
     and pushes the address before its first mesh sync);
  3. pushes `SetPanelEndpoints{addrs, mesh_control_addr}` to every connected agent that
     reports `mesh_control_supported` in Hello, and on Hello to every such agent whose
     reported `mesh_control_addr` differs.
- Single node (no mesh): the address is empty, nothing is pushed, nothing changes.
- Panel endpoints (`agent_endpoints`, the migration list) are untouched: the mesh address rides
  the same push and the same certificate reissue, and the agent keeps `--panel` last.

## Agent dial order and verification

- `panel-endpoints.json` gains `mesh_control` (host:port). Dial order once the node joined the
  mesh (`mesh.json`): `mesh_control`, pushed addresses, `--panel`. `ready()` dials every
  address together as before but gives the mesh address a short head start
  (`MeshPreferGrace`, 3 s): a public address that answers first does not win while the mesh
  address is still handshaking.
- The mesh address is dialed with a **strict** TLS config: chain to the pinned panel CA **and**
  `VerifyHostname(mesh IP)`. Public addresses keep today's chain-only check (nodes reach old
  panels by addresses the certificate never listed). Certificate verification is never skipped.
- While the live stream is not on the mesh address and a mesh address is known, a prober runs
  in the session:
  1. mesh joined and the tailnet IP known (`meshNode`), else "mesh not joined";
  2. `tailscale status`: backend Running and the control IP belongs to `Self` (a colocated
     panel/agent) or an online peer. Local readiness uses the backend state, not
     `Self.Online`; local addresses still pass every TCP, TLS and gRPC check below. Otherwise,
     "control node is not a tailscale peer" / "offline" (routing);
  3. TCP + strict TLS handshake to the mesh address with a 5 s timeout: a timeout means
     routing or the ACL (tailscaled drops denied flows); a handshake error names the
     certificate ("does not cover 100.64.0.1" when the panel's cert lacks the SAN);
  4. gRPC READY on a dedicated client connection within the dial budget.
  Only then the takeover starts. Every failure is recorded as the last switch error and
  reported in the next Heartbeat; the live connection is untouched.

## Takeover

1. The agent opens a second `Connect` stream on the mesh connection and sends Hello
   (`control_dial_addr` = mesh address). Both streams are read; commands arriving on either are
   dispatched and results go to whichever stream is current (the registry matches results by
   request id, not by stream).
2. The panel's registry already **replaces** the node's connection on a new Hello
   (`register`: new conn stored, old one cancelled with "connection replaced or closed",
   `unregister` of the old one is a no-op, so no offline mark, no OnDisconnect) and now sends
   `HelloAck` on every adopted stream. **The ack is the only signal**: the old stream ending
   inside the window proves nothing (it may have dropped for an unrelated reason while the
   new Hello is still pending or about to be refused). No heuristic fallback is needed: only a
   panel that pushes a mesh address can trigger a takeover, and such a panel always acks.
   Older agents answer the ack as an unknown command, which the registry drops.
3. If the new stream ends first (PermissionDenied, a different panel behind that address, ...)
   or the window (10 s) passes without an ack, the new stream is closed and the old one stays;
   the reason is recorded. If the old stream died meanwhile, the session ends and the normal
   reconnect runs (`TestTakeoverIgnoresOldStreamClosingWithoutAck`).
4. Commands in flight: the registry's `Send` waits on the old conn's `done`, then resends the
   same request id on the new conn; the agent's result cache (`cache.begin`) makes the resend
   wait for the running command instead of starting it again, and durable commands run under
   the agent context, not the stream's. A deployment across the switch is neither lost nor
   duplicated (test: `TestControlSwitchesToMeshAndKeepsCommandInFlight`).

## Persistence, degradation, churn

- `mesh_control` persists in `panel-endpoints.json`; `mesh.json` persists the join. After an
  agent restart the mesh address is dialed first (with the head start); after a panel restart
  the reconnect does the same. Nothing extra is written on a successful switch.
- Mesh session lost → the reconnect loop dials all addresses, mesh preferred; public is the
  fallback. A failed probe or takeover, and the second short (< 1 min) mesh session in a row,
  hold the mesh address out of the dial order for a backoff (`MeshProbeMin` 30 s doubling to
  `MeshProbeMax` 10 min; a mesh session over a minute resets it); a single short session (a
  panel restart) does not, so the reconnect still prefers the mesh. A hold is released when
  no address answers at all, so a closed public entrance never strands a node. The agent never
  flips back to public on its own while the mesh stream is healthy.
- Public 7001 closed: public addresses fail to handshake, the mesh address wins; a panel
  restart reconnects over the mesh only.
- Startup cycle: a fresh node has no mesh, enrolls and connects over the public entrance, is
  asked to join, then switches. A restarted node whose tailscaled is not up yet connects over
  public and switches when the prober succeeds. Neither side waits for the other.
- Control address change: a new `mesh_control` push replaces the stored one; the current
  stream stays until it ends or the prober verifies the new address and takes over.

## A third path: the ingress on 443

The mesh address and the public gRPC port can fail together. On a link between two regions
that dropped UDP and new connections to port 7001 for about a minute at a time, an established
connection on 443 kept working: the control stream lost both of its paths while the one port
that was open carried none of it.

- An agent endpoint of the form `name:443` (a DNS name, port 443) in the endpoint list
  (`PUT /nodes/panel-endpoints`, the nodes page) is an **ingress endpoint**. Nothing else is
  configured: the panel adds a TCP router `HostSNI(name)` with `tls.passthrough` on
  `websecure` (`routing.Options.AgentPassthrough`, read at every render). On the control node it
  leads to the panel's gRPC listener on loopback; on every other ingress node it leads to the
  control node's ingress on its public address, exactly as the mesh's names do
  (`Refresher.relayedPassthrough`). TLS is not terminated on the way, so it is still mTLS
  between the agent and the panel, with the agent's client certificate.
- The listener certificate already covers endpoint hosts, and the agent already sends the
  host as SNI and checks the chain to the pinned panel CA, so no agent change is needed: any
  agent that takes an endpoint list can use it.
- The operator points the name's DNS record at an ingress node, the control node's by
  preference (one hop less). A name on another ingress node works as long as that node
  reaches the control node on 443. The control node must be an ingress node with a known
  public address; otherwise there is nothing to pass the name to and the address just never
  answers.
- Refused with 422: a name the panel or the mesh is served on, and a name that is a domain of
  a service. Once listed, the name is reserved like those: no tenant domain may take it, and
  the router never routes one that has it. An IP on 443 has no SNI to route by and stays an
  ordinary endpoint.
- Dial order is unchanged: the mesh address first, then the list, then `--panel`; all are
  dialed together and the mesh address keeps its head start. The stream comes back on 443
  when it is the one that answers, and moves to the mesh address again once the prober
  verifies it. The panel sees such a stream arrive from its own ingress, so `control.path`
  says `public` and `remote_addr` is the ingress's address; `dial_addr` names the endpoint.

## Compatibility

- New proto fields are optional: Hello `mesh_control_supported`, `mesh_control_addr`,
  `control_dial_addr`, `control_switch_error`; Heartbeat `control_dial_addr`,
  `control_switch_error`; SetPanelEndpoints `mesh_control_addr`.
- Old agent, new panel: never reports `mesh_control_supported`, gets no mesh address, keeps
  working on the public address. New agent, old panel: never receives a mesh address, never
  probes.
- The node page shows the path **the panel sees**: `control.path` is derived from the live
  stream's peer address, with `remote_addr`, the address the agent dialed and its last switch
  error. Nothing is read from config. Classification uses the generic tailnet ranges
  (100.64.0.0/10, fd7a:115c:a1e0::/48, the same ones `internal/panel/mesh` uses) rather than
  the control node's own prefix: the mesh manager does not expose Headscale's prefixes and
  the registry must not depend on it, and a node's public address is never inside CGNAT space.

## What the in-process tests cover and what a real mesh must still confirm

- Covered (`internal/agent/meshcontrol_test.go`, `internal/panel/agentsrv/meshcontrol_test.go`):
  a real agentsrv panel on two loopback addresses, a real agent with a fake `tailscale` CLI;
  first enrollment → join → switch; a deployment in flight across the switch (runs once);
  colocated panel/agent with the control address in Self only; peer offline / unknown peer /
  TCP timeout (ACL) / refused / certificate without the SAN each
  reported and the public stream kept; the ack-only takeover race; agent restart, panel
  restart, control address move, public port closed; old agent Hello; certificate SAN and
  stored address across a panel restart; the policy rule.
- Needs a real tailnet: that tailscaled on the panel host answers on the TUN address for
  `0.0.0.0:7001`, that Headscale applies the rendered policy (a denied flow times out rather
  than being refused), DERP-relayed control streams, and the actual `ControlIP` detection on
  the operator's host. No production switch was performed.

## Rollout order (operator)

1. Upgrade the panel, then the agents. Confirm on the nodes page that each node's control
   connection shows `mesh` (and `remote_addr` in the tailnet range).
2. Restart one agent (or wait for a reconnect) and confirm it comes back over the mesh.
3. Only then close public 7001 for that node's source (or for everyone once every node is
   verified). Keep it reachable from the source IP of a node you are about to enroll.
4. Berth never edits firewalls; the installer only prints the ports.
