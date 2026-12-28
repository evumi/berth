"""Client for Berth project Config.

The first read fetches the whole document once; later reads are served from memory. A daemon
thread long-polls (``?wait=55`` with ``If-None-Match``) to keep it fresh, backing off with
jitter on errors. Config is readable by organization members: do not put secrets in it.
"""

from __future__ import annotations

import copy
import email.utils
import http.client
import json
import os
import random
import socket
import ssl
import threading
import time
import urllib.parse
from typing import Any, Callable, Iterable, Optional, Union

__all__ = ["BerthConfigError", "BerthSandboxError", "Client", "SandboxClient", "SandboxDataClient", "get", "get_all", "subscribe", "close"]
__version__ = "0.1.0"

Document = dict
_TRANSIENT = {"network", "timeout", "unavailable", "rate_limited", "invalid_response"}
_IMMUTABLE_SCALARS = (str, int, float, bool, type(None))

_SSL_CONTEXT_LOCK = threading.Lock()
_SSL_CONTEXT: Optional[ssl.SSLContext] = None


def _shared_ssl_context() -> ssl.SSLContext:
    global _SSL_CONTEXT
    ctx = _SSL_CONTEXT
    if ctx is None:
        with _SSL_CONTEXT_LOCK:
            if _SSL_CONTEXT is None:
                _SSL_CONTEXT = ssl.create_default_context()
            ctx = _SSL_CONTEXT
    return ctx


def _clone(v: Any) -> Any:
    """Fast-path deep clone for JSON-shaped documents, avoiding copy.deepcopy on scalars."""
    if isinstance(v, _IMMUTABLE_SCALARS):
        return v
    if isinstance(v, dict):
        return {k: _clone(val) for k, val in v.items()}
    if isinstance(v, list):
        return [_clone(item) for item in v]
    return copy.deepcopy(v)


class _ConnectionPool:
    """Thread-safe LIFO HTTP/HTTPS keep-alive connection pool backed by stdlib http.client."""

    def __init__(self, scheme: str, host: str, port: Optional[int], *, max_idle: int = 16) -> None:
        self._scheme = scheme
        self._host = host
        self._port = port
        self._max_idle = max(1, int(max_idle))
        self._lock = threading.Lock()
        self._idle: list[http.client.HTTPConnection] = []
        self._closed = False

    def acquire(self, timeout: Optional[float]) -> tuple[http.client.HTTPConnection, bool]:
        """Return (conn, reused). Raises OSError if closed."""
        with self._lock:
            if self._closed:
                raise OSError("connection pool is closed")
            while self._idle:
                conn = self._idle.pop()
                if conn.sock is not None:
                    conn.timeout = timeout
                    try:
                        conn.sock.settimeout(timeout)
                    except OSError:
                        _safe_close(conn)
                        continue
                    return conn, True
                _safe_close(conn)
        return self._new_connection(timeout), False

    def _new_connection(self, timeout: Optional[float]) -> http.client.HTTPConnection:
        if self._scheme == "https":
            return http.client.HTTPSConnection(
                self._host,
                self._port,
                timeout=timeout,
                context=_shared_ssl_context(),
            )
        return http.client.HTTPConnection(self._host, self._port, timeout=timeout)

    def release(self, conn: http.client.HTTPConnection, reusable: bool) -> None:
        if not reusable or conn.sock is None:
            _safe_close(conn)
            return
        discard: Optional[http.client.HTTPConnection] = None
        with self._lock:
            if self._closed:
                discard = conn
            elif len(self._idle) >= self._max_idle:
                # LIFO keeps the hottest sockets warm; evict the oldest idle socket.
                discard = self._idle.pop(0)
                self._idle.append(conn)
            else:
                self._idle.append(conn)
        if discard is not None:
            _safe_close(discard)

    def close(self) -> None:
        with self._lock:
            self._closed = True
            conns = self._idle
            self._idle = []
        for conn in conns:
            _safe_close(conn)


def _safe_close(conn: http.client.HTTPConnection) -> None:
    try:
        conn.close()
    except Exception:
        pass


_STALE_CONN_ERRORS = (
    http.client.RemoteDisconnected,
    http.client.BadStatusLine,
    http.client.CannotSendRequest,
    http.client.ResponseNotReady,
    ConnectionResetError,
    BrokenPipeError,
)


class BerthConfigError(Exception):
    """code: unauthorized, not_found, bad_request, unavailable, rate_limited, timeout, network,
    invalid_response, missing_env, fallback, closed, subscriber."""

    def __init__(self, code: str, message: str, status: Optional[int] = None, retry_after: Optional[float] = None):
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message
        self.status = status
        self.retry_after = retry_after  # seconds, from Retry-After on 429


def _retry_after(v: Optional[str]) -> Optional[float]:
    if not v:
        return None
    try:
        return max(0.0, float(v))
    except ValueError:
        pass
    try:
        return max(0.0, email.utils.parsedate_to_datetime(v).timestamp() - time.time())
    except (TypeError, ValueError):
        return None


