#!/usr/bin/env python3
"""Export a relative, job-numbered timeline from a completed cohort's events.

Usage: python3 scripts/cohort-trace.py REPORT.json DATA/papio.db > trace.json
Only local files are read. Event order follows the database, not wall-clock time.
This reconstructs the recorded handoffs, not unobserved DOM or network actions.

model_admission.papers[].attempts[].findings separates failures that look alike.
queue_holds says which queue conditions a later event replaced. In both, evidence
"recorded" means that events state the finding. "unknown" means that they stop
short of it: the name says what is missing. Neither one states a cause.
"""

import argparse
from collections import Counter
from contextlib import closing
from datetime import datetime
import itertools
import json
from pathlib import Path
import re
import sqlite3
import sys


# Never forward arbitrary database strings (including event names and reasons).
EVENTS = set('''handoff_offered handoff_reoffered job_accept auth_pending auth_returned
    authentication_claim_reserved authentication_claim_released challenge_cleared
    error provider_outcome agent_decision_requested agent_decision_completed agent_admission
    agent_gate_refused queue_hold download_started download_complete page_capture viewer_capture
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
    save_failed authority_lost page_binding_failed document_delivery_available
    wrong_work terms_acceptance_required human_auth_required
    native_viewer_download_required adapter_upgraded operator_redrive
    explicit_publisher_retry publisher_first_fallback library_first_fallback
    libkey_fallback oa_handoff_fallback oa_alternative resolver_fallback'''.split())
# Closed names from internal/protocol/protocol.go and internal/acquisitionagent.
ROUTES = set('adapter_selected service_selected service_no_entitlement generic_selected'.split())
ADMISSION = ROUTES | set('''loop_started no_observation no_controls permission_missing
    permission_unknown control_blocked adapter_suspended provider_block challenge
    redirect_loop load_failure lane_wait epoch_refused v2_feature_missing
    backend_feature_missing drive_features_missing access_mode_not_delegated
    drive_unavailable tab_unavailable job_state_ineligible attempt_terminal
    download_pending expected_doi_missing native_adoption_unavailable
    attempt_consumed budget_exhausted backend_unavailable'''.split())
GATES = set('''credentials_required challenge_required consent_required payment_required
    human_action_required permission_missing budget_exhausted backend_unavailable
    model_blocked navigation_failed download_timeout save_failed authority_lost
    page_binding_failed'''.split())
# protocol.IsQueueHoldReason. Kept out of REASONS: only a queue hold uses these.
QUEUE_HOLDS = set('''drive_slot provider_lease challenge_cooldown permission control
    engagement offer_missing session_evidence session_gate sign_in presence
    effect_lane pause'''.split())
REASONS |= ADMISSION | GATES
BLOCKING_ERRORS = {'challenge_blocked', 'provider_permission_missing', 'provider_permission_lost'}
MODEL_FIELDS = dict(
    kind=set('click type select open goto save_pdf scroll wait back done blocked'.split()),
    blocker=set('no_access sign_in challenge payment terms not_found other'.split()),
    refusal=set('invalid_decision not_v1_action source_unavailable private_address'.split()))
# agentPageFacts in internal/browser records any plain media type. Name only common ones here.
MEDIA_TYPES = set('''application/pdf text/html application/xhtml+xml text/plain text/xml
    application/xml application/json application/octet-stream'''.split())
PAGE_COUNTS = 'controls links_pdf file_controls text_lines'.split()
# protocol.ViewerCapturePayload: how papio saves the response of a signed PDF viewer.
VIEWER_MECHANISMS = {'stream_capture', 'download_rule'}
# What a model action asks for. A scroll or a wait need not change the page.
# An open follows a link or downloads its file, so it is not always a navigation.
ACTION_GROUPS = dict(click='control', type='control', select='control',
                     open='open', goto='navigation', back='navigation', save_pdf='save')
# Browser reports that end the silence of a drive. A page capture does not.
ACTIVITY = set('''error auth_pending auth_returned challenge_cleared provider_outcome agent_admission
    agent_gate_refused agent_decision_requested download_started download_complete viewer_capture
    provider_drive_epoch_started provider_drive_epoch_result institutional_effect_result'''.split())
REPORT_LABELS = (set('''decision request_stale request_unavailable request_exhausted request_unknown
    request_without_result provider_permission_missing provider_permission_lost permission_yielded
    queued_only offer_without_ack drive_without_decision download_without_decision no_offer
    worker:unknown gate:unknown'''.split()) |
    {'worker:' + name for name in ADMISSION} | {'gate:' + name for name in GATES})
# What the evidence shows for a drive, an attempt or a paper, furthest first.
MODEL_STAGES = '''model_decided model_no_decision deterministic_download download_unattributed
    gated route_no_download unknown no_drive no_browser'''.split()
# These end a drive, or hand its slot to a sign-in. A drive-epoch result does not.
DRIVE_ENDS = set('''provider_outcome download_complete auth_pending error ready imported
    needs_review cancelled failed unavailable'''.split())
