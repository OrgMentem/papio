# Extension pages, worker lifetime and reload

Read this reference before work in this area. Paths in code spans and commands are repository-root-relative unless stated otherwise.

### Extension page paths & MV3 worker memory
- **Every extension page ships under `dist/`, so a page path must be DERIVED from the
  manifest's declared popup, never written root-relative** — a bare
  `getURL("materialize.html")` renders `ERR_FILE_NOT_FOUND` in every deployment, and
  unit tests cannot catch it (the fake `runtimeGetURL` resolves any string). Guarded by
  `rule://extension-page-path-derived`.
- **Anything gated on a worker-memory `Map` silently stops working ~30s after the last
  event, because MV3 sleeps the service worker.** `claimGrants` is the load-bearing
  example: `owner_closed` was gated on `claimGrants.has(job_id)`, so an institutional
  sign-in tab abandoned *after* the worker slept — the common case, not the edge —
  reported nothing. The daemon then held the claim in phase `navigated` until its
  30-minute lease expired, and every sibling job at that institution parked tablessly
  and silently (`handoff.opened` recorded, no surface, no message): the stranded
  sign-in the surface-lifecycle work exists to prevent, arriving by a different route.
  The durable `SurfaceBirthRecord` ledger entry is the state that survives a worker
  death (and a browser restart), so claim identity lives there and `onTabRemoved`
  falls back to it. When adding a new observation or effect, ask which side of that
  boundary its identity lives on; `navigation_error`'s durable-marker path and
  `enqueueRestartRecoveredObservation` are the shape to copy. Note the generation fence
  that makes this safe: `claim_observation_apply.go` rejects a frame as stale only when
  `FrameGeneration != Generation` (the daemon's current holder epoch), and the extension
  stamps every drained observation with `lastKnownBrowserHolderGeneration` from the
  fresh `hello_ack` (`background.ts` `drainObservationOutboxBatch`), so a
  restart-recovered `owner_closed` is applied rather than rejected. The lease's own
  `BrowserHolderGeneration` is compared on NO path (removed in 2d4eec3d: a browser
  reconnect between arbitration and sign-in bumps the epoch, and requiring equality
  rejected every later observation for that login) — do not re-add it to
  `wall_observed`/`auth_returned`/`entitled_landing`.
- **A live smoke run is not optional for this subsystem, and synthetic input cannot do
  it.** Both defects above passed a green 1,211-test suite and were found in one pass
  against a real browser. But an OS-level accessibility `press()` on the popup's own
  **Open** button produces no tab and no state change — extension gesture tracking does
  not accept synthesized activation, the same fact already recorded for CDP's
  `userGesture`. Drive handoffs from the trusted operator surface instead:
  `papio actions open --job <id>` (`--dry-run` first to see the route), and read ground
  truth from the store — `sqlite3 <data-dir>/papio.db` on `materialization_claims`
  (phase, `tab_id`, `lease_until`) and `claim_observation_journal`. A claim whose
  `tab_id` no longer exists, beside an empty journal, is this section's second footgun.
  `papio jobs show <id>` timestamps the daemon's side of the same story.
- **Verify an extension reload actually happened — `papio browser sessions` must show a NEW session id.** A reload tears down the native port, so the daemon logs `browser session <id> disconnected` and the next id differs. This is not pedantry: an accessibility `press()` on chrome://extensions' own **Reload** button reports success and silently does nothing (same synthesized-activation limit as the popup button above), so a whole smoke run can be spent measuring a stale build while believing the fix is loaded — including "adoption survived a reload" conclusions drawn from a reload that never occurred. A page whose URL lacks the `dist/` prefix is the other tell that the running bundle predates the page-path fix. `papio browser reload` is the way to reload: it relays one `dev_reload` frame over the connection the browser already holds; the native host delivers it inside its 2-second poll (`internal/nativehost/host.go:46`); the extension calls `chrome.runtime.reload()`; and the command then WAITS and reports the new holder session id, so the verification is no longer a ritual a human can forget. A real pointer **click** at the Reload icon's screenshot coordinates (`window.click(x, y)`) remains the fallback when no daemon or no connected extension is available. By design the extension declines `dev_reload` unless `chrome.management.getSelf()` reports `installType === "development"` — `chrome.runtime.reload()` on a store-installed copy re-reads nothing and only restarts the worker.

- **The agent has two loops, chosen once per attempt.** `startAgentFallback` runs
  `runAgentLoopV2` when the daemon returned `agent_actions_v2` and the browser is not
  Firefox (`agentActionsV2Negotiated`), else the unchanged v1 `runAgentFallback`. The v2
  page functions live in `extension/src/agent-page.ts` (`agentPage`, one request type
  per op: `observe`, `click`, `type`, `select`, `scroll`, `link`, `pdf_begin`,
  `pdf_chunk`, `pdf_end`); v1 keeps `extension/src/agent-dom.ts`. Both are injected with
  `chrome.scripting.executeScript`, so each function must stay self-contained:
  `extension/test/agent-page.test.ts` rebuilds `agentPage` from its source text with
  `new Function`, and an import or a module-scope reference fails there. Page state
  lives on one isolated-world global, `globalThis.papioAgentPage`. Every page call
  has a deadline (`AGENT_V2_CALL_MS`); a page that never answers ends the attempt
  and frees the drive slot instead of holding it. The worker keeps no v2 loop state
  across a restart beyond the existing `agent_fallback_attempt` latch: a restarted
  worker settles the exact drive epoch, sends `authority_lost`, and repeats no
  action. Navigation watches (`agentV2Watches`) come from `bindWebNavigation` and
  `tabs.onUpdated`; an operator commit (typed address, bookmark, unrequested
  back/forward) ends the attempt.
- **`save_pdf` uses an offscreen document, and it must be closed.** An MV3 worker
  has no `URL.createObjectURL` and a `data:` URL above 2 MiB fails, so the worker
  sends the page's PDF bytes in 1 MiB base64 chunks to `dist/offscreen.html`
  (`extension/src/offscreen.ts`, handler in
  `extension/src/offscreen-save.ts:offscreenSaveHandler`, which accepts only this
  extension's own sender, in order, up to `AGENT_PDF_MAX_BYTES`, starting `%PDF-`).
  It returns a blob URL; the worker downloads it and owns the download by its id.
  Saves are serialised (`offscreenTail`), one document at a time. The worker revokes
  the blob and closes the document when the download ends, on any failure, or after
  `AGENT_PDF_SAVE_HOLD_MS`, and `start()` closes a document a dead worker left. The
  path is derived from the popup path (`OFFSCREEN_PAGE_PATH`), per the `dist/` rule
  above. The viewer download rule stays off for agent jobs (`ctx.agentLoops`), so
  `save_pdf` is the one mechanism for an agent job's PDF tab.
- **The sign-in wait lives in durable state, not in worker memory.** A wait starts
  only through `enterSignInWait` and is the job's `auth_pending` status plus its
  sign-in record (`extension/src/signin-surface.ts`: `page_tab_id`, `renewed_at`,
  the renewal occurrence and next ordinal from the last ack, the lease seen) and the
  job's `claim_tab_id`. So a restarted worker still ends the wait when the tab
  settles off the identity provider (`onSignInCommit`, `settleSignInPage`: load
  complete, or no commit for `SIGN_IN_SETTLE_MS`), and `renewSignInWalls` resumes
  renewals from the keep-alive alarm under the acknowledged occurrence and ordinal.
  The in-memory maps (`signInPageTabs`, `wallRenewedAt`, `wallLeases`) are
  caches of that record. Rules for which pages count as sign-in are in
  [Browser sessions](browser-sessions.md).
- **A dead identity-provider page gets one re-issue; a stale-request page
  loses its host's session cookies first.** The worker can retry a confirmed
  stale request even if the sign-in starts there. Other errors require prior
  progress and a readable failure page with no prompt. `reissueDeadSignInPage`
  tries once per sign-in occurrence; the durable `signin_dead_reissued` marker is the
  once-only latch. While the worker still holds the offer URL, a
  stale-request page is re-driven through it instead (`redriveStaleHandoff`).
  Immediately before either navigation, `clearStaleIdentityProviderCookies`
  removes cookies only when every condition holds: the tab, read then, still
  shows a confirmed stale request (an identity-provider page that
  `detectAuthFailure` names `stale_sso`, with "stale request" in its title;
  a generic error or dead page keeps every cookie); the cookie's domain is
  exactly that host and the browser marks it `session` (persistent cookies,
  a parent domain's and other subdomains' cookies, and a cookie with a
  missing or contradictory flag stay); `cookies.get` with the removal's own
  details, immediately before, answers that same cookie (name, domain,
  host-only flag, path, session flag, store and partition), because
  `cookies.remove` selects by address and name; and the tab still shows the
  stale page just before the removal, so a sign-in the person starts
  meanwhile keeps the rest. It works in the tab's cookie store (Chrome: the
  store from `cookies.getAllCookieStores` that lists the tab; Firefox:
  `tab.cookieStoreId`), at most once per sign-in occurrence across both
  paths (the durable `signin_cookies_cleared` marker, cleared with the other
  sign-in route fields when the tab settles off the identity provider). It
  never touches a provider, adapter or library host, skips removal without
  host permission for that host, counts only removals the browser answers
  with a cookie, and a failed removal never blocks the navigation. It logs
  the count only. Without it an identity provider with an old session
  cookie answers every re-issue with the same stale page (ADR-0028,
  amendment 2026-12-11).

## Current reload procedure

- `make dev-deploy` builds both extension bundles before swapping the binary, restarts the daemon and native host, and attempts `papio browser reload`. The Makefile tolerates reload failure; a successful deploy does not prove the browser loaded the new bundle.
- The connected extension must report version 0.15.0 or newer. An older loaded bundle needs one manual rebuild/load before it understands `dev_reload`.
- The extension must report `installType === "development"` through `chrome.management.getSelf()`. Missing support, lookup failure, and every other install type refuse the reload. A store-installed copy does not load local build files.
- The command reloads the current holder by default. Use `papio browser sessions` to inspect the target; `papio browser reload --session <id-prefix>` selects a session and promotes it when pending. Read [session arbitration](browser-sessions.md) before changing the holder.
- The default wait is 15 seconds. Success reports a new holder session and `reconnect_verified`; `--timeout=0` only sends the request and proves no reconnect. A timeout does not establish installation mode. Concurrent sibling reconnects prevent attribution.
- When no daemon or connected extension is available, use the browser's reload control and verify a new session afterward. Chrome uses `chrome://extensions`; Firefox uses `about:debugging` → This Firefox → Reload. A synthesized accessibility press can report success without reloading.
- Moving the checkout changes the Chrome extension ID of an unpacked load. The manifest has no `key`, so the ID is a hash of the absolute folder path (`internal/cli/initcmd.go:chromeUnpackedID`). Chrome drops an unpacked extension whose folder is gone, with its settings, host grants and storage, and the native-host manifest still allows only the old ID. `papio doctor` then reports only `extension has not connected since daemon start`. Recover in this order: set `[browser] extension_id` to the new ID (`papio init --extension-id extension` computes it), run `papio native-host install`, load `extension/` unpacked again, then restore the options page (tab location, terms, keep-warm, host access) by hand. Verify with `papio browser sessions`.

Evidence: `Makefile:132-158`; `internal/cli/browser.go:138-249`;
`internal/browser/bridge.go:142-144,951-969`;
`extension/src/background.ts:16820-16846`. The older manual-only statement in
`Makefile:99-100` conflicts with the executable recipe. This documentation change
does not edit the Makefile.
