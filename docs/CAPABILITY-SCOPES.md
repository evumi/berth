# Production and shared preview capabilities

All deployment previews in a project share one preview capability scope. Production and other
projects remain isolated. Runtime networks, ordinary database volumes, variables and domains
remain per deployment environment. Resource hosts are internal and cannot be selected as an
application deployment target.

## Upgrade and existing data

Upgrade node agents before the panel. Agents must understand resource scope IDs for KV/queues,
the D2 network gateway, and explicit D2 reset. Redeploy applications to refresh injected resource
variables. An old agent cannot safely provide the new preview resource routing; D2 reset is
rejected by old agents because it has no SQL statement.

Migration 0041 leaves production identities unchanged. It introduces one canonical preview
resource row per project and separates UI Cron definitions into production and preview scopes.
Existing D2 projects queue one deployment for the new shared-preview database; production is
not redeployed. File-defined Cron tasks still require `previews: true` to run in preview.
Legacy per-PR KV keys, queue ciphertext, storage buckets and D2 volumes are retained, not merged
or silently destroyed. Shared preview starts empty. Export any needed legacy data and explicitly
import it into the new preview scope; retain backup copies before removing old artifacts. A
manual reset only clears canonical shared preview data, not retained legacy artifacts.

Queue bindings can list multiple services, independently of the single push consumer. Pull
consumers compete; bindings do not create broadcast delivery or service ACLs. Runtime injection
includes `BERTH_QUEUE_BINDINGS`, storage bindings and scope-appropriate D2 credentials. Worker
D2 bindings are locked. Removing a consumer retains resources and other application bindings.

## Retention and explicit reset

Ordinary services and cloud functions use the same project `preview_idle_hours` policy. Idle
runtime reclamation removes instances and their dedicated volumes; explicit resume restores
published images. Manual Worker resume never deploys an unrelated service or publishes a draft.
The shared capability scope is excluded from that timer and preview runtime quotas.

There is no automatic shared-data reset. Owners use “Reset preview data” on the preview tab of
KV, queues, alarms, storage or D2 and type the exact project name. The API also requires literal
`scope: preview`, owner membership and CSRF protection. Audit records contain no data or secrets.
Stop writers first; a reset does not pause applications and new writes can recreate data.

- KV: remove user keys, preserving queue/alarm internals and quota counters.
- Queues: clear messages, dead letters and delivery logs; keep definitions and bindings.
- Alarms: clear scheduled tasks and deliveries; keep the target.
- Storage: empty preview source buckets; keep buckets, bindings, policies and all existing
  replica copies. A running replica sync blocks reset.
- D2: drop all user schema/data in one transaction; retain the database and credentials, then
  run application migrations again. No other scope is queried or reset.

Partial KV/storage/queue cleanup or an unknown write outcome requires inspection before retry.
The client does not automatically retry. Existing quotas, KV TTLs and queue message retention
continue to apply. Storage replicas and legacy artifacts require separate deliberate cleanup.

Migration 0042 and later saves retain the latest five Worker source revisions. Current and
live/in-progress deployment source/lock blobs are protected until released, even when outside
the visible five-item history. Older unreferenced blobs are pruned. Deployment/image retention
is separate. Old source comparison is unavailable once the source is pruned. Freed SQLite pages
are reusable; no automatic VACUUM or immediate physical file-size reduction is promised.
