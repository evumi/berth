"""How the clients behave on the wire: retries, forks, proxies and redirects."""

import http.client
import io
import json
import os
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock

from berth_config import BerthSandboxError, Client, SandboxClient, SandboxDataClient

TOKEN = "btk_fake_token"
PROXY_VARS = ("http_proxy", "https_proxy", "all_proxy", "no_proxy")


class Server:
    """A keep-alive HTTP server that answers with respond(handler, method, body)."""

    def __init__(self, respond):
        self.seen = []
        self.open_connections = 0
        srv = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def setup(self):
                super().setup()
                srv.open_connections += 1

            def finish(self):
                super().finish()
                srv.open_connections -= 1

            def _any(self):
                if self.headers.get("Transfer-Encoding") == "chunked":
                    body = b""
                    while True:
                        size = int(self.rfile.readline(), 16)
                        body += self.rfile.read(size)
                        self.rfile.readline()
                        if size == 0:
                            break
                else:
                    body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                srv.seen.append((self.command, self.path, self.headers.get("Authorization"), body))
                respond(self, self.command, body)

            do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = _any

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.daemon_threads = True
        self.httpd.handle_error = lambda *a: None
        self.host = f"127.0.0.1:{self.httpd.server_address[1]}"
        self.url = f"http://{self.host}"
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def stop(self):
        self.httpd.shutdown()
        self.httpd.server_close()


def answer(h, status, body=b"{}", headers=None):
    h.send_response(status)
    for k, v in (headers or {}).items():
        h.send_header(k, v)
    h.send_header("Content-Type", "application/json")
    h.send_header("Content-Length", str(len(body)))
    h.end_headers()
    h.wfile.write(body)