FINISHED = {'ready', 'imported', 'needs_review', 'cancelled', 'failed', 'unavailable'}
CLAIM_PHASES = set('claimed bound route_issued navigated settled abandoned'.split())
REVIEW_REASONS = set('foreign_doi ambiguous_doi title_mismatch no_text low_text identity_uncertain'.split())
# HANDOFF_DRIVE_TIMEOUT_MS in extension/src/background.ts, plus timer and wake delay.
DRIVE_TIMEOUT_MS = (175_000, 200_000)


# SignalKind in internal/livecohort/stoprule.go.
STOP_REASONS = frozenset(('browser_refused', 'http_429', 'challenge_open', 'signals_unreadable'))


def stamp(value):
    """Return integer nanoseconds. Let datetime parse only the whole seconds and zone."""
    nanos = 0
    if '.' in value:
        whole, fraction, zone = re.split(r'\.([0-9]+)', value)
        if len(fraction) > 9:
            raise ValueError('invalid timestamp fraction')
        nanos = int(fraction.ljust(9, '0'))
        value = whole + zone
    seconds = int(datetime.fromisoformat(value.replace('Z', '+00:00')).timestamp())
    return seconds * 1_000_000_000 + nanos


def milliseconds(nanos):
    return round(nanos / 1_000_000)


def closed(detail, **allowed):
    """Keep only known names. A new peer's value never reaches the output."""
    return {key: detail[key] for key, names in allowed.items()
            if isinstance(detail.get(key), str) and detail[key] in names}


def classify(kind, detail):
    if kind == 'job.transition':
        state = detail.get('to')
        if state in ('ready', 'imported', 'needs_review', 'awaiting_human', 'retry_wait',
                     'cancelled', 'failed', 'unavailable'):
            return state, {}
        return None
    if kind == 'job.retry_requested':
        return 'retry_requested', closed(detail, reason=REASONS)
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
    if event == 'queue_hold':
        # What the browser reported at that moment, not why the paper stopped.
        return event, {'reason': closed(detail, reason=QUEUE_HOLDS).get('reason', 'unknown')}
    if event == 'download_complete' and 'download_id' not in detail:
        return 'adoption_event', {}
    if event == 'viewer_capture':
        return event, closed(detail, mechanism=VIEWER_MECHANISMS)
    fields = {k: detail[k] for k in ('requires_auth', 'bound', 'effect_in_flight', 'backend_available')
              if isinstance(detail.get(k), bool)}
    fields.update(closed(detail, code=REASONS, reason=REASONS, outcome=REASONS, gate=REASONS))
    if event in ('agent_decision_completed', 'agent_gate_refused'):
        fields.update(closed(detail, **MODEL_FIELDS))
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


def queue_holds(records, end_ms):
    """Follow each queue condition until a later event replaced it.

    A hold that nothing replaced is only the last report. The events do not say
    whether that condition still applied when the job or the run ended.
    """
    holds = []
    for (number, predecessor), events in sorted(records.items()):
        current = None
        for ms, kind, detail in events:
            if kind == 'browser.queue_hold':
                by = 'queue_hold'
            elif kind == 'browser.handoff_offered':
                by = 'new_offer'
            elif kind == 'job.retry_requested':
                by = 'retry_requested'
            elif kind == 'browser.job_accept' and classify(kind, detail)[0] == 'driving':
                by = 'driving'
            elif kind in ('browser.auth_pending', 'browser.auth_returned'):
                # Either sign-in event takes the job out of the daemon's queue.
                by = kind.removeprefix('browser.')
            elif kind == 'job.transition' and detail.get('to') != 'awaiting_human':
                by = 'cancelled' if detail.get('to') == 'cancelled' else 'job_moved'
            else:
                continue
            if current is not None:
                current['until_ms'] = ms
                if by == 'cancelled':
                    current['status'] = 'open_at_cancel'
                else:
                    current.update(status='superseded', evidence='recorded', by=by)
                current = None
            if by == 'queue_hold':
                current = dict(job=number, ms=ms, reason=classify(kind, detail)[1]['reason'],
                               status='open_at_run_end', evidence='unknown', until_ms=end_ms)
                if predecessor:
                    current['predecessor'] = True
                holds.append(current)
    return holds


def columns(db, table):
    return {row[1] for row in db.execute(f'PRAGMA table_info({table})')}


