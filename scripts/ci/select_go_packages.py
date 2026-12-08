#!/usr/bin/env python3
"""Static Go reverse-dependency package selector and weighted sharder for Berth CI.

Given a set of changed repository-relative file paths, computes the exact set of
root-module Go packages that must be tested/vetted, which `cmd/*` binaries are
affected, and partitions those packages into balanced CI shards based on measured
`-race` package runtimes.

Design guarantees:
- Pure Python stdlib (no Go toolchain or network required during scope planning).
- Fail-closed: changing `go.mod`, `go.sum`, CI tooling, or any Go file that cannot
  be mapped to a known package triggers a full root-module run.
- Sound Go dependency closure:
  - Test-only edits (`*_test.go` or `<pkg>/testdata/**`) affect ONLY that package.
  - Non-test edits (`.go` or embedded non-Go assets in a package or non-package
    subdir like `migrations/*.sql`) propagate transitively through production
    imports and then include all direct test importers of affected packages.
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

MODULE_PATH = "github.com/evumi/berth"

# Top-level non-Go directories pruned ONLY at the repository root (never nested
# inside `internal/` — e.g. `internal/panel/deploy` MUST NOT be skipped!).
ROOT_SKIP_DIRS = frozenset({
    ".git",
    ".github",
    ".wrangler",
    "actions",
    "deploy",
    "dist",
    "docs",
    "examples",
    "node_modules",
    "prompts",
    "skills",
    "web",
})

# Directory names skipped at any depth (matching Go's own `./...` rules).
ANY_DEPTH_SKIP_DIRS = frozenset({
    ".git",
    "node_modules",
    "testdata",
})

# Files at repo root or CI infra that force a full Go test run.
FULL_GO_TRIGGERS = frozenset({
    "go.mod",
    "go.sum",
    ".github/workflows/ci.yml",
    ".github/workflows/ci-scope.yml",
    "scripts/ci/ci_scope.py",
    "scripts/ci/select_go_packages.py",
})

# Release/primary binaries compiled for compile-smoke verification on PRs.
PRIMARY_CMDS = (
    "cmd/berth-panel",
    "cmd/berth-agent",
    "cmd/berth-builder",
    "cmd/berth-waf",
    "cmd/berth-moe",
    "cmd/berth-otel",
)

# Packages whose tests require a live Valkey instance (BERTH_TEST_VALKEY).
VALKEY_PACKAGES = frozenset({
    "internal/agent/configsrv",
    "internal/panel/capabilities",
    "internal/queues",
    "internal/queues/cfcompat",
})

# Packages whose tests exercise Bun when BERTH_TEST_BUN=1 is set.
BUN_PACKAGES = frozenset({
    "internal/agent/build",
    "internal/workerbundle",
})

# Measured `-race` package test weights in seconds on 4-vCPU ubuntu-24.04 runners.
# Used solely for load-balancing shards; unknown testable packages default to 2s.
PACKAGE_WEIGHTS: dict[str, int] = {
    "internal/panel/api": 290,
    "internal/panel/store/sqlite": 165,
    "internal/panel/deploy": 64,
    "cmd/berth-panel": 53,
    "cmd/berth-agent": 48,
    "internal/agent/pitr": 36,
    "internal/panel/disaster": 36,
    "internal/agent": 30,
    "internal/agent/edge": 24,
    "internal/panel/previews": 24,
    "internal/panel/certs": 23,
    "internal/panel/secrets": 17,
    "internal/panel/gitconn": 16,
    "internal/panel/ingress": 14,
    "internal/panel/remotebuild": 14,
    "internal/agent/health": 13,
    "internal/panel/agentsrv": 12,
    "internal/panel/otelstore": 12,
    "internal/panel/github": 11,
    "internal/panel/routing": 10,
    "internal/panel/oauth": 10,
    "internal/panel/sso": 10,
    "internal/panel/config": 10,
    "internal/panel/gate": 10,
    "internal/panel/auth": 10,
    "internal/agent/netfwd": 9,
    "internal/panel/panelmove": 9,
    "internal/panel/statuspage": 9,
    "internal/agent/eastwest": 8,
    "internal/panel/mailer": 8,
    "internal/agent/build": 5,
    "internal/agent/dataplane": 5,
    "internal/agent/configsrv": 4,
    "internal/panel/registry": 4,
}

DEFAULT_TEST_WEIGHT = 2
DEFAULT_NOTEST_WEIGHT = 1

# Dynamic shard thresholds (estimated package CPU seconds).
SHARD_2_THRESHOLD = 180
SHARD_3_THRESHOLD = 480
DEFAULT_MAX_SHARDS = 3

SAFE_REL_PKG_RE = re.compile(r"^\./[A-Za-z0-9_./-]+$")
GO_BUILD_LINE_RE = re.compile(r"^//go:build\s+(.+)$")
PLUS_BUILD_LINE_RE = re.compile(r"^//\s*\+build\s+(.+)$")
STRING_LIT_RE = re.compile(r'"([^"\\]*(?:\\.[^"\\]*)*)"|`([^`]*)`')


# Non-package files read directly by Go tests in the root module.
EXTRA_TEST_FILE_MAP: dict[str, tuple[str, ...]] = {
    "scripts/install.sh": ("internal/panel/install",),
    "scripts/uninstall.sh": ("internal/panel/install",),
}


@dataclass
class PackageInfo:
    rel_path: str  # e.g. "internal/panel/api"
    has_buildable_go: bool = False
    has_unit_tests: bool = False
    prod_imports: set[str] = field(default_factory=set)
    test_imports: set[str] = field(default_factory=set)


@dataclass
class GoModuleGraph:
    root: Path
    module_path: str
    packages: dict[str, PackageInfo]  # rel_path -> PackageInfo
    submodule_dirs: set[str]  # rel_paths of nested go.mod dirs
    prod_rdeps: dict[str, set[str]]  # dep_rel -> {importer_rel}
    test_rdeps: dict[str, set[str]]  # dep_rel -> {test_importer_rel}
    # Reverse deps for local `replace` submodules (e.g. cli/catalog -> internal/panel/mcp).
    submod_prod_rdeps: dict[str, set[str]] = field(default_factory=dict)
    submod_test_rdeps: dict[str, set[str]] = field(default_factory=dict)


# Standard Go build tags satisfied on Linux CI (`GOOS=linux GOARCH=amd64 CGO_ENABLED=1`).
# Any other positive tag (`docker`, `devserver`, `emulate`, `telegramlive`, `windows`,
# `darwin`, `ignore`, ...) evaluates to False so tag-gated packages are never passed
# explicitly to `go test` without that tag.
LINUX_CI_BUILD_TAGS = frozenset({
    "linux",
    "unix",
    "amd64",
    "cgo",
    "gc",
})
GO_VERSION_TAG_RE = re.compile(r"^go1\.\d+$")
BUILD_TOKEN_RE = re.compile(r"\|\||&&|!|\(|\)|[A-Za-z0-9_.]+")


def _tag_satisfied_on_linux_ci(tag: str) -> bool:
    if tag in LINUX_CI_BUILD_TAGS:
        return True
    if GO_VERSION_TAG_RE.fullmatch(tag):
        return True
    return False


def _eval_go_build_expr(expr: str) -> bool:
    """Evaluate a Go `//go:build` boolean expression for standard Linux CI."""
    tokens = BUILD_TOKEN_RE.findall(expr)
    if not tokens:
        return True
    pos = 0

    def parse_or() -> bool:
        nonlocal pos
        val = parse_and()
        while pos < len(tokens) and tokens[pos] == "||":
            pos += 1
            rhs = parse_and()
            val = val or rhs
        return val

    def parse_and() -> bool:
        nonlocal pos
        val = parse_unary()
        while pos < len(tokens) and tokens[pos] == "&&":
            pos += 1
            rhs = parse_unary()
            val = val and rhs
        return val

    def parse_unary() -> bool:
        nonlocal pos
        if pos < len(tokens) and tokens[pos] == "!":
            pos += 1
            return not parse_unary()
        if pos < len(tokens) and tokens[pos] == "(":
            pos += 1
            val = parse_or()
            if pos < len(tokens) and tokens[pos] == ")":
                pos += 1
            return val
        if pos < len(tokens):
            tok = tokens[pos]
            pos += 1
            return _tag_satisfied_on_linux_ci(tok)
        return True

    return parse_or()


def _eval_plus_build_line(clause: str) -> bool:
    """Evaluate a legacy `// +build` line (space=OR, comma=AND, !=NOT)."""
    terms = clause.split()
    if not terms:
        return True
    for term in terms:
        ok = True
        for part in term.split(","):
            if not part:
                continue
            neg = part.startswith("!")
            tag = part[1:] if neg else part
            sat = _tag_satisfied_on_linux_ci(tag)
            if neg:
                sat = not sat
            if not sat:
                ok = False
                break
        if ok:
            return True
    return False


def _file_excluded_on_linux_unit(text: str, filename: str = "") -> bool:
    """Return True if filename or leading build constraints exclude this file on Linux CI."""
    # Check GOOS/GOARCH filename suffixes (e.g. *_windows.go, *_darwin_test.go).
    stem = filename[:-3] if filename.endswith(".go") else filename
    if stem.endswith("_test"):
        stem = stem[:-5]
    parts = stem.split("_")
    if len(parts) >= 2 and parts[-1] in ("windows", "darwin", "freebsd", "openbsd", "netbsd", "plan9", "js", "wasip1"):
        return True

    has_go_build = False
    plus_build_lines: list[str] = []
    for line in text.splitlines()[:40]:
        stripped = line.strip()
        if stripped.startswith("package "):
            break
        m = GO_BUILD_LINE_RE.match(stripped)
        if m:
            has_go_build = True
            if not _eval_go_build_expr(m.group(1)):
                return True
        pm = PLUS_BUILD_LINE_RE.match(stripped)
        if pm:
            plus_build_lines.append(pm.group(1).strip())

    # Go ignores `// +build` when `//go:build` is present.
    if not has_go_build:
        for clause in plus_build_lines:
            if not _eval_plus_build_line(clause):
                return True
    return False


def strip_go_comments(src: str) -> str:
    """Strip Go // and /* */ comments while preserving string literals."""
    out: list[str] = []
    i = 0
    n = len(src)
    while i < n:
        ch = src[i]
        if ch == '"':
            out.append(ch)
            i += 1
            while i < n:
                c = src[i]
                out.append(c)
                i += 1
                if c == "\\" and i < n:
                    out.append(src[i])
                    i += 1
                elif c == '"':
                    break
        elif ch == "`":
            out.append(ch)
            i += 1
            while i < n:
                c = src[i]
                out.append(c)
                i += 1
                if c == "`":
                    break
        elif ch == "'" and i + 1 < n:
            out.append(ch)
            i += 1
            while i < n:
                c = src[i]
                out.append(c)
                i += 1
                if c == "\\" and i < n:
                    out.append(src[i])
                    i += 1
                elif c == "'":
                    break
        elif ch == "/" and i + 1 < n and src[i + 1] == "/":
            i += 2
            while i < n and src[i] != "\n":
                i += 1
        elif ch == "/" and i + 1 < n and src[i + 1] == "*":
            i += 2
            while i + 1 < n and not (src[i] == "*" and src[i + 1] == "/"):
                if src[i] == "\n":
                    out.append("\n")
                i += 1
            i += 2
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def parse_go_imports(text: str) -> set[str]:
    """Extract all import paths from a Go source file."""
    # Stop scanning once we reach the first top-level declaration after package/imports.
    # Handling block comments while scanning lines avoids scanning large function bodies.
    header_lines: list[str] = []
    in_block = False
    for line in text.splitlines():
        s = line.lstrip()
        if not in_block:
            if s.startswith(("func ", "type ", "var ", "const ", "func(", "var(", "const(", "type(")):
                break
            # Fast-track tracking of /* ... */ on this line (outside import strings).
            i = 0
            while i < len(line):
                if line[i : i + 2] == "//":
                    break
                if line[i : i + 2] == "/*":
                    end = line.find("*/", i + 2)
                    if end == -1:
                        in_block = True
                        break
                    i = end + 2
                    continue
                i += 1
        else:
            end = line.find("*/")
            if end != -1:
                in_block = False
        header_lines.append(line)

    cleaned = strip_go_comments("\n".join(header_lines))
    decl_match = re.search(r"^\s*(?:func|type|var|const)\b", cleaned, re.M)
    header = cleaned[: decl_match.start()] if decl_match else cleaned

    imports: set[str] = set()
    i = 0
    n = len(header)
    for m in re.finditer(r"\bimport\b", header):
        pos = m.end()
        if pos < i:
            continue
        while pos < n and header[pos].isspace():
            pos += 1
        if pos >= n:
            break
        if header[pos] == "(":
            end = header.find(")", pos + 1)
            if end == -1:
                end = n
            block = header[pos + 1 : end]
            for sm in STRING_LIT_RE.finditer(block):
                val = sm.group(1) if sm.group(1) is not None else sm.group(2)
                if val:
                    imports.add(val)
            i = end + 1
        else:
            line_end = header.find("\n", pos)
            if line_end == -1:
                line_end = n
            line = header[pos:line_end]
            sm = STRING_LIT_RE.search(line)
            if sm:
                val = sm.group(1) if sm.group(1) is not None else sm.group(2)
                if val:
                    imports.add(val)
            i = line_end + 1
    return imports


