"""Exercise acquisitions per provider request with synthetic reports."""

import json
from pathlib import Path
import runpy
import sqlite3
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().with_name('cohort-requests.py')
requests = runpy.run_path(str(SCRIPT))


def snapshot(sent):
    return dict(ledger=[1, 2], counter='sent', failure_generation=[1, 3, 0], totals={'one': sent})


def row(request='doi:10.5555/one', **change):
    return {**dict(request=request, outcome='autonomous_ready', verdict='met', cached=False, verified_full_text=True,
                   independent_audit=dict(bytes='intact', identity='match'),
                   producer='adapter', producer_interventions=[],
                   measurement=dict(stage_ms=dict(queue=1, driving=5))), **change}


def measure(rows, sent=4, **report):
    return requests['compare'](snapshot(10), snapshot(10 + sent), dict(fresh_verified=0, results=rows, **report))


def excluded(result):
    return {label: n for label, n in result['excluded_rows'].items() if n}


class AcquisitionsPerRequestTest(unittest.TestCase):
    def test_each_accepted_row_is_a_work_or_one_exclusion(self):
        decided = [
            ('contradicted', dict(verdict='wrong_accept')),
            ('contradicted', dict(independent_audit=dict(bytes='intact', identity='mismatch'))),
            ('contradicted', dict(independent_audit=dict(bytes='corrupt', identity='inconclusive'))),
            ('cached', dict(cached=True)),
            ('cached', dict(cached=True, independent_audit=None)),
            ('late', dict(outcome='timed_out', late_completion=True)),
            ('action_or_intervention', dict(outcome='assisted_ready')),
            ('action_or_intervention', dict(producer_interventions=['review'])),
            ('action_or_intervention', dict(auth_returns=1)),
            ('action_or_intervention', dict(producer='manual', producer_interventions=None)),
            ('action_or_intervention', dict(measurement=dict(observed_actions=dict(explicit_retry=1)))),
            # A recorded command is evidence even in a partial history.
            ('action_or_intervention', dict(measurement=dict(partial=True, observed_actions=dict(handoff_open=1)))),
        ]
        undecided = [
            ('unverified', dict(verified_full_text=False)),
            ('missing_audit', dict(independent_audit=None)),
            ('audit_inconclusive', dict(independent_audit=dict(bytes='intact', identity='inconclusive'))),
            ('audit_inconclusive', dict(independent_audit=dict(bytes='unreadable', identity='inconclusive'))),
            ('attribution_unknown', dict(producer_interventions=None)),
            ('attribution_unknown', dict(producer='viewer_capture')),
            ('attribution_unknown', dict(measurement=None)),
            ('attribution_unknown', dict(measurement={})),
            ('attribution_unknown', dict(measurement=dict(partial=True))),
            ('attribution_unknown', dict(measurement=dict(stage_ms=dict(driving=5), partial=True))),
            ('attribution_unknown', dict(measurement=dict(stage_ms=dict(driving=5, sign_in=9)))),
            ('attribution_unknown', dict(measurement=dict(stage_ms=dict(later_stage=5)))),
            ('attribution_unknown', dict(measurement=dict(stage_ms=dict(driving=5), observed_actions=dict(handoff_open=-1)))),
            ('no_strong_identifier', dict(request='A synthetic title')),
        ]
        for cases, partial, alone in ((decided, False, 0), (undecided, True, None)):
            for label, change in cases:
                with self.subTest(label=label, change=change):
                    result = measure([row(**change)])
                    self.assertEqual(excluded(result), {label: 1})
                    self.assertEqual(result['fresh_autonomous_audited_works'], 0)
                    self.assertIs(result['fresh_autonomous_audited_works_partial'], partial)
                    self.assertEqual(result['fresh_autonomous_audited_works_per_request'], alone)
                    # One proven paper makes the partial ratio a lower bound.
                    both = measure([row(**change), row('doi:10.5555/two')])
                    self.assertEqual(excluded(both), {label: 1})
                    self.assertEqual(both['fresh_autonomous_audited_works_per_request'], 0.25)

    def test_unique_works_follow_the_report_identity_rules(self):
        # Keep these cases in step with TestMeasureSeparatesWorks.
        for spellings, works in [
            (['doi:10.5555/x', 'doi:10.5555//x'], 2),
            (['doi:10.5555/X', 'doi:https://doi.org/10.5555/x', 'doi:10.5555%2Fx.'], 1),
            (['arxiv:2401.00001v1', 'arxiv:2401.00001v2'], 2),
            (['arxiv:2401.00001', 'doi:10.48550/arXiv.2401.00001', 'arxiv:https://arxiv.org/pdf/2401.00001.pdf'], 1),
            (['pmid:12345', 'doi:10.5555/12345'], 2),
            (['pmid:0012345', 'pmid:12345'], 1),
        ]:
            with self.subTest(spellings=spellings):
                result = measure([row(request) for request in spellings])
                self.assertEqual(result['fresh_autonomous_audited_works'], works)
                self.assertEqual(result['excluded_rows']['duplicate'], len(spellings) - works)
                self.assertFalse(result['fresh_autonomous_audited_works_partial'])
        for request in ('doi:nonsense', 'pmid:0', 'arxiv:none', 'A title: with a colon'):
            self.assertEqual(excluded(measure([row(request)])), {'no_strong_identifier': 1}, request)

        corrected = row('doi:10.5555/typo', corrected_job_id='job', corrected_doi='10.5555/ONE')
        self.assertEqual(excluded(measure([row(), corrected])), {'duplicate': 1})
        # A cached or late copy does not hide the fresh paper.
        copies = [row(cached=True), row(outcome='timed_out', late_completion=True), row()]
        result = measure(copies)
        self.assertEqual(result['fresh_autonomous_audited_works'], 1)
        self.assertEqual(excluded(result), {'cached': 1, 'late': 1})

    def test_zero_differs_from_missing(self):
        ratio = 'fresh_autonomous_audited_works_per_request'
        for rows in (None, [], [row(outcome='human_boundary', verified_full_text=False)]):
            nothing = measure(rows, cached_verified=0)
            self.assertEqual((nothing[ratio], nothing['fresh_verified_per_request']), (0, 0))
            self.assertEqual(excluded(nothing), {})
            self.assertEqual(nothing['cached_verified'], 0)
            self.assertIsNone(nothing['late_completions'])

        # Traffic that the ledger cannot see is not a free paper.
        unmetered = measure([row()], sent=0)
        self.assertEqual((unmetered['requests'], unmetered['by_source']), (0, {'one': 0}))
        self.assertEqual(unmetered['fresh_autonomous_audited_works'], 1)
        self.assertIsNone(unmetered[ratio])
        self.assertIsNone(unmetered['fresh_verified_per_request'])

        old = requests['compare'](snapshot(10), snapshot(14), dict(fresh_verified=2))
        self.assertEqual((old['requests_per_fresh_verified'], old['fresh_verified_per_request']), (2, 0.5))
        for field in ('fresh_autonomous_audited_works', 'fresh_autonomous_audited_works_partial', ratio,
                      'excluded_rows', 'cached_verified', 'late_completions', 'wrong_accepts'):
            self.assertIsNone(old[field], field)

    def test_compare_command_publishes_only_counts_and_closed_labels(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'provider-budget.db.send-failures').touch()
            db = sqlite3.connect(root / 'provider-budget.db')
            self.addCleanup(db.close)
            with db:
                db.execute('CREATE TABLE provider_traffic(source, identity, sent)')
                db.execute("INSERT INTO provider_traffic VALUES ('one', 'private', 3)")

            def run(*args):
                done = subprocess.run([sys.executable, SCRIPT, root, *args], capture_output=True, text=True)
                self.assertEqual(done.returncode, 0, done.stderr)
                return done.stdout

            before, report = root / 'before.json', root / 'report.json'
            before.write_text(run())
            with db:
                db.execute('UPDATE provider_traffic SET sent=7')
            rows = [row('doi:10.5555/private', key='private', job_id='private'),
                    row('private title', artifact_sha256='private'),
                    row('doi:10.5555/private-two', producer='private'),
                    row('doi:10.5555/private-three',
                        independent_audit=dict(bytes='private', identity='private', evidence=['private']))]
            report.write_text(json.dumps(dict(fresh_verified=4, cached_verified=0, late_completions=0,
                                              wrong_accepts=0, results=rows)))
            output = run('--compare', before, report)
            self.assertNotIn('private', output)
            result = json.loads(output)
            labels = result.pop('excluded_rows')
            self.assertEqual({label for label, n in labels.items() if n},
                             {'no_strong_identifier', 'attribution_unknown', 'audit_inconclusive'})
            self.assertEqual(result, dict(
                scope='shared_provider_ledger_window', requests=4, by_source={'one': 4},
                fresh_verified=4, requests_per_fresh_verified=1, fresh_verified_per_request=1,
                cached_verified=0, late_completions=0, wrong_accepts=0,
                fresh_autonomous_audited_works=1, fresh_autonomous_audited_works_partial=True,
                fresh_autonomous_audited_works_per_request=0.25))


if __name__ == '__main__':
    unittest.main()
