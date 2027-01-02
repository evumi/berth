# Egress policy for tenant workloads

Status: evaluated on 2027-01-02, not built. This is about what a container may connect to. It is
independent of the WAF, which only recognizes suspicious URLs in requests (docs/WAF.md, "URLs that
point inside").

## What is enforced today

Rules live in the kernel (`internal/agent/eastwest/iptables.go`), on the bridge of each
environment. "Checked" means tried from a service container on a real node.

| Destination | Services, jobs, databases, build steps | Sandboxes (`internet`) | |
|---|---|---|---|
| Cloud metadata, link-local | dropped, except port 53 | dropped | rules present on a real node; not contacted |
| The node mesh, CGNAT | dropped | dropped | checked |
| The node itself (SSH, agent, Docker) | dropped, except DNS, 80, 443 and Berth's own gateways | dropped, except DNS | checked |
| The nodes' own LAN subnet | dropped | dropped | checked |
| Other environments' containers | dropped or isolated by Docker | dropped | not repeated here |
| **Other private networks** (a peered VPC, a VPN, an on-premises network behind the node) | **allowed** | dropped | read in the rules |
| The internet | allowed | allowed | checked |

- **gVisor** changes nothing about this: its packets leave through the same bridge (inferred from
  how containers are created, not tried).
- **JavaScript Workers** are containers of their own, so `fetch` and sockets meet the same rules.
  There is no check inside the runtime. Hooks of the moe plugin, the CRS plugin and the OTel plugin
  run in an empty network namespace and reach nothing.
- **Sandboxes** are stricter: `isolated` has no network, `allowlist` leaves only through a proxy
  that checks names and the addresses they resolve to.
- The rules are written again every 30 seconds. If they cannot be written, no new container is
  placed on the node, but **running ones stay without them**. After a reboot there may be a short
  time before the agent has written them (not measured).
- Port 53 is open to every address but the mesh: cloud resolvers live on the metadata address. DNS can
  carry data out.

So the classic target, cloud credentials from the metadata service, is closed for every runtime.
What is open is private networks beyond the node's own subnet, and there is no setting for it, in
either direction.

## Proposal

One policy for each project and environment kind: `egress.mode` = `off` (today), `observe`, `block`,
and `egress.allow`: up to 50 entries `CIDR[:port]` with a note.

It concerns **private destinations only**: RFC 1918, ULA and the reserved ranges. The public
internet stays open; a list of allowed public sites needs names, which packets do not have, and is what
the sandbox proxy does.

Order in the forward chain, for connections from an environment's bridge, after the rules above:

1. Established connections, traffic inside the bridge, Berth's own addresses for databases, Redis
   and service discovery: accepted, as today. They never reach the policy.
2. An `allow` entry: accepted.
3. Another private destination: counted in `observe`, dropped in `block`.

**Observe** has to answer "what would break", so it needs destinations, not a number. The kernel
can keep that itself: `-m hashlimit` with source, destination and port as the key lists them in
`/proc/net/ipt_hashlimit/`, with no packet logging. To be tried first on Debian, Ubuntu and
Fedora, and on Podman's chain. The page then shows destination, port, service and last time, with
one button to allow it.

**Safety**

- `off` for every existing and new project. `block` can be chosen only after `observe` has run.
- An agent that does not know the policy is shown as not protected; the panel never claims it is.
- A rule set is loaded as a whole or not at all, and the last good one stays.
- Connections open when `block` is chosen stay open; the page says so.

**Separately, small:** add Google's IPv6 metadata address (`fd20:ce::254`) to the drops. It
matters only on networks with IPv6, which environments do not have today.

## What it will not do

It does not see names, URLs or redirects, only the address each connection goes to (which does
include the one a redirect leads to). It does not stop data leaving through a public service or
DNS. It does not touch what a model provider or any other third party fetches. An application that
fetches visitors' URLs still has to check them.

## Work

| Step | |
|---|---|
| 1 | Try `hashlimit` on real hosts, both engines; measure what a reboot leaves open |
| 2 | Rules, agent capability, settings, in `observe`; tests that databases, Redis, discovery, previews and builds are untouched |
| 3 | Page with destinations and one-button allow; CLI; user docs |
| 4 | `block`, first on isolated machines, then one project at a time by its owner |