def read_module_path(root: Path) -> str:
    gomod = root / "go.mod"
    if not gomod.is_file():
        return MODULE_PATH
    for line in gomod.read_text(encoding="utf-8", errors="ignore").splitlines():
        line = line.strip()
        if line.startswith("module "):
            return line.split()[1].strip()
    return MODULE_PATH


def build_graph(root: Path) -> GoModuleGraph:
    root = root.resolve()
    module_path = read_module_path(root)
    prefix = module_path + "/"
    packages: dict[str, PackageInfo] = {}
    submodule_dirs: set[str] = set()

    for dirpath, dirnames, filenames in os.walk(root):
        rel = os.path.relpath(dirpath, root).replace(os.sep, "/")
        if rel != ".":
            # Detect nested Go modules dynamically and exclude them from root module walk.
            if "go.mod" in filenames:
                submodule_dirs.add(rel)
                dirnames[:] = []
                continue

        # Prune irrelevant / ignored directories (matching Go `./...` rules).
        kept_dirs = []
        for d in sorted(dirnames):
            if rel == "." and d in ROOT_SKIP_DIRS:
                continue
            if d in ANY_DEPTH_SKIP_DIRS or d.startswith(".") or d.startswith("_"):
                continue
            kept_dirs.append(d)
        dirnames[:] = kept_dirs

        if rel == ".":
            continue

        go_files = [f for f in filenames if f.endswith(".go")]
        if not go_files:
            continue

        info = PackageInfo(rel_path=rel)
        for fname in sorted(go_files):
            fpath = Path(dirpath) / fname
            try:
                text = fpath.read_text(encoding="utf-8", errors="ignore")
            except OSError:
                continue
            if _file_excluded_on_linux_unit(text, fname):
                continue
            is_test = fname.endswith("_test.go")
            if is_test:
                info.has_unit_tests = True
            else:
                info.has_buildable_go = True
            imps = parse_go_imports(text)
            for imp in imps:
                if imp.startswith(prefix):
                    dep_rel = imp[len(prefix) :]
                    if dep_rel and dep_rel != rel:
                        if is_test:
                            info.test_imports.add(dep_rel)
                        else:
                            info.prod_imports.add(dep_rel)
        if info.has_buildable_go or info.has_unit_tests:
            packages[rel] = info

    prod_rdeps: dict[str, set[str]] = defaultdict(set)
    test_rdeps: dict[str, set[str]] = defaultdict(set)
    submod_prod_rdeps: dict[str, set[str]] = defaultdict(set)
    submod_test_rdeps: dict[str, set[str]] = defaultdict(set)
    for rel, info in packages.items():
        for dep in info.prod_imports:
            if dep in packages:
                prod_rdeps[dep].add(rel)
            elif _is_under_any(dep, submodule_dirs):
                submod_prod_rdeps[dep].add(rel)
        for dep in info.test_imports:
            if dep in packages:
                test_rdeps[dep].add(rel)
            elif _is_under_any(dep, submodule_dirs):
                submod_test_rdeps[dep].add(rel)

    return GoModuleGraph(
        root=root,
        module_path=module_path,
        packages=packages,
        submodule_dirs=submodule_dirs,
        prod_rdeps=dict(prod_rdeps),
        test_rdeps=dict(test_rdeps),
        submod_prod_rdeps=dict(submod_prod_rdeps),
        submod_test_rdeps=dict(submod_test_rdeps),
    )


