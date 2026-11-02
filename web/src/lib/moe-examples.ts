import type { ScriptKind } from './moe'

// Example code is language-neutral; titles come from i18n (extensions.moe.examples).
export type ScriptExample = { id: string; source: string; input: unknown }

const request = { method: 'GET', host: 'shop.example.com', path: '/', client_ip: '198.51.100.7', service_id: 'svc_example', environment_id: 'env_example' }
const deploy = { operation: 'push', service_id: 'svc_example', environment_id: 'env_example', environment_kind: 'production', commit: '9fceb02d0ae598e95dc970b74767f19372d61af8', actor_id: '', from_fork: false }
const notification = { event: 'deployment.failed', language: 'en', project: 'shop', service: 'api', environment: 'production', deployment_id: 'dep_example', default_title: 'Deployment failed', default_message: 'api in production failed to deploy.' }

export const SCRIPT_FIELDS: Record<ScriptKind, { in: string[]; out: string[]; optional: string[] }> = {
  request: { in: ['method', 'host', 'path', 'client_ip', 'service_id', 'environment_id'], out: ['action', 'location', 'status', 'body', 'headers'], optional: ['location', 'status', 'body', 'headers'] },
  webhook: { in: ['payload'], out: ['event', 'ref', 'commit'], optional: ['ref', 'commit'] },
  deploy: { in: ['operation', 'service_id', 'environment_id', 'environment_kind', 'commit', 'actor_id', 'from_fork'], out: ['allow', 'reason'], optional: ['reason'] },
  notification: { in: ['event', 'language', 'project', 'service', 'environment', 'deployment_id', 'default_title', 'default_message'], out: ['title', 'message'], optional: [] },
}

