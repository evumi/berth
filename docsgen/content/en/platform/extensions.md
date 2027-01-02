---
nav: JavaScript extensions
summary: Change how requests, deployments, webhooks and notifications are handled with a few lines of JavaScript: how to write, test, activate and undo them
---
# JavaScript extensions

Some needs are too small to change and redeploy a program for, such as a temporary maintenance page, or allowing only manual deployments to production. Write a few lines of JavaScript and Berth runs them at the right moment.

## What you can write {#kinds}

| Type | When it runs | What it can do | Where to write it |
|---|---|---|---|
| Request rule | Before each request reaches your program | Allow, record, block, redirect, or answer with text | Project settings → Extensions |
| Deployment policy | Before each deployment starts building | Allow or refuse the deployment | Project settings → Extensions |
| Webhook converter | When another system sends a notification | Turn its format into "deploy" or "ignore" | Project settings → Extensions |
| Notification template | Before each notification is sent | Rewrite the title and text | Organization settings → Notifications → Custom template |

OpenTelemetry has three script types of its own. See [scripts and alerts for OTel](/docs/platform/otel#hooks-alerts).

## Turn on and write {#setup}

**A platform administrator does this once:** choose **Plugins** in the sidebar, then **JavaScript extensions**, and turn on **Enable JavaScript extensions**.

**Then write it in your project (only owners can save and activate):**

1. Open **Project settings → Extensions** and choose a script type.
2. Open **Examples**, pick the closest one and select **Use this example**.
3. Change the code under **Write and test** and fill in a **Test input**.
4. Select **Run test** and read the **Test result**. It runs in isolation and does not affect real requests or deployments.
5. Select **Save as new version**.
6. Open **Versions** and select **Activate** on the one you want.

```diagram:flow
title: From writing a script to running it
start: Start from an example
step: Run test | Runs in isolation only
  exit: Wrong result -> Change and test again
step: Save as new version | A saved version cannot be edited
step: Activate | Takes effect from now on
  exit: Something breaks -> Deactivate, or activate an older one
end: The script runs live
note: Deactivating restores the default at once, and saved versions are kept
```

## Request rules {#request}

It runs for each request after preview protection and the firewall, before your program.

For example, to redirect an old address to a new one:

```js
export default function (input) {
  if (input.path === '/old-pricing') {
    return { action: 'redirect', location: '/pricing', status: 301 }
  }
  return { action: 'allow' }
}
```

**What it can read (`input`):**

| Field | Content |
|---|---|
| `method` | The method, such as `GET` |
| `host` | The domain visited |
| `path` | The path, without the query after `?` |
| `client_ip` | The visitor's IP |
| `service_id`, `environment_id` | The service and environment receiving the request |

**The `action` to return:**

| Value | Effect |
|---|---|
| `allow` | Let it through |
| `log` | Let it through and record it |
| `block` | Answer 403 |
| `redirect` | Redirect. `location` is a path on the same site starting with `/` |
| `respond` | Answer with plain text, status 400 to 599, up to 8 KiB |

If the script fails or cannot run, the request is let through. If it protects an admin area, turn on **Reject requests when the script can't run**, and the answer is then 503.

## Deployment policies {#deploy}

It runs before a deployment starts building and returns `{ allow: true }` or `{ allow: false, reason: '...' }`.

`input` holds `operation` (manual, push, PR, rollback and so on), `environment_kind` (`production` or `preview`), `commit`, `actor_id` and `from_fork`. The examples include allowing only manual production deployments and refusing fork previews.

## Webhook converters {#webhook}

Use one to let a system other than Git start a deployment.

1. Write the converter and activate it. It reads the sender's `payload` and returns `{ event: 'deploy', ref: 'main' }` or `{ event: 'ignore' }`.
2. Under **Webhook endpoints** on the same page choose the service, select **Generate random secret** and then **Create endpoint**.
3. Enter the address and secret at the sender. The secret cannot be shown again.

Only correctly signed requests run the script, and it can deploy only the service and production environment the endpoint is bound to.

## Notification templates {#notification}

Write one under **Organization settings → Notifications → Custom template** and return `{ title, message }`. If it fails the built-in text is used, so no notification is lost.

## Limits {#limits}

- A script cannot reach the network or read files.
- A request rule does not see headers, cookies, the query or the request body.
- A request rule may run for 50 milliseconds, other types for 250. The code may be up to 64 KB.
- The code exports a synchronous `default function(input)` that returns a plain object.

## Troubleshooting {#troubleshooting}

| What you see | What to do |
|---|---|
| **Run test** does not work | Ask a platform administrator to enable the plugin, and check that an ingress server is online |
| Saved, but nothing changed | Saving does not activate. Select **Activate** under **Versions** |
| The whole site returns 503 | **Reject requests when the script can't run** is on and the script or runtime is failing. Turn it off or deactivate the script |
| A webhook returns 503 | No webhook converter is active yet |

Command line: [script create](/docs/commands/script-create), [script test](/docs/commands/script-test), [script bind](/docs/commands/script-bind).
