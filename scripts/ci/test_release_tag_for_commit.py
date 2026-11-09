import importlib.util
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('release_tag', Path(__file__).with_name('release-tag-for-commit.py'))
r = importlib.util.module_from_spec(spec)
spec.loader.exec_module(r)

SHA = 'a' * 40
OTHER = 'b' * 40
TAGOBJ = 'c' * 40
WORKFLOW = (Path(__file__).resolve().parents[2] / '.github/workflows/release.yml').read_text()


class ReleaseTagTests(unittest.TestCase):
    def test_lightweight_tag(self):
        self.assertEqual(r.tag_for(SHA, f'{OTHER}\trefs/tags/v0.1.9\n{SHA}\trefs/tags/v0.1.10\n'), 'v0.1.10')

    def test_annotated_tag_uses_peeled_commit(self):
        out = f'{TAGOBJ}\trefs/tags/v0.1.11\n{SHA}\trefs/tags/v0.1.11^{{}}\n'
        self.assertEqual(r.tag_for(SHA, out), 'v0.1.11')
        # The tag object id alone is never mistaken for the commit.
        self.assertEqual(r.tag_for(TAGOBJ, out), '')

    def test_untagged_commit(self):
        self.assertEqual(r.tag_for(SHA, f'{OTHER}\trefs/tags/v0.1.9\nnoise\n'), '')

    def test_non_release_tags_ignored(self):
        self.assertEqual(r.tag_for(SHA, f'{SHA}\trefs/tags/nightly\n'), '')

    def test_late_tag_is_caught_by_recheck(self):
        answers = iter(['', f'{SHA}\trefs/tags/v0.2.0\n'])
        with tempfile.TemporaryDirectory() as d:
            out = Path(d) / 'out'
            env = {'SHA': SHA, 'ATTEMPTS': '3', 'DELAY_SECONDS': '0', 'GITHUB_OUTPUT': str(out)}
            with patch.dict(os.environ, env), patch.object(r, 'ls_remote', lambda: next(answers)):
                r.main()
            self.assertEqual(out.read_text(), 'tag=v0.2.0\n')

    def test_workflow_wiring(self):
        # The branch gate runs only for branch pushes; validation still runs for untagged
        # branch pushes, tags and manual runs; publishing stays tag-only.
        self.assertIn("github.event_name == 'push' && github.ref_type == 'branch'", WORKFLOW)
        self.assertIn('needs: branch-push-gate', WORKFLOW)
        self.assertIn("needs.branch-push-gate.outputs.tag == ''", WORKFLOW)
        self.assertIn('!cancelled()', WORKFLOW)
        self.assertIn("startsWith(github.ref, 'refs/tags/v')", WORKFLOW)


if __name__ == '__main__':
    unittest.main()
