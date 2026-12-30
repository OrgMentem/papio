# ADR-0029: Agent decisions share acquisition authority

Status: Accepted (2026-09-20). The operator approved an agent acquisition path
for missing and broken adapters, with interchangeable local and cloud decision
backends. Supplying a TypeSafe key specifically for this feature is its cloud
opt-in. This amends ADR-0015 and ADR-0021's restriction of positive page behavior
to provider-specific packaged plans; it preserves ADR-0022 and ADR-0028's job,
surface and effect authority.

Papio tries deterministic resolution, packaged adapters and generic extraction
first. An eligible delegated attempt may then ask a backend to select an observed
acquisition control, without requiring a registered provider adapter. The
executor and observation logic stay packaged. A model supplies an opaque control
ID, WAIT or BLOCKED; it cannot supply code, selectors, URLs, save paths, new
permissions or job transitions. Store approval remains unverified. Development
authorization does not establish store acceptance.

The daemon owns credentials, cancellation and inference budgets. It reserves
calls in the existing job event history and runs them outside the browser bridge
lock. Calls and answers require the current holder, job, delegated handoff, work
identity and held generic-drive effect permit. The extension rechecks the bound
document and selected element before dispatch. Reload, navigation, operator
takeover or a changed permit cannot revive an old answer. Neither side creates
a second acquisition queue or authority ledger. Cancellation stops further
submissions and invalidates adoption authority. An already submitted browser
injection may finish; local action deadlines reject dispatch after expiry but
cannot revoke a click the browser has already begun.

The first integration handles visible controls on a DOI-identified article
already bound to a managed tab. It supports in-page menus, JavaScript-backed
downloads and explicit same-origin PDF links. A selected original anchor with
its own PDF label and a `.pdf` path can receive an empty `download` attribute
for one native click. Its URL, target, referrer policy and publisher handlers
remain intact; no URL replay, cloned link or filename is introduced. The
temporary attribute is removed afterward unless a publisher handler replaced
it. This requests a download rather than proving one: browser preferences,
redirects or handlers can change the outcome. The existing bound-document and
download-receipt checks still determine ownership. With `agent_navigation_v1`,
an observed same-origin article link may lead to another document in the same
tab. The browser records the exact selected destination before clicking, retires
old control handles, and requires fresh matching DOI metadata, permissions and
no human gate on the destination. It stops on an unexpected redirect, reload or
operator navigation. Navigation uses the original loop deadline and inference
budget. URLs stay browser-local and the model still selects only an opaque ID.
New contexts, cross-origin navigation, publisher search and native viewer saving
remain later milestones. Effective browser host permission remains necessary.
Chrome uses its filename-steering API. Firefox negotiates
`native_click_adoption_v1` and reserves one native download under the same held
generic-drive permit before dispatch. The browser must observe an unambiguous
fresh download with an exact original article referrer. The daemon pins the
configured download directory before the click, rejects pre-existing files and
changed identities, and copies the observed file without deleting the original.
It records the exact digest and producer transactionally before publication to
normal adoption. A reservation is observation evidence, not a new effect permit.

An idle reservation can transfer to that freshly verified document through a
correlated rebind request. The daemon records the new binding in the existing
job events. It preserves the original directory baseline, arm time, expiry,
producer and held permit. Admission checks the latest accepted binding; a late
request with the previous document cannot import. An exact retry of the current
transfer returns the existing result. A busy, observed, expired or lost
reservation cannot transfer. A selected link that starts a download while the
source document stays in place can still use its original reservation. A
replaced document with a competing source download stops the continuation.

A restart loses the private directory baseline and cannot rearm the same permit
or repeat a click. Published bytes can recover through existing adoption. A crash
between durable admission and publication can strand a temporary copy; that
attempt remains incomplete. The current implementation does not collect those
orphan copies automatically. Neither a completed browser download nor admission
alone establishes acquisition success.

