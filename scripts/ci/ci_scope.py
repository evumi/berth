#!/usr/bin/env python3
"""Multi-dimensional deterministic CI scope gate for Berth workflows.

Computes which test lanes and heavy subsystems must run for a PR, push, or
manual dispatch, using:
- GitHub Pull Request API (with fail-closed cap check at 300 files and `ci:full`
  label detection) with local `git diff` fallback.
- Exact Go reverse-dependency package selection & weighted sharding
  (`select_go_packages.py`).
- Static web import/route dependency selection for Playwright mock E2E
  (`select_web_e2e.py`).
- Module-level gating for Podman DinD suites (split into isolation, runtime,
  Traefik ingress, and BuildKit) and Worker fullstack checks.

Fail-closed guarantees:
- `push` events, `ci:full` PR label, explicit `force_full`, >300 PR files, or
  any diff/API resolution error forces full validation across applicable lanes.
- Pure documentation PRs (`docs/**`, root `*.md`) skip all code & E2E lanes.
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from typing import Iterable
import urllib.error
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parent))
import select_go_packages as sgp
import select_web_e2e as swe

CI_INFRA_FILES = frozenset({
    ".github/workflows/ci.yml",
    ".github/workflows/ci-scope.yml",
    "scripts/ci/ci_scope.py",
})

ROOT_DOC_FILES = frozenset({
    "AGENTS.md",
    "CHANGELOG.md",
    "CLAUDE.md",
    "CONTRIBUTING.md",
    "LICENSE",
    "LICENSE.md",
    "README.md",
    "README.zh-CN.md",
    "SECURITY.md",
})

# Podman shared triggers affect all Podman isolation + engine suites.
PODMAN_SHARED_EXACT = frozenset({
    "go.mod",
    "go.sum",
    ".github/workflows/podman.yml",
    ".github/workflows/ci-scope.yml",
    "scripts/ci/ci_scope.py",
})
PODMAN_SHARED_PREFIXES = (
    ".github/podman-node/",
    "internal/agent/engine/",
    "internal/agent/docker/",
)

PODMAN_ISOLATION_PREFIXES = (
    "internal/agent/eastwest/",
    "internal/agent/netfwd/",
    "internal/agent/netguard/",
    "internal/agent/vip/",
    "internal/agent/vipdns/",
    "internal/agent/handover/",
    "internal/agent/dataplane/",
    "internal/agent/atomicfile/",
    "tools/fwdbench/lab/",
)

PODMAN_RUNTIME_PREFIXES = (
    "internal/agent/health/",
    "internal/agent/redact/",
    "internal/agent/netguard/",
    "internal/agent/dockerconf/",
)
PODMAN_RUNTIME_EXACT = frozenset({
    "internal/agent/agent.go",
    "internal/agent/config.go",
    "internal/agent/cleanup.go",
    "internal/agent/deploylog.go",
    "internal/agent/dialdeny.go",
    "internal/agent/dispatch.go",
    "internal/agent/e2e_docker_test.go",
    "internal/agent/exec.go",
    "internal/agent/exec_docker_test.go",
    "internal/agent/exec_test.go",
})

PODMAN_INGRESS_PREFIXES = (
    "internal/agent/traefik/",
)
PODMAN_INGRESS_EXACT = frozenset({
    "internal/agent/agent.go",
    "internal/agent/config.go",
    "internal/agent/ingress.go",
    "internal/agent/ingress_docker_test.go",
    "internal/agent/ingress_test.go",
    "internal/agent/traefiktrust.go",
    "internal/agent/trustedproxies.go",
})

PODMAN_BUILD_PREFIXES = (
    "cmd/berth-builder/",
    "internal/agent/build/",
    "internal/agent/buildclient/",
    "internal/buildwire/",
    "internal/gitsrc/",
    "internal/workerbundle/",
)

WORKER_FULLSTACK_EXACT = frozenset({
    "go.mod",
    "go.sum",
    ".github/workflows/worker-fullstack.yml",
    ".github/workflows/ci-scope.yml",
    "scripts/ci/ci_scope.py",
})
WORKER_FULLSTACK_PREFIXES = (
    "internal/workerbundle/",
    "internal/berthjson/",
    "internal/agent/build/",
    "internal/panel/workers/",
    "internal/panel/resources/",
    "internal/panel/templates/",
    "sdk/js-berth/",
)

WEB_FULL_UNIT_EXACT = frozenset({
    "web/package.json",
    "web/pnpm-lock.yaml",
    "web/vitest.config.ts",
    "web/tsconfig.json",
    "web/vite.config.ts",
    ".github/workflows/ci.yml",
    ".github/workflows/ci-scope.yml",
    "scripts/ci/ci_scope.py",
})

SHA_RE = re.compile(r"^[a-fA-F0-9]{7,40}$")
PR_NUM_RE = re.compile(r"^[1-9][0-9]*$")
MAX_GITHUB_PR_FILES = 300


def _norm(files: Iterable[str]) -> list[str]:
    seen: set[str] = set()
    out: list[str] = []
    for raw in files:
        f = raw.strip().lstrip("./").replace("\\", "/")
        if f and f not in seen:
            seen.add(f)
            out.append(f)
    return sorted(out)


def _is_pure_doc(path: str) -> bool:
    if path.startswith("docs/"):
        return True
    if path in ROOT_DOC_FILES:
        return True
    if "/" not in path and path.endswith(".md"):
        return True
    return False


def _matches_any(files: list[str], exact: frozenset[str] = frozenset(), prefixes: tuple[str, ...] = ()) -> bool:
    for f in files:
        if f in exact:
            return True
        for p in prefixes:
            if f.startswith(p):
                return True
    return False


def _github_get_json(url: str, token: str):
    req = urllib.request.Request(
        url,
        headers={
            "Accept": "application/vnd.github+json",
            "Authorization": f"Bearer {token}",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "berth-ci-scope",
        },
    )
    with urllib.request.urlopen(req, timeout=20) as resp:
        return json.loads(resp.read().decode("utf-8"))


def fetch_pr_info_from_github(repo: str, pr_number: str, token: str) -> tuple[list[str], list[str], bool, str]:
    """Return (changed_files, labels, force_full, reason) from GitHub PR API."""
    if not PR_NUM_RE.fullmatch(pr_number):
        return [], [], True, f"invalid PR number: {pr_number!r}"
    if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repo):
        return [], [], True, f"invalid repository: {repo!r}"

    base_url = f"https://api.github.com/repos/{repo}/pulls/{pr_number}"
    pr_data = _github_get_json(base_url, token)
    labels = sorted(lbl.get("name", "") for lbl in pr_data.get("labels", []) if isinstance(lbl, dict))
    expected_count = int(pr_data.get("changed_files") or 0)
    if "ci:full" in labels:
        return [], labels, True, "PR carries `ci:full` label"
    if expected_count > MAX_GITHUB_PR_FILES:
        return [], labels, True, f"PR modifies {expected_count} files (> {MAX_GITHUB_PR_FILES} API cap); fail-closed full run"

    files: list[str] = []
    seen_entries = 0
    for page in range(1, 4):
        page_data = _github_get_json(f"{base_url}/files?per_page=100&page={page}", token)
        if not isinstance(page_data, list):
            return [], labels, True, "unexpected GitHub PR files response; fail-closed full run"
        seen_entries += len(page_data)
        for item in page_data:
            if not isinstance(item, dict):
                continue
            fname = item.get("filename")
            if isinstance(fname, str) and fname:
                files.append(fname)
            prev = item.get("previous_filename")
            if isinstance(prev, str) and prev:
                files.append(prev)
        if len(page_data) < 100:
            break

    if seen_entries < expected_count:
        return _norm(files), labels, True, (
            f"GitHub API returned {seen_entries}/{expected_count} changed files; fail-closed full run"
        )
    return _norm(files), labels, False, f"GitHub PR #{pr_number} ({seen_entries} changed file(s))"


def diff_files_from_git(root: Path, base_sha: str, head_sha: str) -> tuple[list[str], bool, str]:
    if not (SHA_RE.fullmatch(base_sha) and SHA_RE.fullmatch(head_sha)):
        return [], True, "missing valid git base/head SHAs; fail-closed full run"
    try:
        proc = subprocess.run(
            ["git", "-C", str(root), "diff", "--name-status", f"{base_sha}...{head_sha}"],
            check=True,
            capture_output=True,
            text=True,
        )
    except (subprocess.CalledProcessError, OSError) as exc:
        return [], True, f"git diff failed ({exc}); fail-closed full run"

    files: list[str] = []
    for line in proc.stdout.splitlines():
        parts = line.split("\t")
        if len(parts) >= 2:
            files.extend(parts[1:])
    return _norm(files), False, f"git diff {base_sha[:8]}...{head_sha[:8]} ({len(files)} path(s))"


def classify_scope(
    changed_files: Iterable[str],
    root: Path,
    force_full: bool = False,
    reason: str = "",
    web_e2e_mode: str = "enforce",
    go_graph: sgp.GoModuleGraph | None = None,
    web_graph: swe.WebGraph | None = None,
) -> dict:
    files = _norm(changed_files)
    if not force_full and not files:
        # Empty diff without explicit skip is treated fail-closed unless caller explicitly passed empty?
        # Wait: a PR with 0 files shouldn't run anything; callers with API/git failure set force_full=True.
        pass

    docs_only = (not force_full) and bool(files) and all(_is_pure_doc(f) for f in files)

    go_graph = go_graph or sgp.build_graph(root)
    web_graph = web_graph or swe.build_web_graph(root)

    if docs_only:
        go_plan = {
            "run": False,
            "full": False,
            "reason": "docs-only change",
            "total_packages": len(go_graph.packages),
            "selected_count": 0,
            "selected_weight": 0,
            "full_weight": sum(sgp._weight(p, go_graph) for p in go_graph.packages),
            "affected_packages": [],
            "affected_cmds": [],
            "shards": [],
        }
        web_e2e_plan = swe.select_web_e2e([], web_graph, mode=web_e2e_mode, force_full=False)
        return {
            "force_full": False,
            "docs_only": True,
            "reason": reason or "docs-only change",
            "changed_count": len(files),
            "changed_files": files,
            "run_go": False,
            "go_full": False,
            "go_matrix": [],
            "go_cmds": [],
            "go": go_plan,
            "run_cli": False,
            "run_docsgen": False,
            "run_go_sdk": False,
            "run_js_sdk": False,
            "run_web": False,
            "web_full_unit": False,
            "run_ci_scripts": False,
            "run_podman_isolation": False,
            "run_podman_runtime": False,
            "run_podman_ingress": False,
            "run_podman_build": False,
            "run_podman_engine": False,
            "run_worker_fullstack": False,
            "run_web_e2e": False,
            "web_e2e": web_e2e_plan,
        }

    # 1. Go root-module incremental plan & weighted sharding.
    go_plan = sgp.select_packages(files, go_graph, force_full=force_full)
    go_matrix = [
        {
            "shard": s["shard"],
            "total": s["total"],
            "count": s["count"],
            "weight": s["weight"],
            "needs_valkey": s["needs_valkey"],
            "needs_bun": s["needs_bun"],
            "pkgs": s["pkgs"],
        }
        for s in go_plan["shards"]
    ]

    # 2. Independent Go/JS/Docs/CI lanes.
    ci_infra_changed = _matches_any(files, exact=CI_INFRA_FILES)

    run_cli = force_full or ci_infra_changed or _matches_any(files, prefixes=("cli/",))
    run_docsgen = force_full or ci_infra_changed or _matches_any(
        files,
        exact=frozenset({"cli/go.mod", "cli/go.sum"}),
        prefixes=("docsgen/", "cli/catalog/", "cli/mcpserver/"),
    )
    run_go_sdk = force_full or ci_infra_changed or _matches_any(files, prefixes=("sdk/go/",))
    run_js_sdk = force_full or ci_infra_changed or _matches_any(
        files,
        prefixes=("sdk/js/", "sdk/js-berth/", "internal/workerbundle/runtime/"),
    )
    run_web = force_full or ci_infra_changed or _matches_any(
        files,
        exact=frozenset({"internal/panel/notify/widget.html", "sdk/js-berth/package.json"}),
        prefixes=("web/", "sdk/js-berth/src/", "docsgen/", "cli/catalog/", "cli/mcpserver/"),
    )
    web_full_unit = force_full or _matches_any(
        files,
        exact=WEB_FULL_UNIT_EXACT | frozenset({"sdk/js-berth/package.json"}),
        prefixes=("web/scripts/", "sdk/js-berth/src/"),
    )
    run_ci_scripts = force_full or _matches_any(
        files,
        prefixes=("scripts/ci/", ".github/workflows/"),
    )

    # 3. Heavy subsystem gates (module-level).
    podman_shared = force_full or _matches_any(
        files, exact=PODMAN_SHARED_EXACT, prefixes=PODMAN_SHARED_PREFIXES
    )
    run_podman_isolation = podman_shared or _matches_any(files, prefixes=PODMAN_ISOLATION_PREFIXES)
    run_podman_runtime = podman_shared or _matches_any(
        files, exact=PODMAN_RUNTIME_EXACT, prefixes=PODMAN_RUNTIME_PREFIXES
    )
    run_podman_ingress = podman_shared or _matches_any(
        files, exact=PODMAN_INGRESS_EXACT, prefixes=PODMAN_INGRESS_PREFIXES
    )
    run_podman_build = podman_shared or _matches_any(files, prefixes=PODMAN_BUILD_PREFIXES)
    run_podman_engine = run_podman_runtime or run_podman_ingress or run_podman_build

    run_worker_fullstack = force_full or _matches_any(
        files, exact=WORKER_FULLSTACK_EXACT, prefixes=WORKER_FULLSTACK_PREFIXES
    )

    # 4. Web E2E static dependency selector.
    web_e2e_plan = swe.select_web_e2e(files, web_graph, mode=web_e2e_mode, force_full=force_full)

    return {
        "force_full": force_full,
        "docs_only": False,
        "reason": reason or ("force_full" if force_full else f"incremental ({len(files)} changed file(s))"),
        "changed_count": len(files),
        "changed_files": files,
        "run_go": go_plan["run"],
        "go_full": go_plan["full"],
        "go_matrix": go_matrix,
        "go_cmds": go_plan["affected_cmds"],
        "go": go_plan,
        "run_cli": run_cli,
        "run_docsgen": run_docsgen,
        "run_go_sdk": run_go_sdk,
        "run_js_sdk": run_js_sdk,
        "run_web": run_web,
        "web_full_unit": web_full_unit,
        "run_ci_scripts": run_ci_scripts,
        "run_podman_isolation": run_podman_isolation,
        "run_podman_runtime": run_podman_runtime,
        "run_podman_ingress": run_podman_ingress,
        "run_podman_build": run_podman_build,
        "run_podman_engine": run_podman_engine,
        "run_worker_fullstack": run_worker_fullstack,
        "run_web_e2e": web_e2e_plan["run"],
        "web_e2e": web_e2e_plan,
    }


def format_summary(scope: dict) -> str:
    def badge(v: bool) -> str:
        return "RUN" if v else "skip"

    go = scope["go"]
    e2e = scope["web_e2e"]
    go_detail = (
        f"{go['selected_count']}/{go['total_packages']} pkgs across {len(scope['go_matrix'])} shard(s), "
        f"est. {go['selected_weight']}s / {go['full_weight']}s CPU"
        if scope["run_go"]
        else go["reason"]
    )
    e2e_detail = (
        f"{e2e['selected_count']}/{e2e['total_specs']} specs ({e2e['mode']}, {e2e['shard_total']} shard(s))"
        if scope["run_web_e2e"]
        else e2e["reason"]
    )
    podman_engine_parts = [
        name
        for name, enabled in (
            ("runtime/exec", scope["run_podman_runtime"]),
            ("ingress", scope["run_podman_ingress"]),
            ("buildkit", scope["run_podman_build"]),
        )
        if enabled
    ]
    podman_engine_detail = ", ".join(podman_engine_parts) if podman_engine_parts else "no Podman engine files changed"

    lines = [
        "## Berth CI Scope Plan",
        "",
        f"- **Reason**: {scope['reason']}",
        f"- **Force full**: `{scope['force_full']}` | **Docs-only**: `{scope['docs_only']}` | **Changed files**: `{scope['changed_count']}`",
        "",
        "| Check / Subsystem | Action | Detail |",
        "| :--- | :---: | :--- |",
        f"| **Go (`-race -vet=all`)** | `{badge(scope['run_go'])}` | {go_detail} |",
        f"| **Web (typecheck/vitest/build)** | `{badge(scope['run_web'])}` | {'full vitest' if scope['web_full_unit'] else 'incremental vitest --changed'} |",
        f"| **CLI (`cli/`)** | `{badge(scope['run_cli'])}` | `go test -race -vet=all` + build |",
        f"| **Go SDKs (`sdk/go/`)** | `{badge(scope['run_go_sdk'])}` | `sdk/go` + `sdk/go/berth` |",
        f"| **JS SDKs & Worker router** | `{badge(scope['run_js_sdk'])}` | `sdk/js` + `sdk/js-berth` + `bun test` |",
        f"| **Docsgen (`docsgen/`)** | `{badge(scope['run_docsgen'])}` | `go test -race` + `docsgen` |",
        f"| **CI scripts (`scripts/ci/`)** | `{badge(scope['run_ci_scripts'])}` | `unittest discover` |",
        f"| **Podman isolation (docker+podman)** | `{badge(scope['run_podman_isolation'])}` | east-west & external allowlists |",
        f"| **Podman engine (podman)** | `{badge(scope['run_podman_engine'])}` | {podman_engine_detail} |",
        f"| **Worker fullstack** | `{badge(scope['run_worker_fullstack'])}` | worker runtime + TanStack Bun fixture |",
        f"| **Web E2E (Playwright mock)** | `{badge(scope['run_web_e2e'])}` | {e2e_detail} |",
        "",
    ]
    if scope["run_web_e2e"] or e2e.get("affected_routes"):
        lines.append(swe.format_summary_markdown(e2e))
    return "\n".join(lines)


def write_github_outputs(scope: dict, path: str) -> None:
    def b(v: bool) -> str:
        return "true" if v else "false"

    e2e = scope["web_e2e"]
    kv = {
        "force_full": b(scope["force_full"]),
        "docs_only": b(scope["docs_only"]),
        "changed_count": str(scope["changed_count"]),
        "run_go": b(scope["run_go"]),
        "go_full": b(scope["go_full"]),
        "go_matrix": json.dumps(scope["go_matrix"], separators=(",", ":")),
        "go_cmds": " ".join(scope["go_cmds"]),
        "run_cli": b(scope["run_cli"]),
        "run_docsgen": b(scope["run_docsgen"]),
        "run_go_sdk": b(scope["run_go_sdk"]),
        "run_js_sdk": b(scope["run_js_sdk"]),
        "run_web": b(scope["run_web"]),
        "web_full_unit": b(scope["web_full_unit"]),
        "run_ci_scripts": b(scope["run_ci_scripts"]),
        "run_podman_isolation": b(scope["run_podman_isolation"]),
        "run_podman_runtime": b(scope["run_podman_runtime"]),
        "run_podman_ingress": b(scope["run_podman_ingress"]),
        "run_podman_build": b(scope["run_podman_build"]),
        "run_podman_engine": b(scope["run_podman_engine"]),
        "run_worker_fullstack": b(scope["run_worker_fullstack"]),
        "run_web_e2e": b(scope["run_web_e2e"]),
        "web_e2e_mode": str(e2e["mode"]),
        "web_e2e_full": b(e2e["full"]),
        "web_e2e_shards": json.dumps(e2e["shards"], separators=(",", ":")),
        "web_e2e_shard_total": str(e2e["shard_total"]),
        "web_e2e_specs": " ".join(e2e["effective_specs"]),
    }
    with open(path, "a", encoding="utf-8") as fh:
        for k, v in kv.items():
            if "\n" in v:
                raise ValueError(f"newline in GITHUB_OUTPUT value for {k}")
            fh.write(f"{k}={v}\n")


def resolve_inputs_and_classify(
    root: Path,
    event_name: str,
    pr_number: str = "",
    pr_labels: Iterable[str] = (),
    base_sha: str = "",
    head_sha: str = "",
    repo: str = "",
    token: str = "",
    force_full: bool = False,
    web_e2e_mode: str = "enforce",
    explicit_files: Iterable[str] | None = None,
) -> dict:
    labels = [l.strip() for l in pr_labels if l and l.strip()]
    if force_full:
        return classify_scope([], root, force_full=True, reason="force_full input enabled", web_e2e_mode=web_e2e_mode)
    if "ci:full" in labels:
        return classify_scope([], root, force_full=True, reason="PR carries `ci:full` label", web_e2e_mode=web_e2e_mode)
    if explicit_files is not None:
        return classify_scope(explicit_files, root, force_full=False, reason="explicit file list", web_e2e_mode=web_e2e_mode)

    if event_name == "push":
        return classify_scope([], root, force_full=True, reason="push event enforces full validation", web_e2e_mode=web_e2e_mode)

    if event_name == "workflow_dispatch" and not pr_number:
        return classify_scope([], root, force_full=True, reason="workflow_dispatch without pr_number runs full validation", web_e2e_mode=web_e2e_mode)

    # Pull request (or workflow_dispatch dry-run with pr_number): prefer GitHub PR API, fallback to git diff.
    if pr_number and repo and token:
        try:
            files, api_labels, api_full, reason = fetch_pr_info_from_github(repo, pr_number, token)
            if api_full:
                return classify_scope(files, root, force_full=True, reason=reason, web_e2e_mode=web_e2e_mode)
            return classify_scope(files, root, force_full=False, reason=reason, web_e2e_mode=web_e2e_mode)
        except (urllib.error.URLError, TimeoutError, ValueError, KeyError, json.JSONDecodeError) as exc:
            # Try git diff fallback if SHAs were provided; otherwise fail closed.
            if base_sha and head_sha:
                files, git_full, reason = diff_files_from_git(root, base_sha, head_sha)
                return classify_scope(
                    files,
                    root,
                    force_full=git_full,
                    reason=f"PR API fallback ({exc}): {reason}",
                    web_e2e_mode=web_e2e_mode,
                )
            return classify_scope(
                [],
                root,
                force_full=True,
                reason=f"GitHub PR API failed ({exc}) with no git diff fallback; fail-closed full run",
                web_e2e_mode=web_e2e_mode,
            )

    if base_sha and head_sha:
        files, git_full, reason = diff_files_from_git(root, base_sha, head_sha)
        return classify_scope(files, root, force_full=git_full, reason=reason, web_e2e_mode=web_e2e_mode)

    return classify_scope(
        [],
        root,
        force_full=True,
        reason=f"cannot determine changed files for event `{event_name}`; fail-closed full run",
        web_e2e_mode=web_e2e_mode,
    )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Compute multi-dimensional Berth CI scope.")
    parser.add_argument("--root", default=".", help="Repository root")
    parser.add_argument("--event", default=os.environ.get("EVENT_NAME", ""), help="GitHub event name")
    parser.add_argument("--pr-number", default=os.environ.get("PR_NUMBER", ""), help="Pull request number")
    parser.add_argument("--labels-json", default=os.environ.get("PR_LABELS_JSON", ""), help="JSON array of PR label names")
    parser.add_argument("--base-sha", default=os.environ.get("BASE_SHA", ""), help="Base commit SHA")
    parser.add_argument("--head-sha", default=os.environ.get("HEAD_SHA", ""), help="Head commit SHA")
    parser.add_argument("--repo", default=os.environ.get("GITHUB_REPOSITORY", ""), help="owner/repo")
    parser.add_argument("--force-full", default=os.environ.get("FORCE_FULL", "false"), help="true|false")
    parser.add_argument("--web-e2e-mode", default=os.environ.get("WEB_E2E_SCOPE_MODE", "enforce"), help="enforce|shadow|full")
    parser.add_argument("--files", nargs="*", default=None, help="Explicit changed files (for local testing)")
    parser.add_argument("--github-output", default=os.environ.get("GITHUB_OUTPUT", ""), help="GITHUB_OUTPUT path")
    parser.add_argument("--summary-file", default=os.environ.get("GITHUB_STEP_SUMMARY", ""), help="GITHUB_STEP_SUMMARY path")
    args = parser.parse_args(argv)

    labels: list[str] = []
    if args.labels_json:
        try:
            parsed = json.loads(args.labels_json)
            if isinstance(parsed, list):
                labels = [str(x) for x in parsed]
        except json.JSONDecodeError:
            labels = []

    force_full = str(args.force_full).strip().lower() in ("1", "true", "yes")
    token = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN") or ""

    scope = resolve_inputs_and_classify(
        root=Path(args.root),
        event_name=args.event,
        pr_number=str(args.pr_number).strip(),
        pr_labels=labels,
        base_sha=args.base_sha.strip(),
        head_sha=args.head_sha.strip(),
        repo=args.repo.strip(),
        token=token,
        force_full=force_full,
        web_e2e_mode=(args.web_e2e_mode or "enforce").strip().lower(),
        explicit_files=args.files,
    )

    if args.github_output:
        write_github_outputs(scope, args.github_output)
    if args.summary_file:
        with open(args.summary_file, "a", encoding="utf-8") as fh:
            fh.write(format_summary(scope))

    # Print compact summary JSON (omit huge package lists if not needed? keep full JSON for inspectability).
    print(json.dumps(scope, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
