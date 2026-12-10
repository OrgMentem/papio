# Firefox and cross-browser contracts

Read this reference before work in this area. Paths in code spans and commands are repository-root-relative unless stated otherwise.

### Firefox / cross-browser extension
- Firefox MV3 has **no service worker** — background is a classic **event-page iife**
  (`build.ts` bundles `--format=iife`; a top-level `export` breaks it, and the build asserts
  against that). Needs `browser_specific_settings.gecko.id`. `manifest.json` is the single
  source of truth; `firefox/manifest.json` is generated from it.
- Firefox has **no `chrome.downloads.onDeterminingFilename`**, so download-path
  steering is unavailable. Diagnostic page captures do not use the downloads API:
  the extension sends the sanitized HTML over native messaging and the daemon stores it
  under its data directory on both Chrome and Firefox.
- **Chrome-only permissions:** `declarativeNetRequestWithHostAccess` (signed-viewer
  download rules) and `offscreen` (the agent's `save_pdf`: an offscreen document with no
  visible surface turns a PDF the page fetched into a blob URL for the job's download,
  because an MV3 service worker has no `URL.createObjectURL` and a `data:` URL above
  2 MiB fails). `build.ts` drops both from `firefox/manifest.json`, builds
  `dist/offscreen.{html,js}` for Chrome only, and agent actions v2 is not advertised
  on Firefox.
- **`cookies` is requested on both browsers.** The stale identity-provider page
  rule (`extension/src/background.ts:clearStaleIdentityProviderCookies`) makes the
  same `getAll`/`get`/`remove` calls on each; only the tab's store differs (Chrome:
  `cookies.getAllCookieStores`, Firefox: `tab.cookieStoreId`). Both need host
  permission for the cookie's host, which Firefox grants at runtime only.
  Firefox with first-party isolation refuses the call without
  `firstPartyDomain`; the rule then re-issues without removal, as before.
- Firefox treats MV3 `host_permissions` as **runtime opt-in** — the options page must let
  the user grant them (Chrome grants at install). Same gecko id (`papio@orgmentem.com`) as
  the Web Store build, so the native host `allowed_extensions` matches.
- **Firefox acknowledges native downloads only through the ADR-0029 agent path.**
  Without `onDeterminingFilename` a file cannot be steered into `papio/<job>/`,
  so broad tab/host download correlation stays disabled on Firefox and click
  adapters stay human-assisted there by design. The narrow exception is a
  `native_click_adoption_v1` reservation held under a generic-drive permit:
  the browser reserves one native download before dispatch and admits it only
  on an unambiguous fresh download with the exact original article referrer.
  Don't "fix" a Firefox click adapter by widening generic correlation; the
  daemon would acknowledge a file it can never adopt. The same reservation is why
  Firefox keeps the v1 agent loop (one document, one control id): agent actions v2
  crosses origins and opens child tabs, which breaks the exact-referrer match. The
  extension adds `agent_actions_v2` to `hello` only when the browser is not Firefox
  (`extension/src/background.ts:agentActionsV2Negotiated` checks the same), so a
  Firefox job never gets a v2 decision. Enable v2 on Firefox only together with a
  download-ownership rule that survives a cross-origin step.
- **Tab-group handoff now runs on Firefox 139+ (`tabGroups` API), not just Chrome.**
  `build.ts` keeps the `tabGroups` permission in `firefox/manifest.json`; the bridge
  is dep-driven (`chrome.tabGroups`/`chrome.tabs.group` runtime-detected), never gated
  on Chrome. `strict_min_version` stays **`128.0`** on purpose — Firefox 128 is the ESR
  papio's institutional/library users run, and on FF < 139 `handoffSurface()` degrades
  tab-group mode to the work window at runtime. **Don't bump the min-version to silence
  `web-ext lint`'s `INCOMPATIBLE_API` warnings for `tabs.group`/`tabGroups.*`** — those
  are expected (static analysis can't see the runtime guard), lint still exits 0
  (0 errors), and bumping would drop every ESR user to no tab-group handoff.

