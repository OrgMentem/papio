# live-cohort — measuring what papio does unattended

`make live-cohort` measures papio's acquisition behaviour against a cohort of
real works, through the running daemon: real resolvers, real providers, the
real browser bridge, the operator's real institution.

It exists because nothing else in the tree can see a field failure. `papio
bench` is hermetic by design — ephemeral store, resolvers wired to `httptest`
fixtures, never the network — so it measures a resolver change as a delta with
nothing else moving. Every adapter test runs the classifier against a captured
static page. Between them they cannot observe a provider that changed, an
adapter that stopped matching, a queue that quiesced, or a candidate papio held
and never tried. On 2026-09-19 the live store showed the cost of that blind
spot: the last successful import was 2026-08-27, twenty-three days earlier, and
no automated check had noticed.

## Exercise the browser offline

On macOS, start with the local lab. It uses Chrome for Testing, a temporary
profile, a separate daemon and a private build of the extension. It does
not install anything in your normal browser. You need `sandbox-exec`, Bun,
Go, `pdftotext`, `pdfinfo` and the cached build dependencies. Set
`LAB_CHROME` to the Chrome for Testing executable if Puppeteer's cache
does not contain it.

```sh
scripts/lab.sh -run '^TestAcquisition$/^direct$'
scripts/lab.sh
LAB_BATCH=30 scripts/lab.sh
```

The default run checks a direct PDF link, a download redirect and an HTML
viewer page. It also checks that the validator rejects a short file.
The batch uses one browser for 30 distinct papers, ten per route. Each
paper starts at an OpenURL handoff that needs no sign-in. The lab checks
that the daemon reaches `ready`, accepts the identity and records the
expected file digest. Traffic counts cover the paper routes only.

Run the trial cases offline with these commands:

```sh
scripts/lab.sh -run '^TestTrial$'
(cd extension && bun test test/agent-trial.test.ts)
```

The browser lab checks a sign-in return, two routes to the same PDF,
a failed open link that appears again, a DOI with an extra slash and a
password prompt. It also checks that an open chapter matches the request,
a different chapter goes to review and a closed chapter stays closed.
The lab uses synthetic pages and a fresh profile for each request.

The extension tests supply decisions to the action loop. They
check the order of clicks, waits and downloads without calling a model.

Run the queue cases after a change to handoff offers, drive slots or
sign-in waits. They take about 10 minutes, longer on a loaded machine.

```sh
scripts/lab.sh -run '^TestQueue$'
scripts/lab.sh -run '^TestQueue$/^away$'
```

Each case mixes papers that can finish with a slow publisher, a refusal
and a site without permission. The daemon may open one paper by itself,
so only the queue can move the others.

- `return`: a sign-in ends on the library's page. The returned paper must
  drive before the waiting papers, and every other paper must follow.
- `away`: the browser reports an idle operator. The sign-in returns to the
  publisher, *papio* downloads the first PDF and a probe confirms the
  library session. Four waiting papers and one later paper must finish
  while the operator stays idle.
- `probe-only`: the operator stays idle and the probe confirms the session,
  but the publisher refuses the first paper. Papers that need the session
  must wait for the operator to return.
- `wall`: nobody finishes the sign-in. Papers that need none must finish,
  and no second sign-in may open.

The log gives the drive order, the permit counts and the worker's own
state: session evidence, sign-in wall, presence and each paper's status.
A run that never confirms the sign-in, or then reads the library as signed
out, fails as invalid. For `validation_error`, check `validation_timed_out`
in the job transition. A missing checker can also stop validation.
The worker and the independent checker each have a 30-second limit.
`validation_stage` distinguishes `structural_worker` from
`structural_cross_check`. Elapsed time alone cannot tell them apart.

The resolver and publisher run on loopback. The browser proxy rejects
other destinations. The lab turns off graphics acceleration and background
throttling in its own Chrome process. It does not reproduce the delays
that a hidden browser window can cause. These tests do not measure
discovery, institutional sign-in, publisher availability, model quality
or live acquisition rates.

## Inspect the previous run first

Use the report and the event database from the same run. The exporter opens
the database read-only. It does not start a daemon or contact a publisher.

```sh
python3 scripts/cohort-trace.py "$REPORT" "$DATA_DIR/papio.db" > "$PRIVATE_DIR/trace.json"
jq '{run_queued_only, repeated_auth, snapshot_differences}' "$PRIVATE_DIR/trace.json"
jq '.model_admission.summary' "$PRIVATE_DIR/trace.json"
python3 scripts/cohort-trace.py --job 1 "$REPORT" "$DATA_DIR/papio.db"
```

Job numbers start at 1 in report order. `rows_without_job_id` lists rows
where submission failed, had an uncertain outcome or ended in cancellation
without a recorded job. Check the journal before retrying those papers.
The timeline follows database sequence order and gives milliseconds from
the start of the run. A paper
can leave the queue after the runner records its result, while other papers
still run. `snapshot_differences` compares those observations with the
whole run. It does not prove why a paper waited or who took an action.

`model_admission.summary.jobs_by_stage` groups report rows by the furthest
point they reached across attempts. `decision_hidden_by_report` lists
papers with a model decision outside the attempt the report shows.
Inspect `papers[].when` and `papers[].attempts` under `model_admission`
to distinguish a retry from a late decision. A gate after a download
does not explain why the download started. A silent drive does not prove
the model had an opportunity to act.

`model_admission.summary.jobs_by_finding` groups attempts by what happened
after an action. Check `attempts[].findings` for recorded evidence and
unknowns. A different page does not prove that a click caused navigation.
Check `queue_holds` for the event that ended a hold before treating it as
the reason a job stopped.

Run `jq '.losses' "$PRIVATE_DIR/trace.json"` to inspect two kinds of delay
and the stops that the model asked for. `summary` counts each list. It groups
identity reviews by reason, and model stops by blocker and by kind. `--job`
shows the same evidence for one report row.

- `presence_never_drove` lists jobs with no driving acknowledgement whose
  last hold still said `presence` at cancellation or run end. `duration_ms`
  measures time since that report. It does not prove the condition lasted.

  A browser claim must span the report and identify one profile, revision
  and holder generation. Otherwise `profile_link` says `unknown`.
  `warm_verified_ms` and `signed_out_ms` show when the daemon received
  matching probes after the report, up to cancellation or run end.
  A warm probe alone does not show that *papio* could skip the presence
  check or that the check caused the delay.

- `verify_identity` shows the last such review per job, even if cleanup
  cancelled it. `duration_ms` ends when the action closes or the run ends.
  After a correction, the trace uses only action records to identify
  which job had a review.

  The reason comes from the review evidence. Missing or unfamiliar reasons
  read `unknown`. A review does not mean that the PDF was wrong.

  `validations` counts the reports that `validation_reports` retains for
  `identity_review` and `conclusive_doi_mismatch` during the run. Three
  reports for one digest count as two duplicates. Three distinct digests
  count as none. Rechecking one candidate replaces its previous report.

  A missing table gives `null`. The trace never opens a PDF.

- `model_stops` lists each `model_blocked` gate, so one job can appear more
  than once. `blocker` is the reason the model gave. `decisions` counts the
  model's decisions in that attempt up to the stop. A value of 1 means that
  the model stopped on its first decision.

  `page` describes the page of the last decision: `content_type`,
  `http_status`, `text_lines`, and counts of enabled controls. `controls`
  counts all of them and `links_pdf` those that point to a PDF.
  `file_controls` also counts labels with the word "PDF" or "download".
  `pdf_path` says that the address has a segment such as `pdf` or `epdf`.

  The daemon stores no address, title, label or page text here. An unfamiliar
  media type reads `unknown`. Older databases give `null`.

  `kind` takes the first case that applies:

  - `pdf_shown`: the tab held a PDF or stood at a PDF address.
  - `file_control_present`: the page had an enabled file control.
  - `controls_only`: it had enabled controls, but no file control.
  - `empty`: it had no enabled control. Check `text_lines` for text.
  - `unknown`: the event does not describe the page.

  A kind does not prove that the paper was available. A PDF address can
  show an error page, and a file control can lead to another document.