def presence_losses(db, report, timeline, holds, start, windows):
    """A last report of presence says nothing about whether a drive was safe."""
    driven = {(e['job'], e.get('predecessor')) for e in timeline if e['event'] == 'driving'}
    stalled = {}
    for hold in holds:
        number, previous = hold['job'], hold.get('predecessor')
        if (hold['reason'] != 'presence' or hold['status'] == 'superseded' or
                (number, previous) in driven):
            continue
        row = report['results'][number - 1]
        job = row['job_id'] if previous else row.get('corrected_job_id') or row['job_id']
        began, stopped, _ = windows[job]
        stalled[job] = dict(hold, duration_ms=milliseconds(stopped - began), profile_link='unknown')

    if not stalled:
        return []
    profile = {'institution_profile_id', 'institution_profile_revision'}
    probes = profile | {'browser_holder_generation', 'daemon_received_at', 'source', 'verdict'}
    candidates = columns(db, 'browser_candidates')
    if (not profile <= candidates or 'browser_holder_generation' not in columns(db, 'materialization_claims')
            or not probes <= columns(db, 'profile_evidence')):
        return list(stalled.values())

    attempt = 'b.job_attempt_revision' if 'job_attempt_revision' in candidates else 'NULL'
    for job, hold in stalled.items():
        began, stopped, revision = windows[job]
        # Do not borrow a sibling's holder or assume the latest claim owned
        # this wait. Only a single profile/holder across the hold start counts.
        links = set()
        for pid, version, generation, created, updated, owner in db.execute(f"""
                SELECT b.institution_profile_id, b.institution_profile_revision, m.browser_holder_generation,
                       m.created_at, m.updated_at, {attempt}
                FROM browser_candidates b JOIN materialization_claims m ON m.candidate_id=b.id
                WHERE b.job_id=?""", (job,)):
            if owner in (revision, None) and stamp(created) <= began <= stamp(updated):
                links.add((pid, version, generation))
        if len(links) != 1:
            continue
        link, = links
        if not link[0] or None in link:
            continue
        hold.update(profile_link='recorded', warm_verified_ms=[], signed_out_ms=[])
        for verdict, received in db.execute("""
                SELECT verdict, daemon_received_at FROM profile_evidence
                WHERE institution_profile_id=? AND institution_profile_revision=? AND browser_holder_generation=?
                  AND source='probe' AND verdict IN ('warm_verified','signed_out')
                ORDER BY daemon_received_at""", link):
            when = stamp(received)
            if began < when <= stopped:
                hold[verdict + '_ms'].append(milliseconds(when - start))
    return list(stalled.values())


def identity_reviews(db, report, index, start, end):
    """Keep the last verify_identity action per job, including cleanup cancellations."""
    reviews = {}
    for number, row in enumerate(report['results'], 1):
        # A corrected row combines both jobs' actions. Only action rows identify the owner.
        if row.get('corrected_job_id'):
            continue
        job = row.get('job_id')
        stop = row.get('stop_detail')
        if job and isinstance(stop, str) and 'verify_identity' in stop.split('+'):
            reviews[job] = dict(job=number, reason='unknown', status='unknown', duration_ms=None)

    actions = columns(db, 'human_actions')
    if index and {'job_id', 'kind', 'status', 'created_at'} <= actions:
        evidence = 'review_evidence' if 'review_evidence' in actions else 'NULL'
        resolved_at = 'resolved_at' if 'resolved_at' in actions else 'NULL'
        marks = ','.join('?' for _ in index)
        for job, status, created, resolved, raw in db.execute(f"""
                SELECT job_id, status, created_at, {resolved_at}, {evidence} FROM human_actions
                WHERE kind='verify_identity' AND job_id IN ({marks}) ORDER BY created_at, rowid""", tuple(index)):
            began = stamp(created)
            if not start <= began <= end:
                continue
            try:
                detail = json.loads(raw) if raw else {}
            except json.JSONDecodeError:
                detail = {}
            reason = closed(detail, reason=REVIEW_REASONS) if isinstance(detail, dict) else {}
            until = stamp(resolved) if resolved else None
            if status == 'open' or (until is not None and until > end):
                status, until = 'open_at_run_end', end
            elif status not in ('cancelled', 'resolved', 'expired'):
                status = 'unknown'
            number = index[job]
            review = dict(job=number, reason=reason.get('reason', 'unknown'), status=status,
                          ms=milliseconds(began - start),
                          duration_ms=milliseconds(until - began) if until is not None else None)
            row = report['results'][number - 1]
            if row.get('corrected_job_id') and job == row['job_id']:
                review['predecessor'] = True
            reviews[job] = review

    # Each retained row is a candidate, not necessarily different bytes.
    # Revalidation of one candidate overwrites that row.
    available = {'job_id', 'outcome', 'sha256', 'recorded_at'} <= columns(db, 'validation_reports')
    for job, review in reviews.items():
        review['validations'] = None
        if available:
            digests = Counter(sha for sha, recorded in db.execute("""
                SELECT sha256, recorded_at FROM validation_reports WHERE job_id=?
                  AND outcome IN ('identity_review','conclusive_doi_mismatch')""", (job,))
                if start <= stamp(recorded) <= end)
            total = sum(digests.values())
            missing = digests.pop('', 0) + digests.pop(None, 0)
            review['validations'] = dict(reports=total, distinct_digests=len(digests),
                                         duplicates=total - missing - len(digests), missing_digests=missing)
    return [reviews[job] for job in index if job in reviews]


def page_facts(page):
    """Keep only counts, flags and known names. An older event has no page."""
    if not isinstance(page, dict):
        return None
    facts = {}
    if 'content_type' in page:
        facts['content_type'] = closed(page, content_type=MEDIA_TYPES).get('content_type', 'unknown')
    status = page.get('http_status')
    if type(status) is int and 100 <= status <= 599:
        facts['http_status'] = status
    facts.update((k, page[k]) for k in PAGE_COUNTS if type(page.get(k)) is int and page[k] >= 0)
    if isinstance(page.get('pdf_path'), bool):
        facts['pdf_path'] = page['pdf_path']
    return facts or None


