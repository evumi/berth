#!/usr/bin/env python3
"""Static dependency-graph & TanStack Router selector for web/e2e/*.spec.ts.

Maps changed files under `web/` (plus `docsgen/` and `sdk/js-berth/`) to the
subset of Playwright mock specs in `web/e2e/*.spec.ts` that exercise affected
routes or components, and dynamically scales shard count (1-3 shards).

Supports three execution modes (`--mode` or `WEB_E2E_SCOPE_MODE`):
- `enforce`: run only the selected specs with dynamically scaled shards.
- `shadow`: log the selection and projected savings to Job Summary, but still
  run all specs across 3 shards (zero skip risk while calibrating).
- `full`: run all specs across 3 shards.

Fail-closed guarantees:
- Shared app shell, router, CSS, global mock/i18n barrels, build/Playwright
  config, `sdk/js-berth/**`, or any untraceable non-test `web/src/**` file
  falls back to all specs.
- Pure unit-test edits (`web/src/**/*.test.*`) select 0 E2E specs.
"""

from __future__ import annotations

import argparse
from collections import defaultdict, deque
from dataclasses import dataclass, field
import json
import os
from pathlib import Path
import re
import sys
from typing import Iterable

# Files whose modification directly forces all mock Playwright E2E specs.
GLOBAL_WEB_TRIGGERS = frozenset({
    "web/package.json",
    "web/pnpm-lock.yaml",
    "web/vite.config.ts",
    "web/playwright.config.ts",
    "web/tsconfig.json",
    "web/src/router.tsx",
    "web/src/styles.css",
    "web/src/routeTree.gen.ts",
    "web/src/routes/__root.tsx",
    "web/src/routes/o.$org.tsx",
    "web/src/lib/api.ts",
    "web/src/lib/types.ts",
    "web/src/components/shell.tsx",
    "web/src/mock/server.ts",
    "web/src/mock/fixtures.ts",
    "web/src/i18n/index.tsx",
    "web/src/i18n/en.ts",
    "web/src/i18n/zh.ts",
    "web/e2e/select.ts",
    ".github/workflows/web-e2e.yml",
    "scripts/ci/select_web_e2e.py",
})

# Barrel aggregators: editing them directly triggers full E2E (above), but BFS
# from a domain sub-module does NOT explode through them.
BARREL_AGGREGATORS = frozenset({
    "web/src/mock/server.ts",
    "web/src/i18n/en.ts",
    "web/src/i18n/zh.ts",
    "web/src/i18n/index.tsx",
})

# Routes whose modification affects virtually every page.
GLOBAL_ROUTES = frozenset({
    "web/src/routes/__root.tsx",
    "web/src/routes/o.$org.tsx",
})

