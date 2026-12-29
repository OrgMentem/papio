# User guide

*papio* finds scholarly papers, checks each PDF is the paper you asked for, and
offers finished PDFs toward your reference library — into Zotero through
`zotio`, which always shows you a preview first, or toward any other destination
through a best-effort [`on_ready` hook](hooks.md). Hook failures never fail or
retry the acquisition job. It does not handle institution logins,
two-factor codes, CAPTCHAs, or bulk-downloading from subscription databases.

Use [`config-reference.md`](../reference/config-reference.md) to change policy and
[`troubleshooting.md`](troubleshooting.md) when a job needs attention.

## 1. Initialize the local profile

Run the guided setup before any acquisition:

```sh
papio init
```

`papio init` writes your configuration, creates the data folder and its database,
checks the `zotio` program, installs the browser connector (unless you skip
browser setup), and runs `doctor`. You can run it again safely. It asks for a
contact email, the `zotio` path, an attachment mode, and whether to set up
browser integration.

For an unattended profile, retain existing values unless an option overrides
them:

```sh
papio init --non-interactive --email you@example.org --skip-browser
```

Use `--zotio-path` to select the executable and `--attachment-mode` with either
`stored` or `linked-file` when those values need changing. Run `papio doctor`
after any manual configuration change.

Zotero users can then [check the zotio pairing](getting-started.md#check-the-zotio-pairing).
To keep library work in its own browser, see
[Use a separate browser profile](getting-started.md#use-a-separate-browser-profile).

## 2. Discover a research set

Start with a discovery search (OpenAlex by default; add arXiv, PubMed or Semantic
Scholar via `discovery.sources` in config, or pick one configured backend for a
single query with `--source arxiv|openalex|pubmed|semanticscholar`):

```sh
papio search "appropriate reliance on AI" --limit 20 --year-from 2023
```

`--oa-only` limits results to works marked open access. `--year-to` sets an
upper publication-year limit. Search output marks a result already found by
the local zotio library or a configured `library.sources` authority as
`[in library]`; JSON output exposes the same state as `owned` and, when
available, `owned_item_key`. Without either authority, results are
unowned/unclassified.

Search results lead with confident title matches: when a result's title
clearly answers the query — an exact match, a phrase match, or most of the
query's words — it moves to the front of the list, best match first. Every
other result keeps the order the backend returned, since ranking by abstract,
concepts, and citation graph is what a discovery backend does better than
title comparison can. Each result reports how well it matched (`match_score`
and `match_kind` in `--json` output), and text output says so plainly when
nothing in the result set matched strongly, instead of returning the closest
unrelated papers as if they were right. A query under three words is treated
as a keyword search and left in the backend's own order, as is a
citation-snowball search below.

Use `--new-only` when you want the result set to omit works marked owned by
zotio or a configured `library.sources` authority:

```sh
papio search "appropriate reliance on AI" --limit 20 --new-only --json
```

New-only search reads up to ten pages per call and up to 5,000 rows across a
continuation chain. It returns `continuation`, `partial`, `pages`, and `scanned`
in JSON output. Resume with the same query, filters, and limit using
`--continuation <token>`. A budget limit or unsupported paging does not imply
exhaustion. Incomplete ownership evidence fails the request instead of calling
the results unowned. Zotio and generic holdings require a supported exact
identifier; use ordinary search for title-only results.

### Search PubMed

PubMed is off until you add it to the backends in `config.toml`:

```toml
[discovery]
sources = ["openalex", "pubmed"]
```

Restart the daemon (`papio daemon stop`; the next command starts it again), then
search every backend, or PubMed alone:

```sh
papio search "asthma[mh] AND biologics[tiab]" --source pubmed --year-from 2023
```

The query goes to PubMed as you wrote it, so field tags such as `[mh]`, `[tiab]`
and `[au]` work with `--source pubmed`. Other backends do not understand them.
A tag that PubMed does not know is an error, because PubMed would otherwise drop
it and search more widely than you asked.
`--year-from` and `--year-to` filter on PubMed's publication date. `--oa-only`
adds PubMed's `free full text[sb]` filter: the paper is free to read somewhere,
which is wider than an open licence. Without `--oa-only`, PubMed results are not
marked open access, because the records do not say.

Results carry the PMID and any DOI or PubMed Central ID (PMCID) that PubMed
supplies. *papio* can check your library and acquire a paper with its PMID alone.

No API key is needed. With one, *papio* searches faster:

```sh
papio config credentials set sources.pubmed
```

### Grow from a seed paper

The three citation options take a DOI or a PubMed ID. You can omit the query.

```sh
papio search --cites 10.1000/example --limit 20
papio search --cited-by 10.1000/example --limit 20
papio search --related-to 10.1000/example --limit 20
```

`--cites` finds papers that cite the seed. `--cited-by` finds the references
in the seed paper. `--related-to` finds similar papers in OpenAlex or PubMed.
arXiv does not support citation searches.

A PMID selects PubMed automatically. For a DOI, use `--source pubmed` to search
only PubMed. Add `pubmed` to `discovery.sources` first. Give PubMed one seed
per search. If a DOI matches several records, use the PMID of the one you want.

```sh
papio search --cites PMID:24752654 --year-from 2024
papio search "asthma[mh]" --related-to PMID:24752654 --oa-only
```

The query, year limits and `--oa-only` apply to the results, not to the seed.
PubMed can return only the
[citation links it knows](https://pmc.ncbi.nlm.nih.gov/tools/cites-citedby/).

`papio search save` takes the same three options, so you can keep a citation
search as a snapshot and export it or select from it later:

```sh
papio search save citing.json --cites 10.1000/example --limit 50
```

## 3. Acquire the selected works as a batch

Give `acquire --batch` a JSONL file of work records, or a RIS (`.ris`), BibTeX
(`.bib` or `.bibtex`), CSL-JSON (a `.json` file whose top level is an array), or
MEDLINE/NBIB (`.nbib`) file. A plain text file with one identifier per line also
works: a DOI, a `doi.org` URL, `arXiv:` or an arxiv.org URL, `PMID:` or a
`pubmed.ncbi.nlm.nih.gov/<pmid>` URL, a PMC ID such as `PMC7000001` or its
PubMed Central or Europe PMC article URL. Use `PMID:` or `ISBN:` before ten
digits because either scheme can use that number. *papio* detects the format
from the file extension and contents, or reads standard input with `-`.

```sh
printf '10.1000/example\n1234567890\narXiv:2601.12345v2\n' | papio acquire --batch - --json
```

Here *papio* processes lines 1 and 3, reports the ambiguous number on line 2
and exits with an error. Keep the `batch_id` and `jobs` from stdout. Check
`line_errors` and submit only the corrected lines. Blank lines and lines that
start with `#` do not count toward the 50 entries. Invalid identifiers do.
Duplicates, malformed JSONL and files over the limit stop the entire batch.
`papio campaign import` requires every line to identify a DOI, arXiv paper,
PMID or PMC ID.

To track a request from another tool, supply a `work-request/1` document on a
JSONL line. Give each work its own `request_id`:

```json
{"schema_version":"work-request/1","request_id":"reading-042","identifiers":{"doi":"10.1000/example"}}
```

The job and the batch manifest keep `reading-042`. A retry that finds the job
returns its ID with `existing: true`. Reusing the key for another work fails.
For ordinary lists and flat works, *papio* derives keys from the work and
the day's batch. Use `papio batch report latest` or pass a batch ID to inspect
a run without submitting it again. Configure zotio or `library.sources` to
skip works that already have a PDF.

### Acquire exact search keys

```sh
papio search save selected.json "appropriate reliance on AI" --limit 20
papio search acquire selected.json --keys <first-key>,<second-key>
papio search acquire selected.json --keys <first-key>,<second-key> --confirm
```

`search` remains read-only. `search save` writes a new bounded snapshot with
stable result keys and refuses to overwrite an existing file. Select 1–50
exact keys. The preview shows the selected metadata, current ownership,
count, and configured cost policy. Only `--confirm` submits the selected set
through batch acquisition; automatic Zotero import remains off.

### Stage a larger selected bibliography

```sh
papio campaign import screening.json
papio campaign preview <campaign-id>
papio campaign start <campaign-id>    # approve once; the daemon submits the rest
papio campaign status <campaign-id>
papio campaign run <campaign-id>      # or submit one chunk by hand
papio campaign pause <campaign-id>
papio campaign resume <campaign-id>
papio campaign stop <campaign-id>
papio campaign report <campaign-id> --json
```

`screening.json` is a CSL-JSON array. Campaign import also accepts RIS,
BibTeX, and MEDLINE/NBIB citation exports; it does not accept native JSONL.

To stage and start in one step, use `papio campaign import screening.json --auto`.

Import accepts 1–5,000 source records in a file of up to 8 MiB and stores the
selected set and ownership configuration before submission. Each `run` submits at most one chunk of 50
canonical works. A 50-active-work window prevents advancing while prior
nonterminal work fills the window. Pause prevents new staged submission;
it does not cancel existing jobs. Resume enables submission; a campaign you
have not started does not submit until the next `run`.

`start` approves the whole campaign once. The daemon then submits the next
chunk, within about a minute, whenever the active works leave room for all of
it in the 50-active-work window. A paper that waits for you, for example at a
CAPTCHA or a review (`awaiting_human` or `needs_review`), releases its place in
the window, for `run` too. It stays unfinished: `status` counts it as waiting,
and nothing cancels it. A paper that waits to retry keeps its place. The
approval, a pause and the receipts survive a daemon restart, and `start` and
`run` cannot submit the same work twice. A pause stays in force until you
resume, and one requested during a submission takes effect after that chunk.
`stop` withdraws the approval and returns the campaign to manual runs.

`status` reports what happens next:

| State | Meaning |
| --- | --- |
| `ready` | The next chunk can be submitted: by the daemon if the campaign is started, otherwise by `run`. |
| `waiting_for_capacity` | Active works leave no room for the next chunk. |
| `paused` | Nothing is submitted until you resume. |
| `policy_changed` | The Zotero or library source configuration is not the one you staged the campaign with: restore it to continue. Or you narrowed `access_mode` and the daemon has not loaded it: run `papio daemon stop`, and the campaign continues under the new mode. |
| `retrying` | The last submission did not finish. The daemon tries again after a delay that grows from one minute to one hour; `start` or `resume` tries again at once. |
| `all_submitted` | Every chunk is submitted. The jobs may still be running. |

With `--json`, `submission.complete` means that every chunk was submitted.
`acquisition.complete` means that every submitted job has also finished, with
or without a paper; `report` gives each outcome. Earlier versions of *papio*
may not read campaigns that record a start approval or a chunk's submitter.

`papio activity --follow --json` shows `campaign.chunk_submitted` for each
acknowledgement. The daemon checks manual runs too. It records
`campaign.completed` once, after the last job finishes. A sign-in or review
still blocks completion, even when it no longer occupies a place in the window.
To receive either event or each `job.transition` at your webhook,
[select the event names](../reference/config-reference.md#subscribe-to-individual-events).

Campaign works run in the background queue. A single paper you request while a
campaign runs goes ahead of them, and so do batches; the campaign still gets
regular turns. `papio status` shows how many jobs wait in each queue.

The report retains one row per original record, including owned, invalid,
and unsuccessful records. Each row carries the source digest, format, ordinal,
and original BibTeX key, RIS ID, or CSL id when present. Duplicate source
records can share one job without losing their separate source identities.
Citation fields follow the supported parser subset; this is not lossless
vendor reimport. Campaign receipts retain acknowledged jobs across restart,
terminal states, and changes to library ownership after submission.


```sh
papio acquire --batch works.jsonl --auto-import \
  --collection "AI reading" --label "appropriate-reliance"
```

For example, export a reference list from Zotero, Rayyan, or Covidence as RIS:

```sh
papio acquire --batch refs.ris --label "thesis background"
```

Each record needs an identifier (DOI, PMID, PMCID, arXiv, ISBN, OpenAlex) or a
complete title/authors/year tuple — the same identity rule as JSONL input.

`--auto-import` asks *papio* to plan and apply the zotio import after a job becomes
ready. It is non-fatal to acquisition: an import error remains visible in the
batch report and can be retried through the normal zotio preview flow.

`--collection` carries the requested zotio collection with each work; the
collection is created on demand by zotio, and importing the same work again is safe.

`--tag` adds a Zotero tag of your choice to each imported paper. Repeat it for
more tags:

```sh
papio acquire --batch refs.ris --auto-import --tag "to read" --tag "thesis, ch. 2"
```

A comma is part of the tag name. `--tag` also works on `papio acquire` for one
work, `acquire --from-zotio`, `campaign import`, and `watch add`, and a JSONL
record can carry its own `"tags": ["…"]`. To tag every paper *papio* imports,
set the tags once:

```toml
[zotio]
import_tags = ["via papio"]
```

Each list can have up to 50 tags. *papio* combines the defaults, batch tags
and individual tags, removes duplicates and adds them after the import as
*automatic* tags, also when the paper was already in your library and only got
its PDF. It never removes a tag it added this way and never changes a tag you
already have. A paper keeps the tags it was submitted with: submitting it again
with other tags while its job exists does not change them. Papers skipped
because you already own them get no tags. Names that start with `papio:` are
reserved. Keywords inside a RIS or BibTeX file are not used as tags.

In `stored` mode, *papio* gives a new paper's collection, DOI and abstract to
Zotero desktop with the paper, so the paper is in its collection and has its
abstract as soon as Zotero saves it. The abstract comes from the DOI registry
(Crossref or DataCite), or from OpenAlex when the registry has none and
`auto_enrich` is on. The import needs Zotero desktop to be open: *papio* does
not send the paper through the Zotero Web API instead, because that route
stores the PDF in Zotero's own file storage.

Before you send a batch, run `papio zotio preflight --delivery`. In `stored`
mode the command checks that the Zotero connector answers. It exits with an
error if it cannot confirm this. In `linked-file` mode it skips the desktop
check. Neither check writes a file to your library or tests Web API access.
Check which library Zotero has open before you import.

Without `--delivery`, `papio zotio preflight` checks only the zotio commands
and version. The `write_target` values in its JSON describe zotio's defaults.
They do not tell you where *papio* sends a PDF.

Sometimes zotio cannot describe a new paper. The DOI registries that zotio
asks, Crossref and DataCite, do not hold every DOI: a DOI from another
registration agency, such as mEDRA, is not in either. And zotio does not read a
PMID or an ISBN from the PDF. In these cases *papio* describes the Zotero item
from its own record of the paper: the title, the authors as *papio* holds them,
the year, the DOI, and the PMID or arXiv ID as a line in Extra. Before it does
this, *papio* looks for the paper's identifiers in your library, so a paper that
is already there gets the PDF instead of a second item.

Some steps still happen after the import, through the Zotero Web API: filing a
paper that was already in your library, adding your tags, filing into a collection whose name
matches no collection (zotio creates it) or more than one, and filing into a
collection that Zotero desktop does not show yet. The Web API has a new item
only after Zotero desktop syncs it, so such a step can take minutes. *papio*
repeats a step the Web API refused with 404 after 1 minute, and then after
10 minutes, 1 hour, and 6 hours, and then stops. It does not run the import again.

When Zotero desktop is closed, *papio* does not spend an import attempt on a
paper that needs it: the paper waits, `papio activity` shows "Waiting for Zotero
desktop", and you get one notification. Open Zotero and *papio* imports the waiting papers
within seconds. When Zotero is open but does not respond, *papio* tells you to
restart it; when its connector is off, *papio* tells you to turn on
"Allow other applications to communicate with Zotero" in Zotero's Advanced
settings. This needs a zotio with the `desktop status` and `desktop wait`
commands; with an older zotio, *papio* tries a failed import again after 1
minute, 10 minutes, 1 hour, and 12 hours, and then stops.

When zotio is configured, *papio* first classifies batch works against your zotio
library: works already owning a PDF are skipped, a known item without a PDF is
queued on its existing-item attachment route, and other works are acquired as new
items. Add `--include-owned` only when a batch should also submit works that
already carry a zotio PDF.

Without zotio configured, the `--auto-import` and `--collection` behaviour above
does not apply. A ready job's PDF receives a best-effort
[`on_ready` hook](hooks.md) handoff instead. De-duplication still works if you
configure a [library source](hooks.md#de-duplicating-against-a-non-zotero-library)
— `--batch` then skips papers that source says you hold, and refuses to create
any jobs at all if it cannot read the source, unless you explicitly use
`papio acquire --batch --include-owned`. This batch-only override accepts
ownership uncertainty and proceeds despite the unreadable source. With no
library source configured, every work is treated as new and a batch will
re-acquire a paper you already have. Hook failures never fail or retry the
acquisition job.

You can queue one work instead:

```sh
papio acquire 10.1371/journal.pone.0262026 --auto-import --wait
```

The one-work command also accepts `--doi`, `--pmid`, `--pmcid`, `--arxiv`, `--isbn`,
or `--openalex`; title-based requests need `--title`, repeatable `--author`, and
`--year`. Use `--desired-version` with `published`, `accepted`, `preprint`, or
`any`, `--source` or `--deny-source` to constrain sources, and `--max-cost` to
cap paid-source cost. `--label` works here too: it records the query context
and seeds the target collection when `--collection` is unset.

A PMC ID always needs its `PMC` prefix, because a bare number is read as a PMID.
For a PMC ID, *papio* asks Europe PMC for the article. When the article is in
the open-access subset and Europe PMC holds its PDF, *papio* fetches it without
a browser. A free-to-read article outside that subset, such as many author
manuscripts, uses the browser route through its DOI or PMID.

### Bulk import from discovery interfaces

A discovery interface's own search result list is often the easiest place to
gather a reading set — a OneSearch or Primo results page, a Google Scholar
search, a systematic-review tool's export — but *papio* does not query,
scrape, or paginate a third-party discovery interface's search API on your
behalf. The reliable route through one is silent-UI: use the interface's own
**Export** control to write a RIS (or BibTeX / CSL-JSON) file of the results
you selected, then hand that file to `--batch` directly:

```sh
papio acquire --batch export.ris --label "spring literature review"
```

This is the same `--batch` command described above — RIS `.ris`, BibTeX
`.bib`/`.bibtex`, CSL-JSON, JSONL, and MEDLINE/NBIB `.nbib` are all accepted
regardless of where the file came from, the same ledger/cache deduplication
applies, and a title-only entry with no identifier still submits through the
same enrichment path as a title-only JSONL work — arriving as an exported RIS
row is not itself grounds for refusal.

Where a page instead shows exact, on-page identifiers you can select
yourself — a reference list, bibliography, or results page with visible
DOIs — the extension popup's **"Select papers on this page"** action is the
browser-native path: it reads only what's visibly on the page and submits
your selection as an ordinary batch. Structured citation export through this
section is the preferred fallback whenever the interface withholds
identifiers from the page itself, which is the common case for a search
portal's own results list — the export already carries identifiers a visual
scan cannot recover.

### Export a search or a campaign for screening tools

`papio export search <snapshot-file>` writes the rows of a snapshot saved by
`papio search save` as CSL-JSON, RIS, or BibTeX. Add `--keys k1,k2` to export
only the named snapshot rows; an unknown key is an error. The export has one
record for each selected row, with its DOI when *papio* knows it, even when two
rows describe the same work: screening tools count the duplicates they remove.
Pass `--include-duplicates=false` to collapse them here instead.

```sh
papio export search citing.json --format ris -o citing.ris
```

`papio export campaign <campaign-id>` writes every distinct work staged in a
campaign. Source records that failed to parse have no work, so the command
skips them and reports how many (on stderr, and as `skipped_source_records`
in the `--json` receipt).

Both commands read local files only: no daemon call, no job, and no file is
written except the one named by `-o`. `--format`, `-o`, `--force` and `--json`
work as for `papio export ledger`, and so does `--include-duplicates` for a
campaign.

### Export citations with their PDFs

`papio export ledger`, `papio export job` and `papio export batch` can link
each record to its validated PDF, so a reference manager that reads attachment
links can import the citations and the files in one step:

```sh
papio export ledger --with-files=./review/pdfs -o ./review/refs.ris
```

- **`--with-files=<dir>`** writes a copy of each PDF in the directory and links
  it relative to the export file. Keep the file and the directory together when
  you move them. It needs `-o`. Write the directory after an equals sign.
- **`--with-files`** alone writes no copies. It links the file that
  [managed folder filing](hooks.md#managed-folder-filing) already placed.

RIS carries the link as `L1`, and BibTeX carries it as `file`. CSL-JSON has no
attachment field, so the command refuses that format.

Copies follow the managed folder rules: the filename derives from the job, the
directory and the PDF's hash, a second export reuses the same copy, and a
different file with that name is never overwritten, even with `--force`
(`--force` replaces only the `-o` file, and `-o` cannot name a `.pdf` file).
*papio* links only the PDF of a `ready` or `imported` job that passed the
identity check. When duplicate records collapse, the kept record takes the PDF
of another job only if a DOI, PMID, arXiv id or OpenAlex id shows that both
are the same work.

The MCP tools for these three commands take `format`, `output`,
`include-duplicates` and `with-files` (`true` for the bare flag, or a
directory). They do not take `--force`, so they never replace an export file.

A record without a PDF stays in the export without a link. The command counts
those records on stderr. With `--json`, the receipt has a `files` object with
`attached`, `directory`, and a `missing` list of `key`, `job_id` and `reason`,
and stderr stays quiet:

| Reason | Meaning |
| --- | --- |
| `not_acquired` | The work has no job, or its job is not `ready` or `imported`. |
| `identity_unconfirmed` | The job's PDF has no passing identity result. |
| `artifact_unavailable` | The stored PDF is missing or no longer matches its hash. |
| `not_filed` | Bare flag only: managed filing has no filed copy of this PDF. |
| `filed_copy_unusable` | Bare flag only: the filed copy is gone, changed, unreadable, or has a path that cannot be linked. |
| `destination_conflict` | A different file already has the copy's name. |

### Ask for one paper from the browser

For a paper you found in an email, a chat or a reference list, you do not need
the terminal or the paper's page. With the extension connected:

- open the popup or the inbox, enter the identifier in the box, and select
  **Get paper**; or
- in Chrome or Edge, type `papio` in the address bar, press Space or Tab, enter
  the identifier, and press Enter. The inbox opens and shows the result. Firefox
  has no address-bar keyword.

Both accept a DOI, PMID, PMC ID, arXiv ID, ISBN or OpenAlex ID, and a doi.org,
arXiv, PubMed, PubMed Central, Europe PMC or OpenAlex link. The answer names what *papio* understood, and says if
it already has the paper or is already getting it. Put `isbn:` in front of an
ISBN. A bare ten-digit number is refused because it can be a PMID or an ISBN:
put `pmid:` or `isbn:` in front of it. The paper gets your configured defaults;
use `papio acquire` to set a collection or other options for one paper.

If the box is missing, update the *papio* daemon.

## 4. Follow the work instead of guessing

`status` groups your jobs into working, awaiting-human, needs-review, ready,
imported, and failed or unavailable phases. `ready` means a validated PDF is
waiting for import; once a zotio apply files it, the job moves to `imported`
with its Zotero item keys, so neither surface keeps presenting finished work
as actionable:

```sh
papio status --follow
```

The text view shows paper titles when metadata supplies them, with identifiers
as the fallback. Each paper keeps its job ID. Within a phase, papers share
guidance only when their institution profile, recorded provider, blocker, and
quiet reason match. Unknown providers remain unknown.

Browser actions include an exact `papio actions open --action <action-id>`
command. It opens that action, not the whole queue. Add `--dry-run` to inspect
the route without opening it. A document-delivery action instead points to
`papio delivery get <job-id>`, which shows the request and its blockers.

Status also names actions whose automatic browser offers or reminders have
stopped. Seven-day-old actions remain open; repeated drives without progress
can stop automatic offers sooner. An explicit open still works. This display
does not reset either limit or change the queue rules.

The JSON view retains its phase groups and includes each paper's `command`,
`institution`, and `quiet_reason` when available.

`--follow` refreshes the dashboard every two seconds. For a single job, use
`papio jobs get <job-id> --wait`; `papio jobs list --state <state>` filters the
job list, and `papio jobs retry <job-id>` explicitly retries a failed,
unavailable, or retry-wait job.

To act on a group of failures at once, take a reason and a provider from
`papio jobs failures`. Add `--dry-run` if you want to see the jobs first:

```sh
papio jobs retry --reason candidates_exhausted --provider publisher.example
papio jobs retry --label "March review" --provider publisher.example --dry-run
papio jobs retry --terminal-reason browser_rejected --provider '*.publisher.example' --dry-run
```

`--reason` and `--provider` match exactly what the report prints.
`--terminal-reason` selects by why the job ended, and `*.` adds the subdomains.
A filtered retry puts one job per paper back to work.
`--label` limits the operation to jobs in batches with that exact label.
Use a campaign ID to select its submitted chunks. A job in multiple matching
batches appears only once. A Zotero collection name alone does not match.

`papio jobs redrive` takes the same filters. So does `papio jobs cancel`, which
asks for one approval, because a cancelled job cannot be retried:

```sh
papio jobs cancel --provider publisher.example   # lists the jobs, changes nothing
papio jobs cancel --confirm <approval>           # cancels exactly those jobs
```

A listed job that changed in between is skipped. Each row says what happened to
that job, and a skipped row says why.

For a compact event-oriented view of the daemon's durable work, run
[`papio activity`](../reference/commands.md). It is newest-first and bounded;
`--limit` changes the number of rows, `--job <job-id>` narrows the view, and
`--json` gives the same page envelope used by other list commands. A page that
stops short ends with the command for the older events: `--before-seq <seq>`
shows only events older than that sequence number, so pass the `seq` of the
last row you have. The command
and the inbox activity panel read the same daemon events; the reference page is
generated, so use it for the complete option list.

To react to events as they happen, run `papio activity --follow`. It prints new
events oldest first until you stop it. With `--json` every line is one event:

```bash
papio activity --follow --json | jq -r 'select(.kind == "job.transition") | "\(.job_id) \(.detail.to)"'
```

It starts at the newest event. To resume where an earlier run ended, pass the
`seq` of the last event you handled: `--after-seq <seq>`. `--after-seq 0`
replays the whole history. `--job <job-id>` or `--batch <batch-id>` narrows the
stream. `--batch latest` follows the newest batch at startup, even if you start
another batch later. Use the exact batch ID to resume that batch in a new run.
If you stop the daemon, the follower waits for you to restart it and continues
from the last event it printed.

### Use the inbox activity panel

Open **Open inbox** in the extension popup when you want the browser-side
triage view. Alongside jobs and human actions, the inbox can show a compact
activity timeline: download started/completed, institutional sign-in returned,
provider outcomes, adoption, and other recent daemon events. The panel is a
solicited pull, not a live push stream. It refreshes while the inbox tab is
open, and older daemons that do not advertise the activity-feed feature show a
clear unavailable message rather than stale or guessed entries.

### Use each papio surface for one job

The extension and daemon deliberately keep five surfaces distinct:

| Surface | What it answers |
| --- | --- |
| Inline result / toast strip | Did the action I just took land? |
| Popup | What is happening now for this page and this browser? |
| Badge and tooltip | Is *papio* disconnected, blocked, or waiting for me? |
| Desktop notification | Did something worth interrupting me for happen while I was elsewhere? |
| Inbox and Activity | What needs a decision, what is continuing, and what happened? |

The popup is a current-page lens with a compact global pulse, not a second
inbox. The badge is ambient and lossy, not a progress bar. The inbox is the
durable decision surface, and Activity is its recoverable history. A feedback
strip acknowledges a local action; it never becomes a work queue.

### Choose notification interruptions

Desktop notification routing is daemon-owned. The default `milestones` preset
interrupts for useful milestones rather than every event: newly opened
decisions are coalesced, pending decisions become a digest no more often than
every four hours, batch completion gets at most a useful checkpoint and a
meaningful final summary, discoveries stay in catch-up/digest views, integrity
notices are capped per scan, and a named degraded episode notifies once.
Continuing work and scheduled retries stay quiet. The `quiet` preset is less
interruptive, while `verbose` surfaces more category events. Use
[`[notify]` in the configuration reference](../reference/config-reference.md#notify)
for the preset table and per-category overrides.

Webhooks are a separate automation channel. Human quiet hours and the desktop
rate limit do not delay them. Each category can set its own webhook mode.
*papio* sends a stable delivery key with each webhook. If the request cannot
reach the endpoint (the connection is refused, DNS fails, or the TLS
certificate is rejected), or the endpoint answers 429 or 503, *papio* tries the
same notification again with the same key. Each retry waits at least 5
minutes, and retries stop 24 hours after the first failed attempt. Other
failures, such as a 4xx answer or a connection that breaks after the request
went out, are not retried, because the endpoint may already have the
notification. *papio*
records each failed attempt and its cause in Activity. If *papio* stops during
a send, the result can be unknown. The receiver can use the key to detect
repeat requests. Check the inbox and Activity for the durable outcome when a
notification does not arrive.

By default a webhook receives a JSON body. To post to a chat app, set
`notify.webhook_format` to `ntfy` (an ntfy topic URL such as
`https://ntfy.sh/your-topic`, with an optional bearer) or `slack` (a Slack
incoming-webhook URL). The format renders the message, the event name, and the
count in the target's own shape; the
[configuration reference](../reference/config-reference.md#notify) lists the
exact fields. `papio notify show` and `papio notify preview` print the format
from your configuration file. `papio notify test request_outcome --webhook` posts one test
notification in that format and reports whether the endpoint answered with a
2xx status.

### Read the pulse for a batch

For a one-shot daemon reading, run:

```sh
papio pulse
papio pulse --json
```

The popup and inbox request the same typed pulse on their existing refresh
cadence. Depending on the authoritative projection, its vocabulary is:

- **Moving** — work is in flight or eligible to continue automatically.
- **Waiting on you** — no work is moving and an effective researcher turn is
  open.
- **Stalled** — work has a named, durable degradation episode rather than an
  ordinary scheduled wait.
- **Scheduled** — only future retries, delivery polls, or source gates remain.
- **Idle** — a complete projection reports no nonterminal work.
- **Unknown** — the daemon is disconnected, the reading is stale or
  contradictory, or the projection is incomplete for the requested conclusion.

When a batch is partial or a measurement is unavailable, *papio* says so
instead of turning missing data into zero. It shows no progress percentage,
success ETA, or queue position. A next action time is a scheduled retry or
check, not a promise that the work will succeed then.

### Choose the toolbar count

In **Options → Feedback and interruptions**, choose one of:

- **Decisions waiting** (the default): show the exact daemon-owned count of
  effective required turns;
- **Everything pending**: show the broader legacy pending inventory; or
- **No number**: keep the badge's disconnected and blocker states without a
  numeric count.

The `!` disconnected/blocker indicator always takes precedence. Watch hits,
retractions, dependent sibling papers, and continuing work do not inflate the
default required-turn number. When an older daemon cannot provide the required
turn projection, the extension labels the fallback honestly as pending items.

### Recover Activity after being away

Activity remains a solicited pull, not a live push stream. The inbox requests
pages of at most 50 entries and can use **Show more** to walk older entries.
The extension stores an `activity_seen_through_seq` read watermark in browser
profile storage. It advances that watermark only after a visible Activity
render succeeds; background polling does not mark entries read.

When the daemon can calculate the difference, the inbox shows `Activity (N
new)` and a **Since you were last here** divider. If retained history has a
gap, it says that newer Activity is available without inventing an exact
count. Activity remains ordered and recoverable while repeated polling stays
quiet for screen readers.

### Desktop capability and acknowledgement

Desktop notifications are daemon-owned and best-effort. The supported senders are
macOS (osascript), Linux (notify-send or gdbus), and Windows (PowerShell toast);
a platform whose helper binary is missing reports the capability as unavailable
instead of pretending that a notification was shown. The operating system
does not provide *papio* with a delivery or visibility acknowledgement, so
the Activity audit language says **attempted**, never **delivered**. A desktop
notification is never the only record of an outcome: use the inbox, Activity,
or the corresponding CLI command to recover it.

When an inbox row says **manual download**, open the provider's PDF in the
ordinary browser and use the popup's **Send this PDF to papio** action. The activity
panel then makes the download and adoption steps visible while validation runs.
If you already have the PDF as a file, use `papio jobs supply-pdf` instead (see
[Supply a PDF you already have](#supply-a-pdf-you-already-have)).

### Pause everything

To stop all automatic work at once, for example while you travel or while a
provider asks you to slow down, run:

```sh
papio pause --reason "library maintenance"   # the reason is optional
papio resume
```

While *papio* is paused, it does not:

- look up papers or download open-access files;
- send document-delivery requests or check on them;
- offer papers to your browser, or run the
  [paced drive](#let-papio-open-parked-handoffs-for-you);
- run watches or retraction checks, or retry Zotero imports and tags.

A step that is already running finishes first. This avoids, for example, a
delivery request with an unknown result. A watch check that has started also
finishes.

You can still use *papio*. New requests are accepted and stay queued, and
`papio acquire --wait` tells you why the paper does not move. The browser
extension stays connected. A paper you open yourself still opens, and a PDF
that arrives is still checked and filed. A command that contacts a service
itself, such as `papio search` or `papio delivery submit`, still works.

`papio status`, `papio doctor` and the extension popup show the pause. It stays
in force across a restart of the background service, until you run
`papio resume`. Papers then continue from where they were. A coding agent that
uses *papio*'s MCP tools can pause *papio* but cannot resume it.

## 5. Complete one browser pass when required

When no usable direct candidate remains, assisted and delegated access modes can
park a job for the ordinary Chrome extension. First inspect the queue without
opening a browser:

```sh
papio actions list
papio actions open --dry-run
```

Then open the current handoff URLs:

```sh
papio actions open
```

The extension popup keeps daemon-owned decisions in its pulse and browser-local
work under **Do this in the browser**. A shared explanation appears once rather
than under every paper; hover or focus a compact control for its secondary
detail. Use **Focus** only when authentication or a provider-owned decision is
required. `papio actions open` asks a compatible extension to use the browser
where its tracked session lives; without one, it opens the resolver URLs
normally.

The acquire action itself sits in the popup's header: an accented **+** beside
the inbox and settings icons, offered only when the current tab has a paper to
add and nothing already running for it. Hover or focus it to read exactly what
it will act on, DOI included. Everything else about that action — a refusal and
its remedy, a *which paper is this?* choice, an acquisition already in
progress — appears in the card below instead, so the icon is never the thing
reporting a problem. **Select papers on this page** keeps its full label there:
it is a different, multi-step action that scans only after you click it.

To decide many papers at once, tick their checkboxes in the inbox, or tick one
and shift-click another to take every row between them. **x** ticks the current
row. A bar then offers **Acquire**, **Retry**, **Dismiss** and **Reject**, each with the
number of ticked rows it applies to. It covers only the open tab and only rows
the filter shows. Dismissed rows share the usual undo, which puts all of them
back; **Reject** asks once first, and **Acquire** starts at once. If an item changed
in the meantime, only that item is left alone. Accepting a PDF stays one at a
time, because it applies to the file you looked at. The inbox pauses automatic
refresh only while you can see a ticked row. If a refresh shows a new revision
of a review, the inbox clears its tick. A conflict does not shorten the undo
window for other rows.

The same works from the terminal: `papio inbox decide <item-id>... --op dismiss`
and `papio actions dismiss <action-id>@<revision>...`.

**Retry** starts each eligible job at once. It skips rows that do not offer
**Retry**. In the terminal, find actions with `retry` in `ops` in
`papio inbox --json`. Use each action's own revision:

```bash
papio inbox decide action:12@1 action:15@3 --op retry --json
```

Check `results` for each action. A `conflict` leaves that action alone.
The command exits with a nonzero status if any decision fails.

The inbox keeps itself current without a manual refresh: it updates as soon
as you return to the tab, and checks in on its own every so often while the
tab stays open, so a new or resolved job doesn't wait for you to notice. The
toolbar badge keeps pace on the extension's own wake cycle — its existing
one-minute keepalive alarm — whether or not a *papio* tab is open, since the
browser decides how often a sleeping extension is woken.

The inbox follows the same rule: one sentence-case heading and instruction per
same-kind block, with each paper reduced to its title and one identifying fact.
A one-paper security check, terms page, or institutional sign-in still keeps its
instruction; shared copy is never hidden merely because there is only one row.
The summary line carries only the exact effective turn count (`N need you`);
Actions and Watch hits keep their own inventory counts in the tabs instead of
those totals being repeated and added together above them.

The popup also reports the background service's health: it shows a version line
when all is well, and clear warnings when the service is unreachable or the two sides are out of date.
The toolbar badge shows `!` when attention is needed, and the options-page
footer shows the extension and background-service versions together.

For institutional handoffs, *papio* uses your library's OpenURL resolver first.
If it links straight to the provider, *papio* follows it. When Alma/Primo shows an
online-services menu instead, the extension follows your library's top full-text
link in *papio*'s own tab; you do not need to click **Available Online** or **View
full text**. It never chooses physical-item, scan, interlibrary-loan, or
terms-acceptance options — those stay your decisions. If your library's resolver
is on a domain the extension isn't preapproved for, that step stays assisted.

Opening a browser-handoff row from the inbox focuses that job's tracked
resolver tab; it does not open the DOI in a separate, untracked tab. Re-running
`papio actions open` behaves the same unless that tracked tab is on an
authentication page (or awaiting authentication), when the extension re-drives
its retained resolver URL for a fresh sign-in attempt. It never navigates a
provider page that is already progressing a download. If Alma or Primo
explicitly reports that no electronic full text or online link exists, the
extension marks the route unavailable instead of sending you through the same
institutional-login loop again. An empty or still-loading resolver page remains
assisted rather than being treated as proof of no access.

*papio* also closes the tabs it opened once it no longer needs them: after it
files a paper, when a job ends, or when a newer tab for the same paper replaces
one. Pin a tab, or move it out of *papio*'s window or tab group, to keep it. A
toast with **Reopen** gives back the tabs of filed papers. See
[When papio closes its tabs](../concepts/browser-handoff.md#when-papio-closes-its-tabs).

For automatic downloads, we recommend **Settings → All-sites access**.
Turn on **All sites** once per profile and confirm the browser prompt.
This allows *papio* to read and change data on every HTTPS site in the profile,
including separate PDF hosts. You still need to sign in to your library.
Your subscription determines which papers you can read.

For selective access, leave **All sites** off.
Before you retry a batch, open **Settings → Provider access** or choose
**Review access** in the popup. Each missing site appears once, with the papers
that still need it. The browser remembers blocked hostnames after a restart or
cancellation. It keeps no paper details in that list. **Restore** means the
browser previously allowed that site.

Select the sites you use, then choose **Allow selected**. This requests HTTPS
access only for those exact hosts. To add one site, enter its hostname or paste
an HTTPS link and choose **Allow site**. *papio* resumes waiting pages.
Submit cancelled papers again.

The provider switches below the list can also cover subdomains. Hover over a
row or focus its switch to see the full pattern.

While handoff jobs are still open, the extension keeps one pinned, muted tab and
reloads it now and then to keep your session alive. If it detects that your
institution's login page has taken over, it stops reloading, brings the tab
forward, and flags a single sign-in request. Sign in normally there; once you're
back, the extension resumes. This keeps you to one login per research session —
it does not automate your credentials.

After a paper's sign-in comes back and your library's page confirms that you
are signed in, the other papers waiting at that library open one after another
without a new sign-in, and their downloads run side by side. If one of them
still meets a sign-in page, the rest wait until you finish it or close its tab,
so only one sign-in is in front of you at a time. Signing out of the library
also stops it.

### Use your library's OpenAthens link

Some libraries show a resolver page that stays empty in a background tab. If your
library uses OpenAthens, you can skip that page for any valid DOI in delegated
mode. *papio* then opens the paper's DOI through your library's
OpenAthens redirector. The redirector signs in to the publisher with your
institution and opens the article.

1. Find your OpenAthens domain. Open a link from your library that goes to a
   publisher. Look for `go.openathens.net/redirector/<domain>` in the address or in
   the link itself. The `<domain>` part is the value you need, for example
   `example.edu`. Your library's help page can also tell you.
2. Add it to your config. Use the lowercase name only. Do not add `https://`, a
   slash, a port or a query.

   ```toml
   [browser]
   openurl_base_url = "https://example.primo.exlibrisgroup.com/nde/openurl"
   openathens_domain = "example.edu"
   ```

   For a named profile, put the same key under `[browser.resolvers.<name>]`.
3. Update *papio* to a version that knows the key before you save the config. An
   older *papio* rejects the whole config file when it sees an unknown key.

*papio* normally tries the redirector first. If the publisher refuses access,
*papio* tries the library route. A verified copy from the library can change
the [order for later papers](../concepts/browser-handoff.md#institution-specific-routing).
The redirector does not sign you in by itself. If OpenAthens asks you to sign in,
sign in normally in the tab.

### Use your library's EZproxy

Check a publisher link on your library's site. If it starts with a login
address like the one below, copy everything through `url=` or `qurl=`.
Keep an `auth=` tag if your library includes one.

1. Update *papio* and the extension before you add the new setting.
2. Set your library's OpenURL resolver and proxy prefix together. Replace both
   example addresses. `--ezproxy-prefix` also accepts a complete library link.

   ```sh
   papio init --non-interactive \
     --openurl-base 'https://library.example.edu/discovery/openurl' \
     --ezproxy-prefix 'https://ezproxy.example.edu/login?url='
   ```

   To edit the config instead, use `[browser]` for the default library or
   `[browser.resolvers.campus]` for a library you select with `--resolver campus`:

   ```toml
   [browser.resolvers.campus]
   openurl_base_url = "https://library.example.edu/discovery/openurl"
   ezproxy_prefix = "https://ezproxy.example.edu/login?auth=staff&qurl="
   ```

3. Remove `openathens_domain` from that profile if you want EZproxy instead.
   OpenAthens takes precedence when both settings exist.
4. Run `papio daemon stop` so the next job uses the new settings.
5. Allow the extension to read the proxy and its publisher hosts when it asks.
   For example, a publisher page can appear on `www-example-com.ezproxy.example.edu`.

Sign in normally if the proxy asks. Some libraries accept publisher links but
do not proxy `doi.org`. If the proxy repeatedly says the destination is not
configured, ask your library about `doi.org` or clear `ezproxy_prefix`.
The OpenURL resolver still works without the proxy.

### Find a library copy with LibKey

If your library uses LibKey, find the number after `/libraries/` in one of
its BrowZine or LibKey.io links. For a library you already set up, run
`papio init --libkey-library-id 1234 --libkey-mode link` with that number.
This opens the library link in your browser without a key.

If your library gives you a Third Iron API key, use
[LibKey lookups](../reference/config-reference.md#libkey-lookups) instead.
The daemon can then find an open PDF without a tab or send your browser
straight to a library copy. Neither mode grants a subscription.

### Watch the institution session

The popup's **Institution session** card reports the browser-local resolver
state: **Signed in**, **Signed in <age> - due a recheck**, **Signed out or
expired**, **Sign-in needed - papio paused**, or **Keep-warm off**. A newer
inconclusive check says what *papio* could not verify instead of repeating an
older verdict. One exception keeps both facts visible: a fresh signed-in
verdict followed by an empty check says **Signed in recently - no library page
open to recheck**. When every configured institution is signed in and freshly
verified, the card says **All institutions signed in**.

If a paper is waiting for sign-in, a completed HTTPS navigation on that
paper's declared publisher host schedules a fresh check of the matching
library resolver. The extension reads no publisher page content for this
trigger. The publisher page cannot set the popup's signed-in or signed-out
verdict. If *papio*'s own resolver tab is still paused on an identity-provider
page, *papio* leaves that page open and creates a muted background resolver tab
for the check. The replacement surfaces only when the resolver itself says
that sign-in is still required. A tracked *papio* tab returning from
authentication can still release same-institution queued work through its
existing job-scoped evidence path. Other hosts, queued-only papers, unknown
bindings, and ambiguous institutions do not authorize this publisher-triggered
check. A same-document sign-in with no completed navigation falls back to the
normal keep-warm refresh cycle.

After you sign in, `papio doctor --unattended` can use a newer check of
that library page in the same browser. You do not have to wait for an
earlier page check to expire. A sign-out from the provider still takes
priority. A page check alone does not authorize other papers to use the
sign-in.

If the browser still needs access to the configured resolver, the card says
**Library page access required** and offers **Allow** for that institution
only. The permission is separate from the session verdict, so a missing grant
does not mean you are signed out. **Sign in** focuses the ordinary resolver tab
when a library route is configured. Sign in, complete any MFA or other
institution step yourself, and return to the provider page; *papio* never
fills credentials or copies cookies.

The **Options** page controls this browser-local behavior. **Keep-warm mode**
has three settings:

- **While papio has work** refreshes the resolver while institutional papers
  are active.
- **Always for current library** keeps the configured resolver warm even when
  no paper currently needs it.
- **Off** stops automatic resolver checks.

**Refresh interval** chooses how often either active mode refreshes the resolver
(2–30 minutes). The card and options controls describe this browser's session
only. They do not change daemon access policy or send login details anywhere.

### Let papio open parked handoffs for you

Without help, a parked handoff waits until you run `papio actions open` or open
it from the inbox. The *paced drive* does that step for you. Use it when many
papers are parked and you want *papio* to work through them slowly, while your
browser stays open and you do other work. It is off by default.

To turn it on, add this section to your configuration file, then load it into
the background service:

```toml
[drive]
enabled = true
```

```sh
papio config reload
```

The drive then works like this:

- It opens one parked handoff at a time, oldest first, through the same path
  as `papio actions open`. Your extension settings still decide where the tab
  opens.
- By default, it opens at most 10 papers in any hour, and it does not open the
  same paper again for 6 hours, whatever the result was.
- It waits while no browser is connected to *papio*, while any other browser
  work is still running, while a sign-in is in progress, and during your
  `notify.quiet_hours`.
- It skips papers from a provider that is refusing this browser, together with
  every paper that has the same DOI prefix.
- If the sign-in for one paper does not come back within 10 minutes, it leaves
  that paper, holds back every paper with the same DOI prefix for 6 hours, and
  goes on to the next paper. A sign-in that comes back and then asks again
  starts a new 10 minutes.
- If this happens to the two most recent papers, and they come from different
  providers through the same library, the drive pauses and sends you one
  notification. Sign in to your library in the browser. The drive continues by
  itself when any sign-in comes back, or when you run `papio drive resume`.

The drive never accepts publisher terms, never submits a document-delivery
request, and never resolves an identity review. Those decisions stay with you.
It sends nothing new off your machine: it opens the same handoff links that
`papio actions open` opens, in your own browser.

Use these commands to check and control it:

```sh
papio drive status   # what it would open next, and what blocks it
papio drive pause    # stop paced opens until you resume
papio drive resume
```

`papio drive status` prints one line, for example how many of the hourly opens
it used, the next job, and a `blocked by:` list. The blocker names are:

| Blocker | Meaning |
| --- | --- |
| `disabled` | `[drive] enabled` is not `true`. |
| `paused` | You ran `papio drive pause`, or two sign-ins in a row did not come back. |
| `system_paused` | You ran [`papio pause`](#pause-everything). |
| `quiet_hours` | The time is inside `notify.quiet_hours`. |
| `holder_absent` | No browser is connected to *papio* to receive handoffs. |
| `rate_limit` | The hourly limit is used up. |
| `in_flight` | The previous paced open has not settled yet. |
| `browser_busy` | Other browser work is still running, including work you started. |
| `sign_in_pending` | A sign-in is in progress and still inside its 10-minute wait. |
| `no_eligible_job` | No parked paper can be opened now. |

A pause stays in force across a restart of the background service. The drive
never lifts a pause that you set; only `papio drive resume` does. A coding agent
that uses *papio*'s MCP tools can pause the drive but cannot resume it.

Each paced open is recorded on its job as `drive.paced_open`, so
`papio jobs get <job-id>` shows it. To turn the drive off, set
`enabled = false` (or remove the section) and run `papio config reload`.
The limits above are defaults you can change; see
[`[drive]` in the configuration reference](../reference/config-reference.md#drive).

### Let an acquisition agent drive the page

Some publisher pages have no packaged *papio* adapter, or the page changed and
the adapter no longer works. In delegated mode, the optional acquisition agent
can continue there. It sends a description of the page to a model you choose,
and the model picks the next step. On Chrome with a compatible extension, the
agent starts as soon as the packaged routes have no immediate answer. On
Firefox, or with an older extension, it keeps its earlier behavior: it runs
only after the packaged and generic routes have failed and picks one control
on the article page.

You need:

- `access_mode = "delegated"`;
- an agent backend: a TypeSafe API key (a paid service, the default), an
  OpenAI-compatible endpoint, or a local command (see the
  [configuration reference](../reference/config-reference.md#agent-acquisition));
- site access in the extension for each site the agent visits; and
- a daemon and extension that both support the agent. With an older
  extension, the page stays assisted.

To turn it on, save your key, then restart the background service:

```sh
papio config agent set      # asks for the key at a hidden prompt
papio daemon stop           # the next papio command starts it with the key
papio config agent status   # shows the setup without printing the key
```

To read the key from a secret manager instead of a prompt, pipe it into
`papio config agent set --key-stdin`. *papio* keeps the key in macOS Keychain,
Windows Credential Manager, or Linux Secret Service, and writes only a
reference to it in your configuration. `papio config credentials` manages the
same record under the target `agent.typesafe`.

What leaves your machine: on Chrome, for each decision, the backend receives
the paper's DOI and title, the page's host, path and title, up to 120 lines of
visible page text, up to 120 controls with their labels and states (with a
link's host and path), and the steps the attempt already took, at most 64 KiB
in all. A key-bearing backend also receives your key. Query strings,
fragments, form values, cookies, passwords, card fields and PDF bytes are not
sent. On Firefox the agent sends only the DOI, the title and at most 80
controls with their labels, roles and disabled state.
[Privacy](../privacy.md#agent-acquisition) lists the details.

What the model can do on Chrome: it picks one action from the ones offered.
It can click a control, type into a field, choose a list option, open a link,
go to an address, save a PDF from inside its tab, scroll, wait, go back, say it
is done, or stop with a named reason (no access, sign-in, challenge, payment,
terms, not found, other). When it types, it names only what to type (your
institution's name, the paper's DOI or its title), and *papio* fills in the
text. An address it supplies must be `https`, and *papio* refuses one on your
own network. It cannot run code or choose a control that is not on the page,
and *papio* refuses any other answer. The agent never types into a password
field and never clicks inside a challenge. At a sign-in, challenge, payment or
consent page it stops and keeps the tab for you. On Firefox it answers with
one enabled control, `WAIT` or `BLOCKED`. Either way the downloaded file goes
through the same PDF and identity checks as every other file.

Each decision is one backend request; with TypeSafe it is paid. For one
download attempt, *papio* allows at most 60 decisions in ten minutes and 30
seconds for each model call by default. `[agent] max_decisions`,
`attempt_seconds` and `request_seconds` change these limits.

To see what the agent did, run `papio jobs get <job-id>`. When the agent chose
the control that produced the file, the `artifact.producer` line says
`producer=agent` and names the decision. `papio stats producers` counts these
papers (see [See who produced each paper](#see-who-produced-each-paper)).

For a browser handoff, look for **model admission** (`model_admission` in
JSON). `no_offer` means the job has an open handoff but no record of an
offer to the browser. `queued_only` means the browser acknowledged the
queue but never reported starting the paper. A `worker:` label names the
step the extension reached. A `gate:` label names the check that stopped
it. `request_without_result` means *papio* reserved a request but has no
result. `decision` means the model answered, not that the download worked.
Check the following events for a refusal such as `gate:permission_missing`.

To turn the agent off, run `papio config agent remove` and restart the
background service. If you set `PAPIO_TYPESAFE_API_KEY` in the daemon's
environment, remove it too. `remove` keeps the stored key; to delete it, run
`papio config credentials delete REFERENCE --yes` (without `--yes` it only
describes the deletion). The
[agent section of the configuration reference](../reference/config-reference.md#agent-acquisition)
covers Windows sign-in sessions and the Firefox download rules.

### Send a PDF already open in the browser

If a handoff or a provider page has reached a PDF, open the popup and choose
**Send this PDF to papio**. The popup recognizes a direct PDF URL and the built-in
Chrome or Firefox PDF viewer, then queues the DOI or associates the current tab
with its existing job. The extension starts a browser-managed download named
`papio/<job-id>/paper.pdf`. That name is *relative*: Chrome's download
steering can only place a file inside the browser's own download directory,
so the file lands at `<your browser download folder>/papio/<job-id>/`. The
daemon's adoption root is the matching `papio` folder — by default
`<your download folder>/papio`, which `papio init` creates for you — and it
adopts the file from that job-scoped location, running the same validation
used for a directly fetched PDF. The popup reports **Sending PDF to papio…**
and then **papio adopted PDF (validating)**; the inbox and `papio activity` show
the later outcome.

You only need `download_adoption_root` if your browser downloads somewhere
other than this account's download folder; set it to that folder's `papio`
subdirectory. `papio doctor` fails the `adoption_root` check, and names the
path it resolved, whenever the configured root is not a `papio` directory a
browser could steer into — the failure mode is otherwise completely silent,
because nothing errors, files simply never get adopted.

The download path is deliberate: do not rename a file into another job's
directory. If validation rejects the PDF, the job remains actionable so you can
provide a different file. If the current tab is only a DOI or provider landing
page, use the header's **+** (**Acquire this page**) or the browser handoff
first; **Send this PDF to papio** is for a PDF page.

### Acquire from a link, a selection, or the keyboard

You do not need to open a paper's page to acquire it:

- **Right-click a link** to a DOI, a publisher article, arXiv, PubMed or PubMed
  Central and choose **Acquire with papio**. The item appears only on links that
  can name a paper.
- **Select an identifier** in any page, right-click it and choose **Acquire
  selected DOI, arXiv ID, PMID or PMCID with papio**. Write the label for an arXiv
  ID or a PMID: `arXiv:2401.00001` and `PMID: 12345678` work, and bare digits do
  not, because a bare number can be several things. A PMC ID needs its `PMC`
  prefix. Select one paper at a time; for a whole list use **Select papers on
  this page**.
- **Press Alt+Shift+D** to acquire the paper on the current page. Change the keys
  at `chrome://extensions/shortcuts`, or in Firefox under **Add-ons** → gear →
  **Manage Extension Shortcuts**.

A short message in the page says whether the paper was added, was already in
*papio*, or could not be read. A link to a supplement or a figure is refused
rather than read as its article. The shortcut takes the paper the page itself
declares, not a paper that the page only cites. Some pages, such as Firefox's PDF
viewer, do not let an extension draw a message. A failure then shows as a **!** on
the toolbar button, and the popup says what failed; an added paper is in the inbox.
An arXiv ID or a PMID needs a current *papio* daemon.

### PDF downloads in Firefox

Firefox does not expose Chrome's `downloads.onDeterminingFilename` hook. The
popup's direct **Send this PDF to papio** download still uses its job-scoped
filename, but a provider button that starts its own click download cannot be
rerouted automatically and remains human-assisted. When that happens, wait
until the PDF is open and use **Send this PDF to papio** rather than assuming an
unrelated file in `Downloads` will be adopted.

### Supply a PDF you already have

If you already have the paper as a file — an email attachment, an
interlibrary loan copy, or an earlier download — give it to its job directly:

```sh
papio jobs supply-pdf <job-id> ~/Documents/paper.pdf
```

The command refuses a directory, a symbolic link, a file that does not begin
with `%PDF-`, and a file larger than `[fetch] max_bytes`. It copies the file
into `<data_dir>/supplied/<job-id>/`, and the daemon reads the copy only from
there. Your original file does not change. The daemon then runs the same
checks as **Send this PDF to papio**: the PDF must be readable, and it must be the
paper that the job asked for. A PDF of a different paper never becomes ready.

The command prints the job, the outcome, the job state, and the SHA-256 of the
file. The outcome is one of these:

- `accepted`: the PDF passed, and the job is `ready`.
- `needs_review`: the PDF names a different work, or it is encrypted or holds
  active content. The job waits for your review action.
- `rejected`: the PDF failed validation. The job waits for a different file. An
  `unavailable` job stays `unavailable`.

The job can be `queued`, `resolving`, `fetching`, `retry_wait`,
`awaiting_human`, or `unavailable`. A paywalled job often waits in `retry_wait` between
attempts; the command takes it from there. The command refuses a job that is
validating or waiting for review, and a `resolving` or `fetching` job that
*papio* is working on at that moment. Try again when `papio jobs get <job-id>`
shows the job waiting. The command also refuses a job that is waiting on a
document-delivery request, in any state. Check that request with
`papio delivery get <job-id>`, and settle or cancel it first.

The command moves a `queued` or `retry_wait` job to `awaiting_human` before it
reads the file. If it then fails before validation starts, it puts a
`retry_wait` job back in `retry_wait`. A `queued` job cannot go back to
`queued`, so it stays in `awaiting_human` with a `manual_download` action, and
the error says that the job is parked awaiting a PDF. Supply the PDF again.

An `unavailable` job takes a PDF directly; you do not submit the work again.
If *papio* rejects the PDF, if you reject it in its identity review, or if the
command or the daemon stops before the job has a result, the job goes back to
`unavailable` with the reason it had. The date of its automatic re-check does
not change, and you can supply another file. The command refuses when another
job already has this paper, and names that job.

A `ready`, `imported`, `failed`, or `cancelled` job cannot take a PDF. Submit the work again, for example with
`papio acquire --doi <doi>`, and then supply the PDF to the new job id. The
command prints this remedy when it refuses a finished job.

`papio stats producers` counts a supplied PDF as `manual`.

### When papio could not get a paper

An `unavailable` job is not a dead end. `papio jobs get <job-id>` and
`papio status` list the next steps for it, best first:

1. Give *papio* the PDF, if you have it, with `papio jobs supply-pdf`.
2. Retry the job so that your library's document delivery can request the paper.
   This step appears only when document delivery is configured for the job's
   institution, the access mode uses it, and the work has an identifier.
3. Do nothing. From the date it shows (`[zotio] unavailable_recheck_days`), the
   job is due for an automatic re-check. *papio* re-checks each job once, under a
   new job; a new job that also ends `unavailable` becomes due again. If the
   job was already re-checked, the step names the new job.

If the browser dropped the paper without a reason and your library resolver can
still open it, the first step is `papio jobs redrive <job-id> --revision 0`,
which opens it again. With `--json`,
both commands return the steps as `next_steps`, each with `kind`, `text`, and
where they apply `command` and `at`. The extension's history page shows the same
steps; see [See your acquisition history and impact](#see-your-acquisition-history-and-impact).

Use `papio jobs add-component <job-id> <path> --role supplement` (or `appendix`)
for supplements and appendices. The job must be ready or imported. The file can
be anywhere on this computer: papio copies it into its data directory and leaves
your original in place. The MCP command tools do not offer `supply-pdf` or
`add-component`, because they read a file on this computer. To have *papio* add
the supplementary PDFs of ACS and Science papers itself, see
[`[acquisition]`](../reference/config-reference.md#acquisition).

To copy the main PDF, supplements, and appendices together, run
`papio bundle export <job-id> --output <dir>`. The
[bundle manifest](../concepts/validation-and-provenance.md#from-accepted-pdf-to-bundle)
lists each file and its checksum.

## 6. Read the batch outcome

Ask for a joined view of the original batch manifest, live job state, events,
and human actions:

```sh
papio batch report latest --markdown
```

Use a concrete batch ID instead of `latest` when tracking more than one run.
Without `--markdown`, the command prints the normal table; `--json` provides the
structured report. Outcomes include imported, browser-fetched-then-imported,
existing-item-attached, acquired (validated but not imported, the normal outcome
without `--auto-import`), import-failed, awaiting-human, needs-review, failed,
skipped-owned, and in-progress.

### Report the numbers for a systematic review

Use `papio batch report latest --markdown` or
`papio campaign report <campaign-id> --markdown` for the PRISMA retrieval
flow. It starts with the records you supplied. It counts each distinct work
once after removing duplicates and invalid records. A work you already own
does not count as a retrieval attempt. Neither does a queued, unsubmitted,
missing or cancelled job.

The flow separates validated PDFs by access route, unsuccessful retrievals
by reason, and works still in progress or awaiting a decision. If library
import fails after validation, the PDF still counts as retrieved. These
numbers describe acquisition, not screening for eligibility or inclusion
in your review.

Batch and campaign reports say where each validated PDF came from:

- `source`: what found the PDF, such as `unpaywall`, `europepmc`, `browser`, or
  `operator` for a file you supplied.
- `access_basis`: `open_access`, `institutional`, `licensed_api`, or `manual`.
- `provider`: the host that served the PDF. For a browser download, it is the
  host of the page the PDF came from.

A value is `unknown` when *papio* has the PDF but did not record that fact. A
record without a validated PDF has no value.

Each report also counts its records by source, by access basis and by reason.
Every record is counted once in each breakdown, so each one adds up to the
number of records. `none` counts the records that have no value: no PDF, or no
reason to give. In `--json` output the counts are `by_source`,
`by_access_basis` and `by_reason`, under `summary` for a batch and at the top
level for a campaign.

For a spreadsheet or a statistics package, ask for CSV:

```sh
papio batch report latest --format csv > batch.csv
papio campaign report <campaign-id> --format csv > campaign.csv
```

The CSV has one row per original record, in input order. That includes failed
works, works you already own, and campaign records that *papio* could not read
or has not submitted yet. In a batch with invalid identifier lines, each such
row has `failed` as its outcome and `invalid_identifier` as its reason.
`detail` gives the original line number and the error. Blank lines and comments
do not get rows. A duplicate work or a malformed JSONL record stops the whole
batch before submission.

Both reports have the same columns, in this order. A later version can add
columns at the end but does not move or rename these:

| Column | Content |
| --- | --- |
| `record` | Position of the record in the input, from 1 |
| `citation_key` | Campaign only: the BibTeX key, RIS ID, or CSL id |
| `title`, `authors`, `year` | As given; authors are separated by `; ` |
| `doi`, `pmid`, `arxiv` | Identifiers, when known |
| `isbn`, `openalex` | Batch only: identifiers, when known |
| `outcome` | The outcome the report gives for the record |
| `reason` | The token that `by_reason` counts; empty for `none` |
| `detail` | More explanation, such as the message for a refused record |
| `source`, `access_basis`, `provider` | As above; empty when there is no PDF |
| `job_id` | The job, when one exists; duplicate campaign records share one |
| `pmcid` | PubMed Central identifier, including the PMC prefix |

A cell that a spreadsheet would run as a formula (it starts with `=`, `+`, `-`
or `@`) gets a leading apostrophe. A title can contain a line break inside its
quoted cell, so read the file with a CSV parser, not line by line.

After an upgrade, a daemon from the earlier version can still be running. It
cannot say where a PDF came from: the text and JSON reports then leave the new
fields out, and CSV stops with an error. Run `papio daemon stop` and repeat the
command.

### Archive an acquisition you do not intend to file

```sh
papio jobs archive <job-id> --confirm
papio jobs disposition <job-id>
papio jobs get <job-id>
papio jobs restore <job-id>
```

Archive applies only to a validated `ready` acquisition. It records an audit
event and removes the job from actionable ready views and uncollected warnings.
The PDF, identity evidence, and cached-artifact references remain intact.
Restore makes the job actionable again; neither command deletes PDF bytes.
Import backfill excludes archived jobs.

Archive refuses jobs with a Zotero apply receipt, including a failed receipt,
because an external mutation can report failure after committing. It also
refuses an acquisition while a hook execution reservation remains unresolved.
See the [hook execution limits](hooks.md#archive-and-hook-execution).


## 7. Turn a successful search into a watchlist

A watch repeats discovery, ownership filtering, capped submission,
auto-import policy, collection routing, and notifications on a schedule:

```sh
papio watch add "appropriate reliance on AI" \
  --cadence weekly --limit-per-run 10 --collection "AI reading" --oa-only
papio watch list
papio watch run <watch-id>
papio watch resume <watch-id>
papio watch remove <watch-id>
```

`--cadence` accepts `daily`, `weekly`, or `Nh`; `--limit-per-run` accepts 1
through 50. `--year-from` and `--year-to` apply the same publication-year limits
as search. Watch execution is serial, records its last result, and auto-disables
a watch after five consecutive failures. To bring a disabled watch back, fix the
cause, force a run with `papio watch run <watch-id>`, and once that run
succeeds, run `papio watch resume <watch-id>`. The watch keeps its id, query, and
digest history, and its next scheduled run comes one cadence after the forced
run. Resume refuses while the latest run is still a failure. Removing a watch
does not remove jobs or Zotero items created by earlier runs. It does delete the
watch's digest, so `papio watch remove` refuses a watch that still has pending
digest works until you add `--discard-digest`.

### Follow an author, a journal or a collection's citations

A watch can follow a target instead of a query:

```sh
papio watch add --author 0000-0002-1825-0097 --mode alert --cadence weekly
papio watch add --venue 2167-8359 --mode alert --cadence weekly --year-from 2026
papio watch add --cites 10.1000/example --mode alert
papio watch add --cites-library citations --mode alert --cadence weekly
papio watch add --cites-collection ABCD2345 --mode alert --cadence weekly
```

- `--author` takes an ORCID iD or an OpenAlex author ID (`A…`).
- `--venue` takes an ISSN or an OpenAlex source ID (`S…`).
- `--cites-library` follows new citations of every paper in one configured
  `[[library.sources]]` entry. It works with and without zotio.
- `--cites-collection` does the same for one Zotero collection. It needs zotio
  and takes the collection's 8-character key, not its name. Papers in
  subcollections are not included.

*papio* reads the selected collection directly. It reuses OpenAlex IDs for
papers it has already found until you restart the daemon.

`papio search "<topic>" --json` shows the IDs to use: `author_ids` and `venue`
on each OpenAlex result.

You can combine `--author` and `--venue` with each other, with a query, and
with one citation flag. A paper must then match all of them.

Author, venue and collection watches always search OpenAlex, because the other
sources cannot answer them, so `openalex` must be in `discovery.sources`. `--source` pins any other
watch to one source; `--source openalex` also lets a query be combined with
`--cites` or `--cited-by`.

They list the newest papers first. A first run also reports older papers that
you do not hold, and later runs work back through them; add `--year-from` to
skip them. The per-run limit still applies.

A collection watch reads the collection again on each run. It checks up to
500 distinct DOIs per run, in groups of 50. If a group fills the run's limit,
the next run starts with the next group. After the last group, the watch
returns to the beginning. It remembers the rotation and each group's place
in the results across daemon restarts. A paper you add behind the current
position joins the next sweep.

`papio watch list` shows how many DOIs the watch checked if it did not cover
the whole collection. The watch skips papers without a DOI. It checks again
for DOIs that OpenAlex did not recognize. In acquire mode, avoid a source
that also contains the papers *papio* files: each acquired paper would then
add its own citations to the watch.

### Change settings without resetting history

```sh
papio watch edit <watch-id> --cadence weekly --limit-per-run 10 \
  --collection "Revised reading"
```

Edit changes the label, cadence, per-run limit, collection, tags, and OA/year filters.
`--tag` replaces the watch's tags for papers queued from then on, and
`--tag ""` clears them.
It keeps the watch id, digest, and previous run history. Query, citation seed,
follow target, pinned source, and alert/acquire mode do not change through edit; create a new watch for those
changes. Editing an alert does not turn it into automatic acquisition.

### Manage watches in the browser

Open the inbox, choose **Watch hits**, then **Manage watches**. The view lists
each watch with its target, source, tags, mode, schedule, limit and last failure.

- **New watch** follows a search, the papers that cite a DOI, or the papers that
  a DOI cites. Alert mode is preselected: a run only lists new papers. Acquire
  mode queues papers without asking you and asks Zotero to import each finished
  PDF; the form states this before you save.
- **Edit** keeps the target, mode, hits and run history. Enter one Zotero tag
  per line. Clear the tags to stop adding them to new imports.
- **Run now** starts one run in the background. It is also the repair step for a
  watch that failed runs switched off: when a run succeeds, **Resume** puts the
  watch back on its schedule.
- **Remove** asks first. If the watch has hits that you have not reviewed, the
  question names how many it deletes. If the hits change before you confirm,
  *papio* keeps the watch and shows the new count.

To follow the citations of the paper in the current tab, open the *papio* popup,
choose the arrow beside **+**, and choose **Follow papers that cite this one**.
The inbox opens with the form filled in; nothing is saved until you save it.

When there are no hits, the Watch hits tab says whether you have no watches, no
new hits, or a watch that is off. These controls need a daemon that supports
them and a matching native host. Use the terminal to create backfill watches
or to follow an author, venue, library or collection.

### Backfill a non-Zotero citation source

```sh
papio watch backfill add --source citations --cadence daily --limit-per-run 10
papio watch run <watch-id>
```

Name a configured `record_present` library source explicitly. The watch reads
the source before submitting jobs, excludes positive `pdf_present` claims, and
records durable once-only submission receipts. A malformed or incomplete
ownership feed prevents submission. A BibTeX `file` field never proves PDF
ownership. The Zotero backfill path remains separate.

Use the [managed folder destination](hooks.md#managed-folder-filing) or an
existing best-effort hook for non-Zotero filing.


### Pin a watch to one source

A watch searches every backend in `discovery.sources`. `--source` limits it to one
of them:

```sh
papio watch add "asthma[mh] AND biologics[tiab]" --source pubmed --cadence weekly --mode alert
papio watch add --cites PMID:24752654 --cadence weekly --mode alert
papio watch add "asthma[mh]" --source pubmed --related-to PMID:24752654 --mode alert
```

PubMed watches accept `--cites`, `--cited-by` or `--related-to`, with an
optional query. Only PubMed watches accept `--related-to`. *papio* refuses
a citation watch on arXiv or a source outside `discovery.sources`.
If you later remove the source from
`discovery.sources`, the watch's runs fail with an error that names it.

### How far a watch looks

A search watch reads the first page of results, where new papers appear.
When that page holds nothing new, the run reads deeper pages, up to four pages
of at most 25 results for each discovery source. A collection citation watch
instead alternates between new results and older pages for each group of
DOIs. It can read three extra pages per run when it finds no new papers.
A work is new when you do not already hold it and, for an alert watch, when it
is not in the watch's digest. A digest entry you cleared or acquired still
counts, so an alert watch never reports the same work twice. An acquire watch
also skips papers it has already queued.

The watch stores where each source's deeper scan stopped, and the next run
continues from that position instead of reading the same pages again. When a
source reports the end of its results, the next deeper scan starts again after
the first page. A stored position that no longer fits the watch's search is
discarded, and the scan starts again; this is not a failure.

A run that could not look at every result is not a clean, empty success.
`papio watch list` shows the reason after `last run:`, and `papio watch run`
adds `discovery scan incomplete`:

- `scan limit of 4 pages reached with more results left`: the next run
  continues from the stored position.
- `<source>: <error>`: the source failed, or its request budget is spent. The
  source keeps its stored position, and the next run tries it again.
- `later results lie past the source's result window`: arXiv and Semantic
  Scholar search do not page past a fixed number of results.
- `cannot page past its first results`: the source returns only one page.

PubMed also stops at a fixed number of results, about 10,000 for one search.

Result order is not fixed. OpenAlex and Semantic Scholar rank by relevance,
and the ranking changes as their catalogues grow, so a deeper scan can repeat
or miss a work. arXiv lists the newest papers first, and PubMed in a watch lists
the most recently added records first, so they can only repeat a work. The
deeper scan is a rolling sweep, not proof that *papio* saw every match.

### Keep the background service running

Watches, alert digests, the paced drive, delivery polls and Zotero retries run
inside the *papio* background service. A command or the browser extension starts
that service when it needs it, and it then keeps running after you close them.
It does not come back by itself after you restart the computer or sign out, or
after a crash. To have it start when you sign in, install it once:

```sh
papio daemon install
```

This registers the service with your own account and starts it. It needs no
administrator rights:

| System | What it creates |
| --- | --- |
| macOS | A launchd agent, `~/Library/LaunchAgents/com.orgmentem.papio.plist` |
| Linux | A systemd user unit, `~/.config/systemd/user/papio.service` |
| Windows | A scheduled task that runs when you sign in, `papio daemon <user name>` |

The service restarts the daemon after a crash. `papio daemon stop` still stops
it, and it stays stopped until your next sign-in, the next *papio* command or the
browser starts it. A daemon that a command or the browser starts runs outside the
service, so a crash does not restart it. Run `papio daemon install` again to put
it back under the service, and also after you move the `papio` program.

- **One service for each user.** It runs the config you installed it with. If you
  run `papio --config other.toml daemon install`, the service moves to that config.
  Use an absolute path for `data_dir`. If you change that path, run the install
  command again. The service will not open a different database on the old socket.
- **If installation fails.** *papio* checks the existing service and writes the new
  definition before it stops the daemon. It leaves other services alone. If the
  replacement fails to start, *papio* tries to restore the previous service or
  restart the daemon directly. Check `papio daemon status` if recovery also fails.
- **Shell variables.** The service gets your `PATH` from the time of the install,
  but no other variable from your shell, except the ones that move *papio*'s
  config or your downloads folder. If you keep a key in an environment variable,
  store it with `papio config credentials set` instead. On Windows the task gets
  your account's environment.
- **Linux: running after you sign out.** systemd stops your services when you sign
  out. To keep them, run `loginctl enable-linger`. A service that starts before you
  sign in cannot read keys from a locked keyring. A system without systemd needs
  its own service definition that runs `papio daemon`.
- **macOS: Downloads access.** macOS can ask whether *papio* may open your
  Downloads folder, even if your terminal already may. Allow it, or *papio* cannot
  pick up browser downloads.

`papio doctor` shows the service in its `daemon_service` row. To remove it:

```sh
papio daemon install --uninstall
```

### Alert-only watches: report first, acquire on demand

`--mode alert` runs the same discovery and ownership filtering but records new
works in a per-watch digest instead of acquiring them — each work is reported
once, ever:

```sh
papio watch add "appropriate reliance on AI" --cadence weekly --mode alert
papio watch digest <watch-id>            # review what's new
papio acquire --from-digest <watch-id>   # queue everything pending
papio acquire --from-digest <watch-id> --keys 10.1000/example  # or just some
papio watch digest clear <watch-id> --all  # discard every pending work
```

Acquired entries leave the digest automatically; cleared ones simply stop
being pending (they will not be re-reported). Clearing discards every pending
work, including works `papio watch digest` did not show (it lists 100 by
default), so it requires `--all`; `--dry-run` counts them first.

Alert watches check ownership twice: when the run records new works, and again
when `--from-digest` acquires them. Both checks use zotio when it is configured
and your `library.sources` otherwise, with the same rules as acquisition
watches. A digest entry you already hold leaves the digest without a job. If a
library source cannot be read, the run fails and `--from-digest` creates no
jobs, rather than report an unknown work as new.

### Backfill watches: acquire missing PDFs

`--kind backfill` takes no query — each run queues Zotero items that are
missing an attached PDF, exactly like `papio acquire --from-zotio`, bounded by
`--limit-per-run`:

```sh
papio watch add --kind backfill --cadence daily --limit-per-run 10 \
  --collection "AI reading"
```

Re-runs are idempotent: already-queued or completed items are skipped. Items whose
last attempt ended `unavailable` wait for
`zotio.unavailable_recheck_days` (default 14) before being checked again.

#### Run when the Zotero library changes

Add `--on-change` to fetch a paper soon after you save it to Zotero without a
PDF, for example with the Zotero Connector:

```sh
papio watch add --kind backfill --on-change --cadence daily --limit-per-run 10
papio watch edit <watch-id> --on-change         # turn it on for an existing watch
papio watch edit <watch-id> --on-change=false   # turn it off
```

While Zotero desktop is open, the daemon looks at the size and time of Zotero's
database files every 10 seconds. It never opens them. When the library has been
quiet for one minute, *papio* syncs the items in zotio's local mirror and queues
the new ones. Two such runs are at least five minutes apart. A library that
never goes quiet gets a run every ten minutes.

A change run differs from a timed run in what it takes:

- It takes only items added since its last look that *papio* has never
  requested. `--limit-per-run`, `--collection`, the ownership check and the
  `unavailable` wait apply as usual.
- When you add more items than `--limit-per-run`, further runs take the rest,
  oldest first, five minutes apart.
- Items that were already in Zotero when you turned the option on wait for the
  timed run. So do items synced from another device with an older date added.
- Each job asks for automatic Zotero import, so the PDF is attached to the item
  even when `zotio.auto_import` is off. `zotio.auto_import_paused` still pauses
  it. Timed runs keep following `zotio.auto_import`.
- It does not move the timed run. The cadence stays the fallback for a change
  that *papio* missed.

`papio watch list` shows `on change` for such a watch and what started its last
run: `trigger: change`, `trigger: cadence`, or `trigger: manual` for
`papio watch run`. It also shows when *papio* waits for Zotero desktop, and why
the last change run failed. A failed change run is tried again and does not
count towards disabling the watch.

The option needs zotio 0.36.0 or later, with zotio's default desktop API. An
older zotio can miss a new item or its new PDF on Zotero 7 to 9, so *papio* does
not listen with it: `papio watch list` says so, and only the cadence runs. The
rest of the Zotero integration works with the older zotio as before.

The extension popup shows **Auto-fetch new Zotero items** when you have an
enabled Zotero backfill watch. It turns this option on or off for all of them.
It does not create a watch.

### See exception state inside Zotero

With `zotio.exception_tags = true` (requires zotio ≥ 0.13.0), the daemon
maintains two automatic tags on linked items in your personal library. These tags
show acquisition exceptions directly on the linked Zotero items:

- `papio:needs-action` — acquisition is parked on you (SSO login, terms
  consent, identity review). Open your browser; the extension shows the
  prompt.
- `papio:unavailable` — every OA and institutional route failed as of the last
  attempt. A saved search for this tag lists items that need another access route
  or manual follow-up. The tag clears itself if a later re-check succeeds or you
  attach a PDF manually.

These options tag nothing else: unless you chose tags with `--tag` or
`zotio.import_tags`, a clean acquisition's only trace is the attached PDF. Tags
converge with job state on the daemon's maintenance cadence;
`papio zotio tags reconcile` forces one pass. Both are automatic-type tags, so
Zotero's tag selector can hide the whole namespace, and you can assign colors as
you prefer.

*papio* never retypes or removes a same-name manual tag. Before uninstalling,
disable the feature, restart the daemon so it reloads that setting, then force
the cleanup pass:

```sh
# after setting zotio.exception_tags = false
papio daemon stop
papio zotio tags reconcile
```

The pass removes only automatic tags owned by papio.

### Mark retracted papers in Zotero

With `zotio.retraction_tags = true`, a Zotero item whose DOI exactly matches a
current retraction notice gets the automatic tag `papio:retracted`. Corrections
and expressions of concern are never tagged. Preview before you write:

```sh
papio zotio tags retractions            # preview only
papio zotio tags retractions --apply    # write the tag
```

The preview works while the option is off, so you can review the effect before
you enable it. To add tags, turn on the option and run `papio daemon stop` so
the daemon reloads the setting. With the option on, the daemon repeats the pass
when the notice set changes and at most once a day. Acknowledging the inbox
notice does not remove the tag. When a notice is withdrawn, or when you turn
the option off, run `papio daemon stop` before
`papio zotio tags retractions --apply`. With the option off, `--apply` only
removes the tag *papio* owns. A manual tag with the same name stays as it is.
Items outside the retraction check's scope get no notice and no tag; set
`retraction.scope = "library"` to cover your whole library.

### Triage failures

When acquisitions die, see where they cluster before digging into single jobs:

```sh
papio jobs failures --since 30d
```

Rows group by state, provider host, and terminal reason with a sample job id
for `papio jobs get`.

Incident rows show a keyed fingerprint plus bounded `safety_domain` and
registrable `host_family` labels for local diagnosis. The fingerprint omits raw
hosts and identifiers and is keyed per installation, so it resists stable
cross-install correlation; those bounded labels are intentionally visible in
local `jobs failures` and `jobs incidents` output.

### Show your library what it does not cover

`papio access-gaps` groups the papers you could not get for lack of access by
journal, ISSN and decade:

```sh
papio access-gaps
papio export gaps --refused-only -o gaps.csv
papio export gaps --refused-only -o gaps.ris
```

Two counts stay apart. `library refused` means *papio* asked your library's
route and it provided no full text. `library not asked` means no open copy was
found and no library route was tried (conservative mode, or no resolver
configured), so it says nothing about your library. Pass `--refused-only` for a
file you hand to a librarian. Temporary failures, identity problems, handoffs
the browser dropped without a reason, and jobs still waiting for you are not
counted. Each paper counts once per resolver profile, and leaves the report when
*papio* obtains it later, unless it came through document delivery.

The CSV has one row per journal and decade. RIS, BibTeX and CSL-JSON list the
papers, for example to batch interlibrary-loan requests. The files carry no
URLs, job ids or session data, but they do name papers you looked for and your
resolver profile's name: read a file before you share it. *papio* never sends it.

*papio* learns a journal from the Unpaywall and OpenAlex answers it already
fetches for a DOI. Papers that failed before you upgraded show as
`journal unknown` with their DOI prefix until *papio* resolves them again.

## 8. Resolve identity reviews deliberately

Expand the reason under a PDF in the inbox to compare **Requested** with
**Found**. For example, the PDF might print another DOI, match only some
title words, or yield little text even after OCR. The years come from the
front matter and may include dates other than publication. Open the PDF
before you accept it.

`papio actions list`, `papio actions show <action-id>` and `papio inbox`
show the same comparison. Look for `review_evidence` in their JSON output.
Older reviews may have no comparison.

A PDF can be well-formed yet still land in `needs_review` when *papio* isn't sure
it's the paper you asked for. `papio actions list --json` shows the open
`verify_identity` action with the path to the quarantined file
(`quarantine_path`), its digest (`quarantine_sha256`), and the action's
`revision`. Open that file and check it before deciding:

```sh
papio actions resolve <action-id> --accept --revision <revision> --sha256 <quarantine_sha256>
# or
papio actions resolve <action-id> --reject --revision <revision>
```

The revision and digest bind your verdict to the review you inspected. If the
action or its file changed after you listed it, nothing is applied and the
command exits nonzero; list it again and re-inspect the file.

`--accept` states that you opened the quarantined PDF and confirmed it is the
work you wanted. The daemon imports that same file — no second download — and
records the result as `user_confirmed`, not as an automatic match. If the
quarantined file has since been removed or altered, the candidate is fetched
again instead, and different bytes get a new identity check that can open a new
review. `--reject` records that it is not
the right work and cancels the review. Resolution
applies only to an open `verify_identity` action. It does not waive an
encrypted or active-content rejection, or a wrong-work rejection other than a
conflicting front-matter DOI. For that one case, `--accept` on the exact digest
you reviewed overrides the rejection and records `user_confirmed`.

## See your acquisition history and impact

The extension popup shows a compact **Your papio impact** summary — papers
acquired and your success rate — with a **View history** link that opens a
full-tab history page. Both figures are counted from your own job records:
*papio* reports what it did and does not estimate time saved, hours of
searching avoided, or any other figure it cannot measure.

The history page adds a 12-week chart of weekly acquisitions, your success
rate (acquired vs. failed), a breakdown by access route (open access /
institutional / licensed API / other), and how often an acquisition needed a
human handoff. Every figure is an aggregate computed locally from your own
job history — nothing is sent anywhere to produce it. Against an older
daemon that doesn't support the feature, the popup hides the summary and the
history page shows a muted "stats unavailable" note instead of an error.

Below the figures, **Couldn't get** lists the papers that *papio* could not
reach, newest first and 25 at a time, with the reason and the next steps from
[When papio could not get a paper](#when-papio-could-not-get-a-paper). A paper
that another job is getting, or already got, is not in the list. Choose **I
have the PDF** to give *papio* a file for that paper. It runs the same checks as
`papio jobs supply-pdf`, so a PDF of a different paper never becomes ready. The
browser saves a temporary copy under `papio/supplied/` in your download folder
for *papio* to read, and removes it after the check. Your original file does not
change. The list needs a matching daemon and extension.

### See who produced each paper

When *papio* accepts a new PDF, it records what it knows about who produced
the file. It counts interventions such as sign-in separately:

```sh
papio stats producers                 # the last 24 hours
papio stats producers --since 168h    # the last 7 days
papio stats producers --since 2026-09-01T00:00:00Z --until 2026-10-01T00:00:00Z
```

`--since` takes an RFC 3339 time, a Go duration such as `168h`, or a whole
number of days such as `7d`. `--until` takes an
RFC 3339 time and defaults to now. Add `--json` for the full breakdown, which
also counts who opened each handoff.

The first line splits papers with a record into **unattended** (no recorded
intervention), **sign-in only** (only an institutional sign-in), and
**intervened** (anything more). **No producer record** counts papers that reached `ready` without a
record: papers from before *papio* 0.22.0, and papers served from a copy
*papio* already had. The producers are:

| Producer | Meaning |
| --- | --- |
| `adapter` | A packaged adapter started the download through the browser's download API, or the extension downloaded a PDF that the page declared during a generic drive without an agent decision. |
| `agent` | The article agent chose the control that produced the download. |
| `viewer_capture` | The extension saved the one response of a signed PDF viewer, such as ScienceDirect's, in a tab that *papio* armed for the paper: Firefox kept a copy of the PDF, or Chrome's download rule saved it. The record names the adapter that matched the paper's page. It does not record who pressed **View PDF**. |
| `daemon_fetch` | *papio* chose the address: it fetched the file itself, or the browser fetched a public address that *papio* selected. |
| `manual` | A person supplied the file, for example from an open tab or with `papio jobs supply-pdf`. |
| `unknown` | The record does not identify who started the download. A paper that the removed macOS helper of *papio* 0.22 saved also counts here. |

The interventions it counts are `open` (someone other than the paced drive
opened the handoff), `sign_in`, `terms`, `challenge`, `review`, and
`manual_file`. A handoff that the paced drive opened is not an intervention.

For one paper, run `papio jobs get <job-id>`. On the `artifact.producer`
line, `producer=adapter basis=adapter_receipt` means *papio* matched the
accepted PDF to a download that a packaged adapter started. The line gives
the `adapter_id` and `adapter_version`. If you signed in first, the same
line can show `interventions=sign_in`.

A click alone does not give *papio* a download receipt. With
`producer=unknown basis=adapter_stopped`, the adapter ID tells you which
adapter stopped. It does not tell you who downloaded the file. An empty
intervention list does not prove that nobody helped.

The extension and daemon must both support adapter receipts to report them.
Older versions can report `unknown` for those downloads. The same limit
applies to `viewer_capture` if either version lacks support for viewer records.

## Why a batch parks

A batch report labels `awaiting_human` work with one of these reasons:

| Reason | Meaning | Next action |
| --- | --- | --- |
| `institutional` | No direct candidate completed; an institutional OpenURL handoff is waiting. **Sign in to your institution first**, then open the handoff. | Open the queue, sign in through ordinary Chrome if needed, and complete the allowed provider flow. If the provider reports a stale session, re-run `papio actions open` for a fresh link. |
| `oa_browser` | The work is **open access — no login needed**; its URL just refuses non-browser downloads. | Use the offered browser handoff; the browser may download through its existing cookie jar or present a page for you. |
| `terms` | The extension observed terms acceptance is required. | Without recorded auto-accept consent, read and decide on the publisher's terms yourself; *papio* does not accept them for you. With explicit persistent consent and a supported accept rule, *papio* can accept them on your behalf. |

`needs_review` is separate from these browser states: it is an identity decision
on a quarantined file. `openurl_available` is an advisory action in
conservative mode; it records that institutional access exists but was not
opened automatically.

Work with **no fetchable identifier never parks for a sign-in at all**. If no
DOI, PMID, or arXiv id can be confirmed — the usual case for books, chapters,
reports, and theses — the job settles `unavailable` with the reason
`no_identifier` instead of opening an institutional handoff. A library login
or retrying the same identifier-less request cannot make it fetchable, so
*papio* says so rather than spending your sign-in on it. Find a DOI and
re-submit a manual request with `papio acquire --doi <doi>`; for a Zotero item,
apply `zotio --yes items enrich --missing-doi` and re-run
`papio acquire --from-zotio`. An ISBN alone is carried into the institutional
link so a monograph is described as a book; it is not a fetchable identifier,
and the only source that reads it is the open-book lookup described next.

A DOI that **does not exist** is treated the same way. Before opening an
institutional handoff for a work whose only identifier is a DOI, *papio* asks
the DOI system whether that handle is registered at all. Metadata sources
cannot answer this — Crossref, OpenAlex, EuropePMC and Unpaywall all report "no
record" and "no open copy" as the same empty result — so a mistyped DOI used to
reach the link resolver, match nothing, and drop you on a "DOI NOT FOUND" page
with a handoff that could never be completed. An unregistered DOI now settles
`unavailable` with the reason `doi_not_registered`; correct the DOI and
re-submit. If the registry itself is unreachable the handoff is offered as
before, because an outage must not terminate fetchable work.

### Book chapters

Request a chapter by its own DOI, not the book's DOI or ISBN. The chapter
DOI need not contain an ISBN. Before a library handoff, *papio* checks the
Crossref record for the DOI (`crossref_metadata`). For a chapter, the library
link asks for a part of a book. It includes the chapter title, the book title
and the book's ISBN when available. A whole-book request asks for the book
instead. LibKey and publisher links keep the exact DOI you requested.

In delegated mode, *papio* can try a chapter at SpringerLink, Cambridge Core,
Taylor & Francis eBooks or Oxford Academic before it tries your library.
The extension checks that the PDF link names the chapter. A preview, a loan
offer or a link to the full book does not qualify.

Chapter PDFs often print two DOIs, the chapter's and the book's. *papio* accepts
that pair when Crossref lists the work as a chapter, the chapter's own DOI is on
the page and the chapter title is printed on the first page. If the page prints
only the book's DOI, or the DOI of another chapter, the file waits in
`needs_review`. A file of more than 100 pages also waits there, because it may
be the whole book. The book DOI can come from a Crossref `is-part-of` link
or from a book DOI that matches the chapter's ISBN. It never replaces the
chapter DOI.

### ISBN-only requests

`papio acquire --isbn <isbn>` (with no DOI, PMID, arXiv or OpenAlex id) asks
the `open_books` source for an open-access copy. It searches the DSpace 7
repositories in `[open_books] dspace_servers` (the World Health Organization's
IRIS by default) and, when `open_books.oapen = true`, the OAPEN Library. It makes no request at all for a work
that also has another identifier, because an ISBN names a whole edition and a
book chapter must be fetched as the chapter.

A repository record becomes a candidate only when all of these hold:

- the record's own ISBN field lists the ISBN you asked for (a search also
  returns documents that merely mention the number, and *papio* discards them);
- the record carries an open licence statement, or the repository is open
  access by definition (OAPEN);
- the record holds exactly one PDF in its ORIGINAL bundle. A record with several
  PDFs, or with none, is refused rather than guessed at.

Most ISBNs are commercial books with no open copy anywhere, and for those the
lookup finds nothing: the job ends as described above. When a copy is found,
*papio* still checks the file. You gave no title to compare, so the
repository's title is used. The file is accepted without review only when its
front matter prints the ISBN and also prints the complete title, every word
including short words and numbers, as its own lines (not inside a sentence and
not under a "references" or "see also" heading). A file that does not is
parked for review (`needs_review`), never accepted on the repository's word
alone, so a different edition of the same title is parked.
A title or authors you supplied are never replaced: a title you gave is
the title the file must carry, and authors you gave keep the normal review rules
in force.

## Forget acquisition history

Run `papio jobs forget JOB_ID --confirm` to cancel an active job and clear its acquisition history and private temporary files. The inbox also offers **Remove** for wrong-paper reviews. The job ID remains to prevent duplicate submissions. Published PDFs, exported copies, library attachments, batch manifests and watch entries stay in place. Set `retention.history_days` to clean up old history automatically.
