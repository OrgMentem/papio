# Privacy policy

_Last updated: 2026-12-27_

*papio* runs on your computer. It has no hosted service, user account, telemetry, or
analytics. This policy covers the *papio* application (daemon and CLI) and the
**_papio_ browser extension**.

## Summary

*papio* does not collect your data or send it to OrgMentem.

The extension communicates with the local *papio* application through the browser's
native-messaging interface. It does not contact OrgMentem or any other external
service on its own, except when it asks a provider page to turn a link into a PDF
URL.

The local application does contact third-party scholarly services to find papers.
These requests include the identifier you ask *papio* to resolve, such as a DOI,
PMID, PMCID, arXiv ID, or title. Some services also receive your configured email address
or API credentials. The table below lists every destination and the data it receives.

If you configure the optional agent acquisition backend, the daemon also sends
an observation of the publisher page to that backend (TypeSafe, an
OpenAI-compatible endpoint, or a local command), as described below.

**Acquisition history.** `papio jobs forget` and `retention.history_days` clear
job history and private temporary files. They do not erase published PDFs,
library attachments, import receipts, watch entries, batch manifests or previous
snapshots. SQLite can retain deleted data in unused pages until it reuses them.

## Requests to third-party services

Every destination below is contacted directly by the daemon on your computer. Most
requests carry the identifier being looked up; the retraction-check fetch downloads a shared dataset instead and carries no library identifiers. The “Data sent besides the lookup”
column lists anything else sent.

| Service | Data sent besides the lookup | Used for | Default |
| --- | --- | --- | --- |
| The configured agent backend: `api.typesafe.ai`, the `[agent] base_url` endpoint, or the local `[agent] command` | your key for that backend (none for a command); for each decision, the work's DOI and title, the page's host, path and title, up to 120 lines of visible page text, control labels and states with link host and path, and the attempt's action history (a v1-protocol request carries only the DOI, title, and control labels, roles and states). Never query strings, fragments, cookies, password or card fields, or PDF bytes. A typed value (institution name, DOI or title) is sent only where the page shows it back as text | Optional agent acquisition decisions | Off — requires explicit `papio config agent set` enrollment or `PAPIO_TYPESAFE_API_KEY` in the daemon environment |
| `api.unpaywall.org` | your `email` (required by their terms) | Resolving a DOI | **On** |
| `api.crossref.org` | your `email`, if set | Adding metadata to a title-only request; checking a DOI's version relations and work type when other candidates run out; checking likely book and chapter DOIs even when a source offers a file | **On** |
| `api.labs.crossref.org` | your `email`, if configured | Daily retraction checks for papers *papio* acquired (and your wider library when `retraction.scope = "library"`) | **On** |
| `www.ebi.ac.uk` (Europe PMC) | — | Resolving a DOI, PMID, PMCID, or title | **On** |
| `europepmc.org` | — | Downloading the PDF of an open-access article you requested by PMCID | **On** |
| `export.arxiv.org` | — | Resolving an arXiv ID or DOI, and `papio search` when configured | **On** |
| `public-api.thirdiron.com` (LibKey) | Third Iron key in the authorization header; library ID for article requests | Looking up a DOI or PMID in `api` mode, even in conservative mode. Setup can request the Library List. Diagnostics check that list or a fixed public DOI (`10.1038/nature12373`). | Off unless you configure LibKey API access or request discovery with a partner key |
| `libkey.io` | Library ID | Checking a link with a fixed public identifier, without cookies or following redirects | Only for `link` mode diagnostics |
| `doi.org` | your `email`, in the User-Agent | Confirming that a DOI exists before an institutional handoff | **On** |
| Your institution's configured delivery API (`document_delivery.base_url` — ILLiad in v1) | your `api_key`, `patron_ref`, and the request's bibliographic identifiers | Submitting or polling one of your document-delivery requests | Off — requires configuration |
| `api.openalex.org` | your `email`, your API key, if set | `papio search` and watches (the default discovery backend) | **On** |
| `api.openalex.org` | your `email`, your API key, if set | Resolving | **On** (disable with `[sources.openalex] enabled = false`) |
| `api.core.ac.uk` | your API key | Resolving | Off |
| `api.crossref.org` (TDM) | your subscriber token | Resolving | Off |
| `api.semanticscholar.org` | your API key, if set | Resolving a DOI, arXiv ID, or PMID, and `papio search` when configured | **On** |
| `eutils.ncbi.nlm.nih.gov` (PubMed) | your `email` and your NCBI API key, if set | `papio search` and watches when configured | **Off**; adding `pubmed` to `discovery.sources` enables it |
| `api.openaire.eu` | your personal access token, or the access token exchanged from your client credentials, if set | Resolving | **On** |
| `aai.openaire.eu` | your OpenAIRE `client_id` and `client_secret` (HTTP Basic), sent only to this token endpoint | Exchanging them for a short-lived access token that `api.openaire.eu` then receives | Off — active only when an `openaire_client` credential (`papio config credentials set sources.openaire`) is configured |
| `iris.who.int`, and any host you list in `open_books.dspace_servers` | the ISBN; your `email`, in the User-Agent | Resolving a request whose only identifier is an ISBN | **On** (`iris.who.int` only) |
| `library.oapen.org` | the ISBN; your `email`, in the User-Agent | Resolving a request whose only identifier is an ISBN | **Off**; `open_books.oapen = true` enables it |
| Publisher and repository hosts | — | Downloading the PDF | **On** |
| `api.github.com` | **nothing** | Once a day, checking for a new *papio* or zotio release | **On** if you ran `papio init` (it enables `updates.check` unless you decline or pass `--check-updates=false`); the config key itself defaults to `false`. `updates.check = false` disables it |
| `raw.githubusercontent.com` | **nothing** | Once a day, fetching the signed adapter control file that can suspend a broken browser adapter | Follows `updates.check`, and only in a build that embeds the *papio* control key. `updates.check = false` disables it |
| Your webhook URL | Notification message and event details. Opt-in `webhook_events` also sends job IDs and state changes or campaign and batch IDs and counts. | Notification delivery and any individual events you select | Off |