# Explicit route hints for domain-specific mock and i18n sub-modules whose only
# static importer is a barrel aggregator (`mock/server.ts`, `i18n/en.ts`, `i18n/zh.ts`).
# Unmapped sub-modules fail closed to a full E2E run.
DOMAIN_SUBMODULE_ROUTES: dict[str, tuple[str, ...]] = {
    "accounts": (
        "web/src/routes/o.$org.account.tsx",
        "web/src/routes/login.tsx",
        "web/src/routes/register.tsx",
        "web/src/routes/setup.tsx",
    ),
    "alerts": (
        "web/src/routes/o.$org.alerts.tsx",
        "web/src/routes/o.$org.uptime.tsx",
        "web/src/routes/o.$org.settings.notifications.tsx",
    ),
    "analytics": (
        "web/src/routes/o.$org.settings.analytics.tsx",
        "web/src/routes/o.$org.projects.$project.analytics.tsx",
        "web/src/routes/o.$org.services.$service.analytics.tsx",
    ),
    "capability-scope": (
        "web/src/routes/o.$org.projects.$project.kv.tsx",
        "web/src/routes/o.$org.projects.$project.queues.tsx",
        "web/src/routes/o.$org.projects.$project.cron.tsx",
        "web/src/routes/o.$org.projects.$project.d2.tsx",
        "web/src/routes/o.$org.projects.$project.storage.tsx",
        "web/src/routes/o.$org.projects.$project.functions.tsx",
    ),
    "certificates": (
        "web/src/routes/o.$org.settings.platform.tsx",
        "web/src/routes/o.$org.settings.https.tsx",
        "web/src/routes/o.$org.projects.$project.settings.https.tsx",
    ),
    "ci": (
        "web/src/routes/o.$org.settings.machine-tokens.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "cli-auth": (
        "web/src/routes/cli.authorize.tsx",
        "web/src/routes/o.$org.account.tsx",
    ),
    "d2": (
        "web/src/routes/o.$org.projects.$project.d2.tsx",
        "web/src/routes/o.$org.projects.$project.settings.capabilities.tsx",
    ),
    "database-catalog": (
        "web/src/routes/o.$org.projects.$project.database.tsx",
        "web/src/routes/o.$org.projects.$project.new.tsx",
    ),
    "db-import": (
        "web/src/routes/o.$org.services.$service.data.tsx",
        "web/src/routes/o.$org.services.$service.backups.tsx",
    ),
    "db-options": (
        "web/src/routes/o.$org.projects.$project.database.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "db-promote": (
        "web/src/routes/o.$org.services.$service.settings.tsx",
        "web/src/routes/o.$org.services.$service.connection.tsx",
    ),
    "docs": (
        "web/src/routes/docs.tsx",
        "web/src/routes/docs.index.tsx",
        "web/src/routes/docs.$.tsx",
    ),
    "domain-dns": (
        "web/src/routes/o.$org.services.$service.domains.tsx",
        "web/src/routes/o.$org.settings.platform.tsx",
    ),
    "edge-cache": (
        "web/src/routes/o.$org.edge.tsx",
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "edge-logs": (
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.edge.tsx",
    ),
    "edge-overview": (
        "web/src/routes/o.$org.edge.tsx",
        "web/src/routes/o.$org.plugins.tsx",
    ),
    "extensions": (
        "web/src/routes/o.$org.plugins.tsx",
        "web/src/routes/o.$org.projects.$project.settings.extensions.tsx",
        "web/src/routes/o.$org.edge.tsx",
    ),
    "geo": (
        "web/src/routes/o.$org.plugins.tsx",
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
        "web/src/routes/o.$org.settings.system.tsx",
    ),
    "git": (
        "web/src/routes/o.$org.settings.git.tsx",
        "web/src/routes/o.$org.projects.$project.new.tsx",
    ),
    "git-connections": (
        "web/src/routes/o.$org.settings.git.tsx",
        "web/src/routes/o.$org.projects.$project.new.tsx",
    ),
    "ingress": (
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.settings.platform.tsx",
    ),
    "kv-cells": (
        "web/src/routes/o.$org.projects.$project.kv.tsx",
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "landing": (
        "web/src/routes/index.tsx",
    ),
    "log-history": (
        "web/src/routes/o.$org.settings.log-drains.tsx",
        "web/src/routes/o.$org.services.$service.logs.tsx",
    ),
    "moe": (
        "web/src/routes/o.$org.plugins.tsx",
        "web/src/routes/o.$org.projects.$project.settings.extensions.tsx",
    ),
    "node-charts": (
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "node-charts-text": (
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "node-cleanup": (
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.settings.system.tsx",
    ),
    "node-memory": (
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "node-migration": (
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "org-variables": (
        "web/src/routes/o.$org.settings.variables.tsx",
        "web/src/routes/o.$org.services.$service.variables.tsx",
    ),
    "org-variables-text": (
        "web/src/routes/o.$org.settings.variables.tsx",
        "web/src/routes/o.$org.services.$service.variables.tsx",
    ),
    "otel": (
        "web/src/routes/o.$org.projects.$project.otel.tsx",
        "web/src/routes/o.$org.services.$service.otel.tsx",
    ),
    "panel-move": (
        "web/src/routes/o.$org.settings.system.tsx",
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "pitr": (
        "web/src/routes/o.$org.services.$service.backups.tsx",
        "web/src/routes/o.$org.settings.backups.tsx",
    ),
    "regions": (
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.projects.$project.new.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "release": (
        "web/src/routes/o.$org.settings.release.tsx",
        "web/src/routes/o.$org.projects.$project.settings.release.tsx",
        "web/src/routes/o.$org.approvals.$deployment.tsx",
    ),
    "release-time": (
        "web/src/routes/o.$org.settings.release.tsx",
        "web/src/routes/o.$org.projects.$project.settings.release.tsx",
    ),
    "resources": (
        "web/src/routes/o.$org.nodes.tsx",
        "web/src/routes/o.$org.projects.$project.new.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
        "web/src/routes/o.$org.settings.index.tsx",
    ),
    "security": (
        "web/src/routes/o.$org.account.tsx",
        "web/src/routes/o.$org.settings.system.tsx",
        "web/src/routes/login.tsx",
    ),
    "service-kind": (
        "web/src/routes/o.$org.projects.$project.new.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "static-site": (
        "web/src/routes/o.$org.projects.$project.new.tsx",
        "web/src/routes/o.$org.services.$service.index.tsx",
        "web/src/routes/o.$org.services.$service.settings.tsx",
    ),
    "status-pages": (
        "web/src/routes/status.$slug.tsx",
        "web/src/routes/o.$org.uptime.tsx",
    ),
    "storage": (
        "web/src/routes/o.$org.projects.$project.storage.tsx",
        "web/src/routes/o.$org.projects.$project.settings.capabilities.tsx",
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "storage-cluster": (
        "web/src/routes/o.$org.projects.$project.storage.tsx",
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "system-storage": (
        "web/src/routes/o.$org.settings.system.tsx",
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "telegram-widget": (
        "web/src/routes/o.$org.settings.notifications.tsx",
    ),
    "transfer": (
        "web/src/routes/o.$org.import.tsx",
        "web/src/routes/o.$org.projects.$project.settings.index.tsx",
    ),
    "two-factor": (
        "web/src/routes/login.tsx",
        "web/src/routes/o.$org.account.tsx",
        "web/src/routes/o.$org.settings.system.tsx",
    ),
    "valkey-cells": (
        "web/src/routes/o.$org.projects.$project.kv.tsx",
        "web/src/routes/o.$org.projects.$project.queues.tsx",
        "web/src/routes/o.$org.nodes.tsx",
    ),
    "waf": (
        "web/src/routes/o.$org.edge.tsx",
        "web/src/routes/o.$org.plugins.tsx",
        "web/src/routes/o.$org.projects.$project.settings.previews.tsx",
    ),
    "waf-presets": (
        "web/src/routes/o.$org.edge.tsx",
        "web/src/routes/o.$org.plugins.tsx",
        "web/src/routes/o.$org.projects.$project.settings.previews.tsx",
    ),
    "waf-rules": (
        "web/src/routes/o.$org.edge.tsx",
        "web/src/routes/o.$org.plugins.tsx",
        "web/src/routes/o.$org.projects.$project.settings.previews.tsx",
    ),
    "worker": (
        "web/src/routes/o.$org.projects.$project.functions.tsx",
        "web/src/routes/o.$org.projects.$project.new.tsx",
        "web/src/routes/o.$org.services.$service.index.tsx",
    ),
    "worker-app": (
        "web/src/routes/o.$org.projects.$project.functions.tsx",
    ),
}

SOURCE_EXTS = (".ts", ".tsx", ".js", ".jsx", ".mjs", ".css")
IMPORT_RE = re.compile(
    r"""(?:import|export)\s+(?:[^'"]*?\s+from\s+)?['"]([^'"]+)['"]"""
    r"""|import\(\s*['"]([^'"]+)['"]\s*\)"""
    r"""|@import\s+['"]([^'"]+)['"]""",
    re.S,
)
CONST_STR_RE = re.compile(r"""\bconst\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:'([^'\n]+)'|"([^"\n]+)"|`([^`\n]+)`)""")
FOR_OF_ARRAY_RE = re.compile(r"""\bfor\s*\(\s*const\s+([A-Za-z_][A-Za-z0-9_]*)\s+of\s+\[([^\]]+)\]""")
STRING_ANY_RE = re.compile(r"""'([^'\n]+)'|"([^"\n]+)"|`([^`\n]+)`""")
TO_HAVE_URL_REGEX_RE = re.compile(r"""toHaveURL\(\s*/([^/\n]*(?:\\/[^/\n]*)+)/[a-z]*\s*\)""")
TEMPLATE_VAR_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}")
ANY_TEMPLATE_EXPR_RE = re.compile(r"\$\{[^}]+\}")
SAFE_SPEC_RE = re.compile(r"^e2e/[A-Za-z0-9_.-]+\.spec\.ts$")

# If a single file's reverse imports reach more than half the routes, treat as shared infra -> full.
MAX_ROUTE_FANOUT_RATIO = 0.50


@dataclass
class WebGraph:
    root: Path
    source_files: set[str]
    routes: dict[str, re.Pattern[str]]  # route_file -> compiled URL regex
    rdeps: dict[str, set[str]]  # dep_file -> {importer_file}
    specs: dict[str, set[str]]  # e2e/<name>.spec.ts -> extracted URL paths


def _is_unit_test_file(rel_path: str) -> bool:
    name = os.path.basename(rel_path)
    return ".test." in name or ".spec." in name


def _resolve_import(importer: str, spec: str, source_files: set[str]) -> str | None:
    if spec.startswith("@/"):
        base = "web/src/" + spec[2:]
    elif spec.startswith("./") or spec.startswith("../"):
        base = os.path.normpath(os.path.join(os.path.dirname(importer), spec)).replace(os.sep, "/")
    else:
        return None

    candidates = [base]
    for ext in SOURCE_EXTS:
        candidates.append(base + ext)
    for ext in (".ts", ".tsx", ".js", ".jsx", ".mjs"):
        candidates.append(base + "/index" + ext)
    for cand in candidates:
        if cand in source_files:
            return cand
    return None


def compile_route_pattern(route_file: str, all_route_stems: set[str]) -> re.Pattern[str]:
    stem = os.path.basename(route_file)
    if stem.endswith(".tsx"):
        stem = stem[:-4]
    elif stem.endswith(".ts"):
        stem = stem[:-3]

    if stem in ("__root", "o.$org"):
        return re.compile(r"^/.*$")
    if stem == "index":
        return re.compile(r"^/$")

    is_layout = any(other.startswith(stem + ".") for other in all_route_stems if other != stem)
    parts = stem.split(".")
    is_index = parts[-1] == "index"
    if is_index:
        parts = parts[:-1]

    regex_parts: list[str] = []
    for seg in parts:
        if seg == "$":
            regex_parts.append(".+")
        elif seg.startswith("$"):
            regex_parts.append("[^/]+")
        else:
            regex_parts.append(re.escape(seg))

    path_rx = "/" + "/".join(regex_parts) if regex_parts else "/"
    if is_layout:
        return re.compile(rf"^{path_rx}(?:/.*)?$")
    if is_index:
        return re.compile(rf"^{path_rx}/?$")
    return re.compile(rf"^{path_rx}$")


def _clean_url_candidate(raw: str) -> str | None:
    if not raw.startswith("/"):
        return None
    path = raw.split("?", 1)[0].split("#", 1)[0].rstrip("$")
    if not path or path.startswith(("/src/", "/api/", "/assets/", "/tmp/")):
        return None
    normalized = ANY_TEMPLATE_EXPR_RE.sub("_dyn", path)
    if normalized != "/" and normalized.endswith("/"):
        normalized = normalized.rstrip("/")
    if any(ch in normalized for ch in (" ", "\t", "(", ")", "[", "]", "\\", "*")):
        return None
    return normalized


def extract_spec_urls(spec_text: str) -> set[str]:
    """Extract normalized URL path strings referenced by a Playwright spec."""
    # Gather simple const string / template assignments (e.g. const ORG = '/o/org_harbor').
    consts: dict[str, str] = {}
    for m in CONST_STR_RE.finditer(spec_text):
        name = m.group(1)
        val = m.group(2) if m.group(2) is not None else (m.group(3) if m.group(3) is not None else m.group(4))
        if val and ("/" in val or "${" in val):
            consts[name] = val

    # Gather literal array loops like `for (const name of ['kv', 'queues', 'cron'])`.
    loop_values: dict[str, list[str]] = defaultdict(list)
    for m in FOR_OF_ARRAY_RE.finditer(spec_text):
        var = m.group(1)
        for item_m in STRING_ANY_RE.finditer(m.group(2)):
            item = item_m.group(1) if item_m.group(1) is not None else (
                item_m.group(2) if item_m.group(2) is not None else item_m.group(3)
            )
            if item and len(item) <= 64 and "\n" not in item:
                loop_values[var].append(item)

    # Iteratively expand const templates up to 4 hops.
    for _ in range(4):
        changed = False
        for k, v in list(consts.items()):
            nv = TEMPLATE_VAR_RE.sub(lambda mm: consts.get(mm.group(1), mm.group(0)), v)
            if nv != v:
                consts[k] = nv
                changed = True
        if not changed:
            break

    urls: set[str] = set()
    for m in STRING_ANY_RE.finditer(spec_text):
        raw = m.group(1) if m.group(1) is not None else (m.group(2) if m.group(2) is not None else m.group(3))
        if not raw or ("/" not in raw and "${" not in raw):
            continue
        expanded = TEMPLATE_VAR_RE.sub(lambda mm: consts.get(mm.group(1), mm.group(0)), raw)
        if not expanded.startswith("/"):
            continue
        # If the string still references a known `for (const v of [...])` loop variable, expand each value.
        remaining_vars = [v for v in TEMPLATE_VAR_RE.findall(expanded) if v in loop_values]
        if remaining_vars:
            var = remaining_vars[0]
            for val in loop_values[var]:
                subbed = expanded.replace(f"${{{var}}}", val)
                cleaned = _clean_url_candidate(subbed)
                if cleaned:
                    urls.add(cleaned)
        cleaned = _clean_url_candidate(expanded)
        if cleaned:
            urls.add(cleaned)

    # Also capture regex URL assertions like `expect(page).toHaveURL(/\/docs\/cli\/install$/)`.
    for m in TO_HAVE_URL_REGEX_RE.finditer(spec_text):
        raw_rx = m.group(1).lstrip("^").rstrip("$").replace(r"\/", "/")
        if raw_rx.startswith("/"):
            cleaned = _clean_url_candidate(raw_rx)
            if cleaned:
                urls.add(cleaned)

    return urls


def build_web_graph(root: Path) -> WebGraph:
    root = root.resolve()
    src_root = root / "web" / "src"
    e2e_root = root / "web" / "e2e"

    source_files: set[str] = set()
    if src_root.is_dir():
        for dirpath, dirnames, filenames in os.walk(src_root):
            dirnames[:] = [d for d in sorted(dirnames) if not d.startswith(".")]
            for fname in sorted(filenames):
                if not fname.endswith(SOURCE_EXTS):
                    continue
                rel = os.path.relpath(os.path.join(dirpath, fname), root).replace(os.sep, "/")
                if _is_unit_test_file(rel):
                    continue
                source_files.add(rel)

    # Build reverse import graph.
    rdeps: dict[str, set[str]] = defaultdict(set)
    for rel in sorted(source_files):
        try:
            text = (root / rel).read_text(encoding="utf-8", errors="ignore")
        except OSError:
            continue
        for m in IMPORT_RE.finditer(text):
            spec = m.group(1) or m.group(2) or m.group(3)
            if not spec:
                continue
            target = _resolve_import(rel, spec, source_files)
            if target and target != rel:
                rdeps[target].add(rel)

    # Compile TanStack Router route patterns.
    route_files = sorted(f for f in source_files if f.startswith("web/src/routes/") and f.endswith(".tsx"))
    stems = {os.path.basename(f)[:-4] for f in route_files}
    routes = {rf: compile_route_pattern(rf, stems) for rf in route_files}

    # Index Playwright mock specs.
    specs: dict[str, set[str]] = {}
    if e2e_root.is_dir():
        for p in sorted(e2e_root.glob("*.spec.ts")):
            rel_spec = "e2e/" + p.name
            try:
                text = p.read_text(encoding="utf-8", errors="ignore")
            except OSError:
                continue
            specs[rel_spec] = extract_spec_urls(text)

    return WebGraph(
        root=root,
        source_files=source_files,
        routes=routes,
        rdeps=dict(rdeps),
        specs=specs,
    )


def _scale_shards(spec_count: int) -> list[int]:
    if spec_count <= 0:
        return []
    if spec_count <= 10:
        return [1]
    if spec_count <= 26:
        return [1, 2]
    return [1, 2, 3]


def _affected_routes_for_file(rel_file: str, graph: WebGraph) -> tuple[set[str], bool]:
    """Return (affected_routes, hit_global_or_high_fanout)."""
    routes_hit: set[str] = set()

    # Check domain mock / i18n sub-modules without exploding through barrel files.
    if rel_file.startswith(("web/src/mock/", "web/src/i18n/")) and rel_file not in BARREL_AGGREGATORS:
        stem = os.path.splitext(os.path.basename(rel_file))[0]
        if stem in DOMAIN_SUBMODULE_ROUTES:
            for rf in DOMAIN_SUBMODULE_ROUTES[stem]:
                if rf in graph.routes:
                    routes_hit.add(rf)

    # Reverse import BFS, halting traversal across barrel aggregators.
    visited: set[str] = {rel_file}
    q: deque[str] = deque([rel_file])
    while q:
        cur = q.popleft()
        if cur in GLOBAL_ROUTES:
            return routes_hit, True
        if cur in graph.routes:
            routes_hit.add(cur)
        for nxt in sorted(graph.rdeps.get(cur, ())):
            if nxt in BARREL_AGGREGATORS:
                continue
            if nxt not in visited:
                visited.add(nxt)
                q.append(nxt)

    non_global_route_count = max(1, len(graph.routes) - len(GLOBAL_ROUTES))
    if len(routes_hit) / non_global_route_count > MAX_ROUTE_FANOUT_RATIO:
        return routes_hit, True
    return routes_hit, False


def select_web_e2e(
    changed_files: Iterable[str],
    graph: WebGraph,
    mode: str = "enforce",
    force_full: bool = False,
) -> dict:
    if mode not in ("enforce", "shadow", "full"):
        mode = "enforce"

    all_specs = sorted(graph.specs.keys())
    normalized = [f.strip().lstrip("./").replace("\\", "/") for f in changed_files if f and f.strip()]

    # Filter to files that can possibly affect web mock E2E.
    relevant = [
        f
        for f in normalized
        if f.startswith(("web/", "sdk/js-berth/src/", "docsgen/"))
        or f in (
            "sdk/js-berth/package.json",
            ".github/workflows/web-e2e.yml",
            "scripts/ci/select_web_e2e.py",
            "internal/panel/notify/widget.html",
        )
    ]

    full_reason = ""
    if force_full:
        full_reason = "force_full requested"
    elif mode == "full" and relevant:
        full_reason = "WEB_E2E_SCOPE_MODE=full"
    elif not relevant:
        return {
            "run": False,
            "mode": mode,
            "full": False,
            "reason": "no web E2E relevant files changed",
            "total_specs": len(all_specs),
            "selected_count": 0,
            "selected_specs": [],
            "effective_specs": [],
            "affected_routes": [],
            "shards": [],
            "shard_total": 0,
        }

    direct_specs: set[str] = set()
    affected_routes: set[str] = set()
    untraceable_files: list[str] = []

    if not full_reason:
        for f in relevant:
            if f in GLOBAL_WEB_TRIGGERS or f.startswith("sdk/js-berth/src/") or f == "sdk/js-berth/package.json":
                full_reason = f"global web trigger changed: {f}"
                break
            if f == "internal/panel/notify/widget.html":
                if "web/src/routes/o.$org.settings.notifications.tsx" in graph.routes:
                    affected_routes.add("web/src/routes/o.$org.settings.notifications.tsx")
                continue
            if f.startswith("docsgen/"):
                for rf in ("web/src/routes/docs.tsx", "web/src/routes/docs.index.tsx", "web/src/routes/docs.$.tsx"):
                    if rf in graph.routes:
                        affected_routes.add(rf)
                continue
            if f.startswith("web/e2e/") and f.endswith(".spec.ts"):
                spec_rel = f[len("web/") :]
                if spec_rel in graph.specs:
                    direct_specs.add(spec_rel)
                continue
            if f.startswith(("web/e2e-real/", "web/toolbar/", "web/screenshots/")):
                continue
            if f.startswith("web/scripts/"):
                if "formatter" in f:
                    if "e2e/formatter-assets.spec.ts" in graph.specs:
                        direct_specs.add("e2e/formatter-assets.spec.ts")
                elif "worker-types" in f:
                    if "web/src/routes/o.$org.projects.$project.functions.tsx" in graph.routes:
                        affected_routes.add("web/src/routes/o.$org.projects.$project.functions.tsx")
                elif not _is_unit_test_file(f):
                    full_reason = f"web build script changed: {f}"
                    break
                continue
            if f.startswith("web/src/"):
                if _is_unit_test_file(f):
                    continue
                if f not in graph.source_files:
                    if f.endswith(SOURCE_EXTS):
                        untraceable_files.append(f)
                    continue
                routes_hit, is_global = _affected_routes_for_file(f, graph)
                if is_global:
                    full_reason = f"shared web dependency reaches global shell/high route fanout: {f}"
                    break
                if not routes_hit:
                    untraceable_files.append(f)
                else:
                    affected_routes.update(routes_hit)
                continue
            if f.startswith("web/public/"):
                continue

        if not full_reason and untraceable_files:
            full_reason = f"untraceable web/src file(s) changed: {', '.join(untraceable_files[:5])}"

    if full_reason:
        selected_specs = all_specs
        is_full = True
    else:
        matched_specs = set(direct_specs)
        for rf in affected_routes:
            pat = graph.routes.get(rf)
            if not pat:
                continue
            for spec_name, urls in graph.specs.items():
                if any(pat.match(u) for u in urls):
                    matched_specs.add(spec_name)
        selected_specs = sorted(matched_specs)
        is_full = len(selected_specs) == len(all_specs) and len(all_specs) > 0

    for sp in selected_specs:
        if not SAFE_SPEC_RE.fullmatch(sp):
            raise ValueError(f"unsafe spec path: {sp!r}")

    # In shadow mode, compute exact selection for reporting, but execute all specs.
    if mode == "shadow":
        effective_specs = all_specs if (selected_specs or is_full) else []
        effective_full = bool(effective_specs)
    else:
        effective_specs = selected_specs
        effective_full = is_full

    shards = _scale_shards(len(effective_specs))
    run = len(effective_specs) > 0

    reason = full_reason or (
        f"static route selection ({len(selected_specs)}/{len(all_specs)} specs from {len(affected_routes)} routes)"
        if selected_specs
        else (
            f"affected route(s) have no mock E2E spec coverage ({len(affected_routes)} routes)"
            if affected_routes
            else "web unit-test/non-E2E changes only"
        )
    )

    return {
        "run": run,
        "mode": mode,
        "full": effective_full,
        "selected_full": is_full,
        "reason": reason,
        "total_specs": len(all_specs),
        "selected_count": len(selected_specs),
        "selected_specs": selected_specs,
        "effective_count": len(effective_specs),
        "effective_specs": effective_specs,
        "affected_routes": sorted(affected_routes),
        "shards": shards,
        "shard_total": len(shards),
    }


def format_summary_markdown(result: dict) -> str:
    lines = [
        "### Web E2E Scope Selection",
        "",
        f"- **Mode**: `{result['mode']}`",
        f"- **Run**: `{result['run']}` (`full={result['full']}`)",
        f"- **Reason**: {result['reason']}",
        f"- **Selected specs**: `{result['selected_count']} / {result['total_specs']}`"
        + (
            f" (shadow mode executing all `{result['effective_count']}` across `{result['shard_total']}` shards)"
            if result["mode"] == "shadow" and result["run"]
            else f" across `{result['shard_total']}` shard(s)"
        ),
    ]
    if result["affected_routes"]:
        preview = ", ".join(f"`{os.path.basename(r)}`" for r in result["affected_routes"][:12])
        more = f" (+{len(result['affected_routes']) - 12} more)" if len(result["affected_routes"]) > 12 else ""
        lines.append(f"- **Affected routes**: {preview}{more}")
    if result["selected_specs"] and not result.get("selected_full"):
        preview = ", ".join(f"`{s}`" for s in result["selected_specs"][:15])
        more = f" (+{len(result['selected_specs']) - 15} more)" if len(result["selected_specs"]) > 15 else ""
        lines.append(f"- **Matched specs**: {preview}{more}")
    return "\n".join(lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Select affected Playwright mock specs via static web graph.")
    parser.add_argument("--root", default=".", help="Repository root directory")
    parser.add_argument("--mode", default=os.environ.get("WEB_E2E_SCOPE_MODE", "enforce"), help="enforce|shadow|full")
    parser.add_argument("--all", action="store_true", help="Force full E2E spec suite")
    parser.add_argument("--files", nargs="*", default=[], help="Changed repository-relative file paths")
    parser.add_argument("--files-stdin", action="store_true", help="Read changed file paths from stdin")
    parser.add_argument("--github-output", default="", help="Optional GITHUB_OUTPUT path")
    parser.add_argument("--summary-file", default="", help="Optional GITHUB_STEP_SUMMARY path")
    args = parser.parse_args(argv)

    files = list(args.files)
    if args.files_stdin:
        files.extend(line.strip() for line in sys.stdin if line.strip())

    graph = build_web_graph(Path(args.root))
    result = select_web_e2e(files, graph, mode=args.mode, force_full=args.all)

    if args.github_output:
        with open(args.github_output, "a", encoding="utf-8") as fh:
            fh.write(f"run={'true' if result['run'] else 'false'}\n")
            fh.write(f"mode={result['mode']}\n")
            fh.write(f"full={'true' if result['full'] else 'false'}\n")
            fh.write(f"shards={json.dumps(result['shards'], separators=(',', ':'))}\n")
            fh.write(f"shard_total={result['shard_total']}\n")
            fh.write(f"specs={' '.join(result['effective_specs'])}\n")

    if args.summary_file:
        with open(args.summary_file, "a", encoding="utf-8") as fh:
            fh.write(format_summary_markdown(result))

    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
