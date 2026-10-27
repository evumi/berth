#!/usr/bin/env python3
"""Partition go list output. New packages always enter the rest shard."""
import sys

shard = sys.argv[1]
if shard not in ('api', 'store', 'rest'):
    raise SystemExit('expected api, store or rest')
for line in sys.stdin:
    package = line.strip()
    if package == 'github.com/evumi/berth/internal/panel/api':
        group = 'api'
    elif package == 'github.com/evumi/berth/internal/panel/store' or package.startswith('github.com/evumi/berth/internal/panel/store/'):
        group = 'store'
    else:
        group = 'rest'
    if package and group == shard:
        print(package)
