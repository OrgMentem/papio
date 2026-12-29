"""Exercise timeline ordering, snapshot differences and the data boundary."""

import json
from pathlib import Path
import runpy
import sqlite3
import tempfile
import unittest

module = runpy.run_path(str(Path(__file__).with_name('cohort-trace.py')))
trace = module['trace']


class RequestWindowTest(unittest.TestCase):
    def test_multiple_identities_and_reset(self):
        requests = runpy.run_path(str(Path(__file__).with_name('cohort-requests.py')))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            db = sqlite3.connect(root / 'provider-budget.db')
            with db:
                db.execute('CREATE TABLE provider_requests(source, identity, requests)')
                db.execute("INSERT INTO provider_requests VALUES ('one', 'private', 22)")
            before = requests['snapshot'](root)
            with db:
                db.execute("INSERT INTO provider_requests VALUES ('one', 'other', 3), ('two', 'private', 5)")
            db.close()
            after = requests['snapshot'](root)
            result = requests['compare'](before, after, {'fresh_verified': 2})
            self.assertEqual(result['by_source'], {'one': 3, 'two': 5})
            self.assertEqual(result['requests_per_fresh_verified'], 4)
            self.assertNotIn('private', json.dumps(after))
            self.assertIsNone(requests['compare'](before, after, {'fresh_verified': 0})['requests_per_fresh_verified'])
            with self.assertRaisesRegex(ValueError, 'decreased'):
                requests['compare'](after, before, {'fresh_verified': 2})
            with self.assertRaisesRegex(ValueError, 'changed'):
                requests['compare'](before, {'ledger': []}, {'fresh_verified': 2})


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

    def test_passive_measurement_counts_jobs_separately_from_events(self):
        with sqlite3.connect(self.db) as db:
            for job in ('older', 'latest'):
                db.execute("INSERT INTO events(job_id,kind) VALUES (?, 'job.created')", (job,))
            for state in ('needs_review', 'private', 'needs_review', 'ready'):
                db.execute("INSERT INTO events(job_id,kind,detail_json) VALUES ('latest','job.transition',?)",
                           (json.dumps({'to': state}),))
        db.close()
        report = module['recent'](self.db, 1)
        self.assertEqual(report['jobs_with_event'], {'needs_review': 1, 'ready': 1})
        self.assertEqual(report['occurrences'], {'needs_review': 2, 'ready': 1})

    def test_ambiguous_submission_does_not_renumber_or_claim_a_job(self):
        self.report['results'].insert(0, dict(outcome='submit_ambiguous'))
        result = trace(self.report, self.db)
        self.assertEqual(result['rows_without_job_id'], [1])
        self.assertEqual(result['jobs'], 2)
        self.assertEqual(result['snapshot_differences'][0]['job'], 2)
        self.assertEqual(result['events'][0]['job'], 3)
        with self.assertRaisesRegex(ValueError, 'submission journal'):
            module['show_job'](result, 1)

    def test_missing_evidence_is_not_idle(self):
        self.report['results'].append(dict(job_id='absent'))
        with self.assertRaisesRegex(ValueError, 'events missing'):
            trace(self.report, self.db)


if __name__ == '__main__':
    unittest.main()