`queued_only` explains each paper whose report snapshot says `queued_only`.
A snapshot counts only the current attempt, and a retry starts a new one.
A paper that drove, failed and rejoined the queue therefore also reads as
queued only. `kind` separates these cases:

- `never_drove`: the run has no driving acknowledgement for the paper.
- `drove_before_snapshot`: it drove before the snapshot, usually in an
  earlier attempt.
- `drove_after_snapshot`: it first drove after the runner recorded its result.
- `drove_after_cancel`: it first drove at or after its cancellation. Do not
  count this as progress.

`last_wait_ms` runs from the last queued acknowledgement before the snapshot
to the next drive, the cancellation or the end of the run.

`drives` lists each driving acknowledgement. `queued_peers` counts the other
papers in the queue at that moment. `end` and `held_ms` give the recorded
event that normally ends a drive. The store does not record when the browser
releases its drive slot. A drive without `end` has `timeout_like` when another
drive follows. True means that the next drive started 175 to 200 seconds
later, which matches the browser's three-minute limit. This is an inference.
Look for a `handoff_parked` close at that time in the daemon log.

`claims` gives the first and last write of each browser claim, not the phases
between them. `paced_opens` starts with the second paced open. It lists the
claims that ended since the previous one. A live claim can block the pacer,
but the store does not record the blocker, so a match does not prove the cause.
For an idle slot, check `browser.queue_hold` in the timeline. The extension
reports the condition it saw at that check. Older runs lack these events.

For ordinary use, run `python3 scripts/cohort-trace.py --recent 100 "$DATA_DIR/papio.db"`.
This counts distinct jobs and event occurrences separately. A paper can
reach review and later become ready. The sample includes unfinished jobs.
It measures recorded activity, not independent PDF verification.

## Share provider limits between isolated runs

Set `PAPIO_PROVIDER_BUDGET_DIR` to the same absolute directory before
starting each benchmark daemon and running `live-cohort`. Keep that directory
outside the disposable job stores. The runner checks the running daemon
before it submits work. If you leave the variable unset, the runner skips
that check. Separate job stores alone do not give you separate provider quotas.

With the shared budget enabled, `scripts/live-cohort-check.sh` writes
`requests.json` beside the report. It counts requests from all clients that
use the ledger during the run. It includes supported metadata and discovery
requests, but excludes browser traffic, PDF transfers, token exchanges and
unmetered sources such as LibKey. Run only one client during the measurement
if you want to compare request counts per fresh verified paper.

`fresh_verified_per_request` uses the runner's broad count, including late
results. For an unattended run, use `fresh_autonomous_audited_works_per_request`.
This counts each work once and excludes late results, wrong accepts, recorded
actions and papers without an independent match. `excluded_rows` lists the
reasons. A partial count gives a lower bound. A null ratio means the run
lacks a usable denominator or enough evidence for a rate.

## Running it

```
make live-cohort                                   # the committed public cohort
make live-cohort COHORT=dev/scratch/backlog.json   # your own works
go run ./cmd/live-cohort -cohort <file> -force -budget 6m -out dev/scratch/after.txt
```

The daemon must be running; the tool refuses rather than autostarting one, so a
run always measures the daemon you meant. Flags worth knowing:

