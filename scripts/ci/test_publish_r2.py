import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('publish_r2', Path(__file__).with_name('publish-r2.py'))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)


class FakePublisher:
    def __init__(self, current=None, fail=None):
        self.current, self.fail, self.events = current, fail, []
    def read(self, key):
        return json.dumps({'tag_name': self.current}).encode() if self.current else None
    def put(self, key, path, immutable=True):
        self.events.append(('put', key))
    def verify(self, key, path):
        self.events.append(('verify', key))
        if key == self.fail:
            raise ValueError('failed verification')


class PublishTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.directory = Path(self.tmp.name)
        self.tag = 'v1.2.3'
        names = ['install.sh']
        for a in ('amd64', 'arm64'):
            names += [f'berth_{self.tag}_linux_{a}.tar.gz', f'berth-panel-linux-{a}', f'berth-agent-linux-{a}']
        for n in names:
            (self.directory / n).write_bytes(n.encode())
        (self.directory / 'SHA256SUMS').write_text(''.join(hashlib.sha256(n.encode()).hexdigest()+'  '+n+'\n' for n in names))
    def publish(self, p):
        mod.publish(p, self.directory, self.tag, '2026-10-31T00:00:00Z')
    def test_only_allowlisted_files_and_channel_last(self):
        (self.directory / '.env').write_text('private')
        p = FakePublisher()
        self.publish(p)
        self.assertFalse(any('.env' in key for _, key in p.events))
        self.assertEqual(p.events[-2:], [('put', 'latest.json'), ('verify', 'latest.json')])
    def test_bad_public_copy_never_publishes_channel(self):
        p = FakePublisher(fail=self.tag+'/SHA256SUMS')
        with self.assertRaises(ValueError): self.publish(p)
        self.assertFalse(any(key == 'latest.json' for _, key in p.events))
    def test_backfill_never_downgrades_channel(self):
        p = FakePublisher(current='v1.2.4')
        self.publish(p)
        self.assertFalse(any(key == 'latest.json' for _, key in p.events))
    def test_tampering_fails_before_any_upload(self):
        (self.directory / 'install.sh').write_text('tampered')
        p = FakePublisher()
        with self.assertRaises(ValueError): self.publish(p)
        self.assertEqual(p.events, [])
    def test_private_entry_in_sums_is_rejected(self):
        with (self.directory / 'SHA256SUMS').open('a') as f: f.write('0'*64+'  .env\n')
        with self.assertRaises(ValueError): mod.prepare(self.directory, self.tag)
    def test_waf_pair_is_optional_but_complete(self):
        name = 'berth-waf-linux-amd64'
        (self.directory / name).write_bytes(name.encode())
        with (self.directory / 'SHA256SUMS').open('a') as f:
            f.write(hashlib.sha256(name.encode()).hexdigest()+'  '+name+'\n')
        with self.assertRaises(ValueError): mod.prepare(self.directory, self.tag)
        name = 'berth-waf-linux-arm64'
        (self.directory / name).write_bytes(name.encode())
        with (self.directory / 'SHA256SUMS').open('a') as f:
            f.write(hashlib.sha256(name.encode()).hexdigest()+'  '+name+'\n')
        p = FakePublisher()
        self.publish(p)
        self.assertTrue(any(key.endswith('/berth-waf-linux-amd64') for _, key in p.events))
        self.assertTrue(any(key.endswith('/berth-waf-linux-arm64') for _, key in p.events))
    def test_semver(self):
        self.assertLess(mod.version('v1.2.3-rc.2'), mod.version('v1.2.3-rc.10'))
        self.assertLess(mod.version('v1.2.3-rc.10'), mod.version('v1.2.3'))
        for v in ('v1.02.3', '../bad', 'v1.2.3-01', 'v1.2.3-rc..1'):
            with self.assertRaises(ValueError): mod.version(v)

if __name__ == '__main__': unittest.main()
