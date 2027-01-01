#!/usr/bin/env python3
"""Keep the newest releases on R2 and delete older ones. GitHub Releases keep every version."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import runpy

r2 = runpy.run_path(str(Path(__file__).with_name('publish-r2.py')))
version = r2['version']
CHANNELS = ('latest.json', 'next.json')


def release_keys(keys):
    """Groups PREFIX-relative keys by release tag; anything outside a release directory is ignored."""
    found = {}
    for key in keys:
        tag, slash, name = key.partition('/')
        try:
            version(tag)
        except ValueError:
            continue
        if slash and name:
            found.setdefault(tag, []).append(key)
    return found


def prune(store, keep, on_github):
    if keep < 1:
        raise ValueError('At least one release must be kept')
    found = release_keys(store.list())
    # Panels and installers follow a channel to its release, however old that is.
    kept = set(sorted(found, key=version, reverse=True)[:keep])
    for channel in CHANNELS:
        current = store.read(channel)
        if current:
            kept.add(json.loads(current)['tag_name'])
    deleted = []
    for tag in sorted(set(found) - kept, key=version):
        if tag not in on_github:
            print(f'::warning title=R2 cleanup::{tag} has no published GitHub Release, so its R2 copy stays')
            continue
        # The manifest goes first: no release may look complete while its files disappear.
        manifest = tag + '/release.json'
        if manifest in found[tag]:
            store.delete(manifest)
        with ThreadPoolExecutor(8) as pool:
            list(pool.map(store.delete, [k for k in found[tag] if k != manifest]))
        deleted.append(tag)
        print('Deleted from R2:', tag, flush=True)
    print('Kept on R2:', ', '.join(sorted(set(found) - set(deleted), key=version, reverse=True)))
    return deleted


class Store(r2['Publisher']):
    def list(self):
        # The CLI follows the pages of a long listing itself.
        out = self.aws('list-objects-v2', '--bucket', self.bucket, '--prefix', self.prefix + '/v')
        return [o['Key'][len(self.prefix) + 1:] for o in (out or {}).get('Contents') or []]

    def delete(self, key):
        self.aws('delete-object', '--bucket', self.bucket, '--key', self.prefix + '/' + key)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--keep', type=int, required=True)
    parser.add_argument('--github-releases', type=Path, required=True, help='JSON of gh release list with tagName and isDraft')
    args = parser.parse_args()
    releases = json.loads(args.github_releases.read_text())
    prune(Store(), args.keep, {r['tagName'] for r in releases if r['isDraft'] is False})
