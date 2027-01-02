# Changelog — browser extension

All notable changes to the *papio* browser extension (Chrome/Firefox MV3,
`extension/`) are documented here. The extension is versioned and released
independently of the daemon: its version lives in `extension/manifest.json`
(and must match `extension/package.json`), and a release is cut with an
`ext-v<version>` tag. Daemon/CLI changes live in the root `CHANGELOG.md`.

A change that spans the native-messaging protocol appears in **both**
changelogs — each file describes the behavior change visible to users of that
artifact.

History before 0.3.1 was recorded in the root `CHANGELOG.md` (the extension
and daemon shared a version stream through 0.3.0); see its `[0.3.0]` section
for the full pre-split extension history.

## [Unreleased]

### Fixed
- In delegated mode, *papio* can open the next paper from the same
  library while you are away. After the browser returns from sign-in,
  *papio* must confirm that it downloaded the first paper's PDF and check
  separately that the library session is still active.
- When you return to the browser, the extension rechecks papers waiting
  for sign-in. A delayed reply can no longer undo a sign-out.
- A stalled PDF save no longer holds up the next paper. After a
  disconnect, the extension checks the original download instead of
  starting another save.
- On JAMA Network, the extension recognizes library access and selects
  the full-text PDF for the requested DOI.
- If a site check stalls, the agent can take over. When a click leaves
  the page unchanged, the agent can try a different link.
- After a PDF link fails, the agent can try another route instead of
  immediately requesting the same file again.
- A paper that waits for your return checks again if you came back
  just as it entered the queue.
- If a publisher's sign-in server or OpenAthens shows an error page, the extension
  retries the route once. If the page fails again, the paper keeps its tab
  and the extension stops holding back other papers from the same library.
  A matching daemon then lets the next paper start.
- If Chrome closes a paper's tab because the link opened straight into a
  download, the extension no longer cancels the paper. It waits for the
  download to finish.
- One publisher's security check no longer strands other papers that open
  through a DOI link. They wait for it, then continue in their own tabs.
- The agent no longer gives up on a page that offers the paper's PDF. It
  checks the page again, then tries the file once itself. If it still
  stops, the message says whether the page offered a file.

### Added
- **Prepare the next tab.** While one paper downloads, the extension can
  check whether a page at another site has loaded. It checks the page
  again before it acts. Downloads still run one at a time.
- **Check which extension is running.** The extension reports its build
  revision and can tell a matching daemon why a paper waits in the queue.
  It sends no page text with that reason.
- **Resume after sign-in.** The extension checks for a missed return after
  it wakes. It leaves code prompts and phone approvals to you.
- **Break navigation loops.** When clicks keep returning to the same pages,
  the agent can try another link instead of repeating those steps.
- **Review missing site access before retrying.** In Settings, select the
  publisher sites you want to allow. The extension remembers missing sites
  in this browser even after a job ends.
- **See where the browser stopped.** With a matching daemon, `papio jobs get`
  reports the last browser check or model decision without copying page
  text into the diagnostic.
- **Keep other papers moving while a site needs access.** The blocked
  paper keeps its tab for recovery. The extension releases its own slot
  and tells a matching daemon which offer can give up its place.
  Look for `handoff_permission_yield_v1` in `papio browser sessions --json`.
- **Ignore late sign-in events from an old tab.** A redirect no longer
  sends a paper away from a publisher page that needs site access.
- **Stay on the article after library sign-in.** If the publisher confirms
  access to the requested article, *papio* looks for the PDF there instead
  of opening the library link again.
- **Resume a paper after the browser worker wakes.** The extension checks
  queued papers, interrupted browser steps and unfinished sign-in checks when
  it reconnects. It does not repeat a step with an uncertain result.
- **Recognize access through your library.** With a matching daemon,
  *papio* can check a publisher’s visible access notice against the library
  name in your settings. A sign-in link or an author affiliation does not count.
- **Handle a SAGE PDF that opens without article text.** On supported PDF
  links, *papio* checks the requested DOI before it starts the download.
- **Find the PDF on more article pages.** *papio* selects the article
  toolbar on JAMA Network and the desktop PDF link on APA PsycNet.
  It recognizes ACM and Wiley viewer links and checks the DOI on older
  Emerald and Taylor & Francis Online pages.
- **See which papers need site access.** The popup names the paper or
  shows how many papers need each site. Open Settings for more sites.
- **Paste a publisher link in Provider access.** *papio* shows only the
  hostname. Choose **Allow site** to request access to that HTTPS site.
- **Follow Get PDF from Primo.** *papio* follows a DOI link directly or
  through OpenAthens when the record and link match the requested DOI.
  It keeps the paper in the same tab.
- **Identify downloads that an adapter starts.** The extension reports the
  adapter and version for the exact download the browser returns. It does
  not credit an adapter just because you downloaded a PDF on the same page.
- **Find more full-text links.** *papio* recognizes renamed ProQuest links,
  EBSCO record pages, SAGE readers and Taylor & Francis ePub viewers.
  It prefers Download over View on Cambridge Core. On Ovid, it can read
  the PDF from the article page.
- **Restore site access from the popup.** *papio* checks access with the browser and remembers which sites had access before. You can allow just the site a paper needs. The extension keeps the paper open while it waits. After you allow access, it resumes in the same tab, even if the extension worker went to sleep.
- **Delayed library redirects no longer need another page load.** If the tab already shows the destination, *papio* checks that page for the paper.
- **Open papers through your library’s EZproxy.** *papio* waits when the
  proxy asks you to sign in. It tries the next route if the proxy refuses
  the destination. On supported publisher pages, *papio* follows the PDF
  link through the proxy.
- **Open a book chapter from its DOI.** The browser can follow chapter links
  on SpringerLink, Cambridge Core, Taylor & Francis eBooks and Oxford Academic.
- **Check a PDF before you accept it.** The inbox shows what you requested
  beside what *papio* found in the PDF. You can also select several stopped
  or stale jobs and retry them together. Both changes need a matching daemon.
- **Acquire a paper with a right-click.** Right-click a link to a DOI, a
  publisher article, arXiv, PubMed or PubMed Central, or a selected DOI, `arXiv:`
  ID, `PMID:` number or `PMC` ID, and choose **Acquire with papio**. A supplement link, a bare number or
  a selection that names two papers is refused, and nothing is sent.
- **Acquire the current page with Alt+Shift+D.** You can change the keys in the
  browser's extension shortcut settings. A short message in the page gives the
  result of both. A failure that the page cannot show appears as a **!** on the
  toolbar button, and the popup says what failed. An arXiv ID or a PMID needs a
  current daemon. This adds the `contextMenus` permission, which shows no
  install or update warning.

### Changed
- **One sign-in carries your other papers at that library.** The library check
  that follows a sign-in is now sent at once, so the matching daemon can release
  your waiting papers. They open one at a time: the next one waits until the
  page before it has settled. When your library's page reads signed out,
  *papio* now tells the daemon, which stops opening papers on the old sign-in.
- **The agent downloads a declared PDF file directly.** When a page marks a
  link as a PDF download, the agent's click, open or save on it starts one
  normal browser download of that file. It no longer opens the file in a new
  tab. Beside such a link, a tab or link that only says "PDF", such as one
  that opens the site's own viewer, is not shown to the agent as the PDF.
- **The agent no longer repeats an action that changes nothing.** History
  lines now say "no page change" when a page loads again unchanged. The same
  action on the same control that changes nothing three times ends the
  attempt. An attempt keeps at most one extra tab and closes the tabs it
  opened when it ends. A "Download PDF" button built as a link to the file is
  shown to the agent as a PDF link. An attempt is no longer cut off after two
  minutes, and its failure is no longer reported as the site adapter's.
- **A loading page is not a sign-in page.** When the agent reports a sign-in
  on a page with no sign-in form, the extension waits for the page to change
  and asks again, at most twice. If the page stays as it is, the paper waits
  for you, but your institution's next papers start.
- **A cancelled paper's tab closes in an idle browser.** A tab counted as
  "being viewed" whenever it was the active tab of a focused window, also with
  nobody at the computer, and then stayed open with no paper behind it.
- **The agent sees the controls that matter on a long page.** The page view
  now keeps form fields, dialog and banner buttons, PDF links and controls
  that speak of access, download or sign-in ahead of site navigation, and
  drops reference lists first. A hidden sign-in form in a collapsed or
  off-screen panel no longer stops the agent as a sign-in page.
- **A paper offered while another paper is being driven keeps its turn.** It
  used to be parked with "the daemon has not authorized a fresh browser
  attempt". The extension now waits for the lane and retries.
- **On Chrome, the acquisition agent reads the page and chooses what to do.**
  With a daemon that offers agent actions v2, the agent sees the page's visible
  text, its buttons, links and form fields, and where the tab is (host and
  path). It can click, type, choose from a list, open a link or go to an
  address on another site, save a PDF from inside its tab, scroll, wait, go
  back, or stop with a named reason. It takes over as soon as an adapter has no
  immediate answer: no adapter for the page, a page the adapter does not
  recognize, a download that did not start, or a download that returned a web
  page. It no longer needs the page to name the paper's DOI; the daemon's PDF
  identity check decides. One attempt can move across sites and into the one
  tab a page opens, which becomes the paper's tab. A cookie banner is a button
  the agent can dismiss. The agent never types into a password field and never
  clicks inside a challenge. A navigation you make in the tab ends the attempt.
  Firefox keeps the earlier agent.
- **A sign-in, challenge, payment or consent page stops the agent and keeps the
  tab for you.** Before, the earlier agent reported the page as changed, which
  closed the tab. Each stop is reported to the daemon with its reason.
- **What the agent sends to the daemon now includes page text.** Each
  observation carries up to 120 lines of visible text and up to 120 controls
  with their labels, states and a link's host and path. Addresses lose their
  query and fragment, also inside page text; e-mail addresses are replaced.
  Field values, password and card fields, and anything inside a challenge
  frame are never sent. The daemon passes this to the agent backend you chose.
- **New Chrome permission: `offscreen`.** When the agent saves a PDF from
  inside a paper's tab, the extension hands the bytes to an offscreen document,
  which has no visible surface, to make a local download address for the
  paper's one download into its folder. The document exists only while that
  save runs. It adds no install warning, and Firefox does not request it.
- **A paper that needs no sign-in starts at once.** When the daemon says a
  handoff needs no sign-in, the extension drives it as soon as a drive slot is
  free. It no longer waits for evidence of a library session, a page seen
  earlier, or your return to the browser; another paper waiting at a sign-in
  page does not hold it back. Measured 2026-12-10: such a paper waited six
  minutes until someone signed in to the library's discovery site. An older
  daemon that does not say keeps the earlier behaviour.
- **A refusal page is no longer treated as a sign-in wait.** A page counts as
  a sign-in only on an identity provider's host or sign-in address, or when it
  shows a password field, or a username-first sign-in form (a visible account
  or e-mail field on a login-like address, or a page whose only form is that
  field and a submit button). A search box or a newsletter field does not
  count. A publisher page whose address merely contains a word like "login",
  such as one saying your organisation is not recognised, now goes to the
  agent instead of waiting. A sign-in wait ends once the tab settles on a page
  that is not a sign-in page: the page finishes loading, or no other page
  follows within three seconds, and it shows no sign-in field. A redirect
  page between sign-in steps, a second identity-provider step, or a
  publisher's own sign-in form keeps the wait; a refusal page still ends it as
  soon as it loads.
- **A sign-in in a tab the agent opened continues there.** When that tab
  settles on a page after sign-in, the agent continues in that tab. Closing
  it while it still shows the sign-in page ends the wait, and the daemon is
  told the sign-in tab was closed.
- **A dead page no longer holds the papers behind it.** When the paper that
  holds a drive slot or your institution's sign-in ends without a PDF (refused,
  blocked, cancelled, its tab closed, or out of agent budget), the slot is
  freed and the next queued paper starts in the same pass, and the daemon is
  told so it can release the sign-in. Measured 2026-12-10: behind one such
  page, a paper opened four minutes later was first driven 26 minutes later.
- **A sign-in page someone is still using keeps its place.** While the tab
  still shows the sign-in page, the extension tells the daemon every five
  minutes, or sooner when the daemon's hold on the sign-in is shorter (at a
  third of the time left), so a long sign-in does not lose the institution's
  turn to another paper; once the tab leaves the sign-in page, it stops. A
  worker restart keeps the wait, opens no second tab, and continues the
  reports under the sign-in turn the daemon last confirmed.
- **A sign-in tab is no longer closed on a clock.** The three-minute drive
  timeout used to start when the tab opened, park the paper, detach the job and
  ask to close the tab; the five-minute reconcile pass then removed it as soon
  as you looked at another app, in the middle of an authenticator prompt
  (measured 2026-10-14). The model is now event-driven. A sign-in surface goes
  offered, open, attended, away and, on `auth_returned`, hands over to the
  provider drive. The drive timeout never applies while the tab shows sign-in,
  and restarts at `auth_returned`, so it measures the provider and not the
  sign-in. The reconcile pass never closes a sign-in tab you have not closed or
  taken over. A close that waited for you to look away is gone: a close runs
  now or not at all, and activating another tab retires nothing.
- **A new sign-in tab opens only when you are there.** A daemon offer for a
  sign-in creates no tab while the browser is idle or locked, or every window
  is minimized. It waits, durably across worker restarts, and opens when you
  become active or a window gains focus (or when you open it yourself).
  A paper whose institution has fresh evidence of a live session (a sign-in
  landing or a keep-alive check in the last 30 minutes) opens while you are
  away, because it should meet no sign-in page. If it meets one anyway, that
  one tab waits for you, and no other paper of that institution opens a tab
  until the sign-in is resolved; the library-site check alone does not open
  another. A sign-in that ends on the identity provider's error page is tried
  once more in the same tab.
- **A tab you close stays closed, and the paper stays open.** After you close a
  sign-in tab, *papio* reports it and does not open another until you ask
  (`papio actions open`, the popup). It no longer reports the close as a
  cancellation: the daemon moved the paper to `cancelled` on that report
  (measured 2026-10-20), so there was nothing left to open by name. Typing an
  unrelated address into a sign-in tab hands the tab to you.
- **Back after a long absence, the same tab is refreshed.** If you return to a
  sign-in tab untouched for 15 minutes (`SIGNIN_STALE_AFTER_MS`, above the
  measured 603 s p99 return latency) and nothing navigated while you were away,
  *papio* navigates that tab to a fresh route minted by the daemon. Nothing
  closes and no second tab opens. A push approved on a phone navigates the tab
  and counts as progress whether you are present or not.
- **The daemon's word that a sign-in is in progress holds the tab.** A sign-in
  that returned quickly (a warm identity-provider session) can land on a
  provider page that is not yet entitled, such as a one-click "Access through
  your institution" step. When the drive timeout then asked to park that tab
  and the daemon refused ("a sign-in is in progress on this surface"), *papio*
  re-asked every five minutes for hours and marked the paper as needing you.
  The refusal now puts the tab back into the sign-in lifecycle: the paper
  returns to its sign-in wait, the drive slot is yielded (durably), nothing
  asks again, and the next provider landing or your own close ends it as usual.
- When *papio* retires a sign-in tab you were using because the daemon ended
  its request, a toast now says why.
- The `idle` permission (no install warning; Chrome and Firefox), feature
  detected along with `tab.lastAccessed`. Without them presence is unknown, no
  offer is held back and no sign-in is ever closed except on the evidence above.
### Added
- **A page scan now finds PubMed Central articles.** Links to PubMed Central
  and Europe PMC article pages, and text such as `PMCID: PMC7000001`, become
  rows when the citation names no DOI, PMID, arXiv or OpenAlex ID beside them.
  A PubMed Central article page that declares no DOI is itself offered as a
  row; one that declares a DOI is still covered by the popup's Acquire. Needs
  a daemon that reads PMC IDs; with an older one these rows are left out.
- **The popup can switch on auto-fetch for new Zotero items.** When the daemon
  supports it and you have an enabled Zotero backfill watch, the popup shows
  **Auto-fetch new Zotero items**. It turns the watch's `--on-change` option on
  or off, and it never creates a watch. The option needs zotio 0.36.0 or later.
- **The history page lists the papers *papio* could not get.** **Couldn't get**
  shows them newest first, 25 at a time, each with the reason and what you can
  still do. **Show more** adds the next 25. Choose
  **I have the PDF** to give *papio* a file for that paper; it checks that the
  file is the right paper. The browser saves a temporary copy under
  `papio/supplied/` in your download folder and removes it after the check. Works
  in Chrome and Firefox. Needs the matching daemon.
- **The inbox can retry a stopped or stale paper.** A human action shows a
  "Retry" button when the daemon offers it: the paper's job stopped, or the
  action has waited past the daemon's staleness limit. If the daemon refuses,
  the row stays and shows the reason. Needs the matching daemon.
- **Get a paper by typing its identifier.** The popup and the inbox have a box for a DOI, PMID, PMC ID, arXiv ID, ISBN, OpenAlex ID, or a doi.org, arXiv, PubMed, PubMed Central or OpenAlex link. The paper does not have to be on the page in front of you. In the address bar, type `papio`, press Space or Tab, enter the identifier, and press Enter; the inbox opens with the result. The address-bar keyword is for Chrome and Edge only. The box appears only when the *papio* daemon supports it.
- **Decide many inbox rows at once.** Tick rows in the inbox, shift-click for a
  range, or press `x` on the current row, then use **Acquire**, **Dismiss** or
  **Reject** in the bar that appears. A new PDF revision clears the tick.
  A conflict leaves Undo available for every row of a bulk
  dismissal. An item that changed elsewhere is left alone and the others still
  apply. Accepting a PDF stays one at a time. An older daemon still works; it
  gets one request per item.
- **Create and manage watches in the inbox.** **Manage watches** in the Watch
  hits tab lists targets, tags, schedules and the last failure. Create, edit,
  run, resume and remove watches there. Enter one Zotero tag per line. If the
  hits change before you remove a watch, the inbox shows the new count first.
  With no hits, the tab now says whether you have no watches, no new hits, or
  a watch that is off. Needs the matching daemon; with an older daemon the
  page is unchanged.
- **Follow the citations of the current paper.** The arrow beside **+** in the
  popup now offers **Follow papers that cite this one**. It opens a filled-in
  watch form in the inbox and saves nothing by itself.
- **The popup says when *papio* is paused.** After `papio pause`, it shows since
  when, the reason if you gave one, and how to continue. The extension stays
  connected, and papers you open yourself still open. Needs the matching
  daemon.
- **Supplementary PDFs can come with the paper.** When the daemon's
  `[acquisition] supplements` setting is `"same_page"`, the extension reads the
  supplementary PDF links from an ACS or Science article page after the paper
  has downloaded, and downloads them one at a time into the paper's folder.
  Only links on the publisher's own site are taken, and only while the page
  still shows the requested DOI. The paper's tab may stay open up to two
  seconds longer. With the setting off, which is the default, no page is read
  for supplements. Needs the matching daemon.
- **Remove a wrong paper from the inbox.** An identity review and a job that
  reached the wrong paper now show **Remove**. After you confirm, *papio* deletes
  its history and temporary files, not delivered files. Needs the matching daemon; with an
  older one the button does not appear.
- **A handoff at the OpenAthens redirector is a redirect, not a sign-in
  page.** For an institution whose daemon config sets `openathens_domain`,
  *papio* opens the paper's DOI through
  `go.openathens.net/redirector/<domain>`. The redirector answers with a
  server redirect to the publisher's own sign-in start and then the article.
  The extension used to read that address as an authentication page, because
  its host contains `openathens`, and so would not learn it as a resolver and
  would flag it as a wall in every check that reads the address.
  `go.openathens.net` under `/redirector/` (https, default port, no userinfo) is
  now a hop. `login.openathens.net`, `connect.openathens.net`, every other
  `openathens.net` host and every identity-provider page remain sign-in pages.
  An extension that predates this change keeps the old reading. Measured with
  such a build: a handoff offered at the redirector, whose provider hosts name
  the redirector (the daemon always does this), still opens, charges no
  sign-in and reports no `auth_pending`, because the page is on the offer's own
  provider host.
- **The extension honours a signed adapter suspension from the daemon.** A
  suspended adapter revision stops automatic effects and falls back to
  assisted operation, and the popup says why. Once the extension has applied
  a suspension, it runs nothing automatic while the daemon's control state is
  missing or older than what it has seen. Needs a daemon with adapter control.
