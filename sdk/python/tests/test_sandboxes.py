import http.client
import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock
from urllib.parse import parse_qs, urlsplit

from berth_config import BerthConfigError, BerthSandboxError, SandboxClient, SandboxDataClient

TOKEN = "btk_sandbox_secret_token"


class FakeSandboxServer:
    def __init__(self):
        self.seen = []
        self.next_error = None
        srv = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _handle(self, method):
                length = int(self.headers.get("Content-Length") or 0)
                raw = self.rfile.read(length) if length > 0 else b""
                body = json.loads(raw.decode("utf-8")) if raw else None
                srv.handle(self, method, body)

            def do_GET(self):
                self._handle("GET")

            def do_POST(self):
                self._handle("POST")

            def do_PUT(self):
                self._handle("PUT")

            def do_PATCH(self):
                self._handle("PATCH")

            def do_DELETE(self):
                self._handle("DELETE")

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.daemon_threads = True
        self.url = f"http://127.0.0.1:{self.httpd.server_address[1]}"
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def stop(self):
        self.httpd.shutdown()
        self.httpd.server_close()

    def send(self, h, status, body=None, headers=None):
        h.send_response(status)
        for k, v in (headers or {}).items():
            h.send_header(k, v)
        data = b"" if body is None else json.dumps(body).encode("utf-8")
        if status != 204:
            h.send_header("Content-Type", "application/json")
            h.send_header("Content-Length", str(len(data)))
        h.end_headers()
        if status != 204 and data:
            h.wfile.write(data)

    def handle(self, h, method, body):
        self.seen.append((method, h.path, h.headers.get("Authorization"), body))
        if self.next_error is not None:
            status, payload, headers = self.next_error
            self.next_error = None
            return self.send(h, status, payload, headers)
        if h.headers.get("Authorization") != f"Bearer {TOKEN}":
            return self.send(h, 401, {"error": {"code": "unauthorized", "message": "bad token"}})

        u = urlsplit(h.path)
        qs = parse_qs(u.query)
        key = f"{method} {u.path}"

        if key == "GET /api/v1/orgs/org_1/sandboxes/templates":
            return self.send(h, 200, {"templates": [{"key": "python", "image": "python:3.13-slim"}]})
        if key == "POST /api/v1/orgs/org_1/sandboxes":
            return self.send(h, 201, {"id": "sbx_1", "org_id": "org_1", "status": "running", "template": body.get("template")})
        if key == "GET /api/v1/orgs/org_1/sandboxes":
            return self.send(h, 200, {"items": [{"id": "sbx_1", "status": "running"}]})
        if key == "GET /api/v1/orgs/org_1/sandboxes/sbx_1":
            return self.send(h, 200, {"id": "sbx_1", "status": "running", "env": [{"key": "SECRET", "last4": "4321"}]})
        if key == "POST /api/v1/orgs/org_1/sandboxes/sbx_1/exec":
            return self.send(h, 200, {"exit_code": 0, "stdout": "ok\n", "stderr": "", "duration_ms": 9, "timed_out": False, "truncated": False})
        if key == "GET /api/v1/orgs/org_1/sandboxes/sbx_1/files":
            if qs.get("list") == ["1"]:
                return self.send(h, 200, {"entries": [{"name": "main.py", "path": "/home/user/main.py", "is_dir": False, "size": 8, "mode": "-rw-r--r--"}]})
            return self.send(h, 200, {"path": qs.get("path", [""])[0], "content": "print(1)\n", "encoding": "utf8", "size": 9})
        if key == "PUT /api/v1/orgs/org_1/sandboxes/sbx_1/files":
            return self.send(h, 200, {"path": body["path"], "size": len(body["content"])})
        if key == "DELETE /api/v1/orgs/org_1/sandboxes/sbx_1/files":
            return self.send(h, 204)
        if key == "PATCH /api/v1/orgs/org_1/sandboxes/sbx_1/timeout":
            return self.send(h, 200, {"id": "sbx_1", "idle_timeout_seconds": body["idle_timeout_seconds"]})
        if key == "POST /api/v1/orgs/org_1/sandboxes/sbx_1/kill":
            return self.send(h, 200, {"id": "sbx_1", "status": "stopped"})
        if key == "DELETE /api/v1/orgs/org_1/sandboxes/sbx_1":
            return self.send(h, 204)
        if key == "POST /api/v1/orgs/org_1/sandboxes/sbx_1/ports":
            return self.send(h, 200, {"port": {"container_port": 3000, "hostname": "sbx1-3000.acme.preview.example", "protected": body["protected"]}, "url": "https://sbx1-3000.acme.preview.example", "access_token": "tok_once"})
        if key == "DELETE /api/v1/orgs/org_1/sandboxes/sbx_1/ports/3000":
            return self.send(h, 204)
        if key == "POST /api/v1/orgs/org_1/sandboxes/sbx_1/snapshots":
            return self.send(h, 201, {"id": "sbs_1", "name": body["name"], "size_bytes": 512})
        if key == "GET /api/v1/orgs/org_1/sandboxes/snapshots":
            return self.send(h, 200, {"items": [{"id": "sbs_1", "name": "snap-1", "size_bytes": 512}]})
        if key == "DELETE /api/v1/orgs/org_1/sandboxes/snapshots/sbs_1":
            return self.send(h, 204)
        return self.send(h, 404, {"error": {"code": "not_found", "message": "not found"}})


