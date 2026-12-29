#!/usr/bin/env python3
"""Measure the provider ledger over a run, not private job or account data."""

import argparse
from contextlib import closing
import json
from pathlib import Path
import sqlite3
import sys


def snapshot(directory):
    path = (directory / 'provider-budget.db').resolve(strict=True)
    with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True)) as db:
        identity = path.stat()
        totals = dict(db.execute('SELECT source, sum(sent) FROM provider_traffic GROUP BY source'))
    return dict(ledger=[identity.st_dev, identity.st_ino], counter='sent', totals=totals)


def compare(before, after, report):
    if before['ledger'] != after['ledger']:
        raise ValueError('provider ledger changed during the run')
    if before.get('counter') != 'sent' or after.get('counter') != 'sent':
        raise ValueError('provider snapshots must count sends, not reservations')
    old, new = before['totals'], after['totals']
    delta = {key: new.get(key, 0) - old.get(key, 0) for key in sorted(old.keys() | new.keys())}
    if any(value < 0 for value in delta.values()):
        raise ValueError('provider counters decreased during the run')
    requests = sum(delta.values())
    fresh = report['fresh_verified']
    return dict(scope='shared_provider_ledger_window', requests=requests, by_source=delta,
                fresh_verified=fresh, requests_per_fresh_verified=requests / fresh if fresh else None)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('directory', type=Path)
    parser.add_argument('--compare', nargs=2, type=Path, metavar=('BEFORE', 'REPORT'))
    args = parser.parse_args()
    try:
        result = snapshot(args.directory)
        if args.compare:
            before, report = args.compare
            result = compare(json.loads(before.read_text()), result, json.loads(report.read_text()))
    except (OSError, sqlite3.Error, ValueError, TypeError, KeyError) as exc:
        parser.error(str(exc))
    json.dump(result, sys.stdout, indent=2)
    print()