- **The article agent can take the one PDF link on a page that names no
  DOI.** Aggregator record pages (ProQuest, EBSCO, Informit) and some
  publisher pages state no DOI at all, so the agent stopped there. Now, on
  the first page only, when it carries no DOI claim of any kind and exposes
  exactly one explicit same-origin PDF link, the agent may click only that
  link: no navigation and no other control. A page that names a different
  DOI is still refused, and a page with several PDF links (search results,
  an issue, a book's chapters) stays refused. The downloaded file still
  passes papio's full PDF identity check before it can become the paper, so
  a wrong file parks for review instead of filing itself.
- **Firefox saves a publisher's one-time PDF link itself.** Some publishers,
  such as ScienceDirect, send a signed PDF only once: a second request returns
  a web page. In a tab *papio* opened for a paper, Firefox now keeps a copy of
  that PDF as the viewer receives it and saves it into the paper's `papio`
  download folder. The viewer still shows the PDF, the link is not requested a
  second time, and no helper program is needed. If the copy is incomplete, or
  the PDF opened before *papio* was watching the tab, *papio* saves nothing
  and asks you to use the viewer's **Download** button instead. Neither that
  notice nor **Send this PDF** on such a link tells you to open the PDF in
  Chrome any more. A viewer tab that the paper's tab opens stays armed while
  Firefox suspends the extension.
- **Allowing ScienceDirect also allows the host that serves its PDF.** The
  ScienceDirect switch in the options page, the popup's **Allow** button for a
  blocked ScienceDirect page, and **Allow all** now also ask for
  `https://*.sciencedirectassets.com/*`, and turning ScienceDirect off removes
  both. Without that host, neither Chrome nor Firefox let *papio* save the
  one-time PDF. If you allowed ScienceDirect before this version, its switch
  shows as off until you turn it on again.
- **New Firefox-only permissions: `webRequest`, `webRequestBlocking` and
  `webRequestFilterResponse`.** They let the extension read the one PDF
  response in *papio*'s own handoff tabs. The bytes go only to the local
  `papio` download folder and never leave your computer. Chrome keeps its
  existing download rule and asks for no new permission.
- **The daemon learns which saves are signed viewer PDFs.** Just before
  Firefox saves its copy of a signed viewer PDF, or when Chrome's download
  rule starts to save one, the extension sends a `viewer_capture` message
  with the adapter that matched the paper's page. `papio stats producers`
  then counts the paper as `viewer_capture` instead of `unknown`. The
  extension sends the message only to a daemon that advertises
  `native_viewer_download_v2`; an older daemon would refuse the message and
  end the session.

### Removed
- **Saving a Firefox viewer PDF through the daemon's macOS helper.** Firefox
  now keeps and saves that PDF itself, so the extension no longer asks the
  daemon to run the separately built helper, and no longer offers that save to
  the daemon when it connects. A save that an older version left interrupted is
  forgotten when this version loads it. With an older daemon that still has the
  helper set up, nothing changes except that the helper is never used.

### Fixed
- **Limit repeated waits on a publisher page.** Changes to page text no longer reset the limit of three waits.
- **Wait for PDF checks in the inbox.** The extension allows up to a minute for *papio* to suggest matching papers or confirm your choice.
- **Keep simultaneous downloads separate.** The extension uses the browser’s download ID to distinguish its own file from a file you save from the same page.
- **Choose the full text first.** On library pages with several services, *papio* prefers links that name the PDF or full text. It can still follow a matching Primo PDF after returning from Alma.
- **Resume a waiting queue after browser sleep.** Papers can proceed when the worker reconnects and regains control. A delay at one publisher no longer holds up unrelated publishers.
- **Recognize fast downloads.** The extension now tracks viewer downloads that finish before the browser returns their download ID.
- **Avoid repeated library redirects.** When a publisher sends you back to the library, *papio* no longer follows the same service repeatedly. A delayed retry leaves a newer sign-in page alone.
- **Keep the queue moving.** An article check that runs past its timeout no longer holds the queue after it finishes. If a second sign-in attempt ends on a confirmed error page with no controls, other papers can proceed without closing that tab.
- **Find site access at the top of Settings.** Choose All sites for automatic downloads or keep individual site permissions. The popup now links to both choices even when only one site needs access.
- **Continue with the next paper sooner.** The extension checks for pages
  that finished loading while it was busy. It can start another paper
  while a download awaits confirmation or a site waits for you to choose
  a library. A redirect alone no longer counts as a sign-in page.
- **Keep the library route after a wait.** When the library confirms
  access, the extension can use the account or sign-in link that *papio*
  sends again for a queued paper.
- **A page scan no longer fails on every page.** The scan code read a limit
  that does not exist inside the page, so each scan stopped with "Could not
  scan the page".
- **Revoking a provider in Firefox also revokes access allowed from the
  popup.** Access given with the popup's Allow button survived both the
  provider's switch and "Revoke all provider access". Access to your own
  library's address stays.
- **"Revoke all provider access" works in Chrome.** The button did nothing:
  Chrome refused the whole request because it named the Ex Libris hosts that
  every install includes. The button now revokes provider and all-sites access
  and keeps library access in Chrome: those two hosts and your library's
  address. If Chrome does not give that access back, the page says so.
- **Allowing access to a provider always resumes its papers.** If the
  extension's background worker was asleep when you allowed it, *papio* went
  on asking for access it already had.
- **A PDF you navigated away from no longer blocks the next one.** If the
  extension's background worker was asleep at that moment, *papio* kept
  waiting for the old PDF and refused to send another.
- **Closing a provider's sign-in tab always ends that sign-in.** If the
  extension's background worker was asleep when you closed it, *papio* missed
  the close and kept the paper waiting, which could hold up other papers from
  the same institution.
- **The *papio* tab group folds again after a sign-in.** It stayed expanded
  when the signed-in tab closed within five seconds.
- **Closing several papers at once shows one notice.** Two tabs closed
  together left two notice windows open, and *papio* could close only one. A
  page that never finishes loading holds up a notice for five seconds at most.
- **A tab you drag out of the *papio* group stays open.** In tab-group and
  in-window mode, after the browser had restarted the extension's background
  worker, *papio* took your whole window for its own and could close your tab
  with its paper.
- **A finished paper's tab closes in every window.** With papers in the tab
  groups of two windows, *papio* could close only those in the group it used
  last; the others stayed open for good.
- **A tab group that holds a tab you took over is left alone.** When *papio*
  has handed a tab to you, it no longer merges the "papio" group around that
  tab into its own group. Every other group named "papio" is still *papio*'s,
  so groups restored by a browser restart are merged and cleaned up.
- **Scanning a Cochrane review no longer lists its own sections as papers.**
  Language, section and PDF links were read as DOIs such as
  `…CD013850.pub2/full/en`, which no registry knows. They now name the review
  or nothing. A Cochrane address with a language in front is read correctly
  too.
- **A title with italics or subscripts matches its page.** Reference managers
  store titles such as "<i>Escherichia coli</i>"; the tags made *papio* report
  "Wrong paper reached" on the right page at providers it checks by title, and
  at any provider when the title was short.
- **A sign-in page is judged by itself, not by the address it returns to.** An
  organisation chooser or sign-in page whose return address contained a word
  such as "error" or "expired" (a "measurement-error-models" article) was
  reported as a failed sign-in, and *papio* could navigate away from it.
- **An article about CAPTCHAs or redirects is no longer mistaken for one.**
  A page whose text only mentioned a "redirect loop" or "verify you are human"
  was treated as a security check: *papio* asked you to clear a check that did
  not exist and paused that provider for ten minutes. On a page that carries
  citation metadata, only a challenge title or a real challenge widget counts.
- **A sign-in that ends on the identity provider's "stale request" page now
  recovers.** Some identity providers show that page after a completed
  sign-in when their own session cookie is old, and every later sign-in then
  failed the same way until you cleared that site's cookies by hand. When
  *papio* meets that page in its own sign-in tab, it now removes that one
  identity-provider site's session cookies, then opens the sign-in route
  again once. Only a page that says "stale request" does this; another error
  page keeps every cookie. Saved (persistent) cookies, other sites and the
  rest of the institution's domain keep their cookies, and a sign-in you
  start meanwhile stops the removal. It needs the new `cookies`
  permission and access to that site (for example the **All sites** option);
  without that access *papio* opens the route again as before.
- **Browser navigation failures survive worker restarts and storage
  errors.** New errors no longer overwrite stored failures before the
  extension reads them. The extension keeps each failure until it has safely
  queued the report to the daemon, including errors that arrive during
  recovery.
- **A hung page request no longer blocks subsequent download actions
  forever.** Page API requests stop after 30 seconds, including response
  reads, and an unfinished article action releases its slot after 120
  seconds. Late replies cannot complete a timed-out action, and a timed-out
  click no longer prevents a retry.
- **Page-bulk acquisition resumes every remaining chunk after a worker
  restart.** Recovery replays an unresolved chunk with its saved request id,
  then submits the remaining chunks in order. A daemon refusal stops the
  resume and preserves recovery state.
- **A page-bulk rescan no longer shows an older scan's status.** The
  extension ignores delayed status replies and errors from earlier scans
  instead of letting them overwrite the current result.
- **Page-bulk DOI links no longer open a different paper for dot-segment
  identifiers.** The extension omits links containing `.` or `..` DOI path
  segments, including encoded spellings, because browsers change their
  destination. Ordinary DOI links stay unchanged.
- **A paper whose route is not on your library's own address now opens its
  sign-in tab once your session is live.** A DOI link, its OpenAthens
  redirector or a LibKey link sits on a publisher or link-service host, and the
  extension looked for session evidence under that host. Nothing records
  evidence there, so a paper offered while you were signed in was accepted as
  queued with no tab until you opened it yourself (measured 2026-10-20). The
  extension now looks under the library the job belongs to, as the queue and
  the evidence writers already did: the library bound to the job, or the
  configured library named in the offer's provider hosts. Evidence for another
  library still releases nothing. A challenge cooldown on your library's own
  host no longer holds a paper whose route never visits it.
- **A sign-in tab no longer opens while you are away.** The check that let an
  automatic sign-in tab open read only the network, so a paper offered, an
  evidence release, a freed drive slot or the 45-second fallback could create a
  tab in a browser that was idle, locked, or had every window minimized. Only
  the institutional pipeline asked whether you were there. Every one of these
  now reads presence the same way: the paper waits queued, with its link, kept
  across worker restarts, and opens when you become active, a window gains
  focus, or you open it yourself. Nothing parks it for you to act on.
- **An entitled landing refused because the sign-in gate had rolled over is
  sent again.** If you signed out and back in at the library while a paper's
  sign-in tab was open, the daemon refused the extension's report that the tab
  had reached entitled content, because it carried the previous sign-in's id.
  The refusal names the current id and the extension adopted it, but the
  report is sent only once per sign-in, so nothing carried the landing to the
  daemon and the institution never recorded the entitlement the paper's
  siblings wait on. The extension now sends that one landing once more under
  the current id, from the queued report itself, so it also works after the
  worker slept. It never repeats a landing already queued or sent under that
  id, and a refusal that names no new id is not retried. A refused
  `auth_returned` is not sent again: the daemon refuses an old sign-in's return
  on purpose, so it cannot promote the current one.
- **A failed storage read no longer erases which tabs *papio* owns.** When
  the first read of the tab ledger failed, the extension treated the ledger as
  empty and saved that over the stored one, so it forgot its claims and
  tombstones. It now keeps the stored ledger and reads it again next time.
- **A failed storage read no longer erases the sign-in reports still waiting
  for the daemon.** The extension queues each report of a closed sign-in tab, a
  navigation error or a sign-in wall in session storage until the daemon
  acknowledges it. When the first read of that queue failed, the extension
  treated it as empty, and the next report replaced the stored queue with
  itself, so an unacknowledged report vanished. It now writes nothing until it
  has read the stored queue, sends nothing ahead of it, and refuses to ask the
  daemon for a new sign-in claim while the queue cannot be read.
- **A closed sign-in tab's record is kept until its report is stored.** After
  the extension noticed that a tab it owned was gone, it deleted the record of
  the tab before the "owner closed" report had been written. If the worker
  stopped between the two writes, the daemon never learned that you closed the
  tab, and the paper could be offered a new sign-in tab on its own. The record
  now stays until the report is stored, and a report that cannot be stored is
  made again on the next check. The daemon treats the repeat as a no-op.
- **A page rule with an invalid selector no longer hangs the page check.** A
  packaged adapter rule whose selector the browser rejects now counts as not
  matching, in the same way the page-ready check already treated it. If the
  page check fails for any other reason, the extension now reports that failure
  instead of waiting for a result that never comes, so the job stays assisted.
- When the browser refuses to close a tab, the extension no longer reports the
  paper as closed or offers to reopen a tab that is still open.
- **A page whose `citation_pdf_url` is `http://` now offers the `https://`
  form of the same address.** The daemon never fetches plaintext `http`, so
  such a page offered no PDF at all. Now the generic page check tries the
  `https://` form when it points back to the page's own site. The `http://`
  address is never fetched. A page that names another paper, several
  different PDFs, or a PDF on another site behaves as before.
- **A page that only embeds a Cloudflare Turnstile widget is no longer a
  bot challenge.** `doi.org` "DOI Not Found" pages and blog comment forms
  embed the widget, so a paper with a wrong DOI was reported as blocked by
  a challenge instead of not found. The widget now counts only together
  with a challenge title or challenge text. The challenge-form markers
  still decide alone, so real challenge pages are still detected.
- **A saved page capture keeps its DOI and its structured article data.**
  The sanitizer dropped a `citation_doi` tag whose DOI suffix was long
  enough to look like a secret token, and it emptied every JSON-LD block.
  Captures and fixtures then disagreed with the live page on 63 of 297
  measured pages; now they disagree on 18, and 13 of those come from the
  intended URL masking. A DOI is kept as written unless its suffix itself looks like a
  token. JSON-LD keeps only a fixed list of fields: identifiers, titles,
  dates, journal, publisher, pages, article and PDF links, and author and
  affiliation names. Everything else is removed, including contact details,
  birth dates, and personal profile links. The block is written back so that
  no value can close its script element, and a block over 256 KiB or nested
  deeper than 16 levels is emptied. A link loses its query and fragment,
  a relative link such as `download.pdf?sid=...` included, so a session
  value in a link never reaches a capture. A capture that still holds
  anything outside these rules is refused.
- **The capture sanitizer removes credentials from every URL and no longer
  stalls on long text.** A `user:password@` part is now removed from every
  URL in a capture, not only from JSON-LD, and a capture that still holds one
  is refused. Email masking had quadratic time: one 300 KB run of letters
  took about 57 seconds, so a hostile page could stall a capture. It now
  takes about 20 ms. Four committed Springer fixtures held the visitor's IP
  address from the page footer; it is now masked.
- **Closing an old sign-in tab after an extension restart releases its claim.**
  Earlier builds marked a tab as operator-owned when you only activated it.
  If you closed that tab while the extension was asleep, restart recovery
  missed the closure and held later papers at the same library. The extension
  now reports that closure; a tab you pinned or moved out remains yours.
- **A completed PDF grab can recover its result after a lost daemon reply.**
  After the extension starts or reconnects, it checks the durable status of
  a completed download and clears its saved correlation after it shows the
  outcome.
- **An Ebook Central refusal after sign-in no longer asks you to sign in
  again.** After a completed institutional sign-in, Ebook Central can send
  the tab to its "does not allow access ... from your current IP" page
  (`/auth/lib/<library>/message.action?code=UNAUTHORIZED`). The extension read
  that `/auth/` address as a sign-in page, so the paper stayed waiting for a
  sign-in that had already finished. Three minutes later it reported a second
  sign-in and held the library's one sign-in slot. The extension now reports
  the refusal as a provider refusal. The daemon retries the paper later,
  because the same route opened the book on the next attempt. Ebook Central's
  real sign-in page, OpenAthens and the institution's sign-in pages still
  count as sign-in.
- **An institutional paper whose sign-in tab closed can be opened again.**
  When the three-minute drive timeout closed an unattended sign-in tab, the
  extension kept the dead surface as live. Every later offer of that paper
  (the paced drive, `papio actions open`, a sign-in release) then did
  nothing, and the popup listed the paper under **Focus** with no tab to
  focus. The extension now retires a closed surface, so the next offer builds
  a new one and the popup offers **Open**. A reconnect also retires dead
  surfaces again: its reconcile ignored the daemon's answer when no binding
  was live. **Focus** on a tab that has gone opens a fresh surface.
- **A reopened sign-in tab no longer reports a sign-in that never happened.**
  When papio rebuilt the sign-in tab for a paper still waiting on your
  library, the new tab's first library page, before the sign-in page loaded,
  counted as your return from signing in. papio then treated the library
  session as live, offered other waiting papers again, and ignored the real
  sign-in page and the real return that followed. A rebuilt tab now waits for
  its own sign-in page. The extension also keeps, across a background
  restart, the fact that a paper's library is known, so **Open** still
  builds a fresh tab after the restart.
- **The article-agent skip reason names the paper's assisted mode.** On a page
  with no adapter, the autonomous article agent refused to act on an
  assisted paper and reported "this browser lacks authority for the attempt",
  which blamed the browser. It now says the paper needs your own sign-in or
  download, so the autonomous agent stays off. The browser-side causes (no
  hello acknowledgement, not the holder session) keep the old text.
- **Firefox keeps the paper's tab while its PDF is still opening in a new
  tab.** On ScienceDirect, you click **View PDF** yourself on Firefox, and the
  PDF opens in a new tab. When that tab stopped on a security check, *papio*'s
  three-minute drive of the paper ran out first. *papio* then closed the
  paper's tab and put the paper back in the queue, so it stopped watching the
  new tab. When you passed the check, the PDF opened and *papio* saved nothing
  (seen live on 2026-09-24). Now, when the drive runs out while such a tab is
  open, *papio* only stops driving: the paper's tab stays open and the new tab
  stays watched.
- **The PDF tab stays watched when the paper's tab closes.** *papio* watched
  a PDF tab that the paper's tab opened only while the paper's tab stayed
  open. *papio* closes a paper's tab that it no longer drives after 30
  minutes, and a security check in the PDF tab can take longer than that.
  The PDF tab now stays watched while *papio* still works on the paper.
- **Firefox also saves a one-time PDF that a page shows inside itself.**
  After a security check, ScienceDirect can show the PDF inside the article
  page instead of in its own tab. Firefox saved the PDF when it filled a tab
  or a frame of the page, but not when the page held it in an `<object>` or
  `<embed>` element. It now saves that PDF too, with the same checks. A PDF
  that a page's own script downloads is still not saved.
- **A ScienceDirect PDF that you open yourself no longer stops papio's
  paper.** While *papio* worked on a ScienceDirect paper, any signed
  ScienceDirect PDF that you opened in a tab of your own counted as that
  paper's one PDF attempt. Within a second, the extension reported that the
  viewer had opened outside its capture, closed the paper's tab and asked
  you to download the paper by hand. The paper's own **View PDF** was then
  never saved. Now only a tab that the paper's tab opened, or that *papio*
  armed for the paper, can use that attempt. A tab of your own changes
  nothing, and the paper's own PDF is still saved on Firefox and Chrome.
  Chrome can still adopt a reusable ScienceDirect CDN file in a tab with no
  opener, as before.
- **Firefox no longer treats a sign-in redirect as a failed page.** When one
  page replaces another during a library sign-in, Firefox reports the first
  page as cancelled with its own error code. The extension recognized only
  Chrome's code for this. So on Firefox, each redirect of the sign-in marked
  the tab as failed, and the extension told the daemon that the paper's route
  had failed. The daemon then gave up the paper's tab while you were still
  signing in. Firefox's cancelled pages are now ignored in the same way as
  Chrome's.
- **A sign-in that takes longer than three minutes no longer stops the
  paper.** *papio* drives one paper's tab for three minutes. When your
  library sign-in took longer, *papio* stopped driving the tab. After you
  signed in, it did not start again. Chrome then did not save a ScienceDirect
  PDF that opened in a new tab, and other steps that need a driven tab
  refused the article. When you come back from the sign-in, *papio* now drives
  the tab again.
- **The sign-in return is reported when you come back, not before.** The
  first page of a library route is often the publisher's page, before the
  sign-in page. The extension reported that page to the daemon as your return
  from the sign-in. It reports a return only once per tab, so your real return
  was not reported. The extension now reports a return only after the tab has
  shown a sign-in page.
- A DOI read from page text or a bibliographic meta tag now stops at `&` and
  `=`, so a download link printed on the page can no longer add its query
  token to the job's identifier.
- When the native bridge fails to take an automatic page capture, the capture
  no longer uses up that day's or that page shape's capture budget.
- An adapter's allowed download path now matches only whole path segments, so
  `/pdf` no longer admits a sibling path such as `/pdf-preview/…`.
- Adapter text rules now match regardless of letter case, so the page
  classification agrees with the readiness wait.
- The in-page loss toast now ignores clicks that the host page's own script
  generates. Only a real click or key press takes or dismisses the offer.
- A stale loss-toast window no longer cancels the current offer, and a toast
  window that is still loading is closed when a new toast replaces it.
- Diagnostic page captures now remove query strings from links printed in page
  text or plain attributes, from any URL-valued `<meta>` (including
  `og:url`/`og:image` and a relative `citation_pdf_url` such as
  `download.pdf?…`), and from `<meta http-equiv="refresh">` targets, and the
  privacy check refuses a capture where one survives.

## [0.15.0] - 2026-09-23

### Added
- **Science (AAAS) adapter.** An entitled `science.org` article downloads its
  own PDF. The page must show full access, and the PDF link must name the
  requested DOI. The journal archive page, where some library resolvers send
  Science titles, stays unknown.
- **ACS Publications entitled articles can use their primary PDF link.**
  The adapter checks the page DOI, Subscribed badge, and article PDF control
  before passing the same-origin link to the browser downloads API. Clicking
  Open PDF opens a viewer window instead; a live download and PDF validation
  remain unverified.
- **Article-agent navigation can save a PDF embedded in a publisher page.**
  After following an exact same-origin link from a verified article, Papio can
  download the page's single exposed PDF without requiring citation metadata in
  the surrounding HTML. It retains the original download attempt and validates
  the saved file before accepting it. Changed pages, conflicting identity,
  consent prompts and ambiguous embedded files stop the attempt.
- **Article-agent identity checks accept a labelled DOI in the article.**
  Publishers without citation metadata can use a visible DOI field in the main
  article. Link text and destination must agree; conflicting metadata, reference
  lists and related-paper sections remain excluded. Identity is checked again
  before an action.
- **Skipped article-agent fallback now explains why.** Unknown provider pages
  report missing backend support, article identity or browser authority, and
  distinguish attempts that already ran or have a download pending.
- **Article-agent fallback can follow a same-origin article link.** With a
  compatible daemon, a selected link can open another document in the same tab.
  Papio verifies its DOI and transfers the existing download reservation before
  continuing. The original time and inference budgets remain in force. Unexpected
  redirects, new tabs and native PDF viewer saving remain unsupported.
- **Article-agent download menus can render asynchronously.** A plain Download
  control can reveal a PDF choice without triggering the full download timeout.
  Local checks wait for that choice without paid model polling, while an actual
  browser download keeps priority. Fully clipped controls are excluded until
  visible, and usable acquisition choices rank ahead of disabled controls.
- **Optional article-agent fallback in Chrome and Firefox.** With a compatible
  configured daemon, delegated acquisition can select visible controls on
  DOI-identified articles even when the publisher has no adapter. In-page menus
  and downloads use fresh document checks and normal download ownership. Human
  gates remain explicit, and a pending download is given time to appear before
  parking. Firefox requires a compatible daemon with `native_click_adoption_v1`
  and an unambiguous download whose original referrer matches the article. The
  daemon validates the newly downloaded file and preserves the original. For
  each decision the extension sends the daemon, which asks TypeSafe, only the
  article's DOI, its metadata title and at most 80 visible controls, each with
  a role, a redacted label and whether it is disabled. Labels lose web
  addresses, e-mail addresses, `key=value` pairs and long tokens, and text in
  headers, navigation, account and login areas and form fields is never read.
  No URL, page body text, form value or credential is sent.
- **The article agent waits for a busy sibling instead of calling itself
  stale.** Papers routed through the same library resolver can share one
  provider lease, and all drives share one effect slot. When a sibling drive
  held either one, the agent stopped at once with "page or authority became
  stale", consumed its attempt, and never asked the daemon to start. The agent
  now waits for both within its own time budget, and releases the slot while
  the lease is busy.
- **The article agent waits for a freshly loaded page before it reads it.**
  A cookie-check or bot shell served just after navigation, as
  pmc.ncbi.nlm.nih.gov does, no longer ends the attempt as `identity_missing`
  and a drift latch. The agent waits for the loaded document plus a short
  settle, and re-reads a tiny or redirected first page once. A page that
  still shows no DOI still stops as `identity_missing`.
- **The article agent accepts a book chapter whose page also cites its book.**
  A chapter page may carry its parent book's DOI beside the requested chapter
  DOI, as SAGE Research Methods pages do; a visible "Chapter DOI:" list item
  now counts as the chapter's identity. The book DOI alone still does not
  prove the chapter, and sibling or unrelated DOIs still refuse the page.
- **The article agent can use a new-window PDF link.** A same-origin PDF
  anchor with `target="_blank"` receives download intent instead of being
  refused as a new context; other targets stay refused.
- **Cookie notices do not stop the article agent.** A cookie or privacy banner
  is not a consent gate; its buttons are never offered to the model. A notice
  that also names terms, a licence or credentials still stops the attempt.
- **The article agent treats a `/PDF` route as a PDF link.** A same-origin
  anchor labelled PDF whose path ends in the bare word receives download intent
  instead of being followed as navigation into the viewer.
- **Article agents wait for the browser handshake.** A delegated page does not
  record lasting adapter drift while its native connection awaits `hello_ack`.
  A browser with the pending role still cannot drive the article.
- **Article URLs can establish DOI identity.** The agent may act on an article
  whose own URL names the requested DOI, even without DOI metadata. A conflicting
  citation still stops it.
- **Article-agent decisions tolerate a page finishing its render.** If controls
  change during inference, Papio takes a fresh observation before clicking,
  within the same time and decision limits. It never repeats a dispatched click.
- **Chrome adopts agent downloads that omit a tab ID.** Downloads after an
  article-agent navigation now match the exact page referrer, dispatch time and
  current document binding, including publishers with no adapter. Ambiguous or
  expired matches are refused.
- **Article-agent fallback can download explicit same-origin PDF links.** It
  clicks the original publisher link with temporary download intent. Firefox
  still requires an exact browser download, adoption and PDF validation before
  reporting success.
- **Article-agent choices use the control's own label.** Unnamed controls do
  not inherit unrelated download headings. Standard article titles and relevant
  controls survive the observation limit, and unchanged pages are rechecked
  without another paid decision or repeated click.
- **Article-agent fallback recognizes standard DOI metadata and explains refusals.**
  Dublin Core and PRISM identifiers can establish an exact article match;
  conflicting DOI claims still stop the attempt. Missing identity, changed pages,
  sign-ins, challenges and consent gates now have distinct explanations.
- **IOS Press ebooks open-access articles can download through their own PDF
  form.** The adapter checks the page DOI, license marker and scoped form
  control before clicking.
- **Figshare records can report that their files are not public.** The adapter
  recognizes the captured unavailable-file status heading and lets papio try
  another route. It does not treat that message as missing adapter support or
  proof that institutional access is unavailable. It adds no download route.
- **ChemRxiv preprints have a version-specific PDF route.** The adapter uses
  the primary self-citation DOI and rendered article toolbar, even when
  `citation_doi` metadata is absent. It refuses a different preprint version,
  the published article’s DOI, and supplementary files.
- **Oxford Academic chapters have a rendered PDF route.** After institutional
  sign-in, the adapter recognizes the chapter PDF control as well as journal
  PDF controls. PDF metadata alone does not establish access; login walls and
  mismatched titles still refuse a download.
- **Europe PMC article pages have a fixture-backed download route.** The
  extension uses the rendered Open PDF control and constructs the file URL
  only when the requested DOI and the page's PMCID metadata agree with the
  article route. It checks that identity again before the download.
- **Losing a tab *papio* opened now offers to bring it back.** A small *papio*
  window appears for eight seconds with one button: `Reopen now` for a route
  *papio* can resume, or `Open a new sign-in tab` when the close ended your
  library's sign-in claim and there is nothing left to undo. Bringing the window
  forward restarts those eight seconds once, because on macOS the first click on
  an unfocused window is spent activating it. Letting it expire does nothing,
  and the same recovery stays in the inbox. It is one of *papio*'s
  own windows, so it reads no page and needs no site access; it never appears
  while a *papio* window already has your focus, and it stays silent when the
  close cost you nothing — a download still in flight, a file the daemon is about
  to adopt, or a tab *papio* closed itself.
- **The lost-tab message now prefers the page you are reading when all-sites
  access is active.** The `Show the lost-tab message in the page you are
  reading` option is on by default with that grant. It delivers the same one
  sentence, one button, and *papio* mark into the page in front of you instead
  of opening a separate window. Turn it off to keep the window route. Revoking
  all-sites access turns it off, so re-granting access later never restores a
  choice you removed. The message adds one element and reads nothing from the
  page. It collects no page text and renders in its own shadow root, where the
  page's scripts and styles cannot reach it. It is never drawn into a tab
  *papio* is driving, a non-HTTPS page, or a PDF. Any page *papio* cannot draw
  into falls back to the window rather than to silence.
- **The lost-tab message now carries the *papio* mark.** Both the small window
  and the drawn-in-page version show it, at the start of the line. In a
  publisher's page a bare sentence has no sender, and a site's own pop-up asking
  you to click something is exactly the thing worth distrusting; the mark says
  which of the two you are looking at. It adds no identifier, title, URL,
  publisher name, or job reference, and screen readers skip it, because the
  sentence beside it already says *papio*. The window is slightly wider than
  before, so the longer of the two messages still fits on two lines.
- **A diagnostic page capture no longer records *papio*'s own on-page
  messages.** A capture is evidence about a publisher's page, and both the
  action acknowledgement and the lost-tab message could be on screen when one is
  taken. Neither now appears in the captured copy. The message you are looking
  at is left alone: the capture works from its own copy of the page, so it can
  never cancel an offer you are reading.
- **A publisher sign-in can now refresh the matching library-session check.**
  While a paper is waiting for sign-in, a completed HTTPS navigation on its
  declared publisher host asks *papio* to check the configured library resolver
  again. The new publisher trigger reads no page content and cannot set the
  popup verdict itself (only the resolver check it schedules can); a tracked
  *papio* tab can still use its existing, job-scoped return evidence to release
  same-institution work. Other hosts, queued-only work, and ambiguous
  institutions do not authorize the trigger. A paper stored before this release
  carries no institution binding; it is bound only when its declared publishers
  match exactly one configured library, and stays unbound otherwise. An
  inconclusive resolver check now says what could not be verified instead of
  repeating an older claim. The binding survives a sleeping extension without
  storing the landing URL. When a resolver grant is missing in either browser,
  the card offers **Allow** for that institution only; granting it rechecks
  only while matching work or a tracked return is pending.
- **Cochrane reviews now download by themselves.** Every PDF button on a
  Cochrane review page, and the page's own PDF metadata, points at a viewer
  page rather than at the file, so *papio* had no route there and asked you to
  fetch the review by hand. *papio* now reads the review's own PDF link as the
  proof that you have access, then fetches the exact file that viewer shows.
  The review's abstract is a different document, so an abstract link is never
  used as the paper. A Cochrane page that does not offer the full review still
  stays with you, and *papio* does not treat Cochrane's sign-in panel as a
  wall, because Cochrane shows that panel on pages you can already read.
- **Scanning a page no longer asks you to approve the site first.** The
  **Select papers on this page** click is the consent for that one explicit,
  top-frame scan. The scanner has no standing site list, no background watcher,
  and no network path: identifiers go only to your local *papio* app.
- **Sending a DOI-less PDF asks which paper it belongs to instead of asking you
  to pre-pick one.** When you click **Send PDF** and no exact tab or page-DOI
  correlation exists, the popup now shows *Which paper is this?* over the list
  of papers still awaiting a download, and the inbox **Open** step no longer
  pre-picks a paper for **Send PDF**. Picking a paper binds those bytes to that
  job alone; there is no ambient pin that a DOI-less PDF in another tab could
  borrow. **Send PDF** keeps joining by the current tab, then a unique page
  DOI, before it ever consults a pick, so a DOI-less PDF opened elsewhere is
  still identified from the file rather than from whichever row was opened
  last.

  A pick is checked against the page the browser reports for the live tab, and
  a reload, a navigation, a replaced tab or age ends it. Finishing or removing
  a delivery revokes any open list that named that paper. *papio* stores only
  the origin and path of the PDF's address, so no signed link is written to
  extension storage. If the extension worker restarted before you picked, the
  popup asks for a fresh list once, and a send that a restart interrupted is
  reconciled at startup. After an extension reload or a browser restart,
  *papio* rebuilds the list from the daemon's open manual-download tasks; this
  never opens tabs or starts downloads. On Firefox, a viewer PDF that needs its
  own **Download** button can be saved only through the daemon's native helper;
  without it, *papio* says to open that PDF in Chrome.
- **Firefox can save an open PDF through the daemon's experimental native
  helper.** On macOS, with a daemon that has `browser.native_viewer_helper` set
  to a helper you build yourself, *papio* saves the PDF that Firefox's viewer
  already shows instead of asking you to download it by hand. This happens when
  a handoff lands on a viewer that needs its own **Download** button, and when
  you choose **Send this PDF** or pick the PDF's paper. The saved file must
  pass the daemon's normal PDF and identity checks. *papio* starts one save for
  a paper and never repeats it on its own; an interrupted save asks you to
  check the paper in *papio*. This needs Firefox 153 or newer. Without the
  helper, Firefox still says to open such a PDF in Chrome.
- **The inbox asks which paper a parked PDF is, and lists the likely ones.**
  For a captured PDF that *papio* could not file, the inbox row used to print a
  `papio grabs identify` command for you to run. It now lists the papers you
  are waiting for, best match first, with the evidence for each, and one click
  files the PDF against the paper you choose. With a daemon that cannot rank
  captures, the row keeps the old guidance.
- **A development build of *papio* can now reload itself from disk on the
  daemon's command.** Building the extension used to end with a manual click on
  Chrome's **Reload** button, and a click on that button reports success even
  when it silently does nothing — so a whole test run could be spent measuring
  a build that was never loaded. The daemon can now send one `dev_reload`
  command over the connection *papio* already holds, and *papio* reloads
  itself. A store-installed *papio* is never restarted this way: it refuses the
  command unless the browser reports it as an unpacked development load, where
  a reload genuinely re-reads the files. Nothing about browsing, acquiring, or
  signing in changes.
- **Institution keep-warm now has an explicit always-on mode.** The Options
  page now separates **While papio has work**, **Always for current library**,
  and **Off**. The existing behavior remains the default. The always-on mode
  keeps the configured resolver warm between acquisition batches, while Off
  stops automatic resolver checks.

### Changed
- ***papio* asks for new permissions, and uses each one only for its own
  work.** `webNavigation` lets *papio* see top-frame navigation events: a
  navigation that failed on a tab *papio* opened, a tab the browser replaced,
  and whether the PDF you picked a paper for is still the same page. It reads
  no page content. Chrome shows no new warning, because the `tabs` permission
  already covers it; Firefox asks you to allow "Access browser activity during
  navigation" when it updates. `declarativeNetRequestWithHostAccess` (Chrome
  only, no warning) saves a signed PDF viewer's response, as described under
  Fixed. `figshare.com` and `chemrxiv.org` join the optional site list for
  their new adapters; *papio* asks for them only when you allow that site, so
  installing or updating shows no prompt.