class SandboxClientTest(unittest.TestCase):
    def setUp(self):
        self.srv = FakeSandboxServer()

    def tearDown(self):
        self.srv.stop()

    def test_full_lifecycle(self):
        c = SandboxClient(base_url=self.srv.url + "/api/v1/", org_id="org_1", token=TOKEN)

        tpls = c.templates()
        self.assertEqual(tpls[0]["key"], "python")

        sbx = c.create(template="python", name="agent-box", cpu_milli=1000, memory_mb=512, env={"SECRET": "val4321"})
        self.assertEqual(sbx["id"], "sbx_1")

        listed = c.list(status="running", node_id="node_1", limit=10)
        self.assertEqual(len(listed), 1)
        self.assertEqual(self.srv.seen[-1][1], "/api/v1/orgs/org_1/sandboxes?status=running&node_id=node_1&limit=10")

        got = c.get("sbx_1")
        self.assertEqual(got["env"][0]["last4"], "4321")

        ex = c.exec("sbx_1", argv=["python3", "-c", "print('ok')"], timeout_ms=5000)
        self.assertEqual(ex["exit_code"], 0)
        self.assertEqual(ex["stdout"], "ok\n")

        wr = c.write_file("sbx_1", "/home/user/main.py", "print(1)\n", encoding="utf8", mode="0644")
        self.assertEqual(wr["size"], 9)

        rd = c.read_file("sbx_1", "/home/user/main.py", encoding="utf8")
        self.assertEqual(rd["content"], "print(1)\n")

        entries = c.list_files("sbx_1", depth=2)
        self.assertEqual(entries[0]["name"], "main.py")
        self.assertIn("list=1", self.srv.seen[-1][1])
        self.assertIn("path=%2Fhome%2Fuser", self.srv.seen[-1][1])

        c.delete_file("sbx_1", "/home/user/main.py")

        ext = c.extend_timeout("sbx_1", 1200)
        self.assertEqual(ext["idle_timeout_seconds"], 1200)

        port = c.expose_port("sbx_1", 3000, protected=True)
        self.assertEqual(port["url"], "https://sbx1-3000.acme.preview.example")
        self.assertEqual(port["access_token"], "tok_once")
        c.unexpose_port("sbx_1", 3000)

        snap = c.create_snapshot("sbx_1", "snap-1")
        self.assertEqual(snap["id"], "sbs_1")
        snaps = c.list_snapshots()
        self.assertEqual(len(snaps), 1)
        c.delete_snapshot("sbs_1")

        killed = c.kill("sbx_1")
        self.assertEqual(killed["status"], "stopped")
        c.delete("sbx_1")

    def test_validation_and_errors(self):
        c = SandboxClient(base_url=self.srv.url, org_id="org_1", token=TOKEN)
        with self.assertRaises(BerthSandboxError) as cm:
            c.exec("sbx_1")
        self.assertEqual(cm.exception.code, "bad_request")
        self.assertIsInstance(cm.exception, BerthConfigError)

        with self.assertRaises(BerthSandboxError) as cm:
            c.exec("sbx_1", cmd="ls", argv=["ls"])
        self.assertEqual(cm.exception.code, "bad_request")

        with self.assertRaises(BerthSandboxError) as cm:
            c.expose_port("sbx_1", 70000)
        self.assertEqual(cm.exception.code, "bad_request")

        self.srv.next_error = (429, {"error": {"code": "rate_limited", "message": "slow down"}}, {"Retry-After": "4"})
        no_retry = SandboxClient(base_url=self.srv.url, org_id="org_1", token=TOKEN, max_retries=0)
        with self.assertRaises(BerthSandboxError) as cm:
            no_retry.list()
        no_retry.close()
        self.assertEqual((cm.exception.code, cm.exception.status, cm.exception.retry_after), ("rate_limited", 429, 4.0))
        self.assertNotIn(TOKEN, str(cm.exception))

        # Idempotent GET retries transient 503 and succeeds; POST does not retry.
        self.srv.next_error = (503, {"error": {"code": "unavailable", "message": "retry me"}}, {})
        with SandboxClient(base_url=self.srv.url, org_id="org_1", token=TOKEN, retry_base_delay=0.001) as rc:
            items = rc.list()
            self.assertEqual(len(items), 1)
            self.srv.next_error = (503, {"error": {"code": "unavailable", "message": "no post retry"}}, {})
            with self.assertRaises(BerthSandboxError) as pcm:
                rc.create(template="python")
            self.assertEqual(pcm.exception.status, 503)

        empty = SandboxClient(base_url="", org_id="", token="")
        with self.assertRaises(BerthSandboxError) as cm:
            empty.templates()
        self.assertEqual(cm.exception.code, "missing_env")
        c.close()


