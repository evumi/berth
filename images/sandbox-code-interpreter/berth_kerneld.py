#!/usr/bin/env python3
"""Berth sandbox local stateful code-interpreter kernel daemon.

Listens on a container-local Unix domain socket (/tmp/.berth-kerneld.sock) so it
works completely offline under network_mode=isolated without opening TCP ports.
Speaks newline-delimited JSON requests/responses.
"""

from __future__ import annotations

import ast
import base64
import contextlib
import ctypes
import io
import json
import os
import secrets
import signal
import socket
import sys
import threading
import time
import traceback

SOCK_PATH = sys.argv[1] if len(sys.argv) > 1 else "/tmp/.berth-kerneld.sock"
MAX_CONTEXTS = 16
MAX_CONCURRENT_CONNS = 64
MAX_OUTPUT_CHARS = 512 * 1024
MAX_TRACEBACK_CHARS = 64 * 1024
MAX_FIGURES = 8
MAX_IMAGE_BYTES = 2 * 1024 * 1024
MAX_REQ_BYTES = 4 * 1024 * 1024

_ENV_LOCK = threading.Lock()
_MPL_LOCK = threading.Lock()


class _ThreadLocalStream:
    """Routes sys.stdout / sys.stderr writes to a per-thread capture buffer."""

    def __init__(self, fallback):
        self._fallback = fallback
        self._local = threading.local()

    def _target(self):
        return getattr(self._local, "stream", None) or self._fallback

    @contextlib.contextmanager
    def capture(self, buf: io.StringIO):
        prev = getattr(self._local, "stream", None)
        self._local.stream = buf
        try:
            yield
        finally:
            self._local.stream = prev

    def write(self, s):
        return self._target().write(s)

    def writelines(self, lines):
        return self._target().writelines(lines)

    def flush(self):
        return self._target().flush()

    def isatty(self):
        return False

    def __getattr__(self, name):
        return getattr(self._target(), name)


_STDOUT_ROUTER = _ThreadLocalStream(sys.stdout)
_STDERR_ROUTER = _ThreadLocalStream(sys.stderr)
sys.stdout = _STDOUT_ROUTER  # type: ignore[assignment]
sys.stderr = _STDERR_ROUTER  # type: ignore[assignment]


def _raise_timeout_in_thread(tid: int):
    res = ctypes.pythonapi.PyThreadState_SetAsyncExc(
        ctypes.c_ulong(tid), ctypes.py_object(TimeoutError)
    )
    if res > 1:
        ctypes.pythonapi.PyThreadState_SetAsyncExc(ctypes.c_ulong(tid), None)


