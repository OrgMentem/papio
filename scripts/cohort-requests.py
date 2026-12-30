#!/usr/bin/env python3
"""Measure the provider ledger over a run, not private job or account data.

The ledger counts requests from every client that shares it. It excludes
browser traffic, PDF transfers, token exchanges and unmetered sources. A ratio
therefore describes the run, not the cost of one paper: work that moves to the
browser raises it. A null value was not measured or has no denominator.
"""

import argparse
from contextlib import closing
import json
from pathlib import Path
import re
import sqlite3
import sys

# Every accepted row that adds no work has one label, so the labels and the
# works sum to the accepted rows. An undecided row lacks evidence either way.
DECIDED = ('contradicted', 'cached', 'late', 'action_or_intervention', 'duplicate')
UNDECIDED = ('unverified', 'missing_audit', 'audit_inconclusive', 'attribution_unknown', 'no_strong_identifier')

# Mirror knownStage in internal/livecohort/stages.go, without sign_in: a sign-in
# in an earlier attempt does not say who completed it.
UNATTENDED_STAGES = frozenset(
    ('queue', 'discovery', 'fetch', 'validation', 'driving', 'waiting', 'review', 'backoff'))

DOI_PREFIX = re.compile(r'^(?:https?://(?:dx\.)?doi\.org/|doi\.org/|doi[: ])', re.I)
ARXIV_PREFIX = re.compile(r'^(?:(?:https?://)?arxiv\.org/(?:abs|pdf)/|arxiv:)', re.I)
ARXIV_ID = re.compile(r'(?:[0-9]{4}\.[0-9]{4,5}|[a-z-]+(?:\.[A-Z]{2})?/[0-9]{7})(?:v[0-9]+)?')


def failure_generation(path):
    marker = path.with_name(path.name + '.send-failures').stat()
    return [marker.st_dev, marker.st_ino, marker.st_size]


def snapshot(directory):
    path = (directory / 'provider-budget.db').resolve(strict=True)
    generation = failure_generation(path)
    with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True)) as db:
        identity = path.stat()
        totals = dict(db.execute('SELECT source, sum(sent) FROM provider_traffic GROUP BY source'))
    if generation != failure_generation(path):
        raise ValueError('provider send accounting failed during the snapshot')
    return dict(ledger=[identity.st_dev, identity.st_ino], counter='sent',
                failure_generation=generation, totals=totals)


def arxiv_id(value):
    value = ARXIV_PREFIX.sub('', value.strip())
    value = re.sub(r'/\Z', '', re.sub(r'\.pdf\Z', '', value))
    return 'arxiv:' + value if ARXIV_ID.fullmatch(value) else ''


def strong_id(request):
    """Mirror strongID in internal/livecohort/metrics.go. A title has no ID."""
    scheme, _, value = request.partition(':')
    if scheme == 'doi':
        doi = DOI_PREFIX.sub('', value.strip()).strip()
        doi = re.sub('%2f', '/', doi, flags=re.I).rstrip('.,;:)]}"\'>').lower()
        if not re.fullmatch(r'10\.[0-9]{4,9}/\S{1,200}', doi, re.ASCII):
            return ''
        prefix = '10.48550/arxiv.'
        return (doi.startswith(prefix) and arxiv_id(doi[len(prefix):])) or 'doi:' + doi
    if scheme == 'arxiv':
        return arxiv_id(value)
    if scheme == 'pmid':
        pmid = re.sub(r'^pmid:', '', value.strip().lower()).strip()
        if re.fullmatch('[0-9]{1,10}', pmid) and pmid.strip('0'):
            return 'pmid:' + pmid.lstrip('0')
    return ''


def no_help_recorded(measurement):
    """Report a complete action history without a command or a sign-in.

    A missing, empty or partial history cannot rule out earlier help.
    """
    stages = measurement.get('stage_ms') or {}
    actions = measurement.get('observed_actions') or {}
    return (bool(stages) and not measurement.get('partial') and not any(actions.values())
            and all(stage in UNATTENDED_STAGES and ms >= 0 for stage, ms in stages.items()))