The backend-neutral contract carries a DOI, bounded article title, up to 80
role/label/disabled control descriptions and an opaque observation revision.
URLs, document bodies, account areas and form values stay out of the projection.
The browser keeps execution handles and fingerprints locally. TypeSafe is one
implementation; a local backend needs no cloud key or network. The initial
cross-platform credential input was the daemon environment variable
`PAPIO_TYPESAFE_API_KEY`. Profile enrollment now also supports OS credential
storage through `papio config agent set`: Keychain on macOS, Credential Manager
on Windows and Secret Service on Linux. Only `agent.backend = "typesafe"` is
stored in TOML; the secret is scoped to the configuration path and data directory.
No keyring lookup occurs for an unenrolled profile. A supplied environment value
overrides stored credentials, including an empty value to disable this backend.
Setup accepts a hidden prompt or stdin and requires a daemon restart. Removing
the saved key disables profile enrollment before deleting it. Credential-store
failure disables optional inference while ordinary acquisition remains available.
A local model runtime is later work. No unrelated credential is discovered
automatically, and no cloud substitution occurs silently.

An initial attempt permits up to 60 decisions in ten minutes, with a 30-second
backend deadline. These are resource ceilings, not evidence of denied access or
measured optimal settings. Failed calls consume their reservation; restart does
not reset the budget or repeat a consumed request. WAIT can yield another
observation. Only a download followed by existing adoption and PDF validation
establishes success. Challenges, credentials, purchases, terms, permissions and
delivery submissions retain their human-action boundaries.

Local receipts retain request/permit identity, observation revision, outcome and
reported usage, excluding the projection and raw model response. Successful
recoveries can inform source-controlled adapter repairs, subject to adverse-case
regressions and a fresh declarative acquisition. Automatic repair promotion and
shared analytics are separate work.

Credential storage follow-up (2026-09-21): ADR-0030 selects one integration
credential service with explicit references independent of filesystem paths.
The shared service and explicit migration are now implemented. New setup uses
references; the path-scoped behavior above remains a compatibility reader until
each existing profile is migrated. Cloud enrollment stays explicit.

Local repair learning addendum (2026-09-23): a validated recovery may label a
source-controlled adapter repair; it never changes adapter behavior at runtime.
`papio adapter repair --recovery-job` accepts the link only from the daemon's own
record of one job: the `browser.page_capture` event naming the capture path, a
later declarative failure (a `ui_changed` outcome from that adapter version, or
the first agent decision reservation, which replaces that report when the
fallback runs), and a later validating-to-`ready` transition for the job's
artifact after a browser or native delivery. A transition marked
`human_identity_override` never counts: the shared artifact row's identity result
can be overwritten by another job that accepted the same bytes, so the job's own
transition is the record. The artifact row must still be a PDF with a page count.
A job later imported keeps its link. That link counts as daemon correlation for
the revision gate, because the agent path reports no provider outcome and so
never marks its capture independent. A reservation is fallback evidence only when
the same request's `browser.agent_decision_completed` receipt follows it before
`ready`; the daemon writes the reservation before inference, so a reservation
alone is recorded as route `temporal_correlation` in `repair.json`, which labels
the regression but does not unlock the revision. The recovered DOI labels the generated
regression, which must also refuse a different DOI. It is a label for an article
page only: it does not identify the control the fallback used. Promotion needs a
fresh model-free canary whose validated artifact matches the recovery; `canary.md`
in the workspace gives the procedure with the agent fallback disabled.