### Important details

**Email address.** The `email` setting is sent to services that require or accept
it. Unpaywall and OpenAlex require an email address. Crossref metadata, Retraction Watch, DOI lookup, and PubMed search use it
when configured. The open_books repositories receive it in the `User-Agent` (IRIS on by default; OAPEN when `open_books.oapen` is on). Leaving it empty prevents Unpaywall and OpenAlex lookups.

**Follow watches.** A watch that follows an author or a venue sends that ORCID iD, ISSN or OpenAlex ID to OpenAlex. A watch created with `--cites-library` or `--cites-collection` sends the DOIs of the papers in that collection (at most 500) to OpenAlex to find their OpenAlex IDs. The daemon reuses successful lookups until it restarts or clears its cache. No other watch sends your library's DOIs.

**Retraction checks.** Retraction checks download the Retraction Watch dataset and match the DOIs of papers *papio* acquired (or, with `retraction.scope = "library"`, your wider library) locally on your machine; the request carries no library DOIs, only your configured `email` as a `mailto` parameter when one is set. Disable them with
`[sources.retraction_watch] enabled = false`. With `zotio.retraction_tags = true`, a verified retraction is also written into your own Zotero library as the `papio:retracted` tag; that step looks up each retracted DOI through your local zotio and sends nothing to a third party.

**Update checks.** The `updates.check` key defaults to `false`, but `papio init` enables it unless you decline the prompt or pass `--check-updates=false`. When enabled, update checks make an unauthenticated request to the public
GitHub releases page. GitHub receives your IP address, as it would for any web
request, but *papio* does not send your identifiers or usage information. Disable
the check with `updates.check = false`.

**Adapter control.** With the update check on, the daemon also fetches one small
signed file from `raw.githubusercontent.com` once a day (change the address with
`updates.control_url`). The request is an anonymous `GET`, like the release check:
the host receives your IP address and nothing else, and *papio* sends no identifier,
count, or usage information. The file can only name packaged adapter revisions and
safety domains to *suspend*; it carries no host, selector, path, or URL for the
browser to act on. The daemon accepts it only when an Ed25519 signature verifies
against the *papio* control key built into the binary, and it never accepts an older
file than the one it holds. A suspended adapter stops downloading by itself and the
paper waits for you in the inbox; `papio doctor` names the suspension. A missing file
(HTTP 404) means nothing is published. The browser extension makes no request of its
own and keeps only the last accepted sequence number and a digest in its local
storage.