def exclusion(row):
    """Label an accepted row that does not prove a fresh autonomous paper."""
    audit = row.get('independent_audit') or {}
    interventions = row.get('producer_interventions')
    producer = row.get('producer')
    # Report the exclusions that evidence settles before the missing evidence.
    if (row.get('verdict') == 'wrong_accept' or audit.get('identity') == 'mismatch'
            or audit.get('bytes') == 'corrupt'):
        return 'contradicted'
    if row.get('cached'):
        return 'cached'
    if row.get('late_completion'):
        return 'late'
    measurement = row.get('measurement') or {}
    actions = measurement.get('observed_actions') or {}
    if (row['outcome'] != 'autonomous_ready' or interventions or row.get('auth_returns')
            or producer == 'manual' or any(n > 0 for n in actions.values())):
        return 'action_or_intervention'
    if not row.get('verified_full_text'):
        return 'unverified'
    if not audit:
        return 'missing_audit'
    if audit.get('bytes') != 'intact' or audit.get('identity') != 'match':
        return 'audit_inconclusive'
    # Null means that an older report has no evidence. An empty list is evidence.
    # They cover only the winning attempt; the measurement covers all of them.
    if (interventions is None or producer not in ('adapter', 'agent', 'daemon_fetch')
            or not no_help_recorded(measurement)):
        return 'attribution_unknown'
    return None


def autonomous_works(results):
    works, excluded = set(), dict.fromkeys(DECIDED + UNDECIDED, 0)
    for row in results:
        if row['outcome'] not in ('autonomous_ready', 'assisted_ready') and not row.get('late_completion'):
            continue
        label = exclusion(row)
        if label is None:
            # A followed correction acquired the corrected DOI.
            corrected = row.get('corrected_job_id') and row.get('corrected_doi')
            work = strong_id('doi:' + corrected if corrected else row['request'])
            if not work:
                label = 'no_strong_identifier'
            elif work in works:
                label = 'duplicate'
            else:
                works.add(work)
        if label:
            excluded[label] += 1
    return len(works), excluded


def compare(before, after, report):
    if before['ledger'] != after['ledger']:
        raise ValueError('provider ledger changed during the run')
    if before.get('counter') != 'sent' or after.get('counter') != 'sent':
        raise ValueError('provider snapshots must count sends, not reservations')
    if not before.get('failure_generation') or before['failure_generation'] != after.get('failure_generation'):
        raise ValueError('provider send accounting failed or changed during the run')
    old, new = before['totals'], after['totals']
    delta = {key: new.get(key, 0) - old.get(key, 0) for key in sorted(old.keys() | new.keys())}
    if any(value < 0 for value in delta.values()):
        raise ValueError('provider counters decreased during the run')
    requests = sum(delta.values())
    fresh = report['fresh_verified']
    works = excluded = partial = None
    if 'results' in report:
        # Go writes null for a run that submitted nothing. That is a zero.
        works, excluded = autonomous_works(report['results'] or [])
        partial = any(excluded[label] for label in UNDECIDED)
    # A partial count is a lower bound, so a partial zero is unknown.
    known = works is not None and (works or not partial)
    return dict(scope='shared_provider_ledger_window', requests=requests, by_source=delta,
                fresh_verified=fresh, requests_per_fresh_verified=requests / fresh if fresh else None,
                fresh_verified_per_request=fresh / requests if requests else None,
                cached_verified=report.get('cached_verified'),
                late_completions=report.get('late_completions'),
                wrong_accepts=report.get('wrong_accepts'),
                fresh_autonomous_audited_works=works,
                fresh_autonomous_audited_works_partial=partial,
                fresh_autonomous_audited_works_per_request=works / requests if requests and known else None,
                excluded_rows=excluded)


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
