"""Stdlib-only client for Berth Isolated Sandboxes (/api/v1/orgs/{org}/sandboxes...)."""

from __future__ import annotations

import json
import os
import socket
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Mapping, Optional, Sequence

from . import BerthConfigError, _response_error

__all__ = ["BerthSandboxError", "SandboxClient"]

_DEFAULT_TIMEOUT = 90.0
_EXEC_DEFAULT_TIMEOUT_MS = 60_000
_EXEC_TIMEOUT_BUFFER_S = 30.0
_EXEC_MAX_TIMEOUT_S = 630.0
_LONG_OP_TIMEOUT_S = 330.0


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


class SandboxClient:
    """HTTP client for Berth's org-scoped Isolated Sandboxes API.

    Uses only the Python standard library (``urllib.request``).
    """

    def __init__(
        self,
        base_url: Optional[str] = None,
        org_id: Optional[str] = None,
        token: Optional[str] = None,
        *,
        timeout: float = 90.0,
    ) -> None:
        raw_url = base_url if base_url is not None else (os.environ.get("BERTH_PANEL") or os.environ.get("BERTH_URL") or "")
        raw_org = org_id if org_id is not None else os.environ.get("BERTH_ORG", "")
        raw_token = token if token is not None else os.environ.get("BERTH_TOKEN", "")
        base = raw_url.strip().rstrip("/")
        if base.endswith("/api/v1"):
            base = base[: -len("/api/v1")]
        self._base_url = base
        self._org_id = raw_org.strip()
        self._token = raw_token.strip()
        self._timeout = float(timeout)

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

    def _request(
        self,
        method: str,
        suffix: str,
        *,
        query: Optional[Mapping[str, Any]] = None,
        body: Any = None,
        timeout: Optional[float] = None,
    ) -> tuple[Any, str]:
        if not self._base_url or not self._org_id or not self._token:
            raise BerthSandboxError(
                "missing_env",
                "base_url, org_id, and token are required (or set BERTH_PANEL, BERTH_ORG, BERTH_TOKEN)",
            )
        url = f"{self._base_url}/api/v1/orgs/{_seg(self._org_id)}/sandboxes{suffix}"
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
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=effective_timeout) as resp:
                status = resp.status
                content_type = resp.headers.get("Content-Type", "")
                raw = resp.read()
        except urllib.error.HTTPError as e:
            try:
                err_body = e.read()
                retry_after = e.headers.get("Retry-After") if e.headers else None
                status = e.code
            finally:
                e.close()
            raise _wrap_error(_response_error(status, err_body, retry_after)) from None
        except (socket.timeout, TimeoutError) as e:
            raise BerthSandboxError("timeout", f"request timed out after {effective_timeout:g} s") from e
        except urllib.error.URLError as e:
            if isinstance(e.reason, (socket.timeout, TimeoutError)):
                raise BerthSandboxError("timeout", f"request timed out after {effective_timeout:g} s") from e
            raise BerthSandboxError("network", f"request failed: {e.reason}") from e
        except OSError as e:
            raise BerthSandboxError("network", f"{type(e).__name__}: {e}") from e

        if status == 204 or not raw.strip():
            return None, content_type
        if "application/json" in content_type.lower() or raw.lstrip()[:1] in (b"{", b"["):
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
        image: Optional[str] = None,
        registry_credential_id: Optional[str] = None,
        node_id: Optional[str] = None,
        cpu_milli: Optional[int] = None,
        memory_mb: Optional[int] = None,
        disk_mb: Optional[int] = None,
        pids_limit: Optional[int] = None,
        network_mode: Optional[str] = None,
        egress_allowlist: Optional[Sequence[str]] = None,
        runtime_mode: Optional[str] = None,
        rootfs_mode: Optional[str] = None,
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
            "image": image,
            "registry_credential_id": registry_credential_id,
            "node_id": node_id,
            "cpu_milli": cpu_milli,
            "memory_mb": memory_mb,
            "disk_mb": disk_mb,
            "pids_limit": pids_limit,
            "network_mode": network_mode,
            "egress_allowlist": list(egress_allowlist) if egress_allowlist is not None else None,
            "runtime_mode": runtime_mode,
            "rootfs_mode": rootfs_mode,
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
        limit: Optional[int] = None,
    ) -> list[dict[str, Any]]:
        query = {
            "status": status.strip() if status is not None else None,
            "node_id": node_id.strip() if node_id is not None else None,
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
        data, _ = self._request("GET", "/snapshots")
        return _extract_list(data, ("items", "snapshots"))

    def delete_snapshot(self, snapshot_id: str) -> None:
        snapshot_id = snapshot_id.strip()
        if not snapshot_id:
            raise BerthSandboxError("bad_request", "snapshot_id is required")
        self._request("DELETE", f"/snapshots/{_seg(snapshot_id)}")