def _is_under_any(path: str, prefixes: Iterable[str]) -> bool:
    for p in prefixes:
        if path == p or path.startswith(p + "/"):
            return True
    return False


def _owning_package(rel_file: str, graph: GoModuleGraph) -> str | None:
    """Find the owning root-module Go package for a changed file.

    A `.go` file only belongs to its exact directory (never a parent Go package, so a
    build-tag-excluded subdir like `internal/panel/api/devserver/main.go` does not
    falsely map up to `internal/panel/api`). Non-Go files (embedded assets, SQL
    migrations, fixtures) walk up to the nearest enclosing Go package.
    """
    cur = os.path.dirname(rel_file)
    if rel_file.endswith(".go"):
        if cur in graph.submodule_dirs:
            return None
        return cur if cur in graph.packages else None
    while cur and cur != ".":
        if cur in graph.submodule_dirs:
            return None
        if cur in graph.packages:
            return cur
        parent = os.path.dirname(cur)
        if parent == cur:
            break
        cur = parent
    return None


def _is_test_only_file(rel_file: str, owner_pkg: str) -> bool:
    if rel_file.endswith("_test.go"):
        return True
    # Any file under <pkg>/testdata/ only affects that package's tests.
    sub = rel_file[len(owner_pkg) + 1 :] if rel_file.startswith(owner_pkg + "/") else ""
    parts = sub.split("/")
    return "testdata" in parts


