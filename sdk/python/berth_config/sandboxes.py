"""Stdlib-only client for Berth Isolated Sandboxes (/api/v1/orgs/{org}/sandboxes...)."""

from __future__ import annotations

import contextlib
import http.client
import json
import os
import random
import socket
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, BinaryIO, Callable, Iterator, Mapping, Optional, Sequence, Union

from . import (
    BerthConfigError,
    _response_error,
    _retry_after,
    _shared_ssl_context,
)

__all__ = ["BerthSandboxError", "SandboxClient", "SandboxDataClient"]

_DEFAULT_TIMEOUT = 90.0
_EXEC_DEFAULT_TIMEOUT_MS = 60_000
_EXEC_TIMEOUT_BUFFER_S = 30.0
_EXEC_MAX_TIMEOUT_S = 630.0
_LONG_OP_TIMEOUT_S = 330.0
_IDEMPOTENT_METHODS = frozenset(("GET", "PUT", "DELETE"))
_RETRYABLE_STATUSES = frozenset((429, 502, 503, 504))
_DEFAULT_MAX_RETRIES = 3
_DEFAULT_RETRY_BASE = 0.2
_STREAM_CHUNK_SIZE = 65536


class BerthSandboxError(BerthConfigError):
    """Error raised by SandboxClient for API, validation, timeout, or network failures."""


def _wrap_error(err: BerthConfigError) -> BerthSandboxError:
    return BerthSandboxError(err.code, err.message, status=err.status, retry_after=err.retry_after)


def _extract_list(data: Any, keys: Sequence[str]) -> list[dict[str, Any]]:
    if isinstance(data, list):
        return data
    if isinstance(data, dict):
        for k in keys:
            val = data.get(k)
            if isinstance(val, list):
                return val
    return []


def _seg(value: str) -> str:
    return urllib.parse.quote(value, safe="")


def _retry_delay(attempt: int, base: float, retry_after_header: Optional[str]) -> float:
    ra = _retry_after(retry_after_header)
    if ra is not None and ra > 0:
        return min(ra, 5.0)
    delay = min(base * (2 ** attempt), 5.0)
    return delay * (0.5 + random.random() * 0.5)


def _origin(url: str) -> tuple[str, Optional[str], Optional[int]]:
    parts = urllib.parse.urlsplit(url)
    return parts.scheme, parts.hostname, parts.port or {"http": 80, "https": 443}.get(parts.scheme)


