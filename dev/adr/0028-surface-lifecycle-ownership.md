# ADR-0028: papio owns every surface it creates

Status: **Accepted** (2026-09-03). This decision fixes the authority split, the
cardinality rule, the storage tiers, and the invariants for every browser
surface papio creates for institutional work. It supersedes and inlines the
normative remainder of five earlier attempts at the same problem, so no plan
document is load-bearing for it any more.

This ADR is self-contained on purpose. Earlier rounds of this work left their
banned-approach list, their accepted boundary, and their abort criteria in plan
files that pointed at each other, so no file could be deleted. Everything still
normative is restated below.

## Context

The field failure, observed in the operator's own browser on 2026-08-18: one
papio tab group held about seventeen tabs. Six or more were identity-provider
sign-in tabs. Several were unrendered discovery-layer tabs. One was a provider
error page. Extension reloads produced duplicate groups and windows. Drives
fired into a dead network after the machine woke. Siblings stayed stranded at
sign-in walls after the operator authenticated in one tab.

The operator's directive: papio owns the full lifecycle of every surface it
creates. A tab passes to the operator only when papio asks for a human action,
which is rare by design, or when the operator takes the tab over.

Five earlier attempts did not land this, for three reasons worth recording:

- **The replacement architecture already existed, disabled.** ADR-0022 shipped
  daemon-owned materialization claims, the two-party claim, bind, route,
  navigated and reconcile sequence, opaque self-identifying scaffolds,
  paginated reconciliation, and effect permits. Every earlier attempt patched
  the legacy offer and drive path that machinery replaces, and the ADRs forbid
  a second authority beside it.
- **The scope boundary sat on the wrong path.** Attempt five fixed cold
  human-action offers. The pileup lived in the automated warm-session drive
  path.
- **Risk asymmetry became taboo.** Reviews punished closing a tab, which had
  produced real time-of-check-to-time-of-use defects, and never punished
  leaving one open. The banned-approach list was then read as "lifecycle
  ownership is forbidden", which froze policy along with mechanism.

## Decision 1: The authority split

The **daemon** owns jobs, candidate ordering, the opaque authentication claim
and its authentication-entry lease, holder generation, materialization claims
and bindings, typed human-gate occurrences, dependent counts, durable park and
retry state, sibling resume scheduling, effect permits, and terminal and detach
dispositions.

The **extension** owns browser-local facts: physical tabs, groups and windows,
binding acknowledgements, wall, landing and error observations, operator
engagement and cession, the current connectivity observation with a short probe
lease, and the guarded close primitive.

Loss of worker memory never authorizes a replacement tab, a close, or a gate
resolution.

## Decision 2: Cardinality is per authentication claim

One unresolved human sign-in surface exists per **daemon-issued authentication
claim**. The rule is not "per institution".

Institution-profile evidence, which names an exact profile and revision, and
provider safety domains are separate axes. A claim may group profiles that
share one human entry. A profile may span unrelated provider safety domains,
whose parked scaffolds are limited independently, alongside the global effect
permit. Resolving a claim never asserts entitled session evidence for every
profile grouped under it.

## Decision 3: Storage tiers

`chrome.storage.session` holds re-derivable mirrors only: the binding-to-tab
map, the observation outbox, papio-issued action tokens, page epochs, the
pending close transaction, and advisory deadlines. Loss of that tier means
retain and do not drive. It never licenses inference.

`storage.local` holds settings plus a URL-free birth certificate for each owned
surface: an opaque binding id, a tab-id hint, the purpose, the browser-session
epoch, the extension generation, the creation timestamp, the cession state, and
a pending-close tombstone. It records no route URLs, titles, digital object
identifiers, hosts, entity material, candidate ordering, or accepted-work queue.
The extension is never a durable queue, per ADR-0022 Decision 1. A browser-start
epoch invalidates old tab-id authority. After a browser restart, only a
self-identifying scaffold is remapped automatically.

**Scope note.** This digest-only promise covers the lifecycle state this
decision introduces: the birth certificate above, and the claim, observation and
close frames. It does not narrow the pre-existing
`institutional_materialization_v1` candidate-offer, claim, bind and route
family, which shipped earlier in `0b716b3`. Those frames carry provider hosts, a
bounded title or identifier hint, and institution login identifiers by design,
because the extension needs them to navigate and verify a route. That route
material is never itself persisted.