- **papio closes the tab of a paper it filed.** The adopted viewer, and any
  papio tab whose paper is terminal or superseded, now closes, PDF included.
  Tabs an older version kept as "content" are closed by the next reconcile
  pass. A pinned tab, or one moved out of papio's group or work window, is
  never closed; the tab you are looking at is closed later, once you look away.
  Activating a papio tab no longer hands it over.
- **A toast offers the closed papers back.** "papio filed the paper and closed
  its tab." (or "N papers … their tabs.") with **Reopen**, one toast per batch.
  Reopen reopens them; if the browser slept meanwhile it opens History instead.
- **Tabs a provider opens from a papio tab are papio's too.** A full-text link
  or "View PDF" window opened from papio's tab closes with its paper. A tab in
  papio's tab group that papio has no record of (including blank "New Tab"
  tabs) closes once nobody has used it for 30 minutes, unless it is pinned or
  in front of you. Tabs outside papio's group are never swept.
- **Acquiring the page you are on is a `+` in the popup's header.** It appears
  beside the settings icon whenever the current tab has a paper to add and
  nothing already running for it, carries the accent it had as a button, and
  names the exact target — DOI included — on hover, on keyboard focus, and to
  assistive technology. The bordered card it used to live in cost 58px to hold
  one control saying almost nothing, and now appears only when there is
  something to report: a refusal and its remedy, a *which paper is this?*
  choice, or an acquisition in progress. Clicking the icon hands the action
  straight back to that card, so the two are never both live. `Enter` still
  activates it, and **Select papers on this page** keeps its full label.
- **The popup header shows how many decisions wait for you, and one add button
  does every add.** The inbox button now sits beside the *papio* name and
  carries the decision count. It follows the toolbar's count setting, including
  **No number**, and the exact number is in its label. The add button always
  acts on the first click; when the page also offers all its papers, a small
  arrow beside it opens **Add all papers in this tab**. Adding a paper *papio*
  already has now says **Already in papio** or **papio already has a validated
  artifact**, instead of always **Added to papio**.
- **The popup spends its space on the action, not the explanation twice.**
  A single browser blocker now occupies one compact row under **Do this in the
  browser**; its explanation stays on the control for hover and assistive
  technology instead of being printed again below the same heading. The
  decision count is no longer repeated in both the pulse and its button, the
  batch summary remains available in the pulse's accessible detail rather than
  taking another line, a live paper no longer sits below a disabled copy of its
  own Acquire control, and a one-paper institutional wait no longer gets a
  group heading. The prior event behind a paper's current standing also moves
  to its detail while `No progress for …` remains visible. On the measured
  worst-case popup this removes 101.5px; one lone security check falls from six
  lines plus a control to two lines plus a control.
- **The inbox states a shared instruction once per group.** Security checks,
  terms, sign-ins and same-kind manual-download rows now carry one
  sentence-case heading and instruction even when there is only one row,
  instead of repeating the instruction under every paper — or, on the old
  incomplete-family path, omitting the heading entirely. A row keeps its title
  and one identifying fact; citation links collapse to their host only when an
  author or year already identifies the paper, while the full destination
  remains available on hover and to assistive technology. The Firefox
  manual-download caveat remains visible once per group. The page header now
  keeps only the unique turn count (`N need you`); the Actions and Watch hits
  tabs remain the inventory authority instead of the same totals being added
  together and printed again above them.
- **Permission rows keep the publisher, and move the raw match pattern to
  detail.** Options no longer spends a second visible line on
  `https://*.publisher.example/*` beneath every friendly publisher name. Hover
  the row or focus its switch to see the exact pattern immediately; it remains
  in the switch's accessible name as well. Twelve ordinary provider rows lose
  180px while distinct permission, credential, MFA and legal consequences stay
  visible.
- **The small labels now say what they mean.** The toolbar's uncapped fallback
  tooltip has the same `papio:` prefix as every sibling state, and the access
  landing page now says to return to the paper — or that the tab is no longer
  valid — instead of exposing the internal phrase `materialization binding`.
- **The popup says what is happening, and offers the way to act on it.**
  "Waiting on you · 12 decisions" was plain text: the popup named you as the
  hold-up and then offered nothing but the two buttons for the page you
  happened to be on. That count is now the button. Four other lines were
  rewritten because they read as riddles. The line under it is one submission,
  not your whole library, and now says so — "Last submission: 20 papers · 15
  settled · 5 still open", where "5 remaining" used to sit under a different
  total and look like a contradiction. The session card no longer chains two
  different times into one sentence: "Signed in — rechecking now · via your
  library tab · 1h ago" could not tell you whether the check was an hour old or
  happening now, and now reads "Signed in 1h ago — due a recheck" — which is
  also the honest claim, since *papio* only reaches that wording when no check
  is actually running. "Session warm" is now "Signed in", and "All sessions
  warm" is "All institutions signed in" — *warm* was *papio*'s word for how
  fresh its evidence is, never yours. And a paper's card no longer prints a
  bare line from the activity log where its status belongs: "Institution login
  returned · 2m ago" said what once happened and nothing about where the paper
  stands, so the standing comes first now, with the event kept and dated after
  it.
- **The toolbar badge no longer reports *papio*'s own queue as papers waiting
  on you.** A library is served by one sign-in at a time, so most institutional
  papers are waiting for *papio* to reach them, not for you to do anything —
  yet every one of them was counted into "N papers waiting on your institution
  sign-in". The count is now exactly the papers whose own page is sitting at a
  login screen — the ones you can actually finish — and the rest are named as
  *papio*'s work: "1 paper needs your institution sign-in · 3 more queued for
  your library". Nothing is hidden: the queued clause also appears when the ask
  count is zero, so institutional work in flight is still visible with no
  session evidence and keepalive off.
- **An acknowledgement now says whether *papio* is driving a paper or queueing
  it.** The extension drives one paper at a time and queues the rest, but both
  cases sent the same bare "got it" — so the app counted a paper's turn in the
  queue as a browser attempt that produced nothing, and gave up on it after
  three. One stuck sign-in holding the only drive slot could therefore retire
  every paper behind it without any of them ever opening a tab. The queued case
  is now named on the wire, based on whether the extension actually holds a
  drive slot for the paper. Papers retired this way that never reached a page
  are restored by the app on upgrade.
- **A *papio* reload no longer forgets the paper you were signing in for.**
  Reloading or updating the extension wipes its working state, and the daemon
  cannot re-announce a paper that already owns a live page — so a paper stopped
  at a login screen went unmentioned, and the badge read "connected" while the
  one paper you could actually finish sat there. The ask is now recovered from
  the durable record of the tabs *papio* opened: same browser session, not
  yours, still live, still on a login page. It only ever reports — it cannot
  revive work or open anything, and a *papio* tab that has moved past its login
  page reports nothing.
- **A *papio* tab you close while nothing is watching is now reported, not just
  forgotten.** Startup repair used to drop its record of a vanished tab in
  silence, so the daemon never learned the page was gone — and because that
  paper had already been granted its navigation, its claim is never expired on
  a timer, leaving the library's sign-in slot held by a paper with no page. The
  loss is now reported from the same durable record, using the same one-time
  closing vocabulary an observed close uses.
- **A paper's sign-in progress is no longer thrown away when the browser
  reconnects.** Every queued sign-in observation was stamped with the browser
  session it was made in, and the daemon answers anything from an older session
  "stale" — so a reconnect between making an observation and sending it
  discarded the whole backlog the reload path exists to preserve, silently.
  Observations now carry the session they are *sent* from; which paper and
  which sign-in they describe was never in that field.
- **Closing every *papio* tab and then reloading no longer hides the closures.**
  The reload could only recognise its own tabs by finding one still open, so
  closing all of them made it look like a browser restart, and every tab it
  should have reported became unrecognised. A tab that is *gone* can't be
  confused with anyone else's, so its closure is now reported regardless.
- **A paper you ask for is no longer sent to a sign-in page that isn't there.**
  When *papio* points a paper at another paper's live sign-in and that page
  turns out to be gone, the extension now says so instead of just failing the
  click — so the next click gets a real page. This is the recovery that needs
  no memory of the tab at all: a library slot held by a paper whose page
  vanished before this release could otherwise stay held forever.