class TransportTest(unittest.TestCase):
    def setUp(self):
        env = {k: v for k, v in os.environ.items() if k.lower() not in PROXY_VARS}
        # An explicit list keeps the system's proxy settings out of the tests.
        env["NO_PROXY"] = "unused.example"
        patcher = mock.patch.dict(os.environ, env, clear=True)
        patcher.start()
        self.addCleanup(patcher.stop)

    def serve(self, respond):
        srv = Server(respond)
        self.addCleanup(srv.stop)
        return srv

    def client(self, url, **kw):
        return SandboxClient(url, "org_1", TOKEN, retry_base_delay=0.001, **kw)

    def test_exec_is_sent_once_when_the_connection_drops(self):
        def respond(h, method, body):
            if method == "POST":
                h.close_connection = True  # ran the command, then died without an answer
                return
            answer(h, 200)

        srv = self.serve(respond)
        c = self.client(srv.url)
        c.get("sbx_1")
        with self.assertRaises(BerthSandboxError) as caught:
            c.exec("sbx_1", cmd="charge-customer")
        self.assertEqual(caught.exception.code, "network")
        self.assertEqual([m for m, *_ in srv.seen], ["GET", "POST"])

    def test_delete_that_finds_nothing_on_a_retry_succeeded(self):
        for first, ok in ((502, True), (429, False), (404, False)):
            with self.subTest(first=first):
                statuses = [first, 404]
                srv = self.serve(lambda h, method, body: answer(h, statuses.pop(0)))
                c = self.client(srv.url)
                if ok:
                    self.assertIsNone(c.delete("sbx_1"))
                else:
                    with self.assertRaises(BerthSandboxError) as caught:
                        c.delete("sbx_1")
                    self.assertEqual(caught.exception.status, 404)

    @unittest.skipUnless(hasattr(os, "fork"), "needs fork")
    def test_forked_children_get_their_own_answers(self):
        srv = self.serve(lambda h, method, body: answer(h, 200, json.dumps({"id": h.path.rsplit("/", 1)[1]}).encode()))
        c = self.client(srv.url)
        c.get("warm")
        children = []
        for n in range(4):
            pid = os.fork()
            if pid == 0:
                wrong = 1
                try:
                    wrong = sum(c.get(f"sbx_{n}_{i}")["id"] != f"sbx_{n}_{i}" for i in range(25))
                finally:
                    os._exit(1 if wrong else 0)
            children.append(pid)
        self.assertEqual([os.waitpid(pid, 0)[1] for pid in children], [0] * 4)

    def test_no_connection_outlives_its_request(self):
        srv = self.serve(lambda h, method, body: answer(h, 200, b'{"a":1}', {"ETag": '"1"'}))
        with Client(url=srv.url, token=TOKEN, poll=False) as config:
            self.assertEqual(config.get("a"), 1)
            self.client(srv.url).get("sbx_1")
            deadline = time.monotonic() + 5
            while srv.open_connections and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertEqual(srv.open_connections, 0)

    def test_proxy_from_the_environment(self):
        proxy = self.serve(lambda h, method, body: answer(h, 200, b'{"via":"proxy"}'))
        direct = self.serve(lambda h, method, body: answer(h, 200, b'{"via":"direct"}'))
        with mock.patch.dict(os.environ, {"http_proxy": proxy.url}):
            self.assertEqual(self.client(direct.url).get("sbx_1")["via"], "proxy")
            self.assertEqual(proxy.seen[0][1], f"{direct.url}/api/v1/orgs/org_1/sandboxes/sbx_1")
            self.assertEqual(SandboxDataClient(direct.url, TOKEN).download_file_stream("/a"), b'{"via":"proxy"}')
            with mock.patch.dict(os.environ, {"no_proxy": "127.0.0.1", "NO_PROXY": "127.0.0.1"}):
                self.assertEqual(self.client(direct.url).get("sbx_1")["via"], "direct")

    def test_redirects_keep_the_token_on_its_origin(self):
        other = self.serve(lambda h, method, body: answer(h, 200, b'{"id":"moved"}'))
        targets = {"same": "/api/v1/moved", "other": f"{other.url}/moved"}

        def respond(h, method, body):
            name = h.path.rsplit("/", 1)[1]
            if name in targets:
                return answer(h, 307, headers={"Location": targets[name]})
            answer(h, 200, b'{"id":"here"}')

        srv = self.serve(respond)
        c = self.client(srv.url)
        self.assertEqual(c.get("same")["id"], "here")
        self.assertEqual(srv.seen[-1][2], f"Bearer {TOKEN}")
        self.assertEqual(c.get("other")["id"], "moved")
        self.assertEqual([auth for _, _, auth, _ in other.seen], [None])

    def test_upload_retry_sends_the_whole_stream_again(self):
        class Pipe:
            """Can only be read once."""

            def __init__(self, data):
                self._data = io.BytesIO(data)

            def read(self, n=-1):
                return self._data.read(n)

        statuses = [503, 200]
        srv = self.serve(lambda h, method, body: answer(h, statuses.pop(0)))
        data = SandboxDataClient(srv.url, TOKEN, retry_base_delay=0.001)
        stream = io.BytesIO(b"skipped" + b"x" * 5000)
        stream.seek(7)
        data.upload_file_stream("/a", stream, chunk_size=1000)
        self.assertEqual([body for *_, body in srv.seen], [b"x" * 5000] * 2)

        srv.seen.clear()
        statuses[:] = [503, 200]
        with self.assertRaises(BerthSandboxError) as caught:
            data.upload_file_stream("/a", Pipe(b"y" * 5000), chunk_size=1000)
        self.assertEqual(caught.exception.status, 503)
        self.assertEqual([body for *_, body in srv.seen], [b"y" * 5000])

    def test_download_cut_short_is_an_error(self):
        def respond(h, method, body):
            h.send_response(200)
            h.send_header("Content-Length", "100")
            h.end_headers()
            h.wfile.write(b"only this")
            h.close_connection = True

        srv = self.serve(respond)
        data = SandboxDataClient(srv.url, TOKEN)
        for name, call in (
            ("bytes", lambda: data.download_file_stream("/a")),
            ("dest", lambda: data.download_file_stream("/a", dest=io.BytesIO())),
            ("iterator", lambda: list(data.iter_download_file_stream("/a"))),
        ):
            with self.subTest(name), self.assertRaises(BerthSandboxError) as caught:
                call()
            self.assertEqual(caught.exception.code, "network")
            self.assertIsInstance(caught.exception.__cause__, http.client.IncompleteRead)


if __name__ == "__main__":
    unittest.main()