## Decision 4: Banned approaches, and the two narrow amendments

The following stay banned. Each one delivered no operator value and caused a
regression: `forceNew`, cross-job engagement locks, `federatedLoginVisited`,
sign-in-count rewrites, owner-age or URL-shape liveness, unknown-state
re-probing, universal backstops, ledger-based close authorization, a rewritten
tab-removal state machine, and changes to the central removal, governor,
work-window or page-capture paths beyond explicit per-caller transitions.

Two amendments, taken as operator decisions:

- **Automatic waiter-tab closure is re-permitted, narrowly.** It applies to
  scaffolds only, through the close transaction in Decision 6, and never to
  engaged, active, PDF or adopted content. Unknown engagement means retain.
  *Superseded 2026-09-23 for content:* PDF and adopted content now close too,
  and "active" means in front of the operator; see the amendment below.
- **Owner-age and URL-shape liveness stays banned.** Retirement and resume ride
  daemon claim state and explicit transitions only.
  *Amended 2026-09-23:* one exception, papio's own container. See "Amendment
  2026-09-23: papio's group is papio's" below.

Reaffirmed rules, restated so they survive without the plans that held them:

- Missing federation metadata is a structured engagement failure. It is never
  permission to pre-open a surface. Work that requires authentication goes
  tabless without a granted claim.