def stop_kind(page):
    """Say what the page offered when the model stopped, not why it stopped."""
    if page is None:
        return 'unknown'
    if page.get('content_type') == 'application/pdf' or page.get('pdf_path'):
        return 'pdf_shown'
    if page.get('file_controls'):
        return 'file_control_present'
    if 'controls' not in page or 'file_controls' not in page:
        return 'unknown'
    return 'controls_only' if page['controls'] else 'empty'


def model_stops(records):
    """List each stop that the model asked for, with the page of its last decision."""
    stops = []
    for (number, predecessor), events in records.items():
        for attempt in collect_attempts(events):
            for stop in attempt.stops:
                stops.append(dict(job=number, **stop, kind=stop_kind(stop['page']),
                                  **(dict(predecessor=True) if predecessor else {})))
    return sorted(stops, key=lambda s: (s['job'], s['ms']))


def paced_opens(timeline, claims):
    """Show the browser claims that were open at some point before each paced open."""
    opens = [e for e in timeline if e['event'] == 'paced_open']
    return [dict(job=after['job'], ms=after['ms'], gap_ms=after['ms'] - before['ms'],
                 claims=[dict(job=c['job'], until_open_ms=after['ms'] - c['until_ms']) for c in claims
                         if c['ms'] < after['ms'] and before['ms'] < c['until_ms'] <= after['ms']])
            for before, after in zip(opens, opens[1:])]


class Attempt:
    """The evidence between two retries of one job, split at each driving accept."""

    def __init__(self, ms):
        self.ms, self.end, self.end_ms, self.retry = ms, None, None, None
        self.offers, self.accepts, self.unclear = [], [], set()
        self.backend_missing = False
        # The page of each model decision, and each stop that the model asked for.
        self.pages, self.stops = [], []
        self.reasons_for_offer = set()
        # Evidence before the first driving accept has no drive to belong to.
        self.parts = [self.part(ms, False)]

    def part(self, ms, drive):
        # A sign-in return renews the drive, so its silence starts again there.
        return dict(ms=ms, silent_from=ms, drive=drive, reasons=[], requests=[], gates=[], quiet=True,
                    earlier_reasons=drive and bool(self.reasons_for_offer))


def part_stage(part):
    """Return the furthest stage this evidence shows, why, and when. No evidence gives None."""
    names = [r['reason'] for r in part['reasons']]
    decided = next((r for r in part['requests'] if r.get('outcome') == 'decision'), None)
    if decided:
        return 'model_decided', decided.get('kind', 'decision'), decided['result_ms']
    if part['requests']:
        last = part['requests'][-1]
        return 'model_no_decision', last.get('outcome', 'request_without_result'), part['requests'][0]['ms']
    if 'loop_started' in names:
        why = part['gates'][0]['gate'] if part['gates'] else 'loop_without_request'
        return 'model_no_decision', why, part['reasons'][names.index('loop_started')]['ms']
    routes = [name for name in names if name in ROUTES]
    if part.get('download') == 'complete':
        stage = 'deterministic_download' if routes else 'download_unattributed'
        return stage, routes[-1] if routes else 'no_route_recorded', part['download_ms']
    if names and names[-1] in ROUTES:
        return 'route_no_download', '>'.join(names), part['reasons'][-1]['ms']
    if names:
        return 'gated', '>'.join(names), part['reasons'][-1]['ms']
    if part['gates']:
        return 'gated', part['gates'][0]['gate'], part['gates'][0]['ms']
    if part['drive']:
        return 'unknown', 'reason_recorded_once' if part['earlier_reasons'] else 'no_evidence', part['ms']
    return None


