import json
from pathlib import Path
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import select_go_packages as sgp


REPO_ROOT = Path(__file__).resolve().parents[2]


class GoPackageSelectorTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.repo_graph = sgp.build_graph(REPO_ROOT)

    def test_strip_comments_and_parse_imports(self):
        src = '''
        package demo
        // import "github.com/evumi/berth/internal/fake"
        /*
           import "github.com/evumi/berth/internal/commented"
        */
        import "fmt"
        import alias "github.com/evumi/berth/internal/core"
        import (
            _ "github.com/evumi/berth/internal/panel/store" // inline comment
            `github.com/evumi/berth/internal/panel/ids`
        )
        func main() {
            _ = "import \"github.com/evumi/berth/internal/notanimport\""
        }
        '''
        imps = sgp.parse_go_imports(src)
        self.assertEqual(
            imps,
            {
                "fmt",
                "github.com/evumi/berth/internal/core",
                "github.com/evumi/berth/internal/panel/store",
                "github.com/evumi/berth/internal/panel/ids",
            },
        )

    def test_docker_only_test_tags_excluded_from_unit(self):
        self.assertTrue(sgp._file_excluded_on_linux_unit("//go:build docker\n\npackage x\n"))
        self.assertTrue(sgp._file_excluded_on_linux_unit("//go:build devserver\n\npackage x\n"))
        self.assertTrue(sgp._file_excluded_on_linux_unit("//go:build telegramlive\n\npackage x\n"))
        self.assertTrue(sgp._file_excluded_on_linux_unit("//go:build linux && docker\n\npackage x\n"))
        self.assertTrue(sgp._file_excluded_on_linux_unit("//go:build !linux && !darwin\n\npackage x\n"))
        self.assertTrue(sgp._file_excluded_on_linux_unit("//go:build windows\n\npackage x\n"))
        self.assertTrue(sgp._file_excluded_on_linux_unit("package x\n", "foo_windows.go"))
        self.assertFalse(sgp._file_excluded_on_linux_unit("//go:build linux\n\npackage x\n"))
        self.assertFalse(sgp._file_excluded_on_linux_unit("//go:build unix\n\npackage x\n"))
        self.assertFalse(sgp._file_excluded_on_linux_unit("//go:build !windows\n\npackage x\n"))
        self.assertFalse(sgp._file_excluded_on_linux_unit("//go:build linux || darwin\n\npackage x\n"))
        self.assertFalse(sgp._file_excluded_on_linux_unit("//go:build (linux && amd64) || darwin\n\npackage x\n"))

    def test_synthetic_graph_test_only_vs_prod_propagation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "go.mod").write_text("module example.com/app\n\ngo 1.27\n")
            for p in (
                "internal/leaf",
                "internal/mid",
                "internal/top",
                "internal/testconsumer",
                "internal/helper",
                "cmd/berth-panel",
                "cli/sub",
            ):
                (root / p).mkdir(parents=True)
            # Nested go.mod must be ignored by root graph
            (root / "cli" / "go.mod").write_text("module example.com/app/cli\n")
            (root / "cli" / "sub" / "sub.go").write_text("package sub\n")

            (root / "internal/leaf/leaf.go").write_text("package leaf\n")
            (root / "internal/leaf/leaf_test.go").write_text("package leaf\n")
            (root / "internal/leaf/migrations").mkdir()
            (root / "internal/leaf/migrations/001.sql").write_text("CREATE TABLE t(id INT);\n")
            (root / "internal/leaf/testdata").mkdir()
            (root / "internal/leaf/testdata/fixture.json").write_text("{}\n")

            (root / "internal/mid/mid.go").write_text(
                'package mid\nimport _ "example.com/app/internal/leaf"\n'
            )
            (root / "internal/mid/mid_test.go").write_text("package mid\n")

            (root / "internal/top/top.go").write_text(
                'package top\nimport _ "example.com/app/internal/mid"\n'
            )
            (root / "internal/top/top_test.go").write_text("package top\n")

            (root / "internal/testconsumer/c.go").write_text("package testconsumer\n")
            (root / "internal/testconsumer/c_test.go").write_text(
                'package testconsumer\nimport _ "example.com/app/internal/mid"\n'
            )

            # Test helper package imported only by top_test.go
            (root / "internal/helper/h.go").write_text("package helper\n")
            (root / "internal/top/extra_test.go").write_text(
                'package top\nimport _ "example.com/app/internal/helper"\n'
            )

            (root / "cmd/berth-panel/main.go").write_text(
                'package main\nimport _ "example.com/app/internal/top"\n'
            )

            g = sgp.build_graph(root)
            self.assertNotIn("cli/sub", g.packages)
            self.assertIn("cli", g.submodule_dirs)

            # 1. Test-only change in leaf -> only leaf runs.
            res = sgp.select_packages(["internal/leaf/leaf_test.go"], g)
            self.assertEqual(res["affected_packages"], ["internal/leaf"])
            self.assertEqual(res["affected_cmds"], [])

            # 2. testdata change -> only leaf runs.
            res = sgp.select_packages(["internal/leaf/testdata/fixture.json"], g)
            self.assertEqual(res["affected_packages"], ["internal/leaf"])

            # 3. Embedded subdir SQL migration -> propagates through prod & test rdeps.
            res = sgp.select_packages(["internal/leaf/migrations/001.sql"], g)
            self.assertEqual(
                res["affected_packages"],
                ["cmd/berth-panel", "internal/leaf", "internal/mid", "internal/testconsumer", "internal/top"],
            )
            self.assertEqual(res["affected_cmds"], ["cmd/berth-panel"])

            # 4. Test helper package change -> hits test importer (internal/top) without pulling cmd.
            res = sgp.select_packages(["internal/helper/h.go"], g)
            self.assertEqual(res["affected_packages"], ["internal/helper", "internal/top"])
            self.assertEqual(res["affected_cmds"], [])

            # 5. Submodule-only change -> no root Go packages.
            res = sgp.select_packages(["cli/sub/sub.go"], g)
            self.assertFalse(res["run"])
            self.assertEqual(res["affected_packages"], [])

            # 6. Unmapped deleted/new .go file -> fail-closed full run.
            res = sgp.select_packages(["internal/deleted_pkg/foo.go"], g)
            self.assertTrue(res["full"])
            self.assertEqual(set(res["affected_packages"]), set(g.packages.keys()))

    def test_real_repo_submodules_excluded_and_key_packages_present(self):
        self.assertIn("cli", self.repo_graph.submodule_dirs)
        self.assertIn("docsgen", self.repo_graph.submodule_dirs)
        self.assertIn("sdk/go", self.repo_graph.submodule_dirs)
        self.assertIn("internal/panel/api", self.repo_graph.packages)
        self.assertIn("internal/panel/deploy", self.repo_graph.packages)
        self.assertIn("internal/panel/deploy/memstore", self.repo_graph.packages)
        self.assertIn("internal/panel/store/sqlite", self.repo_graph.packages)
        self.assertIn("internal/agent/build", self.repo_graph.packages)
        # Tag-gated packages (e.g. //go:build devserver) must be excluded from standard Linux runs.
        self.assertNotIn("internal/panel/api/devserver", self.repo_graph.packages)
        dev_res = sgp.select_packages(["internal/panel/api/devserver/main.go"], self.repo_graph)
        self.assertFalse(dev_res["run"])

    def test_real_repo_embedded_migration_maps_to_sqlite(self):
        res = sgp.select_packages(
            ["internal/panel/store/sqlite/migrations/0001_init.sql"],
            self.repo_graph,
        )
        self.assertTrue(res["run"])
        self.assertIn("internal/panel/store/sqlite", res["direct_prod_packages"])
        self.assertIn("internal/panel/api", res["affected_packages"])
        self.assertIn("cmd/berth-panel", res["affected_cmds"])

    def test_real_repo_web_only_skips_go(self):
        res = sgp.select_packages(["web/src/routes/o.$org.nodes.tsx"], self.repo_graph)
        self.assertFalse(res["run"])
        self.assertEqual(res["shards"], [])

    def test_real_repo_full_sharding_is_balanced_and_complete(self):
        res = sgp.select_packages([], self.repo_graph, force_full=True, forced_shards=3)
        self.assertTrue(res["run"])
        self.assertTrue(res["full"])
        self.assertEqual(len(res["shards"]), 3)
        seen = []
        for s in res["shards"]:
            seen.extend(s["packages"])
        self.assertEqual(sorted(seen), sorted(self.repo_graph.packages.keys()))
        # Every shard should be reasonably balanced around ~1/3 total weight.
        weights = [s["weight"] for s in res["shards"]]
        self.assertLess(max(weights) - min(weights), 100, f"unbalanced shards: {weights}")
        # Valkey and Bun flags must be set on the shards containing those packages.
        self.assertTrue(any(s["needs_valkey"] for s in res["shards"]))
        self.assertTrue(any(s["needs_bun"] for s in res["shards"]))

    def test_real_repo_small_change_uses_single_shard_without_valkey_or_bun(self):
        res = sgp.select_packages(["internal/panel/otelstore/errors_test.go"], self.repo_graph)
        self.assertEqual(res["affected_packages"], ["internal/panel/otelstore"])
        self.assertEqual(len(res["shards"]), 1)
        self.assertFalse(res["shards"][0]["needs_valkey"])
        self.assertFalse(res["shards"][0]["needs_bun"])

    def test_real_repo_cross_module_links(self):
        # 1. cli/catalog is imported by internal/panel/mcp (prod) and internal/panel/api (test).
        res = sgp.select_packages(["cli/catalog/specs_core.go"], self.repo_graph)
        self.assertIn("internal/panel/mcp", res["affected_packages"])
        self.assertIn("internal/panel/api", res["affected_packages"])

        # 2. cli/backupcrypto is imported by internal/backupcrypto (prod).
        res = sgp.select_packages(["cli/backupcrypto/crypto.go"], self.repo_graph)
        self.assertIn("internal/backupcrypto", res["affected_packages"])

        # 3. sdk/js-berth/src/*.ts is embedded by sdk/js-berth/embed.go -> internal/workerbundle.
        res = sgp.select_packages(["sdk/js-berth/src/worker.ts"], self.repo_graph)
        self.assertIn("sdk/js-berth", res["affected_packages"])
        self.assertIn("internal/workerbundle", res["affected_packages"])
        self.assertTrue(any(s["needs_bun"] for s in res["shards"]))

        # 4. scripts/install.sh is verified by internal/panel/install tests.
        res = sgp.select_packages(["scripts/install.sh"], self.repo_graph)
        self.assertEqual(res["affected_packages"], ["internal/panel/install"])

        # 5. Test-only edit in cli/catalog does not pull root Go packages.
        res = sgp.select_packages(["cli/catalog/catalog_test.go"], self.repo_graph)
        self.assertFalse(res["run"])


if __name__ == "__main__":
    unittest.main()