- papio does not retain content (amended 2026-09-23, see "Amendment
  2026-09-23" below). A filed, terminal or superseded paper's tab closes
  through the close transaction; only a pinned or moved-out tab is kept, and
  the tab in front of the operator waits for a later pass (*withdrawn
  2026-10-14*: a close executes immediately or not at all, see "Amendment
  2026-10-14" below).
- The forbidden pattern is an unrelated await between check and act, not the one
  authoritative freshness read. No shadow state is reconstructed.
- The work window is never closed directly. Chrome discards it when its last tab
  closes.
- A mutex wrapped around a navigate-then-write order is not sufficient. The
  owner write must land before `tabs.update` or `tabs.create`, never after.

## Decision 5: The accepted takeover boundary

Holder-exclusive dispatch guarantees one owner under a stable holder. It does
not fence an explicit mid-engagement takeover: a demoted holder can hold an
authorized URL and still call `tabs.create`, and a demoted holder with an
already-driving tab can process a login-wall event without making any request.

papio accepts that boundary and states it rather than discovering it later.
Fencing it needs daemon session-epoch and pending-engagement state, not daemon
ownership of the tab lifecycle. Revisit only if a takeover during sign-in is
observed in the field.

## Decision 6: The lifecycle invariants

These are the invariants the shipped implementation enforces.

- **A claim precedes a surface.** No tab exists for work that requires
  authentication without a daemon-granted claim. Creation is scaffold-first, and
  every create, bind and cancel path rolls back, including the reuse branch.
- **One unresolved human surface per authentication claim.** The daemon claim
  transaction and a monotonic event reducer enforce it.
- **Resume is a one-shot transition.** It is keyed by gate-occurrence identity
  and event ordinal. Duplicates acknowledge idempotently. A stale holder,
  binding or ordinal mutates nothing. Warm probe evidence never mints a surface.
  Owner closure without success commits abandonment and leaves dependants
  tabless.
- **Warm evidence is not a lease.** It is scoped to an exact profile and admits
  an attempted route only. A wall bounce converges on the claim at wall
  observation.
- **In-place renavigation is fenced.** A claim-resume redrive re-reads the tab
  immediately before it updates it, and never renavigates an operator-active
  tab.
- **Positive evidence closes; absence retains.** A close requires a one-use
  daemon authorization. Absence from a bounded offer batch, a `goodbye` frame,
  timer expiry and transport loss are all insufficient.
- **Operator cession is causal.** Only pinning a tab or moving it out of
  papio's container cedes it (amended 2026-09-23: activation and a touch
  during a close defer the close instead, so papio's focus tokens are gone).
  Ambiguity about whether the operator is looking means defer, not cede
  (*withdrawn 2026-10-14*: see "Amendment 2026-10-14" below; ambiguity now
  means the close does not happen).
- **Every dead end has a daemon-side disposition.** A navigation error is
  observed before authentication detection, charges no authentication attempt
  and applies no cooldown. Classify exhaustion is reported by the extension with
  the exhausted page epoch, and the daemon commits the terminal park. Daemon
  cancel is the third disposition.
- **One readiness barrier gates every effect-producing entry point.** The
  barrier covers managed-state load, birth-record validation, a scaffold scan, a
  complete paginated reconcile, tombstone replay, and group and window adoption.
  Native offers, runtime opens, queue drains, materialization retries and close
  paths all await it. Hello and poll frames and read-only requests stay
  responsive. A bounded scan fails closed to no adoption and no close. A
  session-restore grace pass runs once.
- **Lifecycle work never rides the global effect permit.** Adoption scans, lease
  renewal, claim observations, group folding and terminal reconciliation use a
  separate lifecycle mutex. Only irreversible provider navigation, page mutation
  and download initiation acquire the effect permit.

## Decision 7: An in-flight provider effect is not a free sign-in slot

The authentication-entry lease getter expires a past-deadline reserved lease in
place, so a genuinely lapsed slot arrives as expired and needs no extra help.
The one case where it deliberately returns a past-deadline lease still marked
reserved is when that binding's institutional effect permit is held or of
unknown completion, because an irreversible provider action may be in flight at
that moment.

A freshness or lapse check at that call site reads exactly that state as free
and offers a second paper a sign-in at the same institution. Such a check is
therefore forbidden. Do not reintroduce one as an obvious guard.

## Amendment 2026-09-23: papio does not retain content

The operator, 2026-09-23, verbatim: "Papio should not retain tabs for articles or PDFs … The idea is that the tab would be automatically closed after it's acquired or other relevant lifecycle states, and a toast or something would allow the user to re-open it if they needed (or they can do so via the browsers own tools). Fix the defects that cause multiple tabs like the redrives, etc. and the lifecycle tab management."

papio no longer retains content. A surface papio owns (birth record, not ceded,
inside its group or work window, same browser epoch) closes, PDF or article
included, through the close transaction when its job is adopted, reaches a
terminal state, or is superseded by a newer attempt (redrive, re-offer, fresh
link, retry). A cold parked surface closes even on a PDF; the inbox and
`papio actions open` reopen it on demand. Exactly two guards remain. A tab the
operator pinned or moved out of papio's container is ceded and never closed.
The tab the operator is looking at right now (the active tab of a focused,
non-minimized window, or a tab touched during the close) is deferred, never
ceded, and a later pass closes it (*withdrawn 2026-10-14*, see "Amendment
2026-10-14" below). Activating a tab no longer cedes it. Before
a new or reused surface is recorded for a job, papio retires the job's other
owned surfaces as `surface_superseded`. When papio closes the tabs of papers it
filed, one toast per batch offers to reopen them from URLs held in worker
memory only.

### Amendment 2026-09-23: papio's group is papio's

Operator decision, 2026-09-23, relayed by the orchestrator in these words:
"papio's group is papio's". Measured the same day: about twenty-four tabs in
papio's tab group against two birth records. Most were tabs a provider or
resolver opened from a papio tab (Primo's `target=_blank` full-text link,
ScienceDirect's "View PDF" and getPdf windows), which Chrome places in the
opener's group and papio never recorded.

- **Provider children are papio's surfaces.** When a tab's opener is a papio
  surface for a paper (a birth record with a job, or a live job's tab), the
  child gets a birth record for that paper with purpose `provider-child`, before
  it is classified. It carries no claim, so its loss never reports
  `owner_closed`. It stays while its paper is still driven from a tab, and
  otherwise follows the paper: it closes when the paper is filed, ends, is
  driven again, or is tabless and cold.
- **Unrecorded tabs in papio's tab group close when cold.** A tab inside
  papio's own tab group with no birth record, not tracked by a live job, not
  pinned and not in front of the operator is closed browser-locally once it is
  cold: last active at least the parked-surface cold window ago, or, where the
  browser does not report that, seen unrecorded by two passes that far apart.
  Group membership is the only evidence. The work window is not: the
  operator's own tabs can be in it. papio adopts a window as its work window
  only with the work-window setting, never with the tab-group or in-window
  setting. The first build also swept the work window, and on
  2026-09-23 it closed the operator's own reading tab and several ungrouped
  tabs. The first-seen time lives in worker memory, keyed by tab id, never with
  a URL. A newborn child is warm by both measures, so the moment before it is
  recorded can never close it. No `provider_outcome` is sent and no toast is
  raised.
- **Which "papio" groups are papio's.** Every group with that title is merged
  into the window's papio group, so groups that a browser restart restored are
  swept too. One exception: a group that holds a tab papio ceded to the
  operator is neither merged nor adopted. A close outside the stored group
  needs a group papio made or adopted in that window.

This collides with two bans in Decision 4: it is a universal backstop over a
container, and it uses age (last access) as liveness. The operator's decision
overrides both for papio's own tab group only. Everywhere else the
bans stand: a tab outside papio's container is never closed on age, and a
recorded surface still retires only on claim state and explicit transitions.

The daemon side: `job_inactive` and `surface_superseded` also authorize the
tab of a binding whose own claim is settled or abandoned, because such a
binding drives nothing; an unsettled effect permit on that claim still vetoes.
No enum or wire field changed.

## Amendment 2026-10-14: a sign-in surface is governed by evidence, not by clocks

Measured 2026-10-14 on one handoff job: the operator was mid-sign-in, away in
an authenticator, and the tab vanished with no message. Two minutes later the
daemon offered a new tab by itself. Three clocks caused it, and every one of
them judged the operator instead of observing the sign-in:

- the extension's three-minute handoff drive timeout started when the tab
  opened, and at expiry detached the job and asked to close the surface as
  `handoff_parked`;
- the daemon authorized that close, because only an in-flight provider effect
  vetoed `handoff_parked` (`internal/browser/bridge.go:surfaceClose`);
- the close was deferred while the operator was looking at the tab, which left
  a tombstone, and the five-minute reconcile pass closed it as soon as the
  operator looked at another application.

The daemon already modelled a bound sign-in as human-paced: the entry lease is
extended by login, MFA and challenge observations, not by a deadline
(`internal/job/institutional_evidence.go:AuthenticationEntryBindDeadline`
bounds only a reservation that never bound). The extension contradicted it.

**Decision.** A sign-in surface has no timer. It lives until evidence ends it:
the operator closes it, the operator takes it over, the sign-in completes, or
the operator's own `action_expiry_seconds` passes. The evidence is of four
kinds, none of which is elapsed time since the tab opened.

- *Presence*: the browser's idle state (active, idle, locked). It gates opening
  and staleness, never closing.
- *Attention*: tab activation, window focus, last access. It tells the
  extension whether the operator is looking. It never decides a close.
- *Progress*: committed navigations in the sign-in tab. An MFA push approved on
  a phone moves the tab with no input on the computer, so progress does not
  depend on presence.
- *Intent*: the tab removed by something other than papio, or the operator
  navigating the tab to an unrelated host.

Consequences, by owner:

1. **The drive timeout measures the provider drive only.** It never applies to
   a tab on an authentication or non-landing URL, and it starts at
   `auth_returned`, the first provider landing.
2. **Opening is presence-gated.** A requires-auth offer does not create a tab
   while the browser is idle or has no non-minimized window. It stays pending,
   durably, and opens on the transition back to active or on an explicit open.
   *Amended 2026-12-11:* the gate guards against a sign-in page that goes
   stale with nobody there. It does not apply to a requires-auth job whose
   institution origin has release-grade evidence (a tracked institutional
   landing, or a decisive keep-alive probe of that configured resolver origin,
   less than 30 minutes old), unless a job of that institution has met a
   sign-in page since the institution's last tracked entitled landing (a wall,
   kept at most 24 hours): a keep-alive probe of the library site does not
   prove that the publisher route through the redirector passes without a
   sign-in page. While any job of an institution has an unresolved sign-in (a
   tab waiting at a sign-in page, or a route papio opened that has not yet
   settled on a page that is not one), no other requires-auth job of that
   institution gets a tab by any autonomous path; only the operator's explicit
   open of that job adds one. A waiting tab that made progress and then
   settles on an identity-provider page with nothing to do (a stale-request
   or error page) is re-issued once in the same tab. Measured: the unamended
   rule kept six of nine papers queued for 30 minutes with nobody present;
   the first form of this amendment, which trusted library-site evidence and
   had no per-institution latch, opened four sign-in tabs for one institution
   (`dev/live-cohort.md`, "Agent actions v2: first live runs").

   *Amended 2026-12-30, opening after sign-in:* Approval on another device
   can leave the browser idle. In delegated mode only, the worker may open
   the next handoff without waiting for the operator to return. The wall
   still stands.

   The paper that met the latest wall must return from the identity provider.
   *papio* must then confirm a successful PDF download by the exact browser
   download ID on the generic path or by the packaged adapter's receipt.
   An independent check of the exact resolver origin must also find a live
   session after the return. Either event can come first, but a late reply
   to an earlier check does not count.

   The exception lasts at most 30 minutes from the return in the same worker
   and holder generation. A new wall, sign-out or cancellation of the live
   job ends it. Normal cleanup after adoption does not.

   Only the presence check for opening changes. The worker grants no
   entitlement, reloads no page and still allows only one unresolved sign-in.

   *Amended 2026-12-30:* the wait can start on a stale request.
   A confirmed stale request can use the same single retry even before
   the first redirect. Other errors require progress and a readable page
   that names the failure. A silent redirect alone proves no failure.

   A code prompt or a request for phone approval keeps the wait open.

   *Amended 2026-12-31, error pages of the publisher's sign-in server:* a
   publisher's Shibboleth server can fail after the identity provider
   succeeds. Its error page shows an exception name such as
   `shibsp::ConfigurationException` as the title and offers nothing to do.
   In a live run one such page held four other papers for six minutes. The
   same address had worked in the run before.

   That title proves the failure, even if *papio* cannot read the page.
   *papio* retries the route once in the same tab and clears no cookies. If
   the page fails again, the paper keeps its tab and its open action, and
   the browser stops holding back the other papers of the institution. The
   same now applies when a stale request returns after the retry.

   The browser then sends the daemon `handoff_outcome` with `route_ended`,
   if both sides and the native host support `handoff_route_ended_v1`. The
   daemon parks the paper's claim and frees the institution's sign-in if this
   paper held it. It also closes the login gate, so the paced drive goes on,
   unless another paper is still signing in there. Without the feature, the
   daemon keeps the sign-in until its own deadline.

   The daemon accepts the report only from the current browser session. The
   browser repeats it after a reconnect if the page still stands. For up to
   30 minutes after a report, the daemon does not offer the failed paper
   again by itself, unless a sign-in succeeds first. In that time,
   `papio actions open` brings the paper's tab forward. After it, an open
   starts a new route. So does the paced drive, after its usual backoff for
   the paper.

   The error page of OpenAthens counts as proof in the same way, by its
   title `Error | OpenAthens`. In the next live run a route began on that
   page. *papio* took it for a redirect loop that needs a person, and it held
   seven other papers until the run ended. The address is a sign-in address,
   so the daemon can hear of a sign-in before the title loads. The
   `route_ended` report ends that one too.

   An identity provider's page without such a title gets no retry before the
   sign-in has made progress. If *papio* can read it, it names a failure and
   it shows no prompt, button, field or frame, it stops holding back the
   other papers after 60 seconds.

   An error page can also be the first page of a route. The browser then
   reports no sign-in and no return to the daemon until a sign-in page
   appears. A sign-in that other papers already share stays shared.

   Another page stops holding them back after 60 seconds without a
   navigation, but only if *papio* can read it and it names a failure. It
   must not stand on an identity provider's address or on the library's own
   proxy. A button, a form field, a visible frame, a sign-in prompt, a
   challenge or a redirect notice keeps the hold. If a sign-in page or a
   credential field appears in that tab later, the browser holds the other
   papers back again and tells the daemon.

   *Amended 2026-12-11, second note:* that one re-issue failed again, because
   an identity provider whose own session cookie is old answers every later
   sign-in with the same stale page until that host's cookies go. Immediately
   before the one re-issue, and before the stale-request re-drive through the
   retained offer URL (`redriveStaleHandoff`, which runs instead while the
   worker still holds that URL), the extension removes that host's session
   cookies in the tab's own cookie store, with the `cookies` permission and
   only where it holds host permission for that host
   (`extension/src/background.ts:clearStaleIdentityProviderCookies`). Only a
   confirmed stale request counts: the tab, read then, still shows an
   identity-provider page that the auth-failure detector names `stale_sso`
   and whose title says "stale request"; a generic error or dead page keeps
   every cookie. Only cookies whose domain is exactly that host and that the
   browser marks `session` go. Because `cookies.remove` selects by address
   and name, `cookies.get` with the same details must answer that same
   cookie (name, domain, host-only flag, path, session flag, store and
   partition) immediately before each removal, and the tab must still show
   the stale page; anything else is kept. The harm is bounded: it signs the
   person out of that one identity-provider host's browser session only,
   once per sign-in occurrence across both paths (the
   `signin_cookies_cleared` marker, cleared when the sign-in settles off the
   identity provider); persistent cookies, a parent domain, other
   subdomains, and provider, adapter and library hosts keep their cookies,
   a sign-in the person starts meanwhile keeps the rest, only removals the
   browser confirms are counted, and a failed removal does not stop the
   navigation.
3. **Staleness is handled on return, in place.** If the operator returns after
   a long absence (default 15 minutes, a documented constant) and the tab is
   still on an authentication host with no navigation since the absence began,
   the extension re-issues the route in the same tab through the existing
   retry-route path. It never closes the tab or opens a second one.
4. **The reconcile pass never closes a sign-in surface that is attended, away
   or pending.** It repairs ledger and tab inconsistency after a worker
   restart and nothing else.
5. **The "defer the close while the operator is looking" rule is withdrawn.**
   The 2026-09-23 amendments above made a close that met an attended tab leave
   a tombstone for a later pass. A close that must wait for the operator to
   look away is the wrong close: it fires at the moment the operator steps away
   to finish a sign-in. A close now executes immediately or does not happen.
   *Amended 2026-12-11:* viewing needs an operator present. An active tab in
   a focused window of an idle or locked browser is not being viewed, and its
   close executes.
   This withdraws the deferral for every surface; the content-closing rule of
   2026-09-23 otherwise stands, and its guards remain pinned or moved-out
   cession.
6. **An operator who closes a sign-in tab gets no automatic replacement.** The
   daemon keeps the action open. Only an explicit open (`papio actions open`,
   the popup) or a sibling's entitled sign-in mints the next surface. When
   papio retires a surface the operator used (the action expired), a toast says
   why.

**Daemon side, defence in depth.**

- `surfaceClose` refuses `handoff_parked` with the structured outcome
  `not_eligible`, never a raw error, while the binding's claim is `bound`,
  `route_issued` or `navigated` and the authentication entry lease names that
  binding in state `reserved` or `human` inside its deadline
  (`internal/job/institutional_evidence.go:LiveAuthenticationEntryLeaseForBinding`,
  read-only, so asking never retires a lease). An old extension that still
  carries the timer therefore cannot close a live sign-in. An in-flight
  provider effect still vetoes first, exactly as before. Pinned by
  `internal/browser/surface_signin_presence_test.go:TestSurfaceCloseHandoffParkedRefusedWhileSignInLeaseLive`.
- The poll no longer re-offers a requires-auth handoff whose surface the
  operator closed (`internal/browser/bridge.go:operatorClosedSignIns`, built on
  `internal/job/claim_observations.go:OperatorClosedSurfaceJobs`). "Operator
  closed" needs no wire field or column. The job's newest materialization claim
  is `abandoned`, and the journal holds an applied `owner_closed` for its
  binding. The extension reports `owner_closed` only for a removal papio did
  not cause, and that contract is the whole discriminator. Close
  authorizations are not consulted: the daemon never learns that an authorized
  close executed, so an unused or expired token says nothing about who removed
  the tab. Applying `owner_closed` also retires the closed surface's own offer
  from `materializationOffered`, since a lingering offer would read as a new
  outstanding offer and lift the hold. An explicit open
  (`focusPending`), an offer already outstanding, and a sibling's entitled
  sign-in (`reofferPending`) lift the hold. A lease timeout or reconcile abandon
  writes no `owner_closed`, so those retirements keep the automatic re-offer
  after `internal/browser/bridge.go:retiredSlotIsCold`. Pinned by
  `internal/browser/surface_signin_presence_test.go:TestOperatorClosedSignInIsNotAutomaticallyReoffered`
  and `TestUnusedCloseAuthorizationDoesNotDefeatAnOperatorClose`.

No enum, frame or schema field changed. The extension needs no new
observation: `owner_closed` and `claim_abandoned` carry the distinction.

## Amendment 2026-12-25: a confirmed sign-in is shared without an article verdict

The daemon shared a sign-in with an institution's other papers only after
`entitled_landing`, which needs an adapter to classify the landed page as an
article. A route that stops at a resolver result or a database page never
produces one. Measured 2026-08-21 on one store: 209 walled papers returned from
the identity provider, and two `entitled_landing` records existed.

**Decision.** A completed sign-in is also shared when the library's own page
confirms the session afterwards
(`internal/job/shared_sign_in.go:SharedSignInPredicate`). Neither half is enough
alone. `auth_returned` still resumes nothing, and a keep-alive probe still
shares nothing without a completed sign-in.

*Confirmation and freshness.* All of these must hold:

- a paper returned from the identity provider (`auth_returned` from that paper,
  never the uncorrelated session frame) in the current browser holder
  generation, on any profile of the authentication claim;
- a decisive probe of the exact profile and revision was *observed* by the
  browser after the daemon received that return, and received less than 30
  minutes ago (Decision 2: evidence never crosses profiles). The extension
  stamps `session_evidence.at` with the time the page was read.

The sharing does not depend on the entry lease or on the tab of the paper that
signed in. Fresh probes keep it alive after that paper finishes.

*Revocation.* Both kinds of sharing (this one and `entitled_landing`) end on:

- a sign-out: the extension sends `session_evidence` `evidence=signed_out` when
  the resolver probe reads signed out, gated on `session_sign_out_v1`, and the
  daemon records it outside the throttle;
- a sign-in page (`browser.auth_pending`) that a paper of the claim met on the
  surface it still holds, until that paper returns and, for a confirmed
  sign-in, a probe follows that return. This is the 2026-10-14 item 2 rule: a
  library page that reads signed in does not prove that the publisher route
  passes;
- expiry: 30 minutes without a confirming probe, or a new browser holder
  generation.

*Recovery after a close.* The sign-in page is tied to the surface that met it.
Closing that tab abandons its claim, so it holds nobody back, and the waiting
papers proceed without reopening the dismissed one.

*Pacing: openings, not downloads.* While the sign-in is shared, a navigated
library or publisher surface no longer parks its siblings in the scheduler:
every paper of one library route has one safety domain, so the park rule held
the whole queue behind the first article tab. Openings stay one at a time. The
single effect permit covers route issue to navigation, and the extension's
one-unresolved-sign-in latch covers navigation until the page settles or a
download starts. Downloads run in parallel. Open-access domains keep the park
rule.

The daemon asks the sharing question again when it issues a route. A paper that
bound behind a sharing since withdrawn takes the free entry, so one paper meets
the sign-in page; if another paper holds the entry, the daemon releases the
claim and answers `not_eligible`.

*Explicit open.* An operator who opens a waiting paper by name gets that paper.
The paper that signed in is focused only while its entry is still `reserved`,
that is, while it waits at its sign-in. A `human` entry is superseded
(`operator_open`).

Admission, the held-elsewhere gate, the bind, the route, the claim request, the
scheduler, the queue diagnosis and doctor use one predicate. A dependent that
binds this way does not take the owner binding, and the entry is not marked
entitled. Each shared bind writes `browser.sign_in_shared` with the evidence
that allowed it, so papers per sign-in can be counted.

The probe that follows a sign-in arrives seconds after the sign-in's own
`session_evidence`, inside its 60-second window. The probe has its own window on
both sides, which each return opens again; a page read before the return does
not close it. A probe inside the other frame's window is recorded but does not
release parked work a second time.

## Acceptance scenarios

These are the scenarios that verify this decision. They are stated here, not in
a plan, so they cannot vanish.

1. **Old daemon, or the feature not negotiated.** Zero autonomous tabs for work
   that requires authentication. An explicit Open still works. No legacy path
   pre-opens a surface.
2. **Extension update.** Session storage is wiped and the fakes survive. Zero
   new groups or windows appear. Scaffolds are adopted or retained, and none
   closes without a one-use authorization. Re-offers create no duplicate claim
   surface.
3. **N institutional jobs on a cold session.** Exactly one sign-in tab exists
   per authentication claim, and the daemon parks the other N minus one. One
   successful login resumes all N on fresh routes, and the scaffolds retire. An
   owner closed without success creates zero new surfaces. Duplicate or late
   claim events, carrying an old holder generation or a lower ordinal, mutate
   nothing.
4. **Wake flood.** With four offers and the network down, zero tabs appear,
   because the probe precedes release. Once the machine is online and the probe
   passes, drives are paced.
5. **Navigation error and classify exhaustion.** The daemon commits the park and
   the scaffold closes. No authentication attempt is charged. No cancellation is
   emitted, because the tombstone is consumed. Exhaustion survives a worker
   restart.
6. **Operator-active parked tab.** It is never renavigated, and it is not
   closed while it is in front of the operator. Once it is not, and cold, it
   closes (amended 2026-09-23; the deferral was withdrawn 2026-10-14, and a
   sign-in surface is never closed this way).
   Pinning cedes it, and that survives a worker
   restart.
7. **Firefox below version 139.** Group identity degrades to the work window
   without silently becoming work-window ownership. A full event-page teardown
   occurs between every protocol step.
8. **Operator mid-sign-in, away from the browser** (amended 2026-10-14). The
   sign-in tab survives any absence. A navigation committed while the browser
   is idle (an approved MFA push) leads to `auth_returned` and the provider
   drive, with no close at any point. After a long absence the same tab is
   renavigated to a fresh route, and one tab exists throughout. An operator
   close leaves the action open and mints no tab until presence and an
   explicit open. A worker restart restores the sign-in with no close. The
   daemon refuses `handoff_parked` while the sign-in lease is live.

Live-only behaviour is deliberately not covered by any suite. Synthesized
activation is refused by extension gesture tracking, so a handoff smoke run
needs the operator surface and a real pointer click for an extension reload.

## Abort criteria

Stop and reassess, rather than starting another fix round, when any of these
holds:

1. A review round introduces a new defect of a class already fixed in an earlier
   round. That is the signature of accretion rather than convergence.
2. Two consecutive rounds fail to reduce the count of open findings.
3. Any unit of work exceeds roughly four hundred changed lines outside tests.
4. A fix requires weakening an invariant above.
5. A change requires widening the IPC response shape or the timing-only
   authentication frames. Skew is fail-closed, so such a change stops and is
   redesigned behind a new method or a negotiated feature.

## Working discipline

- One owner for the extension background module per unit of work. Two agents
  never edit it at the same time. Parallel work is allowed only across frozen
  contracts and disjoint surfaces: the daemon resolver and handler, protocol,
  schema and corpus parity, and the harness.
- Do not split the background module first. Most findings in the reverted
  attempt were design and integration defects, not collateral deletions, so a
  whole-file split is another large rewrite with no value. New transition logic
  goes into a small pure reducer with explicit inputs and commands.
- State an exact deletion manifest for every edit round, and check the diff's
  removed lines against it before review.
- Run the full suite. Per-file runs hid breakage repeatedly. A hang counts as a
  failure.
- Never weaken an assertion to make a test pass. A changed expectation needs a
  stated justification that names the mechanism which no longer exists.
- **Re-verify any document that gates work against the tree before honouring
  it.** This is recorded as a decision because it cost real time twice: a
  harness-gap list named four missing seams as the reason work could not
  proceed, and three of the four had already shipped. A blocker list ages
  exactly like a claim list, and only the claim list was being audited.

## Consequences

Protocol work for this decision lands at four-site parity: the Go validator,
the TypeScript parser, the JSON schema, and the fixture corpus, behind a
negotiated feature. The timing-only authentication frames are never widened.

The mechanism shipped across five units of work, from `b550a9d` through
`5b866d2`, plus later field-round fixes including `d6ef1df` for Decision 7 and
`f196ded`, which gates the materialization pipeline on the same connectivity
clause every legacy drive path already used.

Two named limits remain accepted, not resolved: the takeover boundary in
Decision 5, and the fact that field evidence from real institutional traffic,
rather than a green suite, is what confirms the invariants above hold in
practice.
