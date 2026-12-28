"""Stdlib-only client for Berth Isolated Sandboxes (/api/v1/orgs/{org}/sandboxes...)."""

from __future__ import annotations

import http.client
import json
import os
import random
import socket
import time
import urllib.parse
from typing import Any, BinaryIO, Iterator, Mapping, Optional, Sequence, Union

from . import (
    BerthConfigError,
    _ConnectionPool,
    _STALE_CONN_ERRORS,
    _response_error,
    _retry_after,
    _safe_close,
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


def _parse_origin(base_url: str) -> tuple[str, str, Optional[int], str]:
    parsed = urllib.parse.urlsplit(base_url)
    scheme = (parsed.scheme or "http").lower()
    host = parsed.hostname or ""
    port = parsed.port
    path_prefix = parsed.path.rstrip("/")
    return scheme, host, port, path_prefix


def _send_stream_body(
    conn: http.client.HTTPConnection,
    method: str,
    target: str,
    headers: dict[str, str],
    body: Union[bytes, bytearray, memoryview, BinaryIO, None],
    chunk_size: int = _STREAM_CHUNK_SIZE,
) -> http.client.HTTPResponse:
    """Send an HTTP request over conn, supporting bytes or BinaryIO (fixed-length or chunked)."""
    if body is None or isinstance(body, (bytes, bytearray, memoryview)):
        if body is not None:
            headers.setdefault("Content-Length", str(len(body)))
        conn.request(method, target, body=body, headers=headers)
        return conn.getresponse()

    # File-like BinaryIO: determine Content-Length if seekable, otherwise stream chunked.
    content_length: Optional[int] = None
    try:
        pos = body.tell()
        body.seek(0, os.SEEK_END)
        end = body.tell()
        body.seek(pos, os.SEEK_SET)
        content_length = max(0, end - pos)
    except (AttributeError, OSError, ValueError):
        content_length = None

    conn.putrequest(method, target)
    for k, v in headers.items():
        conn.putheader(k, v)
    if content_length is not None:
        conn.putheader("Content-Length", str(content_length))
        conn.endheaders()
        while True:
            chunk = body.read(chunk_size)
            if not chunk:
                break
            conn.send(chunk)
    else:
        conn.putheader("Transfer-Encoding", "chunked")
        conn.endheaders()
        while True:
            chunk = body.read(chunk_size)
            if not chunk:
                break
            conn.send(f"{len(chunk):x}\r\n".encode("ascii"))
            conn.send(chunk)
            conn.send(b"\r\n")
        conn.send(b"0\r\n\r\n")
    return conn.getresponse()


class SandboxClient:
    """HTTP client for Berth's org-scoped Isolated Sandboxes API.

    Uses a thread-safe stdlib ``http.client`` LIFO keep-alive connection pool.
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
        max_idle_conns: int = 16,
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
        self._timeout = float(timeout)
        self._max_retries = max(0, int(max_retries))
        self._retry_base = max(0.0, float(retry_base_delay))
        scheme, host, port, path_prefix = _parse_origin(base) if base else ("http", "", None, "")
        self._path_prefix = path_prefix
        self._pool: Optional[_ConnectionPool] = (
            _ConnectionPool(scheme, host, port, max_idle=max_idle_conns) if host else None
        )

    def close(self) -> None:
        if self._pool is not None:
            self._pool.close()

    def __enter__(self) -> "SandboxClient":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    def _sandbox_path_prefix(self) -> str:
        if self._project_id:
            return f"{self._path_prefix}/api/v1/orgs/{_seg(self._org_id)}/projects/{_seg(self._project_id)}/sandboxes"
        return f"{self._path_prefix}/api/v1/orgs/{_seg(self._org_id)}/sandboxes"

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

    def _send_pooled(
        self,
        method: str,
        target: str,
        headers: dict[str, str],
        data: Optional[bytes],
        timeout: float,
    ) -> tuple[int, str, Optional[str], bytes]:
        pool = self._pool
        assert pool is not None
        for stale_attempt in range(2):
            conn, reused = pool.acquire(timeout)
            keep = False
            try:
                resp = _send_stream_body(conn, method, target, dict(headers), data)
                status = resp.status
                content_type = resp.getheader("Content-Type") or ""
                retry_after = resp.getheader("Retry-After")
                raw = resp.read()
                keep = not resp.will_close
                return status, content_type, retry_after, raw
            except _STALE_CONN_ERRORS:
                if reused and stale_attempt == 0:
                    continue
                raise
            finally:
                pool.release(conn, keep)
        raise OSError("exhausted keep-alive retry")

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
        if not self._base_url or not self._org_id or not self._token or self._pool is None:
            raise BerthSandboxError(
                "missing_env",
                "base_url, org_id, and token are required (or set BERTH_PANEL, BERTH_ORG, BERTH_TOKEN)",
            )
        target = f"{self._sandbox_path_prefix()}{suffix}"
        if query:
            items = [(k, str(v)) for k, v in query.items() if v is not None and v != ""]
            if items:
                target = f"{target}?{urllib.parse.urlencode(items)}"

        data: Optional[bytes] = None
        headers = {
            "Authorization": f"Bearer {self._token}",
            "Accept": "application/json",
            "Connection": "keep-alive",
        }
        if body is not None:
            try:
                data = json.dumps(body).encode("utf-8")
            except (TypeError, ValueError) as e:
                raise BerthSandboxError("bad_request", f"cannot encode request: {e}") from e
            headers["Content-Type"] = "application/json"

        effective_timeout = self._timeout if timeout is None else float(timeout)
        can_retry = method in _IDEMPOTENT_METHODS
        max_attempts = 1 + (self._max_retries if can_retry else 0)

        status = 0
        content_type = ""
        raw = b""
        for attempt in range(max_attempts):
            try:
                status, content_type, retry_after, raw = self._send_pooled(
                    method, target, headers, data, effective_timeout
                )
            except (socket.timeout, TimeoutError) as e:
                raise BerthSandboxError("timeout", f"request timed out after {effective_timeout:g} s") from e
            except (OSError, http.client.HTTPException) as e:
                raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e

            if 200 <= status < 300:
                break
            if can_retry and status in _RETRYABLE_STATUSES and attempt + 1 < max_attempts:
                time.sleep(_retry_delay(attempt, self._retry_base, retry_after))
                continue
            raise _wrap_error(_response_error(status, raw, retry_after))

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
        timeout: Optional[float] = None,
    ) -> dict[str, Any]:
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


class SandboxDataClient:
    """Direct worker data-plane client using a per-sandbox bst_v1.* token (auto-fallback to panel).

    Uses a thread-safe stdlib ``http.client`` LIFO keep-alive pool and supports streaming
    ``BinaryIO`` uploads and chunked downloads.
    """

    def __init__(
        self,
        base_url: str,
        token: str,
        *,
        timeout: float = 90.0,
        max_retries: int = _DEFAULT_MAX_RETRIES,
        retry_base_delay: float = _DEFAULT_RETRY_BASE,
        max_idle_conns: int = 16,
    ) -> None:
        self._base_url = base_url.strip().rstrip("/")
        self._token = token.strip()
        self._timeout = float(timeout)
        self._max_retries = max(0, int(max_retries))
        self._retry_base = max(0.0, float(retry_base_delay))
        scheme, host, port, path_prefix = _parse_origin(self._base_url) if self._base_url else ("http", "", None, "")
        self._scheme = scheme
        self._host = host
        self._port = port
        self._path_prefix = path_prefix
        self._pool: Optional[_ConnectionPool] = (
            _ConnectionPool(scheme, host, port, max_idle=max_idle_conns) if host else None
        )

    def close(self) -> None:
        if self._pool is not None:
            self._pool.close()

    def __enter__(self) -> "SandboxDataClient":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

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
        if not self._base_url or not self._token or self._pool is None:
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
        assert self._pool is not None
        clean_path = path.strip()
        if not clean_path:
            raise BerthSandboxError("bad_request", "path is required")
        params = [("path", clean_path)]
        if mode:
            params.append(("mode", mode))
        if archive_tar_gz:
            params.append(("format", "tar.gz"))
        target = f"{self._path_prefix}/files/stream?{urllib.parse.urlencode(params)}"
        headers = {
            "Authorization": f"Bearer {self._token}",
            "Content-Type": "application/gzip" if archive_tar_gz else "application/octet-stream",
            "Connection": "keep-alive",
        }
        effective_timeout = self._timeout if timeout is None else float(timeout)

        # Determine if stream can be rewound for retry on stale socket or transient 429/5xx.
        start_pos: Optional[int] = None
        is_bytes = isinstance(data, (bytes, bytearray, memoryview))
        if not is_bytes:
            try:
                start_pos = data.tell()  # type: ignore[union-attr]
            except (AttributeError, OSError):
                start_pos = None
        can_replay = is_bytes or start_pos is not None
        max_attempts = 1 + (self._max_retries if can_replay else 0)

        for attempt in range(max_attempts):
            if attempt > 0 and start_pos is not None:
                data.seek(start_pos, os.SEEK_SET)  # type: ignore[union-attr]
            try:
                status, retry_after, raw = self._upload_once(target, headers, data, start_pos, effective_timeout, chunk_size)
            except (socket.timeout, TimeoutError) as e:
                raise BerthSandboxError("timeout", f"request timed out after {effective_timeout:g} s") from e
            except (OSError, http.client.HTTPException) as e:
                raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e

            if 200 <= status < 300:
                if raw.strip():
                    return json.loads(raw.decode("utf-8"))
                return {"path": clean_path, "size": len(data) if is_bytes else 0}
            if can_replay and status in _RETRYABLE_STATUSES and attempt + 1 < max_attempts:
                time.sleep(_retry_delay(attempt, self._retry_base, retry_after))
                continue
            raise _wrap_error(_response_error(status, raw, retry_after))
        raise BerthSandboxError("network", "upload failed")

    def _upload_once(
        self,
        target: str,
        headers: dict[str, str],
        data: Union[bytes, bytearray, memoryview, BinaryIO],
        start_pos: Optional[int],
        timeout: float,
        chunk_size: int,
    ) -> tuple[int, Optional[str], bytes]:
        assert self._pool is not None
        is_bytes = isinstance(data, (bytes, bytearray, memoryview))
        for stale_attempt in range(2):
            if stale_attempt > 0 and start_pos is not None:
                data.seek(start_pos, os.SEEK_SET)  # type: ignore[union-attr]
            conn, reused = self._pool.acquire(timeout)
            keep = False
            try:
                resp = _send_stream_body(conn, "PUT", target, dict(headers), data, chunk_size=chunk_size)
                raw = resp.read()
                keep = not resp.will_close
                return resp.status, resp.getheader("Retry-After"), raw
            except _STALE_CONN_ERRORS:
                if reused and stale_attempt == 0 and (is_bytes or start_pos is not None):
                    continue
                raise
            finally:
                self._pool.release(conn, keep)
        raise OSError("exhausted keep-alive retry")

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
        assert self._pool is not None
        clean_path = path.strip()
        if not clean_path:
            raise BerthSandboxError("bad_request", "path is required")
        params = [("path", clean_path)]
        if archive_tar_gz:
            params.append(("format", "tar.gz"))
        target = f"{self._path_prefix}/files/stream?{urllib.parse.urlencode(params)}"
        headers = {"Authorization": f"Bearer {self._token}", "Connection": "keep-alive"}
        effective_timeout = self._timeout if timeout is None else float(timeout)

        dest_start: Optional[int] = None
        if dest is not None:
            try:
                dest_start = dest.tell()
            except (AttributeError, OSError):
                dest_start = None
        can_retry = dest is None or dest_start is not None
        max_attempts = 1 + (self._max_retries if can_retry else 0)

        for attempt in range(max_attempts):
            if attempt > 0 and dest is not None and dest_start is not None:
                dest.seek(dest_start, os.SEEK_SET)
                try:
                    dest.truncate(dest_start)
                except (AttributeError, OSError):
                    pass
            try:
                status, retry_after, result = self._download_once(
                    target, headers, effective_timeout, dest, dest_start, chunk_size
                )
            except (socket.timeout, TimeoutError) as e:
                raise BerthSandboxError("timeout", f"request timed out after {effective_timeout:g} s") from e
            except (OSError, http.client.HTTPException) as e:
                raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e

            if 200 <= status < 300:
                return result
            err_body = result if isinstance(result, bytes) else b""
            if can_retry and status in _RETRYABLE_STATUSES and attempt + 1 < max_attempts:
                time.sleep(_retry_delay(attempt, self._retry_base, retry_after))
                continue
            raise _wrap_error(_response_error(status, err_body, retry_after))
        raise BerthSandboxError("network", "download failed")

    def _download_once(
        self,
        target: str,
        headers: dict[str, str],
        timeout: float,
        dest: Optional[BinaryIO],
        dest_start: Optional[int],
        chunk_size: int,
    ) -> tuple[int, Optional[str], Union[bytes, int]]:
        assert self._pool is not None
        for stale_attempt in range(2):
            conn, reused = self._pool.acquire(timeout)
            keep = False
            try:
                conn.request("GET", target, headers=headers)
                resp = conn.getresponse()
                retry_after = resp.getheader("Retry-After")
                if not (200 <= resp.status < 300):
                    err_body = resp.read()
                    keep = not resp.will_close
                    return resp.status, retry_after, err_body
                if dest is None:
                    raw = resp.read()
                    keep = not resp.will_close
                    return resp.status, retry_after, raw
                total = 0
                while True:
                    chunk = resp.read(chunk_size)
                    if not chunk:
                        break
                    dest.write(chunk)
                    total += len(chunk)
                keep = not resp.will_close
                return resp.status, retry_after, total
            except _STALE_CONN_ERRORS:
                if reused and stale_attempt == 0 and (dest is None or dest_start is not None):
                    if dest is not None and dest_start is not None:
                        dest.seek(dest_start, os.SEEK_SET)
                        try:
                            dest.truncate(dest_start)
                        except (AttributeError, OSError):
                            pass
                    continue
                raise
            finally:
                self._pool.release(conn, keep)
        raise OSError("exhausted keep-alive retry")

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
        assert self._pool is not None
        clean_path = path.strip()
        if not clean_path:
            raise BerthSandboxError("bad_request", "path is required")
        params = [("path", clean_path)]
        if archive_tar_gz:
            params.append(("format", "tar.gz"))
        target = f"{self._path_prefix}/files/stream?{urllib.parse.urlencode(params)}"
        headers = {"Authorization": f"Bearer {self._token}", "Connection": "keep-alive"}
        effective_timeout = self._timeout if timeout is None else float(timeout)

        conn: Optional[http.client.HTTPConnection] = None
        keep = False
        try:
            for stale_attempt in range(2):
                conn, reused = self._pool.acquire(effective_timeout)
                try:
                    conn.request("GET", target, headers=headers)
                    resp = conn.getresponse()
                    break
                except _STALE_CONN_ERRORS:
                    self._pool.release(conn, False)
                    conn = None
                    if reused and stale_attempt == 0:
                        continue
                    raise
            assert conn is not None
            if not (200 <= resp.status < 300):
                body = resp.read()
                retry_after = resp.getheader("Retry-After")
                keep = not resp.will_close
                raise _wrap_error(_response_error(resp.status, body, retry_after))
            while True:
                chunk = resp.read(chunk_size)
                if not chunk:
                    break
                yield chunk
            keep = not resp.will_close
        except BerthSandboxError:
            raise
        except (socket.timeout, TimeoutError) as e:
            raise BerthSandboxError("timeout", f"request timed out after {effective_timeout:g} s") from e
        except (OSError, http.client.HTTPException) as e:
            raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e
        finally:
            if conn is not None:
                self._pool.release(conn, keep)

    def watch_files(self, path: str = "/home/user", *, debounce_ms: int = 100, timeout: Optional[float] = None):
        """Yield parsed WatchEvent dicts from the worker SSE /files/watch stream."""
        self._require_ready()
        clean_path = path.strip() or "/home/user"
        params = [("path", clean_path), ("debounce_ms", str(debounce_ms))]
        target = f"{self._path_prefix}/files/watch?{urllib.parse.urlencode(params)}"
        headers = {"Authorization": f"Bearer {self._token}", "Accept": "text/event-stream"}
        eff_timeout = float(timeout) if timeout is not None else None
        if self._scheme == "https":
            conn: http.client.HTTPConnection = http.client.HTTPSConnection(
                self._host, self._port, timeout=eff_timeout, context=_shared_ssl_context()
            )
        else:
            conn = http.client.HTTPConnection(self._host, self._port, timeout=eff_timeout)
        try:
            conn.request("GET", target, headers=headers)
            resp = conn.getresponse()
            if not (200 <= resp.status < 300):
                body = resp.read()
                raise _wrap_error(_response_error(resp.status, body, resp.getheader("Retry-After")))
            event_name = ""
            while True:
                raw_line = resp.readline()
                if not raw_line:
                    break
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
        except BerthSandboxError:
            raise
        except (socket.timeout, TimeoutError) as e:
            raise BerthSandboxError("timeout", "watch stream timed out") from e
        except (OSError, http.client.HTTPException) as e:
            raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e
        finally:
            _safe_close(conn)
