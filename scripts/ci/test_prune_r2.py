import importlib.util
import json
from pathlib import Path
import subprocess
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('prune_r2', Path(__file__).with_name('prune-r2.py'))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)


class FakeStore:
    def __init__(self, tags, **channels):
        self.objects = [f'{t}/{n}' for t in tags for n in ('SHA256SUMS', 'install.sh', 'release.json')]
        self.channels = {c + '.json': json.dumps({'tag_name': t}).encode() for c, t in channels.items()}
        self.deleted = []
    def list(self): return list(self.objects)
    def read(self, key): return self.channels.get(key)
    def delete(self, key):
        self.objects.remove(key)
        self.deleted.append(key)
    def tags(self): return {k.split('/')[0] for k in self.objects}


class PruneTests(unittest.TestCase):
    def prune(self, store, keep=3, missing=()):
        return mod.prune(store, keep, store.tags() - set(missing))
    def test_keeps_the_newest_by_version_not_by_name(self):
        s = FakeStore(['v0.5.9', 'v0.5.10', 'v0.5.11', 'v0.5.8', 'v0.4.30'], latest='v0.5.11')
        self.assertEqual(self.prune(s), ['v0.4.30', 'v0.5.8'])
        self.assertEqual(s.tags(), {'v0.5.9', 'v0.5.10', 'v0.5.11'})
        self.assertEqual(s.deleted[0], 'v0.4.30/release.json')
    def test_channels_keep_their_release(self):
        s = FakeStore(['v1.0.0', 'v1.1.0-rc.1', 'v1.1.0-rc.2', 'v1.1.0-rc.3', 'v1.1.0-rc.4'], latest='v1.0.0', next='v1.1.0-rc.4')
        self.assertEqual(self.prune(s), ['v1.1.0-rc.1'])
        self.assertIn('v1.0.0', s.tags())
    def test_a_release_sorts_after_its_candidates(self):
        s = FakeStore(['v1.1.0', 'v1.1.0-rc.1', 'v1.0.0', 'v0.9.0'], latest='v1.1.0')
        self.assertEqual(self.prune(s), ['v0.9.0'])
    def test_only_releases_that_github_has_are_deleted(self):
        s = FakeStore(['v1.0.0', 'v1.0.1', 'v1.0.2'], latest='v1.0.2')
        self.assertEqual(self.prune(s, keep=1, missing=['v1.0.0']), ['v1.0.1'])
    def test_nothing_else_in_the_bucket_is_touched(self):
        s = FakeStore(['v1.0.0', 'v1.0.1'], latest='v1.0.1')
        other = ['versions/notes.txt', 'v1/latest.json', 'v1.0.0-/x', 'v1.0.0', 'vendor/v1.0.0/x']
        s.objects += other
        self.assertEqual(self.prune(s, keep=1), ['v1.0.0'])
        self.assertTrue(set(other) <= set(s.objects))
    def test_few_releases_and_bad_limits(self):
        s = FakeStore(['v1.0.0', 'v1.0.1'], latest='v1.0.1')
        self.assertEqual(self.prune(s), [])
        with self.assertRaises(ValueError): self.prune(s, keep=0)
    def test_r2_requests_stay_below_the_prefix(self):
        env = dict(R2_BUCKET='berth-releases', R2_ACCOUNT_ID='a' * 32, R2_PREFIX='berth', R2_PUBLIC_URL='https://releases.example.com',
                   R2_ACCESS_KEY_ID='id', R2_SECRET_ACCESS_KEY='secret')
        out = json.dumps({'Contents': [{'Key': 'berth/v1.0.0/release.json'}]})
        with mock.patch.dict('os.environ', env), mock.patch.object(subprocess, 'run', return_value=mock.Mock(returncode=0, stdout=out)) as run:
            store = mod.Store()
            self.assertEqual(store.list(), ['v1.0.0/release.json'])
            store.delete('v1.0.0/release.json')
        calls = [c.args[0][4:] for c in run.call_args_list]
        self.assertEqual(calls, [['list-objects-v2', '--bucket', 'berth-releases', '--prefix', 'berth/v'],
                                 ['delete-object', '--bucket', 'berth-releases', '--key', 'berth/v1.0.0/release.json']])


if __name__ == '__main__':
    unittest.main()