def part_findings(part, until_ms, may_be_silent):
    """Name what one drive's events show, and what they leave open.

    A decision is not proof that the browser ran it. `*_page_unchanged` says
    that the next observation was the same document with the same content. A
    changed page proves neither a navigation nor an effect of the action, so
    it stays on the request as `next_observation` and is not a finding.
    """
    if part.get('download') == 'complete':
        return []
    found = []

    def add(ms, name, evidence, **more):
        found.append(dict(ms=ms, finding=name, evidence=evidence, **more))

    groups, save = {}, None
    for request in part['requests']:
        if 'refusal' in request:
            # papio refused the model's answer. No publisher refused anything.
            add(request['result_ms'], 'answer_refused', 'recorded', refusal=request['refusal'])
        if request.get('outcome') != 'decision':
            continue
        kind = request.get('kind')
        if kind in ('save_pdf', 'done'):
            save = request['result_ms']
        after = request.get('next_observation', 'unknown')
        if kind in ACTION_GROUPS and after != 'changed':
            groups.setdefault((ACTION_GROUPS[kind], after), []).append(request['result_ms'])
    for (group, after), times in groups.items():
        add(times[0], f'{group}_page_{after}', 'unknown' if after == 'unknown' else 'recorded', count=len(times))

    model_refusal = False
    for gate in part['gates']:
        if gate['gate'] != 'model_blocked':
            continue
        blocker = gate.get('blocker', 'unknown')
        if blocker == 'no_access':
            model_refusal = True
            add(gate['ms'], 'access_refused_model', 'recorded')
        elif blocker in ('other', 'unknown'):
            add(gate['ms'], 'blocker_' + blocker, 'unknown',
                **{k: gate[k] for k in ('previous_action', 'previous_page') if k in gate})
        else:
            add(gate['ms'], 'blocker_named', 'recorded', blocker=blocker)

    outcome = part.get('outcome')
    if outcome == 'no_entitlement':
        # The browser repeats the model's no_access as this same outcome.
        if not model_refusal:
            add(part['outcome_ms'], 'access_refused_browser', 'recorded')
    elif outcome == 'native_viewer_download_required':
        add(part['outcome_ms'], 'viewer_download_required', 'recorded')
    elif outcome:
        # ui_changed, for example, does not say that access was refused.
        add(part['outcome_ms'], 'other_outcome', 'unknown' if outcome == 'unknown' else 'recorded', outcome=outcome)

    if part.get('download') == 'started':
        add(part['started_ms'], 'download_without_completion', 'unknown')
    elif 'viewer_capture' in part:
        add(part['viewer_ms'], 'viewer_capture_without_download', 'unknown', mechanism=part['viewer_capture'])
    elif save is not None and outcome != 'native_viewer_download_required':
        add(save, 'download_or_viewer_unknown', 'unknown')

    if (part['drive'] and part['quiet'] and may_be_silent and
            not (part['requests'] or part['gates'] or outcome or part.get('download'))):
        # A repeated worker reason is not recorded, so this can be a false silence.
        repeated = dict(reason_may_repeat=True) if part['earlier_reasons'] else {}
        captured = part.get('captured_ms')
        add(part['silent_from'] if captured is None else captured,
            'silent_without_capture' if captured is None else 'silent_after_capture', 'unknown',
            until_ms=until_ms, **repeated)
    return sorted(found, key=lambda f: f['ms'])


def collect_attempts(records):
    """Assign each model event to the attempt that owns it, not to the newest one.

    A gate, a worker reason or a decision can arrive after the daemon retried
    the job. The drive tuple and the request ID name the attempt they describe.
    """
    attempts, owners, requests = [], {}, {}
    # By permit: the newest request and its revision. By request: the one before it.
    newest, before = {}, {}
    for ms, kind, detail in records:
        if not attempts:
            attempts.append(Attempt(ms))
        current = attempts[-1]
        event = kind.removeprefix('browser.')
        key = (detail.get('drive_attempt_id'), detail.get('ordinal'))
        if event in ACTIVITY:
            owners.get(key, current).parts[-1]['quiet'] = False
        if kind == 'job.retry_requested':
            current.end, current.end_ms = 'retry', ms
            current.retry = closed(detail, reason=REASONS).get('reason', 'unknown')
            attempts.append(Attempt(ms))
        elif kind == 'job.transition':
            state = detail.get('to')
            # Cleanup cancels a job that already reached review.
            if state in FINISHED and (state != 'cancelled' or current.end is None):
                current.end, current.end_ms = state, ms
        elif event == 'provider_drive_epoch_offered':
            owners[key] = current
            # The daemon records a worker reason once for each offer.
            current.reasons_for_offer = set()
        elif event == 'handoff_offered':
            current.offers.append(ms)
        elif event == 'job_accept':
            name, _ = classify(kind, detail)
            current.accepts.append((ms, name))
            if name == 'driving':
                current.parts.append(current.part(ms, True))
        elif event == 'agent_decision_requested':
            request = dict(ms=ms)
            if type(detail.get('decision_number')) is int:
                request['number'] = detail['decision_number']
            permit, revision = detail.get('permit_id'), detail.get('observation_revision')
            if isinstance(permit, str):
                previous, seen = newest.get(permit, (None, None))
                if previous is not None:
                    before[detail.get('request_id')] = previous
                    if isinstance(seen, str) and isinstance(revision, str):
                        # The revision covers the document, its address and its content.
                        previous['next_observation'] = 'unchanged' if seen == revision else 'changed'
                newest[permit] = request, revision
            current.parts[-1]['requests'].append(request)
            requests[detail.get('request_id')] = (request, current)
        elif event == 'agent_decision_completed':
            request, owner = requests.get(detail.get('request_id'), (None, current))
            if request is None:
                current.unclear.add('result_without_request')
                request = dict(ms=ms)
                current.parts[-1]['requests'].append(request)
            elif owner is not current:
                owner.unclear.add('event_after_retry')
            outcome = detail.get('outcome')
            request.update(result_ms=ms, outcome=outcome if outcome in (
                'decision', 'stale', 'unavailable', 'exhausted') else 'unknown', **closed(detail, **MODEL_FIELDS))
            if outcome == 'decision':
                owner.pages.append(page_facts(detail.get('page')))
        elif event in ('agent_admission', 'agent_gate_refused'):
            owner = owners.get(key)
            if owner is None:
                owner = current
                current.unclear.add('unmatched_drive')
            elif owner is not current:
                owner.unclear.add('event_after_retry')
            part = owner.parts[-1]
            if event == 'agent_admission':
                reason = closed(detail, reason=ADMISSION).get('reason', 'unknown')
                part['reasons'].append(dict(ms=ms, reason=reason))
                owner.reasons_for_offer.add(reason)
                if detail.get('backend_available') is False:
                    owner.backend_missing = True
            else:
                reason = closed(detail, gate=GATES).get('gate', 'unknown')
                gate = dict(ms=ms, gate=reason, **closed(detail, blocker=MODEL_FIELDS['blocker']))
                if reason == 'model_blocked':
                    owner.stops.append(dict(ms=ms, blocker=gate.get('blocker', 'unknown'),
                                            decisions=len(owner.pages),
                                            page=owner.pages[-1] if owner.pages else None))
                previous = before.get(detail.get('request_id'))
                if gate.get('blocker') == 'other' and previous is not None:
                    gate.update(previous_action=previous.get('kind', 'unknown'),
                                previous_page=previous.get('next_observation', 'unknown'))
                if part.get('download') == 'complete':
                    # Bytes already landed, so this gate did not stop the paper.
                    gate['after_download'] = True
                part['gates'].append(gate)
            if reason == 'unknown':
                owner.unclear.add('unknown_name')
        else:
            part = current.parts[-1]
            if event == 'error' and detail.get('code') in BLOCKING_ERRORS:
                part['reasons'].append(dict(ms=ms, reason=detail['code']))
            elif event == 'page_capture':
                part.update(captured_ms=ms, quiet=True)
            elif event == 'viewer_capture':
                part.update(viewer_ms=ms, viewer_capture=closed(
                    detail, mechanism=VIEWER_MECHANISMS).get('mechanism', 'unknown'))
            elif event == 'download_started':
                part.setdefault('download', 'started')
                part.setdefault('started_ms', ms)
            elif event == 'download_complete' and detail.get('download_id') is not None:
                if part.get('download') != 'complete':
                    part.update(download='complete', download_ms=ms)
            elif event in ('auth_pending', 'auth_returned'):
                part['sign_in'] = 'returned' if event == 'auth_returned' else 'pending'
                if event == 'auth_returned':
                    # A capture from before the return says nothing about the renewed drive.
                    part.update(silent_from=ms, captured_ms=None, quiet=True)
            elif event == 'provider_outcome':
                part.update(outcome=closed(detail, outcome=REASONS).get('outcome', 'unknown'), outcome_ms=ms)
    return attempts