**Document delivery.** Document delivery is disabled unless you configure it. When
enabled, *papio* contacts only the institution's configured delivery service and
sends the credentials and bibliographic details required by that service. It never
uses a shared or *papio*-operated delivery service. See the
[configuration reference](reference/config-reference.md#browserdocument_delivery)
for the full field list.

## Browser extension

- **No OrgMentem data collection.** The extension has no backend and does not send data to OrgMentem. It communicates with the local native-messaging host `com.orgmentem.papio`.
- **No browser credentials leave the page.** You enter institutional credentials and complete MFA or CAPTCHA in your browser. The extension never reads a password field, a cookie, or your browsing history, and it never stores or transmits a username or a session token. To tell whether your library session is live, the check it runs inside the configured library page does read that page's own visible affordances and its `localStorage` and `sessionStorage` entries, including whether a session token found there has expired and whether it carries an identity claim. Every value is discarded in the page: only the resulting `signed in` / `signed out` / `unknown` classification comes back, and nothing else is stored or sent.
- **No background scraping, and scanning is explicit.** Page scanning runs only when you click it, reads only the top frame of that one tab, and runs entirely inside the page: identifier detection is local JavaScript, not a network request. Your explicit click is the consent for that one scan; no separate site approval exists. Selection acts only on the papers you choose, with a maximum of 200 canonical keys per durable cohort, submitted in bounded chunks. It does not crawl, harvest, or auto-submit pages.
- **Institution-session checks follow your local keep-warm mode.** The default **While papio has work** mode checks the configured library resolver only while institutional papers are active. **Always for current library** keeps that resolver warm even when no paper currently needs it. **Off** stops automatic resolver checks. When a paper is waiting for sign-in, a completed HTTPS navigation on that paper's declared publisher host can schedule a check of the configured library resolver. This publisher-triggered path reads no publisher page content. The publisher page cannot set the popup's signed-in or signed-out verdict; that comes only from the configured library page. If *papio*'s own resolver tab is still paused on an identity-provider page, the trigger leaves that page open and creates a muted background resolver tab for the check. The replacement surfaces only when the resolver itself says that sign-in is still required. A tracked *papio* tab returning from authentication can still provide the existing, same-origin release evidence for queued work, subject to current resolver access. Other hosts, queued-only work, missing institution bindings, and ambiguous institutions do not authorize this trigger. No new landing URL, page-derived publisher data, title, path, query, fragment, cookie, credential, or session token enters extension storage or a native message.
- **What a scan sends to the local application.** The scan itself sends nothing. When the selection workspace opens, the detected identifiers (each a `doi`, `pmid`, `arxiv`, `openalex`, or `pmcid` kind and value) plus a structural count of visible records go to the **local** *papio* application so it can mark which papers you already own and which are eligible. When you submit, only the canonical keys of the rows you selected are acquired, along with the page's bare lowercase HTTPS origin and the detector name. The short citation label shown beside each row — up to 240 characters of the nearest citation-shaped container's visible text — is display-only and stays in the browser; it is never sent. No page text, path, query, fragment, page title, or credential leaves the browser for a scan.
- **The host-page action acknowledgement is ephemeral and local.** When a popup action succeeds and transient acknowledgements are set to show for all requests, the extension briefly draws a small chip in the page you acted on. It carries one of four fixed short phrases and nothing else — no identifier, title, URL, provider name, or job id — is not interactive, sends nothing anywhere, stores nothing, and removes itself after three seconds. It reads no page content and installs no watcher or content script.
- **The loss toast prefers the page when all-sites access is active.** When *papio* loses a tab it opened for a paper, it can offer to reopen that route. With all-sites access granted, "Show the lost-tab message in the page you are reading" is on by default and draws the message into the page in front of you. Turn it off to use the small *papio* window instead. Revoking all-sites access turns the in-page route off, and re-granting access does not restore an explicit opt-out. Both routes show the same fixed sentence, one button, and *papio*'s own mark. They carry no identifier, title, URL, provider name, or job reference, disappear eight seconds after arriving, and commit nothing when they go. Neither appears while a *papio* surface holds focus.
- **The in-page loss message reads nothing.** The all-sites grant lets *papio* reach the current HTTPS page. The loss-toast setting selects the integrated route or the separate window. When *papio* draws the message, it adds one element and reads nothing from the page. No selector runs, no page text is collected, and nothing about the page is stored or sent. The message renders inside a shadow root, so the page's scripts and styles do not reach it. It removes itself before reporting your choice. It is never drawn into a page *papio* is driving, a non-HTTPS page, or a PDF. A withdrawn grant, blocked injection, or unsafe page always falls back to *papio*'s own window.
- **Focused-surface presence is minimal and local.** The feature-gated `surface_presence_v1` hint carries only an opaque per-instance id, the focused surface type (`popup` or `inbox`), a boolean focused value, and a timestamp. It goes to the local daemon only. It contains no URL, title, tab id, host, identifier, or page content.
- **A typed identifier goes to the local application only.** Text you enter in the popup or inbox box, or after the `papio` keyword in the address bar, goes to the local *papio* application, which reads it as an identifier and queues the paper. The extension sees only what you enter after the keyword, not your other address-bar input. An address-bar request and its result are held in the browser's session storage until the inbox shows them.
- **Page-bulk recovery is origin-bounded.** The browser-local restart-safe cohort record stores only a bare lowercase HTTPS origin, a bounded detector identifier, and canonical keys (plus the recovery bookkeeping needed to replay chunks). It stores no path, query, fragment, page title, or bearer value.
- **Ownership marks come from a local check, not the network.** A page-bulk row's `owned_with_pdf` / `owned_missing_pdf` / `ownership_unknown` marks can come from your Zotero library through zotio, which the local application invokes as a local subprocess in local-only mode: the lookup answers from zotio's existing on-disk library mirror, and no network request is made for this check — in particular, papio never triggers a Zotero-account sync from a workspace scan. The mirror refreshes only through your own zotio activity (for example, when a paper is filed after acquisition), so a stale or failed check reports `ownership_unknown` honestly rather than a false "not owned."
- **Normal browser session.** The extension uses browser extension APIs and native messaging. It does not use WebDriver, CDP, or other browser-automation frameworks.

## Local storage

**Browser storage.** The extension stores its settings and temporary job and tab
state in browser storage. This data stays in the browser so the extension can
survive service-worker suspension and reconnect to the local application.
For an active institutional job, browser storage can also retain the configured
library resolver as one bare HTTPS origin. A pending session-recheck reason can
survive service-worker suspension beside it. Neither value contains the
publisher landing, an identity-provider address, a path, query, fragment,
title, cookie, credential, or permission pattern.

The dedicated `page_bulk_cohort_recovery_v1` browser-local record is limited to
restart-safe replay data: a bare lowercase HTTPS origin, a detector identifier,
and the ordered canonical keys, together with opaque cohort/chunk bookkeeping
and timestamps. It never stores a path, query, fragment, page title, or bearer
value.

**Browser storage for page scanning.** Page scanning requires an explicit click for each scan. The browser stores only the restart-safe page-bulk cohort record described above, with no path, query, fragment, page title, or bearer value.

**Application storage.** The local application stores papers, metadata, and job
records in its data directory. Validated PDFs live in `artifacts/`. Downloaded
candidates awaiting validation live in `quarantine/`. Papers go only to your own
Zotero library if you enable that integration. Notification routing also keeps
the `notification_intents` ledger in `papio.db`; its payloads are durable and
may retain identifiers such as a retraction finding's DOI indefinitely. For a
single-finding integrity notice, the DOI may also appear in the macOS
Notification Center notification text, subject to your operating system's
notification and lock-screen settings.

**Diagnostic captures.** Diagnostic captures are sanitized HTML from pages you
choose to capture. They are stored in `<data_dir>/captures/<host>/` and may still
contain article text, account labels, or other page content. Sanitization removes
scripts, query strings, form values, token-shaped values, email addresses, and
IPv4 and IPv6 addresses; some provider error pages print your IP address. A
capture whose sidecar records `sanitizer_version` `1` predates the address rule
and may still contain your IP address. Captures are retained
for 14 days and up to 10 per host by default; both limits are configurable in
`[captures]`. Run `papio adapter captures purge --all` to remove every capture, or
`papio adapter captures purge --host <host>` to remove captures for one host.

**LibKey.** The extension never receives the Third Iron API key. Setup can
write a key to the private config file. Use `papio config credentials migrate`
to move it to your credential store. *papio* can reuse the library directory
and successful diagnostic checks in the data directory for 24 hours. It keeps
article lookup results in memory for up to 24 hours. Job history and integrity
notices can outlast that cache.

**Bug reports.** The data directory may also contain `papio.db` (request history,
titles, identifiers, and notification-intent payloads), `native-host.log`
(browser-session diagnostics, including URLs), a legacy `adoptions/` directory
on installs that predate the browser-download adoption root, and the
`update-cache*.json` and `retraction-cache.json` files. Browser-downloaded
files awaiting adoption now live in the adoption root itself
(`<your download folder>/papio` by default). *papio* does not upload any of
these. Review and minimize them before sharing a bug report; they describe
what you have been reading.

**Profile snapshots.** `papio snapshot create` writes a file that you choose. It
holds the database, your validated PDFs, campaign and batch manifests, and the
config, including the email address and any patron reference in it. It never
holds an API key, a token or a webhook URL; credential references stay, and
they contain no secret. Page captures and logs, files that wait for validation
or review, and command lines in the config are left out unless you ask for them.
The file is not encrypted, and *papio* does not upload it. See
[Back up or move a profile](guide/backup-and-move.md).

**Adapter evidence.** Reaching a provider with no adapter can create a sanitized
diagnostic capture, but *papio* never uploads it, opens a public issue, or sends
telemetry. Review and minimize a capture before sharing it yourself. Sanitized HTML
can still contain article text, account labels, or other page content.

**Acquisition history and impact figures.** The extension's figures — papers
acquired, success rate, weekly acquisition trend, access-route breakdown, and
human-handoff rate — are calculated locally from job records. They are displayed
only to you and are never transmitted anywhere.

**Access-gap report.** `papio access-gaps` and `papio export gaps` list the
journals and papers your access did not cover, from local job records. The
journal title and ISSN come from the Unpaywall and OpenAlex answers *papio*
already requests for a DOI. An export is written only to the file or terminal you
choose and is never transmitted.

## Agent acquisition

Choosing an agent backend with `papio config agent set`, or supplying
`PAPIO_TYPESAFE_API_KEY` to the daemon, enables model decisions for eligible
delegated acquisitions. For each decision, the daemon sends the configured
backend (TypeSafe, the OpenAI-compatible endpoint at `base_url`, or the local
`command` on its standard input) one observation of the page. It contains:

- the work's DOI and title;
- the page's host, path and title, and its content type (an HTTP status
  field is also present, but the extension always sends `0`, meaning unknown);
