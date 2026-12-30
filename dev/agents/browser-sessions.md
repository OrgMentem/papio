# Browser sessions and arbitration

Read this reference before work in this area. Paths in code spans and commands are repository-root-relative unless stated otherwise.

### Browser sessions & holder arbitration
- **Only one connected browser holds the bridge; the rest poll as pending.** Two browsers
  with the extension installed (the user's Chrome and a dev harness) will trade the slot —
  every service-worker restart re-claims it or is denied (`denied: session held by …` in
  the daemon log), and offers/captures route **only** to the holder, so a harness can
  silently steal the user's session. `papio browser use <id-prefix>` pins a chosen session
  (the demoted one stays pending and keeps polling); `papio browser sessions` lists them.
- **`dev_reload` is the one disconnect that is not a departure, and the bridge reserves the
  slot for it.** A reload tears down the native port, so `release` nils the holder and the
  ordinary succession path (`Sync`, `previous holder disconnected`) would hand the slot to
  whatever sibling browser is polling — measured at **4 of 5 reloads** with one idle sibling
  connected. The reloaded extension's fresh hello is then *denied* against the now-live new
  holder (`handleHello`'s `holderAlive && !sameSession` branch), so the browser you are
  developing in ends up pending with `session_busy` (every feature-gated surface failing
  closed, per the next bullet) and every later `papio browser reload` targets the **sibling**.
  `devReloadReservation` (10s, set when the frame goes on the wire, cleared by any hello or
  explicit `promote`) keeps the slot vacant for the browser that is coming back; the CLI
  additionally fails when an already-known session id captures the slot, because "holder
  changed" alone was reporting that theft as success. Three invariants to preserve if you
  touch this: an ordinary disconnect with no reload latched MUST still promote a sibling
  immediately; the reservation MUST stay bounded, or an extension that never comes back
  strands the bridge forever; and the latch MUST be dropped when its session stops holding
  the bridge (`promote` clears it), or it fires on a later promotion and restarts a browser
  long after its command was reported failed.
  The reservation is keyed on **time, not identity**, and that is a known limit rather than
  an oversight: a sibling whose own worker restarts inside the window arrives as a brand-new
  session id too, and nothing on the wire distinguishes it from the extension coming back —
  the reloaded extension would have to echo the `reload_id` on its `hello`, and `hello` is
  the frame least worth breaking. The CLI closes the gap by observation instead: a sibling
  that restarts necessarily **loses its old session id**, so a pre-reload session
  disappearing means the new holder cannot be attributed, and the command says so rather
  than claiming success. Note the consequence for `RequestDevReload`: it is idempotent while
  a latch is un-emitted (the IPC server answers calls concurrently, and overwriting handed
  the first caller a `reload_id` that was never delivered), but a request after the emit
  mints a new one.
- **A pending identified hello is acknowledged with an explicit role before it is
  refused holdership.** `handleHello` answers a denied identified hello with a
  `hello_ack` whose role is `pending`, then one `session_busy` error frame. The
  acknowledgement gives that session the daemon feature list without granting it
  holder work. The extension can therefore serve the holder-independent surfaces
  that `bridge.go` admits while it keeps offers, handoffs, materialization, effect
  retries, and other holder-routed work disabled. `session_busy` remains the
  extension's holdership-loss signal and maps to its `session_elsewhere` display
  state. The extension treats that frame as a settled answer, so requests fail fast
  instead of burning the 5s hello wait. A legacy empty-session hello never becomes
  pending: it keeps last-hello-wins behavior in both directions. A **claim-demoted**
  holder keeps its negotiated features and only loses offers and handoffs, so
  `daemonNegotiated()` — not `connectionStatus === "connected"` — gates capabilities.
  It learns it was demoted from the one-shot `demotedNotice` frame `Sync` sends after
  `promote()`, because a hello-time takeover drops the old holder (next poll →
  `expected_hello`) while a claim keeps it as pending.
- **Read a refused capture precisely.** `busy` = the holder's handoff drive slots are
  occupied by real work; `not_permitted` = the provider host grant is missing;
  `nav_failed: browser session disconnected …` = the transport teardown above, not a
  provider problem.
- **"Offered" is not "driving".** A `job_accept` with `disposition: "queued"`
  gives up the drive slot. With `yield_offer_id`, a worker can keep the tab
  while it waits for site permission. Do not assume that the tab closed or
  that a new offer is necessary. The daemon tracks ordinary queued offers in
  `queuedOffers`. A requires-auth offer that reaches a worker without
  release evidence (after a reload,
  say) becomes a tabless `engagement_required` park, and with `handoff_link_v1` the
  extension keeps no URL for it; the extension's own evidence drain skips it by design,
  so only a daemon re-offer moves it. Any daemon rule that assumes an offered job carries
  itself forward must check `queuedOffers` — the session-evidence sweep's source
  exemption in `reofferInstitutionalSiblings` did not, and stranded the only waiting
  paper after a sign-in until `papio actions open`.
- **`requires_auth` is always on the wire. `false` skips the initial sign-in gate.**
  A LibKey handoff starts with unknown authentication. It does not prove open
  access. A login wall changes the gate; delivery evidence determines the access basis.
  `JobOfferPayload.RequiresAuth` and `InstitutionalCandidateOfferPayload.RequiresAuth`
  (`internal/protocol/protocol.go`) have no `omitempty`. The value comes from
  `internal/browser/bridge.go:handoffNeedsSignIn`: the handoff's own `RequiresAuth`,
  or true for a document-delivery retrieval, whose stored flag is false although it
  opens the institution's request portal. An absent field means an older daemon, so the value is unknown
  and the extension keeps its old admission. An explicit `false` passes
  `extension/src/background.ts:hasHandoffReleaseEvidence` with no resolver evidence,
  prior landing or presence change, so the offer is driven when a drive slot is free;
  slot, effect, cooldown and lease checks stay. On the daemon side, `institutionalBind` skips sign-in arbitration for any
  handoff with `!RequiresAuth`, not only open-access ones. Measured cost of the old
  rule (`dev/live-cohort.md`, "Signed-in pass over the kept run"): a no-sign-in
  handoff waited six minutes until a person signed in to the library discovery site.
- **An institution's sign-in entry is released at once when its owner dead-ends,
  and every release records why.** All changes of an entry from reserved or human to
  expired go through `internal/job/authentication_claim_release.go:releaseEntryLeasesTx`,
  which writes `browser.authentication_claim_released` (`reason`, `state`, `bound`,
  `effect_in_flight`, `waiting`) on the owner job in the same transaction;
  `browser.authentication_claim_reserved` marks the start of an occupancy. Sum the pair
  to count what a hold cost. Before this, a refusal page reported as
  `browser.auth_pending` held the next job for 30 minutes (same live-cohort section).
  - **What releases.** The current holder sends, for the owner job: `provider_outcome`
    `no_entitlement`, `ui_changed` (a detail without "captcha" or "security"),
    `cancelled` or `rate_limited`, or `claim_observation` `owner_closed` with the
    owner's `binding_id`. An outcome release is fenced on the owner job, because a
    provider outcome carries no binding; `owner_closed` is fenced on the binding.
    `agent_gate_v2` releases nothing. The poll also retires the entry of an owner that
    moved to `resolving` or `retry_wait` (`RetireDepartedAuthenticationEntryLeases`).
    `validating`, `fetching` and `needs_review` are not exits: each can return to
    `awaiting_human` with the sign-in tab still open. The two-minute cold-slot wait is
    gone: admission reserves an expired entry at once for one waiter and parks the
    others. A paper the operator opened by name goes first, but only for at most two
    minutes from the first poll that deferred to it, so an undelivered focus frame
    cannot park an institution.
  - **What holds.** An entry whose surface still holds an institutional effect keeps
    its binding on the expired row, and reserve refuses every replacement until the
    effect settles. A holder fence (daemon restart) also keeps the tab's binding: the
    entry waits for the browser's handshake `institutional_reconcile_request`, at most
    `FencedSurfaceReconcileBound` (two minutes). A complete reconcile that omits the
    binding, or that tab's `owner_closed`, frees it; one that lists it extends the
    hold to `StrandedBoundEntryGrace` (30 minutes). A reconcile counts as complete only
    below 32 bindings with no full page earlier in the holder generation, because the
    extension pages longer lists by 32. An entitled sign-in is not released by the
    owner's own exit. A sign-in shared because the library's page confirmed it
    (`internal/job/shared_sign_in.go:SharedSignInPredicate`) does not depend on the
    entry: the entry is released then and the sharing goes on.
    `wall_observed`, `login_started`, `mfa` and `challenge` reports renew the owner's
    claim too, but only from the surface that holds the entry; a report from another
    binding is `rejected`. A repeated `wall_observed` for the same occurrence with a
    higher `event_ordinal` renews again, but only while the claim has not lapsed, so a
    tab that stays on a real sign-in page must keep reporting inside the action expiry
    (default 1800 s). The extension does: `renewSignInWalls` runs from the one-minute
    keep-alive alarm and sends a binding-fenced `wall_observed` at most every five
    minutes (`SIGN_IN_WALL_RENEWAL_MS`), and sooner, at a third of the time left, when
    the `lease_until` of the last `claim_observation_ack` is closer. It persists the
    occurrence and next ordinal from each ack, so a restarted worker renews under them.
    It renews only while the job is `auth_pending` and its page tab still shows a
    sign-in page, and stops when either ends.
- **The extension's sign-in wait, as built.** A page is a sign-in page by its URL
  (`extension/src/keepalive.ts:isAuthenticationURL`: identity-provider host labels and
  hosted domains, or identity-provider endpoint paths), or by what the `agentPage`
  observe call reports (`pageShowsCredentialField`; an unreadable page counts as no):
  a visible password field; on a login-like path of another host (`isSignInPathURL`),
  a username field in a sign-in form; anywhere, a page whose only form is a username
  field and a submit (`username_only_form`). Search, newsletter and alert forms do not
  count. A one-time code field, a phone approval prompt on a sign-in page
  or a sign-in challenge still requires the person.
  A redirect notice needs the three-second quiet check even after the page loads.
  All waits enter through `enterSignInWait`. The wait ends only when the tab has
  settled on a page that is neither a sign-in page nor the redirector: its load
  completes, or no further top-frame commit follows for `SIGN_IN_SETTLE_MS` (3 s), and
  the page shows no credential field (`onSignInCommit` → `settleSignInPage`). Keep the
  settle rule: a redirect relay that ended the wait would send `auth_returned` while
  the person still signs in, and the daemon could admit a second sign-in tab. A refusal
  page ends the wait at load and goes to the v2 loop, not to a wait; a second
  identity-provider hop or a publisher credential form keeps it. `auth_pending` is
  durable, so a restarted worker keeps the wait without opening a second tab. A
  sign-in in a child tab keeps the claim binding on the job's own tab (`claim_tab_id`);
  the wait reads the child (`page_tab_id` in the sign-in record), and when it ends
  there the child becomes `job.tab_id` and its landing is classified. A child closed
  on the sign-in page sends `owner_closed` under the parent's binding. Pages kept for
  a person other than sign-in (challenge, consent, payment) send no release and no
  renewal, and their claim lapses at its deadline.
- **Arbitration state is `b.mu`-guarded except what adoption must read.** Adoption
  ingestion (`ingestAdoptedFile` and everything under it) runs without `b.mu` by design,
  because it does file I/O and `b.mu` must never be held across that (TCC). Yet
  `weighArtifact`/`commitArtifact` fence the winner on the holder generation. So
  `sessionArbitration.epoch`, `Bridge.materializationGenerationUnavailable` and
  `sessionArbitration.status` are atomics; every other arbitration field (`holder`,
  `pending`, …) and the reoffer maps (`offered`, `queuedOffers`, `reofferPending`) are
  read only under `b.mu`. `reofferQueued` is the one reoffer map that commit paths write,
  under its own leaf lock `reofferQueueMu` (taken after `b.mu` when both are held, never
  the reverse). A new field that adoption must read needs the same atomic treatment.