class _RedirectHandler(urllib.request.HTTPRedirectHandler):
    """Follows redirects as urllib does, but keeps the token on the origin it was issued for."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[no-untyped-def]
        new = super().redirect_request(req, fp, code, msg, headers, newurl)
        if new is not None and _origin(new.full_url) != _origin(req.full_url):
            new.remove_header("Authorization")
        return new


def _remaining(stream: Any) -> Optional[tuple[int, int]]:
    """Position and bytes left of a seekable stream, or None when it can only be read once."""
    try:
        pos = stream.tell()
        end = stream.seek(0, os.SEEK_END)
        stream.seek(pos, os.SEEK_SET)
        return pos, max(0, end - pos)
    except (AttributeError, OSError, TypeError, ValueError):
        return None


def _chunks(stream: Any, size: int) -> Iterator[bytes]:
    while True:
        chunk = stream.read(size)
        if not chunk:
            return
        yield chunk


def _read_chunks(resp: Any, size: int) -> Iterator[bytes]:
    yield from _chunks(resp, size)
    # Reading in pieces does not notice a connection that ended early on every Python version.
    if resp.length:
        raise http.client.IncompleteRead(b"", resp.length)


class _Transport:
    """Requests over urllib: proxies from the environment, redirects, one connection each.

    Nothing is kept open between requests, so a client can be shared by threads and forked
    processes, and a request is sent again only when its answer says it was not handled.
    """

    def __init__(self, timeout: float, max_retries: int, retry_base_delay: float) -> None:
        self._timeout = float(timeout)
        self._max_retries = max(0, int(max_retries))
        self._retry_base = max(0.0, float(retry_base_delay))
        self._opener: Optional[urllib.request.OpenerDirector] = None

    def close(self) -> None:
        """Kept for ``with``; no connection outlives its request."""

    def __exit__(self, *exc: Any) -> None:
        self.close()

    @contextlib.contextmanager
    def _open(
        self,
        method: str,
        url: str,
        headers: Mapping[str, str],
        data: Any = None,
        timeout: Optional[float] = None,
    ) -> Iterator[Any]:
        """Yields a 2xx response. Failures, also while reading it, become BerthSandboxError."""
        opener = self._opener
        if opener is None:
            https = urllib.request.HTTPSHandler(context=_shared_ssl_context())
            opener = self._opener = urllib.request.build_opener(_RedirectHandler, https)
        late = "request timed out" if timeout is None else f"request timed out after {timeout:g} s"
        limit = {} if timeout is None else {"timeout": timeout}
        try:
            req = urllib.request.Request(url, data=data, headers=dict(headers), method=method)
            with opener.open(req, **limit) as resp:
                yield resp
        except urllib.error.HTTPError as e:
            try:
                body = e.read()
            except (OSError, http.client.HTTPException):
                body = b""
            finally:
                e.close()
            header = e.headers.get("Retry-After") if e.headers else None
            err = _wrap_error(_response_error(e.code, body, header))
            err._retry_header = header  # type: ignore[attr-defined]
            raise err from None
        except (socket.timeout, TimeoutError) as e:
            raise BerthSandboxError("timeout", late) from e
        except urllib.error.URLError as e:
            if isinstance(e.reason, (socket.timeout, TimeoutError)):
                raise BerthSandboxError("timeout", late) from e
            raise BerthSandboxError("network", f"request failed: {e.reason}") from e
        except (OSError, http.client.HTTPException) as e:  # e.g. a body cut short
            raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e

    def _with_retries(self, method: str, once: Callable[[], Any], *, replayable: bool = True) -> Any:
        """Runs once, again after a 429, 502, 503 or 504 of an idempotent method. None when a
        DELETE finds nothing after such an answer: the earlier one went through."""
        attempts = 1 + (self._max_retries if replayable and method in _IDEMPOTENT_METHODS else 0)
        maybe_done = False
        for attempt in range(attempts):
            try:
                return once()
            except BerthSandboxError as e:
                if method == "DELETE" and maybe_done and e.status == 404:
                    return None
                if e.status not in _RETRYABLE_STATUSES or attempt + 1 >= attempts:
                    raise
                maybe_done = maybe_done or e.status != 429
                delay = _retry_delay(attempt, self._retry_base, getattr(e, "_retry_header", None))
            time.sleep(delay)
        raise AssertionError("unreachable")


class SandboxClient(_Transport):
    """HTTP client for Berth's org-scoped Isolated Sandboxes API.

    Uses only the Python standard library (``urllib.request``).
    """

    def __init__(
        self,
        base_url: Optional[str] = None,
        org_id: Optional[str] = None,
        token: Optional[str] = None,
        *,
        project_id: Optional[str] = None,
        timeout: float = 90.0,
        max_retries: int = _DEFAULT_MAX_RETRIES,
        retry_base_delay: float = _DEFAULT_RETRY_BASE,
    ) -> None:
        raw_url = base_url if base_url is not None else (os.environ.get("BERTH_PANEL") or os.environ.get("BERTH_URL") or "")
        raw_org = org_id if org_id is not None else os.environ.get("BERTH_ORG", "")
        raw_token = token if token is not None else os.environ.get("BERTH_TOKEN", "")
        base = raw_url.strip().rstrip("/")
        if base.endswith("/api/v1"):
            base = base[: -len("/api/v1")]
        self._base_url = base
        self._org_id = raw_org.strip()
        self._project_id = (project_id or "").strip()
        self._token = raw_token.strip()
        super().__init__(timeout, max_retries, retry_base_delay)

    def __enter__(self) -> "SandboxClient":
        return self

    def _sandbox_prefix(self) -> str:
        if self._project_id:
            return f"{self._base_url}/api/v1/orgs/{_seg(self._org_id)}/projects/{_seg(self._project_id)}/sandboxes"
        return f"{self._base_url}/api/v1/orgs/{_seg(self._org_id)}/sandboxes"

    def _exec_timeout(self, timeout_ms: Optional[int], override: Optional[float] = None) -> float:
        if override is not None:
            return float(override)
        ms = timeout_ms if (timeout_ms is not None and timeout_ms > 0) else _EXEC_DEFAULT_TIMEOUT_MS
        needed = min(ms / 1000.0 + _EXEC_TIMEOUT_BUFFER_S, _EXEC_MAX_TIMEOUT_S)
        return max(self._timeout, needed)

    def _long_op_timeout(self, override: Optional[float] = None) -> float:
        if override is not None:
            return float(override)
        return max(self._timeout, _LONG_OP_TIMEOUT_S)

    def _require_org_scope(self, op: str) -> None:
        if self._project_id:
            raise BerthSandboxError("bad_request", f"{op} requires an org-scoped SandboxClient (omit project_id)")

    def _request(
        self,
        method: str,
        suffix: str,
        *,
        query: Optional[Mapping[str, Any]] = None,
        body: Any = None,
        timeout: Optional[float] = None,
        expect_json: bool = True,
    ) -> tuple[Any, str]:
        if not self._base_url or not self._org_id or not self._token:
            raise BerthSandboxError(
                "missing_env",
                "base_url, org_id, and token are required (or set BERTH_PANEL, BERTH_ORG, BERTH_TOKEN)",
            )
        url = f"{self._sandbox_prefix()}{suffix}"
        if query:
            items = [(k, str(v)) for k, v in query.items() if v is not None and v != ""]
            if items:
                url = f"{url}?{urllib.parse.urlencode(items)}"

        data: Optional[bytes] = None
        headers = {
            "Authorization": f"Bearer {self._token}",
            "Accept": "application/json",
        }
        if body is not None:
            try:
                data = json.dumps(body).encode("utf-8")
            except (TypeError, ValueError) as e:
                raise BerthSandboxError("bad_request", f"cannot encode request: {e}") from e
            headers["Content-Type"] = "application/json"

        effective_timeout = self._timeout if timeout is None else float(timeout)

        def once() -> tuple[int, str, bytes]:
            with self._open(method, url, headers, data, effective_timeout) as resp:
                return resp.status, resp.headers.get("Content-Type", ""), resp.read()

        status, content_type, raw = self._with_retries(method, once) or (204, "", b"")
        if status == 204 or not raw.strip():
            return None, content_type
        ct_lower = content_type.lower()
        if expect_json and "ndjson" not in ct_lower and ("application/json" in ct_lower or raw.lstrip()[:1] in (b"{", b"[")):
            try:
                return json.loads(raw.decode("utf-8")), content_type
            except (UnicodeDecodeError, ValueError) as e:
                raise BerthSandboxError("invalid_response", "response is not valid JSON", status=status) from e
        return raw.decode("utf-8", errors="replace"), content_type

    def templates(self) -> list[dict[str, Any]]:
        data, _ = self._request("GET", "/templates")
        return _extract_list(data, ("templates", "items"))

    def create(
        self,
        *,
        name: Optional[str] = None,
        project_id: Optional[str] = None,
        template: Optional[str] = None,
        template_id: Optional[str] = None,
        image: Optional[str] = None,
        registry_credential_id: Optional[str] = None,
        node_id: Optional[str] = None,
        cpu_milli: Optional[int] = None,
        memory_mb: Optional[int] = None,
        disk_mb: Optional[int] = None,
        pids_limit: Optional[int] = None,
        network_mode: Optional[str] = None,
        egress_allowlist: Optional[Sequence[str]] = None,
        egress_secrets: Optional[Sequence[Mapping[str, Any]]] = None,
        runtime_mode: Optional[str] = None,
        rootfs_mode: Optional[str] = None,
        storage_mode: Optional[str] = None,
        workspace_mode: Optional[str] = None,
        lifecycle_mode: Optional[str] = None,
        idle_action: Optional[str] = None,
        external_user_id: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        idle_timeout_seconds: Optional[int] = None,
        from_snapshot_id: Optional[str] = None,
        startup: Optional[Mapping[str, Any]] = None,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        """startup is {argv, cwd?, env?, restart?}; argv is stored in plain text, so secrets belong in env."""
        payload: dict[str, Any] = {}
        optional: dict[str, Any] = {
            "name": name,
            "project_id": project_id,
            "template": template,
            "template_id": template_id,
            "image": image,
            "registry_credential_id": registry_credential_id,
            "node_id": node_id,
            "cpu_milli": cpu_milli,
            "memory_mb": memory_mb,
            "disk_mb": disk_mb,
            "pids_limit": pids_limit,
            "network_mode": network_mode,
            "egress_allowlist": list(egress_allowlist) if egress_allowlist is not None else None,
            "egress_secrets": [dict(x) for x in egress_secrets] if egress_secrets is not None else None,
            "runtime_mode": runtime_mode,
            "rootfs_mode": rootfs_mode,
            "storage_mode": storage_mode,
            "workspace_mode": workspace_mode,
            "lifecycle_mode": lifecycle_mode,
            "idle_action": idle_action,
            "external_user_id": external_user_id,
            "env": dict(env) if env is not None else None,
            "idle_timeout_seconds": idle_timeout_seconds,
            "from_snapshot_id": from_snapshot_id,
            "startup": dict(startup) if startup is not None else None,
        }
        for k, v in optional.items():
            if v is not None:
                payload[k] = v
        data, _ = self._request("POST", "", body=payload, timeout=self._long_op_timeout(timeout))
        return data

    def list(
        self,
        *,
        status: Optional[str] = None,
        node_id: Optional[str] = None,
        project_id: Optional[str] = None,
        external_user_id: Optional[str] = None,
        limit: Optional[int] = None,
    ) -> list[dict[str, Any]]:
        query = {
            "status": status.strip() if status is not None else None,
            "node_id": node_id.strip() if node_id is not None else None,
            "project_id": project_id.strip() if project_id is not None else None,
            "external_user_id": external_user_id.strip() if external_user_id is not None else None,
            "limit": limit if (limit is not None and limit > 0) else None,
        }
        data, _ = self._request("GET", "", query=query)
        return _extract_list(data, ("items", "sandboxes"))

    def get(self, sandbox_id: str) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        data, _ = self._request("GET", f"/{_seg(sandbox_id)}")
        return data

    def update(
        self,
        sandbox_id: str,
        *,
        image: Optional[str] = None,
        template: Optional[str] = None,
        template_id: Optional[str] = None,
        registry_credential_id: Optional[str] = None,
    ) -> dict[str, Any]:
        """Changes the image a stopped volume sandbox uses from its next start."""
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        optional = {
            "image": image,
            "template": template,
            "template_id": template_id,
            "registry_credential_id": registry_credential_id,
        }
        payload = {k: v for k, v in optional.items() if v is not None}
        data, _ = self._request("PATCH", f"/{_seg(sandbox_id)}", body=payload)
        return data

    def exec(
        self,
        sandbox_id: str,
        *,
        argv: Optional[Sequence[str]] = None,
        cmd: Optional[str] = None,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Optional[str] = None,
        stdin_encoding: Optional[str] = None,
        timeout_ms: Optional[int] = None,
        max_output_bytes: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        has_cmd = bool(cmd)
        has_argv = argv is not None and len(argv) > 0
        if not has_cmd and not has_argv:
            raise BerthSandboxError("bad_request", "one of cmd or argv is required")
        if has_cmd and has_argv:
            raise BerthSandboxError("bad_request", "cmd and argv are mutually exclusive")
        payload: dict[str, Any] = {}
        if has_argv:
            payload["argv"] = list(argv)  # type: ignore[arg-type]
        if has_cmd:
            payload["cmd"] = cmd
        if cwd is not None:
            payload["cwd"] = cwd
        if env is not None:
            payload["env"] = dict(env)
        if stdin is not None:
            payload["stdin"] = stdin
        if stdin_encoding is not None:
            payload["stdin_encoding"] = stdin_encoding
        if timeout_ms is not None:
            payload["timeout_ms"] = timeout_ms
        if max_output_bytes is not None:
            payload["max_output_bytes"] = max_output_bytes
        data, _ = self._request(
            "POST",
            f"/{_seg(sandbox_id)}/exec",
            body=payload,
            timeout=self._exec_timeout(timeout_ms, timeout),
        )
        return data

    def read_file(self, sandbox_id: str, path: str, *, encoding: Optional[str] = None) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        path = path.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not path:
            raise BerthSandboxError("bad_request", "path is required")
        data, _ = self._request("GET", f"/{_seg(sandbox_id)}/files", query={"path": path, "encoding": encoding})
        if isinstance(data, dict):
            data.setdefault("path", path)
            return data
        text = "" if data is None else str(data)
        return {"path": path, "content": text, "encoding": encoding or "utf8", "size": len(text.encode("utf-8"))}

    def write_file(
        self,
        sandbox_id: str,
        path: str,
        content: str,
        *,
        encoding: Optional[str] = None,
        mode: Optional[str] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        path = path.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not path:
            raise BerthSandboxError("bad_request", "path is required")
        payload: dict[str, Any] = {"path": path, "content": content}
        if encoding is not None:
            payload["encoding"] = encoding
        if mode is not None:
            payload["mode"] = mode
        data, _ = self._request("PUT", f"/{_seg(sandbox_id)}/files", body=payload)
        if isinstance(data, dict):
            data.setdefault("path", path)
            return data
        return {"path": path}

    def list_files(self, sandbox_id: str, path: str = "/home/user", *, depth: Optional[int] = None) -> list[dict[str, Any]]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        clean_path = path.strip() or "/home/user"
        data, _ = self._request(
            "GET",
            f"/{_seg(sandbox_id)}/files",
            query={"list": 1, "path": clean_path, "depth": depth if (depth is not None and depth > 0) else None},
        )
        return _extract_list(data, ("entries", "items"))

    def delete_file(self, sandbox_id: str, path: str) -> None:
        sandbox_id = sandbox_id.strip()
        path = path.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not path:
            raise BerthSandboxError("bad_request", "path is required")
        self._request("DELETE", f"/{_seg(sandbox_id)}/files", query={"path": path})

    def extend_timeout(self, sandbox_id: str, idle_timeout_seconds: int) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not isinstance(idle_timeout_seconds, int) or isinstance(idle_timeout_seconds, bool) or idle_timeout_seconds <= 0:
            raise BerthSandboxError("bad_request", "idle_timeout_seconds must be a positive integer")
        data, _ = self._request(
            "PATCH",
            f"/{_seg(sandbox_id)}/timeout",
            body={"idle_timeout_seconds": idle_timeout_seconds},
        )
        return data

    def set_timeout(self, sandbox_id: str, idle_timeout_seconds: int) -> dict[str, Any]:
        """Alias for extend_timeout."""
        return self.extend_timeout(sandbox_id, idle_timeout_seconds)

    def kill(self, sandbox_id: str, reason: Optional[str] = None) -> Optional[dict[str, Any]]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {}
        if reason is not None and reason.strip():
            body["reason"] = reason.strip()
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/kill", body=body)
        return data

    def delete(self, sandbox_id: str) -> None:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        self._request("DELETE", f"/{_seg(sandbox_id)}")

    def expose_port(self, sandbox_id: str, container_port: int, *, protected: bool = True) -> dict[str, Any]:
        self._require_org_scope("expose_port")
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not isinstance(container_port, int) or isinstance(container_port, bool) or not (1 <= container_port <= 65535):
            raise BerthSandboxError("bad_request", "container_port must be an integer between 1 and 65535")
        data, _ = self._request(
            "POST",
            f"/{_seg(sandbox_id)}/ports",
            body={"container_port": container_port, "protected": bool(protected)},
        )
        return data

    def unexpose_port(self, sandbox_id: str, container_port: int) -> None:
        self._require_org_scope("unexpose_port")
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not isinstance(container_port, int) or isinstance(container_port, bool) or not (1 <= container_port <= 65535):
            raise BerthSandboxError("bad_request", "container_port must be an integer between 1 and 65535")
        self._request("DELETE", f"/{_seg(sandbox_id)}/ports/{container_port}")

    def create_snapshot(
        self,
        sandbox_id: str,
        name: str,
        *,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        self._require_org_scope("create_snapshot")
        sandbox_id = sandbox_id.strip()
        clean_name = name.strip() if name else ""
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not clean_name:
            raise BerthSandboxError("bad_request", "name is required")
        data, _ = self._request(
            "POST",
            f"/{_seg(sandbox_id)}/snapshots",
            body={"name": clean_name},
            timeout=self._long_op_timeout(timeout),
        )
        return data

    def list_snapshots(self) -> list[dict[str, Any]]:
        self._require_org_scope("list_snapshots")
        data, _ = self._request("GET", "/snapshots")
        return _extract_list(data, ("items", "snapshots"))

    def delete_snapshot(self, snapshot_id: str) -> None:
        self._require_org_scope("delete_snapshot")
        snapshot_id = snapshot_id.strip()
        if not snapshot_id:
            raise BerthSandboxError("bad_request", "snapshot_id is required")
        self._request("DELETE", f"/snapshots/{_seg(snapshot_id)}")

    # ---- P2b–P2f Platform Operations ----

    def stats(self, sandbox_id: str) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        data, _ = self._request("GET", f"/{_seg(sandbox_id)}/stats")
        return data

    def custom_templates(self) -> list[dict[str, Any]]:
        self._require_org_scope("custom_templates")
        data, _ = self._request("GET", "/templates")
        return _extract_list(data, ("custom_templates",))

    def stop(self, sandbox_id: str, *, timeout: Optional[float] = None) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/stop", body={}, timeout=self._long_op_timeout(timeout))
        return data

    def start(self, sandbox_id: str, *, timeout: Optional[float] = None) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/start", body={}, timeout=self._long_op_timeout(timeout))
        return data

    def pause(
        self,
        sandbox_id: str,
        *,
        archive_to_s3: bool = False,
        archive: bool = False,
        fallback: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {}
        if archive_to_s3 or archive:
            body["archive_to_s3"] = True
        if fallback:
            body["fallback"] = fallback
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/pause", body=body, timeout=self._long_op_timeout(timeout))
        return data

    def resume(
        self,
        sandbox_id: str,
        *,
        fallback: Optional[str] = None,
        allow_cold_fallback: bool = False,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {}
        fb = (fallback or "").strip() or ("cold_start" if allow_cold_fallback else "")
        if fb:
            body["fallback"] = fb
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/resume", body=body, timeout=self._long_op_timeout(timeout))
        return data

    def revert(self, sandbox_id: str, snapshot_id: str, *, timeout: Optional[float] = None) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        snapshot_id = snapshot_id.strip()
        if not sandbox_id or not snapshot_id:
            raise BerthSandboxError("bad_request", "sandbox_id and snapshot_id are required")
        data, _ = self._request(
            "POST",
            f"/{_seg(sandbox_id)}/revert",
            body={"snapshot_id": snapshot_id},
            timeout=self._long_op_timeout(timeout),
        )
        return data

    def fork(
        self,
        sandbox_id: str,
        *,
        name: Optional[str] = None,
        project_id: Optional[str] = None,
        storage_mode: Optional[str] = None,
        workspace_mode: Optional[str] = None,
        lifecycle_mode: Optional[str] = None,
        idle_action: Optional[str] = None,
        disk_mb: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body = {
            k: v
            for k, v in {
                "name": name,
                "project_id": project_id,
                "storage_mode": storage_mode,
                "workspace_mode": workspace_mode,
                "lifecycle_mode": lifecycle_mode,
                "idle_action": idle_action,
                "disk_mb": disk_mb,
            }.items()
            if v is not None
        }
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/fork", body=body, timeout=self._long_op_timeout(timeout))
        return data

    def issue_token(
        self,
        sandbox_id: str,
        *,
        capabilities: Optional[Sequence[str]] = None,
        ttl_seconds: Optional[int] = None,
        external_user_id: Optional[str] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {}
        if capabilities is not None:
            body["capabilities"] = list(capabilities)
        if ttl_seconds is not None:
            body["ttl_seconds"] = ttl_seconds
        if external_user_id is not None:
            body["external_user_id"] = external_user_id
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/tokens", body=body)
        return data

    def revoke_tokens(self, sandbox_id: str, *, jti: Optional[str] = None, all: bool = False) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {"all": bool(all)}
        if jti:
            body["jti"] = jti
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/tokens/revoke", body=body)
        return data

    def open_data_client(self, issued_token: Mapping[str, Any]) -> "SandboxDataClient":
        """Build a direct worker SandboxDataClient (auto-falling back to fallback_url)."""
        return SandboxDataClient.from_issued(self._base_url, issued_token, timeout=self._timeout)

    def start_process(
        self,
        sandbox_id: str,
        *,
        cmd: Optional[str] = None,
        argv: Optional[Sequence[str]] = None,
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        tag: Optional[str] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {}
        if cmd:
            body["cmd"] = cmd
        if argv is not None:
            body["argv"] = list(argv)
        if cwd is not None:
            body["cwd"] = cwd
        if env is not None:
            body["env"] = dict(env)
        if tag is not None:
            body["tag"] = tag
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/processes", body=body)
        return data

    def list_processes(self, sandbox_id: str) -> list[dict[str, Any]]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        data, _ = self._request("GET", f"/{_seg(sandbox_id)}/processes")
        return _extract_list(data, ("items",))

    def get_process(self, sandbox_id: str, proc_id: str) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        proc_id = proc_id.strip()
        if not sandbox_id or not proc_id:
            raise BerthSandboxError("bad_request", "sandbox_id and proc_id are required")
        data, _ = self._request("GET", f"/{_seg(sandbox_id)}/processes/{_seg(proc_id)}")
        return data

    def process_logs(self, sandbox_id: str, proc_id: str, *, tail_bytes: Optional[int] = None) -> str:
        sandbox_id = sandbox_id.strip()
        proc_id = proc_id.strip()
        if not sandbox_id or not proc_id:
            raise BerthSandboxError("bad_request", "sandbox_id and proc_id are required")
        if tail_bytes is not None and (isinstance(tail_bytes, bool) or not isinstance(tail_bytes, int) or tail_bytes <= 0):
            raise BerthSandboxError("bad_request", "tail_bytes must be a positive integer")
        data, _ = self._request(
            "GET",
            f"/{_seg(sandbox_id)}/processes/{_seg(proc_id)}/logs",
            query={"tail_bytes": tail_bytes},
        )
        return data.get("logs", "") if isinstance(data, dict) else ""

    def send_process_input(self, sandbox_id: str, proc_id: str, data: str, *, encoding: Optional[str] = None) -> None:
        sandbox_id = sandbox_id.strip()
        proc_id = proc_id.strip()
        if not sandbox_id or not proc_id:
            raise BerthSandboxError("bad_request", "sandbox_id and proc_id are required")
        body: dict[str, Any] = {"data": data}
        if encoding:
            body["encoding"] = encoding
        self._request("POST", f"/{_seg(sandbox_id)}/processes/{_seg(proc_id)}/input", body=body)

    def signal_process(self, sandbox_id: str, proc_id: str, signal: str) -> None:
        sandbox_id = sandbox_id.strip()
        proc_id = proc_id.strip()
        signal = signal.strip()
        if not sandbox_id or not proc_id or not signal:
            raise BerthSandboxError("bad_request", "sandbox_id, proc_id, and signal are required")
        self._request("POST", f"/{_seg(sandbox_id)}/processes/{_seg(proc_id)}/signal", body={"signal": signal})

    def kill_process(self, sandbox_id: str, proc_id: str) -> None:
        sandbox_id = sandbox_id.strip()
        proc_id = proc_id.strip()
        if not sandbox_id or not proc_id:
            raise BerthSandboxError("bad_request", "sandbox_id and proc_id are required")
        self._request("DELETE", f"/{_seg(sandbox_id)}/processes/{_seg(proc_id)}")

    def create_code_context(
        self,
        sandbox_id: str,
        *,
        language: str = "python",
        cwd: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        body: dict[str, Any] = {"language": language}
        if cwd is not None:
            body["cwd"] = cwd
        if env is not None:
            body["env"] = dict(env)
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/code/contexts", body=body)
        return data

    def list_code_contexts(self, sandbox_id: str) -> list[dict[str, Any]]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        data, _ = self._request("GET", f"/{_seg(sandbox_id)}/code/contexts")
        return _extract_list(data, ("items",))

    def delete_code_context(self, sandbox_id: str, context_id: str) -> None:
        sandbox_id = sandbox_id.strip()
        context_id = context_id.strip()
        if not sandbox_id or not context_id:
            raise BerthSandboxError("bad_request", "sandbox_id and context_id are required")
        self._request("DELETE", f"/{_seg(sandbox_id)}/code/contexts/{_seg(context_id)}")

    def restart_code_context(self, sandbox_id: str, context_id: str) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        context_id = context_id.strip()
        if not sandbox_id or not context_id:
            raise BerthSandboxError("bad_request", "sandbox_id and context_id are required")
        data, _ = self._request("POST", f"/{_seg(sandbox_id)}/code/contexts/{_seg(context_id)}/restart", body={})
        return data

    def run_code(
        self,
        sandbox_id: str,
        code: str,
        *,
        context_id: Optional[str] = None,
        language: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        timeout_ms: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
        sandbox_id = sandbox_id.strip()
        if not sandbox_id:
            raise BerthSandboxError("bad_request", "sandbox_id is required")
        if not isinstance(code, str) or not code:
            raise BerthSandboxError("bad_request", "code is required")
        body: dict[str, Any] = {"code": code}
        if context_id is not None:
            body["context_id"] = context_id
        if language is not None:
            body["language"] = language
        if env is not None:
            body["env"] = dict(env)
        if timeout_ms is not None:
            body["timeout_ms"] = timeout_ms
        data, _ = self._request(
            "POST",
            f"/{_seg(sandbox_id)}/code/run",
            body=body,
            timeout=self._exec_timeout(timeout_ms, timeout),
        )
        return data

    def query_usage(
        self,
        *,
        granularity: Optional[str] = None,
        group_by: Optional[str] = None,
        from_time: Optional[str] = None,
        to_time: Optional[str] = None,
        project_id: Optional[str] = None,
        external_user_id: Optional[str] = None,
        template: Optional[str] = None,
        limit: Optional[int] = None,
    ) -> list[dict[str, Any]]:
        data, _ = self._request(
            "GET",
            "/usage",
            query={
                "granularity": granularity,
                "group_by": group_by,
                "from": from_time,
                "to": to_time,
                "project_id": project_id,
                "external_user_id": external_user_id,
                "template": template,
                "limit": limit,
            },
        )
        return _extract_list(data, ("items",))

    def export_usage(
        self,
        *,
        format: str = "ndjson",
        from_time: Optional[str] = None,
        to_time: Optional[str] = None,
        project_id: Optional[str] = None,
        external_user_id: Optional[str] = None,
        template: Optional[str] = None,
    ) -> str:
        data, _ = self._request(
            "GET",
            "/usage/export",
            query={
                "format": format,
                "from": from_time,
                "to": to_time,
                "project_id": project_id,
                "external_user_id": external_user_id,
                "template": template,
            },
            expect_json=False,
        )
        return "" if data is None else (data if isinstance(data, str) else json.dumps(data))


class SandboxDataClient(_Transport):
    """Direct worker data-plane client using a per-sandbox bst_v1.* token (auto-fallback to panel).

    Supports streaming ``BinaryIO`` uploads and chunked downloads.
    """

    def __init__(
        self,
        base_url: str,
        token: str,
        *,
        timeout: float = 90.0,
        max_retries: int = _DEFAULT_MAX_RETRIES,
        retry_base_delay: float = _DEFAULT_RETRY_BASE,
    ) -> None:
        self._base_url = base_url.strip().rstrip("/")
        self._token = token.strip()
        super().__init__(timeout, max_retries, retry_base_delay)

    def __enter__(self) -> "SandboxDataClient":
        return self

    @classmethod
    def from_issued(cls, panel_base_url: str, issued: Mapping[str, Any], *, timeout: float = 90.0) -> "SandboxDataClient":
        tok = str(issued.get("token") or "").strip()
        data_url = str(issued.get("data_url") or "").strip()
        if data_url:
            return cls(data_url, tok, timeout=timeout)
        fb = str(issued.get("fallback_url") or "").strip()
        if fb.startswith(("http://", "https://")):
            return cls(fb, tok, timeout=timeout)
        panel = panel_base_url.strip().rstrip("/")
        if panel.endswith("/api/v1"):
            panel = panel[: -len("/api/v1")]
        return cls(f"{panel}{fb}", tok, timeout=timeout)

    @property
    def base_url(self) -> str:
        return self._base_url

    def _require_ready(self) -> None:
        if not self._base_url or not self._token:
            raise BerthSandboxError("missing_env", "base_url and token are required")

    def upload_file_stream(
        self,
        path: str,
        data: Union[bytes, bytearray, memoryview, BinaryIO],
        *,
        mode: Optional[str] = None,
        archive_tar_gz: bool = False,
        timeout: Optional[float] = None,
        chunk_size: int = _STREAM_CHUNK_SIZE,
    ) -> dict[str, Any]:
        self._require_ready()
        clean_path = path.strip()
        if not clean_path:
            raise BerthSandboxError("bad_request", "path is required")
        params = [("path", clean_path)]
        if mode:
            params.append(("mode", mode))
        if archive_tar_gz:
            params.append(("format", "tar.gz"))
        url = f"{self._base_url}/files/stream?{urllib.parse.urlencode(params)}"
        headers = {
            "Authorization": f"Bearer {self._token}",
            "Content-Type": "application/gzip" if archive_tar_gz else "application/octet-stream",
        }
        effective_timeout = self._timeout if timeout is None else float(timeout)

        is_bytes = isinstance(data, (bytes, bytearray, memoryview))
        rest = None if is_bytes else _remaining(data)
        size = memoryview(data).nbytes if is_bytes else rest[1] if rest else 0  # type: ignore[arg-type]
        if is_bytes or rest is not None:
            headers["Content-Length"] = str(size)  # otherwise urllib sends it chunked

        def once() -> dict[str, Any]:
            if rest is not None:
                data.seek(rest[0], os.SEEK_SET)  # type: ignore[union-attr]
            body = data if is_bytes else _chunks(data, chunk_size)
            with self._open("PUT", url, headers, body, effective_timeout) as resp:
                raw = resp.read()
            return json.loads(raw.decode("utf-8")) if raw.strip() else {"path": clean_path, "size": size}

        return self._with_retries("PUT", once, replayable=is_bytes or rest is not None)

    def download_file_stream(
        self,
        path: str,
        *,
        archive_tar_gz: bool = False,
        timeout: Optional[float] = None,
        dest: Optional[BinaryIO] = None,
        chunk_size: int = _STREAM_CHUNK_SIZE,
    ) -> Union[bytes, int]:
        """Download a file or archive.

        When ``dest`` (a ``BinaryIO``) is provided, streams chunks directly into ``dest`` and
        returns the total number of bytes written; otherwise returns the complete ``bytes``.
        """
        self._require_ready()
        clean_path = path.strip()
        if not clean_path:
            raise BerthSandboxError("bad_request", "path is required")
        params = [("path", clean_path)]
        if archive_tar_gz:
            params.append(("format", "tar.gz"))
        url = f"{self._base_url}/files/stream?{urllib.parse.urlencode(params)}"
        headers = {"Authorization": f"Bearer {self._token}"}
        effective_timeout = self._timeout if timeout is None else float(timeout)

        def once() -> Union[bytes, int]:
            with self._open("GET", url, headers, None, effective_timeout) as resp:
                if dest is None:
                    return resp.read()
                total = 0
                for chunk in _read_chunks(resp, chunk_size):
                    dest.write(chunk)
                    total += len(chunk)
                return total

        return self._with_retries("GET", once)

    def iter_download_file_stream(
        self,
        path: str,
        *,
        archive_tar_gz: bool = False,
        timeout: Optional[float] = None,
        chunk_size: int = _STREAM_CHUNK_SIZE,
    ) -> Iterator[bytes]:
        """Yield raw chunks from the worker /files/stream download without buffering the full body."""
        self._require_ready()
        clean_path = path.strip()
        if not clean_path:
            raise BerthSandboxError("bad_request", "path is required")
        params = [("path", clean_path)]
        if archive_tar_gz:
            params.append(("format", "tar.gz"))
        url = f"{self._base_url}/files/stream?{urllib.parse.urlencode(params)}"
        headers = {"Authorization": f"Bearer {self._token}"}
        effective_timeout = self._timeout if timeout is None else float(timeout)

        with self._open("GET", url, headers, None, effective_timeout) as resp:
            yield from _read_chunks(resp, chunk_size)

    def watch_files(self, path: str = "/home/user", *, debounce_ms: int = 100, timeout: Optional[float] = None):
        """Yield parsed WatchEvent dicts from the worker SSE /files/watch stream."""
        self._require_ready()
        clean_path = path.strip() or "/home/user"
        params = [("path", clean_path), ("debounce_ms", str(debounce_ms))]
        url = f"{self._base_url}/files/watch?{urllib.parse.urlencode(params)}"
        headers = {"Authorization": f"Bearer {self._token}", "Accept": "text/event-stream"}
        eff_timeout = float(timeout) if timeout is not None else None
        with self._open("GET", url, headers, None, eff_timeout) as resp:
            event_name = ""
            for raw_line in resp:
                line = raw_line.decode("utf-8", errors="replace").strip()
                if not line:
                    event_name = ""
                    continue
                if line.startswith("event:"):
                    event_name = line[len("event:") :].strip()
                elif line.startswith("data:"):
                    payload = line[len("data:") :].strip()
                    if not payload:
                        continue
                    if event_name == "error":
                        try:
                            err_obj = json.loads(payload)
                            code = str(err_obj.get("code") or "unavailable")
                            msg = str(err_obj.get("message") or payload)
                        except ValueError:
                            code, msg = "unavailable", payload
                        raise BerthSandboxError(code, msg)
                    if event_name in ("", "change"):
                        yield json.loads(payload)
