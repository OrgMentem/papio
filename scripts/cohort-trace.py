#!/usr/bin/env python3
"""Export a relative, job-numbered timeline from a completed cohort's events.

Usage: python3 scripts/cohort-trace.py REPORT.json DATA/papio.db > trace.json
Only local files are read. Event order follows the database, not wall-clock time.
This reconstructs the recorded handoffs, not unobserved DOM or network actions.
"""

import argparse
from collections import Counter
from contextlib import closing
from datetime import datetime
import itertools
import json
from pathlib import Path
import sqlite3
import sys


# Never forward arbitrary database strings (including event names and reasons).
EVENTS = set('''handoff_offered handoff_reoffered job_accept auth_pending auth_returned
    authentication_claim_reserved authentication_claim_released challenge_cleared
    error provider_outcome agent_decision_requested agent_decision_completed agent_admission
    agent_gate_refused download_started download_complete page_capture
    provider_drive_epoch_started provider_drive_epoch_result sign_in_shared
    institutional_effect_authorized institutional_effect_result'''.split())
REASONS = set('''bind_deadline reservation_deadline provider_permission_missing
    provider_permission_lost challenge_blocked ui_changed no_entitlement
    budget_exhausted credentials_required model_blocked success unknown
    job_terminal rate_limited cancelled decision institutional_session_live
    backend_feature_missing generic_selected adapter_selected service_selected
    no_observation no_controls permission_missing permission_unknown loop_started
    attempt_consumed challenge redirect_loop load_failure lane_wait
    stale exhausted unavailable challenge_required consent_required payment_required
    human_action_required backend_unavailable navigation_failed download_timeout
    save_failed authority_lost page_binding_failed'''.split())
# These end a drive, or hand its slot to a sign-in. A drive-epoch result does not.
DRIVE_ENDS = set('''provider_outcome download_complete auth_pending error ready imported
    needs_review cancelled failed unavailable'''.split())
FINISHED = {'ready', 'imported', 'needs_review', 'cancelled', 'failed', 'unavailable'}
CLAIM_PHASES = set('claimed bound route_issued navigated settled abandoned'.split())
# HANDOFF_DRIVE_TIMEOUT_MS in extension/src/background.ts, plus timer and wake delay.
DRIVE_TIMEOUT_MS = (175_000, 200_000)


def stamp(value):
    # The store uses nine fractional digits. Python 3.9 and 3.10 accept
    # only three or six, and datetime retains at most six on all versions.
    if value.endswith('Z') and '.' in value:
        whole, fraction = value[:-1].split('.')
        if not fraction.isdigit():
            raise ValueError('invalid timestamp fraction')
        value = whole + '.' + fraction[:6].ljust(6, '0') + 'Z'
    return datetime.fromisoformat(value.replace('Z', '+00:00'))


def classify(kind, detail):
    if kind == 'job.transition':
        state = detail.get('to')
        if state in ('ready', 'imported', 'needs_review', 'awaiting_human', 'retry_wait',
                     'cancelled', 'failed', 'unavailable'):
            return state, {}
        return None
    if kind == 'job.retry_requested':
        return 'retry_requested', {}
    if kind == 'drive.paced_open':
        wake = detail.get('wake_reason')
        if wake in ('initial', 'sign_in_wait_elapsed', 'reservation_lapsed', 'settle_elapsed',
                    'browser_queued', 'action_departed', 'job_departed'):
            return 'paced_open', {'wake_reason': wake}
        return 'paced_open', {}
    event = kind.removeprefix('browser.')
    if not kind.startswith('browser.') or event not in EVENTS:
        return None
    if event == 'job_accept':
        disposition = detail.get('disposition')
        if disposition == 'queued':
            return ('permission_yield' if detail.get('yield_offer_id') else 'queued'), {}
        if disposition in (None, '', 'driving'):
            return 'driving', {}
        return 'unknown_accept', {}
    if event == 'download_complete' and 'download_id' not in detail:
        return 'adoption_event', {}
    fields = {k: detail[k] for k in ('requires_auth', 'bound', 'effect_in_flight', 'backend_available')
              if isinstance(detail.get(k), bool)}
    for key in ('code', 'reason', 'outcome', 'gate'):
        if isinstance(detail.get(key), str) and detail[key] in REASONS:
            fields[key] = detail[key]
    return event, fields


def recent(database, limit):
    """Sample normal acquisitions. Do not assume a job reached a final state."""
    if not 1 <= limit <= 500:
        raise ValueError('choose 1 to 500 recent jobs')
    with closing(sqlite3.connect(database.resolve().as_uri() + '?mode=ro', uri=True)) as db:
        rows = db.execute("""
            SELECT job_id, kind, detail_json FROM events WHERE job_id IN (
                SELECT job_id FROM events WHERE kind='job.created' AND job_id IS NOT NULL
                ORDER BY seq DESC LIMIT ?
            ) AND (kind LIKE 'browser.%' OR kind IN ('job.created', 'job.transition', 'drive.paced_open'))
        """, (limit,))
        events = Counter()
        observed = {}
        for job, kind, raw in rows:
            names = observed.setdefault(job, set())
            if kind == 'job.created':
                continue
            event = classify(kind, json.loads(raw) if raw else {})
            if event:
                name, _ = event
                events[name] += 1
                names.add(name)
    if not observed:
        raise ValueError('no retained job creation events')
    works = Counter(name for names in observed.values() for name in names)
    return dict(schema=1, sampled_jobs=len(observed), jobs_with_event=works, occurrences=events)


