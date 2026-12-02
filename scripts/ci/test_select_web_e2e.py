from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import select_web_e2e as swe


REPO_ROOT = Path(__file__).resolve().parents[2]


class WebE2ESelectorTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.graph = swe.build_web_graph(REPO_ROOT)

    def test_discovers_routes_and_specs(self):
        self.assertGreaterEqual(len(self.graph.routes), 70)
        self.assertGreaterEqual(len(self.graph.specs), 60)
        self.assertIn("e2e/cron.spec.ts", self.graph.specs)
        self.assertIn("e2e/worker.spec.ts", self.graph.specs)

    def test_single_route_selects_narrow_specs_and_scales_shards(self):
        res = swe.select_web_e2e(["web/src/routes/o.$org.projects.$project.cron.tsx"], self.graph)
        self.assertTrue(res["run"])
        self.assertFalse(res["full"])
        self.assertIn("e2e/cron.spec.ts", res["selected_specs"])
        self.assertIn("e2e/editor.spec.ts", res["selected_specs"])
        self.assertLess(res["selected_count"], 15)
        self.assertLessEqual(res["shard_total"], 2)

    def test_component_traces_through_imports_to_route_and_specs(self):
        res = swe.select_web_e2e(["web/src/components/waf-settings.tsx"], self.graph)
        self.assertTrue(res["run"])
        self.assertFalse(res["full"])
        self.assertIn("e2e/waf-rules.spec.ts", res["selected_specs"])
        self.assertIn("e2e/edge-overview.spec.ts", res["selected_specs"])
        self.assertLess(res["selected_count"], 20)

    def test_domain_mock_file_does_not_explode_through_server_barrel(self):
        res = swe.select_web_e2e(["web/src/mock/d2.ts"], self.graph)
        self.assertTrue(res["run"])
        self.assertFalse(res["full"])
        self.assertIn("e2e/d2.spec.ts", res["selected_specs"])
        self.assertLess(res["selected_count"], 15)

    def test_global_shell_or_mock_server_forces_full_suite(self):
        for trigger in (
            "web/src/components/shell.tsx",
            "web/src/mock/server.ts",
            "web/src/i18n/zh.ts",
            "web/package.json",
            "sdk/js-berth/src/index.ts",
        ):
            with self.subTest(trigger=trigger):
                res = swe.select_web_e2e([trigger], self.graph)
                self.assertTrue(res["run"])
                self.assertTrue(res["full"])
                self.assertEqual(res["selected_count"], len(self.graph.specs))
                self.assertEqual(res["shard_total"], 3)

    def test_unit_test_only_skips_e2e(self):
        res = swe.select_web_e2e(["web/src/lib/notify.test.ts", "web/src/i18n/alerts.test.ts"], self.graph)
        self.assertFalse(res["run"])
        self.assertEqual(res["shards"], [])

    def test_non_web_changes_skip_e2e(self):
        res = swe.select_web_e2e(
            [
                "internal/panel/agentsrv/httpmetrics.go",
                "docs/API.md",
                "sdk/js-berth/README.md",
                "sdk/js-berth/test/documents.concurrency.bun.ts",
            ],
            self.graph,
        )
        self.assertFalse(res["run"])
        self.assertEqual(res["shards"], [])

    def test_shadow_mode_reports_selection_but_runs_all_specs(self):
        res = swe.select_web_e2e(
            ["web/src/routes/o.$org.projects.$project.d2.tsx"],
            self.graph,
            mode="shadow",
        )
        self.assertTrue(res["run"])
        self.assertTrue(res["full"])
        self.assertFalse(res["selected_full"])
        self.assertLess(res["selected_count"], 15)
        self.assertEqual(res["effective_count"], len(self.graph.specs))
        self.assertEqual(res["shard_total"], 3)
        md = swe.format_summary_markdown(res)
        self.assertIn("shadow mode executing all", md)

    def test_untraceable_src_file_fails_closed_to_full(self):
        res = swe.select_web_e2e(["web/src/lib/brand-new-unknown.ts"], self.graph)
        self.assertTrue(res["run"])
        self.assertTrue(res["full"])
        self.assertEqual(res["selected_count"], len(self.graph.specs))

    def test_direct_spec_edit_runs_only_that_spec_on_one_shard(self):
        res = swe.select_web_e2e(["web/e2e/two-factor.spec.ts"], self.graph)
        self.assertTrue(res["run"])
        self.assertFalse(res["full"])
        self.assertEqual(res["selected_specs"], ["e2e/two-factor.spec.ts"])
        self.assertEqual(res["shards"], [1])

    def test_loop_expansion_and_docs_regex_matching(self):
        # capability-scopes.spec.ts loops over ['kv', 'queues', 'storage', 'd2', 'cron', 'functions'].
        res = swe.select_web_e2e(["web/src/routes/o.$org.projects.$project.cron.tsx"], self.graph)
        self.assertIn("e2e/capability-scopes.spec.ts", res["selected_specs"])
        # docsgen changes hit /docs routes verified by navigation.spec.ts toHaveURL(/\/docs\/cli\/install$/).
        docs_res = swe.select_web_e2e(["docsgen/content/en/apps/services.md"], self.graph)
        self.assertTrue(docs_res["run"])
        self.assertIn("e2e/navigation.spec.ts", docs_res["selected_specs"])
        self.assertEqual(docs_res["shards"], [1])


if __name__ == "__main__":
    unittest.main()
