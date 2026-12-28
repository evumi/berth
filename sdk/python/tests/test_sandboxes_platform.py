import io
import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import Mock, patch

from berth_config import BerthSandboxError, SandboxClient, SandboxDataClient


class _FakeHTTPResponse:
    def __init__(self, body: bytes, status: int = 200, content_type: str = "application/json"):
        self.status = status
        self._bio = io.BytesIO(body)
        self._headers = {"Content-Type": content_type}
        self.will_close = False

    def getheader(self, name: str, default=None):
        for k, v in self._headers.items():
            if k.lower() == name.lower():
                return v
        return default

    def read(self, n: int = -1) -> bytes:
        return self._bio.read(n) if n is not None and n >= 0 else self._bio.read()

    def readline(self) -> bytes:
        return self._bio.readline()


class TestSandboxPlatformPythonSDK(unittest.TestCase):
    def test_lifecycle_tokens_processes_code_usage_and_data_client(self):
        seen = []
        bodies = {}

        class _Conn:
            def __init__(self, host, port, timeout=None, context=None):
                self.host = host
                self.timeout = timeout
                self.sock = Mock()
                self._resp = None
                self._method = ""
                self._target = ""
                self._buf = bytearray()

            def putrequest(self, method, target):
                self._method = method
                self._target = target
                self._buf = bytearray()

            def putheader(self, k, v):
                pass

            def endheaders(self):
                pass

            def send(self, chunk):
                self._buf.extend(chunk)

            def request(self, method, target, body=None, headers=None):
                self._method = method
                self._target = target
                self._buf = bytearray(body or b"")

            def getresponse(self):
                u = f"https://{self.host}{self._target}"
                raw = bytes(self._buf)
                seen.append((self._method, u, self.timeout))
                if u.endswith("/pause"):
                    bodies["pause"] = json.loads(raw.decode("utf-8"))
                    return _FakeHTTPResponse(json.dumps({"id": "sbx_1", "status": "paused"}).encode())
                if u.endswith("/resume"):
                    bodies["resume"] = json.loads(raw.decode("utf-8"))
                    return _FakeHTTPResponse(json.dumps({"sandbox": {"id": "sbx_1", "status": "running"}, "restored_mode": "memory"}).encode())
                if u.endswith("/tokens"):
                    return _FakeHTTPResponse(
                        json.dumps(
                            {
                                "token": "bst_v1.py",
                                "jti": "sbt_1",
                                "data_url": "https://sbx.example.com/v1/n/nod_1/sandboxes/sbx_1",
                                "fallback_url": "/api/v1/orgs/org_1/sandboxes/sbx_1",
                            }
                        ).encode(),
                        status=201,
                    )
                if u.endswith("/processes"):
                    return _FakeHTTPResponse(json.dumps({"id": "proc_1", "status": "running"}).encode(), status=201)
                if u.endswith("/code/run"):
                    return _FakeHTTPResponse(json.dumps({"context_id": "ctx_1", "stdout": "hi\n", "execution_count": 1}).encode())
                if "/usage/export" in u:
                    ndjson = b'{"sandbox_id":"sbx_1"}\n{"sandbox_id":"sbx_2"}\n'
                    return _FakeHTTPResponse(ndjson, content_type="application/x-ndjson")
                if "/usage?" in u or u.endswith("/usage"):
                    return _FakeHTTPResponse(json.dumps({"items": [{"external_user_id": "u9", "vcpu_seconds": 60.0}]}).encode())
                if "/files/stream?" in u and self._method == "PUT":
                    return _FakeHTTPResponse(json.dumps({"path": "/home/user/a.bin", "size": len(raw)}).encode())
                if "/files/stream?" in u and self._method == "GET":
                    return _FakeHTTPResponse(b"streamed-payload-data", content_type="application/octet-stream")
                if "/files/watch?" in u:
                    if "err" in u:
                        sse = b'event: error\ndata: {"code":"unavailable","message":"boom"}\n\n'
                        return _FakeHTTPResponse(sse, content_type="text/event-stream")
                    sse = b'event: change\ndata: {"type":"create","path":"/home/user/x.py"}\n\n'
                    return _FakeHTTPResponse(sse, content_type="text/event-stream")
                return _FakeHTTPResponse(b"{}")

            def close(self):
                self.sock = None

        with patch("http.client.HTTPSConnection", side_effect=_Conn):
            with SandboxClient("https://panel.example.com", "org_1", "bmt_1", project_id="prj_1") as cli:
                p = cli.pause("sbx_1", archive=True)
                self.assertEqual(p["status"], "paused")
                self.assertEqual(bodies["pause"], {"archive_to_s3": True})
                self.assertIn("/orgs/org_1/projects/prj_1/sandboxes/sbx_1/pause", seen[0][1])

                r = cli.resume("sbx_1", allow_cold_fallback=True)
                self.assertEqual(r["restored_mode"], "memory")
                self.assertEqual(bodies["resume"], {"fallback": "cold_start"})

                tok = cli.issue_token("sbx_1", capabilities=["files:write", "watch"])
                proc = cli.start_process("sbx_1", cmd="sleep 5", tag="bg")
                self.assertEqual(proc["id"], "proc_1")

                cr = cli.run_code("sbx_1", "print('hi')")
                self.assertEqual(cr["stdout"], "hi\n")

                usage = cli.query_usage(granularity="day", group_by="external_user")
                self.assertEqual(len(usage), 1)
                self.assertEqual(usage[0]["external_user_id"], "u9")

                # C6: multi-line NDJSON export returns raw text without crashing json.loads.
                exported = cli.export_usage(format="ndjson")
                self.assertEqual(len(exported.strip().splitlines()), 2)

                # C11 & C19: org-only guard and empty ID / tail_bytes validation.
                with self.assertRaises(BerthSandboxError):
                    cli.custom_templates()
                with self.assertRaises(BerthSandboxError):
                    cli.process_logs("sbx_1", "proc_1", tail_bytes=0)

                with cli.open_data_client(tok) as dc:
                    self.assertIsInstance(dc, SandboxDataClient)
                    self.assertEqual(dc.base_url, tok["data_url"])
                    up = dc.upload_file_stream("/home/user/a.bin", b"12345", mode="0644", archive_tar_gz=True)
                    self.assertEqual(up["size"], 5)
                    self.assertIn("format=tar.gz", seen[-1][1])

                    # Streaming BinaryIO upload + chunked BinaryIO download
                    bio = io.BytesIO(b"0123456789abcdef")
                    up2 = dc.upload_file_stream("/home/user/stream.bin", bio, chunk_size=4)
                    self.assertEqual(up2["size"], 16)

                    out_buf = io.BytesIO()
                    written = dc.download_file_stream("/home/user/stream.bin", dest=out_buf, chunk_size=5)
                    self.assertEqual(written, len(b"streamed-payload-data"))
                    self.assertEqual(out_buf.getvalue(), b"streamed-payload-data")

                    chunks = list(dc.iter_download_file_stream("/home/user/stream.bin", chunk_size=6))
                    self.assertEqual(b"".join(chunks), b"streamed-payload-data")

                    events = list(dc.watch_files("/home/user"))
                    self.assertEqual(events, [{"type": "create", "path": "/home/user/x.py"}])
                    self.assertIsNone(seen[-1][2])
                    with self.assertRaises(BerthSandboxError) as ctx:
                        list(dc.watch_files("/home/user/err"))
                    self.assertIn("boom", str(ctx.exception))

    def test_real_http_streaming_binaryio_roundtrip(self):
        received = {}

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def do_PUT(self):
                length = int(self.headers.get("Content-Length") or 0)
                data = self.rfile.read(length)
                received["body"] = data
                resp = json.dumps({"path": "/a", "size": len(data)}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(resp)))
                self.end_headers()
                self.wfile.write(resp)

            def do_GET(self):
                data = received.get("body", b"")
                self.send_response(200)
                self.send_header("Content-Type", "application/octet-stream")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        httpd.daemon_threads = True
        t = threading.Thread(target=httpd.serve_forever, daemon=True)
        t.start()
        try:
            payload = b"berth-stream-chunk-" * 1000
            with SandboxDataClient(f"http://127.0.0.1:{httpd.server_address[1]}", "tok") as dc:
                res = dc.upload_file_stream("/a", io.BytesIO(payload), chunk_size=4096)
                self.assertEqual(res["size"], len(payload))
                sink = io.BytesIO()
                n = dc.download_file_stream("/a", dest=sink, chunk_size=4096)
                self.assertEqual(n, len(payload))
                self.assertEqual(sink.getvalue(), payload)
        finally:
            httpd.shutdown()
            httpd.server_close()


if __name__ == "__main__":
    unittest.main()