def slot_use(timeline):
    """List each acknowledged drive, how it ended, and who was queued at its start.

    The store records no slot release. `end` is the first event of that job
    which normally ends a drive; a sign-in counts only when nothing else ended
    it. Without one, `timeout_like` says that the gap before the next drive
    matches the browser's drive timeout: an inference.
    """
    starts = [i for i, e in enumerate(timeline) if e['event'] == 'driving']
    drives = []
    for i, following in itertools.zip_longest(starts, starts[1:]):
        begin = timeline[i]
        drive = dict(job=begin['job'], ms=begin['ms'])
        ends = [e for e in timeline[i + 1:following]
                if e['job'] == begin['job'] and e['event'] in DRIVE_ENDS]
        if ends:
            end = min(ends, key=lambda e: e['event'] == 'auth_pending')
            drive.update(end=end['event'], held_ms=end['ms'] - begin['ms'])
        waiting = set()
        for event in timeline[:i]:
            if event['event'] == 'queued':
                waiting.add(event['job'])
            elif event['event'] == 'driving' or event['event'] in FINISHED:
                waiting.discard(event['job'])
        drive['queued_peers'] = len(waiting - {begin['job']})
        if following is not None:
            drive['next_drive_ms'] = timeline[following]['ms'] - begin['ms']
            if 'end' not in drive:
                low, high = DRIVE_TIMEOUT_MS
                drive['timeout_like'] = low <= drive['next_drive_ms'] <= high
        drives.append(drive)
    return drives


def queued_only(report, timeline, end_ms):
    """Separate the meanings of a queued-only snapshot.

    A snapshot counts one attempt. job.retry_requested starts another, so a
    paper that drove, failed and rejoined the queue also reads as queued only.
    """
    rows = []
    for number, row in enumerate(report['results'], 1):
        if not (row.get('browser_queue') or {}).get('queued_only'):
            continue
        events = [e for e in timeline if e['job'] == number and not e.get('predecessor')]
        times = {name: [e['ms'] for e in events if e['event'] == name]
                 for name in ('driving', 'queued', 'handoff_reoffered', 'paced_open', 'cancelled')}
        # The snapshot froze at the job's elapsed time, in whole seconds.
        frozen = row['elapsed_seconds'] * 1000 + 999
        drove = times['driving']
        cancelled = next(iter(times['cancelled']), None)
        if not drove:
            kind = 'never_drove'
        elif drove[0] <= frozen:
            kind = 'drove_before_snapshot'
        elif cancelled is not None and drove[0] >= cancelled:
            kind = 'drove_after_cancel'
        else:
            kind = 'drove_after_snapshot'
        last = max((t for t in times['queued'] if t <= frozen), default=None)
        stop = min(t for t in (cancelled, end_ms) if t is not None)
        if last is not None:
            stop = min((t for t in drove if t > last), default=stop)
        rows.append(dict(job=number, kind=kind, queued_ms=times['queued'], driving_ms=drove,
                         reoffers=len(times['handoff_reoffered']), paced_ms=times['paced_open'],
                         snapshot_ms=row['elapsed_seconds'] * 1000,
                         last_wait_ms=None if last is None else stop - last))
    return rows


def paced_opens(timeline, claims):
    """Show the browser claims that were open at some point before each paced open."""
    opens = [e for e in timeline if e['event'] == 'paced_open']
    return [dict(job=after['job'], ms=after['ms'], gap_ms=after['ms'] - before['ms'],
                 claims=[dict(job=c['job'], until_open_ms=after['ms'] - c['until_ms']) for c in claims
                         if c['ms'] < after['ms'] and before['ms'] < c['until_ms'] <= after['ms']])
            for before, after in zip(opens, opens[1:])]


