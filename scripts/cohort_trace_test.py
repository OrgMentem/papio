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
    def test_dry_run_rejects_imports_and_reused_or_missing_submissions(self):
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

            rows[0]['audited_import'] = False  # Older reports omit this field, as on the second row.
            valid = preview()
            self.assertEqual(valid.returncode, 0, valid.stderr)
            for change in (dict(audited_import=True), dict(auto_import=True),
                           dict(request_id='request-a'), dict(corrected_job_id='job-a'),
                           dict(request_id=None), dict(job_id=None, created_by_run=False),
                           dict(outcome='withheld')):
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

    def test_hold_in_the_final_second_does_not_end_before_it_starts(self):
        with sqlite3.connect(self.db) as db:
            for job, second in (('other', '20.4'), ('private', '20.999999999')):
                db.execute('INSERT INTO events(job_id, at, kind, detail_json) VALUES (?,?,?,?)',
                           (job, f'2026-01-01T00:00:{second}Z', 'browser.queue_hold', '{"reason": "pause"}'))
        db.close()

        def spans():
            return [(h['job'], h['ms'], h['until_ms']) for h in trace(self.report, self.db)['queue_holds']]

        self.assertEqual(spans(), [(1, 21_000, 21_000), (2, 20_400, 21_000)])
        self.report['finished_at'] = '2026-01-01T00:00:20.500Z'
        self.assertEqual(spans(), [(2, 20_400, 20_500)])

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
        self.assertIsNone(result['stop_rule'])
        cancelled['stop_detail'] = 'run cancelled before this job settled'
        with self.assertRaisesRegex(ValueError, 'missing or duplicate'):
            trace(self.report, self.db)

    def test_stop_rule_names_rows_and_closed_reasons_only(self):
        self.report['results'][0].update(key='private-key')
        self.report['results'].append(dict(key='other-key', outcome='withheld'))
        self.report['stop_rule'] = dict(
            stopped=dict(reason='http_429', key='private-key', host='private.example', job_id='private-job'),
            held_publishers=[dict(reason='private reason', key='gone')])
        result = trace(self.report, self.db)
        last = len(self.report['results'])
        self.assertEqual(result['stop_rule'], dict(
            stopped=dict(reason='http_429', job=1), held=[dict(reason='unknown', job=None)], withheld=[last]))
        self.assertEqual(result['rows_without_job_id'], [last])
        self.assertNotIn('private', json.dumps(result['stop_rule']))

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

    def test_losses_link_only_probes_during_a_last_never_driven_presence_hold(self):
        jobs = ['private-' + str(i) for i in range(6)]
        with sqlite3.connect(self.db) as db:
            db.execute('''CREATE TABLE browser_candidates(
                id, job_id, institution_profile_id, institution_profile_revision, job_attempt_revision)''')
            db.execute('''CREATE TABLE materialization_claims(
                candidate_id, phase, created_at, updated_at, browser_holder_generation)''')
            db.execute('''CREATE TABLE profile_evidence(institution_profile_id, institution_profile_revision,
                browser_holder_generation, source, verdict, daemon_received_at)''')
            # A different profile, a claim that ended too early and two conflicting holders.
            for candidate, job, profile, generation, end in [
                    (1, jobs[0], 'private-one', 5, '09'), (2, jobs[1], 'private-two', 5, '09'),
                    (3, jobs[2], 'private-one', 5, '00'), (4, jobs[3], 'private-one', 5, '09'),
                    (5, jobs[3], 'private-one', 6, '09'), (6, jobs[0], 'private-old', 8, '09')]:
                db.execute('INSERT INTO browser_candidates VALUES (?,?,?,2,?)',
                           (candidate, job, profile, 2 if candidate == 1 else 1))
                db.execute("""INSERT INTO materialization_claims VALUES
                    (?, 'abandoned', '2026-01-01T00:00:00Z', ?, ?)""",
                           (candidate, f'2026-01-01T00:{end}:01Z', generation))
            for minute, revision, generation, source, verdict in [
                    (0, 2, 5, 'probe', 'warm_verified'), (1, 1, 5, 'probe', 'signed_out'),
                    (2, 2, 6, 'probe', 'warm_verified'), (3, 2, 5, 'provider_outcome', 'warm_verified'),
                    (4, 2, 5, 'probe', 'warm_verified'), (5, 2, 5, 'probe', 'private-code'),
                    (6, 2, 5, 'probe', 'warm_verified'), (7, 2, 5, 'probe', 'signed_out'),
                    (9, 2, 5, 'probe', 'signed_out')]:
                db.execute("INSERT INTO profile_evidence VALUES ('private-one',?,?,?,?,?)",
                           (revision, generation, source, verdict, f'2026-01-01T00:0{minute}:00Z'))
        db.close()
        result = self.queue_run([(job, 450) for job in jobs], [
            (jobs[4], 1, 'job_accept', {}), (jobs[4], 2, 'job.retry_requested', {}),
            (jobs[0], 3, 'job.retry_requested', {}),
            *[(job, 10, 'job_accept', dict(disposition='queued')) for job in jobs],
            *[(job, 20, 'queue_hold', dict(reason='presence')) for job in jobs],
            (jobs[5], 30, 'queue_hold', dict(reason='private-code')),
            *[(job, 500, 'job.transition', dict(to='cancelled')) for job in jobs]])
        self.assertNotIn('private', json.dumps(result))
        losses = result['losses']
        self.assertEqual(losses['summary']['presence_never_drove'], 4)
        one, two, stale, conflict = losses['presence_never_drove']
        self.assertEqual([(c['job'], c['duration_ms'], c['status']) for c in losses['presence_never_drove']],
                         [(i, 480_000, 'open_at_cancel') for i in range(1, 5)])
        self.assertEqual(one['warm_verified_ms'], [240_000, 360_000])
        self.assertEqual(one['signed_out_ms'], [420_000])
        self.assertEqual((two['profile_link'], two['warm_verified_ms'], two['signed_out_ms']), ('recorded', [], []))
        for case in (stale, conflict):
            self.assertEqual(case['profile_link'], 'unknown')
            self.assertNotIn('warm_verified_ms', case)

    def test_presence_links_claims_and_probes_before_rounding_to_milliseconds(self):
        with sqlite3.connect(self.db) as db:
            db.executescript("""
                INSERT INTO events(job_id, at, kind, detail_json) VALUES
                    ('other', '2026-01-01T00:00:10.123456100Z', 'browser.queue_hold', '{"reason":"presence"}'),
                    ('other', '2026-01-01T00:00:11.123456100Z', 'job.transition', '{"to":"cancelled"}');
                CREATE TABLE browser_candidates(id, job_id, institution_profile_id, institution_profile_revision);
                INSERT INTO browser_candidates VALUES (1, 'other', 'profile', 1);
                CREATE TABLE materialization_claims(candidate_id, phase, created_at, updated_at, browser_holder_generation);
                INSERT INTO materialization_claims VALUES
                    (1, 'abandoned', '2026-01-01T00:00:08Z', '2026-01-01T00:00:10.123456099Z', 1),
                    (1, 'abandoned', '2026-01-01T00:00:10.123456100Z', '2026-01-01T00:00:12Z', 2);
                CREATE TABLE profile_evidence(institution_profile_id, institution_profile_revision,
                    browser_holder_generation, source, verdict, daemon_received_at);
            """)
            for verdict, second in [('signed_out', '10.123456100'), ('warm_verified', '10.123456900'),
                                    ('signed_out', '11.123456100'), ('warm_verified', '11.123456101')]:
                db.execute("INSERT INTO profile_evidence VALUES ('profile',1,2,'probe',?,?)",
                           (verdict, f'2026-01-01T00:00:{second}Z'))
        db.close()
        hold, = trace(self.report, self.db)['losses']['presence_never_drove']
        self.assertEqual(hold['profile_link'], 'recorded')
        self.assertEqual(hold['warm_verified_ms'], [10_123])
        self.assertEqual(hold['signed_out_ms'], [11_123])

    def test_corrected_review_belongs_only_to_jobs_with_actions(self):
        self.report['results'] = [dict(job_id='private', corrected_job_id='other',
                                       stop_detail='verify_identity+sign_in')]
        self.assertEqual(trace(self.report, self.db)['losses']['verify_identity'], [])
        with sqlite3.connect(self.db) as db:
            db.execute('CREATE TABLE human_actions(job_id, kind, status, created_at, review_evidence)')
            db.execute("""INSERT INTO human_actions VALUES
                ('private', 'verify_identity', 'resolved', '2026-01-01T00:00:05Z', '{"reason":"foreign_doi"}')""")
        losses = trace(self.report, self.db)['losses']
        self.assertEqual(losses['summary']['verify_identity'], 1)
        review, = losses['verify_identity']
        self.assertEqual((review['job'], review['predecessor'], review['reason']), (1, True, 'foreign_doi'))
        with db:
            db.execute("""INSERT INTO human_actions VALUES
                ('other', 'verify_identity', 'open', '2026-01-01T00:00:10Z', '{"reason":"no_text"}')""")
        db.close()
        reviews = trace(self.report, self.db)['losses']['verify_identity']
        self.assertEqual([(r['job'], r.get('predecessor', False), r['reason']) for r in reviews],
                         [(1, True, 'foreign_doi'), (1, False, 'no_text')])

    def test_losses_distinguish_cancelled_reviews_repeated_bytes_and_distinct_files(self):
        reasons = ['title_mismatch', 'title_mismatch', 'ambiguous_doi', 'foreign_doi']
        jobs = ['private-' + str(i) for i in range(4)]
        with sqlite3.connect(self.db) as db:
            db.execute('CREATE TABLE human_actions(id INTEGER PRIMARY KEY, job_id, kind, status, created_at, resolved_at, review_evidence)')
            db.execute('CREATE TABLE validation_reports(job_id, candidate_id, sha256, outcome, recorded_at, document)')
            for job, reason, copies in zip(jobs, reasons, ['aaa', 'b', 'c', 'def']):
                db.execute("""INSERT INTO human_actions VALUES (NULL, ?, 'verify_identity', 'cancelled',
                    '2026-01-01T00:02:00Z', '2026-01-01T00:09:00Z', ?)""",
                           (job, json.dumps(dict(reason=reason, detail='private text', requested_title='private title'))))
                outcome = 'identity_review' if reason == 'title_mismatch' else 'conclusive_doi_mismatch'
                for i, digest in enumerate(copies):
                    db.execute("""INSERT INTO validation_reports VALUES
                        (?,?,?,?,'2026-01-01T00:01:00Z','private text')""", (job, i, 'private-' + digest, outcome))
            db.execute("""INSERT INTO validation_reports VALUES
                (?, 10, 'private-pass', 'pass', '2026-01-01T00:01:30Z', ''),
                (?, 11, 'private-late', 'identity_review', '2026-01-01T00:11:00Z', '')""", (jobs[0], jobs[0]))
            db.execute("""INSERT INTO human_actions VALUES
                (NULL, ?, 'unsafe_pdf', 'open', '2026-01-01T00:03:00Z', NULL, '{}'),
                (NULL, ?, 'verify_identity', 'open', '2026-01-01T00:11:00Z', NULL, '{}')""", (jobs[0], jobs[0]))
        db.close()
        result = self.queue_run([(job, 200) for job in jobs], [
            *[(job, 120, 'job.transition', dict(to='needs_review')) for job in jobs],
            *[(job, 540, 'job.transition', dict(to='cancelled')) for job in jobs]])
        self.assertNotIn('private', json.dumps(result))
        losses = result['losses']
        self.assertEqual(losses['summary']['verify_identity'], 4)
        self.assertEqual(losses['summary']['reviews_by_reason'], dict(title_mismatch=2, ambiguous_doi=1, foreign_doi=1))
        rows = losses['verify_identity']
        self.assertEqual([(r['job'], r['reason'], r['status'], r['duration_ms']) for r in rows],
                         [(i, reason, 'cancelled', 420_000) for i, reason in enumerate(reasons, 1)])
        self.assertEqual(rows[0]['validations'], dict(reports=3, distinct_digests=1, duplicates=2, missing_digests=0))
        self.assertEqual(rows[3]['validations'], dict(reports=3, distinct_digests=3, duplicates=0, missing_digests=0))

    def test_losses_unknown_review_codes_and_missing_optional_tables(self):
        self.report['results'][0]['stop_detail'] = 'verify_identity'
        row, = trace(self.report, self.db)['losses']['verify_identity']
        self.assertEqual((row['reason'], row['status'], row['validations']), ('unknown', 'unknown', None))
        with sqlite3.connect(self.db) as db:
            db.execute('CREATE TABLE human_actions(id INTEGER PRIMARY KEY, job_id, kind, status, created_at, resolved_at)')
            db.execute("""INSERT INTO human_actions VALUES
                (1, 'private', 'verify_identity', 'cancelled', '2026-01-01T00:00:05Z', '2026-01-01T00:00:10Z')""")
            db.execute("""INSERT INTO events(job_id, at, kind, detail_json) VALUES
                ('other', '2026-01-01T00:00:10.000490Z', 'browser.queue_hold', '{"reason":"presence"}'),
                ('other', '2026-01-01T00:00:11.000510Z', 'job.transition', '{"to":"cancelled"}')""")
        result = trace(self.report, self.db)
        hold, = result['losses']['presence_never_drove']
        self.assertEqual(hold['profile_link'], 'unknown')
        self.assertEqual(hold['duration_ms'], 1_000)
        self.assertEqual(result['losses']['verify_identity'][0]['duration_ms'], 5_000)
        with db:
            db.execute('ALTER TABLE human_actions ADD COLUMN review_evidence')
            db.execute("""UPDATE human_actions SET review_evidence='{"reason":"private-code"}', status='private-status'""")
            db.execute("""INSERT INTO human_actions VALUES
                (2, 'other', 'verify_identity', 'open', '2026-01-01T00:00:15Z', NULL, 'private malformed JSON')""")
        db.close()
        result = trace(self.report, self.db)
        self.assertNotIn('private', json.dumps(result))
        self.assertEqual(result['losses']['summary']['reviews_by_reason'], {'unknown': 2})
        self.assertEqual([r['status'] for r in result['losses']['verify_identity']], ['unknown', 'open_at_run_end'])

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

    @staticmethod
    def decisions(job, *steps):
        """List a request and its answer for each (second, page, answer) of one permit."""
        events = []
        for i, (second, page, answer) in enumerate(steps, 1):
            ids = dict(permit_id='private-permit-' + job, request_id=f'private-{job}-{i}',
                       observation_revision=page and 'private-' + page)
            events += [(job, second, 'agent_decision_requested', dict(ids, decision_number=i)),
                       (job, second, 'agent_decision_completed', dict(dict(outcome='decision'), **ids, **answer))]
        return events

    @staticmethod
    def names(attempt):
        return [(f['finding'], f['evidence']) for f in attempt.get('findings', [])]

    def test_findings_keep_a_blocked_attempt_apart_from_the_silent_retry(self):
        papers, summary = self.model_run([('a', 500)], [
            ('a', 10, 'job_accept', {}), ('a', 11, 'page_capture', dict(host='private')),
            ('a', 12, 'agent_admission', self.on('a', reason='loop_started')),
            *self.decisions('a', (13, 'one', dict(kind='click', control='private')),
                            (60, 'one', dict(kind='blocked', blocker='other'))),
            ('a', 61, 'agent_gate_refused', self.on('a', gate='model_blocked', blocker='other',
                                                    request_id='private-a-2')),
            ('a', 62, 'provider_outcome', dict(outcome='ui_changed', detail='private')),
            ('a', 63, 'job.retry_requested', dict(reason='oa_handoff_fallback')),
            ('a', 80, 'job_accept', {}), ('a', 90, 'page_capture', {}),
            # The late result belongs to the first attempt and does not end the silence.
            ('a', 91, 'provider_drive_epoch_result', self.on('a', outcome='unknown')),
            ('a', 590, 'job.transition', dict(to='cancelled'))])
        first, second = papers[0]['attempts']
        self.assertEqual(first['findings'], [
            dict(ms=13_000, finding='control_page_unchanged', evidence='recorded', count=1),
            dict(ms=61_000, finding='blocker_other', evidence='unknown', previous_action='click',
                 previous_page='unchanged'),
            dict(ms=62_000, finding='other_outcome', evidence='recorded', outcome='ui_changed')])
        self.assertEqual(second['findings'], [
            dict(ms=90_000, finding='silent_after_capture', evidence='unknown', until_ms=590_000)])
        self.assertEqual(summary['jobs_by_finding'], {name: [1] for name in (
            'blocker_other', 'control_page_unchanged', 'other_outcome', 'silent_after_capture')})

    def test_model_stops_name_the_page_of_the_last_decision(self):
        def page(**facts):
            return dict(dict(content_type='text/html', http_status=200, controls=5, links_pdf=0,
                             file_controls=0, text_lines=9, pdf_path=False), **facts)

        cases = [
            ('mime', page(content_type='application/pdf', controls=0), 'other', 'pdf_shown'),
            ('path', page(controls=0, pdf_path=True), 'other', 'pdf_shown'),
            ('file', page(file_controls=2, links_pdf=1), 'other', 'file_control_present'),
            ('controls', page(), 'no_access', 'controls_only'),
            ('empty', page(controls=0, text_lines=0), 'other', 'empty'),
            # An older database records no page.
            ('old', None, 'other', 'unknown'),
            ('odd', dict(content_type='text/private', http_status='private', controls='private',
                         file_controls=['private'], links_pdf=True, pdf_path='private', title='private'),
             'private', 'unknown')]
        events = []
        for job, facts, blocker, _ in cases:
            answer = dict(kind='blocked', blocker=blocker)
            if facts is not None:
                answer['page'] = facts
            events += [(job, 10, 'job_accept', {}),
                       # The first page must not describe the stop on the second.
                       *self.decisions(job, (11, 'one', dict(kind='click', page=page(file_controls=1))),
                                       (12, 'two', answer)),
                       (job, 13, 'agent_gate_refused', self.on(job, gate='model_blocked', blocker=blocker))]
        # Another gate is no model stop.
        events.append(('mime', 14, 'agent_gate_refused', self.on('mime', gate='save_failed')))
        offers = [(job, 1, 'provider_drive_epoch_offered', self.on(job)) for job, *_ in cases]
        result = self.queue_run([(job, 500) for job, *_ in cases], offers + events)
        self.assertNotIn('private', json.dumps(result))
        stops, summary = result['losses']['model_stops'], result['losses']['summary']
        self.assertEqual([(s['job'], s['ms'], s['decisions'], s['kind']) for s in stops],
                         [(i, 13_000, 2, kind) for i, (*_, kind) in enumerate(cases, 1)])
        self.assertEqual([s['page'] for s in stops[:6]], [facts for _, facts, *_ in cases[:6]])
        self.assertEqual(stops[6]['page'], dict(content_type='unknown'))
        self.assertEqual(summary['model_stops'], 7)
        self.assertEqual(summary['stops_by_blocker'], dict(other=5, no_access=1, unknown=1))
        self.assertEqual(summary['stops_by_kind'], dict(
            pdf_shown=2, file_control_present=1, controls_only=1, empty=1, unknown=2))

    def test_a_late_model_stop_keeps_the_attempt_it_describes(self):
        shown = dict(content_type='application/pdf', controls=0, file_controls=0)
        result = self.queue_run([('a', 500), ('bare', 500)], [
            ('a', 1, 'provider_drive_epoch_offered', self.on('a')),
            *self.decisions('a', (11, 'one', dict(kind='blocked', blocker='other', page=shown))),
            ('a', 12, 'job.retry_requested', {}),
            ('a', 13, 'agent_decision_completed', dict(request_id='private-new', outcome='decision', kind='wait',
                                                       page=dict(controls=3, file_controls=0))),
            ('a', 14, 'agent_gate_refused', self.on('a', gate='model_blocked', blocker='other')),
            ('bare', 15, 'agent_gate_refused', self.on('bare', gate='model_blocked', blocker='other'))])
        self.assertEqual(result['losses']['model_stops'], [
            dict(job=1, ms=14_000, blocker='other', decisions=1, page=shown, kind='pdf_shown'),
            dict(job=2, ms=15_000, blocker='other', decisions=0, page=None, kind='unknown')])

    def test_findings_separate_controls_navigation_and_saves(self):
        jobs = ['changed', 'same', 'saves', 'legacy', 'landed', 'opened']
        papers, _ = self.model_run([(job, 500) for job in jobs], [(job, 10, 'job_accept', {}) for job in jobs] + [
            *self.decisions('changed', (11, 'one', dict(kind='click')), (12, 'two', dict(kind='wait'))),
            *self.decisions('same', (11, 'one', dict(kind='goto')), (12, 'one', dict(kind='select')),
                            (13, 'one', dict(kind='wait'))),
            *self.decisions('saves', (11, 'one', dict(kind='save_pdf')), (12, 'one', dict(kind='save_pdf')),
                            (13, 'one', dict(kind='save_pdf'))),
            # An older record has no revision, so it cannot show an unchanged page.
            *self.decisions('legacy', (11, None, dict(kind='click')), (12, None, dict(kind='wait'))),
            *self.decisions('landed', (11, 'one', dict(kind='click')), (12, 'one', dict(kind='save_pdf'))),
            ('landed', 13, 'download_complete', dict(download_id=1)),
            # An open can download a file, so it is not an unchanged navigation.
            *self.decisions('opened', (11, 'one', dict(kind='open')), (12, 'one', dict(kind='goto')),
                            (13, 'one', dict(kind='wait')))])
        attempts = [p['attempts'][0] for p in papers]
        self.assertEqual([self.names(a) for a in attempts], [
            [],
            [('navigation_page_unchanged', 'recorded'), ('control_page_unchanged', 'recorded')],
            [('save_page_unchanged', 'recorded'), ('save_page_unknown', 'unknown'),
             ('download_or_viewer_unknown', 'unknown')],
            [('control_page_unknown', 'unknown')],
            [],
            [('open_page_unchanged', 'recorded'), ('navigation_page_unchanged', 'recorded')]])
        self.assertEqual(attempts[2]['findings'][0]['count'], 2)
        self.assertEqual(attempts[0]['drives'][0]['requests'][0]['next_observation'], 'changed')

    def test_findings_name_who_reported_a_refusal(self):
        jobs = ['browser', 'model', 'answer', 'payment', 'future']

        def blocked(job, blocker):
            return job, 12, 'agent_gate_refused', self.on(job, gate='model_blocked', blocker=blocker)

        papers, _ = self.model_run([(job, 500) for job in jobs], [(job, 10, 'job_accept', {}) for job in jobs] + [
            ('browser', 12, 'provider_outcome', dict(outcome='no_entitlement')),
            # The browser turns the model's no_access into the same outcome.
            blocked('model', 'no_access'), ('model', 13, 'provider_outcome', dict(outcome='no_entitlement')),
            *self.decisions('answer', (11, 'one', dict(outcome='unavailable', kind='goto', refusal='source_unavailable'))),
            blocked('payment', 'payment'), blocked('future', 'private')])
        self.assertEqual([self.names(p['attempts'][0]) for p in papers], [
            [('access_refused_browser', 'recorded')], [('access_refused_model', 'recorded')],
            [('answer_refused', 'recorded')], [('blocker_named', 'recorded')], [('blocker_unknown', 'unknown')]])

    def test_findings_separate_downloads_from_viewers(self):
        jobs = ['started', 'capture', 'person', 'both']
        viewer = ('viewer_capture', dict(mechanism='stream_capture', adapter_id='private'))
        papers, _ = self.model_run([(job, 500) for job in jobs], [(job, 10, 'job_accept', {}) for job in jobs] + [
            ('started', 11, 'download_started', dict(download_id=1, filename='private')),
            ('capture', 11, *viewer),
            ('person', 11, 'provider_outcome', dict(outcome='native_viewer_download_required')),
            ('both', 11, *viewer), ('both', 12, 'download_complete', dict(download_id=2))])
        attempts = [p['attempts'][0] for p in papers]
        self.assertEqual([self.names(a) for a in attempts], [
            [('download_without_completion', 'unknown')], [('viewer_capture_without_download', 'unknown')],
            [('viewer_download_required', 'recorded')], []])
        self.assertEqual(attempts[3]['drives'][0]['viewer_capture'], 'stream_capture')

    def test_silence_needs_a_drive_that_had_time_to_report(self):
        jobs = ['no_capture', 'repeat', 'answered', 'cut_off', 'settled']
        papers, _ = self.model_run([(job, 500) for job in jobs], [
            ('no_capture', 10, 'job_accept', {}),
            ('repeat', 10, 'job_accept', {}),
            ('repeat', 11, 'agent_admission', self.on('repeat', reason='adapter_selected')),
            ('repeat', 200, 'job_accept', {}), ('repeat', 201, 'page_capture', {}),
            ('answered', 10, 'job_accept', {}), ('answered', 11, 'page_capture', {}), ('answered', 12, 'auth_pending', {}),
            ('cut_off', 550, 'job_accept', {}), ('cut_off', 551, 'page_capture', {}),
            ('settled', 10, 'job_accept', {}), ('settled', 11, 'page_capture', {}),
            ('settled', 12, 'job.transition', dict(to='ready'))])
        self.assertEqual([p['attempts'][0].get('findings', []) for p in papers], [
            [dict(ms=10_000, finding='silent_without_capture', evidence='unknown', until_ms=601_000)],
            [dict(ms=201_000, finding='silent_after_capture', evidence='unknown', until_ms=601_000,
                  reason_may_repeat=True)],
            [], [], []])

    def test_a_quick_retry_or_accept_is_not_silence(self):
        retry, ready = ('job.retry_requested', {}), ('job.transition', dict(to='ready'))
        jobs = ['quick_retry', 'quick_accept', 'slow_retry', 'slow_accept']
        papers, _ = self.model_run([(job, 500) for job in jobs], [(job, 10, 'job_accept', {}) for job in jobs] + [
            ('quick_retry', 11, *retry),
            ('quick_accept', 11, 'job_accept', {}), ('quick_accept', 12, *ready),
            ('slow_retry', 190, *retry),
            ('slow_accept', 190, 'job_accept', {}), ('slow_accept', 191, *ready)])
        silent = [dict(ms=10_000, finding='silent_without_capture', evidence='unknown', until_ms=190_000)]
        self.assertEqual([p['attempts'][0].get('findings', []) for p in papers], [[], [], silent, silent])

    def test_a_sign_in_return_starts_the_silence_again(self):
        retry = ('job.retry_requested', {})
        jobs = ['quick', 'captured', 'uncaptured', 'cut_off']
        papers, _ = self.model_run([(job, 500) for job in jobs], [
            event for job in jobs for event in [
                (job, 10, 'job_accept', {}), (job, 11, 'page_capture', {}), (job, 12, 'auth_pending', {})]] + [
            ('quick', 300, 'auth_returned', {}), ('quick', 301, 'page_capture', {}), ('quick', 302, *retry),
            ('captured', 300, 'auth_returned', {}), ('captured', 301, 'page_capture', {}), ('captured', 480, *retry),
            # The capture before the sign-in does not describe the renewed drive.
            ('uncaptured', 300, 'auth_returned', {}), ('uncaptured', 480, *retry),
            ('cut_off', 550, 'auth_returned', {}), ('cut_off', 551, 'page_capture', {})])
        attempts = [p['attempts'][0] for p in papers]
        self.assertEqual([a.get('findings', []) for a in attempts], [
            [],
            [dict(ms=301_000, finding='silent_after_capture', evidence='unknown', until_ms=480_000)],
            [dict(ms=300_000, finding='silent_without_capture', evidence='unknown', until_ms=480_000)],
            []])
        self.assertEqual(attempts[3]['unclear'], ['cut_off'])

    def test_either_sign_in_event_ends_a_queue_hold(self):
        for event in ('auth_pending', 'auth_returned'):
            with self.subTest(event):
                hold, = self.queue_run([('a', 500)], [
                    ('a', 1, 'queue_hold', dict(reason='sign_in')), ('a', 5, event, {})])['queue_holds']
                self.assertEqual(hold, dict(job=1, ms=1_000, reason='sign_in', status='superseded',
                                            evidence='recorded', until_ms=5_000, by=event))

    def test_superseded_queue_holds_name_the_event_that_replaced_them(self):
        def hold(reason):
            return 'queue_hold', dict(reason=reason)

        cancelled = ('job.transition', dict(to='cancelled'))
        result = self.queue_run([('a', 500), ('b', 500), ('c', 500)], [
            ('a', 1, *hold('drive_slot')), ('a', 2, *hold('presence')), ('a', 3, 'handoff_offered', {}),
            ('a', 4, *hold('presence')), ('a', 5, 'job_accept', dict(disposition='queued')),
            ('a', 6, 'job_accept', {}), ('a', 7, *hold('effect_lane')), ('a', 8, 'job.retry_requested', {}),
            ('a', 9, *hold('private')), ('a', 590, *cancelled),
            ('b', 10, *hold('pause')),
            ('c', 11, *hold('sign_in')), ('c', 12, 'job.transition', dict(to='ready')), ('c', 13, *cancelled)])
        self.assertEqual([(h['job'], h['reason'], h['status'], h.get('by'), h['evidence'], h['until_ms'])
                          for h in result['queue_holds']], [
            (1, 'drive_slot', 'superseded', 'queue_hold', 'recorded', 2_000),
            (1, 'presence', 'superseded', 'new_offer', 'recorded', 3_000),
            (1, 'presence', 'superseded', 'driving', 'recorded', 6_000),
            (1, 'effect_lane', 'superseded', 'retry_requested', 'recorded', 8_000),
            (1, 'unknown', 'open_at_cancel', None, 'unknown', 590_000),
            (2, 'pause', 'open_at_run_end', None, 'unknown', 601_000),
            (3, 'sign_in', 'superseded', 'job_moved', 'recorded', 12_000)])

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
