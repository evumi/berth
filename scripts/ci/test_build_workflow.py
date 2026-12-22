"""Exercise the reusable workflow's build script without Docker or network access."""

import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import textwrap
import unittest
from unittest.mock import patch


WORKFLOW = Path(__file__).resolve().parents[2] / ".github/workflows/build.yml"
STEP = WORKFLOW.read_text().split("- name: Build source without publish or OIDC credentials", 1)[1]
SCRIPT = textwrap.dedent(STEP.split("python3 -I - <<'PY'\n", 1)[1].split("          PY\n", 1)[0])


class BuildWorkflowTests(unittest.TestCase):
    def execute_build(self, builder, preview, metadata, plan=None):
        sha = "a" * 40
        token = "test-private-npm-token"
        archive = io.BytesIO()
        with tarfile.open(fileobj=archive, mode="w:gz") as tar:
            member = tarfile.TarInfo("railpack")
            member.size = 4
            tar.addfile(member, io.BytesIO(b"stub"))
        archive_bytes = archive.getvalue()
        real_hash = hashlib.sha256

        def checksum(data=b""):
            if data == archive_bytes:
                class PinnedDownload:
                    def hexdigest(self):
                        return "248a8f60f36854aabed6124113631078a802de3461660855fc4de9c26065c1fb"
                return PinnedDownload()
            return real_hash(data)

        calls = []
        mounted = {}
        self.used_plan = None
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "source"
            source.mkdir()
            (source / "Dockerfile").write_text("FROM scratch\n")
            config = dict(sha=sha, context="", dockerfile="", builder=builder,
                          platform="linux/amd64", preview=preview, cache="none", image="example/image")
            if metadata is not None:
                config["build_env"] = metadata

            def run(args, **kwargs):
                self.assertNotIn(token, str(args))
                self.assertNotIn("ACTIONS_RUNTIME_TOKEN", kwargs["env"])
                self.assertNotIn("BUILD_NPM_TOKEN", kwargs["env"])
                calls.append(args)
                if args[0] == "git":
                    return subprocess.CompletedProcess(args, 0, stdout=sha + "\n")
                if args[:2] == ["docker", "run"]:
                    mount = next(a for a in args if a.startswith("type=bind,src=") and a.endswith(",dst=/plan"))
                    plan_dir = Path(mount.removeprefix("type=bind,src=").removesuffix(",dst=/plan"))
                    (plan_dir / "railpack-plan.json").write_text(json.dumps(plan or {}))
                elif args[:3] == ["docker", "buildx", "build"]:
                    if builder == "railpack":
                        self.used_plan = json.loads(Path(args[args.index("-f") + 1]).read_text())
                    for i, arg in enumerate(args):
                        if arg == "--secret":
                            secret_id, path = args[i + 1].split(",src=", 1)
                            mounted[secret_id.removeprefix("id=")] = Path(path).read_text()
                else:
                    self.fail(f"unexpected subprocess: {args}")
                return subprocess.CompletedProcess(args, 0)

            environ = dict(PATH=os.environ.get("PATH", ""), HOME=directory, GITHUB_WORKSPACE=directory,
                           RUNNER_TEMP=directory, CONFIG=json.dumps(config), BUILD_NPM_TOKEN=token,
                           ACTIONS_RUNTIME_TOKEN="must-not-reach-build")
            with patch.dict(os.environ, environ, clear=True), patch("subprocess.run", side_effect=run), \
                 patch("urllib.request.urlopen", return_value=io.BytesIO(archive_bytes)), \
                 patch("platform.machine", return_value="x86_64"), patch("hashlib.sha256", side_effect=checksum):
                exec(compile(SCRIPT, str(WORKFLOW), "exec"), {})
            self.assertFalse(list(root.glob("berth-secret-*")), "temporary metadata/secret files survived")
        return calls, mounted

    def test_metadata_and_secrets_reach_only_their_intended_destinations(self):
        for builder in ("dockerfile", "railpack"):
            for preview in (False, True):
                with self.subTest(builder=builder, preview=preview):
                    metadata = {"BERTH": "1", "BERTH_ENV": "preview" if preview else "production",
                                "BERTH_DEPLOYMENT_ID": "dep_one", "BERTH_GIT_COMMIT_SHA": "requested",
                                "BERTH_PROJECT_PRODUCTION_URL": "https://app.example.com"}
                    calls, mounted = self.execute_build(builder, preview, metadata)
                    build = next(c for c in calls if c[:3] == ["docker", "buildx", "build"])
                    expected = dict(metadata, BERTH_GIT_COMMIT_SHA="a" * 40)
                    if builder == "dockerfile":
                        for key, value in expected.items():
                            self.assertIn(key + "=" + value, build)
                            self.assertNotIn(key, mounted)
                    else:
                        planner = next(c for c in calls if c[:2] == ["docker", "run"])
                        for key, value in expected.items():
                            self.assertIn(key + "=" + value, planner)
                            self.assertEqual(mounted[key], value)
                        self.assertEqual(any(a.startswith("NPM_TOKEN=") for a in planner), not preview)
                        hash_inputs = dict(expected, NPM_TOKEN="test-private-npm-token") if not preview else expected
                        cache_hash = hashlib.sha256(json.dumps(hash_inputs, sort_keys=True).encode()).hexdigest()
                        self.assertIn("secrets-hash=" + cache_hash, build)
                    self.assertEqual(mounted.get("NPM_TOKEN"), None if preview else "test-private-npm-token")
                    self.assertFalse(any(a.startswith("NPM_TOKEN=") for a in build))

    def test_install_steps_do_not_depend_on_the_deployment(self):
        metadata = {"BERTH": "1", "BERTH_DEPLOYMENT_ID": "dep_one", "BERTH_ENV": "production"}
        names = ["BERTH", "BERTH_DEPLOYMENT_ID", "BERTH_ENV", "BERTH_GIT_COMMIT_SHA", "NPM_TOKEN"]
        plan = {"secrets": names, "steps": [
            {"name": "packages:mise"}, {"name": "install", "secrets": ["*"]}, {"name": "install:node", "secrets": ["*"]},
            {"name": "install:composer", "secrets": ["COMPOSER_AUTH"]}, {"name": "build", "secrets": ["*"]}]}
        self.execute_build("railpack", False, metadata, plan)
        got = {step["name"]: step.get("secrets") for step in self.used_plan["steps"]}
        stable = ["BERTH", "BERTH_ENV", "NPM_TOKEN"]
        self.assertEqual(got, {"packages:mise": None, "install": stable, "install:node": stable,
                               "install:composer": ["COMPOSER_AUTH"], "build": ["*"]})
        self.assertEqual(self.used_plan["secrets"], names, "every command still receives every variable")

    def test_old_panels_without_metadata(self):
        for builder in ("dockerfile", "railpack"):
            with self.subTest(builder=builder):
                calls, mounted = self.execute_build(builder, True, None)
                self.assertFalse(mounted)
                self.assertFalse(any("BERTH=" in str(call) for call in calls))

    def test_rejects_credentials_disguised_as_metadata(self):
        for metadata in ({"BERTH_CONFIG_TOKEN": "private"}, {"BERTH": "1\x00"}, []):
            with self.subTest(metadata=metadata), self.assertRaisesRegex(AssertionError, "invalid build metadata"):
                self.execute_build("dockerfile", False, metadata)


if __name__ == "__main__":
    unittest.main()
