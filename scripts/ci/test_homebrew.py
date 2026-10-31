import importlib.util
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('homebrew', Path(__file__).with_name('update-homebrew.py'))
h = importlib.util.module_from_spec(spec)
spec.loader.exec_module(h)

class HomebrewTrustTests(unittest.TestCase):
    def fetch(self, path, limit):
        if path == 'latest.json':
            return b'{"schema":1,"tag_name":"v1.2.3","prerelease":false}'
        if path.endswith('.minisig'):
            return b'trusted comment: berth v1.2.3 SHA256SUMS\n'
        if path.endswith('SHA256SUMS'):
            return ''.join('0'*64+'  berth-'+p+'\n' for p in h.PLATFORMS).encode()
        return b'tampered binary'

    def test_invalid_signature_never_writes_formula(self):
        with tempfile.TemporaryDirectory() as d:
            output = Path(d)/'cli.rb'
            with patch.object(h, 'fetch', self.fetch), patch.object(h.subprocess, 'run', side_effect=subprocess.CalledProcessError(1, 'minisign')):
                with self.assertRaises(subprocess.CalledProcessError): h.update(output)
            self.assertFalse(output.exists())

    def test_tampered_binary_never_writes_formula(self):
        with tempfile.TemporaryDirectory() as d:
            output = Path(d)/'cli.rb'
            with patch.object(h, 'fetch', self.fetch), patch.object(h.subprocess, 'run'):
                with self.assertRaisesRegex(ValueError, 'checksum'): h.update(output)
            self.assertFalse(output.exists())

    def test_backfill_does_not_downgrade_formula(self):
        with tempfile.TemporaryDirectory() as d:
            output = Path(d)/'cli.rb'
            output.write_text('  version "2.0.0"\n')
            with patch.object(h, 'fetch', self.fetch), patch.object(h.subprocess, 'run') as verifier:
                h.update(output)
                verifier.assert_not_called()
            self.assertEqual(output.read_text(), '  version "2.0.0"\n')
