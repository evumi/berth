#!/usr/bin/env python3
"""Publish only verified public Berth artifacts; commit the channel pointer last."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import urllib.request
from urllib.parse import urlsplit


def version(tag):
    m = re.fullmatch(r'v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?', tag)
    if not m:
        raise ValueError('Invalid release tag')
    pre = m[4]
    parts = pre.split('.') if pre else []
    if any(not p or p.isdigit() and len(p) > 1 and p[0] == '0' for p in parts):
        raise ValueError('Invalid prerelease')
    return tuple(int(m[i]) for i in (1, 2, 3)), pre is None, tuple((0, int(p)) if p.isdigit() else (1, p) for p in parts)


def digest(path):
    h = hashlib.sha256()
    with path.open('rb') as f:
        for b in iter(lambda: f.read(1024 * 1024), b''):
            h.update(b)
    return h.hexdigest()


def channel_manifest(manifest):
    # Freeze the channel allowlist at the first R2 updater's contract. Old panels
    # reject unknown assets; optional components use the full versioned manifest.
    tag = manifest['tag_name']
    names = {'install.sh', 'SHA256SUMS', 'SHA256SUMS.minisig'}
    for arch in ('amd64', 'arm64'):
        names.update((f'berth_{tag}_linux_{arch}.tar.gz', f'berth-panel-linux-{arch}', f'berth-agent-linux-{arch}'))
        for system in ('linux', 'darwin', 'windows'):
            names.add(f'berth-{system}-{arch}' + ('.exe' if system == 'windows' else ''))
    return dict(manifest, assets=[a for a in manifest['assets'] if a['name'] in names])


def prepare(directory, tag):
    version(tag)
    names = {'install.sh'}
    for arch in ('amd64', 'arm64'):
        names.update((f'berth_{tag}_linux_{arch}.tar.gz', f'berth-panel-linux-{arch}', f'berth-agent-linux-{arch}'))
    cli_names = {f'berth-{system}-{arch}' + ('.exe' if system == 'windows' else '') for system in ('linux', 'darwin', 'windows') for arch in ('amd64', 'arm64')}
    builder_names = {f'berth-builder-linux-{a}' for a in ('amd64', 'arm64')}
    waf_names = {f'berth-waf-linux-{a}' for a in ('amd64', 'arm64')}
    moe_names = {f'berth-moe-linux-{a}' for a in ('amd64', 'arm64')}
    otel_names = {f'berth-otel-linux-{a}' for a in ('amd64', 'arm64')}
    allowed = names | cli_names | builder_names | waf_names | moe_names | otel_names
    sums = {}
    for line in (directory / 'SHA256SUMS').read_text().splitlines():
        m = re.fullmatch(r'([0-9a-f]{64}) [ *](.+)', line)
        if not m or m[2] not in allowed or m[2] in sums:
            raise ValueError('SHA256SUMS must contain exactly the public artifact allowlist')
        sums[m[2]] = m[1]
    if (
        not names <= set(sums)
        or set(sums) & cli_names not in (set(), cli_names)
        or set(sums) & builder_names not in (set(), builder_names)
        or set(sums) & waf_names not in (set(), waf_names)
        or set(sums) & moe_names not in (set(), moe_names)
        or set(sums) & otel_names not in (set(), otel_names)
    ):
        raise ValueError('Incomplete public release')
    names = set(sums)
    for name in names:
        p = directory / name
        if p.is_symlink() or not p.is_file() or p.stat().st_size <= 0 or digest(p) != sums[name]:
            raise ValueError(f'Invalid artifact: {name}')
    names.add('SHA256SUMS')
    if (directory / 'SHA256SUMS.minisig').exists():
        names.add('SHA256SUMS.minisig')
    for name in names:
        if (directory / name).is_symlink() or not (directory / name).is_file():
            raise ValueError('Release files must be regular files')
    # Unexpected files are never uploaded, even when they appear in the build directory.
    return sorted(names)


class Publisher:
    def __init__(self):
        self.bucket = os.environ['R2_BUCKET']
        account = os.environ['R2_ACCOUNT_ID']
        self.prefix = os.environ.get('R2_PREFIX', 'berth')
        origin = os.environ['R2_PUBLIC_URL'].rstrip('/')
        u = urlsplit(origin)
        if u.scheme != 'https' or not u.hostname or u.username is not None or u.query or u.fragment or u.path or u.port or u.hostname.endswith(('.r2.dev', '.r2.cloudflarestorage.com')):
            raise ValueError('R2_PUBLIC_URL must be an HTTPS custom-domain origin')
        if not re.fullmatch(r'[a-f0-9]{32}', account) or not re.fullmatch(r'[a-z0-9][a-z0-9-]{1,61}[a-z0-9]', self.bucket) or not re.fullmatch(r'[A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*', self.prefix):
            raise ValueError('Invalid R2 account, bucket or prefix')
        self.public = origin + '/' + self.prefix
        self.endpoint = f'https://{account}.r2.cloudflarestorage.com'
        self.env = dict(os.environ, AWS_ACCESS_KEY_ID=os.environ['R2_ACCESS_KEY_ID'], AWS_SECRET_ACCESS_KEY=os.environ['R2_SECRET_ACCESS_KEY'], AWS_DEFAULT_REGION='auto', AWS_EC2_METADATA_DISABLED='true', AWS_REQUEST_CHECKSUM_CALCULATION='when_required', AWS_RESPONSE_CHECKSUM_VALIDATION='when_required')

    def aws(self, *args):
        r = subprocess.run(['aws', '--endpoint-url', self.endpoint, 's3api', *args], env=self.env, capture_output=True, text=True)
        if r.returncode:
            if '(NoSuchKey)' in r.stderr or '(404)' in r.stderr or '(NotFound)' in r.stderr:
                return None
            raise RuntimeError('R2 request failed: ' + args[0])
        return json.loads(r.stdout or '{}')

    def read(self, key):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / 'object'
            result = self.aws('get-object', '--bucket', self.bucket, '--key', self.prefix + '/' + key, str(p))
            return p.read_bytes() if result is not None else None

    def put(self, key, path, immutable=True):
        sha = digest(path)
        existing = self.aws('head-object', '--bucket', self.bucket, '--key', self.prefix + '/' + key)
        if immutable and existing is not None:
            if existing.get('Metadata', {}).get('sha256') != sha or existing['ContentLength'] != path.stat().st_size:
                raise ValueError('Refusing to overwrite immutable release: ' + key)
            return
        result = self.aws('put-object', '--bucket', self.bucket, '--key', self.prefix + '/' + key, '--body', str(path), '--metadata', 'sha256=' + sha, '--cache-control', 'public, max-age=31536000, immutable' if immutable else 'no-store', '--content-type', 'application/json' if key.endswith('.json') else 'application/octet-stream')
        if result is None:
            raise RuntimeError('R2 upload failed')

    def verify(self, key, path):
        req = urllib.request.Request(self.public + '/' + key, headers={'Cache-Control': 'no-cache', 'User-Agent': 'berth-release-publisher'})
        h = hashlib.sha256()
        size = 0
        with urllib.request.urlopen(req, timeout=120) as r:
            for b in iter(lambda: r.read(1024 * 1024), b''):
                h.update(b)
                size += len(b)
        if size != path.stat().st_size or h.hexdigest() != digest(path):
            raise ValueError('Public download verification failed: ' + key)


def release_notes(metadata, tag, published_at):
    if metadata is None:
        return {}
    if not isinstance(metadata, dict) or metadata.get('tagName') != tag or metadata.get('publishedAt') != published_at or metadata.get('isDraft') is not False:
        raise ValueError('Release metadata must match the published tag and timestamp')
    body, url = metadata.get('body'), metadata.get('url')
    if not isinstance(body, str) or not isinstance(url, str):
        raise ValueError('Release notes and URL must be strings')
    u = urlsplit(url)
    if u.scheme != 'https' or not u.hostname or u.username is not None:
        raise ValueError('Release page must be an HTTPS URL without credentials')
    return dict(body=body, html_url=url)


def publish(publisher, directory, tag, published_at, metadata=None):
    notes = release_notes(metadata, tag, published_at)
    names = prepare(directory, tag)
    channel = 'latest.json' if version(tag)[1] else 'next.json'
    current = publisher.read(channel)
    current = json.loads(current) if current else None
    manifest = dict(schema=1, tag_name=tag, published_at=published_at, prerelease=not version(tag)[1], assets=[dict(name=n, size=(directory / n).stat().st_size) for n in names])
    with tempfile.TemporaryDirectory() as d:
        meta = Path(d) / 'release.json'
        meta.write_text(json.dumps(manifest, sort_keys=True, indent=2) + '\n')
        for name in names:
            publisher.put(tag + '/' + name, directory / name)
            publisher.verify(tag + '/' + name, directory / name)
            print('Verified public asset:', name, flush=True)
        publisher.put(tag + '/release.json', meta)
        publisher.verify(tag + '/release.json', meta)
        # Backfills never roll a channel backward. A single workflow concurrency group
        # serializes normal releases and recovery/backfill jobs.
        if current is None or version(tag) >= version(current['tag_name']):
            channel_meta = Path(d) / channel
            # Notes can be edited or backfilled without rewriting immutable artifacts or
            # versioned manifests. Old updaters ignore these optional display fields.
            channel_meta.write_text(json.dumps(dict(channel_manifest(manifest), **notes), sort_keys=True, indent=2) + '\n')
            publisher.put(channel, channel_meta, immutable=False)
            publisher.verify(channel, channel_meta)
    print('Verified public release:', tag)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('directory', type=Path)
    parser.add_argument('tag')
    parser.add_argument('--published-at', required=True)
    parser.add_argument('--release-metadata', type=Path, help='GitHub Release JSON with tagName, publishedAt, isDraft, body and url')
    args = parser.parse_args()
    metadata = json.loads(args.release_metadata.read_text()) if args.release_metadata else None
    publish(Publisher(), args.directory, args.tag, args.published_at, metadata)