- up to 120 lines of visible page text, each at most 240 characters;
- up to 120 controls: their labels, roles and states, the option labels of a
  list, and a link's host and path;
- up to 12 history lines that describe the attempt's earlier actions.

An extension that falls back to the older v1 agent protocol sends less: the
work's DOI and title and its controls' labels, roles and enabled states, with
no page host, path or title, no page text, and no history.

The observation never contains query strings, URL fragments, cookies or
browser storage, password or card fields, content inside a challenge frame, or
PDF bytes. To fill in a field, the model names only the source of the value
(the institution name, the work's DOI or its title) and *papio* types the text.
A page that shows that value back, such as an institution's name in its search
results, shows it as page text, and that text is sent. A key-bearing backend
also receives your key for it. The `command` backend receives no key and none
of *papio*'s credential variables, but it inherits your other environment
variables. Page text and labels are page-derived; *papio* does not detect every
possible personal text in them.

Saved integration credentials use macOS Keychain, Windows Credential Manager
or Linux Secret Service. Config stores typed references; it does not receive
resolved secrets. References survive config moves but do not sync secrets to
another machine. Each profile explicitly chooses its records, and agent
setup enrolls only that profile. Webhook records include the complete endpoint
URL because its path or query can contain a token.

An explicit environment reference supports headless use. Selected variables are
removed before child processes start. The older `PAPIO_TYPESAFE_API_KEY` override
still works until the profile has an explicit agent reference; an empty legacy
value disables the backend. `papio config agent remove` detaches enrollment;
remove any legacy environment override and restart the daemon to disable it.
Detaching does not delete a shared OS record. Deletion is a separate explicit
credential command.

Legacy TOML secrets remain supported until you run
`papio config credentials migrate`. Migration verifies new records before
replacing config, refuses observed concurrent edits, leaves old TypeSafe records
intact and saves the previous config to `config.toml.bak` (mode 0600). That file
can still hold the literal secrets, so delete it after you check the result.
Credential status reports local availability without printing values; it does not
claim the provider has authenticated them. Browser passwords, cookies and SSO
remain browser-owned; Zotero credentials remain zotio-owned.

The daemon retains request/permit IDs, observation revisions, outcomes and usage
counts locally. It does not retain the observation or raw response in those
receipts. Existing diagnostic captures remain separate and local. No repair trace
or analytics is sent to OrgMentem. The `command` backend runs a program you
choose on this computer and needs no cloud credential.

For Firefox agent downloads, the extension sends the local daemon the exact
browser download path, size, start time and download ID. The path stays local
and is not retained in the job's event receipts or sent to the model. The daemon
copies only a new file from its configured download directory and keeps the
browser's original file. A restart before publication can leave an incomplete
attempt; *papio* does not repeat the click to recover it.

## Permissions

Each browser permission is used to perform a requested download, read a page
needed for that job, run an explicit one-shot scan of the current tab, check a
configured library session while a paper is waiting for sign-in, or report a
result to the local application. For example, `nativeMessaging` reaches the
local daemon, `downloads` saves the requested PDF, `activeTab` permits the
top-frame scan only after you click it, `contextMenus` adds the right-click items
that acquire a linked or selected paper, and host permissions allow the
extension to read the relevant library and publisher pages. On Firefox only,
`webRequest`, `webRequestBlocking` and `webRequestFilterResponse` let the
extension keep a copy of a publisher's one-time PDF response in a tab *papio*
opened for a paper, and save it to your download folder; the bytes do not leave
your computer. When you choose a right-click item, the extension reads the DOI, arXiv ID, PMID or PMCID
from that link or selection and sends only the identifier to the local daemon.
The selected text itself is not sent or stored. The keyboard shortcut reads the
current page's paper metadata once, as the popup does, and sends the identifier
and the paper's title. A daemon too old to take an identifier alone also gets the
page's bare origin. A failure that the page cannot show is held, with that
identifier, in the browser's session storage until the popup or inbox shows it. The `cookies` permission lets *papio* recover from a stale
sign-in request. Before retrying, it can remove session cookies for the exact
identity-provider host in the sign-in tab's cookie store. It does this at most
once per sign-in, and only with host access. It keeps persistent cookies and
leaves cookies alone on other errors. It does not log or send cookie values.
The extension store listing explains each permission in detail.

## Third parties

*papio* does not sell your data or share it for advertising, credit decisions, or
unrelated purposes.

The third-party scholarly services in the table receive the data listed there
because they are needed to find or download the paper you requested. During browser
handoff, your browser contacts your institution and the publisher. A LibKey
link sends Third Iron your library ID and the paper's identifier. OpenAthens
receives your organisation domain and DOI link if you use its redirector.
With EZproxy, your library proxy receives the DOI link and can see requests
for publisher pages and files that pass through it.

## Changes

If this policy changes, the “Last updated” date above will change. The current
version will always be available at this URL.

## Contact

Questions about privacy: open an issue at
[github.com/OrgMentem/papio](https://github.com/OrgMentem/papio/issues).