- ***papio* no longer opens institutional sign-in tabs on its own.** Every
  autonomous path that used to create a `requires_auth` surface — a warm
  session admitting a queued offer, the 45-second fallback timer, a daemon
  re-offer recreating a closed tab, startup re-driving a restored backlog, and
  the sibling resume after a login — now parks the work tabless in the inbox as
  *needs your engagement* instead, until the daemon can arbitrate sign-ins
  (below) and the network is up. Clicking **Open** works exactly as before;
  what is gone is papio deciding by itself that now is the moment for a sign-in
  tab. Three sibling fixes land with it: a wake from sleep now checks
  connectivity before releasing queued work (tabs were being driven into a dead
  network), a repeated *Sign in* request reuses the live sign-in tab instead of
  minting another, and a papio-created tab that has navigated through its
  resolver→SSO→provider redirect chain is no longer forgotten by the tab ledger
  — it is remembered as papio's own, though never touched, until the
  durable-ownership work below can prove tab identity across restarts.
- **Every paper waiting on the same institution now shares one sign-in, and
  resumes together the moment it succeeds.** The tabless park above is now
  a real grant: the daemon brokers exactly one login tab per institution
  across every paper that needs it — a second paper's autonomous drive is
  told to wait behind it or focus it explicitly, never to open a duplicate
  — and when that sign-in succeeds, every sibling paper resumes on its own
  freshly revalidated route without you touching them individually. An
  abandoned sign-in (the tab closed without success) commits that outcome
  once; it does not leave a sibling guessing whether to keep waiting.
- **A papio-opened institutional tab now starts on papio's own blank page,
  never the provider's.** Automatic sign-in and access tabs open first to
  an opaque internal `materialize.html#<binding>` page and only navigate to
  the real provider once the daemon has admitted the route — the provider
  address is never the tab's first destination, and never a stored one
  either: the on-disk ledger no longer records any route, provider, host,
  or paper for a papio-owned tab, only an opaque binding id, a SHA-256
  digest of the tab's origin, and the bookkeeping needed to prove it is
  still papio's own. This replaces the previous ledger, which kept the
  actual sign-in URL in `storage.local`.
- ***papio* closes a tab only with the daemon's one-use permission.** Every
  automatic close now requires a fresh, one-use authorization the daemon issues
  for that exact tab and reason — an idle scaffold you never engaged with, one
  whose job already finished, or one whose sign-in was abandoned. A pinned tab,
  or one moved out of *papio*'s group or window, is kept; the tab in front of
  you closes only after you look away. A *papio* tab from before this shipped
  that cannot be re-verified this way is listed in the popup's existing
  stray-tabs review card rather than acted on.
- **A page that fails to load is no longer mistaken for a sign-in wall.** A
  dead-end navigation — a broken link, a timeout, a resolver page that
  never resolves — is now recognized before papio asks whether the page is
  an authentication wall, so it stops the attempt cleanly instead of
  charging it against your sign-in retries or opening a cooldown a real
  wall would deserve.
- **Sign-in progress is no longer lost or double-counted across a
  service-worker restart.** Every wall/login/MFA/challenge/landing/close
  event papio observes on a sign-in tab is now queued durably before it is
  sent and replayed under the same identity after a restart, so a login
  completed right as the worker restarted is not asked of you again, and
  nothing observed before the restart can be counted twice.
- **Firefox below 139 keeps working, with grouping degraded rather than
  assumed.** Visually grouping a papio sign-in tab with its siblings needs
  the `tabGroups` API (Firefox 139+); where it is absent, group identity
  now falls back cleanly to papio's existing work window instead of ever
  inferring ownership from a group's title alone. The minimum supported
  Firefox stays 128.0 ESR, the release many institutions run, unchanged by
  any of this.
- **A paper you picked no longer stays picked after you leave the PDF.** The
  popup's offer is now one-shot: the background mints an opaque nonce held only
  in service-worker memory, consumes it synchronously on selection, and freezes
  the page identity — tab, document, same-document navigation sequence and
  resolved source URL — against that pick. The offer dies when the worker
  restarts, when the tab navigates, closes, or is replaced, or when the
  delivery settles or fails; a later page in the same tab id never revives it.
  The native-viewer *Download* continuation is the one state that does survive
  a restart, held in session storage with its own job binding and page identity
  and re-validated when the download is claimed, and it is destroyed on every
  cancel or close path. This replaces the old `manual_delivery_target` pin
  (`Open` in the inbox) and `uniqueManualDeliveryTarget` cross-tab authority —
  a DOI-less file that reaches the daemon without your pick follows the blind
  grab path as before.
- **A browser that is not the session holder no longer claims the daemon is
  unreachable.** With the extension enabled in two browsers, the one waiting
  its turn showed *papio daemon isn't reachable — run: papio daemon status*,
  which answers *ok*, and its inbox promised an automatic reconnect that could
  never happen. A `session_busy` refusal is now its own state: the popup names
  the situation and the single command that moves the session
  (`papio browser use --latest`), the toolbar tooltip says another browser
  holds the session, the inbox says which browser has it, and the options
  footer reports the daemon as reachable. The refusal is also treated as a
  settled answer rather than a slow one, so popup and inbox reads in a waiting
  browser fail immediately instead of after the five-second hello wait.
  A browser demoted by `papio browser use` reports the same state as soon as
  the daemon tells it, and keeps every capability it negotiated — holdership
  gates offers and handoffs, not page acquisition or inbox reads.
- **The popup no longer flashes a status nobody had measured.** Both the popup
  and the inbox shipped a default *Can't tell — live progress is unavailable*
  line in their markup, painted before the first read returned, so every popup
  opened with a flash of it. Both now start empty and hidden, and only the
  renderer reveals them.
- **Opening the inbox no longer flashes "Disconnected".** Connectivity started
  as `false`, which is "not asked yet" rather than a verdict, and the first
  paint reported it as lost connectivity — complete with an automatic-reconnect
  promise and a `papio status` suggestion — before anything had been asked of
  the daemon. Connectivity is now a third state until the first read settles:
  the banner stays silent, and a daemon that really is slow gets a neutral
  *Connecting to daemon…* after a short grace instead of an accusation.