def describe_attempt(attempt, end_ms):
    drives, stages = [], []
    driven = any(part['drive'] for part in attempt.parts)
    for part in attempt.parts:
        stage = part_stage(part)
        if stage is None or (stage[0] == 'gated' and driven and not part['drive']):
            continue
        drive = dict(ms=part['ms'], stage=stage[0], why=stage[1])
        if not part['drive']:
            attempt.unclear.add('evidence_without_drive')
            drive['driving_accept'] = False
        drive.update((k, part[k]) for k in ('reasons', 'requests', 'gates', 'viewer_capture', 'download',
                                            'sign_in', 'outcome') if part.get(k))
        stages.append(stage)
        drives.append(drive)
    last, stopped = attempt.parts[-1], end_ms if attempt.end_ms is None else attempt.end_ms
    if (last['drive'] and attempt.end in (None, 'cancelled') and
            stopped - last['silent_from'] < DRIVE_TIMEOUT_MS[0] and
            not (last['gates'] or last.get('outcome') or last.get('download') == 'complete')):
        # The run ended before this drive could finish or time out.
        attempt.unclear.add('cut_off')
    findings = []
    for part, following in itertools.zip_longest(attempt.parts, attempt.parts[1:]):
        until = stopped if following is None else following['ms']
        # A drive is not silent if the job settled, or if a retry, another
        # accept or the run end came before the drive had time to report.
        may_be_silent = until - part['silent_from'] >= DRIVE_TIMEOUT_MS[0] and (
            following is not None or attempt.end in (None, 'retry', 'cancelled'))
        findings += part_findings(part, until, may_be_silent)
    if stages:
        stage = min(stages, key=lambda s: MODEL_STAGES.index(s[0]))
    elif not attempt.offers and not attempt.accepts and attempt.end in FINISHED - {'cancelled'}:
        stage = ('no_browser', attempt.end, attempt.end_ms)
    elif attempt.accepts:
        stage = ('no_drive', attempt.accepts[-1][1], attempt.accepts[0][0])
    elif attempt.offers:
        stage = ('no_drive', 'offer_without_ack', attempt.offers[0])
    else:
        stage = ('no_drive', 'no_offer', attempt.ms)
    result = dict(ms=attempt.ms, end=attempt.end or 'run_end', end_ms=stopped,
                  stage=stage[0], why=stage[1], stage_ms=stage[2])
    if attempt.retry:
        result['retry_reason'] = attempt.retry
    if attempt.offers:
        result['first_offer_ms'] = attempt.offers[0]
    if attempt.backend_missing:
        result['backend_available'] = False
    if attempt.unclear:
        result['unclear'] = sorted(attempt.unclear)
    if drives:
        result['drives'] = drives
    if findings:
        result['findings'] = findings
    return result