def trace(report, database):
    start, end = stamp(report['started_at']), stamp(report['finished_at'])
    whole_second_end = '.' not in report['finished_at']
    if end < start:
        raise ValueError('negative run duration')
    index = {}
    unsubmitted = []
    for number, row in enumerate(report['results'], 1):
        job = row.get('job_id')
        corrected = row.get('corrected_job_id')
        before_submit = (row.get('outcome') == 'timed_out' and
                         row.get('stop_detail') == 'run cancelled before this work was submitted')
        if not job and not corrected and (before_submit or row.get('outcome') in (
                'submit_failed', 'submit_ambiguous', 'cancelled')):
            unsubmitted.append(number)
            continue
        for identifier in (job, corrected) if corrected else (job,):
            if not isinstance(identifier, str) or not identifier or identifier in index:
                raise ValueError(f'missing or duplicate job ID at row {number}')
            index[identifier] = number
    if not index and not unsubmitted:
        raise ValueError('no result rows to trace')
    counts = [Counter() for _ in report['results']]
    seen = set()
    timeline = []
    marks = ','.join('?' for _ in index)
    sql = f'SELECT job_id, at, kind, detail_json FROM events WHERE job_id IN ({marks}) ORDER BY seq'
    with closing(sqlite3.connect(database.resolve().as_uri() + '?mode=ro', uri=True)) as db:
        for job, at, kind, payload in db.execute(sql, tuple(index)):
            when = stamp(at)
            # Report boundaries have whole-second precision. Include the final second.
            if when < start or (when.replace(microsecond=0) if whole_second_end else when) > end:
                continue
            seen.add(job)
            if kind == 'job.created':
                # Legacy creation details contain Go escapes, not JSON.
                continue
            detail = json.loads(payload) if payload else {}
            if not isinstance(detail, dict):
                raise ValueError('expected an object for event details')
            entry = classify(kind, detail)
            if not entry:
                continue
            event, fields = entry
            number = index[job]
            # Keep the predecessor in the timeline, but compare the snapshot
            # only with the replacement job that supplied its queue counters.
            corrected = report['results'][number - 1].get('corrected_job_id')
            if corrected and job != corrected:
                fields['predecessor'] = True
            else:
                counts[number - 1][event] += 1
            timeline.append(dict(ms=round((when-start).total_seconds()*1000), job=number, event=event, **fields))
        claims = []
        if db.execute("SELECT 1 FROM sqlite_master WHERE name='materialization_claims'").fetchone():
            # Only the first and last write survive, not the phases between them.
            for job, phase, created, updated in db.execute(f"""
                    SELECT b.job_id, m.phase, m.created_at, m.updated_at FROM materialization_claims m
                    JOIN browser_candidates b ON b.id = m.candidate_id
                    WHERE b.job_id IN ({marks}) ORDER BY m.created_at""", tuple(index)):
                begin, until = (round((stamp(t)-start).total_seconds()*1000) for t in (created, updated))
                claims.append(dict(job=index[job], ms=begin, until_ms=until,
                                   phase=phase if phase in CLAIM_PHASES else 'unknown'))
    if len(seen) != len(index):
        raise ValueError(f'events missing for {len(index)-len(seen)} jobs; check database and retention')
    # A result freezes at observation, but siblings can keep the run open.
    # Keep both scopes visible instead of silently overwriting the result.
    differences = []
    for i, (row, count) in enumerate(zip(report['results'], counts), 1):
        if not row.get('job_id'):
            continue
        if row.get('outcome') == 'timed_out' and not row.get('final_state') and not row.get('late_completion'):
            # An interrupted or unreadable poll did not observe the queue.
            continue
        snapshot = row.get('browser_queue') or {}
        for event, key in [('driving', 'driving_accepts'), ('queued', 'queued_accepts'),
                           ('auth_pending', 'auth_pending'), ('permission_yield', 'permission_yields')]:
            value = snapshot.get(key)
            if type(value) is int and value != count[event]:
                differences.append(dict(job=i, event=event, snapshot=value, run=count[event]))
    end_ms = round((end-start).total_seconds()*1000)
    return dict(schema=1, jobs=len(index), rows=len(counts), rows_without_job_id=unsubmitted,
                events=timeline, snapshot_differences=differences,
                queued_only=queued_only(report, timeline, end_ms), drives=slot_use(timeline),
                claims=claims, paced_opens=paced_opens(timeline, claims),
                run_queued_only=[i for i, c in enumerate(counts, 1) if c['queued'] and not c['driving']],
                repeated_auth=[i for i, c in enumerate(counts, 1) if c['auth_pending'] > 1])


def show_job(result, number):
    if not 1 <= number <= result['rows']:
        raise ValueError('job number outside this report')
    if number in result['rows_without_job_id']:
        raise ValueError('no job ID for this row; check the submission journal before retrying')
    previous = 0
    print(' elapsed ms     gap ms  event')
    for event in result['events']:
        if event['job'] != number:
            continue
        at = event['ms']
        fields = ' '.join(f'{k}={v}' for k, v in event.items() if k not in ('ms', 'job', 'event'))
        print(f"{at:11} {at-previous:10}  {event['event']} {fields}".rstrip())
        previous = at


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('report', type=Path, nargs='?')
    parser.add_argument('database', type=Path)
    parser.add_argument('--job', type=int, help='show one report row as a timeline, numbered from 1')
    parser.add_argument('--recent', type=int, help='aggregate the last N jobs without a report or live requests')
    args = parser.parse_args()
    if (args.report is None) == (args.recent is None):
        parser.error('supply either REPORT or --recent N before DATABASE')
    try:
        if args.recent is None:
            result = trace(json.loads(args.report.read_text()), args.database)
            if args.job is not None:
                show_job(result, args.job)
                sys.exit(0)
        else:
            if args.job is not None:
                parser.error('--job needs a report')
            result = recent(args.database, args.recent)
    except (OSError, sqlite3.Error, ValueError, TypeError, KeyError) as exc:
        parser.error(str(exc))
    json.dump(result, sys.stdout, indent=2)
    print()