- **Plain words for an unknown or scheduled status.** *Can't tell* never said
  whether papio had looked and found nothing or had not looked yet; every
  unknown state now names its cause (*Progress unknown — the papio daemon
  isn't answering*). A scheduled instant names the day whenever it is not
  today, so a retry thirteen hours out reads *tomorrow at 08:00* instead of a
  bare *at 08:00* that looked imminent. The next action counts papers, and
  *Acquisition effects 0/1 busy* — an internal mechanism, reporting a
  configured limit as though it were news — is gone: the line appears only
  when something is actually held or queued behind the limit.
- **A fresh line no longer says "just now".** The institution-session card and
  live job status spent their remaining width restating that nothing had aged
  yet; the age appears once there is one.
- **A daemon that has begun advertising more than 32 `hello_ack` features no
  longer locks this extension out of the whole native session.** The parser's
  accept-side bound on `hello_ack.features` is now 64, up from the 32 every
  daemon still emits (`internal/browser/bridge.go`'s fail-closed feature list
  is unchanged). This is stage 1 of a two-stage mixed-version migration: an
  extension that tolerates a longer list, so a daemon's emitted cap can be
  raised later without a manually-upgraded daemon failing the whole
  `hello`/`hello_ack` handshake against an as-yet-unupdated extension. An
  older daemon's short feature list still negotiates exactly as before.
- **An adapter failure now says why no page capture was saved.** When *papio*
  reports adapter drift or a missing adapter, the outcome detail ends with the
  result of the latest automatic capture attempt, such as `sent`, `duplicate`
  or `sanitizer_refused`, or a daily or per-page capture limit with the time
  until it clears. Before, a missing capture had no explanation, so a quota
  looked the same as a failure.
- **A page that no adapter recognises is now reported with its site.** The
  outcome *papio* sends for such a page names the page's host, so the failure
  can be traced to the right publisher. The tab is checked again just before
  the report, so a tab that has moved on to another site is not blamed for the
  first one. A *papio* app older than 0.22.0 rejects the new field and drops
  the browser connection, so update the app together with the extension.

### Fixed
- **Page captures no longer carry your IP address.** The capture sanitizer now
  masks IPv4 and IPv6 addresses in page text and attribute values, and refuses
  to send a capture if one is left. Elsevier's refusal page prints the reader's
  address. DOIs, dates, clock times and versions such as `Chrome/153.0.0.0`
  are kept.
- **A provider that refuses the browser is no longer reported as adapter
  drift.** ScienceDirect can serve Elsevier's "There was a problem providing
  the content you requested" page instead of an article. papio read it as an
  unrecognised page, the article agent stopped with `identity_missing`, and the
  daemon latched ScienceDirect drift. papio now recognises refusal pages
  (Elsevier's refusal page, Cloudflare block and rate-limit pages, Akamai
  "Access Denied", HTTP 429) by their markup first and their text second. A
  refusal that is still there after 8 seconds pauses that provider for 10
  minutes and reports `rate_limited`, so the daemon retries the paper later. A
  page that clears by itself inside those 8 seconds is not reported. A
  Cloudflare "Just a moment..." check is still a check you solve.
- **Nature pages now download, including Nature news items.** Every Nature page
  shows the same PDF control three times, so the Nature adapter refused every
  download as ambiguous. Adapter 0.2.0 uses the sidebar control and reads the
  DOI from `dc.identifier`, which news pages (`10.1038/d41586-…`) also carry.
- **A redrive no longer leaves the old tab beside the new one.** Opening a
  surface for a paper now retires that paper's other papio tabs.
- **The minimized work window's selected tab is no longer treated as in use.**
  It is closed with its job, which also clears blank "New Tab" tabs a
  download-only navigation left behind.
- **A queued handoff whose offer URL is gone is left for the daemon's re-offer,
  not rejected.** A same-URL re-offer of a queued institutional handoff dropped
  that job's URL but kept it queued. When the drive slot freed, the drain sent
  an empty `job_reject` for each such job, and older daemons made that
  terminal. A tabless re-offer now keeps its URL and drives, and a job with no
  URL (for example after a worker restart) is dropped locally for the daemon to
  offer again. The extension no longer sends `job_reject`.
- **A generic PDF link that returns the article's HTML now hands the drive to
  the article agent.** On a Nature page, the `citation_pdf_url` candidate
  downloaded HTML, and papio then reported nothing, so the drive held its
  provider domain until its lease expired. The agent now takes over the same
  drive and reads the article page. When the agent is unavailable, papio
  ends the drive with a provider outcome, attributed to the host's adapter
  when one exists. Every generic result without a successor now ends in one
  provider outcome.
- **Chrome saves a signed PDF viewer's own response instead of fetching it
  again.** A ScienceDirect or other signed viewer link returns HTML to a second
  request, so the one-time refetch failed for every ScienceDirect job. On
  Chrome 128 and later, papio's handoff tabs now download that PDF response
  into the job's papio folder instead of showing it in the viewer, and the
  daemon validates it as usual. The rule covers only papio's handoff tabs and
  the tabs they open, only PDF responses, and only until the job has its
  download. This adds the `declarativeNetRequestWithHostAccess` permission,
  which shows no install warning; it acts only on hosts papio can already
  reach. If the viewer still opens, papio shows the existing Send this PDF /
  viewer Download instruction with the reason (for example `viewer host
  permission missing`). An older Chrome keeps the one refetch. Firefox is
  unchanged and does not request the permission.
- **Closing an institutional sign-in tab releases its claim after a drive timeout.**
  Bringing the tab forward no longer erases the claim identity needed to
  report its later close, even when the timed-out job has detached from it.
- **Timed-out handoffs need page evidence before reporting sign-in.** An offer's
  `requires_auth` flag alone no longer puts an entitled article or an access
  denial into `auth_pending`, and neither does a publisher's header "Sign in"
  link. Only an authentication URL does. Otherwise, *papio* asks the operator
  to take over without holding the institution's sign-in slot.
- **The browser handshake reports the browser family.** Connected Chrome and
  Firefox sessions can now be identified by `papio browser sessions`; unknown
  browsers appear as `-`.
- **Title identity checks ignore typography, not different words.** *papio*
  accepts matching article titles with sentence punctuation, quote or dash
  variants, and diacritics. A different title still fails the work check.
- **JSTOR keeps entitled articles out of the login queue.** A turnaway
  account offer beside the primary PDF control no longer masks the article
  and holds an institution sign-in slot.
- **Closing a sign-in tab releases its materialization claim.** If a provider
  landing races the tab close, *papio* reports the lost owner instead of an
  authentication return. Other papers no longer wait on that dead tab's lease.
- **JSTOR recognizes its article identity correctly.** Its download control's
  `data-doi` is a numeric record ID, not a DOI. Papio now matches the article's
  title and separately checks that the primary control identifies the same
  record as the download route. Publisher terms still require consent.
- **Chrome keepalive survives its initial blank page loading.** Papio records
  its newly created tab while `about:blank` is pending, then opens the institution
  and schedules refreshes. A tab navigating elsewhere is still refused.
- **The popup no longer mistakes a hidden institution row for successful sign-in.**
  If a waiting paper cannot be mapped to an institution, Papio reports that
  sign-in is unconfirmed and keeps the paper's Open action available. The
  signed-in summary requires fresh evidence for every configured institution.
- **Institution keepalive recovers its own sign-in tab after a worker restart.**
  Papio records tab ownership before navigation, so unpinning or redirecting
  through an identity provider no longer loses the tab. Returning from sign-in
  resumes refreshes. Tabs without an ownership record remain untouched.
- **Duo push prompts remain part of sign-in.** A prompt without a login path
  no longer becomes an unsupported-publisher failure or consumes an article-agent
  attempt. Papio waits for the authentication flow to return.
- **Chrome institution keepalive creates its tab again.** Papio now creates
  the pinned tab before muting it, using the operations Chrome supports. A
  failed mute removes only the new tab so retries do not leave duplicates.
- **Queued article pages wait for their browser drive.** A page that finishes
  loading while another paper owns the drive no longer becomes an adapter
  failure. When its turn arrives, Papio checks the current page without
  navigating again, including publishers with no adapter.
- **A declined sign-in observation no longer stops the drive.** When the
  daemon answers a `claim_observation auth_returned` or `entitled_landing`
  with `rejected` or `stale`, the extension now classifies the bound tab's
  current page under the still-valid claim instead of dropping the entry
  silently. After a return the tab is standing on the provider, so the
  landing is assessed (and downloaded under the existing authority gates)
  regardless of whether the sign-in bookkeeping accepted the observation.
- **ScienceDirect recognizes its captured access-bar sign-in layout.** Paired
  purchase and institutional-access controls now offer sign-in guidance instead
  of an adapter-drift failure. PDF controls marked disabled are refused, including
  when they become disabled after planning. The signed-viewer download boundary
  is unchanged; this does not establish unattended ScienceDirect acquisition.
- **IOS Press downloads retain the normal background-tab behavior.** The adapter
  does not require bringing its page to the foreground.
- **Known adapter failures retain repair evidence under their real provider
  names.** The capture registry now covers every packaged adapter, including
  ScienceDirect, while preserving historical aliases. A regression checks the
  registry and sanitized drift frames; unknown providers remain observations.
- **An adapter download that returns HTML now frees its browser drive slot and
  stays parked across worker restarts.** The page remains available for the
  operator, and a later PDF can still be adopted. HTML alone does not establish
  missing access or adapter drift; late results cannot park a newer attempt.
- **PLOS ONE printable PDFs download through the browser handoff.** The
  extension recognizes the exact article-file route, which has no `.pdf`
  suffix, instead of reporting a missing HTML adapter. Supplement IDs, other
  hosts, and ambiguous queries remain excluded.
- **A different paper is reported as the wrong work, instead of adapter drift.**
  When a page's declared DOI or title disagrees with the request, papio stops
  without attempting its PDF or terms controls and offers the existing
  wrong-page recovery. Missing, ambiguous, or malformed identity metadata still
  requires assistance; it does not prove that the page names another work.
- **Unsupported provider pages no longer leave papers waiting for sign-in.**
  Loading an unregistered provider does not count as authentication. If sign-in
  returns to an unsupported page, papio records the missing adapter and releases
  the drive after a bounded render wait, without claiming successful sign-in or
  attempting a PDF download.
- **Generic downloads exclude files labelled as previews or partial documents.**
  A matching DOI and PDF metadata cannot override a link labelled as a preview,
  sample, abstract, supplement, or full issue. A separate full PDF remains
  eligible, and diagnostics record the excluded links.
- **Ebook Central no longer reports a broken ProQuest article adapter.**
  The book platform now follows the missing-adapter path and preserves its own
  diagnostic evidence. ProQuest article downloads keep their existing route.
- **An authorized institutional navigation now releases a paper from its old
  queued state before the provider page loads.** Reconnection also repairs that
  stale state after the daemon confirms the navigation. Loading papio's own
  access tab no longer reports a sign-in attempt.
- **PDF viewers that require an explicit download now release their browser
  drive slot after reporting a manual task to a compatible daemon.** The PDF
  stays open. Choose **Send this PDF** before using the viewer’s **Download**
  button; the notice alone grants no adoption authority. Older daemons retain
  the diagnostic-only behavior.
- **A PDF viewer opened during sign-in is recognised, and an HTML download no
  longer blames your library.** A child PDF viewer is recognised while its job
  still carries a sign-in status. The viewer notice does not arm a download or
  claim success. HTML download failures no longer speculate that the library
  lacks access.
- **EBSCO's HTML viewer is no longer downloaded as a PDF.** PDF-like path
  words alone no longer start a download. Known file routes still work, and
  EBSCO's adapter waits longer for its viewer to render before requesting the
  file. Its API may return a URL on the declared EBSCO content endpoint;
  unrelated hosts and paths remain refused. Execution checks the page's exact
  DOI, so EBSCO's title punctuation does not block the requested paper. Record
  pages without an executable viewer route report the planning refusal.
- **Springer downloads now select the article header's PDF control
  explicitly.** The same link also appears in a sticky banner; matching both
  made the planner refuse the download even though the page classified as an
  article.
- **A refused adapter plan now records its reason and, when enabled, a
  diagnostic capture after a bounded render window.** Papers no longer remain
  silently parked when the planner cannot identify one safe download target.
- **Springer article pages that offer institutional sign-in now remain sign-in
  pending instead of reporting no entitlement.** An available PDF still takes
  precedence. The change is verified against captured pages; live acquisition
  after this repair remains unverified.
- **ScienceDirect keeps institutional sign-in prompts open.** A Purchase PDF
  link beside an enabled institutional-access link no longer counts as proof
  that the library lacks access or sends the paper to document delivery.
- **Late PDF viewer events no longer repeat a completed download.** Viewer
  adoption checks the browser's job folder while the daemon validates the
  file, including after an extension worker restart. Download recovery also
  recognizes absolute paths and publisher filenames.
- **Page-authored PDF routes continue after sign-in.** Generic acquisition now
  accepts the live `awaiting_download` state reached on authentication return,
  while retaining the exact daemon authorization and single-download guards.
- **Annual Reviews downloads its PDF without a pop-up.** Papio uses the
  page's empty PDF POST form through the browser download API. The result is
  bound to the requesting job even when an older viewer window exists.
  Forms with fields, changed endpoints, and pages without the full-text and
  Open Access markers remain assisted.
- **Oxford chapter sign-in walls no longer look like adapter drift.** A
  captured chapter access wall with an institutional sign-in control is
  recognized as login required. Its PDF metadata does not authorize a download.
- **Click downloads tolerate an omitted empty follow-up target.** The executor
  preserves a valid plan when browser serialization drops that null field.
  It still refuses changed work evidence or a missing required follow-up.
- **Annual Reviews accepts an Open Access marker without its text span.**
  The adapter still requires the explicit access class, full-text container,
  matching work, and the page's PDF control.
- **Psychiatry Online binds the PDF link to the requested DOI.** A link for
  another paper remains assisted, even when the page identifies the right work.
- **Known adapter misses now produce repairable drift captures.** The daemon
  still requires a separate provider outcome before it promotes the evidence.
  Unknown providers keep development-only observations.
- **ClinicalKey downloads now bind to the requested article.** The adapter
  reads the title from the article header, without its toolbar text or section
  headings. It selects the header's PDF link rather than the repeated link in
  the sticky toolbar. A different title still prevents the download.
- **Europe PMC direct PDFs no longer enter the HTML adapter classifier.**
  The extension recognizes the exact `/api/getPdf?pmcid=PMC…` endpoint in a
  tracked tab or its correlated child tab. Downloads keep their existing
  job ownership and authority checks.
- **A paper brought back after a restart that lands on a terms page no longer
  stalls every other message for fifteen seconds.** The extension waited for
  the daemon's reply to its terms request from inside the very queue that
  reply had to travel through, so the queue parked against itself until the
  request timed out. The terms step now runs beside the queue instead of
  inside it; nothing about the terms flow itself changed.
- **ProQuest papers are fetched again instead of asking you to click.** Many
  library link resolvers send requests to ProQuest, and the adapter (now
  `proquest` v0.3.0) declared no way to prove the page shows the paper you
  asked for. *papio* refuses to download without that proof, so every ProQuest
  paper quietly became a manual click. The docview prints its title in a stable
  place, and the adapter now binds to it, so the download runs on its own. A
  page whose title does not match your request is still refused. Two other
  adapters (`primo`, `clinicalkey`) stay assisted on purpose: their captured
  pages expose no stable identity to bind, and a test now pins that refusal so
  it cannot be mistaken for a working automatic path.
- **A publisher sign-in now refreshes a resolver tab stranded on the identity
  provider.** The publisher landing already requested a library-session check,
  but that check found no library page while *papio*'s own tab remained on the
  old sign-in route. *papio* now leaves that visible route open, creates a muted
  background resolver tab, and reads the verdict there. If the browser refuses
  the replacement, the old sign-in tab and its recheck loop remain active. A
  recently verified session followed by an empty recheck now says both facts
  instead of replacing **Signed in** with **No library page open**, and it no
  longer offers a misleading **Sign in** button.
- **Signing in now counts, even when it took you a few minutes.** *papio* gave
  itself twenty seconds to read the page after a sign-in returned, then stopped
  without a verdict. A real sign-in takes minutes, and the browser usually
  stops the extension worker before the researcher finishes. *papio* now writes
  a marker only when it routes the exact federated login, then re-reads waiting
  pages on the one-minute wake that survives a worker restart. It checks at
  most three least-recently-checked pages per wake, stops after ten attempts,
  and never rechecks a paper whose download started. A full browser restart
  clears the session counters, so daemon re-offer remains the recovery. Before
  a re-offered job starts a download, *papio* checks the browser's durable
  download list for an in-progress item with that job's filename. This blocks a
  browser download from starting twice.
- **A dead sign-in page no longer holds your whole library queue.** When a
  sign-in tab reaches a page that cannot be completed — your identity
  provider's "Stale Request" dead end is the common one — the tab is still
  open, so *papio* treated it as a sign-in still in progress. It pointed every
  waiting paper at that page, reported "waiting for your sign-in", and renewed
  your library's one sign-in claim every few minutes. Renewing the claim is
  what stopped the timers that would otherwise have released it, so the wait
  had no end. *papio* now reads what the tab is showing before claiming a
  sign-in is under way. A page that cannot finish a sign-in releases the claim
  and asks you to open the paper again. Your next open builds a **new** sign-in
  request, which is the only thing a stale one accepts. Reloading the dead page
  could never have worked. *papio* already knew how to recognise these pages
  and had never once done so here. It only looked when a page loaded; reusing a
  tab that was already dead loads nothing.
- **A paper your library does not hold is now named as that, not as a broken
  publisher page.** Your library's search page offers to request the paper from
  other libraries when it cannot give you the full text. *papio* read that
  page, found no download link, and reported that the publisher had changed its
  layout — so the paper was filed as a fault someone needs to repair, and you
  were never told the plain answer. *papio* now says the library does not hold
  it. Nothing on the page states this: the same availability wording appears on
  records the library *does* hold, so the only difference is the missing link,
  and *papio* waits for the whole page before drawing that conclusion. *papio*
  also waits three times as long as before for that page to finish drawing, and
  a page that has not drawn is now reported as *papio* not being able to tell,
  rather than as the publisher's fault.
- **Provider error pages no longer look like adapter breakage.** ScienceDirect
  500 pages and Cochrane 404 pages were recorded as changed provider layouts.
  *papio* now requires the provider's exact error title and matching failure
  sentence, reloads up to three times, then leaves the existing action parked.
  It never files the transport page as adapter drift. An article merely titled
  “Internal Server Error” does not match.
- **Sign-in pages no longer enter diagnostic page captures.** The unknown-page
  path used to add the current redirect host to its own capture allowlist. A
  login, identity-provider, SSO, authentication, Shibboleth, or OpenAthens URL is
  now refused before that self-authorization. Unregistered provider pages remain
  capturable for adapter work.
- **ScienceDirect articles are recognised again, in both of its page layouts.**
  *papio* matched the page's **View PDF** control by requiring the link to
  *end* in `/pdf`. The real link ends in a download key, not a path, so the
  match failed on real pages and *papio* reported them as changed while they
  had rendered correctly. The saved copies *papio* tests against have those
  keys removed for privacy, so the old tests passed. *papio* now matches the
  path within the link. It also recognises a second layout: an entitled
  subscription article puts the control in the article's own actions area with
  no access bar at all, and *papio* used to read those fully-rendered pages as
  broken. Each layout is matched inside its own container, so a recommended
  article beside it can never be downloaded in its place, and a control that
  has not finished rendering still refuses to classify.
- **Pages that need to be on screen are now shown in every handoff layout.**
  Some publishers, ScienceDirect among them, build their download control only
  when the page is actually on screen. *papio* knows which providers need this
  and brings the page forward without taking your focus. That only worked when
  *papio* used its own separate work window. If you had chosen to group handoff
  tabs in your current window instead, *papio* did nothing, read the page before
  it had drawn, and reported the provider as changed. It now brings the tab
  forward in every layout, and still never takes your foreground.
- **A Wiley PDF-viewer landing now completes without another click.** A library
  resolver can land directly on Wiley's `/doi/pdfdirect/` file route. Chrome
  renders that route through its built-in PDF viewer, whose page body is empty.
  *papio* previously treated that empty viewer as a changed Wiley page and
  returned the download to you. The declared route now identifies the settled
  file before page classification, so a delegated tracked job downloads it
  without another human action. Validation then proceeds normally; auto-import
  still follows the job policy and configured zotio integration.
- **A fresh empty library no longer disconnects its browser session.** The
  daemon can omit zero-length task-family and required-turn arrays from an
  otherwise complete inbox-count response. The extension and daemon now agree
  that this exact zero means an empty list. Any non-zero complete count still
  requires its list, so a truncated response remains an error.
- **An open-access Elsevier paper is no longer left for you to fetch.** On a
  free-to-read ScienceDirect article the **View PDF** button points somewhere
  slightly different from the one on a subscription article, and *papio* only
  recognised the subscription shape. So the one kind of Elsevier paper that
  needs no sign-in at all was the kind *papio* handed back to you. It now
  reads both. It still only ever reads the button belonging to the paper you
  asked for: the same page carries PDF buttons for three suggested other
  articles, and those are never followed.
- **A paper that arrives after a sign-in is no longer ignored.** When a library
  route passed through a sign-in page on its way to the file, *papio* kept
  waiting for a sign-in that had already finished, while the paper itself sat
  open on screen unfiled. Arriving at the paper is now treated as proof that
  the sign-in is behind you.
- **Elsevier's dead institutional return is no longer mistaken for a live
  sign-in.** After a valid library sign-in, Elsevier can end its own
  organization-choice flow at an opaque `/resume/as/authorization.ping` page
  titled **Sorry**. *papio* treated that terminal page as ordinary
  authentication machinery, so the one institution sign-in slot stayed
  occupied while every other library paper waited behind it. *papio* now
  reports and surfaces that exact page as an authentication error. It does not
  click an organization choice or replay the expired OAuth state: both would
  guess at account identity. The normal continuation at the same URL stays
  untouched until Elsevier positively renders the terminal title.
- **A ScienceDirect paywall no longer looks like a broken adapter.** After a
  fresh institutional sign-in, ScienceDirect now renders **Purchase PDF** as a
  labelled `/getaccess/pii/<pii>/purchase` link and no longer uses the
  `.PurchasePDF` class *papio* knew. The real no-access page therefore fell
  through as `ui_changed`, kept the institution sign-in slot occupied, and sent
  you hunting for a PDF that your institution does not hold. *papio* now reads
  the new provider-owned purchase link as positive no-entitlement evidence.
  On Chrome, the **View PDF** rule still runs first, so a page that really
  offers the paper remains automatic; Firefox keeps every click-method adapter
  human-assisted because it has no filename-correlation hook. A no-access
  verdict also has to carry the requested paper's DOI — another article's
  purchase link cannot close this paper — and closes its parked provider
  surface with the claim-safe `handoff_parked` disposition. This releases the
  institution sign-in slot even when the daemon immediately requeues the paper
  into document delivery, instead of leaving every later library paper behind
  a browser claim whose work has already ended.
- **A paper whose PDF link was there all along is no longer handed back to you.**
  *papio* opens library handoffs in a hidden background window, and some
  publisher pages draw their download controls only once they are on screen.
  ScienceDirect is one: hidden, its page arrives without a working **View PDF**
  link, so *papio* concluded that the site had changed and asked you to fetch
  the paper by hand — while your own browser, once you looked at it, showed the
  link plainly. *papio* now brings that window into view, makes this paper the
  active tab inside it, and fetches the page again without taking your
  foreground focus. The active-tab step matters even after the work window is
  already open: a later paper can otherwise leave ScienceDirect in a
  background tab with the same disabled link. Nothing is asked of you, and
  pages that draw correctly while hidden are still never surfaced.
- **Bringing a hidden paper into view no longer makes *papio* let go of it.**
  When a publisher page will not draw while hidden, *papio* shows the window
  and makes that paper the active tab. It then read its own action as you
  taking the tab over, and let go of the tab for good — so the tab it had just
  revealed could never be tidied up again, and nothing knew which paper it
  held. *papio* now recognises its own action.
- **A PDF reached through your library now stays connected to its paper when
  the publisher changes.** A library route can end at a different publisher
  host. After *papio* asked you to finish that download yourself, it remembered
  only the library host, so Chrome saved the publisher's file to ordinary
  Downloads and the popup did not recognise a Cochrane `/pdf/full` viewer as a
  PDF. *papio* now recognises Cochrane's viewer and nested file routes, and an
  exact DOI keeps one pending manual download bound across the host change.
  Conflicting DOI signals or two pending jobs for the same DOI still claim
  nothing.
- **An open-access paper no longer reports that it is waiting for you to sign
  in.** *papio* gives each paper three minutes on screen to finish. When that
  time ran out it said the paper was waiting on your library sign-in, whatever
  the page in front of it was — so a freely downloadable preprint, on a page
  with a download link and no sign-in anywhere, said that every three minutes.
  It counted in the toolbar badge, and it took your library's one sign-in slot
  from the papers that genuinely needed it. Running out of time says nothing
  about a sign-in, so *papio* now only reports one when the paper's route was
  announced as needing a sign-in, or the page it is on really is a login page.
  A paper that simply ran out of time still asks for you — it moves to the same
  waiting list, with the same **Open** button, and says it is waiting on you to
  continue rather than to sign in.
- **A paper waiting for another paper's sign-in stops hammering the daemon.**
  *papio* signs in to one institution at a time, so while one paper is signing
  in the rest are told the slot is busy. Each of those refusals arrived on the
  daemon's two-second poll, and *papio* answered every one by building a tab
  scaffold and asking again — so a paper waiting behind a sign-in asked, was
  refused, and tore its own scaffold down about thirty times a minute, for as
  long as the sign-in took. It now backs off instead: fifteen seconds, then
  thirty, a minute, two, four, settling at five minutes, and it wakes
  immediately when the daemon says the institution is free. The wait is held in
  a browser alarm rather than in *papio*'s memory, so it survives the browser
  suspending the extension — the same lesson the stranded sign-in tab taught.
  The refusal itself is unchanged: the scaffold is still retired at once, and
  only a busy institution schedules the wait. While it waits, *papio* keeps the
  paper's record, so the retry resumes against the sign-in slot the paper
  already holds instead of asking for a new one.
- **A paper no longer collects one leftover tab per attempt.** When a handoff
  drive timed out, *papio* asked to close its tab while claiming the tab was an
  idle scaffold it had never navigated. That claim is false for any tab a drive
  has actually opened and steered, so the daemon correctly refused the close
  and the tab stayed — one stranded tab per attempt. *papio* now states the
  fact that is true (it has parked this handoff and is driving nothing through
  the tab), which is the same thing its own repair pass already said, so the
  tab is retired on the first ask.
- **A close interrupted by the browser suspending *papio* keeps its own
  reason.** A close already agreed with the daemon but not yet carried out is
  retried when *papio* wakes; that retry silently downgraded its reason to the
  one reason the daemon must refuse, so an interrupted close could never
  complete.
- **A sign-in that returns to the page you are already on no longer reloads
  it.** Finishing a library round-trip sent the tab to the resolver link again
  even when the tab was already showing exactly that page. Asking a browser to
  go where it already is is never free: it throws away the rendered article,
  and at publishers who screen automated traffic it summons a fresh "prove
  you're human" check — one *papio* caused and then handed to you to solve. It
  now navigates only when that would actually move the tab.
- **The tab group is named "papio", and nothing else.** It used to append the
  title of whichever paper was on screen. With more than one paper in the group
  that label named an arbitrary one of them, the tab strip already shows every
  title, and a group is a place, not a status line.
- ***papio* now actually downloads the paper it has identified.** The single
  defect behind "the PDF button is right there and nothing happens": the
  download plan is handed from the page to *papio* and back again, and that
  handoff silently discards any field set to "nothing". The final safety check
  then compared those fields against "nothing" exactly, found them missing
  rather than empty, and refused — every time, for every publisher whose
  download link needs no special handling. A paper could be recognised again
  and again without one download being attempted.
- **A paper whose sign-in resolves is no longer left standing on the article
  doing nothing.** When *papio* re-opened its own tab to finish a library
  round-trip, it assumed the resulting page load would arrive as a fresh event
  and grab the PDF there. If that navigation resolved back to the page the tab
  was already showing, no event ever came, and the one event that could have
  grabbed the paper had already been spent — so *papio* sat on a fully loaded
  article, PDF link on screen, until the attempt timed out. It now re-checks
  the tab where it stands.
- **A sign-in finished by one event is no longer thrown away by the next.**
  Several browser notifications describe one page load, and whichever one
  finished the sign-in left the others holding stale information. Those were
  discarded outright, including the notification that would have fetched the
  paper.
- **When *papio* decides not to download a paper it can see, it now says why.**
  Every reason for declining — not delegated, a download already latched, the
  page moving under the plan, no usable link — was silent, in the console and
  on the wire both. That silence is why a paper could sit correctly identified
  and never fetched with nothing to read anywhere.
- **Leftover tabs are now cleaned up while *papio* runs, not only just after it
  starts.** The cleanup pass ran twice, both within ninety seconds of startup —
  always before the three-minute timeout whose leftovers it exists to collect.
  It now also runs on the one-minute upkeep wake, at most every five minutes, so
  a tab nothing points at is retired within minutes instead of surviving until
  the next time you reload the extension.
- **A security check you solve is reported, so it stops counting against the
  paper.** *papio* already noticed when a check it drove into was gone and
  resumed on its own — but it told the app nothing, and the app stops driving a
  paper after three attempts that achieved nothing. A check counted as one of
  those attempts even after you solved it, so three solved checks retired the
  paper. The extension now reports the check clearing. Timing only: the
  publisher that showed the check never crosses the channel.
- **Pages behind Cloudflare are no longer all read as security checks.**
  *papio* treated the presence of one Cloudflare script as proof of a bot
  check. That script is injected into ORDINARY pages on sites that enable
  Cloudflare's JS detections, so on those publishers every page — including the
  article you are reading — looked like a check, and looked like one forever,
  because the script never goes away. *papio* now looks for what actually
  distinguishes Cloudflare's wait page — its title, its text, and a real
  widget.

  This was the reason a solved check kept nagging, and it also means fewer
  papers get parked and fewer publishers get cooled off for no reason.
- **A security check you have already solved stops nagging.** That ask only
  ever went away if *papio* caught one specific browser event for that exact
  tab. Chrome puts extensions to sleep after about thirty seconds idle and
  solving a CAPTCHA takes longer than that, so the event could simply never
  arrive — and then the **Needs you · Security check** card asked forever for
  work already done.

  *papio* now re-reads the page itself every minute, on the one timer that
  survives being put to sleep, and keeps the ask **only** while it can actually
  see a check on that tab. If the tab is gone, or the page reads normally, or
  *papio* cannot read the page at all, the ask retires — because an ask it
  cannot justify should not outlive the reason it was made. If the wall really
  is still there, the next attempt runs into it and says so again.
- **The popup no longer resizes itself over and over.** Opened, and sometimes
  after a click and a mouse-off, it flickered between two widths as fast as the
  screen could draw. A browser popup has no window size of its own — Chrome
  measures the page and sizes the window to fit — so the stylesheet asking for
  "380px, or the window's width, whichever is smaller" was asking for a width
  defined by itself. There is no answer to that question, and the browser kept
  trying, forever, with nobody touching it. The width is now simply 380px, and
  the scrollbar's space is always reserved so a line of text appearing cannot
  start the same argument about height.
- **Tabs *papio* opened for a paper it never finished are now cleaned up.**
  When a paper reached your library's sign-in and *papio* ran out of time
  waiting, it always meant to close that tab — but every one of those closures
  was silently refused, so the tab stayed open forever, and a new one appeared
  for the next paper. *papio* now retires those surfaces.

  A tab you pin, or move out of *papio*'s group or window, is never taken. The
  tab in front of you closes only after you look away. Both checks run twice —
  once before the close and once in the same instant as it — so a click that
  lands mid-close postpones the close.
- ***papio* now closes its own inactive working tab when the daemon retires the
  handoff — even after either side restarts.** Provider pages used to outlive
  cancelled and finished papers forever because a navigated materialization had
  no authorized closing reason, and both the daemon's cancel index and the
  extension's job lookup were worker-local. Cleanup now acts from either live
  job state or a modern same-browser-epoch birth record, asks the daemon for a
  one-use, binding-scoped `job_inactive` authorization, and closes only an
  inactive tab still inside *papio*'s work window or tab group. After removal,
  its durable claim identity reports `owner_closed` so the daemon can consume
  the token and free the institution's sign-in slot. Pinned tabs, tabs you
  moved out of *papio*'s group or window, and tabs from before a browser
  restart remain yours.
- ***papio* no longer mistakes its own focus for you taking a tab over.**
  Opening a paper brings its tab to the front, and *papio* read that activation
  as "the human is using this now", permanently, so every tab it opened became
  one it could never tidy up again. Activating a *papio* tab no longer hands it
  to you. *papio* never closes the tab you are looking at, and when you move to
  another tab, the working tab you left behind retires itself if its paper is
  over.
- **Chrome's network-error page no longer stays in the *papio* group.** Once
  the daemon acknowledges that exact navigation failure, the extension closes
  the abandoned surface through the same one-use transaction. It does not
  retry automatically while the network may still be unavailable.
- **Asking for a paper's sign-in no longer opens two tabs for it.** *papio* was
  racing itself: the daemon answers a request to open a paper by both starting
  the paper's own working page *and* telling the extension to bring that paper
  to the front — and the extension answered the second half by minting a
  *separate* sign-in tab of its own. You got two *papio* tabs for one paper,
  one of them stranded on an internal placeholder page while your library
  sign-in loaded in the other, and papio watching the wrong one. It now waits
  for the single page it is already building.
- **papio no longer loses track of which tab your sign-in is on.** The daemon
  re-offers a paper's institutional work whenever it reconnects — after a
  restart, say — and *papio* treated that as "no tab yet", even when your
  library login was already open in front of you. The paper let go of its own
  tab: your sign-in was left stranded, nothing you did on that page was
  noticed, and the next attempt opened a *second* tab for the same paper
  instead of using the one you were looking at. A re-offer now refreshes the
  paper's claim without disowning its tab.
- **A leftover *papio* placeholder is cleaned up instead of becoming the
  paper's tab.** Every institutional paper starts on a blank *papio* page that
  is then sent to your library. If a second blank page was ever left behind,
  the next tidy-up pass mistook it for the paper's real tab — because the real
  one had, correctly, moved on to your library's sign-in — and told the daemon
  that the empty placeholder was where the work was happening. The paper then
  waited forever on a page nobody was looking at, while the sign-in tab you
  were actually using went unwatched. Leftover placeholders are now retired,
  and the tab holding your sign-in stays the paper's tab.
- **papio no longer cancels a paper by tidying up after itself.** When *papio*
  closed one of its own working tabs — a duplicate it had just replaced, or a
  placeholder it was finished with — it then told the daemon the tab had
  closed, and the daemon read that the only way it could: as you giving up on
  the paper. The paper was cancelled, seconds after you asked for it, with
  nothing on screen to explain why. *papio*'s own closes are now marked as its
  own, so they retire the tab and keep the paper; closing a *papio* tab
  **yourself** still cancels the paper, exactly as before.
- **Closing an abandoned sign-in tab frees the other papers immediately, even
  hours later.** Giving up on a library sign-in released that institution's
  single sign-in slot only while *papio*'s background worker happened to still
  be awake — and the browser shuts that worker down after about thirty seconds
  of quiet. Close the tab after that, and nothing was reported: every other
  paper waiting on the same sign-in stayed silently parked for up to half an
  hour, and pressing **Open** on one appeared to do nothing at all. Each tab
  *papio* opens now carries the sign-in it belongs to in its own durable
  record, so closing it reports the abandonment whether or not the worker was
  still running.
- **The placeholder page *papio* opens for institutional work now loads.** It
  was pointed at a file that shipped one directory away, so every tab *papio*
  opened for a paper behind your library rendered the browser's own *"Your
  file couldn't be accessed"* error instead of the placeholder — visible in
  the *papio* tab group, and alarming for something that is meant to be
  invisible plumbing. The page's location is now derived from the extension's
  own manifest, the way every other *papio* page already was.
- **A tab you are looking at is never pulled back under papio's control.**
  Rediscovering an existing placeholder page could flip it back to inactive and
  re-adopt it, and could close a duplicate it had never proven it owned.
  Rediscovery now adopts only a tab whose birth record proves it is papio's
  own, keeps a tab you have pinned, and retires a proven duplicate through the
  daemon-authorized close — an unproven one is simply left alone. The close of
  a tab you are using waits until you look away, and a touch that lands
  *during* a close postpones it the same way.
- **A close that was authorized just before the extension restarted now
  finishes instead of stranding the tab forever.** The restart replay ran
  before the daemon handshake had supplied the authority it needs, so it
  silently did nothing — every restart repeated the same dead race. The
  daemon now tells a reconnecting extension its live holder generation in
  the handshake itself, and that acknowledgement re-runs the pending close.
- **A second sign-in gate for the same paper reports its progress again.**
  Login/wall progress events were de-duplicated per paper rather than per
  gate, so a paper whose first sign-in ended without success could never
  report the second gate — its siblings stayed parked. And a page that
  failed to *load* is no longer mistaken for a login wall after an
  extension restart: the navigation-error marker now survives the worker.
- **Send PDF works again.** It was refused in every browser, every time, with
  *Reload the papio extension to finish updating* — advice that could not work,
  because reloading never changed the thing being complained about. The
  extension was not telling the daemon it could grab PDFs at all, so the daemon
  turned down a capability the extension had had all along.
- **Pressing Send PDF a second time no longer says "PDF sent to papio" while
  doing nothing.** *papio* keeps one request per paper, so a second press was
  answered "you already have one of those" — and that was reported as a
  success, for a paper nothing was fetching. Worse, a paper left in that state
  could never be sent again: every later press repeated the same false
  reassurance. The second press now resumes the request against the page you
  are looking at and asks for the one click that can finish it. If the earlier
  attempt belongs to a browser session that is gone, *papio* clears it and starts
  a fresh one; if it cannot be cleared safely — because something may still be
  arriving — you are told that instead of being told it worked.
- **A paper served on an expiring link now reaches *papio* instead of
  stalling.** Publishers such as Silverchair — JAMA and Oxford University Press
  among them — hand your browser a single-use link. *papio* was asking for the
  file a second time, and being told *"Your session has timed out"*, so **Send
  PDF** fetched an error page and then went quiet. It now recognises a link
  that can only be used once and, rather than trying, asks you to press the PDF
  viewer's own **Download** button — the file is already in your browser, so
  nothing is fetched twice. *papio* takes that file and reads the paper's
  identity out of it; when the document does not name itself anywhere *papio*
  can see, it waits in your inbox to be identified rather than guessing.

  On Firefox this is declined outright rather than half-promised. Firefox gives
  an extension no way to adopt a download it did not start itself, so *papio*
  now says to open that paper in Chrome instead of asking for a **Download**
  click it could never act on. With the daemon's native helper set up, Firefox
  saves the open PDF instead (see Added).
- **The viewer's Download button files the paper you are reading, not the one
  the tab was opened for.** A tab *papio* opened for one paper and you then
  reused for another was steering downloads into the first paper's folder while
  the request for the second went unanswered. The paper you named when you
  clicked **Send PDF** now wins over what the tab used to hold. Nothing was
  misfiled by this — the file was checked against the citation and set aside
  for review — but it cost you a review that had no reason to exist. On Chrome,
  a download that matches both a *papio* handoff still working in that tab and
  a waiting **Send PDF** goes to neither: *papio* says why and offers the two
  ways out — finish or cancel the paper in that tab, or cancel the **Send
  PDF**.
- **A download that fails instantly is reported instead of leaving *papio*
  waiting.** When a link failed the moment it was tried, the failure arrived
  before *papio* had finished learning which download it belonged to, so it was
  dropped: the request stayed open, and the one download *papio* permits itself
  at a time stayed spoken for, so the next **Send PDF** answered *busy* until
  the browser restarted the extension on its own schedule. The failure is now
  noticed straight away and you are told the link did not work.
- **A paper is no longer left unfiled because its PDF's link confused *papio*.**
  On ACM and Springer, and on any link that carried a DOI beside other
  parameters, *papio* could read the DOI wrong and then look for a paper that
  does not exist — so **Send PDF** appeared to fail on papers it should have
  handled without a thought. It now keeps the identifier separate from the rest
  of a link, so what it looks up is the paper and nothing else in the address.

  Two consequences worth knowing. Where a link carries a DOI alongside a private
  access token, that token is no longer mistaken for part of the paper's
  identity — it used to be stored as such. And where a link points at something
  that is *not* the paper — a supplementary file, a cited-by list, a preprint's
  full-text view — *papio* now leaves it for you instead of filing it under the
  article, because a supplement filed as the paper it accompanies is the one
  mistake you would never notice.
- **Private link details no longer leave your browser when you send a paper.**
  Publisher and library links routinely carry signed tokens and interlibrary-loan
  tickets, which work like passwords. *papio* now shares only the publisher's
  site, never the rest of the link — on every path that files a paper from a
  page, not just the one this started with. A page title that is really an
  address is dropped too, rather than kept as the paper's title.
- **Send PDF is decided before you press it, and never refuses because another browser is connected.** The button used to render enabled whenever a delivery was not already in flight, so a refusal *papio* could have predicted arrived only after the click — including one that named internal machinery and was not warranted in the first place, since saving a PDF you are looking at has nothing to do with which browser receives the papers *papio* finds. The button now reports what is actually known: it stays enabled when nothing is known to be missing, disables while a send is in progress and says so as progress rather than refusal, and disables with the remedy on it — and on its accessible label — when *papio* genuinely cannot save PDFs. Enter is stopped by the same state as the click. Every refusal *papio* can send now has its own plain sentence naming what to do; a refusal from an older *papio* falls back to its own wording unless that wording is internal, in which case a plain sentence is shown instead. No message this browser can produce says "holder", "permit" or "negotiated".
- **A browser that is waiting for its turn is no longer a dead end.** While another browser held the connection, this one received no acknowledgement at all, so it believed *papio* supported nothing and refused the inbox, page acquisition and Send PDF locally without ever asking. It is now acknowledged as waiting: everything you start here works, while the offers and handoffs *papio* initiates continue to go to the browser that holds the slot, and page capture — which only that browser can do — is declined here on purpose. The popup no longer claims this browser "gets no papers until you switch it", which stopped being true.
- **A refused cancellation is no longer reported as a cancellation.** Any outcome that was not an explicit conflict was treated as success, so a download *papio* declined to cancel was shown as cancelled.
- **The popup and the Options page say when an action fails.** If the history
  page could not open, the popup closed and said nothing; it now stays open and
  says why. If Options could not save a feedback, catch-up or handoff
  preference, the control kept the new value as if it had been saved. It now
  says *papio could not save this preference* and returns to the saved value.
- **A library-session check is no longer skipped after a slow settings load.**
  If a session check became due, or keepalive paused for a new sign-in, while
  the extension was still loading its settings, the late load could erase that
  state, and the next wake did not check the session again. The newer state now
  survives the load.
- ***papio* no longer reloads or redirects a sign-in tab you are typing in.**
  When a sign-in succeeded in another tab, *papio* reloaded the waiting sign-in
  tabs and sent resumed papers back to their pages, even the tab in front of
  you. That erased anything you had typed. *papio* now leaves the tab you are
  looking at alone, and your own sign-in in that tab still moves the paper on.
- **A security check that clears by itself no longer asks you to solve it.**
  Some Cloudflare checks pass in a few seconds with no action from you. *papio*
  raised a **Security check** ask the first time it saw one and ended the
  drive, so a page that became the article moments later still waited for you.
  A check must now still be on the page after 8 seconds before *papio* asks
  you. A redirect loop is still reported at once.
- **A paper keeps its tab when Chrome will not add it to the *papio* group.**
  Chrome refuses to group a tab when the focused window is not a normal browser
  window, for example a DevTools window. *papio* then gave up the drive but
  left the new tab open, so each retry added another tab and the paper did not
  move. *papio* now keeps the tab and the drive, and creates a new group in the
  tab's own window.
- **The popup no longer offers to add a paper *papio* is already fetching.**
  When *papio* held a paper's DOI as a `https://doi.org/` link, the popup did
  not match it to the same DOI on the page, so it offered **Acquire** again.
  Both forms now match.
- **The inbox Open button for a paper you fetch yourself goes through your
  library.** It opened the paper's own link, which for a paywalled paper is the
  publisher's paywall. It now asks *papio* for your library's route when you
  press it. When no library route applies, as for an open-access paper,
  **Open** uses the paper's own link.

## [0.14.0] - 2026-08-14

### Added
- **Provider effects reconcile safely after a service-worker restart.** The
  extension negotiates `effect_permit_v1`, persists only the daemon-issued
  permit identity after authorization, and reports exact bounded observations
  for generic/direct downloads, PDF grabs, configured terms acceptance, and
  institutional navigation. Missing or ambiguous completion remains occupied
  in the daemon instead of authorizing a second click or download; old daemons
  return `unsupported` and no protected effect starts.

- **The extension surfaces honest, recoverable progress.** The inbox now uses
  action-first information architecture with one local feedback strip, and
  hoists repeated guidance only from daemon-authored family run keys. The
  toolbar badge counts effective required turns by default, with
  **Decisions waiting**, **Everything pending**, and **No number** options.
  Activity is pageable with a browser-local read watermark, while the popup
  shows the negotiated pulse vocabulary and current-page lens. Focused popup
  and inbox presence is sent through the privacy-minimal
  `surface_presence_v1` hint. Page-bulk acquisition accepts 1–200 canonical
  keys as durable cohorts, chunks them under the wire bound, and replays
  unresolved chunks safely across worker suspension and browser restart.

- **Firefox asks once before page captures leave the browser.** The Firefox
  build now declares website-content data collection (Firefox 140+ shows the
  built-in consent at install); on Firefox 128–139 sanitized failure captures
  are not transmitted to the local *papio* app until a one-time settings
  checkbox is enabled. Chrome behaviour is unchanged.
- **Unrecognized provider pages get a generic, identity-proven attempt.**
  When no adapter recognizes a page during a delegated handoff, the
  extension now reads the page's citation metadata and — only when the
  page's DOI exactly matches the requested work — tries at most two
  strictly-sequential candidates (the declared `citation_pdf_url`, then a
  unique article PDF link) before parking. Assisted jobs record the evidence
  without downloading anything, ambiguous pages stay hands-off, and every
  attempt is capped per drive even across extension restarts.

### Changed

- **Assisted jobs never act on their own.** When a job's negotiated access
  mode is `assisted`, the extension no longer clicks provider download
  controls, starts direct-file downloads, or navigates on the job's behalf —
  it records what a click would open and leaves the action to you, while
  anything you download or open yourself is still adopted.
- **The requested paper is checked before an automatic download.** When the
  provider page exposes a DOI in its citation metadata and it does not match
  the job's DOI, the automatic download is refused and the mismatch is
  reported as the wrong work instead of silently filing the wrong PDF.
- **The impact summary no longer estimates time saved.** The popup footer and
  the history page dropped the "Est. time saved" figure and its five-minutes-
  per-paper assumption. *papio* counts what it did — papers acquired and the
  share of finished acquisitions that succeeded — and no longer multiplies a
  count by an invented per-paper duration.

### Fixed

- **Popup refreshes no longer starve on a slow daemon read.** The periodic tick
  now waits for an in-flight refresh instead of repeatedly superseding it, so
  disconnected and slow-start states eventually render. Action labels wrap
  rather than clipping in the narrow popup.
- **Scanner consent and revocation stay accurate under concurrency.** The
  consent prompt now states that detected identifiers go to the local *papio*
  app, while short citation labels stay in the browser, matching the actual
  ownership-check wire payload. Revoking one allowed origin disables only that
  row while other origins remain usable.
  The catch-up setting's label and explanation now stack instead of running
  together on one line.
- **Manual-download actions use an unambiguous label.** The inbox now says
  **Open link** instead of **Open source**, avoiding both open-source and
  open-access readings while keeping **Open tab** reserved for focusing an
  existing *papio* handoff tab.
- **Repeated handoffs no longer stack duplicate tabs.** After a service-worker
  restart the extension recovers the job's existing broker tab from its
  durable ledger instead of opening another copy for every re-offer.
- **Manual PDF delivery stays attached to the row you opened.** Opening a
  manual-download item now pins that existing job through later daemon
  re-offers, long login flows, and MV3 restarts. Re-offers merge adapter and
  host fields onto that pin instead of replacing it. **Send PDF** joins by the
  current tab, then a unique page DOI, and only then the Open pin when it owns
  this tab — a DOI-less PDF in another tab is identified from the file rather
  than bound to whichever row was opened last. **Send PDF** works directly on
  recognized SAGE, Taylor & Francis, and Cell journal PDF viewers. Selecting
  another Open row now also revokes the old row's tab authority, so a native
  download cannot be adopted into that stale job and rejected as the wrong
  paper. On Chrome, a provider-started download from the selected landing host
  is steered into that job automatically instead of landing loose in Downloads.
  ScienceDirect asset viewers are deliberately not re-fetched — that endpoint
  can return `init.html` outside the viewer navigation. **Send PDF** now arms
  the current viewer for the job and asks for the viewer's own Download button;
  the popup keeps showing that instruction, then **papio adopted PDF
  (validating)** after the daemon acknowledges adoption. Viewer tabs remain
  open intentionally so papio never closes user-visible reading context.
- **On-screen PDFs on publisher CDNs are grabbed again.** A PDF viewer tab
  landing on a host outside the provider's own domain (e.g. a ScienceDirect
  asset CDN) is now adopted when exactly one driven job matches it.
