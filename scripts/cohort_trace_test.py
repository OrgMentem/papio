"""Exercise timeline ordering, snapshot differences and the data boundary."""

import json
from pathlib import Path
import runpy
import sqlite3
import subprocess
import tempfile
import unittest

module = runpy.run_path(str(Path(__file__).with_name('cohort-trace.py')))
trace = module['trace']


class RequestWindowTest(unittest.TestCase):
    def test_lost_send_invalidates_only_the_affected_window(self):
        requests = runpy.run_path(str(Path(__file__).with_name('cohort-requests.py')))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            marker = root / 'provider-budget.db.send-failures'
            marker.touch()
            db = sqlite3.connect(root / 'provider-budget.db')
            with db:
                db.execute('CREATE TABLE provider_traffic(source, reservations, sent)')
                db.execute("INSERT INTO provider_traffic VALUES ('one', 0, 0)")
            before = requests['snapshot'](root)
            with db:
                db.execute('UPDATE provider_traffic SET reservations=1')
            marker.write_bytes(bytes([1]))
            after = requests['snapshot'](root)
            with self.assertRaisesRegex(ValueError, 'accounting failed'):
                requests['compare'](before, after, {'fresh_verified': 1})
            with db:
                db.execute('UPDATE provider_traffic SET reservations=2, sent=1')
            clean = requests['compare'](after, requests['snapshot'](root), {'fresh_verified': 1})
            self.assertEqual(clean['requests'], 1)
            db.close()
            marker.unlink()
            with self.assertRaises(FileNotFoundError):
                requests['snapshot'](root)

    def test_multiple_identities_and_reset(self):
        requests = runpy.run_path(str(Path(__file__).with_name('cohort-requests.py')))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'provider-budget.db.send-failures').touch()
            db = sqlite3.connect(root / 'provider-budget.db')
            with db:
                db.execute('CREATE TABLE provider_traffic(source, identity, reservations, sent)')
                db.execute("INSERT INTO provider_traffic VALUES ('one', 'private', 23, 22)")
            before = requests['snapshot'](root)
            with db:
                # Refund a pending request from the prior run. Leave another
                # request pending when this run ends. Neither is a send.
                db.execute("UPDATE provider_traffic SET reservations = 22")
                db.execute("INSERT INTO provider_traffic VALUES ('one', 'other', 3, 3), ('two', 'private', 6, 5)")
            db.close()
            after = requests['snapshot'](root)
            result = requests['compare'](before, after, {'fresh_verified': 2})
            self.assertEqual(result['by_source'], {'one': 3, 'two': 5})
            self.assertEqual(result['requests_per_fresh_verified'], 4)
            self.assertNotIn('private', json.dumps(after))
            self.assertIsNone(requests['compare'](before, after, {'fresh_verified': 0})['requests_per_fresh_verified'])
            with self.assertRaisesRegex(ValueError, 'must count sends'):
                requests['compare'](dict(ledger=before['ledger'], totals=before['totals']), after, {'fresh_verified': 2})
            with self.assertRaisesRegex(ValueError, 'decreased'):
                requests['compare'](after, before, {'fresh_verified': 2})
            with self.assertRaisesRegex(ValueError, 'changed'):
                requests['compare'](before, {'ledger': []}, {'fresh_verified': 2})


class BaselineTest(unittest.TestCase):
    def test_dry_run_rejects_reused_or_missing_submissions(self):
        script = Path(__file__).resolve().with_name('live-cohort-check.sh')
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            works = [dict(key=k, expected_class='autonomous_ready', request=dict(title=k)) for k in ('a', 'b')]
            panel = root / 'panel.json'
            panel.write_text(json.dumps(dict(id='test', schema_version='papio-bench-cohort/1', works=works)))
            rows = [dict(key=k, expected_class='autonomous_ready', request_id='request-' + k,
                         job_id='job-' + k, created_by_run=True, auto_import=False) for k in ('a', 'b')]
            baseline = root / 'baseline.json'
            report = dict(cohort_id='test', panel_sha256='a' * 64, resolver='test', authenticated=True,
                          auth_evidence='test', force=False, per_work_budget='30m0s', park_settle='15m0s',
                          poll='2s', rpc_timeout='30s', measured=2, results=rows)

            def preview():
                baseline.write_text(json.dumps(report))
                return subprocess.run(['bash', script, '--authenticated', panel, '--baseline', baseline],
                                      cwd=root, capture_output=True, text=True)

            valid = preview()
            self.assertEqual(valid.returncode, 0, valid.stderr)
            for change in (dict(request_id='request-a'), dict(corrected_job_id='job-a'),
                           dict(request_id=None), dict(job_id=None, created_by_run=False)):
                report['results'] = [rows[0], {**rows[1], **change}]
                self.assertEqual(preview().returncode, 2, change)


class TraceTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.db = Path(folder.name) / 'events.db'
        db = sqlite3.connect(self.db)
        self.addCleanup(db.close)
        db.execute('CREATE TABLE events(seq INTEGER PRIMARY KEY, job_id, at, kind, detail_json)')
        self.report = dict(started_at='2026-01-01T00:00:00Z', finished_at='2026-01-01T00:00:20Z',
                           results=[dict(job_id='private', browser_queue=dict(driving_accepts=0)),
                                    dict(job_id='other')])
        with db:
            for job, second, event, detail in [
                ('other', '01', 'job_accept', {'disposition': 'queued', 'yield_offer_id': 'private'}),
                ('private', '02', 'job_accept', {'disposition': 'queued'}),
                ('private', '02', 'private', {}),
                ('other', '02', 'error', {'code': 'private', 'bound': 'private'}),
                ('other', '03', 'job_accept', {'disposition': 'future'}),
                ('private', '20.5', 'job_accept', {}),
                ('private', '21', 'auth_pending', {}),
            ]:
                db.execute('INSERT INTO events(job_id, at, kind, detail_json) VALUES (?,?,?,?)',
                           (job, '2026-01-01T00:00:' + second + 'Z', 'browser.' + event, json.dumps(detail)))

    def test_partial_visibility_and_redaction(self):
        result = trace(self.report, self.db)
        self.assertNotIn('private', json.dumps(result))
        self.assertEqual([e['event'] for e in result['events']],
                         ['permission_yield', 'queued', 'error', 'unknown_accept', 'driving'])
        self.assertEqual(result['run_queued_only'], [])
        self.assertEqual(result['snapshot_differences'], [dict(job=1, event='driving', snapshot=0, run=1)])
        self.report['finished_at'] = '2026-01-01T00:00:20.100Z'
        self.assertEqual(trace(self.report, self.db)['run_queued_only'], [1])

    def test_legacy_creation_and_explicit_fractional_boundary(self):
        with sqlite3.connect(self.db) as db:
            db.execute("INSERT INTO events(job_id, at, kind, detail_json) VALUES (?,?,?,?)",
                       ('other', '2026-01-01T00:00:00.123456789Z', 'job.created', r'{"title":"\x01"}'))
        db.close()
        self.report['finished_at'] = '2026-01-01T00:00:20.000Z'
        result = trace(self.report, self.db)
        self.assertEqual(result['run_queued_only'], [1])

    def test_interrupted_poll_has_no_snapshot_to_compare(self):
        self.report['results'][0].update(outcome='timed_out', stop_detail='run cancelled before this job settled')
        result = trace(self.report, self.db)
        self.assertEqual(result['snapshot_differences'], [])
        self.assertEqual(result['events'][-1]['event'], 'driving')

    def test_passive_measurement_counts_jobs_separately_from_events(self):
        with sqlite3.connect(self.db) as db:
            for job in ('older', 'latest'):
                db.execute("INSERT INTO events(job_id,kind) VALUES (?, 'job.created')", (job,))
            for state in ('needs_review', 'private', 'needs_review', 'ready', 'imported'):
                db.execute("INSERT INTO events(job_id,kind,detail_json) VALUES ('latest','job.transition',?)",
                           (json.dumps({'to': state}),))
        db.close()
        report = module['recent'](self.db, 1)
        self.assertEqual(report['jobs_with_event'], {'needs_review': 1, 'ready': 1, 'imported': 1})
        self.assertEqual(report['occurrences'], {'needs_review': 2, 'ready': 1, 'imported': 1})

    def test_ambiguous_submission_does_not_renumber_or_claim_a_job(self):
        self.report['results'].insert(0, dict(outcome='submit_ambiguous'))
        result = trace(self.report, self.db)
        self.assertEqual(result['rows_without_job_id'], [1])
        self.assertEqual(result['jobs'], 2)
        self.assertEqual(result['snapshot_differences'][0]['job'], 2)
        self.assertEqual(result['events'][0]['job'], 3)
        with self.assertRaisesRegex(ValueError, 'submission journal'):
            module['show_job'](result, 1)

    def test_cancelled_before_submission_preserves_the_report_rows(self):
        cancelled = dict(outcome='timed_out', stop_detail='run cancelled before this work was submitted')
        self.report['results'].insert(0, cancelled)
        result = trace(self.report, self.db)
        self.assertEqual(result['rows_without_job_id'], [1])
        self.assertEqual(result['events'][0]['job'], 3)
        self.report['results'] = [cancelled, dict(outcome='submit_failed')]
        result = trace(self.report, self.db)
        self.assertEqual(result['rows_without_job_id'], [1, 2])
        self.assertEqual(result['events'], [])
        cancelled['stop_detail'] = 'run cancelled before this job settled'
        with self.assertRaisesRegex(ValueError, 'missing or duplicate'):
            trace(self.report, self.db)

    def test_corrected_work_has_one_number_and_the_replacement_snapshot(self):
        self.report['results'] = [dict(job_id='private', corrected_job_id='other',
                                       browser_queue=dict(driving_accepts=0, permission_yields=1))]
        result = trace(self.report, self.db)
        self.assertEqual(result['snapshot_differences'], [])
        self.assertEqual([(e['job'], e['event'], e.get('predecessor', False)) for e in result['events']],
                         [(1, 'permission_yield', False), (1, 'queued', True), (1, 'error', False),
                          (1, 'unknown_accept', False), (1, 'driving', True)])
        self.assertNotIn('private', json.dumps(result))
        self.report['results'].append(dict(job_id='other'))
        with self.assertRaisesRegex(ValueError, 'duplicate'):
            trace(self.report, self.db)

    def queue_run(self, rows, events):
        """Replace the fixture with one event list: (job, seconds, event, detail)."""
        with sqlite3.connect(self.db) as db:
            db.execute('DELETE FROM events')
            for job, second, event, detail in events:
                kind = event if '.' in event else 'browser.' + event
                db.execute('INSERT INTO events(job_id, at, kind, detail_json) VALUES (?,?,?,?)',
                           (job, f'2026-01-01T00:{second // 60:02}:{second % 60:02}Z', kind, json.dumps(detail)))
        db.close()
        report = dict(started_at='2026-01-01T00:00:00Z', finished_at='2026-01-01T00:10:00Z',
                      results=[dict(job_id=job, elapsed_seconds=elapsed, browser_queue=dict(queued_only=True))
                               for job, elapsed in rows])
        return trace(report, self.db)

    def test_queued_only_separates_earlier_later_and_cleanup_drives(self):
        queued, driving = ('job_accept', dict(disposition='queued')), ('job_accept', {})
        cancelled = ('job.transition', dict(to='cancelled'))
        result = self.queue_run([('never', 500), ('before', 500), ('later', 500), ('cleanup', 500)], [
            ('never', 10, *queued), ('later', 11, *queued), ('cleanup', 12, *queued),
            ('before', 20, *driving), ('before', 60, 'job.retry_requested', {}), ('before', 61, *queued),
            ('later', 501, *driving), ('never', 590, *cancelled), ('before', 590, *cancelled),
            ('later', 590, *cancelled), ('cleanup', 590, *cancelled), ('cleanup', 590, *driving)])
        rows = result['queued_only']
        self.assertEqual([r['kind'] for r in rows],
                         ['never_drove', 'drove_before_snapshot', 'drove_after_snapshot', 'drove_after_cancel'])
        self.assertEqual([r['last_wait_ms'] for r in rows], [580_000, 529_000, 490_000, 578_000])

    def test_queue_holds_keep_order_and_closed_names(self):
        names = '''drive_slot provider_lease challenge_cooldown permission control engagement
            offer_missing session_evidence session_gate sign_in presence effect_lane pause'''.split()
        result = self.queue_run([('a', 500)], [
            ('a', i, 'queue_hold', dict(reason=reason, offer_id='private', bound=True))
            for i, reason in enumerate([*names, 'private', ['private'], None])])
        self.assertEqual(result['events'], [
            dict(ms=i * 1000, job=1, event='queue_hold', reason=reason)
            for i, reason in enumerate(names + ['unknown'] * 3)])
        self.assertNotIn('private', json.dumps(result))

    def test_queue_hold_spans_retries_but_does_not_end_a_drive(self):
        self.queue_run([('a', 500)], [
            ('a', 1, 'queue_hold', dict(reason='drive_slot')), ('a', 2, 'job.retry_requested', {}),
            ('b', 3, 'queue_hold', dict(reason='pause')), ('a', 10, 'job_accept', {}),
            ('a', 11, 'queue_hold', dict(reason='effect_lane'))])
        report = dict(started_at='2026-01-01T00:00:00Z', finished_at='2026-01-01T00:10:00Z',
                      results=[dict(job_id='a', browser_queue=dict(queue_holds=1)),
                               # An older report has no hold counter to compare.
                               dict(job_id='b', browser_queue=dict(queued_accepts=0))])
        result = trace(report, self.db)
        self.assertEqual([(e['job'], e['reason']) for e in result['events'] if e['event'] == 'queue_hold'],
                         [(1, 'drive_slot'), (2, 'pause'), (1, 'effect_lane')])
        self.assertEqual(result['snapshot_differences'], [dict(job=1, event='queue_hold', snapshot=1, run=2)])
        self.assertEqual(result['drives'], [dict(job=1, ms=10_000, queued_peers=0)])

    def test_silent_drive_is_timeout_like_but_an_observed_end_is_not(self):
        result = self.queue_run([('a', 500), ('b', 500), ('c', 500)], [
            ('b', 1, 'job_accept', dict(disposition='queued')), ('a', 10, 'job_accept', {}),
            ('a', 40, 'provider_drive_epoch_result', dict(outcome='cancelled')),
            ('b', 195, 'job_accept', {}), ('b', 197, 'auth_pending', {}), ('b', 200, 'provider_outcome', {}),
            ('c', 380, 'job_accept', {}), ('a', 430, 'job_accept', {})])
        self.assertEqual(result['drives'], [
            dict(job=1, ms=10_000, queued_peers=1, next_drive_ms=185_000, timeout_like=True),
            dict(job=2, ms=195_000, end='provider_outcome', held_ms=5_000, queued_peers=0, next_drive_ms=185_000),
            dict(job=3, ms=380_000, queued_peers=0, next_drive_ms=50_000, timeout_like=False),
            dict(job=1, ms=430_000, queued_peers=0)])

    def test_paced_gap_names_only_claims_that_ended_inside_it(self):
        with sqlite3.connect(self.db) as db:
            db.execute('CREATE TABLE browser_candidates(id, job_id)')
            db.execute('CREATE TABLE materialization_claims(candidate_id, phase, created_at, updated_at)')
            db.execute("INSERT INTO browser_candidates VALUES ('x', 'a'), ('y', 'b')")
            db.execute("""INSERT INTO materialization_claims VALUES
                ('x', 'abandoned', '2026-01-01T00:00:05Z', '2026-01-01T00:03:20Z'),
                ('y', 'secret', '2026-01-01T00:04:05Z', '2026-01-01T00:09:00Z')""")
        db.close()
        result = self.queue_run([('a', 500), ('b', 500)], [
            ('a', 0, 'drive.paced_open', {}), ('b', 240, 'drive.paced_open', {}), ('a', 300, 'drive.paced_open', {})])
        self.assertEqual([c['phase'] for c in result['claims']], ['abandoned', 'unknown'])
        self.assertEqual(result['paced_opens'], [
            dict(job=2, ms=240_000, gap_ms=240_000, claims=[dict(job=1, until_open_ms=40_000)]),
            dict(job=1, ms=300_000, gap_ms=60_000, claims=[])])

    def model_run(self, rows, events):
        """Offer each job once, then trace. Return the papers and the summary."""
        offers = [(job, 1, 'provider_drive_epoch_offered', dict(drive_attempt_id='private-' + job, ordinal=0))
                  for job, _ in rows]
        result = self.queue_run(rows, offers + events)
        self.assertNotIn('private', json.dumps(result))
        return result['model_admission']['papers'], result['model_admission']['summary']

    @staticmethod
    def on(job, **detail):
        return dict(detail, drive_attempt_id='private-' + job, ordinal=0)

    def test_retry_hides_a_decision_but_late_events_keep_their_attempt(self):
        queued = ('job_accept', dict(disposition='queued'))
        papers, summary = self.model_run([('a', 500), ('b', 500), ('c', 100)], [
            ('a', 10, 'job_accept', {}), ('a', 12, 'agent_admission', self.on('a', reason='loop_started')),
            ('a', 13, 'agent_decision_requested', dict(request_id='private-1', decision_number=1)),
            ('a', 20, 'job.retry_requested', dict(reason='oa_handoff_fallback')),
            ('a', 21, 'provider_drive_epoch_offered', dict(drive_attempt_id='private-new', ordinal=0)),
            ('a', 22, *queued),
            # The answer and the gate describe attempt 1, but arrive in attempt 2.
            ('a', 23, 'agent_decision_completed', dict(request_id='private-1', outcome='decision', kind='goto')),
            ('a', 24, 'agent_gate_refused', self.on('a', gate='navigation_failed')),
            ('b', 30, *queued), ('b', 31, 'agent_decision_completed', dict(request_id='private-2', outcome='stale')),
            ('c', 200, 'job_accept', {}), ('c', 201, 'agent_decision_requested', dict(request_id='private-3')),
            ('c', 202, 'agent_decision_completed', dict(request_id='private-3', outcome='decision', kind='private'))])
        self.assertEqual([(p['stage'], p['why'], p['when']) for p in papers], [
            ('model_decided', 'goto', 'earlier_attempt'), ('model_no_decision', 'stale', 'report_attempt'),
            ('model_decided', 'decision', 'after_report')])
        first, second = papers[0]['attempts']
        self.assertEqual((first['end'], first['retry_reason'], first['unclear']),
                         ('retry', 'oa_handoff_fallback', ['event_after_retry']))
        self.assertEqual(first['drives'][0]['gates'], [dict(ms=24_000, gate='navigation_failed')])
        self.assertEqual((second['stage'], second['why']), ('no_drive', 'queued'))
        self.assertEqual(papers[1]['attempts'][0]['unclear'], ['evidence_without_drive', 'result_without_request'])
        self.assertEqual(summary['decision_hidden_by_report'], [1, 3])

    def test_model_stage_separates_routes_gates_and_missing_evidence(self):
        jobs = ['route', 'silent_route', 'download', 'gate', 'silent', 'loop', 'pending', 'direct', 'waiting', 'none']
        done = ('download_complete', dict(download_id=1))
        drives = [(job, 10, 'job_accept', {}) for job in jobs[:7]]
        papers, summary = self.model_run([(job, 500) for job in jobs], drives + [
            ('route', 11, 'agent_admission', self.on('route', reason='generic_selected')), ('route', 12, *done),
            ('silent_route', 11, 'agent_admission', self.on('silent_route', reason='adapter_selected')),
            # An adoption receipt has no download ID and proves no browser download.
            ('silent_route', 12, 'download_complete', {}),
            ('download', 11, *done),
            ('gate', 11, 'agent_admission', self.on('gate', reason='challenge')),
            ('gate', 12, 'agent_admission', self.on('gate', reason='drive_unavailable')),
            ('silent', 11, 'auth_pending', {}),
            ('loop', 11, 'agent_admission', self.on('loop', reason='loop_started')),
            ('loop', 12, 'agent_gate_refused', self.on('loop', gate='page_binding_failed')),
            ('pending', 11, 'agent_decision_requested', dict(request_id='private')),
            ('direct', 11, 'job.transition', dict(to='ready')), ('waiting', 11, 'handoff_offered', {})])
        self.assertEqual({job: (p['stage'], p['why']) for job, p in zip(jobs, papers)}, {
            'route': ('deterministic_download', 'generic_selected'),
            'silent_route': ('route_no_download', 'adapter_selected'),
            'download': ('download_unattributed', 'no_route_recorded'),
            'gate': ('gated', 'challenge>drive_unavailable'),
            'silent': ('unknown', 'no_evidence'),
            'loop': ('model_no_decision', 'page_binding_failed'),
            'pending': ('model_no_decision', 'request_without_result'),
            'direct': ('no_browser', 'ready'),
            'waiting': ('no_drive', 'offer_without_ack'),
            'none': ('no_drive', 'no_offer')})
        self.assertEqual(papers[4]['attempts'][0]['drives'][0]['sign_in'], 'pending')
        self.assertEqual(sum(map(len, summary['jobs_by_stage'].values())), len(jobs))

    def test_model_evidence_names_its_own_ambiguity(self):
        papers, summary = self.model_run([('twice', 500), ('reoffer', 500), ('odd', 500), ('late', 500)], [
            ('twice', 10, 'job_accept', {}),
            ('twice', 11, 'agent_admission', self.on('twice', reason='adapter_selected')),
            ('twice', 200, 'job_accept', {}),
            ('reoffer', 10, 'job_accept', {}),
            ('reoffer', 11, 'agent_admission', self.on('reoffer', reason='adapter_selected')),
            ('reoffer', 12, 'provider_drive_epoch_offered', dict(drive_attempt_id='private-reoffer', ordinal=1)),
            ('reoffer', 200, 'job_accept', {}),
            ('odd', 10, 'job_accept', {}),
            ('odd', 11, 'agent_admission', dict(drive_attempt_id='private-lost', ordinal=0, reason='private')),
            ('late', 10, 'job_accept', {}), ('late', 11, 'download_complete', dict(download_id=1)),
            ('late', 12, 'agent_gate_refused', self.on('late', gate='authority_lost')),
            ('late', 13, 'job.transition', dict(to='needs_review')),
            ('late', 590, 'job.transition', dict(to='cancelled'))])
        # The daemon drops a repeated reason for one offer, but not for the next.
        self.assertEqual([p['attempts'][0]['drives'][1]['why'] for p in papers[:2]],
                         ['reason_recorded_once', 'no_evidence'])
        self.assertEqual((papers[2]['stage'], papers[2]['attempts'][0]['unclear']),
                         ('gated', ['unknown_name', 'unmatched_drive']))
        self.assertEqual(summary['gates'], {'authority_lost:after_download': 1})
        self.assertEqual(papers[3]['attempts'][0]['end'], 'needs_review')

    def test_run_end_can_cut_off_a_silent_drive(self):
        papers, _ = self.model_run([('early', 500), ('late', 500), ('open', 500), ('ended', 500)], [
            ('early', 10, 'job_accept', {}), ('early', 590, 'job.transition', dict(to='cancelled')),
            ('late', 450, 'job_accept', {}), ('late', 590, 'job.transition', dict(to='cancelled')),
            ('open', 450, 'job_accept', {}),
            ('ended', 450, 'job_accept', {}), ('ended', 460, 'provider_outcome', dict(outcome='ui_changed'))])
        self.assertEqual([p['attempts'][0].get('unclear') for p in papers], [None, ['cut_off'], ['cut_off'], None])

    def test_corrected_job_keeps_its_predecessors_decision_apart(self):
        self.queue_run([('old', 500)], [
            ('old', 5, 'agent_decision_requested', dict(request_id='private')),
            ('old', 6, 'agent_decision_completed', dict(request_id='private', outcome='decision', kind='click')),
            ('new', 9, 'job_accept', dict(disposition='queued'))])
        report = dict(started_at='2026-01-01T00:00:00Z', finished_at='2026-01-01T00:10:00Z',
                      results=[dict(job_id='old', corrected_job_id='new', model_admission='private')])
        paper, = trace(report, self.db)['model_admission']['papers']
        self.assertEqual((paper['stage'], paper['when'], paper['report_label']),
                         ('model_decided', 'predecessor', 'unknown'))
        self.assertEqual([a['stage'] for a in paper['attempts']], ['model_decided', 'no_drive'])

    def test_missing_evidence_is_not_idle(self):
        self.report['results'].append(dict(job_id='absent'))
        with self.assertRaisesRegex(ValueError, 'events missing'):
            trace(self.report, self.db)


if __name__ == '__main__':
    unittest.main()