class PythonContext:
    def __init__(self, ctx_id: str, cwd: str, env: dict | None = None):
        self.id = ctx_id
        self.language = "python"
        self.cwd = cwd or "/home/user"
        self.env: dict[str, str] = {}
        if isinstance(env, dict):
            for k, v in env.items():
                if isinstance(k, str) and k:
                    self.env[k] = str(v)
        self.status = "ready"
        self.created_unix = int(time.time())
        self.execution_count = 0
        self.ns = {"__name__": "__main__", "__builtins__": __builtins__}
        self.lock = threading.Lock()

    def info(self) -> dict:
        return {
            "id": self.id,
            "language": self.language,
            "cwd": self.cwd,
            "status": self.status,
            "created_unix": self.created_unix,
        }

    def reset(self):
        with self.lock:
            self.ns = {"__name__": "__main__", "__builtins__": __builtins__}
            self.execution_count = 0

    def run(self, code: str, env: dict | None, timeout_ms: int) -> dict:
        with self.lock:
            return self._run_locked(code, env, timeout_ms)

    def _run_locked(self, code: str, env: dict | None, timeout_ms: int) -> dict:
        start = time.monotonic()
        self.execution_count += 1
        stdout_buf = io.StringIO()
        stderr_buf = io.StringIO()
        results: list[dict] = []
        err_obj = None

        saved_cwd = None
        saved_env: dict[str, str | None] = {}
        merged_env = dict(self.env)
        if env:
            for k, v in env.items():
                merged_env[k] = str(v)
        if merged_env:
            with _ENV_LOCK:
                for k, v in merged_env.items():
                    saved_env[k] = os.environ.get(k)
                    os.environ[k] = v

        timer: threading.Timer | None = None
        timer_lock = threading.Lock()
        finished = False
        timed_out = False
        if timeout_ms and timeout_ms > 0:
            tid = threading.get_ident()

            def _on_timeout():
                nonlocal timed_out
                with timer_lock:
                    if finished:
                        return
                    timed_out = True
                    _raise_timeout_in_thread(tid)

            timer = threading.Timer(max(timeout_ms / 1000.0, 0.05), _on_timeout)
            timer.daemon = True
            timer.start()

        try:
            if self.cwd and os.path.isdir(self.cwd):
                cur_cwd = os.getcwd()
                if cur_cwd != self.cwd:
                    saved_cwd = cur_cwd
                    os.chdir(self.cwd)
            with _STDOUT_ROUTER.capture(stdout_buf), _STDERR_ROUTER.capture(stderr_buf):
                tree = ast.parse(code, filename="<berth>", mode="exec")
                last_expr = None
                if tree.body and isinstance(tree.body[-1], ast.Expr):
                    last_expr = ast.Expression(tree.body.pop().value)
                    ast.fix_missing_locations(last_expr)
                if tree.body:
                    exec(compile(tree, "<berth>", "exec"), self.ns, self.ns)
                if last_expr is not None:
                    val = eval(compile(last_expr, "<berth>", "eval"), self.ns, self.ns)
                    if val is not None:
                        results.append(_format_rich(val))
                _collect_matplotlib_figures(results)
        except BaseException as exc:
            tb = traceback.format_exc()[:MAX_TRACEBACK_CHARS]
            if isinstance(exc, SystemExit):
                err_obj = {
                    "name": "SystemExit",
                    "value": str(exc.code)[:4096],
                    "traceback": tb,
                }
            elif isinstance(exc, TimeoutError) and timed_out and not str(exc):
                err_obj = {
                    "name": "TimeoutError",
                    "value": f"code execution timed out after {timeout_ms}ms",
                    "traceback": tb,
                }
            else:
                err_obj = {
                    "name": type(exc).__name__[:256],
                    "value": str(exc)[:4096],
                    "traceback": tb,
                }
        finally:
            if timer is not None:
                with timer_lock:
                    finished = True
                timer.cancel()
            if saved_cwd is not None:
                try:
                    os.chdir(saved_cwd)
                except OSError:
                    pass
            if saved_env:
                with _ENV_LOCK:
                    for k, old in saved_env.items():
                        if old is None:
                            os.environ.pop(k, None)
                        else:
                            os.environ[k] = old

        dur_ms = int((time.monotonic() - start) * 1000)
        return {
            "context": self.info(),
            "stdout": stdout_buf.getvalue()[:MAX_OUTPUT_CHARS],
            "stderr": stderr_buf.getvalue()[:MAX_OUTPUT_CHARS],
            "results": results,
            "error": err_obj,
            "execution_count": self.execution_count,
            "duration_ms": dur_ms,
        }


def _format_rich(val) -> dict:
    item: dict = {}
    if hasattr(val, "_repr_html_"):
        try:
            h = val._repr_html_()
            if isinstance(h, str) and h:
                item["html"] = h[:MAX_OUTPUT_CHARS]
        except Exception:
            pass
    if hasattr(val, "_repr_markdown_"):
        try:
            m = val._repr_markdown_()
            if isinstance(m, str) and m:
                item["markdown"] = m[:MAX_OUTPUT_CHARS]
        except Exception:
            pass
    if hasattr(val, "_repr_svg_"):
        try:
            s = val._repr_svg_()
            if isinstance(s, str) and s:
                item["svg"] = s[:MAX_OUTPUT_CHARS]
        except Exception:
            pass
    if hasattr(val, "_repr_png_"):
        try:
            p = val._repr_png_()
            if isinstance(p, bytes) and 0 < len(p) <= MAX_IMAGE_BYTES:
                item["png_base64"] = base64.b64encode(p).decode("ascii")
        except Exception:
            pass
    if hasattr(val, "_repr_jpeg_"):
        try:
            j = val._repr_jpeg_()
            if isinstance(j, bytes) and 0 < len(j) <= MAX_IMAGE_BYTES:
                item["jpeg_base64"] = base64.b64encode(j).decode("ascii")
        except Exception:
            pass
    if isinstance(val, (dict, list)):
        try:
            item["json"] = json.dumps(val, default=str)[:MAX_OUTPUT_CHARS]
        except Exception:
            pass
    item["text"] = repr(val)[:MAX_OUTPUT_CHARS]
    return item


