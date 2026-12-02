import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_scope as cs
import select_go_packages as sgp
import select_web_e2e as swe


REPO_ROOT = Path(__file__).resolve().parents[2]


class CIScopeTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.go_graph = sgp.build_graph(REPO_ROOT)
        cls.web_graph = swe.build_web_graph(REPO_ROOT)

    def _classify(self, files, force_full=False, web_e2e_mode="enforce"):
        return cs.classify_scope(
            files,
            REPO_ROOT,
            force_full=force_full,
            web_e2e_mode=web_e2e_mode,
            go_graph=self.go_graph,
            web_graph=self.web_graph,
        )

    def test_docs_only_skips_all_heavy_lanes(self):
        scope = self._classify(["docs/API.md", "README.md", "README.zh-CN.md", "AGENTS.md"])
        self.assertTrue(scope["docs_only"])
        for key in (
            "run_go",
            "run_cli",
            "run_docsgen",
            "run_go_sdk",
            "run_js_sdk",
            "run_web",
            "run_ci_scripts",
            "run_podman_isolation",
            "run_podman_engine",
            "run_worker_fullstack",
            "run_web_e2e",
        ):
            self.assertFalse(scope[key], f"expected {key}=False for docs-only PR")

    def test_web_single_route_skips_go_podman_worker_cli(self):
        scope = self._classify(["web/src/routes/o.$org.projects.$project.cron.tsx"])
        self.assertFalse(scope["docs_only"])
        self.assertTrue(scope["run_web"])
        self.assertFalse(scope["web_full_unit"])
        self.assertTrue(scope["run_web_e2e"])
        self.assertFalse(scope["web_e2e"]["full"])
        self.assertEqual(scope["web_e2e"]["shards"], [1])
        self.assertFalse(scope["run_go"])
        self.assertFalse(scope["run_cli"])
        self.assertFalse(scope["run_podman_isolation"])
        self.assertFalse(scope["run_podman_engine"])
        self.assertFalse(scope["run_worker_fullstack"])

    def test_panel_leaf_change_skips_podman_worker_web_and_shards_go(self):
        scope = self._classify(["internal/panel/agentsrv/httpmetrics.go"])
        self.assertTrue(scope["run_go"])
        self.assertFalse(scope["go_full"])
        self.assertIn("internal/panel/agentsrv", scope["go"]["affected_packages"])
        self.assertFalse(scope["run_web"])
        self.assertFalse(scope["run_web_e2e"])
        self.assertFalse(scope["run_cli"])
        self.assertFalse(scope["run_podman_isolation"])
        self.assertFalse(scope["run_podman_engine"])
        self.assertFalse(scope["run_worker_fullstack"])

    def test_unrelated_agent_subpackage_skips_podman(self):
        for path in (
            "internal/agent/backup/dump.go",
            "internal/agent/pitr/wal.go",
            "internal/agent/otelplugin/plugin.go",
            "internal/agent/edge/proxy.go",
        ):
            with self.subTest(path=path):
                scope = self._classify([path])
                self.assertTrue(scope["run_go"])
                self.assertFalse(scope["run_podman_isolation"])
                self.assertFalse(scope["run_podman_engine"])
                self.assertFalse(scope["run_worker_fullstack"])

    def test_podman_fine_grained_gating(self):
        # East-west change -> isolation only, not engine.
        ew = self._classify(["internal/agent/eastwest/proxy.go"])
        self.assertTrue(ew["run_podman_isolation"])
        self.assertFalse(ew["run_podman_engine"])

        # Agent build change -> engine buildkit + worker fullstack, not isolation/ingress/runtime.
        bld = self._classify(["internal/agent/build/dockerfile.go"])
        self.assertFalse(bld["run_podman_isolation"])
        self.assertTrue(bld["run_podman_engine"])
        self.assertTrue(bld["run_podman_build"])
        self.assertFalse(bld["run_podman_ingress"])
        self.assertFalse(bld["run_podman_runtime"])
        self.assertTrue(bld["run_worker_fullstack"])

        # Agent traefik change -> engine ingress only.
        tr = self._classify(["internal/agent/traefik/render.go"])
        self.assertFalse(tr["run_podman_isolation"])
        self.assertTrue(tr["run_podman_engine"])
        self.assertTrue(tr["run_podman_ingress"])
        self.assertFalse(tr["run_podman_build"])
        self.assertFalse(tr["run_podman_runtime"])

        # Shared engine contract -> ALL Podman suites.
        eng = self._classify(["internal/agent/engine/engine.go"])
        self.assertTrue(eng["run_podman_isolation"])
        self.assertTrue(eng["run_podman_engine"])
        self.assertTrue(eng["run_podman_runtime"])
        self.assertTrue(eng["run_podman_ingress"])
        self.assertTrue(eng["run_podman_build"])

    def test_worker_fullstack_only_triggers_on_worker_surface(self):
        wk = self._classify(["internal/workerbundle/runtime/router.ts"])
        self.assertTrue(wk["run_worker_fullstack"])
        self.assertTrue(wk["run_js_sdk"])
        self.assertTrue(wk["run_go"])

        non_wk = self._classify(["internal/panel/statuspage/handler.go"])
        self.assertFalse(non_wk["run_worker_fullstack"])

    def test_ci_full_label_and_api_fail_closed(self):
        # ci:full label forces full run.
        scope = cs.resolve_inputs_and_classify(
            REPO_ROOT,
            event_name="pull_request",
            pr_number="123",
            pr_labels=["enhancement", "ci:full"],
        )
        self.assertTrue(scope["force_full"])
        self.assertTrue(scope["go_full"])
        self.assertTrue(scope["run_podman_isolation"])
        self.assertTrue(scope["run_podman_engine"])
        self.assertTrue(scope["run_worker_fullstack"])

        # GitHub API failure with no git fallback fails closed to full.
        with patch.object(cs, "fetch_pr_info_from_github", side_effect=TimeoutError("boom")):
            scope = cs.resolve_inputs_and_classify(
                REPO_ROOT,
                event_name="pull_request",
                pr_number="123",
                repo="evumi/berth",
                token="fake",
            )
            self.assertTrue(scope["force_full"])
            self.assertTrue(scope["go_full"])

    def test_github_api_300_file_cap_fails_closed(self):
        with patch.object(
            cs,
            "_github_get_json",
            return_value={"labels": [], "changed_files": 301},
        ):
            _, _, full, reason = cs.fetch_pr_info_from_github("evumi/berth", "99", "tok")
            self.assertTrue(full)
            self.assertIn("301", reason)

    def test_github_api_collects_renames_and_writes_outputs(self):
        responses = iter([
            {"labels": [{"name": "web"}], "changed_files": 1},
            [{"filename": "web/src/routes/o.$org.alerts.tsx", "previous_filename": "web/src/routes/o.$org.uptime.tsx"}],
        ])
        with patch.object(cs, "_github_get_json", side_effect=lambda *a, **kw: next(responses)):
            files, labels, full, _ = cs.fetch_pr_info_from_github("evumi/berth", "174", "tok")
        self.assertFalse(full)
        self.assertEqual(labels, ["web"])
        self.assertEqual(
            files,
            ["web/src/routes/o.$org.alerts.tsx", "web/src/routes/o.$org.uptime.tsx"],
        )

        scope = self._classify(files)
        with tempfile.TemporaryDirectory() as tmp:
            out_path = Path(tmp) / "github_output"
            cs.write_github_outputs(scope, str(out_path))
            txt = out_path.read_text()
            self.assertIn("run_web=true\n", txt)
            self.assertIn("run_go=false\n", txt)
            self.assertIn("run_web_e2e=true\n", txt)
            summary = cs.format_summary(scope)
            self.assertIn("Berth CI Scope Plan", summary)

    def test_workflow_outputs_and_permissions_match_ci_scope(self):
        import re

        workflows_dir = REPO_ROOT / ".github/workflows"
        scope_wf = (workflows_dir / "ci-scope.yml").read_text()

        # Collect all output keys written by ci_scope.write_github_outputs.
        full_scope = self._classify([], force_full=True)
        with tempfile.TemporaryDirectory() as tmp:
            out_path = Path(tmp) / "out"
            cs.write_github_outputs(full_scope, str(out_path))
            written_keys = {
                line.split("=", 1)[0]
                for line in out_path.read_text().splitlines()
                if "=" in line
            }
            # Ensure full go_matrix stays comfortably tiny for GitHub Actions job outputs.
            self.assertLess(len(json.dumps(full_scope["go_matrix"])), 32_000)

        # Every output referenced via `needs.scope.outputs.<key>` in caller workflows must be
        # declared in ci-scope.yml AND emitted by ci_scope.py.
        callers = ("ci.yml", "podman.yml", "worker-fullstack.yml", "web-e2e.yml")
        for fname in callers:
            txt = (workflows_dir / fname).read_text()
            self.assertIn("pull-requests: read", txt, f"{fname} must grant pull-requests: read for ci-scope.yml")
            refs = set(re.findall(r"needs\.scope\.outputs\.([A-Za-z0-9_]+)", txt))
            self.assertTrue(refs, f"{fname} should consume ci-scope outputs")
            for key in refs:
                self.assertIn(key, written_keys, f"{fname} references {key} not written by ci_scope.py")
                self.assertIn(
                    f"jobs.scope.outputs.{key}",
                    scope_wf,
                    f"{fname} references {key} not exported by ci-scope.yml workflow_call",
                )
                self.assertIn(
                    f"steps.classify.outputs.{key}",
                    scope_wf,
                    f"{fname} references {key} not exported by ci-scope.yml job outputs",
                )

    def test_subsystem_workflow_path_filters_cover_scope_rules(self):
        workflows_dir = REPO_ROOT / ".github/workflows"
        podman_txt = (workflows_dir / "podman.yml").read_text()
        for exact in cs.PODMAN_SHARED_EXACT | cs.PODMAN_RUNTIME_EXACT | cs.PODMAN_INGRESS_EXACT:
            self.assertIn(f"'{exact}'", podman_txt, f"podman.yml missing path filter for {exact}")
        for prefix in (
            cs.PODMAN_SHARED_PREFIXES
            + cs.PODMAN_ISOLATION_PREFIXES
            + cs.PODMAN_RUNTIME_PREFIXES
            + cs.PODMAN_INGRESS_PREFIXES
            + cs.PODMAN_BUILD_PREFIXES
        ):
            self.assertIn(f"'{prefix}**'", podman_txt, f"podman.yml missing path filter for {prefix}**")

        worker_txt = (workflows_dir / "worker-fullstack.yml").read_text()
        for exact in cs.WORKER_FULLSTACK_EXACT:
            self.assertIn(f"'{exact}'", worker_txt, f"worker-fullstack.yml missing path filter for {exact}")
        for prefix in cs.WORKER_FULLSTACK_PREFIXES:
            self.assertIn(f"'{prefix}**'", worker_txt, f"worker-fullstack.yml missing path filter for {prefix}**")
        # Sengi BuildKit step must stay gated off default PR runs.
        self.assertIn("vars.ENABLE_WORKER_BUILDKIT_CI == 'true'", worker_txt)

    def test_release_workflow_requires_go_tests_before_release(self):
        release_txt = (REPO_ROOT / ".github/workflows/release.yml").read_text()
        self.assertIn("select_go_packages.py --all --shards 3", release_txt)
        self.assertIn("needs.go-tests.result == 'success'", release_txt)
        self.assertIn("needs.plan-go-shards.result == 'success'", release_txt)


if __name__ == "__main__":
    unittest.main()
