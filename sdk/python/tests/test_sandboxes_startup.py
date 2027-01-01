import unittest

from berth_config import BerthSandboxError, SandboxClient

from .test_sandboxes import TOKEN, FakeSandboxServer


class SandboxStartupTest(unittest.TestCase):
    def test_startup_and_update(self):
        srv = FakeSandboxServer()
        self.addCleanup(srv.stop)
        seen = []

        def handle(h, method, body):
            seen.append((method, h.path, body))
            srv.send(h, 200, {"id": "sbx_1"})

        srv.handle = handle
        c = SandboxClient(srv.url, "org_1", TOKEN, project_id="prj_1")
        startup = {"argv": ["serve"], "env": {"K": "v"}, "restart": "never"}
        c.create(startup=startup)
        c.update(" sbx_1 ", image="ghcr.io/acme/app:2", registry_credential_id="")

        base = "/api/v1/orgs/org_1/projects/prj_1/sandboxes"
        self.assertEqual(
            seen,
            [
                ("POST", base, {"startup": startup}),
                ("PATCH", f"{base}/sbx_1", {"image": "ghcr.io/acme/app:2", "registry_credential_id": ""}),
            ],
        )
        with self.assertRaises(BerthSandboxError):
            c.update(" ")


if __name__ == "__main__":
    unittest.main()
