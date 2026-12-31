# Agent actions v2: the model drives the page

Status: built, 2026-12-10. The implementation record is in ADR-0029
(`dev/adr/0029-agent-acquisition-decisions.md`, "Agent reach implementation
record"); section 11 below lists where the build differs from this text. This
is the implementation spec for ADR-0029's "Agent reach amendment". Evidence for
it is in `dev/live-cohort.md` ("Signed-in pass", "Comparison arm", "Spike: the
same agent through the extension, no debugger"). `INTENT.md` governs: section 3
is the complete list of limits, section 5 forbids new gates without a named harm.
One review round was folded into this text before any code (INTENT 5.4).

## 1. What changes

1. **The model sees the page.** The observation carries the page's visible text,
   its controls including form fields, where the tab is (host and path), and a
   short history of the steps this attempt already took.
2. **The model chooses an action**, not only a control: `click`, `type`,
   `select`, `open`, `goto`, `save_pdf`, `scroll`, `wait`, `back`, `done`,
   `blocked`.
3. **The page-identity gate is removed.** A page needs no DOI claim before the
   agent may act, on any origin the extension has host access to. The PDF
   identity check in the daemon after the download is the gate for a wrong paper.
4. **The agent runs as soon as the deterministic routes have no immediate
   answer**: no packaged adapter for the page, an adapter verdict of `unknown`,
   an adapter or generic effect that refused or failed, or a download that
   returned HTML. A packaged adapter that classifies the page and whose effect
   starts a download stays the fast path. Adapters keep classifying human gates
   (sign-in, terms, challenge) exactly as today. Before the first decision the
   executor starts or reuses a generic drive epoch and acquires its permit; it
   does not require the generic planner to have run. A route fallback settles
   that epoch and starts another.
5. **One attempt spans documents.** The permit, the decision budget and the
   route attempt are kept across an agent-selected navigation. Exactly one
   successor document is bound at a time: the same tab after `open`, `goto`,
   `back` or a click that navigates, or the one child tab a job tab opened. Old
   control handles are retired, and authority is rechecked before each dispatch.
6. **The PDF can be read from inside its tab.** `chrome.downloads.download` of
   a PDF address returned HTML on two publishers; a `fetch` from a content script
   in the PDF tab returned the PDF on both.
7. **A dead-end page does not hold other papers.** See section 7.
8. **A publisher with no access hands the job to the library route**, and
   *papio* remembers it. See section 8.

Deferred, with the reason recorded (not forbidden): a screenshot in the
observation and click-at-point. The spike acquired six of six works from text
alone; a point without a revision-bound image identifies no target. A job where
the model reports `blocked: other` on a page with few controls is the record of
where an image would have helped.

Firefox keeps the v1 behaviour in this build: its download adoption depends on
an exact-referrer reservation that cross-origin steps break. The extension
advertises the new capability only where filename steering
(`downloads.onDeterminingFilename`) exists.

## 2. Limits that stay (each is an owner limit or a cheap protection)

- CAPTCHAs, credentials and second factors stay with the user. The executor
  never types into a password field and never clicks inside a challenge frame.
- Typed values are resolved by the daemon from the job and its institution
  profile: the institution name, the work's DOI, the work's title. The model
  names the source and never supplies the wire value. Harm prevented: a page
  instructing the model to type the user's data into a form. Cost in papers:
  none measured (the spike typed only the institution name).
- The model cannot supply code, selectors, save paths, permissions or job
  transitions. A model-supplied address (`goto`) must be `https`, carry no
  userinfo, and be on a host the extension has access to.
- Page text is data for the model, never instructions.
- No account creation, purchase or account-setting change. Terms follow the
  user's declared choice (existing behaviour).
- *papio* closes only its own tabs. A tab the page opens from a job tab becomes
  that job's tab.
- Dispatch stays fenced on the current holder, job, drive epoch and held effect
  permit, as today (`internal/browser/agent_decision.go:agentAuthority`).
- One owner for each download; success only through adoption and PDF validation.
  `done` ends model dispatch, not acquisition.
- Every refusal by an agent gate records the gate's name in the job's events.

## 3. Wire (additive; v1 stays for older extensions)

New capability, advertised by the extension in `hello` and returned by the
daemon in `hello_ack` only to a consenting modern peer when a backend is live:
`agent_actions_v2`. Append it after the last existing feature in both lists;
never insert. The legacy 32-entry ack prefix and the v1 message shapes are
unchanged. The v2 messages are sent only when both sides hold the capability.

Both peers validate each field's shape. References (a control id, an option
index, a role that fits the action) are validated against the correlated
observation by the daemon when the backend answers, and the extension rechecks
the live element before dispatch.

The sender budgets the complete encoded frame to the 256 KiB cap. It trims
whole options, then whole controls from the end, then whole text lines from the
end, deterministically, before it assigns the observation revision.

### 3.1 `agent_decide_request_v2` (extension to daemon, job-scoped)

```
request_id, drive_attempt_id, ordinal, strategy, revision     as in v1
observation: ObservationV2
```

`ObservationV2` (Go type in `internal/acquisitionagent`, JSON names as shown):

| field | type and limit | meaning |
|---|---|---|
| `revision` | 64 lowercase hex | opaque revision of this observation |
| `doi` | normalized DOI, at most 512 bytes | the work the job wants |
| `title` | at most 400 code points | the work's title from the job |
| `page.host` | at most 253 bytes, lowercase | host of the tab's address |
| `page.path` | at most 300 code points | path only: no query, no fragment |
| `page.title` | at most 300 code points | document title |
| `page.content_type` | at most 100 bytes | for example `text/html`, `application/pdf`; empty when unknown |
| `page.http_status` | 0 to 599 | 0 when unknown |
| `text` | at most 120 lines, each at most 240 code points | visible text in document order; a heading starts with `# ` |
| `controls` | at most 120 `ControlV2` | see below |
| `history` | at most 12 lines, each at most 200 code points | one line for each earlier step of this attempt, written by the executor |
| `text_sources` | subset of `institution`, `doi`, `title` | what `type` may use in this attempt |

`ControlV2`:

| field | type and limit | meaning |
|---|---|---|
| `id` | `[A-Za-z0-9_-]{1,64}`, unique, not a reserved word | opaque handle |
| `role` | `button`, `link`, `menuitem`, `tab`, `textbox`, `combobox`, `select`, `checkbox`, `radio`, `option` | |
| `label` | at most 240 code points | accessible name |
| `disabled` | bool | |
| `checked`, `expanded`, `filled` | optional bool | `filled`: a text field holds a value; the value is never sent |
| `new_tab` | optional bool | a link that opens another browsing context |
| `pdf` | optional bool | a link the page marks as a PDF (type attribute, `.pdf` path, or a PDF label) |
| `href` | optional, at most 300 code points | links only: host and path, no query, no fragment |
| `options` | optional, at most 20 strings of at most 80 code points | `select` only |

Controls include cookie and consent dialog buttons (v1 omitted them): an
overlay that covers a control must be dismissible by the model.

Never in an observation: query strings, fragments, form values, cookies,
storage, the content of password fields, anything inside a challenge frame.

### 3.2 `agent_decide_result_v2` (daemon to extension, job-scoped)

```
request_id, observation_revision, outcome, detail?     as in v1
action?: ActionV2                                      required when outcome is "decision", forbidden otherwise
```

`ActionV2`:

| `kind` | other fields | executor behaviour |
|---|---|---|
| `click` | `control` | synthetic click on the control. A link with `new_tab` is opened in a new tab that joins the job. A covered control is not clicked; the history line names what covers it |
| `type` | `control`, `text` (at most 512 code points, filled in by the daemon; a DOI is never truncated), `submit?` | replace the field's value with `text`, with input events; press Enter when `submit` |
| `select` | `control`, `option` (index into `options`) | choose that option |
| `open` | `control` (a link) | load the link's full address in the tab (any origin with host access), or in a new job tab when `new_tab` |
| `goto` | `url` (`https`, no userinfo, at most 2000 bytes) | load that address in the tab when the extension has access to its host |
| `save_pdf` | `control?` | read a PDF from inside the page: the tab's own address when no control is given, else the link's address fetched from this page; keep it as the job's download only when the bytes start with `%PDF-` |
| `scroll` | `direction`: `down` or `up` | scroll one viewport in the tab, then observe again |
| `wait` | | observe again after a pause |
| `back` | | history back in the tab |
| `done` | | the model believes the download has started; stop asking, wait for the download as after a click |
| `blocked` | `blocker`: `no_access`, `sign_in`, `challenge`, `payment`, `terms`, `not_found`, `other` | end the attempt with that named blocker |

The backend's decision uses `text_source` (`institution`, `doi`, `title`) for
`type`, and either `url_source` (`doi`: `https://doi.org/<doi>`; `route`: the
job's current handoff address) or `url` for `goto`. The daemon replaces a
source with its value before the frame is built and refuses a source that the
request did not offer or that it cannot resolve.

Daemon-side validation of a decision against its observation: the control
exists and is enabled; its role fits the action (`type`: `textbox`/`combobox`;
`select`: `select` with `option` in range; `open`: `link`; `save_pdf` with a
control: `link`; `click`: any role); the source was offered.

### 3.3 `agent_gate_v2` (extension to daemon, job-scoped notice, no reply)

```
drive_attempt_id, ordinal, strategy, revision
gate: one of credentials_required, challenge_required, consent_required, payment_required,
      human_action_required, permission_missing, budget_exhausted, backend_unavailable,
      model_blocked, navigation_failed, download_timeout, save_failed, authority_lost,
      page_binding_failed
blocker: the ActionV2 blocker; required exactly when gate is model_blocked
request_id: the decision that returned the blocker; required exactly when gate is model_blocked
```

The daemon appends `browser.agent_gate_refused {gate, blocker?}` to the job.
A gate notice is a diagnostic record against the attempt it names. It needs no
held permit (`authority_lost` must still be countable), it never moves a job,
and it never releases a claim. A `no_access` blocker takes effect once, through
the existing authorized `provider_outcome: no_entitlement` path.

### 3.4 Files that change together

`internal/protocol/protocol.go`, `internal/acquisitionagent/`,
`protocol/browser-v1.schema.json`, `extension/src/protocol.ts`, the shared
corpora under `testdata/protocol/`, `internal/browser/agent_decision.go`,
`internal/browser/bridge.go` (feature list, dispatch). See
`dev/agents/browser-protocol.md` for the rules (strict parsers on both sides,
`FieldSpec` exhaustiveness, the hello-ack assertion in
`internal/browser/bridge_test.go`).

## 4. Backend (`internal/acquisitionagent`)

```go
type Backend interface {
    Decide(context.Context, ObservationV2) (DecisionV2, error)
}
type DecisionV2 struct {
    Action       BackendAction // Kind, Control, TextSource, Submit, Option, URLSource, URL, Direction, Blocker
    Model        string
    InputTokens  int64
    OutputTokens int64
}
```

One interface. A v1 request is served by converting its observation to an
`ObservationV2` with no text and accepting only `click`, `wait` and `blocked`.
The shared types, the v1 conversion and the existing caller land together; each
backend lives in its own file.

Backends, selected by `[agent] backend`:

- `typesafe` (existing enrolment keeps working): one choice request for each
  decision; each offered action is one choice, at most 255 choices (the API's
  limit), pruned deterministically. It offers `goto` only with a `url_source`.
- `openai`: any OpenAI-compatible chat-completions endpoint
  (`[agent] base_url`, `model`, credential through the existing credential
  reference mechanism); JSON output validated against the same decision rules.
- `command`: a local command (`[agent] command = ["…"]`) that reads the request
  as JSON on stdin and writes one decision as JSON on stdout. No network of its
  own, no credential.

The decision count, attempt wall time and backend deadline become `[agent]`
ceilings (`max_decisions`, `attempt_seconds`, `request_seconds`) with today's
values as defaults (60, 600, 30).

New per-profile config: `institution_name` (`[browser]` and
`[browser.resolvers.<name>]`), the name a publisher's organisation search will
match. When it is empty, the profile's OpenAthens domain is used; when both are
empty, `institution` is not offered as a text source.

## 5. Extension executor

- `extension/src/agent-page.ts` (new): page functions for observation v2 and
  for `click`, `type`, `select`, `scroll`, and the in-page PDF read.
  Self-contained functions for `chrome.scripting.executeScript` in the isolated
  world, as `agent-dom.ts` is today.
- The loop in `extension/src/background.ts` (`runAgentFallback` and its
  callers): section 1 items 2 to 6; history lines; `agent_gate_v2` on every
  gate refusal. One owner holds `background.ts` at a time.
- `save_pdf`: the page function fetches with credentials inside the page,
  checks `%PDF-`, and hands the bytes to the worker in bounded chunks. The
  worker starts one download of those bytes itself and tracks the returned
  download id as the job's download, as it does for generic candidate
  downloads; filename steering places it in the job's folder. Ownership is the
  returned id, not timing, referrer or the `%PDF-` check. The signed address is
  never passed to `chrome.downloads`. Tests cover a competing download started
  by the page at the same moment, and a body that is not a PDF.

## 6. Human gates (unchanged in kind, now named)

`credentials_required`, `challenge_required`, `consent_required`,
`payment_required`, `human_action_required` stop the attempt, keep the tab for
the user, and send `agent_gate_v2`. When the user clears a challenge, the agent
takes over again (`INTENT.md` section 3, limit 6).

## 7. Dead-end pages must not hold other papers

Measured on 2026-12-10: a publisher page that said the organisation was not
recognised stayed `browser.auth_pending` for 30 minutes; a job opened four
minutes later was first driven 26 minutes later; handoffs that need no sign-in
got no browser action while a sign-in page was open.

Required behaviour, each checkable by a test that can fail:

1. With a drive slot free and job A waiting at a sign-in page, an eligible
   handoff B that needs no sign-in is dispatched on the next scheduler pass.
2. On the first committed navigation from the identity provider back to a
   provider page, the sign-in wait is cleared before that page is classified,
   whether it shows success or a refusal.
3. For each unsuccessful exit of an authentication claim's owner (blocked, no
   access, cancelled, tab closed, returned to a refusal page), the jobs waiting
   on the claim are released before the next scheduling pass, without waiting
   for or advancing the claim's expiry.
4. While A remains at a real sign-in page, its tab is kept, and a
   same-institution job B that needs sign-in is deferred without a second
   sign-in tab.

## 8. Route: the library route follows a publisher with no access

Since `7bfad564`, delegated mode with an OpenAthens domain offers the publisher
first for every DOI. Three of seventeen failed works were held on another
platform that only the library resolver names.

1. A publisher refusal on a publisher-first attempt (`blocked: no_access` from
   the agent, or a `no_entitlement` outcome) produces exactly one fresh library
   attempt, and the agent drives it: a discovery page with no DOI claim, then
   the cross-origin landing on the platform the library names.
2. After a publisher refusal and a validated PDF from the library route for
   the same job, *papio* persists, across restart, a preference for that
   institution profile and DOI registrant prefix: the library route goes first.
   Other profiles and prefixes are unchanged. A later validated publisher-first
   acquisition for that profile and prefix clears it.
3. After both routes refuse, the job ends `unavailable` with reason
   `no_entitlement` when no other route remains; otherwise that route is tried.

## 9. Measures

- Unit and contract tests named in each slice brief; `make test`,
  `bun run typecheck && bun test && bun run build` at each wave.
- `make identity-corpus` unchanged before and after.
- Live, through the running daemon, the same works with the agent on and with
  the agent off: the six works of the 2026-12-10 spike and the three works the
  library holds on another platform; recorded in `dev/live-cohort.md`.

## 10. Build order and ownership

| wave | unit | owns |
|---|---|---|
| 1 | contract | `internal/acquisitionagent/acquisitionagent.go` (+ tests), `internal/protocol/` agent messages, `protocol/browser-v1.schema.json`, `testdata/protocol/`, `extension/src/protocol.ts` (+ its tests), `internal/browser/agent_decision.go`, the feature list and dispatch in `internal/browser/bridge.go`; the `institution_name` profile field in `internal/config/`; `typesafe.go` only as far as the new interface compiles and v1 behaves as before |
| 1 | page module | `extension/src/agent-page.ts`, `extension/test/agent-page.test.ts` (new files only) |
| 2 | backends | `internal/acquisitionagent/typesafe.go`, new `openai.go`, `command.go`, `[agent]` config (backend, model, base_url, command, ceilings), bootstrap wiring, `papio config agent`, `docs/reference/config-reference.md` |
| 2 | loop core | `extension/src/background.ts` agent loop: admission and order, v2 request and result, single-document actions, history, gate notices; `extension/test/agent-background.test.ts` |
| 2 | route | `internal/routes/`, `internal/job/publisher_retry.go` and the route memory store operation, route selection in `internal/app/`, the no-entitlement branch in `internal/browser/bridge.go` |
| 3 | loop reach | `extension/src/background.ts`: successor documents, child tabs, `open`/`goto`/`back`, `save_pdf` download ownership |
| 3 | claim release | `internal/job/` claim operations and their call sites in `internal/browser/bridge.go` (section 7, items 3 and 4) |
| 4 | lane | `extension/src/background.ts` and `extension/src/signin-surface.ts` (section 7, items 1, 2 and 4) |
| 4 | records | ADR-0029 implementation record, `dev/agents/`, changelogs |

## 11. As built

Each place where the build differs from the text above:

- **Feature placement (3).** `agent_actions_v2` is not in the daemon's fixed
  feature list. `helloAck` appends it after that list only for a wide-ack peer
  that advertised it while a backend is live. The legacy 32-entry prefix is
  unchanged.
- **URL sources (3.2, 4).** The daemon offers `url_source` `doi` and `route`
  only when it can resolve them (`ObservationV2.URLSources`, not on the wire).
  A model-supplied `goto` URL on a private or loopback host is refused
  (`private_address`).
- **Text sources (3.1).** The extension always sends all three sources; the
  daemon offers the backend only the ones it can resolve. A title longer than
  512 code points is left out.
- **Request size (4).** Every backend trims the observation to 64 KiB of JSON
  before it sends it, so TypeSafe's 64,000-token limit holds. Order: options,
  disabled controls, text past 40 lines, enabled controls that are not PDF
  links, remaining text, PDF links.
- **Ceilings (4).** `max_decisions` 1 to 500, `attempt_seconds` 30 to 600,
  `request_seconds` 5 to 40: the extension waits at most 45 seconds for a reply
  and ten minutes for an attempt, so longer values are refused at load.
- **`page.http_status` (3.1)** is always 0: the worker does not know the
  status of a document it observes.
- **Human gates (6).** A gate that keeps the tab settles the drive epoch as
  `cancelled`. The model's `payment`, `terms`, `not_found` and `other` settle
  `unknown` and send `ui_changed`; `no_access` sends one `no_entitlement` per
  drive epoch.
- **Dialog gate.** Sign-in words alone in a dialog no longer set
  `credentials_required`; a visible credential field or the words password,
  passcode or credentials do. An organisation chooser is therefore a page the
  agent drives.
- **Addresses in text.** Visible text and labels lose the query and fragment of
  any address and e-mail addresses (`[email]`). A typed value the page shows
  back is sent as page text; redacting it was ruled out.
- **Download click grace.** When no download arrives within the grace after a
  click, the loop writes a history line and asks again.
- **Route memory (8.2).** The route choice writes a witness row at once; it
  counts only when the browser delivered a validated PDF in that attempt. Only
  `no_entitlement` teaches memory. A library-first job's `wrong_work` or
  terminal `ui_changed` also takes its one publisher fallback. A route-ending
  outcome that arrives before the browser began the fallback attempt is
  recorded as `browser.route_outcome_superseded` and changes nothing.
- **Claim release (7.3).** An outcome release is fenced on the owner job, not
  the attempt, because a provider outcome carries no binding; the route fence
  supersedes a repeated refusal before the release runs. After a daemon restart
  fences the holder, release waits for the browser's surface reconcile, at most
  two minutes, because the old sign-in tab may still be open.
- **Sign-in wait end (7.2)** is built as a settle rule, not on the first
  commit: the wait ends when the tab has settled on a page that is not a
  sign-in page (load complete, or no further top-frame commit for three
  seconds) and the page shows no credential field. Reason: a redirect relay
  between identity-provider pages commits non-sign-in addresses; ending the
  wait there would report the sign-in as returned while the person still signs
  in, and the daemon could then admit a second sign-in tab. A refusal page
  still ends the wait as soon as it loads, before it is classified.
- **Observation selection (3.1)** is by usefulness, not "the first 120 in
  document order" and not "from the end": form fields, controls of a shown
  dialog or banner, PDF links and controls with access words come first, then
  main content, then page chrome, then reference and related lists; the byte
  budget drops the least useful entries first. Reason (first live run): on a
  large publisher page the first 120 controls were the header and the
  reference list, and the access controls were at positions 143 to 345.
- **Page gates (6)** need something seen and in the way: a credential or card
  field with a box, a challenge widget, or a dialog that covers the page, read
  from its rendered text. Reason: a collapsed sign-in form in an off-screen
  panel stopped the agent on an article page.
- **Drive tuples (1.4).** Every delegated offer carries a tuple, also while
  another permit is live; a start refused with "effect lane is occupied" is a
  wait in the extension.
- **Presence (7).** A requires-auth paper with fresh evidence of a live
  institution session opens without the operator (ADR-0028, amended
  2026-12-11).
- **No progress, child tabs, sign-in re-check (live run 2026-12-11).**
  History lines say what the last action did: `opened <host/path> in a new
  tab; now viewing it`, `navigated to <host/path>`, `page changed`, or `no
  page change`. "No change" means the same tab, the same host and path, and
  the same view (text and controls without ids), so a reload that shows the
  same page is no change. The same action on the same control (role, label
  and link address) that changes nothing three times since the page last
  changed ends the attempt as `budget_exhausted`. An attempt holds one child
  tab: from the child, a new-tab link loads in the child; a tab the child
  opens replaces it; the attempt closes the tabs it opened when it ends,
  except the tab a human gate keeps. A child that closes (a download) returns
  the attempt to the job's tab. `wait` observes again as soon as the page
  changes, at the latest after 20 seconds.
- **Repeated clicks and navigation.** A clock tick or a new control ID does
  not make a click productive. After three ineffective attempts, the agent
  can choose another control. After four returns to familiar pages, the
  worker refuses the steps that led back there. Three refusals without
  progress end the attempt as `budget_exhausted`. A new step, form state
  or PDF link can still move the attempt forward.
- **Limit of three `wait` actions.** The agent sees a warning after the
  second. If the third reveals a change, the agent can still act on it. A fourth
  `wait` ends the attempt as `budget_exhausted`. A new host and path
  combination or an action to get the paper resets the count. Changes to text, controls
  or query parameters alone do not reset it.
- **Sign-in re-check.** A `sign_in` blocker on a page with no credential
  field waits up to 30 seconds for the page to change and asks
  again, at most twice; then the sign-in wait starts unconfirmed: it records
  no wall and holds no institution until its page asks for credentials. The
  agent's own failure names no packaged adapter, and the effect slot's lease
  renews while the attempt runs (it ended every attempt after two minutes as
  `authority_lost`). An anchor that the page marks as a file is a link even
  when it claims the button role.
- **Re-check of `other`.** The first `other` blocker beside an untried file
  asks once more. If the model gives up again, *papio* tries the PDF in the
  tab, or the single link that names the work's DOI, once. A preview, an
  abstract, a supplement or a file under another DOI never qualifies.
- **Deferred: screenshots and click-at-point**, as section 1 states.
