"""Exercise timeline ordering, snapshot differences and the data boundary."""

import json
from pathlib import Path
import runpy
import sqlite3
import tempfile
import unittest

trace = runpy.run_path(str(Path(__file__).with_name('cohort-trace.py')))['trace']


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

    def test_missing_evidence_is_not_idle(self):
        self.report['results'].append(dict(job_id='absent'))
        with self.assertRaisesRegex(ValueError, 'events missing'):
            trace(self.report, self.db)


if __name__ == '__main__':
    unittest.main()