def _weight(pkg: str, graph: GoModuleGraph) -> int:
    info = graph.packages.get(pkg)
    if info and not info.has_unit_tests:
        return DEFAULT_NOTEST_WEIGHT
    return PACKAGE_WEIGHTS.get(pkg, DEFAULT_TEST_WEIGHT)


def shard_packages(
    pkgs: Iterable[str],
    graph: GoModuleGraph,
    forced_shards: int | None = None,
    max_shards: int = DEFAULT_MAX_SHARDS,
) -> list[dict]:
    pkg_list = sorted(set(pkgs))
    if not pkg_list:
        return []

    total_weight = sum(_weight(p, graph) for p in pkg_list)
    if forced_shards is not None:
        num_shards = max(1, min(forced_shards, len(pkg_list)))
    else:
        if len(pkg_list) <= 1 or total_weight <= SHARD_2_THRESHOLD:
            num_shards = 1
        elif len(pkg_list) == 2 or total_weight <= SHARD_3_THRESHOLD:
            num_shards = min(2, max_shards)
        else:
            num_shards = min(3, max_shards)
        num_shards = max(1, min(num_shards, len(pkg_list)))

    # Longest Processing Time (LPT) first greedy bin packing.
    bins: list[list[str]] = [[] for _ in range(num_shards)]
    loads = [0] * num_shards
    for pkg in sorted(pkg_list, key=lambda p: (-_weight(p, graph), p)):
        idx = min(range(num_shards), key=lambda i: (loads[i], i))
        bins[idx].append(pkg)
        loads[idx] += _weight(pkg, graph)

    shards: list[dict] = []
    for idx, (members, load) in enumerate(zip(bins, loads), start=1):
        ordered = sorted(members)
        rel_args = [f"./{p}" for p in ordered]
        for arg in rel_args:
            if not SAFE_REL_PKG_RE.fullmatch(arg):
                raise ValueError(f"unsafe Go package path: {arg!r}")
        shards.append({
            "shard": idx,
            "total": num_shards,
            "count": len(ordered),
            "weight": load,
            "needs_valkey": any(p in VALKEY_PACKAGES for p in ordered),
            "needs_bun": any(p in BUN_PACKAGES for p in ordered),
            "pkgs": " ".join(rel_args),
            "packages": ordered,
        })
    return shards