| flag | effect |
|---|---|
| `-force` | submit a new job even when a prior run or a live job already owns this work. Use it only when you intend another acquisition. |
| `-budget` | per-work settlement budget. A work still working at the budget is recorded `timed_out`, which is a result, not an error. |
| `-park-settle` | how long a job seen in `awaiting_human` or `needs_review` must stay there before the run believes it. Default 60s. Those states are **not terminal**. A stop that only a person can end needs at most 60s. |
| `-keep` | keep every job the run created. By default a created job that produced no artifact is cancelled. |
| `-no-store` | skip only the untried-candidate column. The runner still checks the store for submissions with missing responses. |
| `-authenticated -resolver NAME` | require recent sign-in evidence for this resolver (incompatible with `-force` or `-auto-import-key`). |
| `-auto-import-key KEY` | ask the daemon to import into Zotero without waiting for the independent audit. |
| `-audited-import-key KEY` | request [audited delivery](#audited-delivery) to Zotero only after a fresh match (`-delivery-executable` required). |
| `-delivery-executable ABSOLUTE` | specify the exact absolute path to zotio only with `-audited-import-key`. |
| `-journal` | path to the durable submission journal. The default is `<data-dir>/live-cohort-journal.json`. Keep it with the data directory across interrupted runs. |
| `-json` / `-out` | machine form, and write the report to a path as well as stdout. |

### The stop rule

Every run watches the store for signs that a publisher wants *papio* to stop.
No flag turns this off, and `-keep` does not keep a job that the rule cancels.
The rule ends with the run: jobs that `-keep` leaves are no longer watched.

| sign | effect |
|---|---|
| The browser meets a block page or a rate-limit page (`provider_outcome` `rate_limited`), or a request outside the browser for a PDF or an article page gets HTTP 429 | The run stops. It submits nothing more, cancels every job without a paper, writes the report, and exits 1. |
| A security check stays open for 5 minutes | The run cancels that publisher's other papers. Papers from other publishers continue. |
| The runner cannot read the store for 1 minute | The run stops. |

Requests already on their way can still finish, and the run keeps any paper
that arrives first. Papers that the rule cancels get the outcome `withheld`.
They count neither as met nor as missed. `stop_rule` in the report names the
cause. `live-cohort-compare` rejects a report with withheld papers.

Papers belong to the same publisher if their DOI prefixes share a site, such as
10.1002 and 10.1111. An unlisted prefix counts as its own publisher.

HTTP 403 on a direct download does not stop a run, because several hosts give
that answer to every client that is not a browser. `direct_refusals` counts
these answers for each host. Read it after each run: a new host or a higher
count is a warning.

The journal records a work's request ID before its submit call. If a response
goes missing, *papio* reads the store for that request ID, including terminal
jobs. A later run checks unresolved journal entries before it submits the same
work. If it cannot prove the prior request did not create a job, it skips the
work and names the request ID. Do not delete the journal to clear an ambiguous
submission; inspect the named request first.

## Replay reports and plan a panel offline

`live-cohort-replay` reads local JSON files. It never contacts the daemon.
Keep the output private. Put flags before the report paths.

```sh
go run ./cmd/live-cohort-replay dev/scratch/before.json dev/scratch/after.json
go run ./cmd/live-cohort-replay -cohort "$SOURCE" -resume -limit 5 "$FIRST" "$SECOND"
(umask 077; set -C; go run ./cmd/live-cohort-replay -cohort "$SOURCE" \
  -outcome timed_out -limit 3 -panel-only "$LAST" > dev/scratch/timeouts.json)
```

To count distinct papers across different panels, use the offline totals:

```sh
go run ./cmd/live-cohort-replay -metrics-only "$FIRST" "$SECOND"
```

Read `arms` for the separate runs and `combined` for their union. This
mode does not pair rows or compare outcomes. It rejects repeated runs,
jobs and request IDs. For a matched comparison, use `live-cohort-compare`.

- `requested_works` counts distinct identifiers, not row labels. Title-only
  requests stay in `unidentified_rows`. One slash and two slashes after
  the DOI registrant can name different papers.
- `verified_works` counts distinct works with verified files. `exact_pdfs`
  counts distinct file digests. Two copies of the same PDF for the same
  work count as two verified rows, one work and one file.
- `fresh_audited_works` requires a fresh file and an independent match.
  Keep `cached_only_works` separate.
- `human_boundary_rows` counts requests for help. A sign-in return or a
  request for help does not prove that anyone acted. Check `observed_actions`
  for commands such as a review decision or a manual PDF supply.
  A person or an agent can issue the same command.
- `stages` gives the sum of observed milliseconds across jobs, not elapsed
  time for the run. Concurrent jobs can overlap. Check `partial_rows`
  and `unmeasured_rows` before comparing totals. Older reports have no
  measurements of stage time or operator actions.

For one work, inspect `results[].measurement.stage_ms`. The clock covers
retries and follows a correction to the replacement job. Each interval
belongs to one stage. A missing stage has no measurement. If the last
stage stays open, the clock stops at the last observation and `partial`
marks the result as a lower bound.

The timeline orders runs by start time. Check each work's stop reason,
permission error, gate refusals and coverage gaps. Counters cannot establish
event order or prove that a gate caused the final stop. An offer alone
does not show that the browser acted.

Read `efficiency.works_with_model_decision` before counting model calls.
It counts each work once, even if the model acted on both sides of a DOI
correction. `agent_audited_matches` counts fresh matches where the agent
produced the winning file. A decision alone earns no credit.
`samples_without_retry_history` counts samples where an older report
can hide previous attempts. Use the event database to check those runs.

`automatic_matches_no_recorded_intervention` counts fresh matches from
the daemon, an adapter or the agent. The winning attempt must report an
empty intervention list and no sign-in return. A missing list does not
count. This measure can include a paper with a request for help that
nobody answered. It does not change the grade or prove nobody helped.
Check `unknown_keys` for works without complete usage records.

Supply `-cohort` to check each panel against its source and find missing works.
Use `-key` repeatedly to select specific works. `-outcome` targets the latest
run. `-resume` excludes results and skips from every supplied report except
confirmed cancellations before submission. Keep the submission journal.
For rotation, pass `next_offset` as `-offset` with the same filters and source.
`-panel-only` emits a cohort instead of the analysis.

The preview sums the latest complete usage records for each selected key
from jobs without cache hits. Check `unknown_keys` before using that subtotal.
Requests count model reservations. Recorded job spend does not predict a
price ceiling. The efficiency ratio includes failed attempts and counts only
fresh, on-time verified PDFs that pass the independent audit and expectation
safety check. A null ratio means no such match in the sample.

## Compare institutions and check for regressions

The private panel combines 30 past failures with 18 public controls.
It covers 47 papers and one unregistered DOI. It overrepresents difficult
routes by design. Keep the inputs, reports and resolver names private.
From the repository root, build the panel offline with `jq`:

```sh
(umask 077; set -C; scripts/live-cohort-mix.sh dev/scratch/failed-v1.json > dev/scratch/reliability-48.json)
```

The following command **submits real jobs**. Run it separately for each
configured resolver. Set `PROFILE` to its local name and `RUN` to a unique
label. Keep the budget and park window constant.

```sh
go run ./cmd/live-cohort -cohort dev/scratch/reliability-48.json \
  -resolver "$PROFILE" -budget 30m -park-settle 15m \
  -json -out "dev/scratch/$RUN.json" >/dev/null
```

Use `outcome_summary` for distinct works. Only an import receipt confirms
delivery to Zotero. A verified PDF in the cache does not. An unattended
result requires evidence about operator actions, not just a lack of errors.
The time percentiles cover stops as well as successes. The decision cost
includes attempts that did not produce a PDF.

Compare `grades` in each report by `resolver`. Each grade gives a count
and p50 and p95 seconds from submission to observation. The resolver
identifies the requested profile. It does not establish which institution
supplied a PDF. An open route can win before any institution sees the job.
A later run can reuse a PDF from an earlier run, even with `-force`.

- Count `fresh_autonomous_verified` only for a verified, uncached PDF with
  no action record or authentication return. The daemon, adapter or agent
  must have produced it and recorded an empty intervention list.
- `assisted_verified` includes uncertain attribution, including older
  reports without intervention evidence. Compare `producer`,
  `producer_basis` and `producer_interventions` before attributing a gain.
- `cached_verified` measures reuse. `unverified_ready` needs a check of
  `verification_note`. A late completion keeps its original stop grade
  unless the expectation check finds a wrong accept.
- `refusal` covers `unavailable` and `submit_failed`. Check `outcome` and
  `stop_detail` to distinguish an expected negative from a submission error.
  `failed` includes ambiguous submissions. Check the journal before retrying.
- Inspect `wrong_accept` and `identity_review` against the citation and
  retained PDF. The expectation check cannot detect every wrong PDF.
  Check `delivered` separately for a verified PDF with a filing receipt.

### Opt-in checks

`scripts/live-cohort-check.sh` previews the public panel without submitting
jobs. It needs Bash and `jq`. Live runs also need Go and the running daemon.
The public check allows eight minutes per work. The script refuses
overlapping runs. It never forces acquisition or requests Zotero imports,
even with `--authenticated`. The daemon can still retain PDFs and run
configured filing hooks.

Before submitting jobs, the script rejects a `--baseline` that requests
either kind of Zotero import. For [audited delivery](#audited-delivery),
run `live-cohort` directly.

Use `--authenticated PANEL` for a private panel of 1 to 48 works.
Include subscription papers that require a browser and some open controls.
This mode allows 30 minutes per work and 15 minutes to confirm a park.
It does not sign in. Before submission, the runner asks the daemon for
recent sign-in evidence from the active browser for the exact resolver.
A passing check for a different library does not count. A failed drive or
delegation check stops this measurement, not ordinary acquisition.

For an authenticated run with a development daemon, the active extension
must report a clean build from the same commit. Check `papio browser sessions`
before the run. A pending session does not count. The runner records
`worker_revision` at the start. It cannot detect a later browser switch.

To require an exact revision with a release daemon too, set
`PAPIO_EXTENSION_REVISION` to the full 40-character lowercase Git commit.
Without this setting, a release daemon skips the revision check.

Preview either panel offline:

```sh
scripts/live-cohort-check.sh
scripts/live-cohort-check.sh --authenticated dev/scratch/reliability-48.json
```

Only `--live` submits jobs through this script. The following example
**submits real jobs**. Omit `--baseline` for the first measurement.
Inspect that run before you choose a fixed baseline. Do not replace it
automatically after a comparison.

```sh
scripts/live-cohort-check.sh --live --resolver "$PROFILE" \
  --authenticated dev/scratch/reliability-48.json --baseline "$BASELINE"
```

Each run writes to its own directory under `dev/scratch/live-cohort-check/`.
Check `partial.json` and `run.log` after a measurement failure. Check
`comparison.txt` and `compare.log` after a comparison alert.
To compare two complete reports offline:

```sh
go run ./cmd/live-cohort-compare -baseline dev/scratch/before.json -current dev/scratch/after.json
```

Use distinct runs and request IDs with the same resolver, panel, timing and
submission policy. Add `-cohort "$PANEL"` to either comparison mode to check
both reports against the complete panel. Without it, both reports can omit
the same work. The panel digest covers each full request, expectation, key and
source in key order. Older reports without the digest and timing fields
cannot establish a match. Keep them for diagnosis only. The script checks
settings and work keys before submission. The full comparison runs
**after** acquisition. A bad baseline does not undo jobs.

For authenticated runs, compare the same sign-in evidence at the start.
`fresh_institutional_verified` counts on-time, uncached, verified PDFs
whose accepted candidate records a direct or resolver browser route and
a warm session or fresh authentication. This evidence does not identify
the institution that paid for access. A cache hit can carry the original
candidate's route. It cannot demonstrate that the route still works.
A comparison needs institutional evidence and an independent PDF match
for a common work. It flags each loss of institutional evidence, even
when a cached or open PDF replaces the browser download.

A nonzero exit can mean a regression, a persistent fault, insufficient
evidence or incompatible reports. Inspect the individual work records.

### Compare coverage across two resolver profiles

Run the authenticated panel separately for each profile. Finish the first
run before starting the second. Use the same panel and settings. Compare
the two complete reports offline, in time order:

```sh
go run ./cmd/live-cohort-compare -paired-profiles -baseline "$FIRST" -current "$SECOND"
```

This mode requires distinct profiles. Each run needs its own sign-in
evidence. The output labels the profiles `baseline` and `current`.
Keep the output private because it includes work keys.

Each work counts once in `overlap`, `baseline_only`, `current_only` or
`unresolved`. The union counts the first three groups. Only on-time,
verified PDFs with a matching independent audit count. A cache hit gives
no fresh credit. A work in one profile alone does not prove the other
profile lacks access. Assisted counts include uncertain automation.
Institutional evidence describes the browser route and session.
The supplying institution remains unknown. Use the default comparison
for regression checks within one profile.

## Reading the report

Two numbers, in a fixed order, and the order is the discipline:

1. **WRONG ACCEPTS** — works papio filed an artifact for when the cohort's judge
   said it should not have. This is the primary, unconditional gate. A change
   that raises it does not ship whatever it did to throughput. A wrong paper
   under the right citation is the worst outcome papio has.
2. **ready no action** (`autonomous_ready`) counts jobs that reached `ready`
   or `imported` without a human action record. Compare this count only after
   wrong accepts stay flat or fall. **Ready with action** (`assisted_ready`)
   means the job or its predecessor had an action record. Neither count tells
   you whether a person intervened.

Read the evidence for each work separately:

- `independent_audit` checks retained bytes against the digest and PDF
  identity against the original panel citation, even after a DOI correction.
  For a DOI-only request, put `expected_citation` beside `request` to add
  a title, authors and year for the audit alone. Take these values from
  an independent bibliography, not the downloaded PDF or job metadata.
  Do not repeat fields from `request`. The runner includes the citation in
  the panel digest but does not send it to the daemon.

  A mixed panel can have complete citations for some works and gaps for
  others. Use a local Crossref works response with one work or `message.items`.
  The first command writes private panel JSON to stdout. It fills gaps by
  original request DOI and rejects conflicting citations. Save the output
  separately from the original. The second command takes exactly one JSON
  report, checks retained PDFs against the new evidence and prints counts only.

  ```sh
  go run ./cmd/live-cohort-replay -cohort ORIGINAL -citations CROSSREF
  go run ./cmd/live-cohort-replay -cohort ORIGINAL -citations CROSSREF -reaudit-dir DATA REPORT
  ```

  For the second command, use the exact original panel and the data
  directory from the run. If the original had no citations, you can also
  add them to a copy without changing other fields. Run
  `go run ./cmd/live-cohort-replay -reaudit-dir DATA -cohort PANEL REPORT`.
  Replay never changes the report or files a PDF.

  Install `pdftotext` for text extraction. Optional tools `pdftoppm` and
  `tesseract` can read a scanned first page. Read `bytes` and `identity`
  separately. The comparison flags a missing audit, damaged or unreadable
  bytes and any identity other than `match` in either run.
  An inconclusive result cannot establish a match. The audit does not
  change validation, acquisition grades or daemon auto-import. It determines
  whether a selected PDF qualifies for [audited delivery](#audited-delivery).
  Include titles and authors when possible. A DOI alone can match an
  unmarked citation. Without a title, the audit reports uncertainty
  rather than a mismatch when it finds a different DOI.

- `browser_adoption` means *papio* accepted a browser download after
  `adopt_browser_download`. The report takes `producer`, `producer_basis`,
  `adapter_id`, `adapter_version` and `producer_interventions` from the
  current attempt's producer record for the accepted PDF digest.
  `producer=adapter` with `producer_basis=adapter_receipt` identifies the
  packaged adapter that started the download through the browser API.
  A click alone cannot establish this. With `producer=unknown`, an adapter
  ID can identify an adapter that stopped, not who started the download.
  The comparison shows both runs. Older reports can omit the adapter fields.
  A `sign_in` intervention still rules out `fresh_autonomous_verified`.
- `browser_queue` summarizes the current attempt through readiness or
  observation. Compare `queued_only`, `queued_only_reoffered`, `promoted`,
  `reoffered`, `repeated_returns` (two or more), and `permission_stops`
  as counts of works. A permission stop means a work without an artifact
  recorded a missing or lost permission. It does not establish the cause.
  `with_queued_accept`, `with_driving_accept`, `with_page_capture`,
  `with_model_decision`, and `with_download` also count works.
  `permission_yields` counts events where the browser gives back a
  slot but keeps the tab for a site grant. These do not count as
  `queued_accepts` and cannot establish a promotion.
  The other totals count events. `offers` and `reoffers` count
  `handoff_offered` and `handoff_reoffered` separately.
- Inspect `results[].browser_queue` for each work. `queued_only` means
  the browser acknowledged a queue position but never acknowledged driving.
  `promoted` means a driving acknowledgement followed a queued one,
  possibly on a later offer. Neither an offer nor an acknowledgement proves
  page activity. Check `page_captures`, `download_starts`, and
  `download_completions` separately. Completions count browser reports
  with a download ID, not unique files or verified PDFs.
  Older reports lack these diagnostics.
- `queue_holds` counts observations and `with_queue_hold` counts works.
  For each work, `latest_hold_reason` names the last condition the browser
  saw. For example, `presence` means the browser needed someone present.
  `session_evidence` means it lacked evidence of a working session.
  A later drive can succeed. No event means no observation, not a free slot.
- `model_admission` counts works by the label in `results[].model_admission`.
  A work with no browser evidence or open handoff has no label. For the
  current attempt, `decision` wins even if a later action fails. Otherwise
  check the last request (`request_without_result`, `request_stale`,
  `request_exhausted`, `request_unavailable` or `request_unknown`).
  Without a request, look for a `worker:` reason, a `gate:` refusal or a
  permission stop. A resumed drive clears earlier blockers.
  On older peers, or without a specific reason, check the stage:
  `no_offer` means an open handoff had no recorded offer, `offer_without_ack`
  means the browser did not acknowledge one, and `queued_only` means it
  never reported driving. `drive_without_decision` and
  `download_without_decision` do not establish why the model did not act.
  The comparison shows the label alongside producer evidence. It does
  not change the grade.
- `model_across_attempts` counts requests, decisions and distinct works
  with a decision across retries and DOI corrections. A retry resets
  `browser_queue`, but it does not refund a model request.
  `earlier_attempt_usage` covers retries of the observed job.
  `predecessor_usage` covers the original job before a DOI correction.
- `model_requests` counts reservations. `model_decisions` counts only
  `browser.agent_decision_completed` events with `outcome=decision`.
  A decision does not prove the browser executed it. At the report and
  work levels, `agent_gate_refusals` counts refusal events by gate name.
  The report omits empty maps and groups unfamiliar names under `unknown`.
- `auth_returns` counts `browser.auth_returned` events in the current attempt
  through readiness or observation. `last_auth_return_to_ready_seconds`
  measures the gap from the last return to acceptance. A return alone does
  not prove access, successful sign-in, or human help.
- For a stalled job, `provider_permission_error` reports the last missing
  or lost permission in this attempt. Check the extension's site access for
  the provider. The event does not prove that the permission still blocks it.

Same discipline as `dev/identity-corpus.md`, one layer up, for the same reason:
the thresholds it protects were once tuned against a measurement nobody saved.

Three supporting sections carry the diagnosis:

- **WHY THEY STOPPED** groups every non-ready result by outcome plus its stop
  detail — the open action kind, the terminal reason, the last transition
  reason. `papio status` prints the same sentence for forty-five different
  jobs; a report that only counted states would reproduce that blindness at
  scale.
- **asked a human while holding an untried candidate** counts works that stopped
  for a person while at least one fetch candidate was still `pending` — never
  attempted. It is the direct measure of papio asking for help with work it had
  not finished itself. "Untried" excludes `retryable` and `invalid` (tried and
  failed) and `skipped` (passed over for a stated reason) on purpose: the
  column answers one narrow question and a looser count would answer a softer
  one nobody asked.
- **SKIPPED** lists works the run did not measure. Every skip is printed because
  it changes what each rate above is a rate *of*.

## The unattended rule

A run never answers a human action, never opens a handoff tab, and never drives
the browser. A job parked on a person is a **settled measurement**, recorded
with the action kind that parked it.

That is not a limitation, it is the measurement. papio's field problem is not
that humans answer slowly; it is how often papio needs one at all. Grading an
unattended run against a human-judged cohort is what turns "papio asks for too
much" from an impression into a count.

It also means a `ready_after_human_boundary` expectation is **met** by a job
that parks at the boundary. Reaching the boundary is the whole of what papio is
responsible for there.

### A parked sighting is confirmed, not believed

`awaiting_human` and `needs_review` are **parking** states, not terminal ones.
They release the job lease so the scheduler moves on, but the daemon can and
does advance out of them without any human — a browser route completes, a
sibling sign-in lands, a re-check finds a copy.

The first real backlog run recorded this the wrong way round.
`job_d0acd0940b8d3294c0d14281f8` was observed parked on an `openurl_handoff`
at 324 s and reached `ready` 40 s later, so the report counted a success as
part of the human wall it exists to measure. An instrument that misreports in
the direction of its own thesis is worse than no instrument.

So a parked observation is held for `-park-settle` (60 s by default) and
re-read before it is recorded. The runner records a terminal acquisition
state immediately. Delivery can still change `ready` to `imported`.
The window does not *prove* a park is final — it bounds how
wrong the human-boundary counts can be, and the report prints the window it
used beside them for exactly that reason. Windows overlap, because one loop
drives every job, so confirming every park in a thirty-work cohort costs about
a minute overall rather than a minute per work.

A longer window does not apply to a stop that only a person can end. The run
records a `needs_review` job after 60 s of unchanged evidence if its one open
action is a bound `verify_identity` or `unsafe_pdf` review, or a rejected file
that the operator must remove. Any new event or action revision starts the
60 s again. Open handoffs, sign-ins, terms steps, retries, queued or active
browser work, and daemons that omit this evidence keep the full window.

## Measure acquisition and delivery separately

Use `-resolver NAME` to select a configured resolver for the whole run.
That selects an institution, not a sign-in. Do not answer prompts or move
individual jobs during an unattended measurement.

Compare `fresh_verified` with `cached_verified`. Both require a verified
artifact. Neither proves delivery. `zotero_delivered` counts receipts for
requested imports with both parent and attachment keys. `folder_delivered`
counts matching managed-folder receipts. `delivered` counts papers, not
receipts. A duplicate or a no-op is not a new Zotero delivery.

Inspect `acquisition_misses` even if the expectations pass. A sign-in prompt
can meet an expectation without yielding a paper. If the daemon corrects
a request, `job_id` still identifies the original. `corrected_job_id` names
the replacement. The original budget covers both jobs.

### Audited delivery

By default, the runner requests no Zotero imports. For **real imports**,
confirm the destination library separately. `papio zotio preflight --delivery`
checks the route but cannot identify the library.

For either import mode, use each exact panel `key` once. Its `expected_class`
must be `autonomous_ready` or `ready_after_human_boundary`. The keys select
imports only. The runner still processes the whole panel.

For audited delivery, pass `-audited-import-key KEY` for each selected paper
and `-delivery-executable ABSOLUTE` once for the exact absolute path to zotio.
The runner checks the path and requires a ready connector that stores
attachments for new and existing items. It checks before submission and
again before planning each import.

The runner sends `auto_import: false` for every paper. It can file a PDF
while other jobs run, but only for a new job that reaches `ready` on time.
It skips cached PDFs and requires both verification and an independent
match. Check `import_status` and `import_reason` for each selected paper.
Only a receipt confirms delivery. Cleanup does not undo an import.

Do not combine audited delivery with `-force`, `-no-store` or `-auto-import-key`.
For an authenticated run, add `-authenticated -resolver NAME` to the
direct `live-cohort` command. To match the script's authenticated timing,
also pass `-budget 30m -park-settle 15m`. Compare runs with the same import
mode for each key, including when comparing resolver profiles.

## Side effects, stated plainly

A run submits **real jobs** to your daemon. It spends real source budget and
reaches real providers. Two guardrails, both deliberate:

- The runner sends `auto_import: false` for every work unless you select that
  work with `-auto-import-key`. The daemon's default cannot opt a work in.
  To test daemon auto-import without waiting for the independent audit,
  first check the PDF route with `papio zotio preflight --delivery`.
  Confirm the destination library separately. A connector that answers
  does not tell you which library will receive the paper. Then pass
  `-auto-import-key KEY` once for each paper you want in that library.
  The daemon can retry an import after the run ends. Cleanup does not undo it.
- Cleanup cancels every job the run created that produced no artifact. A job
  that reached `ready` is **kept and named in the report**, and that is not a
  courtesy: `ready` is terminal, so `papio jobs cancel` refuses it
  (`was already ready; nothing to cancel`). Review the report's `KEPT`
  entries. `papio jobs forget JOB_ID --confirm` clears the acquisition
  history and private temporary files. It keeps the job ID, published PDFs,
  exported files and library attachments. Use an isolated profile for a run
  you intend to discard.

An interrupt stops new submissions. Cleanup uses its own short deadline to
cancel jobs without artifacts. If a cancellation fails or stays uncertain,
the report names the job and shows a manual cancel command. A missing submit
response stays ambiguous until the store confirms the request's job; the
report names that request instead of claiming the submit failed.

The safety lookup opens `papio.db` read-only, even with `-no-store`. `mode=ro`
refuses writes, but reading a WAL database can recreate the `-wal` and `-shm`
files after the daemon closes. The next daemon open can reuse those files.

## Cohort files

The format is `papio-bench-cohort/1` — the same schema `papio bench` reads, so
one cohort can be run hermetically and live. Strict decode and a closed
`expected_class` enum: a typo'd field fails the load rather than silently
running a weaker measurement than the file claims.

`dev/cohorts/open-access-v1.json` is the committed baseline. Every work is a
real, public paper, so the file belongs in the repository. Its judgements were
verified against the Unpaywall API and each entry's `source` records that.
**Re-verify before trusting an old run**: a work can go open access, and then
the expectation is wrong rather than papio being right.

A cohort drawn from your own backlog is the more useful measurement and must
**not** be committed — it names your reading. Keep it in `dev/scratch/`, which
is gitignored, the same rule `dev/identity-corpus.md` applies to its reports.
To build one, take parked works from your own store:

```
sqlite3 "file:$HOME/.local/share/papio/papio.db?mode=ro" \
  "SELECT json_extract(work, '\$.doi') FROM jobs WHERE state='awaiting_human' LIMIT 30;"
```

then judge each one by hand. The judgement is the expensive part and it is the
part that cannot be automated: `expected_class` records what a person believes
should happen, and a cohort that grades papio against papio's own opinion
measures nothing.

## Before and after, one increment at a time

```
go run ./cmd/live-cohort -cohort <file> -force -out dev/scratch/before.txt
# change exactly one thing
go run ./cmd/live-cohort -cohort <file> -force -out dev/scratch/after.txt
diff dev/scratch/before.txt dev/scratch/after.txt
```

Unlike `identity-corpus`, a live run is **not** reproducible: providers change,
sessions expire, rate limits bite, and the institution's holdings are not
yours to hold still. Read a one-work difference as noise and a shift across the
cohort as signal, and re-run a surprising result before believing it.

## Exit status

It is a measurement instrument, not a gate. It exits 0 once the run completes,
even with wrong accepts, because a caller comparing two runs needs both to exit
0 for the comparison to happen at all. It exits 1 only when the run could not be
taken: no cohort file, a malformed one, or no daemon.

## The first baseline, 2026-09-19

Recorded here because it is the number every later run is compared against, and
because the reason this tool exists is that the previous baseline was nobody's.

**`dev/cohorts/open-access-v1.json`** (18 works, run twice — 02:48Z and 03:10Z,
with identical verdicts):

```
WRONG ACCEPTS      0
autonomous ready   9 of 18   50.0%
expectation met    13 of 18   72.2%
```

**`dev/scratch/backlog-v1.json`** (26 works from this operator's own store,
judged against Unpaywall; this run predates the parked-state confirmation fix):

```
WRONG ACCEPTS      0
autonomous ready   0 of 26   0.0%
expectation met    17 of 26   65.4%
outcomes           human_boundary 22, unavailable 3, timed_out 1
```

Both runs report zero expectation-based wrong accepts. This metric checks
outcome classes; it does not inspect whether an acquired PDF is the right
document. Zero therefore does not establish artifact identity safety.
The backlog result also undercounts at least one completion: a recorded
handoff reached `ready` before the run ended.

Five public-cohort works marked open access still stopped for a person.
Open-access metadata establishes availability, not whether a particular
download route works in the current session.

The baseline exposed these failures:

1. **The Europe PMC fallback reached a PDF that the extension treated as
   HTML.** In the 03:10Z run, PNAS, OUP, JMIR, and MDPI produced `ui_changed`
   outcomes on `europepmc.org`. The initial report attributed those outcomes
   to a missing article adapter. Later inspection corrected that diagnosis:
   the retained captures are Chrome PDF shells at `/api/getPdf`, with no
   article metadata to classify. A native capture of the PNAS route and a
   desktop screenshot confirm an 11-page PDF at
   `/api/getPdf?pmcid=PMC8053968`. No `adapter_id` alone does not distinguish
   a missing adapter from a direct PDF that entered the wrong classifier.

2. **Honest failure is slow.** An unregistered DOI took 306–420 s to report
   `doi_not_registered`. One backlog work (`10.3316/informit.…`) never settled
   inside a 7-minute budget at all.

3. **Every stop looks the same to the operator.** 21 of 26 backlog works parked
   on `openurl_handoff` with identical guidance text. That is the wall
   `papio status` prints, reproduced under measurement.

One work exposed a defect in this tool rather than in papio, which is recorded
under "A parked sighting is confirmed, not believed" above.

## Track 2 measurement, 2026-09-19

Run `20260919T085928Z` uses the same 18-work public cohort, a 7-minute budget,
and a 60-second parked-state confirmation window:

```
WRONG ACCEPTS      0       (expectation-based, not a PDF identity audit)
autonomous ready   12 of 18   66.7%
expectation met    16 of 18   88.9%
outcomes           autonomous_ready 12, human_boundary 5, unavailable 1
```

The raw report is local at `dev/scratch/live-cohort-track2.json`.
The earlier public baseline records 9 autonomous completions. The three new
ones — PNAS, JMIR, and OUP — use direct Europe PMC HTTP downloads, not the
extension. Previously acquired works can also reuse local artifacts.
This comparison therefore does not isolate the effect of the browser change.

The MDPI work (`10.3390/ijerph17186469`) supplies the live browser proof.
It parks at 09:01:58Z, queues its Europe PMC handoff, then downloads at
09:05:08Z and reaches `ready` without intervention. The retained file has
13 pages and the requested DOI. The extension records a direct delivery from
`europepmc.org`; no provider outcome enters the HTML classifier.
This is later than the report's confirmed parked observation, so the raw
report still counts MDPI as a human boundary. Thirteen cohort jobs actually
hold PDFs by cleanup; only twelve meet the report's autonomous definition.

The run also exposes two cleanup defects in the instrument. A nil IPC result
destination reports `json: Unmarshal(nil)` after cancellation already commits.
Cancellation also succeeds without changing an already-ready job. Cleanup now
decodes the acknowledgement and reads the resulting state before reporting
either cancellation or a retained artifact. Four parked jobs in this run are
actually cancelled; MDPI remains ready. The raw report preserves the original
decoder errors rather than rewriting the measurement.

Separately, the original PLOS mismatch example reaches `ready` and yields the
correct five-page paper. Its new live attempt succeeds through Europe PMC
direct HTTP. Regression tests, rather than that live attempt, establish that a
wrong first candidate now yields to a correct second candidate. Tests also
cover exhaustion, quarantine integrity, cancellation, and atomic review
parking; reverting each relevant change makes its regression fail.

The proposed claim-expiry predicate change does not ship. A settled
institutional effect can acknowledge navigation while the PDF remains
unresolved. The existing expiry rule and its late-result regression correctly
protect that claim. Changing the rule to protect only occupying permits breaks
the regression and can allow duplicate work.

Neither run requested a Zotero import. This Track 2 run plus the separate PLOS
probe leave fourteen additional ready jobs; papio still has no discard verb.

## Failed-works baseline, 2026-12-10

Run `20261210T033851Z` uses a private cohort, `dev/scratch/failed-v1.json`:
30 works whose latest job had failed for the operator (parked, in review,
unavailable, or cancelled after a browser step), with no `ready` or `imported`
job for the same DOI. 128 works qualified; the cohort takes at most three per
publisher. Unpaywall on the run date judges 10 `autonomous_ready` and 20
`ready_after_human_boundary`. It is the cohort to re-run after each acquisition
change, with the same flags:

```
go run ./cmd/live-cohort -cohort dev/scratch/failed-v1.json -force \
  -budget 30m -park-settle 20m -json -out dev/scratch/<name>.json

WRONG ACCEPTS          0       (expectation-based, not a PDF identity audit)
autonomous ready       1 of 30    3.3%
ready, nobody present  2 of 30    6.7%   (autonomous_ready 1, assisted_ready 1)
expectation met        14 of 30   46.7%
outcomes               human_boundary 16, timed_out 8, identity_review 4,
                       assisted_ready 1, autonomous_ready 1
```

Both retained PDFs carry the requested work's title on their first pages.

The windows are long on purpose. A delegated job parks first and is driven
afterwards, so a 60-second confirmation scores a later browser completion as
a human boundary (the MDPI work above). One work here parked on
`open_access_browser_handoff`, was driven 42 seconds later, and reached
`ready` with no intervention recorded. The report calls it `assisted_ready`
because the job opened an action. `autonomous_ready + assisted_ready`
counts completions during observation. The runner never answers an action,
but the report cannot establish whether someone else did.

The job events give the first missed step for each of the 30 works:

| works | first missed step |
|---|---|
| 15 | `browser.handoff_offered` with `requires_auth: true`, accepted as `queued`, never driven: no tab, no page, no agent decision. Institution evidence in the window was `inconclusive` only, and the paced drive was paused. |
| 8 | driven by the browser. One PDF, after the agent chose a control. Seven stopped: no public DOI on the page or a conflicting one (3), no usable control (2), the observation changed after the choice (1), the model answered `BLOCKED` (1). |
| 4 | the daemon fetched a PDF and identity review held it: `conclusive_doi_mismatch` (2), `semantic_or_identity_review` (2). |
| 2 | an offer that needed no sign-in was never driven; one records `challenge_blocked`. |
| 1 | none: direct daemon fetch reached `ready` in 61 seconds. |

The agent decided in 3 of 30 jobs. Half the cohort never reached a page, so
this run measures entry, not decision quality.

Two conditions limit the comparison with later runs. The extension had been
reinstalled minutes earlier with empty storage, so it held no sign-in evidence
for the institution; a run after one completed sign-in is the fairer baseline
for the paywalled works. And 13 works already had a parked job, so `-force`
minted a second job for each; cleanup cancelled all 28 jobs that produced no
artifact.

## Spike runs on the failed-works cohort, 2026-12-10

Three more runs of `dev/scratch/failed-v1.json` the same day. The institution
session was signed out for all of them, so none measures a paywalled paper.

| run | change | ready, nobody present |
|---|---|---|
| `20261210T033851Z` | baseline | 2 of 30 |
| `20261210T052524Z` | each parked job opened once through `papio actions open`, serially (a scratch driver standing in for an automatic opener) | 3 of 30 |
| `20261210T064023Z` | daemon `7bfad564`: publisher-first for every DOI, window-cut DOI fix; no opens | 5 of 30 |

All five retained PDFs carry the requested title on their first pages. The
three gains have three different causes, and only one is a code change:

- One PDF was already fetched and held for identity review. The 1 KiB
  front-matter window ended inside a second printing of the requested DOI, and
  the fragment counted as a competing DOI. `419157ec` drops a DOI that runs to
  the window cut. `make identity-corpus` before and after is identical over
  883 documents.
- One `manual_download` park reached `ready` 19 seconds after it was opened:
  the open sent the job back to resolving and the daemon fetched it. Six other
  manual-download parks went back to resolving and parked again.
- One open-access browser handoff completed in the third run and not in the
  first two. No change explains it; read it as run-to-run variation.

What the opened routes showed, with the session signed out:

- A library discovery route answered `no_entitlement` from the packaged
  adapter 28 seconds after the open, and the job ended `unavailable`. That
  adapter is assisted by design: it reports no entitlement or stops for a
  person, and never downloads. Nine of the fifteen sign-in routes in the
  baseline went there.
- A publisher-first route reached the identity provider's sign-in page
  (`browser.auth_pending`). Nobody answered it for 37 minutes.
- While that sign-in page was open, two handoffs that need no sign-in got no
  answer from the browser in six minutes each. One unanswered sign-in holds
  the whole browser lane.

After `7bfad564`, all fifteen sign-in routes are offered at the publisher
through the OpenAthens redirector: six with a packaged adapter, nine with
adapter id `generic`. None was driven, because each offer still waits for
sign-in evidence. The run's jobs were kept (`-keep`) and one was opened so the
sign-in page is up; what those fifteen do after one sign-in is the next
measurement, and the first that can say whether the agent needs more reach.

## Signed-in pass over the kept run, 2026-12-10

The jobs of run `20261210T064023Z` were kept and driven again after the
institution sign-in, with the same scratch driver opening each parked job once.
A person was present throughout: one sign-in, one route restarted by hand, one
bot challenge answered. Nothing here is an unattended number.

End states over the 30 works: 7 `ready` (5 before the sign-in), 6
`needs_review` (4 before), 16 `awaiting_human`, 1 `cancelled`.

What the fifteen sign-in routes did once the session was live. Sign-in itself
returned in 1 to 10 seconds where the identity provider did not ask again:

| publisher page | result |
|---|---|
| Wiley | `ready`, after the route was restarted by hand (see below) |
| HICSS | `ready`, no help |
| Nature (news item) | PDF downloaded, held `needs_review` |
| JAMA | reCAPTCHA page on landing, 7 s after sign-in returned |
| ScienceDirect | Cloudflare challenge on landing, 9 s after sign-in returned; then a forced re-authentication that failed (below) |
| APA PsycNet, two works | agent decision `BLOCKED` |
| Nature (article) | generic candidate returned HTML; agent decision `BLOCKED` |
| IEEE, ISHS | agent stopped `identity_missing` before acting |
| SAGE | agent stopped `identity_conflicting` before acting |
| Thieme | agent chose one candidate; no download started; landed on the publisher's profile sign-in host |
| ASCO | publisher page says the organisation is not recognised; reported as `browser.auth_pending` |
| Human Kinetics, IEEE (second work) | opened, never driven by the browser |

On the seven pages where the agent got a turn it acquired nothing: three
`BLOCKED`, three stopped by the identity gate before any action, one action
with no download. Both challenges appeared on landing, before any page action
by *papio*.

Faults in *papio* that this pass showed, none fixed here:

- **A page nobody can answer holds the lane.** The ASCO page stayed
  `auth_pending` for 30 minutes; the ScienceDirect job, opened 4 minutes after
  it, was first driven 26 minutes later, and three other opened jobs got no
  browser action in six minutes each. Closing the stuck tab by hand started
  the next queued job within seconds.
- **Closing a job's tab by hand cancelled the job** (`browser_cancelled`).
- **`papio actions open` reports `opened 1 handoffs` when nothing opens.** The
  Wiley job's tab sat on a dead identity-provider page; the open wrote
  `handoff.opened`, the tab was not navigated, and no browser event followed.
- **The extension appears to hold offers until the library discovery site
  itself is signed in.** The popup read "Institution sign-in not confirmed"
  while the OpenAthens session was live and the daemon had re-offered the jobs
  with `institutional_session_live`. A re-offer and an opened handoff made in
  that window were not driven; the first handoff opened after the
  discovery-site sign-in was driven in 2 seconds. One observation, not a
  controlled test.
- **A no-sign-in handoff re-offered by `actions open` on a manual-download
  park needs a second open.** Five such jobs went back to resolving, parked
  again as `open_access_browser_handoff`, and stayed unopened.

One fault outside *papio* that it has to survive: at this institution, three
of the four sign-in flows that went out to the upstream sign-in service ended
at the identity provider's "Stale Request" page: two with a password and
second-factor step, one with only an account choice. The one that returned
followed deleting the identity provider's cookies and restarting the route.
Routes that found the identity provider's session live returned in 1 to 10
seconds. The cause is not established. A parked sign-in tab that a person
answers minutes later is a failing case, so the route has to be restarted
after the sign-in, not resumed.

## Comparison arm: an agent in a second browser, 2026-12-10

The same day, a coding agent tried the 17 works of the kept run that *papio*
had not acquired (16 `awaiting_human`, 1 `cancelled`). It drove a separate
Chrome through a credential tool, with the same institution account and the
same network address, starting each work at the OpenAthens redirector. It is
not *papio* and not unattended; it shows what was reachable that day.

It retained 6 PDFs of 17, each a valid PDF with the requested title on its
first pages. *papio* retained none of the 17.

| outcome | works | detail |
|---|---|---|
| PDF retained | 6 | JAMA, ScienceDirect, Cambridge, Taylor & Francis, Ovid, SAGE (one of three) |
| publisher has no access for this institution, library offers only a request | 7 | ASCO, IEEE (two), ISHS, SAGE (one), Nature (article), Thieme |
| publisher has no access, library resolver names another platform | 3 | APA PsycNet (two) to ProQuest, Human Kinetics to EBSCO |
| publisher restricted, library record says open access | 1 | SAGE; the record's PDF button produced no file |

What the six took:

- The sign-in was one password entry and a stored second-factor key, about
  15 seconds, and it returned. No "Stale Request".
- JAMA and ScienceDirect showed the same challenges as in *papio*'s browser.
  One checkbox click passed each. So the challenge follows the network
  address or the request rate, not the extension.
- ScienceDirect then needed its organisation chooser: type the institution,
  pick it from the list. No second sign-in.
- The rest were a cookie banner to dismiss, a PDF link, and the PDF viewer's
  own download button.
- Four of the six (Cambridge, Taylor & Francis, Ovid, SAGE) were among the
  five no-sign-in handoffs that *papio* re-offered and nobody opened.

What it says about the routes:

- Eleven of the seventeen are restricted at the publisher for this
  institution. No page-driving design gets those there.
- For three of them the library resolver redirects to the platform that holds
  the work. `7bfad564` offers the publisher first for every DOI, which sends
  these three to a page that cannot serve them. The resolver's target should
  win where it names one.
- The agent did not get into ProQuest: its institution sign-in returned to its
  own chooser twice. EBSCO was not tried.

## Spike: the same agent through the extension, no debugger, 2026-12-10

Question: can a general model get the six works the comparison arm retained,
driving the user's own Chrome through extension APIs only? No `chrome.debugger`,
no CDP: the model reads a text outline of the DOM and sends synthetic clicks
and typing from an isolated-world content script.

Pass rule, set before the run: four of six with nobody present, and the other
two with one human click each.

Result: six of six retained, each a valid PDF with the requested title on its
first pages. No challenge needed a click. Four came on the first pass with
nobody present; two needed one addition to the vehicle and came on a second
pass.

| publisher page | pass | actions | what it took |
|---|---|---|---|
| Cambridge | 1 | 4 | click "Save PDF", download the link its menu shows |
| JAMA | 1 | 5 | click "Download PDF"; a 403 check page cleared by itself in 25 s; download |
| Taylor & Francis | 1 | 6 | 403 check page cleared by itself; click "View PDF" (new tab); download |
| SAGE | 1 | 6 | 403 check page cleared by itself; link covered by a cookie overlay, so navigate to its address; download |
| Ovid | 2 | 6 | click "Download PDF"; the PDF shows in the tab; read it from inside the page |
| ScienceDirect | 2 | 6 | click "View PDF" (new tab); read it from inside the page |

How it was run. The spike worker was imported into the development build of
the extension, so it had exactly *papio*'s permissions. Commands reached it
over a second native-messaging host. One driver agent per work, all six at
once, each in its own background tab in a tab group; each took about a minute.
The screen was locked for the first part of the run. The spike code is in
`dev/scratch/ext-agent-spike/` (not tracked) and is removed from the extension.

What the vehicle could and could not do:

- **Synthetic clicks and typing were accepted on every page tried.** That
  includes ScienceDirect's organisation chooser on the first pass: typing the
  institution name filtered the list, and clicking the entry started the
  sign-in.
- **`chrome.downloads.download(url)` is not enough.** For Ovid and ScienceDirect
  it saved an HTML page although the same address showed as a PDF in the tab.
  The download is a fresh request without the page as referrer. A `fetch` of
  the tab's own address from a content script in the PDF tab returned the PDF
  on both. From the article page, the same `fetch` of the PDF link worked on
  Ovid and returned HTML on ScienceDirect, so the PDF tab is the place to read
  from.
- **A link that opens a new window** cannot be clicked from a content script
  (the popup is blocked). Opening its address in a new owned tab worked.
- **An overlay the outline does not list** blocked one click. Navigating to
  the link's address worked. The outline should list what covers a control.
- **Check pages cleared without a click in background tabs** on four publishers
  (the three above and a Wiley page used to check the vehicle first). Earlier
  the same day two of these sites showed a checkbox challenge in *papio*'s own
  tabs. One run does not say why.
- **The sign-in stays with a person.** ScienceDirect's first pass forced a
  fresh institution sign-in: account choice, password, second factor. It
  returned this time, a few minutes after it started. The second pass needed
  none.

Limits of the evidence: one run, six works, one institution, one evening; the
second pass reused the session the first pass left; the driver was a
general-purpose model with free-form tool use, not the one-choice decision
backend. *papio*'s own jobs for these works were not touched and stayed
`awaiting_human`.

## Agent actions v2: first live runs, 2026-12-11

The build of `dev/plans/agent-actions-v2/spec.md` ran against a private cohort
of nine works, `dev/scratch/aav2-nine.json`: the six works of the extension
spike above and the three works that the library holds on another platform
(the comparison arm above). *papio* had acquired none of the nine in the kept
run of 2026-12-10. All runs below used delegated mode, the real daemon and the
dev-loaded extension, with nobody at the computer (the middle of the night).

```
go run ./cmd/live-cohort -cohort dev/scratch/aav2-nine.json -force \
  -budget 30m -park-settle 20m -json -out dev/scratch/<name>.json
```

| run | build | agent | ready | how |
|---|---|---|---|---|
| `20261210T161504Z` | `acaa816d` | off (`[agent]` removed) | 0 of 9 | budget 10m, park-settle 3m |
| `20261210T162548Z` | `acaa816d` | on | 1 of 9 | one PDF by the v2 loop |
| `20261210T173352Z` | `48dc0238` | on | 3 of 9 | two more PDFs by the v2 loop; the first reused |
| `20261210T182452Z` | `0c0d08f3` | on | 3 of 9 | all three reused from the store |

The agent-off run had a shorter budget than the others, and resolving alone
took four to six minutes of it. Read it with the kept run of 2026-12-10 (30
minutes, the older build, 0 of these nine), not alone.

**What the v2 loop acquired, with nobody present.** Three PDFs. Each passed
the daemon's identity check, and each first page carries the requested title.

| publisher platform | decisions | actions | time from the drive start | input tokens |
|---|---|---|---|---|
| Taylor & Francis | 7 | goto, click, wait (4), click | 25 s | 35,499 |
| Ovid (a Lippincott journal) | 1 | save_pdf | 4 s | 18,403 |
| a repository page, then Cambridge | 7 | open, click, goto, goto, click, click, save_pdf | 19 s | 112,934 |

At the backend's listed price for input tokens, the three cost less than one
US cent together. Output tokens are not priced here.

A fourth work reached a restricted article page on SAGE through an
open-access link. The model answered `blocked: no_access`, the extension
reported `no_entitlement` once, and the daemon moved the work to the
institution route at once. That is the route change of spec section 8 working;
the work then waited behind the sign-in below.

**Faults the runs found, and what changed.** Each was fixed and deployed
before the next run.

- *A gate with nothing to see.* On a restricted article page, a side panel
  with the dialog role sat off-screen and held a collapsed sign-in form. The
  page function read its hidden text, raised `credentials_required`, and the
  paper parked as a sign-in wait. A gate now needs a field or a dialog that
  is seen and in the way.
- *The wrong 120 controls.* The same page has 392 links and buttons. The
  first 120 in document order were the site header and about 80 reference
  links. "Get access", "Access through your institution" and "Download PDF"
  were at positions 143 to 345. Controls and text now compete by usefulness
  before the caps, and reference lists go last.
- *A paper offered during another paper's attempt lost the agent.* Its offer
  carried no drive tuple, and the extension parked it with "the daemon has
  not authorized a fresh browser attempt". Every delegated offer now carries
  a tuple, and a start refused for an occupied lane is a wait.
- *Six papers queued for 30 minutes.* A requires-auth offer opened no tab
  with nobody present. The first change let fresh evidence of the library
  site's session waive that rule. It was wrong: the publisher route through
  the redirector ended on the identity provider's account chooser each time,
  the library-site probe wrote the evidence again every few minutes, and the
  next run opened four sign-in tabs for one institution. The rule is now one
  unresolved sign-in per institution, by every autonomous path, and a sign-in
  page met since the last entitled landing stops library-site evidence from
  waiving presence (ADR-0028, amended 2026-12-11). The last run held one
  sign-in tab for 30 minutes and opened no second one.
- *A cancelled paper's tab stayed open.* The tab was the active tab of a
  focused window in an idle browser, which counted as "being viewed". Viewing
  now needs an operator present.

**The sign-in half is not measured.** Six of the nine works need the
institution's sign-in on the publisher route. This institution asks for the
password and a second factor on that route even when the account is already
signed in. A stand-in for the operator completed that sign-in twice in the
one tab (password manager fill, passkey). Both times the institution's
identity provider answered with its "stale request" page: once when the
sign-in was answered 11 minutes after the tab opened, and once within about a
minute of a re-issued route. *papio* re-issued the route once in the same tab,
as built, and then kept the tab. No paper came back from the sign-in, so the
v2 loop never saw a signed-in publisher page in these runs.

Inference, not verified: the identity provider's session cookie is older than
two minutes by the time the account provider posts back, the browser does not
send such a cookie on a cross-site POST, and every later sign-in fails the
same way until that host's cookies are removed. The signed-in pass of
2026-12-10 cleared the same page by removing that host's cookies. Doing that
is a deletion in the operator's browser; it was not done here without him.
If the inference holds, the repair that fits the product is for the extension
to remove that one host's session cookies before it re-issues the route. That
needs the `cookies` permission and is the operator's decision.

Limits of the evidence: nine works, one institution, one night; the three
agent-on runs used three builds; the Taylor & Francis PDF in the second and
third agent-on runs, and all three PDFs in the last run, came from the store,
not from a new drive; no run had a person present; the signed-in publisher
pages, the library discovery page and the two library platforms (ProQuest,
EBSCO) were not reached. The jobs of each run that produced no PDF were
cancelled at its end.

### Signed-in retry

After the operator signed in, six of the same nine works reached `ready`.
Three were already available. Three came back through browser handoffs; the
run counted those as assisted. A fresh sign-in helped, but this was not a
six-paper autonomous run. We did not clear the working session to test recovery.

Build `7742aabc` then ran just the three remaining works, with a 30-minute
budget and a 15-minute wait for parked jobs. None reached `ready`:

- On one ProQuest work the agent tried `save_pdf` three times on the same
  control. The repeat limit stopped it. The job asked for a manual download.
- The other ProQuest job received a PDF. Its printed DOI had an extra slash
  after the registrant. The identity check requested review; that difference
  alone does not establish that the PDF was the wrong paper.
- The EBSCO job stopped at an institutional handoff with no model decision.

The runner cancelled these three jobs after recording their outcomes. This
run tested the repeat limit live. It did not establish that a platform PDF
can be acquired on either route or that cookie removal repairs a stale sign-in.

### Explicit PDF link: one ProQuest work, 2026-12-11

The signed-in article and its HTML viewer both offered a PDF download anchor.
The article also had a separate link to the viewer. Build `9c66a8b4` handles
an explicit PDF download anchor through the browser's download API rather
than opening a new tab. Its tests use unrelated example hosts and an opaque
file URL. The change adds no provider selector.

On a fresh DOI request the operator signed in, and the CLI opened the library
handoff. Chrome reported a completed download of 265,645 bytes from ProQuest.
The delivery record says `direct`; it does not prove that the model chose the
new action. macOS denied the daemon access to the Downloads folder. The job
recorded `browser.adoption_deferred` and no validation report. We kept
the job and its download for later adoption. No verified PDF or library
filing counts for this run.