def _collect_matplotlib_figures(results: list[dict]):
    plt = sys.modules.get("matplotlib.pyplot")
    if plt is None:
        return
    with _MPL_LOCK:
        try:
            nums = list(plt.get_fignums())
            for idx, num in enumerate(nums):
                fig = plt.figure(num)
                if idx < MAX_FIGURES:
                    buf = io.BytesIO()
                    fig.savefig(buf, format="png", bbox_inches="tight")
                    raw = buf.getvalue()
                    if 0 < len(raw) <= MAX_IMAGE_BYTES:
                        results.append({"png_base64": base64.b64encode(raw).decode("ascii")})
                plt.close(fig)
        except Exception:
            pass


class KernelDaemon:
    def __init__(self):
        self.lock = threading.Lock()
        self.contexts: dict[str, PythonContext] = {}

    def handle(self, req: dict) -> dict:
        op = req.get("op") or ""
        if op == "create_context":
            lang = (req.get("language") or "python").strip().lower()
            if lang not in ("python", "python3", "py"):
                return {"_error": f"unsupported language {lang!r}; supported: python"}
            cid = "ctx_" + secrets.token_hex(6)
            env = req.get("env") if isinstance(req.get("env"), dict) else None
            ctx = PythonContext(cid, req.get("cwd") or "/home/user", env=env)
            with self.lock:
                if len(self.contexts) >= MAX_CONTEXTS:
                    return {"_error": f"maximum code contexts ({MAX_CONTEXTS}) reached"}
                self.contexts[cid] = ctx
            return {"context": ctx.info()}

        if op == "list_contexts":
            with self.lock:
                ctxs = list(self.contexts.values())
            return {"contexts": [c.info() for c in ctxs]}

        if op == "delete_context":
            cid = (req.get("context_id") or "").strip()
            with self.lock:
                if cid not in self.contexts:
                    return {"_error": "context not found", "_code": "not_found"}
                del self.contexts[cid]
            return {"ok": True}

        if op == "restart_context":
            cid = (req.get("context_id") or "").strip()
            with self.lock:
                ctx = self.contexts.get(cid)
            if ctx is None:
                return {"_error": "context not found", "_code": "not_found"}
            ctx.reset()
            return {"context": ctx.info()}

        if op == "run_code":
            cid = (req.get("context_id") or "").strip()
            with self.lock:
                if cid == "":
                    ctx = self.contexts.get("default")
                    if ctx is None:
                        if len(self.contexts) >= MAX_CONTEXTS:
                            return {"_error": f"maximum code contexts ({MAX_CONTEXTS}) reached"}
                        ctx = PythonContext("default", req.get("cwd") or "/home/user")
                        self.contexts["default"] = ctx
                else:
                    ctx = self.contexts.get(cid)
                    if ctx is None:
                        return {"_error": "context not found", "_code": "not_found"}
            code = req.get("code") or ""
            env = req.get("env") if isinstance(req.get("env"), dict) else None
            timeout_ms = int(req.get("timeout_ms") or 30000)
            return ctx.run(code, env, timeout_ms)

        return {"_error": f"unsupported code op {op!r}"}


def _handle_conn(conn: socket.socket, daemon: KernelDaemon, sem: threading.Semaphore):
    try:
        with conn:
            try:
                conn.settimeout(5.0)
                data = bytearray()
                while len(data) < MAX_REQ_BYTES:
                    chunk = conn.recv(65536)
                    if not chunk:
                        break
                    data.extend(chunk)
                    if b"\n" in chunk:
                        break
                line = data.split(b"\n", 1)[0].decode("utf-8", errors="replace").strip()
                if not line:
                    return
                req = json.loads(line)
                conn.settimeout(None)
                resp = daemon.handle(req)
            except Exception as exc:
                resp = {"_error": str(exc)[:4096]}
            try:
                conn.settimeout(5.0)
                conn.sendall((json.dumps(resp) + "\n").encode("utf-8"))
            except OSError:
                pass
    finally:
        sem.release()


def main():
    if os.path.exists(SOCK_PATH):
        try:
            os.unlink(SOCK_PATH)
        except OSError:
            pass
    srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    srv.bind(SOCK_PATH)
    os.chmod(SOCK_PATH, 0o600)
    srv.listen(32)
    daemon = KernelDaemon()
    sem = threading.Semaphore(MAX_CONCURRENT_CONNS)

    def _stop(_sig, _frame):
        try:
            srv.close()
        finally:
            try:
                os.unlink(SOCK_PATH)
            except OSError:
                pass
            sys.exit(0)

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)

    while True:
        try:
            conn, _ = srv.accept()
        except OSError:
            break
        sem.acquire()
        t = threading.Thread(target=_handle_conn, args=(conn, daemon, sem), daemon=True)
        t.start()


if __name__ == "__main__":
    main()
