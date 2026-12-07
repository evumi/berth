import io
import json
import unittest
from unittest.mock import patch

from berth_config import BerthSandboxError, SandboxClient, SandboxDataClient


class _FakeHTTPResponse:
    def __init__(self, body: bytes, status: int = 200, content_type: str = "application/json"):
        self.status = status
        self._bio = io.BytesIO(body)
        self.headers = {"Content-Type": content_type}

    def read(self) -> bytes:
        return self._bio.read()

    def __iter__(self):
        return iter(self._bio)

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False


class TestSandboxPlatformPythonSDK(unittest.TestCase):
    def test_lifecycle_tokens_processes_code_usage_and_data_client(self):
        seen = []
        bodies = {}

        def fake_urlopen(req, timeout=None):
            seen.append((req.get_method(), req.full_url, timeout))
            u = req.full_url
            if u.endswith("/pause"):
                bodies["pause"] = json.loads(req.data.decode("utf-8"))
                return _FakeHTTPResponse(json.dumps({"id": "sbx_1", "status": "paused"}).encode())
            if u.endswith("/resume"):
                bodies["resume"] = json.loads(req.data.decode("utf-8"))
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
            if "/files/stream?" in u and req.get_method() == "PUT":
                return _FakeHTTPResponse(json.dumps({"path": "/home/user/a.bin", "size": 5}).encode())
            if "/files/watch?" in u:
                if "err" in u:
                    sse = b'event: error\ndata: {"code":"unavailable","message":"boom"}\n\n'
                    return _FakeHTTPResponse(sse, content_type="text/event-stream")
                sse = b'event: change\ndata: {"type":"create","path":"/home/user/x.py"}\n\n'
                return _FakeHTTPResponse(sse, content_type="text/event-stream")
            return _FakeHTTPResponse(b"{}")

        with patch("urllib.request.urlopen", side_effect=fake_urlopen):
            cli = SandboxClient("https://panel.example.com", "org_1", "bmt_1", project_id="prj_1")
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

            dc = cli.open_data_client(tok)
            self.assertIsInstance(dc, SandboxDataClient)
            self.assertEqual(dc.base_url, tok["data_url"])
            up = dc.upload_file_stream("/home/user/a.bin", b"12345", mode="0644", archive_tar_gz=True)
            self.assertEqual(up["size"], 5)
            self.assertIn("format=tar.gz", seen[-1][1])
            events = list(dc.watch_files("/home/user"))
            self.assertEqual(events, [{"type": "create", "path": "/home/user/x.py"}])
            self.assertIsNone(seen[-1][2])
            with self.assertRaises(BerthSandboxError) as ctx:
                list(dc.watch_files("/home/user/err"))
            self.assertIn("boom", str(ctx.exception))


if __name__ == "__main__":
    unittest.main()