def select_packages(
    changed_files: Iterable[str],
    graph: GoModuleGraph,
    force_full: bool = False,
    forced_shards: int | None = None,
    max_shards: int = DEFAULT_MAX_SHARDS,
) -> dict:
    all_pkgs = sorted(graph.packages.keys())
    normalized = [f.strip().lstrip("./").replace("\\", "/") for f in changed_files if f and f.strip()]

    full_reason = ""
    if force_full:
        full_reason = "force_full requested"
    else:
        for f in normalized:
            if f in FULL_GO_TRIGGERS:
                full_reason = f"global Go trigger changed: {f}"
                break

    prod_changed: set[str] = set()
    test_only_changed: set[str] = set()
    unmapped_go_files: list[str] = []

    if not full_reason:
        for f in normalized:
            if f in EXTRA_TEST_FILE_MAP:
                for pkg in EXTRA_TEST_FILE_MAP[f]:
                    if pkg in graph.packages:
                        test_only_changed.add(pkg)
                continue
            if _is_under_any(f, graph.submodule_dirs):
                # Root module may import packages from local `replace` submodules
                # (e.g. cli/catalog, cli/mcpserver, cli/backupcrypto).
                if f.endswith("_test.go"):
                    continue
                if os.path.basename(f) in ("go.mod", "go.sum"):
                    submod_dir = os.path.dirname(f)
                    for dep, imps in graph.submod_prod_rdeps.items():
                        if _is_under_any(dep, (submod_dir,)):
                            prod_changed.update(imps)
                    for dep, imps in graph.submod_test_rdeps.items():
                        if _is_under_any(dep, (submod_dir,)):
                            test_only_changed.update(imps)
                    continue
                cur_dir = os.path.dirname(f)
                while cur_dir and _is_under_any(cur_dir, graph.submodule_dirs):
                    if cur_dir in graph.submod_prod_rdeps:
                        prod_changed.update(graph.submod_prod_rdeps[cur_dir])
                    if cur_dir in graph.submod_test_rdeps:
                        test_only_changed.update(graph.submod_test_rdeps[cur_dir])
                    parent = os.path.dirname(cur_dir)
                    if parent == cur_dir:
                        break
                    cur_dir = parent
                continue
            if f.startswith("proto/"):
                # Proto changes propagate through internal/agentpb (and any other pb pkg).
                if "internal/agentpb" in graph.packages:
                    prod_changed.add("internal/agentpb")
                else:
                    full_reason = f"proto file changed without internal/agentpb: {f}"
                    break
                continue
            owner = _owning_package(f, graph)
            if owner is None:
                if f.startswith(("internal/", "cmd/", "tools/")) and f.endswith(".go"):
                    # Files gated solely by non-default build tags (e.g. `//go:build devserver`)
                    # live in directories intentionally excluded from standard Linux unit builds.
                    fpath = graph.root / f
                    if fpath.is_file():
                        try:
                            if _file_excluded_on_linux_unit(fpath.read_text(encoding="utf-8", errors="ignore"), fpath.name):
                                continue
                        except OSError:
                            pass
                    unmapped_go_files.append(f)
                continue
            if _is_test_only_file(f, owner):
                test_only_changed.add(owner)
            else:
                prod_changed.add(owner)

        if not full_reason and unmapped_go_files:
            full_reason = f"unmapped Go file(s) changed: {', '.join(unmapped_go_files[:5])}"

    if full_reason:
        affected = all_pkgs
        prod_affected = set(all_pkgs)
        full = True
    else:
        prod_affected = set(prod_changed)
        queue: deque[str] = deque(sorted(prod_changed))
        while queue:
            cur = queue.popleft()
            for nxt in sorted(graph.prod_rdeps.get(cur, ())):
                if nxt not in prod_affected:
                    prod_affected.add(nxt)
                    queue.append(nxt)

        affected_set = set(prod_affected) | set(test_only_changed)
        for p in list(prod_affected):
            for test_imp in graph.test_rdeps.get(p, ()):
                affected_set.add(test_imp)
        affected = sorted(affected_set)
        full = len(affected) == len(all_pkgs) and len(all_pkgs) > 0

    affected_cmds = sorted(c for c in PRIMARY_CMDS if c in prod_affected)
    shards = shard_packages(affected, graph, forced_shards=forced_shards, max_shards=max_shards)
    total_weight = sum(_weight(p, graph) for p in affected)
    full_weight = sum(_weight(p, graph) for p in all_pkgs)

    return {
        "run": len(affected) > 0,
        "full": full,
        "reason": full_reason or (
            f"incremental ({len(affected)}/{len(all_pkgs)} packages)" if affected else "no Go packages affected"
        ),
        "total_packages": len(all_pkgs),
        "selected_count": len(affected),
        "selected_weight": total_weight,
        "full_weight": full_weight,
        "direct_prod_packages": sorted(prod_changed),
        "direct_test_packages": sorted(test_only_changed),
        "affected_packages": affected,
        "affected_cmds": affected_cmds,
        "shards": shards,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Select affected Go packages and build weighted CI shards.")
    parser.add_argument("--root", default=".", help="Repository root directory")
    parser.add_argument("--all", action="store_true", help="Select all root-module Go packages")
    parser.add_argument("--shards", type=int, default=None, help="Force exact shard count")
    parser.add_argument("--max-shards", type=int, default=DEFAULT_MAX_SHARDS, help="Maximum dynamic shards")
    parser.add_argument("--files", nargs="*", default=[], help="Changed repository-relative file paths")
    parser.add_argument("--files-stdin", action="store_true", help="Read changed file paths from stdin (one per line)")
    parser.add_argument("--github-output", default="", help="Optional GITHUB_OUTPUT path to append matrix/run outputs")
    args = parser.parse_args(argv)

    files = list(args.files)
    if args.files_stdin:
        files.extend(line.strip() for line in sys.stdin if line.strip())

    graph = build_graph(Path(args.root))
    result = select_packages(
        changed_files=files,
        graph=graph,
        force_full=args.all,
        forced_shards=args.shards,
        max_shards=args.max_shards,
    )

    if args.github_output:
        matrix = [
            {
                "shard": s["shard"],
                "total": s["total"],
                "count": s["count"],
                "weight": s["weight"],
                "needs_valkey": s["needs_valkey"],
                "needs_bun": s["needs_bun"],
                "pkgs": s["pkgs"],
            }
            for s in result["shards"]
        ]
        with open(args.github_output, "a", encoding="utf-8") as fh:
            fh.write(f"run={'true' if result['run'] else 'false'}\n")
            fh.write(f"full={'true' if result['full'] else 'false'}\n")
            fh.write(f"matrix={json.dumps(matrix, separators=(',', ':'))}\n")
            fh.write(f"cmds={' '.join(result['affected_cmds'])}\n")

    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
