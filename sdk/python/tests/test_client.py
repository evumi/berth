import hashlib
import json
import os
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock
from urllib.parse import parse_qs, urlsplit

import berth_config
from berth_config import BerthConfigError, Client

TOKEN = "bcfg_test_secret_token"


class FakeServer:
    """Implements the Config HTTP contract."""

    def __init__(self):
        self.lock = threading.Lock()
        self.changed = threading.Condition(self.lock)
        self.doc = {}
        self.version = 0
        self.seen = []  # (wait, if_none_match, monotonic time)
        self.failures = []  # (status, headers, wait_only)
        self.aborted = 0
        srv = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_GET(self):
                srv.handle(self)

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.daemon_threads = True
        self.url = f"http://127.0.0.1:{self.httpd.server_address[1]}"
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()
        self.set({"flag": True, "limits": {"rpm": 60}})

    def stop(self):
        with self.lock:
            self.changed.notify_all()
        self.httpd.shutdown()
        self.httpd.server_close()

    def etag_locked(self):
        return '"' + hashlib.sha256(json.dumps(self.doc, sort_keys=True).encode()).hexdigest()[:16] + '"'

    def etag(self):
        with self.lock:
            return self.etag_locked()

    def set(self, doc):
        with self.lock:
            self.doc = doc
            self.version += 1
            self.changed.notify_all()

    def polls(self):
        with self.lock:
            return [s for s in self.seen if s[0]]

    def send(self, h, status, body=None, headers=None):
        h.send_response(status)
        for k, v in (headers or {}).items():
            h.send_header(k, v)
        data = b"" if body is None else json.dumps(body).encode()
        if status != 304:
            h.send_header("Content-Type", "application/json")
            h.send_header("Content-Length", str(len(data)))
        h.end_headers()
        if status != 304:
            h.wfile.write(data)

    def handle(self, h):
        u = urlsplit(h.path)
        wait = int(parse_qs(u.query).get("wait", ["0"])[0])
        inm = h.headers.get("If-None-Match")
        with self.lock:
            self.seen.append((wait > 0, inm, time.monotonic()))
            if self.failures and (not self.failures[0][2] or wait > 0):
                status, headers, _ = self.failures.pop(0)
                fail = (status, headers)
            else:
                fail = None
        if fail:
            return self.send(h, fail[0], {"error": {"code": "unavailable", "message": "down"}}, fail[1])
        if h.headers.get("Authorization") != f"Bearer {TOKEN}":
            return self.send(h, 401, {"error": {"code": "unauthorized", "message": "bad token"}})
        if u.path != "/v1/config":
            return self.send(h, 404, {"error": {"code": "not_found", "message": "no route"}})
        with self.lock:
            if wait > 0 and inm == self.etag_locked():
                self.changed.wait_for(lambda: inm != self.etag_locked(), timeout=wait)
            tag, ver, doc = self.etag_locked(), self.version, self.doc
        headers = {"ETag": tag, "Berth-Config-Version": str(ver)}
        try:
            if inm == tag:
                self.send(h, 304, None, headers)
            else:
                self.send(h, 200, doc, headers)
        except OSError:
            with self.lock:
                self.aborted += 1


def eventually(cond, timeout=3.0):
    end = time.monotonic() + timeout
    while not cond():
        if time.monotonic() > end:
            raise AssertionError("condition not met in time")
        time.sleep(0.005)