- **Send PDF without a page DOI identifies the file.** On Chrome, a DOI-less
  PDF now uses download steering to identify the file itself instead of
  claiming the job has no DOI. Opening a manual-download row with an adapter
  resumes driving that tab, and closing that tab keeps the pinned job awaiting
  download.
- **Institution-session status stays attached to the right institution.**
## [0.12.0] - 2026-08-10

### Added

- **Institutional sign-in now starts only when you click Open.** A cold
  `handoff_link_v1` offer stays tabless in the inbox and popup; that explicit
  click reserves the institution's one shared login claim, asks the daemon for
  a fresh route, and creates exactly one managed tab. Concurrent papers focus
  or wait behind the same sign-in instead of opening duplicate IdP tabs.
  One-use routes are discarded at tab materialization and never enter browser
  storage or the managed-tab ledger. Worker restarts recover the live tab,
  claim, and completed login-wall landing without persisting the entity ID.

- **Inbox: "downloads access required" items.** When the daemon cannot read
  the Downloads adoption folder (macOS privacy consent), the inbox shows a
  required-attention item naming the blocked path and the System Settings
  grant; it clears itself once access is restored and the download is
  adopted. Dismissing the item never cancels the job.
- **Workspace: a green ✓ marks papers already in your library**
  (`owned_with_pdf` rows), alongside the existing eligibility states.
- **"Select papers on this page" — bulk selection from a reference list,
  bibliography, or results page (ADR-0019).** The popup gains a scan action
  beside the existing single-paper Acquire button. Clicking it runs one
  top-frame `scripting.executeScript` under the ordinary, temporary
  `activeTab` grant — there is no persistent scanner, no dynamic
  content-script registration, no `MutationObserver`, and no standing
  all-sites grant; a page whose list has since changed is rescanned with an
  explicit **Rescan** control, not a background watcher. Detection runs
  entirely inside that tab and is local-only: recognized links (`doi.org`,
  publisher `/doi/10.x` paths, arXiv, PubMed) and explicitly labeled text (a
  strict DOI, `arXiv:<id>`, or `PMID: <digits>` — an unlabeled bare integer
  is never treated as a PMID), each paired with a short citation label from
  its nearest bounded container, capped at 200 raw candidates with
  truncation always reported, never silent. Results open a new full-tab
  selection workspace, one per scan (`?scan=<id>`), showing the source
  page's title, origin, and scan time entirely from the local snapshot.
  Rows start **unselected**: `owned_with_pdf` and already-queued rows are
  disabled, and every other state — including an incomplete lookup or a
  previously-unavailable mark — stays checkable, because an incomplete or
  failed check is `unknown`, never a negative ownership fact. The primary
  action reads "Acquire all *N* eligible" until a row is checked, then
  morphs to "Acquire *N* selected"; submission caps at 50 per batch (the
  existing batch limit, distinct from the 200-item detection cap), and rows
  past the cap are not auto-chained — they stay selected or unselected for
  the next submit. The workspace marks itself expired if the background's
  bounded scan store has since dropped the snapshot. Nothing is sent
  anywhere until you click "Select papers on this page": the daemon lookup
  that follows sends only the detected identifiers, never the page's title,
  URL, or surrounding text, and the submitted batch's manifest records only
  the page's bare scheme+host origin, never its path, query, or title. No
  scholarly service is contacted until you submit selected papers. Requires
  the daemon's `page_bulk_acquire_v1` feature, negotiated over
  `hello_ack.features`; an older daemon that never advertises it fails the
  scan with a plain error instead of silently doing nothing.
- **Page-bulk rows now show what your Zotero library already has.** Each
  row's status merges the daemon's own ready-bundle and queue state with a
  zotio library lookup: `owned_with_pdf` and `owned_missing_pdf` marks
  (with the owning item key, for missing-pdf rows) come from your personal
  library, not a guess. When the library lookup is stale, fails, or zotio
  isn't configured to answer, the row reports the new `ownership_unknown`
  status — labeled **Library check unavailable** — never a false "not
  owned". `owned_with_pdf` rows stay disabled and unselected exactly as
  before; an `ownership_unknown` row stays checkable, the same as any other
  unresolved state.
- **Selection workspace scans report an honest "how many records were on
  the page" count.** For a page whose result-list shape the scanner
  recognizes structurally — definition-list rows, a reference/citation
  list, or a repeated card grouping, each needing at least two matching
  entries to count as a list — the scan attaches a
  `rendered_record_count_hint`: a single integer count of visible result
  records, read from element structure only. No title, URL, query string,
  or document id is ever inspected to produce it, and it never leaves this
  page: it rides only the `page_bulk_status` call to feed the daemon's own
  aggregate `papio stats page-bulk` reporting, and stays absent, never a
  guess, when no recognized page shape is found.
- **The inbox renders document-delivery reconciliation.** A parked
  ILL/document-delivery request now appears as its own `document_delivery`
  item, always showing its provider, provider reference, and current
  state, with attention-driven styling — a quiet, muted treatment for
  `working` items papio is still handling on its own, an emphasized accent
  for `required` items waiting on you, and a subdued informational accent
  for `advisory` items. Two new mutating operations, **Confirm exists** and
  **Confirm absent**, drive Decision 4's reconciliation for a request stuck
  in `unknown_outcome`; a third, **History**, opens the request's own
  history without mutating anything. A stuck request's card also explains
  itself: "papio paused automatic polling until you confirm what the
  library has on file for this request."

- **One sign-in tab per institution.** Three papers that all need the same
  institutional sign-in used to each open their own IdP login tab — logging
  in on one never resumed the other two, which sat on a dead resolver page
  until the operator noticed and drove them by hand. A handoff whose login
  wall would open a *second* tab at an IdP already being signed in on now
  parks instead, quietly, at the provider page it was already on. Completing
  sign-in in the one open tab resumes every paper waiting on that
  institution automatically, through the same two-at-a-time drive governor
  as any other handoff.
- **Open PDF tabs can now be grabbed from the selection workspace.** When the
  tab URL has no recognizable identifier, Chrome offers a one-click grab row;
  Firefox shows the row disabled with honest download-steering guidance, and
  grab outcomes report job creation, existing library ownership, or the need
  for an identifier directly in the row.
- **Inbox renders recoverable PDF grabs.** A captured PDF without an
  identifier now appears as a required-attention `pdf_grab` row with its
  state, identifier guidance, and a dismiss action that removes only the grab.

### Changed

- **Waiting sibling handoffs are now one actionable sign-in.** The browser
  stores only opaque claim digests, drops pre-r6 raw claim keys on restart,
  and renders sibling papers as working while the owner's institution sign-in
  remains open in another tab. The waiting overlay expires back to the
  daemon's required rendering if the owner does not finish in time.

- **OpenAlex works-search pages now detect every result on the page.**
  `openalex.org` result cards carry no `doi.org` anchor at all — the title
  itself links to `openalex.org/works/w<digits>` — so the bulk-selection
  scanner previously caught only the rare row with a stray publisher DOI
  link. It now recognizes the OpenAlex work-id link directly (`openalex`
  kind, normalized to uppercase `W<digits>`), so a page of 25 works detects
  all 25. A card that also carries a registered DOI/arXiv/PMID link still
  produces exactly one row, keyed on that registered identifier.

### Fixed

- **The Institution session card no longer invents "unknown" two minutes
  after a verified sign-in.** Inconclusive probe outcomes (`no_tab`,
  `no_markers`, and the rest) still resolve to their own honest labels, but
  an aged decisive verdict now retains what papio actually verified:
  **Last verified signed in — rechecking** or **Last verified signed out —
  rechecking**. The popup schedules one bounded probe for that verdict
  timestamp and deduplicates it, rather than converting durable signed-in
  evidence to unknown or injecting another probe on every five-second
  refresh.

- **A dropped daemon connection no longer leaves the browser talking to
  itself.** Every asynchronous message handler now always answers. When the
  native port died mid-request, the handler simply stopped, and Chrome filled
  the silence with its own "message channel closed before a response was
  received" — which is what a selection workspace showed after the daemon
  disconnected, above ten rows frozen on "Checking availability…". Failures
  now come back as papio's own sentence, including for runtime errors the
  extension does not recognise.
- **Heartbeat triage counts negotiate the daemon's advertised schema again.**
  The extension had started sending triage-snapshot schema versions on the
  separate counts request, then rejected its own frame before native messaging
  could send it. Keepalive refreshes now request counts schema 2 only when the
  daemon advertises that capability, preserving badge and inbox refreshes
  across compatible daemon versions.
