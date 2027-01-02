# Third-Party Notices

Berth is licensed under the Apache License, Version 2.0 (see `LICENSE`), while
client SDKs under `sdk/` are licensed under the MIT License (see each SDK's
`LICENSE`). Berth builds upon and integrates with third-party open-source
software, fonts, datasets, and optional container images. Their notices and
licensing notes are summarized below.

---

## 1. Go Dependencies with Upstream `NOTICE` Files (Apache-2.0)

In accordance with Section 4(d) of the Apache License, Version 2.0, the
following notices from upstream Go modules are preserved:

- **`github.com/aws/aws-sdk-go-v2`**
  - AWS SDK for Go — Copyright 2015 Amazon.com, Inc. or its affiliates. All Rights Reserved.
  - Copyright 2014-2015 Stripe, Inc.
- **`github.com/aws/smithy-go`**
  - Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
- **`github.com/compose-spec/compose-go/v2`**
  - The Compose Specification — Copyright 2020 The Compose Specification Authors.
- **`github.com/containerd/containerd/v2`**
  - Docker — Copyright 2012-2015 Docker, Inc. This product includes software developed at Docker, Inc. (https://www.docker.com).
- **`github.com/containerd/stargz-snapshotter`**
  - Apache License 2.0; includes BSD-3-Clause subcomponents from Container Registry Filesystem Project (Copyright 2019 The Go Authors; Copyright 2019 Google LLC).
- **`github.com/corazawaf/coraza/v3`**
  - Apache License 2.0. A modified copy is in `third_party/coraza`; its `README.md` states the changes.
- **`github.com/coreos/go-oidc/v3`**
  - CoreOS Project — Copyright 2014 CoreOS, Inc. This product includes software developed at CoreOS, Inc.
- **`github.com/docker/cli`**
  - Docker — Copyright 2012-2017 Docker, Inc. This product includes software developed at Docker, Inc. (https://www.docker.com) and `github.com/creack/pty` (MIT License, Keith Rarick).
- **`github.com/minio/minio-go/v7`**
  - MinIO Cloud Storage — Copyright 2014-2020 MinIO, Inc. This product includes software developed at MinIO, Inc. (https://min.io/).
- **`github.com/moby/patternmatcher`**
  - Docker — Copyright 2012-2017 Docker, Inc. This product includes software developed at Docker, Inc. (https://www.docker.com).
- **`github.com/moby/profiles`** (the default seccomp profile, copied unmodified to `internal/agent/docker/seccomp_default.json`)
  - Copyright 2012-2017 Docker, Inc. and the Moby contributors (Apache License 2.0).
- **`github.com/pb33f/go-yaml`** and **`go.yaml.in/yaml/v4`**
  - Apache License 2.0 (Copyright 2011-2019 Canonical Ltd; Copyright 2025 The go-yaml Project Contributors); `internal/libyaml/*` ported from libyaml under MIT License (Copyright 2006-2010 Kirill Simonov).
- **`github.com/skeema/knownhosts`**
  - Copyright 2025 Skeema LLC and the Skeema Knownhosts authors (Apache License 2.0).
- **`github.com/zitadel/oidc/v3`**
  - Copyright The zitadel/oidc Contributors (Apache License 2.0).
- **`go.yaml.in/yaml/v3`**, **`gopkg.in/yaml.v2`**, **`gopkg.in/yaml.v3`**
  - Copyright 2011-2016 Canonical Ltd (Apache License 2.0).
- **`google.golang.org/grpc`**
  - Copyright 2014 gRPC authors (Apache License 2.0).

## 2. Weak-Copyleft Go Dependencies (MPL-2.0)

Berth depends on unmodified upstream versions of the following MPL-2.0 modules
(source code is available from each upstream repository):

- `github.com/go-sql-driver/mysql` — https://github.com/go-sql-driver/mysql
- `github.com/hashicorp/go-cleanhttp` — https://github.com/hashicorp/go-cleanhttp
- `github.com/hashicorp/golang-lru/v2` — https://github.com/hashicorp/golang-lru
- `github.com/letsencrypt/challtestsrv` (test dependency) — https://github.com/letsencrypt/challtestsrv
- `github.com/letsencrypt/pebble/v2` (test dependency) — https://github.com/letsencrypt/pebble
- `pgregory.net/rapid` (test dependency) — https://github.com/flyingmutant/rapid

## 3. Bundled Web Fonts (SIL OFL 1.1)

The Berth web UI bundles Latin WOFF2 webfont subsets in `web/src/fonts/` and
ships the full license text in `web/public/fonts/OFL.txt` (served at
`/fonts/OFL.txt` by `berth-panel`):

- **Onest** (`onest-latin-wght.woff2`) — Copyright 2021 The Onest Project Authors (https://github.com/simpals/onest), SIL Open Font License 1.1.
- **Lato** (`lato-latin-400.woff2`, `lato-latin-700.woff2`) — Copyright (c) 2010-2011 by tyPoland Lukasz Dziedzic with Reserved Font Name "Lato", SIL Open Font License 1.1.
- **Geist Mono** (`geist-mono-latin-wght.woff2`) — Copyright 2024 The Geist Project Authors (https://github.com/vercel/geist-font), SIL Open Font License 1.1.

## 4. Geolocation Dataset (CC BY 4.0)

When Geo Routing is enabled, Berth ingress nodes download the free **DB-IP Lite**
IP-to-Country and IP-to-City databases from [DB-IP](https://db-ip.com), licensed
under the [Creative Commons Attribution 4.0 International License (CC BY 4.0)](https://creativecommons.org/licenses/by/4.0/).

## 5. Third-Party Container Images Pulled at Runtime

Berth itself does not bundle or redistribute these images, and pulling them at
runtime does not alter Berth's Apache-2.0 license. Operators deploying optional
databases, storage engines, or sandbox templates should note each upstream
image's license:

| Component | Upstream Image | Upstream License | Notes |
|---|---|---|---|
| Managed Redis (default for `redis` kind) | `redis:7.4.11-alpine`, `redis:8.4.8-alpine` | RSALv2 / SSPLv1 (8.x also AGPL-3.0) | Permissively licensed `valkey/valkey` (BSD-3-Clause) is available in the same database catalog (`valkey-9`, `valkey-8`) and is used by Berth's internal platform KV/Queue services. |
| Managed MySQL | `mysql:8.4.13`, `mysql:8.0.46` | GPL-2.0 | Standard upstream Docker image. |
| Managed MongoDB | `mongo:8.0.34`, `mongo:7.0.48` | SSPLv1 | Source-available upstream image. |
| Managed PostgreSQL | `postgres:15–18-alpine` | PostgreSQL License | OSI-approved permissive license. |
| Managed libSQL | `ghcr.io/tursodatabase/libsql-server` | MIT | OSI-approved permissive license. |
| Platform Object Storage | `vaults3/vaults3` | AGPL-3.0 | Unmodified upstream S3-compatible object storage container. |
| Sandbox AI Agent Templates | `docker/sandbox-templates:claude-code-minimal`, `docker/sandbox-templates:codex` | Docker / third-party vendor terms | Optional sandbox templates; open Linux & runtime images (`alpine`, `debian`, `ubuntu`, `python`, `node`, `bun`, `go`, `rust`, `code-interpreter`) are also included. |

### Images built and published by this repository

Unlike the images above, `images/sandbox-bosun` packages third-party programs, unmodified, from
their official releases. Each image carries the license texts under `/usr/local/share/licenses/`.
They are separate programs that Berth starts in a sandbox; Berth itself stays Apache-2.0.

| Image | Program | License | Source |
|---|---|---|---|
| `ghcr.io/evumi/berth-sandbox-bosun-claude-code`, `ghcr.io/evumi/berth-sandbox-bosun-codex` | Bosun | AGPL-3.0-only | https://github.com/bosun-hq/bosun, at the tag in `/usr/local/share/licenses/bosun/SOURCE` |
| Not in an image: machines of `ghcr.io/evumi/berth-sandbox-bosun-claude-code` download the latest version from Anthropic's npm package when they start | Claude Code | Proprietary, © Anthropic PBC. Not open source; use is subject to [Anthropic's legal agreements](https://code.claude.com/docs/en/legal-and-compliance) | npm `@anthropic-ai/claude-code-linux-x64` |
| `ghcr.io/evumi/berth-sandbox-bosun-codex` | Codex CLI (without its voice component) | Apache-2.0 | https://github.com/openai/codex, at the tag `rust-v` and the version `codex --version` prints |

Both images are based on `ubuntu:24.04`, whose packages keep their own licenses
(`/usr/share/doc/*/copyright`).

## 6. Markdown Renderer

Berth Edge includes `github.com/yuin/goldmark`.

MIT License

Copyright (c) 2019 Yusuke Inuzuka

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