class ClientTest(unittest.TestCase):
    def setUp(self):
        self.srv = FakeServer()
        self.clients = []

    def tearDown(self):
        for c in self.clients:
            c.close()
        self.srv.stop()

    def client(self, **kw):
        opts = dict(url=self.srv.url, token=TOKEN, wait=1, min_backoff=0.02, max_backoff=0.2)
        opts.update(kw)
        c = Client(**opts)
        self.clients.append(c)
        return c

    def test_reads_are_cached(self):
        c = self.client()
        threads = [threading.Thread(target=c.get, args=("flag",)) for _ in range(10)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertIs(c.get("flag"), True)
        self.assertEqual(c.get_all(), {"flag": True, "limits": {"rpm": 60}})
        self.assertEqual(c.get_all(["flag", "nope"]), {"flag": True})
        self.assertTrue(c.has("limits"))
        self.assertFalse(c.has("nope"))
        self.assertEqual(c.get("nope", 7), 7)
        self.assertEqual(c.version(), 1)
        self.assertEqual(c.digest(), self.srv.etag().strip('"'))
        c.get("limits")["rpm"] = 1  # copies
        self.assertEqual(c.get("limits"), {"rpm": 60})
        self.assertEqual(len([s for s in self.srv.seen if not s[0]]), 1)

    def test_base_url_forms(self):
        for u in (self.srv.url + "/", self.srv.url + "/v1"):
            self.assertIs(self.client(url=u, poll=False).get("flag"), True)

    def test_long_poll_304_keeps_cache(self):
        c = self.client()
        calls = []
        c.subscribe(calls.append)
        eventually(lambda: len(self.srv.polls()) >= 2, 4)
        self.assertEqual(self.srv.polls()[0][1], self.srv.etag())
        self.assertEqual(calls, [])

    def test_long_poll_wakes_on_change(self):
        c = self.client(wait=30)
        got = []
        c.subscribe(got.append)
        eventually(lambda: len(self.srv.polls()) == 1)
        start = time.monotonic()
        self.srv.set({"flag": False})
        eventually(lambda: len(got) == 1)
        self.assertLess(time.monotonic() - start, 1)
        self.assertEqual(got[0], {"flag": False})
        self.assertIs(c.get("flag"), False)
        self.assertEqual(c.version(), 2)
        self.assertLessEqual(len(self.srv.polls()), 2)  # one in flight

    def test_backoff_and_recovery(self):
        errors = []
        self.srv.failures = [(503, {}, True)] * 5
        c = self.client(min_backoff=0.04, max_backoff=0.12, on_error=errors.append)
        got = []
        c.subscribe(got.append)
        eventually(lambda: len(self.srv.polls()) >= 6)
        at = [p[2] for p in self.srv.polls()]
        gaps = [b - a for a, b in zip(at, at[1:6])]
        # jitter is 50..100% of 40, 80, 120(cap), 120, 120 ms
        self.assertGreaterEqual(gaps[0], 0.015)
        self.assertLess(gaps[0], 0.08)
        self.assertGreaterEqual(gaps[2], 0.055)
        for g in gaps:
            self.assertLess(g, 0.25)
        self.assertEqual([e.code for e in errors], ["unavailable"] * 5)
        self.srv.set({"flag": "back"})
        eventually(lambda: len(got) == 1)

    def test_retry_after(self):
        errors = []
        self.srv.failures = [(429, {"Retry-After": "1"}, True)]
        c = self.client(on_error=errors.append)
        c.get("flag")
        eventually(lambda: len(self.srv.polls()) >= 2, 4)
        a, b = self.srv.polls()[:2]
        self.assertGreaterEqual(b[2] - a[2], 0.95)
        self.assertEqual((errors[0].code, errors[0].status, errors[0].retry_after), ("rate_limited", 429, 1.0))

    def test_unauthorized_does_not_fall_back_or_leak(self):
        secret = "bcfg_wrong_secret_value"
        c = self.client(token=secret, fallback={"flag": "local"})
        with self.assertRaises(BerthConfigError) as cm:
            c.get("flag")
        self.assertEqual((cm.exception.code, cm.exception.status), ("unauthorized", 401))
        self.assertNotIn(secret, str(cm.exception) + repr(cm.exception))

    def test_first_load_retried(self):
        self.srv.failures = [(503, {}, False)]
        c = self.client()
        with self.assertRaises(BerthConfigError) as cm:
            c.get("flag")
        self.assertEqual(cm.exception.code, "unavailable")
        self.assertIs(c.get("flag"), True)

    def test_missing_env(self):
        with mock.patch.dict(os.environ, {"BERTH_CONFIG_URL": "", "BERTH_CONFIG_TOKEN": ""}):
            c = Client()
            with self.assertRaises(BerthConfigError) as cm:
                c.get("x")
            self.assertEqual(cm.exception.code, "missing_env")

    def test_fallback_file(self):
        with tempfile.TemporaryDirectory() as d:
            f = os.path.join(d, "config.json")
            with open(f, "w") as fh:
                json.dump({"flag": "local"}, fh)
            c = Client(url="", token="", fallback=f)
            self.assertEqual(c.get("flag"), "local")
            self.assertEqual((c.version(), c.digest()), (0, ""))
            with self.assertRaises(BerthConfigError) as cm:
                Client(url="", token="", fallback=f + ".missing").get("flag")
            self.assertEqual(cm.exception.code, "fallback")

    def test_fallback_when_unreachable_then_recovers(self):
        errors = []
        self.srv.failures = [(503, {}, False)]
        c = self.client(fallback={"flag": "local"}, on_error=errors.append)
        got = []
        c.subscribe(got.append)
        self.assertEqual(c.get("flag"), "local")
        self.assertEqual(errors[0].code, "unavailable")
        eventually(lambda: len(got) == 1)
        self.assertEqual(got[0], {"flag": True, "limits": {"rpm": 60}})
        self.assertIsNone(self.srv.polls()[0][1])

    def test_unsubscribe(self):
        c = self.client(wait=30)
        a, b = [], []
        off = c.subscribe(a.append)
        c.subscribe(b.append)
        off()
        eventually(lambda: len(self.srv.polls()) == 1)
        self.srv.set({"v": 1})
        eventually(lambda: len(b) == 1)
        self.assertEqual(a, [])

    def test_subscriber_exception_is_reported(self):
        errors = []
        c = self.client(wait=30, on_error=errors.append)
        got = []
        c.subscribe(lambda d: 1 / 0)
        c.subscribe(got.append)
        eventually(lambda: len(self.srv.polls()) == 1)
        self.srv.set({"v": 1})
        eventually(lambda: len(got) == 1)
        self.assertEqual(errors[0].code, "subscriber")

    def test_close_stops_polling(self):
        c = self.client(wait=30)
        c.get("flag")
        eventually(lambda: len(self.srv.polls()) == 1)
        start = time.monotonic()
        c.close()
        self.assertLess(time.monotonic() - start, 1.5)
        self.assertFalse(c._thread.is_alive())
        self.srv.set({"flag": False})
        time.sleep(0.1)
        self.assertEqual(len(self.srv.polls()), 1)
        self.assertIs(c.get("flag"), True)

    def test_poll_thread_is_daemon(self):
        c = self.client(wait=30)
        c.get("flag")
        self.assertTrue(c._thread.daemon)

    def test_module_level_default(self):
        with mock.patch.dict(os.environ, {"BERTH_CONFIG_URL": self.srv.url, "BERTH_CONFIG_TOKEN": TOKEN}):
            try:
                self.assertIs(berth_config.get("flag"), True)
                self.assertEqual(berth_config.get_all(["flag"]), {"flag": True})
            finally:
                berth_config.close()


if __name__ == "__main__":
    unittest.main()