- **Entitled ScienceDirect pages no longer fall through to `ui_changed` or
  download Cookie Notice HTML.** The live article layout exposes its PDF
  through the primary access-bar link, not the `citation_pdf_url` metadata the
  adapter expected. Papio now recognizes and activates that exact article
  control, then adopts the PDF viewer ScienceDirect opens, without confusing
  related-paper PDF links for the requested work.
- **PDF-grab status pulls reached no handler in a built extension.** The
  message type was missing from the dispatcher's accepted list, so a reopened
  grab workspace could never recover its state from the daemon. The list and
  the handlers behind it are now pinned equal by a test that fails if either
  side gains an entry the other lacks.
- **The selection workspace stops claiming "0 eligible" before it knows.**
  While availability is still unknown the button says so and stays disabled,
  and the workspace reloads by itself once the daemon reconnects instead of
  asking you to retry papio's own work.

## [0.10.0] - 2026-08-06

### Added

- **A requested page capture echoes its `request_id`.** The daemon can now tie
  the sanitized content frame to the specific `page_capture_request` it
  answers, instead of guessing from provider and scenario. The popup's own
  Capture button omits the field, and the background broker refuses to accept
  one from an extension page, so an unsolicited capture can never claim a
  request it did not answer. Requires papio 0.18.0 or newer: the extension's
  daemon floor moves to 0.18.0 with this change, and an older daemon rejects
  the frame outright — rebuild and reload the extension alongside the daemon.

### Fixed

- **Signing in to a second institution no longer makes the first report
  failure.** The popup renders one Sign-in button per institution and disables
  only the clicked one, so two clicks in quick succession reached the keepalive
  manager concurrently. Both callers ended up waiting on the same tab-creation
  promise, and the second cleared `tabID` before the first could read it — so
  the first returned failure for a managed tab it had genuinely created, and
  the background broker fell through to an unmanaged sign-in tab that startup
  orphan reconciliation can close mid-SAML. Sign-in requests are now serialised
  per manager: the first completes and reports honestly before the second
  supersedes it.
- **Taylor & Francis and Emerald articles you are entitled to no longer park as
  manual downloads.** The T&F rule required the *open-access* badge
  (`.access-icon.oa`), so an article reached through an institutional session —
  which renders `.access-icon.full` next to a working `/doi/pdf/` control — fell
  through to `unknown`, i.e. exactly the case papio exists to drive. The badge
  is now a disjunction over both entitlement shapes, still required so the rule
  never fires on a bare download-looking link. Emerald has meanwhile migrated
  article delivery off `a.intent_pdf_link` -> `/insight/content/doi/<doi>/full/pdf`
  onto `a.article-pdfLink` -> `/<journal>/article-pdf/…`; the migrated shape gets
  its own rule and the single download rule now resolves either anchor.
- **An unentitled ScienceDirect page reports no entitlement instead of a
  coverage gap.** A purchase wall published no `citation_pdf_url`, matched no
  rule, and surfaced as "papio could not drive the provider page" — sending you
  to hunt an adapter bug when the resolver had simply routed you somewhere you
  have no access. The access bar's purchase control is now a `no_entitlement`
  rule, ordered after the entitled-article rule so a positive signal always wins.
- **A provider adapter's declared settle budget is honoured.** `interpret`
  clamped `settleTimeoutMs` to 5000 ms while ClinicalKey declared 8000, so that
  adapter's extra budget was silently discarded and a provider whose content
  player is genuinely slower than five seconds when reached through a resolver
  hop kept classifying `unknown`. The ceiling is now 15000 ms and ClinicalKey
  asks for it. This is a worst case, not a delay: classification resolves the
  instant a declared selector appears.
- **A diagnostic page capture is no longer thrown away for the failure you most
  need to see.** The capture rate limiter was keyed on the bare host at one per
  hour and five per day, so one host failing the same way repeatedly consumed
  the budget every other provider needed, and the sanitized page required to
  repair an adapter was discarded in the overwhelming majority of coverage
  gaps. The limiter is now keyed on the failure shape (host plus adapter
  identity, so a version bump on a still-broken host is captured immediately),
  the daily ceiling is twenty, and a repeat of an already-captured page shape is
  detected by digest and costs neither an upload nor a budget slot.
- **Session evidence never invents an institution.** When the observed origin
  was unknown, `emitSessionEvidence` substituted one — the keepalive snapshot's
  resolver origin, which itself degrades to an arbitrary granted host, or the
  origin of the most recent institutional offer. The daemon treats a resolvable
  hint as authoritative, so a wrong-but-resolvable one released a second
  institution's parked handoffs without its session having been verified. That
  is reachable for any institution whose own resolver hostname contains `sso`,
  `idp`, `login`, `auth` or `shibboleth`, since the hint derivation fails closed
  on those and fell through to the substitute. The hint is now sent only when it
  is the origin actually observed for that evidence, and omitted otherwise —
  which is safe, because the daemon scopes an unattributable frame to the
  default profile rather than picking an institution by list order.
- **A delivery's access basis reflects the page that produced the bytes.** The
  session evidence behind `access_basis` was read when the download completed,
  from mutable global warm-auth state, so an institutional probe or sign-in
  finishing anywhere in the browser mid-download recorded a PDF fetched from a
  public page as institutionally acquired. Evidence is now frozen at request
  time beside the page host, and applied only to the delivery it was captured
  for. Freezing the host alone could not fix this: the host is not an input to
  the basis decision.
- **A resumed handoff is no longer stranded by its own parked marker.** The
  marker recording a deliberate park was cleared only when a drive actually
  registered, but with both governor slots busy — the normal steady state —
  every resume path defers to an in-memory queue that no restart survives. A
  worker teardown in that window left the job marked parked forever, so the
  restore loop skipped it and it dropped out of governor supervision
  entirely: no timeout, no capacity accounting, no recovery. The marker is
  now cleared at the point of intent to drive, which both the queueing and
  registering paths share.
- **Switching institutions mid-creation no longer leaks a pinned tab.** When
  a re-authentication for a second origin arrived while a tab creation for
  the first was still in flight, its own stale-tab teardown was skipped —
  that teardown is gated on a tab already existing, which is exactly false
  during the window — so the first creation completed into a pinned, muted
  tab nothing referenced again. The tab governor skips pinned tabs by design,
  so it was never reclaimed. The superseded tab is now torn down before the
  replacement is created.
- **A parked handoff no longer re-consumes its governor slot after a
  service-worker restart.** Parking for manual auth frees a slot but leaves
  the tab open, and the slot lives only in worker memory while the tab id is
  persisted — so after MV3's ~30s idle teardown a parked job looked exactly
  like one still mid-drive and was re-registered, re-arming its timeout. On a
  slow institutional sign-in that repeated on every restart, halving effective
  capacity for every other queued job. The park is now recorded on the job
  itself, at the single point that releases the slot, and cleared whenever the
  job is genuinely driven again. This also covers the auth-exhausted and
  challenge-blocked parks, which had the same shape before the timeout change
  made it visible.
- **A sign-in for one institution cannot be handed another institution's
  tab.** Concurrent keepalive callers share one in-flight tab creation, but the
  creation re-read the resolver *after* awaiting the tab query, so a caller
  switching origins mid-flight could redirect a creation already underway —
  producing a tab for the wrong origin, or surfacing one institution's session
  tab as another's explicitly requested re-authentication. The resolver is now
  snapshotted for the duration, and a caller wanting a different origin waits
  for the in-flight attempt rather than riding it.
- **A `terms` capture refused by the daemon gate reports the refusal.** It
  returned success, so the popup printed `Sent N-byte capture` for a frame that
  was never transmitted — in exactly the daemon-swap case the gate exists for,
  leaving the developer hunting a storage bug that did not exist. It now
  surfaces an error naming the cause.
- **Concurrent keepalive reconciliation creates one resolver tab, not two.**
  `reconcile`, `onObserve`, `onReload` and `openReauth` each tested whether a
  tab existed and then awaited creation, with nothing held across the await.
  Creation itself awaits a query before a create, so two callers could both
  find no tab and both make one; the later assignment orphaned the first. The
  tab governor deliberately skips pinned tabs, so that orphan was never
  reconciled and could hold a work window open indefinitely. Concurrent
  callers now share one in-flight creation, cleared on failure as well as
  success so a single rejected create cannot wedge the manager.
- **A handoff that times out mid-login keeps its page.** The three-minute
  drive timeout unconditionally closed the tab before parking the job, which
  contradicts `parkHandoffForManual`'s own contract — "leaves the exact page
  available to the operator" — and destroyed whatever the operator had in
  flight: a half-completed IdP form, entered credentials, a pending 2FA
  challenge. A timeout on a recognised authentication page now leaves the tab
  open and only releases the governor slot. A timeout anywhere else still
  closes the tab as before.
- **The handoff-drive cap is enforced where it is defined.** Callers checked
  `HANDOFF_DRIVE_LIMIT` themselves, but several do so before `await`s that
  open a tab or persist the job, so two entry points that are not both on the
  serialized inbound-frame chain could each pass the check and then register,
  running more concurrent drives than the governor allows. The registration
  itself now refuses at capacity and queues the job instead, so every call
  site is safe by construction and no job is dropped — the queued drive reuses
  the tab its caller already opened.
- **The developer `terms` capture scenario can no longer disconnect the
  session.** `terms` was appended to the *existing* `page_capture` scenario
  enum, and the capture panel sent it gated only on `page_capture_v1` — a
  capability older daemons already advertise. Selecting it against one of them
  made the daemon reject the frame, and a browser-protocol decode failure is
  fatal to the whole native-messaging session, not just that capture. The
  option is now withheld unless the daemon advertises `page_capture_terms_v1`,
  and the gate fails closed: an unknown or not-yet-received feature list
  withholds it too, so the pre-hello window behaves like an old daemon rather
  than optimistically offering the option. The gate is enforced twice: the
  panel withholds the option, and the runtime boundary that actually emits the
  frame refuses a `terms` payload independently, so a daemon swapped out
  underneath the popup between refreshes cannot be sent a scenario it will
  reject. Release builds were never exposed — the panel requires a developer
  build and an unpacked manifest.
- **The developer capture panel no longer multiplies its own click handler.**
  Reading the daemon feature list for the gate above moved panel wiring into
  the popup's five-second refresh, which had been running once. Each tick
  attached another `click` listener, so after a few minutes one click fired a
  dozen concurrent captures — each a sanitized page frame up to the 256 KiB
  protocol cap, each its own relay request — and every tick also reset the
  operator's chosen provider and scenario to the first option. Wiring is now
  one-shot and the periodic pass only refreshes the options, preserving the
  current selection and falling back safely when the selected scenario is
  gated away.
- **Handoffs queued behind the drive governor survive a service-worker
  restart.** With both drive slots busy an accepted job waits at `tab_id -1`
  in an in-memory FIFO. MV3 suspends the worker on idle and nothing restored
  that queue: the startup scan skipped every job at `tab_id -1`, the
  queued-release pass only handles jobs in the `queued` state, and a daemon
  re-offer for the same URL merely re-acknowledged it. The job never opened,
  never completed and never timed out — silently lost, and most likely under
  exactly the flood the governor exists to manage. Startup now re-enqueues
  those drives; deliveries and direct-file downloads, which legitimately park
  at `tab_id -1`, are left alone.
- **A per-institution "Sign in" hands its tab to the keepalive manager.** The
  popup's origin-specific sign-in rows opened a plain managed tab, so the
  manager never knew a sign-in was in progress: its own reload cycle could
  fire mid-SAML exchange and destroy the login, and because the tab was
  ledgered but carried no job, startup orphan reconciliation could close it
  while the operator was still signing in. It now takes the same
  manager-owned path as the general re-authentication action, falling back to
  a managed tab only when there is no manager.
- **Delivery provenance records the page that requested the download.** The
  host reported on `delivery_context` was read from the tab at
  download-completion time rather than when the delivery was requested. A
  download takes seconds and the tab stays interactive throughout, so
  navigating away mid-download recorded the page the operator happened to land
  on as the candidate's landing page, naming somewhere the bytes never came
  from. The host is now frozen alongside the URL at request time, and is
  applied only to the delivery it was captured for — a failed delivery no
  longer lends its host to the next download of the same job. This corrects
  the recorded landing page only: a delivery's `access_basis` is still derived
  from its route and session evidence, both still evaluated when the download
  lands.

## [0.9.0] - 2026-08-04

### Added

- **ClinicalKey full-text pages are autonomous.** The `clinicalkey` 0.1.0
  adapter classifies an entitled SPA article on its stable
  `pdf-download-link` anchor and downloads the provider's watermarked PDF
  endpoint with the operator's session cookies. The `.com.au` front is
  fixture-backed; other ClinicalKey fronts remain assisted until captured.
- **MDPI article pages are autonomous.** The `mdpi` 0.1.0 adapter uses the
  live page's Highwire PDF metadata plus its provider-owned download anchor,
  then downloads the exact PDF URL with the operator's browser session.
- **Coverage gaps explain the next step.** A blocked provider permission now
  offers a one-click **Allow** action in the popup and resumes the exact
  governed tab after the grant. A stable resolver landing outside the capped
  provider list gets one bounded render window, attempts a sanitized local
  diagnostic capture, then becomes a **No adapter yet** manual-download action
  instead of spinning indefinitely.
- **Adapters for two more entitled routes.** Informit (`informit` 0.1.0):
  the SAML terms wall classifies as `terms` with an explicit consent control
  and the Atypon article page downloads via its captured PDF control. JSTOR
  (`jstor` 0.3.0): article *record* pages wire the primary Download control to
  a popup (`window.open` with `acceptTC=1`) that Chrome blocks for
  gesture-less adapter clicks, so the download now derives the direct
  `stable/pdf/<id>.pdf?acceptTC=1` endpoint from the tab URL — consent-gated,
  because `acceptTC` accepts JSTOR's terms on your behalf.
- **The daemon can request a page capture.** Under the
  `page_capture_request_v1` feature, a solicited `page_capture_request`
  directive (riding the ordinary sync cycle) opens a governed, ledger-tracked
  tab, waits for load plus a bounded settle, runs the existing sanitized
  capture pipeline, reports a structured outcome, and closes the tab. The
  page is never interacted with.
- **Acquire is a labelled header button.** "Acquire" / "Send PDF" render as a
  primary text pill beside the inbox button (an icon proved too subtle); the
  full DOI detail stays on hover. Inbox tab labels now carry the daemon's
  totals instead of the loaded page size, operation feedback renders only on
  the affected row (with a screen-reader announcer), pagination controls are
  panel-scoped, and watch hits load themselves when the daemon count says
  they exist — no Load more click required.
- **One session row per institution.** The popup's institution card renders a
  row for every config-derived resolver origin advertised in the daemon hello —
  never for a provider offer or a host-permission grant. Each row has its own
  evidence-based verdict, freshness, and a Sign in button that opens *that*
  institution, and keep-warm tracks each origin separately. Warm evidence
  releases only that origin's queued extension handoffs and daemon-side sibling
  re-offers; another institution's queue remains parked.
  A warm, freshly verified session earns zero pixels: rows render only when
  the operator can act or the evidence has gone stale, so a quiet popup
  means everything is live.
- **Session verdicts got stricter — and evidence is never erased.** An
  auth-shaped URL alone never reads as signed out (inspection evidence is
  required); asserting "signed out" requires a *visible* sign-in affordance,
  because Ex Libris platforms keep one buried in a closed drawer permanently
  (sign-out affordances still count from inside closed menus, which is where
  signed-in pages keep them); expired identity tokens no longer count as
  signed in; and markers are read only from real controls, links, and forms —
  never from page scripts, styles, or aggregate text. Earned verdicts stand
  until new evidence replaces them: closing a library tab, opening a fresh
  probe tab, or a service-worker nap no longer resets a warm session to
  "unknown" (per-origin state now survives worker restarts). And because a
  tab loaded before sign-in keeps rendering signed-out while the browser's
  cookies are signed in, the probe now checks sibling library tabs too — any
  tab evidencing a live session outranks one stale render.
- **papio owns its surfaces — leftover tabs clean themselves up.** Broker tabs
  papio creates are recorded in a durable ledger that survives extension
  reloads. Shortly after startup, ledger-owned leftovers still sitting in the
  papio tab group or work window are closed automatically; the popup's
  "Leftover papio tabs · Close them" card appears only for ambiguous strays
  outside those surfaces. Only ledger-owned tabs are ever closed: a tab papio
  merely reused, a tab the user is viewing, a pinned keepalive tab, a tab an
  active job tracks, or a stranger tab that merely sits in a papio-titled
  group is never touched.
- **The popup can send the current PDF to *papio*.** It classifies the active tab
  as a PDF, DOI page, or neither; for a PDF it queues or joins the matching
  job, starts a browser-managed download under `papio/<job-id>/`, and reports
  sending, adoption, validation, or a recoverable failure. DOI detection is
  layered — citation/Dublin-Core/PRISM meta tags, canonical and `doi.org`
  links, a bounded page-text scan, and a JSTOR stable-page fallback
  (`10.2307/<id>`). Provider click downloads remain human-assisted on
  Firefox, whose WebExtensions API has no filename-routing hook.
- **Institution sessions are visible at a glance — and the verdict is
  evidence-based.** The popup shows the resolver session as warm, signed out,
  unclear, or keep-warm disabled, always naming its evidence source and time
  ("via your open library tab · 12:38 pm"). The verdict comes from inspecting
  a real resolver tab — the focused tab first — for sign-out affordances
  (including inside closed menus, `href`/`formaction` targets, and ARIA
  labels), with a web-storage JWT identity fallback for Ex Libris-style
  platforms (a bare `sub` claim never counts: anonymous tokens carry one).
  papio never asserts "signed out" without a completed inspection saying so,
  an inspection failure is reported distinctly from a clean miss, and an
  evidence-free probe never latches. A warm session offers no sign-in button,
  and freshness reads as relative age ("just now", "3m ago") rather than a
  wall-clock time; "Sign-in unblocked N items" announces once per release
  event. Options adds
  extension-local keep-warm enable/disable and refresh-interval controls;
  credentials and identity-provider hosts never enter the daemon protocol.
- **Pages with an acquisition already in flight show live progress, not a dead
  button.** The popup renders the job's latest activity with its age, an
  honest "No progress for <time>" prefix when stalled, waiting-on-you wording
  for parked jobs, and Open-inbox-item / Go-to-tab actions. A verified-warm
  session outranks a stale login-required echo, and Go-to-tab hides when you
  are already on the job's tab — a download from that tab is adopted
  automatically.
- **The inbox separates concerns into Actions, Watch hits, and Activity tabs**,
  with actionable items first and keyboard-accessible tab navigation. The
  Activity tab groups a bounded timeline by job, collapses repeats, and
  truncates behind **Show more**; it appears only when the daemon advertises
  `activity_feed_v1`, and older daemons get an explanation rather than an
  implied live push.
- **Every job and resolver tab papio opens lands in the papio tab group** (or
  the work window, matching the existing handoff surface), and repeated opens
  of the same item focus the existing tab instead of spawning duplicates —
  changed re-offers navigate the tab in place.
- **Handoffs are governed, not flooded.** papio drives at most two handoff tabs
  at a time (one until a sign-in is verified), queues the rest, closes tabs
  whose job settled, times out stalled drives after three minutes, and updates
  the papio tab group at most once per five seconds instead of thrashing it
  per job.
- **Security checks get attention instead of silence.** A Cloudflare/Turnstile
  challenge or redirect loop on a driven page pauses that job (never solved
  automatically), keeps its tab, cools the provider host down for ten minutes,
  raises the badge, and appears in the popup and inbox with a Go-to-tab
  action; solving it by hand resumes the drive automatically.

### Changed

- **Solicited CLI fixture captures open visibly.** The explicit
  `papio adapter capture` request restores the work window while it runs, so
  visibility-dependent SPAs and consent managers can finish rendering; the
  governed tab is still closed after capture.
- **The popup puts actions where operators look for them.** The current-page
  acquire action is now a paper-plus icon beside Inbox and leaves behind only
  live progress or delivery feedback; idle pages no longer consume a card.
  Papers waiting at institution sign-in sit under the institution session
  rows instead of in a separate amber card, while security challenges retain
  their own attention card. The impact heading and history link now share one
  compact row.

- **Badge precedence is explicit and centralized in the background broker.** A
  broken or disconnected bridge shows `!` first, a blocking permission or
  sign-in state takes the next slot, and the pending triage count is shown only
  when higher-priority attention is clear. Popup and options surfaces continue
  to expose the fuller status and version details.

### Fixed

- **Closing a handoff tab no longer breaks its classification retry.** A
  scheduled retry for a paper whose tab you closed — or one still queued for a
  browser slot — now ends quietly instead of raising an unhandled error inside
  the extension's background timer.

## [0.8.1] - 2026-08-02

### Fixed

- **A file-shaped link is no longer treated as permission to download without
  you.** An offer whose URL looked like a PDF was downloaded straight away, on
  the shape of the link alone, with no reference to whether the work sits behind
  a sign-in. That was safe only by accident: the one kind of offer that carries
  a file URL happens to be marked as needing no sign-in today, and nothing
  prevented a future one from differing. It is also reachable through
  configuration rather than code — an institutional offer carries whatever
  resolver address the operator configured, and *papio* places no restriction on
  its path, so a resolver whose address merely *looks* like a PDF would have
  routed a sign-in-required work straight into a download with nobody present.
  Whether a human must sign in is a property of the work, so it is now checked
  where the download decision is made. Only an explicit "sign-in required"
  refuses; everything else behaves exactly as before.
