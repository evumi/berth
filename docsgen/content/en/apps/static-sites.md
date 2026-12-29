---
nav: Publish a static website
summary: Turn a page, a folder or a frontend build into an HTTPS website. Drop files, run one command, connect a Git repository or ask your AI tool to publish
---
# Publish a static website

Give Berth a page, a folder or the output of a frontend build, and it gives you an HTTPS address. You need no Dockerfile and no container.

```diagram:sequence
title: From files to a website
actors: You | Berth panel | Ingress server | Visitor
You -> Berth panel: Upload a folder
Berth panel -> Berth panel: Check and pack a new version
Berth panel -> Ingress server: Send the new version
Ingress server --> Berth panel: Ready
Berth panel --> You: Return the address
Visitor -> Ingress server: Open the address
Ingress server --> Visitor: Return the page
note: Every publish is a new version, so you can roll back to an earlier one
```

Good fits are landing pages, documentation, React, Vue and Vite apps, and pages, reports or decks made by an AI tool. If you need a program that keeps running on a server, such as a Node.js API, [create a regular service](/docs/apps/services).

## Publish your first site {#start}

Pick any of these four ways. The result is the same.

### Drop files in the console {#console}

1. Open a project and choose **Static site** when you add a service.
2. Enter a name and drop a folder, a `.zip`, a `.tar.gz` or a single HTML file.
3. Select **Create and publish**. The address then appears on the service page.

For a frontend project, drop the **build output** (usually `dist`, `build` or `out`), not the source code.

### Run one command {#cli}

[Install the CLI and sign in](/docs/cli/install), then run this in your project directory:

```bash
berth publish ./dist --org org_example --project prj_example --name docs
```

`./dist` is the folder to publish and `docs` is the name of the site. The command prints the address once the site is live.

Berth remembers the folder and the site in `.berth/site.json`. To update the site later, run:

```bash
berth publish -m "Update the home page"
```

### Connect a Git repository {#git}

To update the site on every push, choose **Build from Git** when you create it, then pick a repository and branch. Berth builds the project and publishes only the output directory.

The output directory defaults to `dist`. If your project writes somewhere else, such as `build`, enter that name.

Do you already build with GitHub Actions? See [Deploy with the GitHub Action](/docs/cli/action#static).

### Ask your AI tool {#ai-publish}

[Connect Berth to your AI tool](/docs/mcp/connect) (Claude, Cursor, Codex and others), then ask:

```text
Make a pricing calculator page and publish it to the Berth project prj_example.
Name it pricing-calculator and give me the address when it is live.
```

To change it, say something like "make the title larger and update that site". The address stays the same.

- A tool on your computer connected with `berth mcp` can publish a whole folder, up to 256 MiB.
- Over a remote connection the files travel inside the request, up to 1 MiB at a time. That suits small pages.
- **CLI / MCP** at the top right of the site's page has a ready-made prompt to copy.

## Update and roll back {#update}

- **Update the whole site**: drop the files again or run `berth publish`. The new files replace the whole old version, so files you leave out are gone.
- **Change a few words**: open the site's **Files** page, edit there and publish your changes.
- **Replace a few files**: name the files to replace and delete. Everything else stays:

```bash
berth static patch --org org_example --service svc_example \
  --file index.html=./index.html --delete old.css
```

- **Roll back**: open **Deployments**, find an earlier version and roll back to it. Berth keeps the last 5 versions by default.

If publishing fails with `version_conflict`, someone updated the site after you and Berth stopped you from overwriting their work. Look at what changed, combine it with yours and publish again. Use `--force` only if you want to discard their changes.

## Site settings {#settings}

### Refreshing a page gives a 404 {#spa}

In React, Vue and other single-page apps the browser handles the path, so there is no `/about` file on the server. Turn on the **SPA fallback**, or publish with `--spa`, to send unknown paths to the home page. Sites created by upload in the console have it on already.

### Who can see it {#access}

A site is public by default. Anyone with the address can open it.

- **Only your team**: turn on access protection in the project's settings. Visitors then sign in first.
- **Someone outside, for a while**: with protection on, create a share link that expires.
- **Take it down automatically**: set a **site expiry**, or publish with `--ttl 7d`. The address then stops working but the files stay. Extend the expiry to bring the site back.

### Redirects and headers {#rules}

Add them under **Routing rules** in the site's settings, or put `_redirects` and `_headers` files in the folder you publish. New rules take effect on the next publish.

### Your domain and your traffic {#domain}

Add your own domain on the **Domains** page. Berth gets the HTTPS certificate for you. Visits are on the **Analytics** page, with no tracking code in your pages.

## Files that are not web pages {#viewer}

Publish a single Markdown, CSV, JSON or SVG file and Berth makes a page for it: Markdown becomes an article with a table of contents, CSV and JSON become a table, and SVG is shown as an image.

Images, PDFs, audio and video work too. Publish them with `--auto-viewer`.

## When a page needs to save data or call an API {#artifact-site}

A static site runs no program of its own, but there are two ways to add what is missing.

### Save small amounts of data {#state}

This suits checkboxes, review notes and similar small data, with no database to set up. Turn on KV for the project, then turn on **Artifact state** in the site's settings. The page can now read and write:

```js
// Read
const res = await fetch('/_berth/state/review-notes')
const notes = res.ok ? await res.json() : []

// Save
notes.push('Make the title larger')
await fetch('/_berth/state/review-notes', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(notes),
})
```

`review-notes` is a name you choose. The data stays when you publish again.

By default only team members who signed in through access protection can write. If you allow public writes, any visitor can change or delete the data, so keep anything sensitive out of it.

### Call a backend {#proxy}

For a database query or anything that needs a secret, put that part in a regular service or a Worker and add a **service proxy** in the site's settings. If `/api/` points to your API service, the page can call `fetch('/api/orders')` with no cross-origin problems, and the API service needs no public domain.

When the site is public, that API is public too, so it must still check permissions itself.

Never put a secret in the files of the site. Every visitor can read them.

## Publish from a sandbox {#sandbox}

A page or report that an AI tool made in an [isolated sandbox](/docs/apps/sandboxes) can go live without downloading it first:

```bash
berth sandbox publish --org org_example --sandbox sbx_example \
  --path /home/user/dist --project prj_example --name quarterly-report --wait
```

To update an existing site, use `--service svc_example` in place of `--project` and `--name`. The files from the sandbox replace the whole site.

## Limits and defaults {#limits}

| Item | Value |
|---|---|
| One file | Up to 32 MiB |
| One publish | Up to 256 MiB and 20,000 files |
| Editing in the console | Text files up to 4 MiB |
| Pages made for you from a file | Source file up to 256 KiB |
| Versions kept | 5 by default, 1 to 50 |
| Expiry | Up to 365 days, none by default |
| Sites per team | 100 by default |
| Storage per team | 1024 MiB by default |
| Saved page data | 64 KiB per value; 60 reads and 20 writes a minute per visitor IP |
| Service proxies | Up to 10 |

List files you do not want to publish in `.berthignore`, which works much like `.gitignore`. `.git` and `.berth` are always skipped.

Static sites use none of your team's CPU, memory or service count.

## Read more {#related}

- [All berth static commands](/docs/commands) (search for `static`)
- [Full technical reference](https://github.com/evumi/berth/blob/main/docs/STATIC-SITES.md): bundle format, storage, MCP parameters and API details
