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

    def test_missing_evidence_is_not_idle(self):
        self.report['results'].append(dict(job_id='absent'))
        with self.assertRaisesRegex(ValueError, 'events missing'):
            trace(self.report, self.db)


if __name__ == '__main__':
    unittest.main()