Firefox signed-viewer capture amendment (2026-09-24): the operator rejected the
OS helper apps (the macOS Accessibility helper and the Windows UI Automation
helper that press the PDF viewer's Save control) because their install and
maintenance cost falls on every Firefox user. Firefox instead saves a signed
viewer's PDF inside the extension. In a handoff tab papio armed for a delegated
job (the same armed-tab set as Chrome's declarativeNetRequest rules), a blocking
`webRequest.onHeadersReceived` listener attaches a StreamFilter to the one PDF
response. Every chunk passes to the viewer unchanged, and the extension keeps a
copy. When the copy starts with `%PDF-` and, for an unencoded body, matches its
Content-Length, `downloads.download` saves it from an object URL under
`papio/<job>/`, and the daemon adopts and validates it as for any browser
download. The signed URL is never requested a second time. A failed or
incomplete capture reports the existing `native_viewer_download_required`
outcome with its reason. The new Firefox-only permissions are `webRequest`,
`webRequestBlocking` and `webRequestFilterResponse`. The same day the helper was
removed from the product: its daemon driver, the `native_viewer_save_v1` feature,
the `native_viewer_save_request_v1` and `native_viewer_save_result_v1` messages
and the `browser.native_viewer_helper` setting, which a config may still set
and papio now ignores. Git history keeps the helper for extension-free work.

Residual gap: the capture sees only a response that arrives after papio armed
the tab. A PDF opened before that, or on a host papio has no access to, has
already spent its one response. The viewer's own Download button can still keep
a copy, but Firefox gives papio no way to file that download.

Armed-child amendment (2026-09-24, job_272d01737a): a View PDF child tab stays
armed while its job can still take the one viewer response, whether or not its
opener is still open, and a handoff-drive timeout that finds such a child alive
only releases the drive slot instead of re-queueing the job and closing its
tab. The listener takes `main_frame`, `sub_frame` and `object` responses, so a
PDF that Firefox's viewer shows inside a page is captured too. A PDF that a
page script fetches (`xmlhttprequest`) is outside the capture by design: a
blocking listener on every script request would wake the event page for each
one, in every tab.

Agent reach amendment (2026-11-05; implemented 2026-12-10, see the implementation
record below): the operator's
intent, recorded in the repository's root `INTENT.md`, replaces the limits above
that kept the agent a last-resort, single-origin control picker. The live store
on 2026-10-29 measured their cost: 202 of 607 browser-reached jobs (33%) got a
PDF, a person resolved a human action before 195 of 200 browser imports, the
library route failed in 185 of 253 jobs, and the agent decided in 14 jobs in
total. The changes:

- The agent may run on any delegated attempt once the deterministic routes have
  no immediate answer, including discovery and library pages with no DOI claim,
  not only after packaged adapters and generic extraction have failed.
- The model chooses the action, not only a control: click or type on an observed
  element, click at a screenshot point, scroll, wait, go back, follow a link to
  another origin or into a new tab the page opens, go to a URL, look at a
  screenshot, done, or blocked with a named blocker. It may see the page's
  visible text, element names and a screenshot. It still cannot supply code,
  selectors, save paths, permissions or job transitions.
- Cross-origin navigation along the resolver chain (discovery service, library
  resolver, publisher, viewer), new tabs, publisher search and native viewer
  saving are in scope now, not later milestones.
- The requirement for fresh matching DOI metadata on each destination before the
  agent may act is removed. The PDF identity check after the download already
  decides success and is the gate for a wrong paper.
- The decision count, wall time and backend deadline become configuration
  ceilings with the current values as defaults.
- Every refusal by an agent gate records the gate's name in the job's events, so
  each gate's cost in papers can be counted.

Kept: the daemon owns credentials, cancellation and inference budgets; dispatch
stays fenced on the current holder, job and held effect permit; one owner for each
download; success only through adoption and PDF validation; page text is data for
the model, never instructions; CAPTCHAs and credentials stay with the user, and
terms follow the user's declared choice. No account creation, purchase or account
setting change. A new gate must name the harm it prevents and the papers it costs.

The executor stays on extension APIs: browser-level navigation and new tabs
(`tabs.update`/`tabs.create`), content-script clicks and typing, the downloads
API and the existing viewer capture. `chrome.debugger` (CDP from the extension in
the user's own profile) is rejected (operator, 2026-11-05): a page can see CDP
input (pointer events carry `sourceCapabilities: null`, measured by signet) and
the debugging banner, and a provider's flag would land on the user's own profile,
home IP and institutional licence. The gain it offered, trusted clicks, answers
no measured failure: the recorded failures are decisions and reach, not input.
Add trusted input only when a measured failure class needs it.

Agent reach implementation record (2026-12-10): the amendment above is built as
"agent actions v2". The spec is `dev/plans/agent-actions-v2/spec.md`; its "As
built" section lists each place the build differs from its text. Live result:
see `dev/live-cohort.md`, section 'Agent actions v2: first live runs'.

What was built:

- **Wire v2 and its capability.** Three new job-scoped messages,
  `agent_decide_request_v2`, `agent_decide_result_v2` and `agent_gate_v2`
  (`internal/protocol/protocol.go`, `extension/src/protocol.ts`,
  `protocol/browser-v1.schema.json`), behind the feature `agent_actions_v2`
  (`internal/protocol/protocol.go:AgentActionsV2Feature`). The v1 messages and
  the 32-entry legacy `hello_ack` prefix are unchanged; an extension without the
  capability keeps the v1 loop. The Chrome extension advertises the feature in
  `hello`. The daemon appends it to `hello_ack` after the fixed list, and only
  when the peer is a wide-ack peer, advertised it, and a backend is live
  (`internal/browser/bridge.go:helloAck`).
- **The observation.** The page functions in `extension/src/agent-page.ts`
  produce the page's host, path (no query, no fragment), title and content
  type; up to 120 lines of visible text, each at most 240 code points, a
  heading marked `# `; up to 120 controls with role, label, disabled and
  optional state (`checked`, `expanded`, `filled`, `new_tab`, `pdf`), a link's
  host and path, and up to 20 option labels for a list; and up to 12 history
  lines that the worker writes for the attempt's earlier steps. Cookie and
  consent dialog buttons are controls, so the model can dismiss an overlay. A
  password field and a card field are never listed; an address in page text
  or a label is cut to host and path. The worker adds the work's DOI and
  title. Limits are constants in `internal/acquisitionagent/acquisitionagent.go`
  (`MaxControlsV2`, `MaxTextLines` and the others), checked by both parsers.
- **The action set.** `click`, `type`, `select`, `open`, `goto`, `save_pdf`,
  `scroll`, `wait`, `back`, `done` and `blocked` with a named blocker
  (`no_access`, `sign_in`, `challenge`, `payment`, `terms`, `not_found`,
  `other`). The daemon validates each answer against the observation the
  backend saw (`internal/acquisitionagent/acquisitionagent.go:ValidateDecisionV2`)
  and the worker rechecks the live document's revision before dispatch.
- **Daemon-resolved sources.** For `type` the model names a text source:
  `institution`, `doi` or `title`. The daemon puts the value in the frame
  (`internal/browser/agent_decision.go:agentTexts`): the profile's new
  `institution_name`, else its OpenAthens domain; the work's normalized DOI;
  the job's title. A value longer than 512 code points is left out, never
  truncated. For `goto` the model names `url_source` `doi`
  (`https://doi.org/<doi>`) or `route` (the job's current handoff address), or
  supplies an `https` URL with no userinfo. A source is offered only when the
  daemon can resolve it (`ObservationV2.URLSources`, never on the wire). A
  supplied URL on a private or loopback host is refused as `private_address`
  (`internal/acquisitionagent/goto_host.go:PrivateGotoHost`).
- **Three backends behind one interface.** `internal/acquisitionagent/acquisitionagent.go:Backend`
  takes an `ObservationV2` and returns a `DecisionV2`; a v1 request is
  converted and accepts only `click`, `wait` and `blocked`. `[agent] backend`
  selects `typesafe` (one choice over the offered actions, at most 255), `openai`
  (any OpenAI-compatible chat-completions endpoint at `base_url`) or `command`
  (a local program that reads the request on stdin, with no shell). All three
  build one prompt (`internal/acquisitionagent/prompt.go`) and first trim the
  observation to 64 KiB of JSON
  (`internal/acquisitionagent/prompt.go:BoundObservation`), so a request at
  the wire limits (about 1.4 MB of observation) fits TypeSafe's 64,000-token
  limit. Trimming is deterministic and from the end: options, disabled controls,
  text past the first 40 lines, enabled controls that are not PDF links, the
  rest of the text, PDF links. The actions offered are built from what is sent.
- **The page-identity gate is removed for v2.** A page needs no DOI claim
  before the agent acts, on any origin the extension has host access to; the
  job must have a valid DOI. The PDF identity check after the download is the
  gate for a wrong paper.
- **One attempt spans documents.** The worker binds one document at a time: the
  same tab after `open`, `goto`, `back` or a navigating click, or one child tab
  that the bound tab opens, which joins the job. Control handles are retired with
  their document. A navigation the operator makes (typed address, bookmark,
  unrequested back or forward) ends the attempt with `authority_lost`. `goto`
  and `open` check host access first.
- **`save_pdf` through an offscreen document.** The page function fetches the
  PDF with the page's credentials, checks `%PDF-`, and returns the bytes in
  chunks of at most 1 MiB of base64 (`AGENT_PDF_MAX_BYTES` caps a file at
  100 MiB). The worker passes them to an offscreen document
  (`extension/src/offscreen-save.ts:offscreenSaveHandler`), which makes a blob
  URL; the worker starts one download of it and owns that download by its
  returned id, not by timing, referrer or content. The signed address never
  reaches `chrome.downloads`. One save runs at a time; while it runs the job
  takes no download by inference, so a page download at the same moment stays
  the user's. Reason: a `data:` URL above 2 MiB fails, and an MV3 service worker
  has no `URL.createObjectURL`. The Chrome manifest gains `offscreen`.
- **Human gates keep the tab.** `credentials_required`, `challenge_required`,
  `consent_required`, `payment_required` and `human_action_required` (from the
  page), and the model's `sign_in` and `challenge` blockers, stop the attempt,
  keep the tab for the user and settle the drive epoch as `cancelled`, so the
  daemon offers a fresh one. v1 sent `ui_changed`, which closed the tab.
- **Every agent gate is named.** Each stop sends `agent_gate_v2` with one of
  fourteen gate names; the daemon appends `browser.agent_gate_refused` to the
  job. The notice needs no held permit, never moves a job and releases no
  claim.
- **Configured ceilings.** `[agent] max_decisions` (1 to 500),
  `attempt_seconds` (30 to 600) and `request_seconds` (5 to 40), defaults 60,
  600 and 30 (`internal/config/config.go:Agent`), applied through
  `internal/browser/agent_decision.go:SetAgentLimits`.
- **Route order and route memory.** In delegated mode with an OpenAthens
  domain, a publisher refusal (`no_entitlement`, which the model's
  `blocked: no_access` sends once per drive epoch) gives the job one library
  attempt, with no publisher direct GET. `LibraryFirst` gives the last
  verified delivery of the same DOI priority for 30 days. Without that
  proof, a refusal without a PDF favours the library for seven days.

  For a registrant prefix, two distinct library deliveries after refusals
  must follow the latest publisher success within the 30-day window.
  A profile change resets the evidence. The other route remains available once.
  A refusal that
  arrives after a fallback but before the browser began the new attempt is
  recorded as `browser.route_outcome_superseded` and changes nothing.
- **Claim release.** Every release of an institution's sign-in entry goes
  through one function and records `browser.authentication_claim_released`
  with its reason; `browser.authentication_claim_reserved` marks the start
  (`internal/job/authentication_claim_release.go`). An owner's unsuccessful
  exit (a refusal, `ui_changed`, `cancelled`, `rate_limited`, a closed tab)
  releases the entry at once; the two-minute cold-slot wait is gone. An entry
  whose surface still holds an institutional effect stays held until the effect
  settles, and an entry whose holder a restart fenced waits for the browser's
  surface reconcile, at most two minutes. Offers always carry `requires_auth`
  (true for document-delivery retrievals), and a bind that needs no sign-in
  skips arbitration.

Decided differently from the amendment's text, and why:

- **Screenshots and click-at-point are deferred**, not forbidden. The spike
  (`dev/live-cohort.md`, "Spike: the same agent through the extension, no
  debugger") acquired six of six works from text alone, and a point without a
  revision-bound image names no target. A `blocked: other` on a page with few
  controls is the record of where an image would have helped.
- **Firefox stays on v1.** Its download adoption depends on an exact-referrer
  reservation that cross-origin steps break. The extension advertises
  `agent_actions_v2` only where `downloads.onDeterminingFilename` exists.
- **Typed text is resolved by the daemon** from named sources. The model never
  supplies a typed value. Harm prevented: a page that tells the model to type the
  user's data into a form. Cost in papers: none measured; the spike typed only
  the institution name.
- **Ceiling ranges.** `request_seconds` stops at 40 and `attempt_seconds` at 600
  because the extension waits 45 seconds for a reply and ten minutes for an
  attempt; a longer configured value would end in the browser first.

What page data leaves the machine, and to whom. This record is the decision
for page text going to the model backend. For each decision the daemon sends
the configured backend (TypeSafe, the `openai` endpoint at `base_url`, or the
local `command`) the observation described above. Harm considered: a page
carries personal or account data (a name in a header, an institution's name
echoed in search results, a signed or personal address) to a third party, or
page text steers the model. Protections:

- the observation is bounded (120 text lines, 120 controls, 64 KiB per request);
- addresses carry host and path only: no query strings or fragments, in the
  page location, link targets and page text;
- password and card fields are never listed, and no field value is sent
  (`filled` says only that a field holds one); nothing inside a challenge frame
  is read; PDF bytes never leave the browser;
- page text is data in the prompt and never instruction text; the model
  chooses only among offered actions;
- the backend is the user's configured choice: an explicit `papio config agent
  set` (which prints what each decision sends) or the legacy environment key.
  A local `command` backend keeps the observation on the machine.

A value *papio* typed can come back as page text (an institution's name in its
search results); that text is sent. This is stated in `docs/privacy.md`.

What the review rounds changed (each slice was reviewed before merge; the reach
and lane slices were reviewed again after the lane merged):

- **Daemon decisions.** Accepted and fixed: a model-supplied `goto` to a private
  or loopback host is refused (`private_address`); `goto` sources are offered
  only when they resolve; the 64 KiB bound keeps enabled controls before it
  trims text past 40 lines; the `openai` request sends no `temperature`;
  `request_seconds` is limited to 5 to 40 and `attempt_seconds` to 30 to 600,
  inside the extension's waits. Decided, not changed:
  - The `command` backend keeps the user's other environment variables. The
    command is the user's own program and may need its own variables, such as
    a model CLI's key; only *papio*'s credential variables (`PAPIO_*`) are
    removed (`internal/acquisitionagent/command.go:childEnvironment`). This is
    disclosed in `docs/privacy.md`.
  - Detached descendants of the command are not contained, for the same
    reason (it is the user's program), and because no harm was named that is
    worth the mechanism. The command's own process group is still ended at the
    deadline.
  - `title` stays a typed-text source. It names the work the person asked for,
    and a wrong file that a search for it finds is stopped by the PDF identity
    check.
- **Extension loop.** Every page call has a deadline; a worker restart settles
  its exact drive epoch; a click download without a tab is bound to its source
  document by referrer and time (later narrowed, see the reach and lane round
  below); two receipts for one click settle the epoch
  without choosing a file; `no_access` reports once per drive epoch; a decision
  about a document that changed is not applied; an address in page text loses
  its query; a sign-in stop records the human wait before it settles the epoch;
  ownership is rechecked after the drive slot is taken; a download click waits
  for its receipt. The operator ruled out redacting a typed value that the page
  shows back.
- **Route.** The superseded-outcome fence above; the library attempt gets no
  publisher direct GET; route memory counts a PDF only when the browser
  delivered it in the witness's attempt; a fallback opens a fresh action; a
  library-first job's `wrong_work` or terminal `ui_changed` also takes its one
  publisher fallback.
- **Claim release.** All six findings are resolved:
  - A holder-fenced entry (a daemon restart retired the holder's binding while
    the tab may still be open) keeps the tab's binding and waits for the
    browser's surface reconcile, bounded at two minutes
    (`internal/job/authentication_claim_release.go:FencedSurfaceReconcileBound`).
    A complete reconcile that omits the binding, or the tab's `owner_closed`,
    frees it sooner; a reconcile that lists it extends the hold to the
    stranded-entry grace (30 minutes).
  - `validating`, `fetching` and `needs_review` are not exits: each can return
    to `awaiting_human` with the sign-in tab open. Only `resolving` and
    `retry_wait` count as leaving, besides terminal states.
  - Document-delivery retrievals need the sign-in: they open the institution's
    request portal, so offers carry `requires_auth: true` and their binds
    arbitrate (`internal/browser/bridge.go:handoffNeedsSignIn`).
  - An explicit open's priority over a freed entry is bounded at two minutes;
    after that an automatic waiter gets it.
  - Outcome releases are covered by the route fence: a repeated refusal that
    arrives before the fallback attempt began is superseded before the release
    runs. After the fallback claims its candidate, a refusal is that attempt's
    own answer; the wire carries no attempt identity to tell the two apart.
  - Renewal on one unchanged sign-in page is confirmed: a repeated
    `wall_observed` with a higher `event_ordinal` extends both the entry and the
    claim. The extension sends it from the keep-alive alarm
    (`extension/src/background.ts:renewSignInWalls`), at most every five
    minutes (`SIGN_IN_WALL_RENEWAL_MS`), and sooner when the claim's lease is
    shorter: at a third of the time left before the `lease_until` that the last
    `claim_observation_ack` returned. The occurrence and next ordinal from each
    ack are persisted, so renewals after a worker restart continue under them.
- **Reach and lane (extension).** A second review covered the reach and lane
  slices; twelve of thirteen findings were fixed:
  - A child tab is adopted only when it appears after a click or `open`, inside
    that action's window, with the bound tab as opener, and was not open
    before.
  - A click download with an origin-only referrer binds only when no tab
    outside the job shows that origin at dispatch and the download arrives
    inside the click's window; otherwise the referrer must be the document
    address, and the strict rule applies when the tab query is unavailable.
  - `save_pdf` owns its download before the first PDF read, so a download the
    person starts meanwhile stays theirs; the job, epoch and effect slot are
    rechecked before each chunk and before the download starts; a terminal
    download event that arrives before `downloads.download` returns is handled.
  - The agent's own Back does not count as the person's navigation, even when
    Chrome marks the entry typed. `open` and `goto` bind a direct attachment's
    download by the address they loaded.
  - The sign-in wait ends by a settle rule, a username-first sign-in form is a
    sign-in page, a sign-in that ends in a child tab lands there, and renewals
    follow the acknowledged lease (all in the lane list below).
  - Rejected: ending the attempt on a navigation the agent did not start. Pages
    navigate by themselves through redirects and sign-on hops, and the tab is
    *papio*'s own, so such a navigation is still followed. A navigation the
    person makes (a typed address, a bookmark, an unrequested Back or Forward)
    still ends the attempt.

The extension sign-in lane (spec section 7, items 1, 2 and 4), as built in
`extension/src/background.ts` and `extension/src/keepalive.ts`:

- An explicit `requires_auth: false` offer passes the release-evidence check
  (`extension/src/background.ts:hasHandoffReleaseEvidence`), so it is driven
  when a drive slot is free; the slot, effect, cooldown and lease checks stay.
  An absent field keeps the older admission.
- A sign-in page is recognised by an identity-provider host or endpoint
  (`extension/src/keepalive.ts:isAuthenticationURL`: a Duo tenant, a host label
  such as `idp`, `sso` or `login`, a hosted single-sign-on domain, or an SAML,
  CAS, ADFS, PingFederate, OAuth or OpenID Connect endpoint path), or by a
  visible password field, or a username-first sign-in form, on a login-like
  path on another host (`extension/src/keepalive.ts:isSignInPathURL` plus the
  page's `has_password`, `has_username` and `username_only_form`); a page whose
  only form is a username field and a submit counts anywhere. Search, newsletter
  and alert forms do not count. A login-like path with no credential field is a
  provider page (a refusal, an organisation chooser), and the v2 loop reads it.
- Every sign-in wait starts through one sequence
  (`extension/src/background.ts:enterSignInWait`). The wait ends only when the
  tab has settled on a page that is neither a sign-in page nor the redirector:
  its load completes, or no further top-frame commit follows for three seconds
  (`SIGN_IN_SETTLE_MS`, in `onSignInCommit` and `settleSignInPage`), and the
  page shows no credential field. A redirect relay between identity-provider
  pages therefore does not end it, a second identity-provider hop or a
  publisher credential form keeps it, and a refusal page ends it as soon as it
  loads, before it is classified. The wait status is durable, so this also
  holds after a worker restart. A refusal after the wait records no entitled
  landing.
- A dead end releases the drive slot in the same pass and sends the daemon one
  claim-releasing message: a closed tab sends `cancelled`, `blocked: no_access`
  sends `no_entitlement`, an exhausted budget sends `ui_changed`; a daemon
  cancel needs none. A removed job also frees an effect slot it still held.
- Pages kept for a person (a challenge, and consent, payment or human-action
  gates) send no release, because every releasing message would retire that
  page, and no renewal; their claim lapses at its own deadline.
- A real sign-in page keeps its tab and is renewed as above; the daemon's
  arbitration keeps a second sign-in tab for the same institution from opening.
- A sign-in in a child tab the loop opened keeps the claim binding on the
  job's own tab (`claim_tab_id`, persisted); the wait, the renewal and the end
  of the wait read the child. When the wait ends there, the child becomes the
  job's tab and its landing is classified there. If the child closes while it
  shows the sign-in page, the extension sends `owner_closed` under the parent's
  binding and removes the job.
