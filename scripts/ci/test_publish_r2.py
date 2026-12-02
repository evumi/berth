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
        self.files = {}
    def read(self, key):
        return json.dumps({'tag_name': self.current}).encode() if self.current else None
    def put(self, key, path, immutable=True):
        self.events.append(('put', key))
        self.files[key] = path.read_bytes()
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
    def test_current_release_repair_preserves_full_manifest_and_signed_bytes(self):
        # Include every original CLI platform, as well as all optional plugin pairs.
        names = [f'berth-{s}-{a}' + ('.exe' if s == 'windows' else '')
                 for s in ('linux', 'darwin', 'windows') for a in ('amd64', 'arm64')]
        components = [f'berth-{c}-linux-{a}' for c in ('builder', 'waf', 'moe', 'otel') for a in ('amd64', 'arm64')]
        for name in names + components:
            (self.directory / name).write_bytes(name.encode())
            with (self.directory / 'SHA256SUMS').open('a') as f:
                f.write(hashlib.sha256(name.encode()).hexdigest() + '  ' + name + '\n')
        (self.directory / 'SHA256SUMS.minisig').write_bytes(b'unchanged signature')
        all_names = mod.prepare(self.directory, self.tag)
        original = dict(schema=1, tag_name=self.tag, published_at='2026-10-31T00:00:00Z', prerelease=False,
                        assets=[dict(name=n, size=(self.directory / n).stat().st_size) for n in all_names])
        p = FakePublisher(current=self.tag)
        self.publish(p)
        self.assertEqual(p.files[self.tag + '/release.json'], (json.dumps(original, sort_keys=True, indent=2) + '\n').encode())
        channel = json.loads(p.files['latest.json'])
        self.assertEqual(channel['assets'], [a for a in original['assets'] if a['name'] not in components])
        for name in all_names:
            self.assertEqual(p.files[self.tag + '/' + name], (self.directory / name).read_bytes())
        self.assertEqual(p.events[-2:], [('put', 'latest.json'), ('verify', 'latest.json')])
    def test_future_components_do_not_expand_channel_contract(self):
        manifest = dict(tag_name=self.tag, assets=[dict(name='berth-future-linux-amd64', size=123),
                                                 dict(name='SHA256SUMS', size=64)])
        self.assertEqual(mod.channel_manifest(manifest)['assets'], [dict(name='SHA256SUMS', size=64)])
        self.assertEqual(len(manifest['assets']), 2)
    def test_notes_backfill_preserves_immutable_release(self):
        old = FakePublisher()
        self.publish(old)
        metadata = dict(tagName=self.tag, publishedAt='2026-10-31T00:00:00Z', isDraft=False,
                        body='## 修复\n\n- 保留 `更新说明`\n<script>literal</script>\n',
                        url='https://github.com/evumi/berth/releases/tag/' + self.tag)
        p = FakePublisher(current=self.tag)
        mod.publish(p, self.directory, self.tag, metadata['publishedAt'], metadata)
        channel = json.loads(p.files['latest.json'])
        self.assertEqual(channel['body'], metadata['body'])
        self.assertEqual(channel['html_url'], metadata['url'])
        for key, value in old.files.items():
            if key != 'latest.json':
                self.assertEqual(p.files[key], value)
    def test_wrong_notes_metadata_fails_before_upload(self):
        base = dict(tagName=self.tag, publishedAt='2026-10-31T00:00:00Z', isDraft=False,
                    body='notes', url='https://github.com/evumi/berth/releases/tag/' + self.tag)
        for change in [dict(tagName='v9.0.0'), dict(publishedAt='wrong'), dict(isDraft=True),
                       dict(body=None), dict(url='javascript:alert(1)'), dict(url='https://user@example.com')]:
            with self.subTest(change=change):
                p = FakePublisher()
                with self.assertRaises(ValueError):
                    mod.publish(p, self.directory, self.tag, base['publishedAt'], dict(base, **change))
                self.assertEqual(p.events, [])
    def test_prerelease_channel_uses_compatible_manifest(self):
        # Exercise next.json through the publisher, including archive names with a suffix.
        old_tag, self.tag = self.tag, 'v1.2.3-rc.1'
        for arch in ('amd64', 'arm64'):
            (self.directory / f'berth_{old_tag}_linux_{arch}.tar.gz').rename(self.directory / f'berth_{self.tag}_linux_{arch}.tar.gz')
        sums = self.directory / 'SHA256SUMS'
        sums.write_text(sums.read_text().replace(old_tag, self.tag))
        p = FakePublisher()
        self.publish(p)
        self.assertNotIn('latest.json', p.files)
        self.assertTrue(json.loads(p.files['next.json'])['prerelease'])
    def test_tampering_fails_before_any_upload(self):
        (self.directory / 'install.sh').write_text('tampered')
        p = FakePublisher()
        with self.assertRaises(ValueError): self.publish(p)
        self.assertEqual(p.events, [])
    def test_private_entry_in_sums_is_rejected(self):
        with (self.directory / 'SHA256SUMS').open('a') as f: f.write('0'*64+'  .env\n')
        with self.assertRaises(ValueError): mod.prepare(self.directory, self.tag)
    def test_builder_pair_is_optional_but_complete(self):
        name = 'berth-builder-linux-amd64'
        (self.directory / name).write_bytes(name.encode())
        with (self.directory / 'SHA256SUMS').open('a') as f:
            f.write(hashlib.sha256(name.encode()).hexdigest()+'  '+name+'\n')
        with self.assertRaises(ValueError): mod.prepare(self.directory, self.tag)
        name = 'berth-builder-linux-arm64'
        (self.directory / name).write_bytes(name.encode())
        with (self.directory / 'SHA256SUMS').open('a') as f:
            f.write(hashlib.sha256(name.encode()).hexdigest()+'  '+name+'\n')
        p = FakePublisher()
        self.publish(p)
        self.assertTrue(any(key.endswith('/berth-builder-linux-amd64') for _, key in p.events))
        self.assertTrue(any(key.endswith('/berth-builder-linux-arm64') for _, key in p.events))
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
    def test_otel_pair_is_optional_but_complete(self):
        name = 'berth-otel-linux-amd64'
        (self.directory / name).write_bytes(name.encode())
        with (self.directory / 'SHA256SUMS').open('a') as f:
            f.write(hashlib.sha256(name.encode()).hexdigest()+'  '+name+'\n')
        with self.assertRaises(ValueError): mod.prepare(self.directory, self.tag)
        name = 'berth-otel-linux-arm64'
        (self.directory / name).write_bytes(name.encode())
        with (self.directory / 'SHA256SUMS').open('a') as f:
            f.write(hashlib.sha256(name.encode()).hexdigest()+'  '+name+'\n')
        p = FakePublisher()
        self.publish(p)
        self.assertTrue(any(key.endswith('/berth-otel-linux-amd64') for _, key in p.events))
        self.assertTrue(any(key.endswith('/berth-otel-linux-arm64') for _, key in p.events))
    def test_semver(self):
        self.assertLess(mod.version('v1.2.3-rc.2'), mod.version('v1.2.3-rc.10'))
        self.assertLess(mod.version('v1.2.3-rc.10'), mod.version('v1.2.3'))
        for v in ('v1.02.3', '../bad', 'v1.2.3-01', 'v1.2.3-rc..1'):
            with self.assertRaises(ValueError): mod.version(v)

if __name__ == '__main__': unittest.main()