- **Works behind an institutional paywall are now recognised as needing a
  sign-in.** The daemon recorded several hand-offs as freely fetchable when they
  were not, including ones where this extension had itself reported an
  authentication wall. Those arrive correctly classified now, so such a work is
  held for you to sign in rather than being treated as open access — visible
  here as an amber sign-in count that was previously undercounted, and as work
  correctly queued instead of attempted.
- **A development daemon is no longer told to `brew upgrade`.** The popup's
  version notice assumed every out-of-date daemon came from the cask, so a
  source checkout — whose version carries a `dev` marker — was handed the one
  remediation that cannot work on it, and following it would install a release
  binary over the build under development. A `dev` daemon is now named as a
  development build and pointed at `make dev-deploy`, which is what actually
  rebuilds it, repoints the native-messaging host, and restarts both.
- **The legacy work-window flag is honored in exactly one place.** The
  tri-state handoff-surface setting superseded the older boolean, but the
  migration had been implemented twice — once in the settings getter and once as
  a fallback in the bridge that could never execute. Anyone changing upgrade
  behavior would have edited the unreachable copy and shipped nothing. The
  surface a user gets is unchanged, including the Firefox 128 ESR degradation
  from tab-group mode.

### Changed

- **The wire contract's TypeScript half is now compiler-enforced.** Eighteen
  payload interfaces in `src/protocol.ts` were referenced by nothing, so a field
  added to the daemon struct and the JSON schema but forgotten here produced no
  typecheck error and no test failure. The parser's per-message field lists are
  now typed against those interfaces in both directions: a field the interface
  declares but the parser does not validate, and a field validated under a name
  the interface does not have, are both build errors. No frame that was accepted
  or rejected before changes status.

## [0.8.0] - 2026-07-27

### Added

- **Captures travel over the native-messaging bridge instead of your Downloads
  folder.** Sanitized page HTML is gzipped and sent to the daemon, which stores
  it in its own data directory. This works identically on Chrome and Firefox —
  the old path depended on `downloads.onDeterminingFilename`, which is
  Chrome-only and did not reliably fire even there, so a capture could land as
  `download (1).html` or vanish silently. Gated on the daemon advertising
  `page_capture_v1`. The capture panel is now a build-time developer
  affordance, stripped from shipped Chrome and Firefox bundles rather than
  hidden by a Chrome-only heuristic that left it visible on AMO.

- **Institutional sign-ins now stay visible until you act.** A handoff waiting
  at an identity provider gives the toolbar an amber count, draws attention to
  its restored work window, names its paper while a tab group is expanded, and
  appears in the popup with a **Focus** control. The signal no longer depends
  on catching the first focus grab at the exact moment it happens.
- **Cold institutional handoffs now preflight without disappearing.** An offer
  that needs institutional access waits briefly for a live resolver or provider
  return instead of minting an unattended SAML request. Its amber toolbar count
  remains visible while it waits, and a bounded fallback presents the sign-in
  tab even when session keepalive is disabled; open-access offers still open
  immediately.
- **`papio actions open` can now surface the tab papio already owns.**
  Extension 0.8.0 accepts the job-scoped `handoff_focus` command and restores
  the tracked handoff tab and its minimized work window instead of leaving the
  CLI to open an untracked duplicate. Older extensions are version-gated so
  their strict parser never receives an unknown native-messaging frame.

### Changed

- **The time-saved estimate is now a defensible 5 minutes per paper**, down
  from 20. The old figure implied hours saved after a handful of papers and
  read as marketing; the headline is still a rough estimate the extension
  computes from counts, never a measurement.
- **Dismissing an inbox item no longer asks first.** The row leaves the list
  immediately and the daemon call is held for six seconds behind an **Undo**
  bar (keyboard `u`); dismissing several rows in a row batches them into one
  undo. The confirmation dialog it replaces protected nothing — the daemon
  cannot un-cancel a job, so clicking through it committed the same
  irreversible change, one extra click per row. Leaving or hiding the page
  commits whatever is still waiting. Accepting or rejecting a quarantined PDF
  still asks.
- **The inbox says what a dismissal actually costs.** It mirrors the daemon's
  own rule (a dismissal cancels the job only when the job is parked on that
  action) and names the cancelled acquisition only in that case. Advisory
  `openurl_available` rows and actions left behind on a job that moved on are
  reported as what they are: a closed dead row.

### Fixed

- **SAGE article pages had become unreadable.** The adapter keyed on
  `a#downloadPdfUrl[data-doi]`, an element SAGE no longer renders — the page now
  offers a `View PDF/EPUB` link to an eReader route inside a `View Options`
  panel. Six of nine failed handoffs on one machine were SAGE, every one
  reported as "the provider's UI changed" and parked for manual download. The
  adapter now keys on the semantic `section.format--pdf_epub` panel and derives
  the download from the DOI rather than following the eReader link, which is a
  viewer rather than a file. Captured from a real authenticated page and
  committed as its fixture.
- **Only one `papio` tab group again.** Group rediscovery matched the title
  exactly, so once a group was renamed to carry the paper being worked on it
  became invisible to its own lookup and a fresh group was created beside it —
  three had accumulated on one machine. Adoption is now window-aware and
  serialised so concurrent folds converge, a renamed group is still recognised,
  and existing duplicates are merged on startup rather than left for the user
  to tidy up.
- **The options page reported permissions it did not have, and "revoke all"
  silently did nothing.** `https://*/*` is offered as an escape hatch for
  unlisted providers but appeared in no list the page rendered, so once granted
  it made every specific origin report as granted, and revoking a specific
  origin resolved successfully while changing nothing — the toggle snapped
  straight back. Underneath, the UI painted from the return value of
  `permissions.request`/`remove` rather than re-reading the resulting state, so
  it could claim a change that never took effect. The page now paints from a
  fresh `permissions.getAll()` snapshot, shows all-sites coverage as coverage
  rather than as a broken toggle, makes the all-sites grant itself visible and
  revocable, and either removes it as part of "revoke all" or says plainly why
  access remains.
- **papio no longer blames the adapter when it was never allowed to look.**
  Every page read goes through `chrome.scripting`, so a provider whose host
  permission is not granted is unreadable — and that was reported as the same
  "the provider's UI changed" as a stale adapter, with no indication anywhere.
  A blocked host is now named exactly in the outcome detail, surfaced on the
  toolbar and in the popup with a route to the grant control, and deduplicated
  so a standing condition reports once rather than once per tab update.
- **A single handoff no longer reports the same outcome seven times.** The
  classify retry loop re-emitted `ui_changed` on every second unknown verdict,
  up to the retry cap. It was invisible until the daemon began recording
  provider outcomes; the report is now latched once per drive and released when
  a genuinely new drive begins.
- **The inbox "View PDF" control never worked in any shipped version.**
  `requestNative` named `review_preview_result` as the reply it waits for, but
  `onInbound`'s correlation switch enumerated the other five result types and
  omitted that one — so the daemon issued the loopback preview capability, the
  frame fell through to the ignore-echo default, and every click sat until the
  request timed out reporting "The daemon did not respond in time". Correlated
  replies now route from a single `CORRELATED_RESULT_TYPES` list, and
  `requestNative` rejects an unrouted expected reply immediately regardless of
  whether its caller uses a literal, variable, or helper wrapper.
- **Recoverable institutional login pages are no longer navigated away from.**
  A password-expiry or retry error still surfaces its handoff window, but only
  a title-confirmed Shibboleth/OpenAthens **Stale Request** page is re-driven
  through the resolver.
- **Cancelled handoffs no longer leave a paper title on a live tab group.**
  When a keepalive tab retains the collapsed "papio" group after its last
  handoff closes, papio now resets the group title and collapse state first.
- **A handoff stranded on a dead sign-in page now raises the work window.**
  Stale-SSO recovery reported the failure and re-drove the tab through the
  resolver, but did so *before* the code that surfaces the minimized work
  window — so the one moment papio was certain a human was needed was the one
  moment it stayed hidden. Handoffs could sit unnoticed on an expired
  institutional sign-in for hours. The window is now restored and focused
  first, once per job.
- **Shibboleth "Stale Request" pages are no longer missed.** Some identity
  providers serve the dead page at the *same URL* as the working login form —
  only the document title differs — and detection ran solely on the tab's
  `complete` event, which a browser can deliver before that title resolves.
  Detection now also runs on title-only updates. It deliberately still
  requires the title: a URL-only rule would reload the page out from under a
  half-typed password on the live login form.
- **The stale re-drive is now bounded across service-worker restarts.** Its
  "once per outcome" latch lived in service-worker memory while the dead tab,
  the parked job, and the user's next sign-in attempt all survived a restart,
  so the resolver loop was effectively unbounded. The re-drive is charged to
  the same durable per-job authentication budget as a normal handoff drive.
  At the cap the tab is deliberately left on the failure page — the user needs
  to see it — and the job is reported `human_auth_required`, which keeps it
  parked daemon-side rather than silently looping.
- **A closed inbox page no longer keeps polling the daemon.** The counts poll
  re-armed itself unconditionally, so a page module that outlived its document
  kept issuing triage requests against whatever page replaced it. It now stops
  when the live document is no longer the one it bootstrapped against.
- **The popup’s Focus control can now surface its institutional handoff.**
  Its narrowly scoped broker permission is limited to that focus operation;
  the popup still cannot make inbox or triage changes.
- **`papio actions open` now refreshes an expired sign-in exchange.** A focus
  request re-drives a tab only while it is on an authentication page or is
  waiting for authentication, and otherwise leaves an active provider download
  alone.
- **One stale sign-in document now consumes one recovery attempt.** Browsers
  can report its title and completion at the same time; duplicate callbacks no
  longer exhaust the retry budget or send repeated resolver navigations.
- **The badge returns to blue after institutional sign-in completes.** Pending
  triage work no longer inherits the amber colour reserved for a sign-in
  blocker.

## [0.7.0] - 2026-07-25

### Added

- **Tab-group handoff on Firefox.** The collapsed "papio" tab group now works
  on Firefox 139+ (which added the `tabGroups` WebExtensions API), not just
  Chrome. Older Firefox still falls back to the background work window
  automatically. The handoff group is now coloured orange.
- **Acquisition history and impact stats.** The popup now shows a compact
  "Your papio impact" summary — papers acquired, estimated time saved (at a
  rough 20 minutes of manual chasing per paper), and success rate — with a
  **View history** control that opens a new full-tab history page. The page
  charts weekly acquisitions over the last 12 weeks and breaks down success
  rate, access routes (open access / institutional / licensed API / other),
  and how often an acquisition needed a human handoff. Needs a daemon with
  the `browser_stats_v1` feature; without one the popup hides the summary and
  the history page shows a muted "stats unavailable" note instead of an error.
- **The inbox keeps itself current.** It now refreshes the moment you return to
  the tab, and checks in on its own periodically while the tab stays open, so a
  new or resolved job doesn't wait for a manual Refresh. An auto-refresh never
  reorders the list while a confirmation dialog is open or an action is still
  in flight — it waits until you are done.

### Fixed

- Reloading the extension no longer creates a second "papio" tab group: the
  existing group is rediscovered by title first. (An extension reload clears the
  in-memory group id but leaves the physical group in the window.)
- The inbox popup now closes after you click **Open inbox** on Firefox, instead
  of staying on "Opening inbox…". Chrome already dismissed the popup when the
  new tab took focus; Firefox does not, so it is now closed explicitly.
- A daemon-side inbox or stats query that fails no longer disconnects the
  extension. The daemon used to treat it as a dead connection and drop the
  whole native-messaging session, taking page acquire, the triage inbox and
  the handoff flow down with it; it now replies with an error the extension
  renders as the muted "unavailable" state. Needs a daemon carrying the fix.

## [0.6.0] - 2026-07-24

### Added

- **Tab-group handoff mode.** A new "Where papio opens tabs" setting lets you
  put handoffs in a collapsed "papio" tab group in your current window instead
  of a separate background window (or inline, as before). The group folds away
  when idle, expands and focuses the tab only when you are needed for sign-in,
  then re-collapses; the keepalive session tab joins the same group. Chrome
  only (adds the `tabGroups` permission); Firefox falls back to the background
  work window. Your existing on/off choice is preserved.
- **Options page redesign.** Per-host library access and publisher-terms
  controls are now toggle switches, and the handoff-tab location is a
  highlighted button group, for a clearer at-a-glance view of what is granted
  and where handoffs open.
- **Popup and settings UX polish.** The inbox popup and options surfaces were
  refreshed for clearer status, actions, and at-a-glance state.

### Fixed

- **The background work window no longer accumulates.** papio's dedicated
  handoff window is now closed automatically once no handoff owns a tab in it,
  instead of lingering (or multiplying) across acquisitions. A pinned keepalive
  session tab keeps the window alive; a stale window id left by a manual close
  is dropped so the next handoff opens exactly one fresh window.

## [0.5.1] - 2026-07-23

### Fixed

- **ACM Digital Library articles now download autonomously and paywalled ACM
  pages stay assisted.** The adapter keyed the `article` verdict (and its PDF
  href) on the bottom-of-document `a#downloadPdfUrl` anchor, but ACM emits that
  anchor even on non-entitled "Get Access" pages — so an accessible free/entitled
  article was often left as a manual-download handoff, while a paywalled one
  risked fetching an HTML access page. The adapter now keys on the "PDF/eReader"
  toolbar control (the real entitlement signal, present only when this session
  can read the PDF) and builds the deterministic `/doi/pdf/<doi>?download=true`
  endpoint from the DOI in the page URL, fetched through the session cookie jar.

- **The sticky inbox footer is decluttered to two slim rows.** The access
  legend is gone — every item already states its access requirement inline —
  and the keyboard help shrank from a paragraph to key-chip pairs
  (`j`/`k` select · `a` act · `d` dismiss · `o` open), sharing its row with
  the generated-at stamp. The status-glyph legend stays.
- **Dismissing a human action from the inbox works again.** The inbox and the
  native protocol both speak verdict `dismiss`, but the background broker's
  request guard only accepted `accept`/`reject`, so every dismiss died as
  "Invalid action resolution request".
- **A structured broker rejection no longer masquerades as a daemon
  disconnect.** It renders inline on the affected row; only a genuinely
  failed runtime call flips the connection banner.
- **Inbox browser handoffs now open the broker-owned tab**, rather than opening
  the paper's canonical DOI in an untracked tab. The background service keeps
  the resolver or OA URL private, releases queued handoffs through the existing
  work-window choreography, and focuses the exact tab already correlated with
  the job.
- **Explicit zero-electronic-holdings resolver results now stop the handoff**:
  Alma “No full text available” and Primo NDE “No links are available for this
  record” pages report the existing `no_entitlement` outcome once. Inconclusive
  empty or slow resolver pages remain assisted, and no page text or URL leaves
  the browser.

## [0.5.0] - 2026-07-22

### Added

- **Stale-SSO detection and recovery on handoff tabs**: when a tracked
  institutional handoff lands on an identity-provider failure page
  (OpenAthens/Shibboleth stale or expired session), the extension reports a
  `handoff_outcome` to the daemon for the job's audit trail and re-drives the
  tab through the resolver once, minting a fresh sign-in exchange — no page
  content leaves the browser, only the outcome and the IdP hostname.
- `job_offer` now carries `requires_auth`, so the extension can distinguish
  "open access — just render it" handoffs from ones needing an institutional
  sign-in (groundwork for surfacing this in the popup).
- **Inbox access guidance**: triage actions now say “open access — no login needed” or “sign in to your institution first” when the daemon has classified their access requirements.
- **Citation-style rendering in the inbox**: each item now shows a
  reference-style line (authors, year, hyperlinked DOI) in a user-selected
  citation style — APA, MLA, or Chicago — persisted across visits. The DOI
  link is the citation's locator, replacing the separate "Open DOI" row.
- **Status glyph column in the inbox**: every row leads with a colored glyph
  for its kind (manual download ↓, browser handoff ↗, verify identity ?,
  watch hit ✶, retraction !); unknown kinds from a newer daemon degrade to a
  neutral dot. This replaces the action-kind pill. Hovering a glyph shows
  its meaning instantly (no native-tooltip delay), and the footer legend
  spells out all five. The footer (legend + keyboard help) sticks to the
  viewport bottom, so both stay visible without scrolling.
- **Collapsible backend details per inbox row**: a quiet "⋯" chip at the end
  of the actionable status line reveals item id, job id, and revision as
  three compact columns. Its meaning remains available on hover and as
  "Backend details" to screen readers.

### Changed

- **Inbox visual overhaul**: paper titles are larger, semibold, and clamp to
  two lines instead of truncating at one; the action-kind pill no longer
  stretches into a full-width bar; authors/year render as plain metadata
  prose (labels kept for screen readers); job ids demote to a muted
  monospace line; quarantine file paths collapse to an ellipsized code span
  with the full path in the tooltip. "Open" is styled as the primary action
  on rows where it is the advancing step, while Dismiss/Reject become quiet
  ghost buttons with a danger hover. The header consolidates to two rows,
  the counts line omits zero buckets, link labels capitalize properly
  ("Open DOI"), and rows whose title is just the action kind fall back to
  the paper's DOI styled as a placeholder. Detail text lost its "DETAIL"
  label and reads as plain prose, author lists duplicated into a title's
  " - " suffix are stripped, and the counts line pluralizes correctly.

## [0.4.3] - 2026-07-20

### Fixed

- The options page now requests host access for every registered adapter,
  keeping provider support and Firefox runtime grants in sync.
- Assisted downloads are attributed through the complete adapter registry when
  exactly one tracked job matches the provider host; ambiguous downloads remain
  unowned.
- Firefox now ignores broad native/manual download correlation because it
  cannot steer those files into *papio*'s adoption directory; only exact
  extension-started downloads are acknowledged, so assisted controls remain
  manual while direct extension-API downloads remain automatic.

## [0.4.2] - 2026-07-20

### Fixed

- Repackages the 0.4.1 tracked-provider-host fix after its store workflow
  stopped before either upload when Chrome's publishing client added a required
  API v2 publisher identifier. Extension runtime behavior is unchanged.

## [0.4.1] - 2026-07-20

### Fixed

- Tracked institutional handoffs now classify provider landings from the
  extension's complete adapter registry instead of relying only on the
  protocol-capped `provider_hosts` offer list. Resolver redirects can therefore
  reach every 0.4.0 adapter family while unregistered hosts remain assisted.

## [0.4.0] - 2026-07-20

### Added

- **Acquire this page**: a popup button (shown only when the connected daemon
  advertises the `page_acquire` feature) reads the current tab's
  `citation_doi` metadata under the activeTab grant and asks the daemon to
  acquire the paper; pages without a DOI show "no DOI found on this page"
  and send nothing.
- Adapters can declare `requiresVisible`; their handoff tabs then open in a
  normal, unfocused window instead of the minimized work window (fix path
  for providers that under-render while hidden). No current adapter sets it.
- **14 new fixture-backed provider adapter families**: APA PsycNet, Annual
  Reviews, Taylor & Francis Online, Emerald Insight, Cambridge Core, Thieme
  Connect, Nature, Oxford Academic (Silverchair), MIT Press, BMJ,
  PsychiatryOnline, JAMA Network, Wolters Kluwer/LWW (Ovid journals), and
  HAL — each registered from an authentic captured page (success plus a
  denial capture where one was reachable), doubling adapter coverage of the
  real missing-PDF corpus. Ovid SSO-walled and ISHS Acta Horticulturae
  member-credit pages stay assisted: no authentic entitled capture exists,
  so no adapter is registered for them.
- `scripts/sanitize-fixture.ts`: one-command capture sanitation — reads a raw
  saved page, runs `sanitizeFixture`, verifies the residual-leak guard, and
  writes the committable fixture with its provenance header.

### Fixed

- The developer-only fixture-capture tool no longer leaks its filename
  reservation when Chrome rejects a download; unclaimed reservations expire
  after one minute.
- Fixture sanitization hardened for the new captures: URL-valued provider
  metas (e.g. `citation_pdf_url`, `wkhealth_pdf_url`) keep queryless selector
  evidence instead of being dropped, comments are emptied without merging
  adjacent markup, script/style/SVG bodies are always emptied, and the
  provenance header's provider label is itself guarded against opaque
  observed-host names.

## [0.3.1] - 2026-07-19

First version submitted to Firefox Add-ons (AMO, listed channel). Chrome Web
Store carries 0.3.0 — the cross-store skew is intentional; the listings are
independent.

### Fixed

- The developer-only "Capture fixture" panel in the popup no longer ships to
  store users: it is gated on
  `chrome.management.getSelf().installType === "development"` and appears only
  for unpacked/dev installs.
- The manifest `description` was shortened to fit the Chrome Web Store's
  132-character summary limit (an over-limit summary blocks the store upload;
  `web-ext lint` does not catch it).
- `extension/package.json` version brought back in sync with
  `extension/manifest.json` (the compat preflight in CI enforces they match).

### Changed

- *papio* is now italicised in the extension's own UI, matching the
  product-wide brand convention: a `renderPapio` helper (`src/dom.ts`) wraps
  the wordmark in `<em>` across the popup (daemon status, resolver lede), the
  options page (consent, work-window, and daemon-footer status lines), and the
  static popup/options HTML.

## [0.3.0] - 2026-07-18

First store-submitted version (Chrome Web Store). Shared a version stream with
daemon v0.3.0 — see the root `CHANGELOG.md` `[0.3.0]` section for the complete
extension changes (library-resolver access grants, daemon version-skew
surfaces, Firefox support, background work window, store submission tooling).