def model_admission(report, records, end_ms):
    """Say how far each paper got toward a model decision, and in which attempt.

    The report labels only the attempt that was current at its snapshot. A
    retry therefore hides a decision that an earlier attempt received.
    """
    papers = []
    for number, row in enumerate(report['results'], 1):
        attempts = []
        for predecessor in (True, False):
            for i, attempt in enumerate(collect_attempts(records.get((number, predecessor), [])), 1):
                attempts.append(dict(attempt=i, **(dict(predecessor=True) if predecessor else {}),
                                     **describe_attempt(attempt, end_ms)))
        if not attempts:
            continue
        # The snapshot froze at the job's elapsed time, in whole seconds.
        elapsed = row.get('elapsed_seconds')
        frozen = elapsed * 1000 + 999 if type(elapsed) is int else end_ms
        shown = max((a['attempt'] for a in attempts if not a.get('predecessor') and a['ms'] <= frozen), default=1)

        def when(attempt):
            if attempt.get('predecessor'):
                return 'predecessor'
            if attempt['stage_ms'] > frozen:
                return 'after_report'
            return 'report_attempt' if attempt['attempt'] == shown else 'earlier_attempt'

        # Prefer the attempt in the report when another one got equally far.
        best = min(attempts, key=lambda a: (MODEL_STAGES.index(a['stage']), when(a) != 'report_attempt'))
        paper = dict(job=number, stage=best['stage'], why=best['why'], when=when(best), report_attempt=shown)
        label = row.get('model_admission')
        if label:
            paper['report_label'] = label if label in REPORT_LABELS else 'unknown'
        papers.append(dict(paper, attempts=attempts))
    stages, reasons, gates, unclear, findings = {}, Counter(), Counter(), Counter(), {}
    for paper in papers:
        stages.setdefault(paper['stage'], []).append(paper['job'])
        for attempt in paper['attempts']:
            reasons[f"{attempt['stage']}:{attempt['why']}"] += 1
            unclear.update(attempt.get('unclear', ()))
            for name in {f['finding'] for f in attempt.get('findings', ())}:
                jobs = findings.setdefault(name, [])
                if paper['job'] not in jobs:
                    jobs.append(paper['job'])
            for drive in attempt.get('drives', ()):
                gates.update(g['gate'] + (':after_download' if g.get('after_download') else '')
                             for g in drive.get('gates', ()))
    return dict(papers=papers, summary=dict(
        jobs_by_stage=stages, attempts=reasons, gates=gates, unclear=unclear,
        jobs_by_finding=dict(sorted(findings.items())),
        decision_hidden_by_report=[p['job'] for p in papers
                                   if p['stage'] == 'model_decided' and p['when'] != 'report_attempt']))


def stop_rule(report):
    """Why the run cancelled papers itself. Null on a report without the rule."""
    rule = report.get('stop_rule')
    if rule is None:
        return None
    numbers = {row.get('key'): i for i, row in enumerate(report['results'], 1)}

    def event(found):
        reason = found.get('reason')
        return dict(reason=reason if reason in STOP_REASONS else 'unknown', job=numbers.get(found.get('key')))
    stopped = rule.get('stopped')
    return dict(stopped=event(stopped) if stopped else None,
                held=[event(found) for found in rule.get('held_publishers') or []],
                withheld=[i for i, row in enumerate(report['results'], 1) if row.get('outcome') == 'withheld'])