export const SCRIPT_EXAMPLES: Record<ScriptKind, ScriptExample[]> = {
  request: [
    {
      id: 'maintenance',
      source: `export default function (request) {
  if (request.path.startsWith("/checkout")) {
    return {
      action: "respond",
      status: 503,
      body: "Checkout is under maintenance. Please try again in a few minutes.",
      headers: { "Retry-After": "600" },
    }
  }
  return { action: "allow" }
}
`,
      input: { ...request, path: '/checkout/cart' },
    },
    {
      id: 'redirect',
      source: `const moved = {
  "/docs": "/help",
  "/pricing-2024": "/pricing",
}

export default function (request) {
  const to = moved[request.path]
  return to ? { action: "redirect", status: 301, location: to } : { action: "allow" }
}
`,
      input: { ...request, path: '/docs' },
    },
    {
      id: 'blockPath',
      source: `const office = "203.0.113."

export default function (request) {
  if (request.path.startsWith("/admin") && !request.client_ip.startsWith(office)) {
    return { action: "block" }
  }
  return { action: "allow" }
}
`,
      input: { ...request, path: '/admin/users' },
    },
    {
      id: 'logWrites',
      source: `const reads = ["GET", "HEAD", "OPTIONS"]

export default function (request) {
  return { action: reads.includes(request.method) ? "allow" : "log" }
}
`,
      input: { ...request, method: 'POST', path: '/api/orders' },
    },
    {
      id: 'trailingSlash',
      source: `export default function (request) {
  const path = request.path
  if (path.length > 1 && path.endsWith("/") && !path.startsWith("//")) {
    return { action: "redirect", status: 301, location: path.replace(/\\/+$/, "") }
  }
  return { action: "allow" }
}
`,
      input: { ...request, path: '/pricing/' },
    },
    {
      id: 'stagingAllowlist',
      source: `const office = "203.0.113."

export default function (request) {
  if (request.environment_id === "env_staging" && !request.client_ip.startsWith(office)) {
    return { action: "block" }
  }
  return { action: "allow" }
}
`,
      input: { ...request, environment_id: 'env_staging' },
    },
    {
      id: 'probePaths',
      source: `const probes = ["/wp-login.php", "/xmlrpc.php", "/.env", "/.git/"]

export default function (request) {
  return { action: probes.some((p) => request.path.startsWith(p)) ? "block" : "allow" }
}
`,
      input: { ...request, path: '/.git/config' },
    },
    {
      id: 'searchShed',
      source: `const costly = ["/api/search", "/api/export"]

export default function (request) {
  if (costly.some((p) => request.path.startsWith(p))) {
    return {
      action: "respond",
      status: 429,
      body: "Search and export are paused while we recover. Please try again in a few minutes.",
      headers: { "Retry-After": "300" },
    }
  }
  return { action: "allow" }
}
`,
      input: { ...request, path: '/api/search' },
    },
  ],
  webhook: [
    {
      id: 'genericPush',
      source: `export default function (input) {
  const push = input.payload
  return { event: "deploy", ref: push.ref, commit: push.after }
}
`,
      input: { payload: { ref: 'refs/heads/main', after: '9fceb02d0ae598e95dc970b74767f19372d61af8' } },
    },
    {
      id: 'gitlab',
      source: `export default function (input) {
  const p = input.payload
  if (p.object_kind !== "push" || !p.checkout_sha) {
    return { event: "ignore" }
  }
  return { event: "deploy", ref: p.ref, commit: p.checkout_sha }
}
`,
      input: { payload: { object_kind: 'push', ref: 'refs/heads/main', checkout_sha: 'da1560886d4f094c3e6c9ef40349f7d38b5d27d7', project: { path_with_namespace: 'acme/shop' } } },
    },
    {
      id: 'ignorePing',
      source: `export default function (input) {
  const p = input.payload
  if (p.type !== "release" || !p.sha) {
    return { event: "ignore" }
  }
  return { event: "deploy", commit: p.sha }
}
`,
      input: { payload: { type: 'ping' } },
    },
    {
      id: 'gitea',
      source: `const zero = "0000000000000000000000000000000000000000"

export default function (input) {
  const p = input.payload
  if (!p.ref || !p.ref.startsWith("refs/heads/") || p.after === zero || !/^[0-9a-f]{40}$/.test(p.after)) {
    return { event: "ignore" }
  }
  return { event: "deploy", ref: p.ref, commit: p.after }
}
`,
      input: { payload: { ref: 'refs/heads/old-preview', after: '0000000000000000000000000000000000000000', before: '9fceb02d0ae598e95dc970b74767f19372d61af8', deleted: true, repository: { full_name: 'acme/shop' } } },
    },
    {
      id: 'bitbucket',
      source: `export default function (input) {
  const change = input.payload.push && input.payload.push.changes && input.payload.push.changes[0]
  const target = change && change.new
  if (!target || target.type !== "branch" || !target.target) {
    return { event: "ignore" }
  }
  return { event: "deploy", ref: "refs/heads/" + target.name, commit: target.target.hash }
}
`,
      input: { payload: { push: { changes: [{ old: null, new: { type: 'branch', name: 'main', target: { hash: '9fceb02d0ae598e95dc970b74767f19372d61af8' } } }] } } },
    },
  ],
  deploy: [
    {
      id: 'noForks',
      source: `export default function (deployment) {
  if (deployment.from_fork) {
    return { allow: false, reason: "untrusted_source" }
  }
  return { allow: true }
}
`,
      input: { ...deploy, operation: 'pr', environment_kind: 'preview', from_fork: true },
    },
    {
      id: 'productionManual',
      source: `const byHand = ["manual", "redeploy", "rollback"]

export default function (deployment) {
  if (deployment.environment_kind === "production" && !byHand.includes(deployment.operation)) {
    return { allow: false, reason: "approval_required" }
  }
  return { allow: true }
}
`,
      input: deploy,
    },
    {
      id: 'pinCommit',
      source: `export default function (deployment) {
  if (deployment.environment_kind === "production" && !deployment.commit) {
    return { allow: false, reason: "policy_denied" }
  }
  return { allow: true }
}
`,
      input: { ...deploy, operation: 'manual', commit: '' },
    },
    {
      id: 'legacyFrozen',
      source: `const legacy = "svc_legacy"

export default function (deployment) {
  if (deployment.service_id === legacy && deployment.environment_kind === "production") {
    return { allow: false, reason: "policy_denied" }
  }
  return { allow: true }
}
`,
      input: { ...deploy, service_id: 'svc_legacy' },
    },
    {
      id: 'autoRollback',
      source: `export default function (deployment) {
  if (deployment.environment_kind === "production" && deployment.operation === "rollback" && deployment.actor_id === "") {
    return { allow: false, reason: "approval_required" }
  }
  return { allow: true }
}
`,
      input: { ...deploy, operation: 'rollback' },
    },
  ],
  notification: [
    {
      id: 'prefix',
      source: `export default function (event) {
  const scope = event.project || "Berth"
  return { title: "[" + scope + "] " + event.default_title, message: event.default_message }
}
`,
      input: notification,
    },
    {
      id: 'perEvent',
      source: `export default function (event) {
  if (event.event === "deployment.failed") {
    return {
      title: "Deploy failed: " + event.service,
      message: event.default_message + "\\n\\nRunbook: https://wiki.example.com/deploys",
    }
  }
  return { title: event.default_title, message: event.default_message }
}
`,
      input: notification,
    },
    {
      id: 'perLanguage',
      source: `const signoff = { zh: "—— 值班机器人", en: "— On-call bot" }

export default function (event) {
  return {
    title: event.default_title,
    message: event.default_message + "\\n" + (signoff[event.language] || signoff.en),
  }
}
`,
      input: { ...notification, language: 'zh', default_title: '部署失败', default_message: 'production 环境的 api 部署失败。' },
    },
    {
      id: 'chatOneLine',
      source: `export default function (event) {
  const scope = event.project ? " · " + event.project : ""
  return { title: event.default_title, message: event.default_title + scope }
}
`,
      input: notification,
    },
  ],
}

export function signingSnippets(url: string) {
  const body = '{"ref":"refs/heads/main","after":"9fceb02d0ae598e95dc970b74767f19372d61af8"}'
  return {
    curl: `body='${body}'
ts=$(date +%s)
sig=$(printf '%s.%s' "$ts" "$body" | openssl dgst -sha256 -hmac "$BERTH_WEBHOOK_SECRET" -hex | sed 's/^.* //')
curl -X POST '${url}' \\
  -H 'Content-Type: application/json' \\
  -H "X-Berth-Timestamp: $ts" \\
  -H "X-Berth-Signature: sha256=$sig" \\
  --data "$body"
`,
    node: `import { createHmac } from "node:crypto"

const body = JSON.stringify({ ref: "refs/heads/main", after: "9fceb02d0ae598e95dc970b74767f19372d61af8" })
const timestamp = Math.floor(Date.now() / 1000).toString()
const signature = createHmac("sha256", process.env.BERTH_WEBHOOK_SECRET)
  .update(timestamp + "." + body)
  .digest("hex")

await fetch("${url}", {
  method: "POST",
  headers: {
    "Content-Type": "application/json",
    "X-Berth-Timestamp": timestamp,
    "X-Berth-Signature": "sha256=" + signature,
  },
  body,
})
`,
  }
}