def _response_error(status: int, body: bytes, retry_after: Optional[str]) -> BerthConfigError:
    code = {400: "bad_request", 401: "unauthorized", 403: "unauthorized", 404: "not_found", 429: "rate_limited"}.get(
        status, "unavailable" if status >= 500 else "bad_request"
    )
    message = f"HTTP {status}"
    try:
        err = json.loads(body).get("error") or {}
        if isinstance(err.get("code"), str) and status != 429:
            code = err["code"]
        if isinstance(err.get("message"), str) and err["message"]:
            message = err["message"]
    except (ValueError, AttributeError):
        pass
    return BerthConfigError(code, message, status, _retry_after(retry_after) if status == 429 else None)


class Client:
    def __init__(
        self,
        url: Optional[str] = None,
        token: Optional[str] = None,
        fallback: Union[str, os.PathLike, dict, None] = None,
        timeout: float = 5.0,
        wait: int = 55,
        poll: bool = True,
        min_backoff: float = 1.0,
        max_backoff: float = 30.0,
        on_error: Optional[Callable[[BerthConfigError], None]] = None,
    ):
        url = url if url is not None else os.environ.get("BERTH_CONFIG_URL", "")
        self._token = token if token is not None else os.environ.get("BERTH_CONFIG_TOKEN", "")
        self._endpoint = None
        self._pool: Optional[_ConnectionPool] = None
        if url and self._token:
            base = url.rstrip("/")
            if base.endswith("/v1"):
                base = base[:-3]
            ep = urllib.parse.urlsplit(base + "/v1/config")
            self._endpoint = ep
            if ep.hostname:
                self._pool = _ConnectionPool(ep.scheme or "http", ep.hostname, ep.port, max_idle=4)
        self._fallback = fallback
        self._timeout = timeout
        self._wait = min(60, max(1, int(wait)))
        self._poll = poll
        self._min_backoff = min_backoff
        self._max_backoff = max_backoff
        self._on_error = on_error

        self._lock = threading.Lock()  # guards state below
        self._load_lock = threading.Lock()  # one first fetch at a time
        self._doc: Optional[dict] = None
        self._etag = ""
        self._version = 0
        self._subs: dict = {}
        self._next_id = 0
        self._stop = threading.Event()
        self._thread: Optional[threading.Thread] = None
        self._conn: Optional[http.client.HTTPConnection] = None

    # -- reads -------------------------------------------------------------------------------

    def get(self, key: str, default: Any = None) -> Any:
        doc = self._load()
        return _clone(doc[key]) if key in doc else default

    def get_all(self, keys: Optional[Iterable[str]] = None) -> dict:
        doc = self._load()
        if keys is None:
            return _clone(doc)
        return {k: _clone(doc[k]) for k in keys if k in doc}

    def has(self, key: str) -> bool:
        return key in self._load()

    def digest(self) -> str:
        """Current ETag without quotes ("" on fallback)."""
        self._load()
        with self._lock:
            return self._etag.removeprefix("W/").strip('"')

    def version(self) -> int:
        self._load()
        with self._lock:
            return self._version

    def subscribe(self, cb: Callable[[dict], None]) -> Callable[[], None]:
        """Calls cb(new_document) from the poll thread after each change. Returns unsubscribe."""
        with self._lock:
            sid = self._next_id
            self._next_id += 1
            self._subs[sid] = cb
        try:
            self._load()
        except BerthConfigError as e:
            self._report(e)

        def unsubscribe() -> None:
            with self._lock:
                self._subs.pop(sid, None)

        return unsubscribe

    def close(self) -> None:
        """Stops the poll thread, aborts its in-flight request, and closes pooled sockets."""
        self._stop.set()
        with self._lock:
            self._subs.clear()
            conn = self._conn
        if conn is not None and conn.sock is not None:
            try:
                conn.sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
        t = self._thread
        if t is not None and t is not threading.current_thread():
            t.join(timeout=2)
        if self._pool is not None:
            self._pool.close()

    def __enter__(self) -> "Client":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    # -- internals ---------------------------------------------------------------------------

    def _load(self) -> dict:
        doc = self._doc
        if doc is not None:
            return doc
        with self._load_lock:
            if self._doc is not None:
                return self._doc
            if self._stop.is_set():
                raise BerthConfigError("closed", "client closed")
            self._init()
            return self._doc  # type: ignore[return-value]

    def _init(self) -> None:
        if self._endpoint is None:
            if self._fallback is None:
                raise BerthConfigError("missing_env", "BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set and no fallback was given")
            self._doc = self._read_fallback()
            return
        try:
            self._request(long_poll=False)
        except BerthConfigError as e:
            if self._fallback is None or e.code not in _TRANSIENT:
                raise
            self._report(e)
            self._doc = self._read_fallback()
        if self._poll and self._thread is None:
            self._thread = threading.Thread(target=self._poll_loop, name="berth-config-poll", daemon=True)
            self._thread.start()

    def _read_fallback(self) -> dict:
        fb = self._fallback
        try:
            if isinstance(fb, dict):
                doc = _clone(fb)
            else:
                with open(fb, encoding="utf-8") as f:  # type: ignore[arg-type]
                    doc = json.load(f)
        except (OSError, ValueError) as e:
            raise BerthConfigError("fallback", f"cannot read fallback: {e}") from e
        if not isinstance(doc, dict):
            raise BerthConfigError("fallback", "fallback must be a JSON object")
        return doc

    def _request(self, long_poll: bool) -> bool:
        """One request over the keep-alive pool. On 200 stores the document. Returns True when changed."""
        ep = self._endpoint
        pool = self._pool
        assert ep is not None and pool is not None
        path = ep.path
        timeout = self._timeout
        headers = {
            "Authorization": f"Bearer {self._token}",
            "Accept": "application/json",
            "Connection": "keep-alive",
        }
        with self._lock:
            etag = self._etag
        if long_poll:
            path += f"?wait={self._wait}"
            timeout += self._wait
            if etag:
                headers["If-None-Match"] = etag

        res: Optional[http.client.HTTPResponse] = None
        body = b""
        for attempt in range(2):
            try:
                conn, reused = pool.acquire(timeout)
            except OSError as e:
                if self._stop.is_set():
                    raise BerthConfigError("closed", "client closed") from e
                raise BerthConfigError("network", f"{type(e).__name__}: {e}") from e
            keep = False
            try:
                if conn.sock is None:
                    conn.connect()
                # Register active socket so close() can shut it down immediately during long-poll.
                with self._lock:
                    if self._stop.is_set():
                        raise BerthConfigError("closed", "client closed")
                    self._conn = conn
                conn.request("GET", path, headers=headers)
                res = conn.getresponse()
                body = res.read()
                keep = (not res.will_close) and (not self._stop.is_set())
                break
            except _STALE_CONN_ERRORS as e:
                if reused and attempt == 0 and not self._stop.is_set():
                    continue
                if self._stop.is_set():
                    raise BerthConfigError("closed", "client closed") from e
                raise BerthConfigError("network", f"{type(e).__name__}: {e}") from e
            except (socket.timeout, TimeoutError) as e:
                raise BerthConfigError("timeout", f"request timed out after {timeout:g} s") from e
            except (OSError, http.client.HTTPException) as e:
                if self._stop.is_set():
                    raise BerthConfigError("closed", "client closed") from e
                raise BerthConfigError("network", f"{type(e).__name__}: {e}") from e
            finally:
                with self._lock:
                    if self._conn is conn:
                        self._conn = None
                pool.release(conn, keep)

        assert res is not None
        if res.status == 304:
            return False
        if res.status != 200:
            raise _response_error(res.status, body, res.getheader("Retry-After"))
        try:
            doc = json.loads(body)
        except ValueError:
            doc = None
        if not isinstance(doc, dict):
            raise BerthConfigError("invalid_response", "config document is not a JSON object", 200)
        new_tag = res.getheader("ETag") or ""
        try:
            ver = int(res.getheader("Berth-Config-Version") or 0)
        except ValueError:
            ver = 0
        with self._lock:
            if self._doc is not None and new_tag and new_tag == self._etag:
                return False
            self._doc, self._etag, self._version = doc, new_tag, ver
        return True

    def _poll_loop(self) -> None:
        failures = 0
        while not self._stop.is_set():
            started = time.monotonic()
            try:
                if self._request(long_poll=True):
                    self._notify()
                failures = 0
                delay = self._min_backoff - (time.monotonic() - started)  # never poll faster than min_backoff
            except BerthConfigError as e:
                if self._stop.is_set():
                    return
                self._report(e)
                failures += 1
                delay = min(self._max_backoff, self._min_backoff * 2 ** (failures - 1)) * (0.5 + random.random() / 2)
                if e.code == "rate_limited" and e.retry_after is not None:
                    delay = min(e.retry_after, 300.0)
            except Exception as e:  # never let the thread die silently
                self._report(BerthConfigError("network", f"{type(e).__name__}: {e}"))
                failures += 1
                delay = self._max_backoff
            if delay > 0:
                self._stop.wait(delay)

    def _notify(self) -> None:
        with self._lock:
            subs = list(self._subs.values())
            doc = self._doc
        for cb in subs:
            try:
                cb(_clone(doc))
            except Exception as e:
                self._report(BerthConfigError("subscriber", str(e)))

    def _report(self, e: BerthConfigError) -> None:
        if self._on_error is not None:
            try:
                self._on_error(e)
            except Exception:
                pass


_default: Optional[Client] = None
_default_lock = threading.Lock()


def _client() -> Client:
    global _default
    with _default_lock:
        if _default is None:
            _default = Client()
        return _default


def get(key: str, default: Any = None) -> Any:
    """Reads a key using a client built from BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN."""
    return _client().get(key, default)


def get_all(keys: Optional[Iterable[str]] = None) -> dict:
    return _client().get_all(keys)


def subscribe(cb: Callable[[dict], None]) -> Callable[[], None]:
    return _client().subscribe(cb)


def close() -> None:
    global _default
    with _default_lock:
        c, _default = _default, None
    if c is not None:
        c.close()


from .sandboxes import BerthSandboxError, SandboxClient, SandboxDataClient  # noqa: E402