def trace(report, database):
    start, end = stamp(report['started_at']), stamp(report['finished_at'])
    if end < start:
        raise ValueError('negative run duration')
    if '.' not in report['finished_at']:
        # Report boundaries have whole-second precision. Include the final second.
        end += 999_999_999
    index = {}
    unsubmitted = []
    for number, row in enumerate(report['results'], 1):
        job = row.get('job_id')
        corrected = row.get('corrected_job_id')
        before_submit = (row.get('outcome') == 'timed_out' and
                         row.get('stop_detail') == 'run cancelled before this work was submitted')
        if not job and not corrected and (before_submit or row.get('outcome') in (
                'submit_failed', 'submit_ambiguous', 'cancelled', 'withheld')):
            unsubmitted.append(number)
            continue
        for identifier in (job, corrected) if corrected else (job,):
            if not isinstance(identifier, str) or not identifier or identifier in index:
                raise ValueError(f'missing or duplicate job ID at row {number}')
            index[identifier] = number
    if not index and not unsubmitted:
        raise ValueError('no result rows to trace')
    end_ms = milliseconds(end - start)
    counts = [Counter() for _ in report['results']]
    seen = set()
    timeline = []
    records = {}
    # Keep store precision for joins: two events in one displayed millisecond
    # can fall on opposite sides of a hold. Retries may predate the run.
    retries, windows = Counter(), {}
    marks = ','.join('?' for _ in index)
    sql = f'SELECT job_id, at, kind, detail_json FROM events WHERE job_id IN ({marks}) ORDER BY seq'
    with closing(sqlite3.connect(database.resolve().as_uri() + '?mode=ro', uri=True)) as db:
        for job, at, kind, payload in db.execute(sql, tuple(index)):
            if kind == 'job.retry_requested':
                retries[job] += 1
            when = stamp(at)
            if when < start or when > end:
                continue
            seen.add(job)
            if kind == 'job.created':
                # Legacy creation details contain Go escapes, not JSON.
                continue
            detail = json.loads(payload) if payload else {}
            if not isinstance(detail, dict):
                raise ValueError('expected an object for event details')
            number = index[job]
            ms = milliseconds(when - start)
            # Keep the predecessor in the timeline, but compare the snapshot
            # only with the replacement job that supplied its queue counters.
            corrected = report['results'][number - 1].get('corrected_job_id')
            predecessor = bool(corrected) and job != corrected
            records.setdefault((number, predecessor), []).append((ms, kind, detail))
            entry = classify(kind, detail)
            if not entry:
                continue
            event, fields = entry
            if event == 'queue_hold' and fields['reason'] == 'presence':
                windows[job] = (when, end, retries[job] + 1)
            elif event == 'cancelled' and job in windows:
                began, _, revision = windows[job]
                windows[job] = (began, when, revision)
            if predecessor:
                fields['predecessor'] = True
            else:
                counts[number - 1][event] += 1
            timeline.append(dict(ms=ms, job=number, event=event, **fields))
        claims = []
        if columns(db, 'materialization_claims') and columns(db, 'browser_candidates'):
            # Only the first and last write survive, not the phases between them.
            for job, phase, created, updated in db.execute(f"""
                    SELECT b.job_id, m.phase, m.created_at, m.updated_at FROM materialization_claims m
                    JOIN browser_candidates b ON b.id = m.candidate_id
                    WHERE b.job_id IN ({marks}) ORDER BY m.created_at""", tuple(index)):
                begin, until = (milliseconds(stamp(t) - start) for t in (created, updated))
                claims.append(dict(job=index[job], ms=begin, until_ms=until,
                                   phase=phase if phase in CLAIM_PHASES else 'unknown'))
        holds = queue_holds(records, end_ms)
        presence = presence_losses(db, report, timeline, holds, start, windows)
        reviews = identity_reviews(db, report, index, start, end)
    stops = model_stops(records)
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
                           ('auth_pending', 'auth_pending'), ('permission_yield', 'permission_yields'),
                           ('queue_hold', 'queue_holds')]:
            value = snapshot.get(key)
            if type(value) is int and value != count[event]:
                differences.append(dict(job=i, event=event, snapshot=value, run=count[event]))
    return dict(schema=1, jobs=len(index), rows=len(counts), rows_without_job_id=unsubmitted,
                stop_rule=stop_rule(report), events=timeline, snapshot_differences=differences,
                queued_only=queued_only(report, timeline, end_ms), queue_holds=holds,
                losses=dict(summary=dict(presence_never_drove=len(presence), verify_identity=len(reviews),
                                         reviews_by_reason=Counter(r['reason'] for r in reviews),
                                         model_stops=len(stops),
                                         stops_by_blocker=Counter(s['blocker'] for s in stops),
                                         stops_by_kind=Counter(s['kind'] for s in stops)),
                            presence_never_drove=presence, verify_identity=reviews, model_stops=stops),
                drives=slot_use(timeline),
                model_admission=model_admission(report, records, end_ms),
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
    for hold in result['queue_holds']:
        if hold['job'] == number:
            by = f" by {hold['by']}" if 'by' in hold else ''
            print(f"hold at {hold['ms']} ms: {hold['reason']}, {hold['status']}{by} at {hold['until_ms']} ms")
    for name in ('presence_never_drove', 'verify_identity', 'model_stops'):
        for case in result['losses'][name]:
            if case['job'] == number:
                print(f"{name}: {json.dumps(case)}")
    for paper in result['model_admission']['papers']:
        if paper['job'] != number:
            continue
        print(f"\nmodel: {paper['stage']} ({paper['why']}), {paper['when']}")
        for attempt in paper['attempts']:
            name = 'predecessor attempt' if attempt.get('predecessor') else 'attempt'
            unclear = ' unclear=' + ','.join(attempt['unclear']) if 'unclear' in attempt else ''
            print(f"  {name} {attempt['attempt']}: {attempt['stage']} ({attempt['why']}) "
                  f"{attempt['ms']}..{attempt['end_ms']} ms, end={attempt['end']}{unclear}")
            for drive in attempt.get('drives', ()):
                print(f"    drive at {drive['ms']} ms: {drive['stage']} ({drive['why']})")
            for finding in attempt.get('findings', ()):
                fields = ''.join(f' {k}={v}' for k, v in finding.items() if k not in ('ms', 'finding', 'evidence'))
                print(f"    finding at {finding['ms']} ms: {finding['finding']} [{finding['evidence']}]{fields}")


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