class _FakeHTTPResp:
    def __init__(self, body, status=200, headers=None):
        self.status = status
        self._headers = {"Content-Type": "application/json", **(headers or {})}
        self._raw = body if isinstance(body, bytes) else json.dumps(body).encode("utf-8")
        self.will_close = False

    def getheader(self, name, default=None):
        for k, v in self._headers.items():
            if k.lower() == name.lower():
                return v
        return default

    def read(self, n=-1):
        if n is None or n < 0:
            out, self._raw = self._raw, b""
            return out
        out, self._raw = self._raw[:n], self._raw[n:]
        return out


class _FakeConn:
    def __init__(self, host, port, timeout=None, context=None, *, handler):
        self.host = host
        self.port = port
        self.timeout = timeout
        self.sock = mock.Mock()
        self._handler = handler
        self._resp = None

    def request(self, method, target, body=None, headers=None):
        self._resp = self._handler(method, f"https://{self.host}{target}", self.timeout, body, headers or {})

    def getresponse(self):
        return self._resp

    def close(self):
        self.sock = None


class SandboxClientUnitTest(unittest.TestCase):
    def test_body_cut_short_is_a_network_error(self):
        class Cut(_FakeHTTPResp):
            def read(self, n=-1):
                raise http.client.IncompleteRead(b"{", 10)

        def handler(method, url, timeout, body, headers):
            return Cut({})

        with mock.patch("http.client.HTTPSConnection", side_effect=lambda h, p, timeout=None, context=None: _FakeConn(h, p, timeout, context, handler=handler)):
            with SandboxDataClient("https://sbx.example", TOKEN, max_retries=0) as data, SandboxClient(base_url="https://panel.example", org_id="org_1", token=TOKEN, max_retries=0) as panel:
                for call in (
                    lambda: panel.get("sbx_1"),
                    lambda: data.download_file_stream("/a"),
                    lambda: data.upload_file_stream("/a", b"x"),
                ):
                    with self.assertRaises(BerthSandboxError) as caught:
                        call()
                    self.assertEqual(caught.exception.code, "network")

    def test_timeouts_for_exec_create_and_snapshot(self):
        calls = []

        def handler(method, url, timeout, body, headers):
            calls.append((method, url, timeout, json.loads(body.decode("utf-8")) if body else None))
            return _FakeHTTPResp({"id": "sbx_1", "status": "running", "exit_code": 0})

        with mock.patch("http.client.HTTPSConnection", side_effect=lambda h, p, timeout=None, context=None: _FakeConn(h, p, timeout, context, handler=handler)):
            with SandboxClient(base_url="https://panel.example", org_id="org_1", token=TOKEN) as c:
                c.get("sbx_1")
                self.assertEqual(calls[-1][2], 90.0)

                c.exec("sbx_1", cmd="echo hi")
                self.assertEqual(calls[-1][2], 90.0)

                c.exec("sbx_1", cmd="echo hi", timeout_ms=5_000)
                self.assertEqual(calls[-1][2], 90.0)

                c.exec("sbx_1", cmd="sleep 200", timeout_ms=300_000)
                self.assertEqual(calls[-1][2], 330.0)

                c.exec("sbx_1", cmd="sleep 600", timeout_ms=600_000)
                self.assertEqual(calls[-1][2], 630.0)

                c.exec("sbx_1", cmd="sleep 900", timeout_ms=900_000)
                self.assertEqual(calls[-1][2], 630.0)

                c.exec("sbx_1", cmd="echo hi", timeout_ms=600_000, timeout=15.0)
                self.assertEqual(calls[-1][2], 15.0)

                c.create(template="python")
                self.assertEqual(calls[-1][2], 330.0)

                c.create(template="python", timeout=45.0)
                self.assertEqual(calls[-1][2], 45.0)

                c.create_snapshot("sbx_1", "cp1")
                self.assertEqual(calls[-1][2], 330.0)

                c.create_snapshot("sbx_1", "cp1", timeout=60.0)
                self.assertEqual(calls[-1][2], 60.0)

            with SandboxClient(base_url="https://panel.example", org_id="org_1", token=TOKEN, timeout=500.0) as long_client:
                long_client.create(template="python")
                self.assertEqual(calls[-1][2], 500.0)
                long_client.exec("sbx_1", cmd="sleep 600", timeout_ms=600_000)
                self.assertEqual(calls[-1][2], 630.0)

    def test_kill_reason_trim_and_positive_query_params(self):
        calls = []

        def handler(method, url, timeout, body, headers):
            calls.append((method, url, json.loads(body.decode("utf-8")) if body else None))
            return _FakeHTTPResp({"id": "sbx_1", "status": "stopped", "items": [], "entries": []})

        with mock.patch("http.client.HTTPSConnection", side_effect=lambda h, p, timeout=None, context=None: _FakeConn(h, p, timeout, context, handler=handler)):
            with SandboxClient(base_url="https://panel.example", org_id="org_1", token=TOKEN) as c:
                c.kill("sbx_1")
                self.assertEqual(calls[-1], ("POST", "https://panel.example/api/v1/orgs/org_1/sandboxes/sbx_1/kill", {}))

                c.kill("  sbx_1  ", "  oom loop  ")
                self.assertEqual(
                    calls[-1],
                    ("POST", "https://panel.example/api/v1/orgs/org_1/sandboxes/sbx_1/kill", {"reason": "oom loop"}),
                )

                c.kill("sbx_1", reason="manual stop")
                self.assertEqual(calls[-1][2], {"reason": "manual stop"})

                c.kill("sbx_1", "   ")
                self.assertEqual(calls[-1][2], {})

                c.list(limit=0)
                self.assertEqual(calls[-1][1], "https://panel.example/api/v1/orgs/org_1/sandboxes")

                c.list_files("  sbx_1  ", "  /home/user  ", depth=0)
                self.assertEqual(
                    calls[-1][1],
                    "https://panel.example/api/v1/orgs/org_1/sandboxes/sbx_1/files?list=1&path=%2Fhome%2Fuser",
                )

                with self.assertRaises(BerthSandboxError) as cm:
                    c.kill("   ")
                self.assertEqual(cm.exception.code, "bad_request")

    def test_keepalive_pool_reuse_and_stale_socket_retry(self):
        created = []
        fail_reused_once = [True]

        class _ReuseConn(_FakeConn):
            def request(self, method, target, body=None, headers=None):
                if self is created[0] and fail_reused_once[0] and len(created) == 1 and getattr(self, "_used", False):
                    fail_reused_once[0] = False
                    raise http.client.RemoteDisconnected("stale keep-alive socket")
                self._used = True
                super().request(method, target, body=body, headers=headers)

        def make_conn(h, p, timeout=None, context=None):
            c = _ReuseConn(h, p, timeout, context, handler=lambda *a: _FakeHTTPResp({"items": []}))
            created.append(c)
            return c

        with mock.patch("http.client.HTTPSConnection", side_effect=make_conn):
            with SandboxClient(base_url="https://panel.example", org_id="org_1", token=TOKEN) as c:
                c.list()
                self.assertEqual(len(created), 1)
                # Second call reuses conn 0, hits RemoteDisconnected once, retries on fresh conn 1!
                c.list()
                self.assertEqual(len(created), 2)
                # Third call reuses warm conn 1 without creating conn 2!
                c.list()
                self.assertEqual(len(created), 2)


if __name__ == "__main__":
    unittest.main()
