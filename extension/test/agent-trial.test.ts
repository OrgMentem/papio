// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The action sequences the model chose for six trial requests, replayed on
// synthetic pages through the production v2 loop. Hosts, titles, DOIs and
// bytes are made up. These tests end at the browser's own reports: whether
// the file is the right paper, and which route comes next, is the daemon's
// decision and is tested in Go.
import { afterEach, expect, test } from "bun:test";
import type { BrowserMessage } from "../src/protocol";
import {
  articleHTML, cleanup, controlID, doi, epoch, firstDecision, flush, gates, harness, jobID, observationOf, tabID, until, type Harness,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

const libraryEpoch = { ...epoch, drive_attempt_id: "agent-attempt-2", ordinal: 1 };
const libraryAt = "https://library.example/item/one";
const libraryRefusal = `<title>Library</title><main><h1>Not available</h1><p>Your library does not hold this title.</p>
<a href="/help">Help</a></main>`;

const outcomes = (h: Harness) => h.of("provider_outcome").map(frame => frame.payload["outcome"]);
const decisions = (h: Harness) => h.of("agent_decide_request_v2").length;
const lastLine = (frame: BrowserMessage) => observationOf(frame).history.at(-1);
/** What the loop did to pages, in order; observations are not actions. */
const pageActions = (h: Harness) => h.pageCalls.filter(call => call.op !== "observe").map(call => call.op);
const documentIn = (h: Harness, tab = tabID) => h.pages.get(tab)!.document;

/** The library route after a failed one: the model reads the refusal. */
async function libraryRefuses(h: Harness) {
  const n = decisions(h) + 1;
  const after = await h.driveNext(libraryEpoch, libraryAt, libraryRefusal);
  const frame = await h.decision(n);
  // A new drive starts clean: nothing from the failed route is history here.
  expect(observationOf(frame)).toMatchObject({ history: [], page: { host: "library.example", path: "/item/one" } });
  await h.answer(frame, { kind: "blocked", blocker: "no_access" });
  expect((await h.settle(after, libraryEpoch)).payload).toMatchObject({ ...libraryEpoch, outcome: "unknown" });
  await until(() => h.job() === undefined);
  await h.loopEnded();
  await flush();
  expect(outcomes(h)).toEqual(["ui_changed", "no_entitlement"]);
  // The browser drives no third route by itself.
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(2);
  expect(decisions(h)).toBe(n);
  expect(h.of("download_complete")).toHaveLength(0);
}

test("trial A1: a sign-in that returns to a publisher refusal reports ui_changed, then the library refusal, and claims no access", async () => {
  const returned = "https://other-publisher.example/user/login?error=organisation_not_recognised";
  const h = await harness({ sites: { [returned]: `<title>Access denied</title><main><h1>Your organisation is not recognised</h1>
<p>Try another way to sign in.</p><a href="/help">Help</a></main>` } });
  await h.arrive(tabID, "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO?execution=e1s1");
  await until(() => h.job()?.status === "auth_pending");
  expect(decisions(h)).toBe(0);
  await h.arrive(tabID, returned);
  await until(() => h.of("auth_returned").length === 1);
  await h.started();
  const first = await h.decision(1);
  expect(observationOf(first).page.host).toBe("other-publisher.example");
  await h.answer(first, { kind: "blocked", blocker: "other" });
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  await until(() => outcomes(h).length === 1);

  await libraryRefuses(h);
  // Coming back is not proof of access, and the person is not asked twice.
  expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  expect(h.of("claim_observation").filter(frame => frame.payload["event_kind"] === "entitled_landing")).toHaveLength(0);
  expect(h.of("auth_pending")).toHaveLength(1);
  expect(pageActions(h)).toEqual([]);
});

// --- the two good saves --------------------------------------------------------

const openArticle = "https://open.example/article/one";
const reader = "https://open.example/reader/one";
const pdfAt = "https://open.example/files/one?sig=SIGNED";
const pdfPage = '<embed type="application/pdf" src="about:blank">';
const file = Uint8Array.from({ length: 4096 }, (_, i) => i % 251);
file.set([0x25, 0x50, 0x44, 0x46, 0x2d]);

async function openCopy(sites: Record<string, string>) {
  const fetched: string[] = [];
  const h = await harness({ sites: { ...sites, [pdfAt]: pdfPage }, fetch: async address => {
    fetched.push(address);
    return new Response(file, { headers: { "content-type": "application/pdf", "content-length": String(file.length) } });
  } });
  // Chrome's PDF viewer: the document is the PDF.
  h.setBeforePage((_request, tab) => {
    const page = documentIn(h, tab);
    if (page.location.href === pdfAt) Object.defineProperty(page, "contentType", { value: "application/pdf", configurable: true });
  });
  return { h, fetched };
}

/** Save the PDF the model is looking at. `early`: Chrome reports the file
 * complete before downloads.download returns its id; `late`: some seconds
 * after. */
async function save(h: Harness, frame: BrowserMessage, receipt: "early" | "late") {
  const asked = decisions(h);
  const complete = (id: number): Promise<void> => {
    h.downloads.items.set(id, { ...h.downloads.items.get(id)!, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: file.length,
      mime: "application/pdf", state: "complete" });
    return h.downloads.onChanged.emit({ id, state: { current: "complete" } });
  };
  let completing: Promise<void> | undefined;
  if (receipt === "early") h.downloads.afterCreate = async id => {
    await h.downloads.onCreated.emit(h.downloads.items.get(id)!);
    completing = complete(id);
    await flush();
  };
  expect(observationOf(frame).page.content_type).toBe("application/pdf");
  await h.answer(frame, { kind: "save_pdf" });
  await until(() => h.downloads.started.length === 1);
  if (receipt === "late") {
    await h.downloads.onCreated.emit({ ...h.downloads.items.get(901)!, byExtensionId: "papio-extension-id" });
    for (let second = 0; second < 3; second++) await h.tick();
    // A download under way is neither a success nor a new question.
    expect(h.of("download_complete")).toHaveLength(0);
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
    completing = complete(901);
  }
  const result = await h.settle();
  await completing;
  await until(() => h.pageCalls.some(call => call.op === "pdf_end"));
  expect(result.payload["outcome"]).toBe("success");
  expect(decisions(h)).toBe(asked);
  expect(h.downloads.started).toHaveLength(1);
  expect(h.of("download_complete").map(sent => sent.payload["producer"])).toEqual([{ effect_kind: "generic_drive", ...epoch }]);
  expect(h.offscreen.pdfs).toHaveLength(1);
  expect(new Uint8Array(await h.offscreen.pdfs[0]!.arrayBuffer())).toEqual(file);
  expect(outcomes(h)).toEqual([]);
  expect(gates(h)).toHaveLength(0);
  expect(JSON.stringify(h.frames)).not.toContain("SIGNED");
}

for (const receipt of ["early", "late"] as const) {
  test(`trial A2: goto, click, wait, wait, save_pdf saves the open copy once (${receipt} receipt)`, async () => {
    const { h, fetched } = await openCopy({
      [openArticle]: `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p><button type="button">Read article</button></main>`,
      [reader]: `<title>Reader</title><main><h1>Reader</h1><p>Preparing</p><button type="button">Help</button></main>`,
    });
    await h.answer(await firstDecision(h), { kind: "goto", url: openArticle });
    const article = await h.decision(2);
    expect(lastLine(article)).toBe("goto -> navigated to open.example/article/one");
    documentIn(h).querySelector("button")!.addEventListener("click", () => void h.arrive(tabID, reader));
    const read = controlID(article, "Read article");
    await h.answer(article, { kind: "click", control: read });
    const loading = await h.decisionAfterWaits(3);
    expect(lastLine(loading)).toBe(`click ${read} -> navigated to open.example/reader/one`);
    await h.answer(loading, { kind: "wait" });
    await h.paused();
    documentIn(h).querySelector("p")!.textContent = "Almost ready";
    const almost = await h.decisionAfterWaits(4);
    expect(lastLine(almost)).toBe("wait -> page changed");
    await h.answer(almost, { kind: "wait" });
    await h.paused();
    await h.arrive(tabID, pdfAt);
    const shown = await h.decisionAfterWaits(5);
    expect(lastLine(shown)).toBe("wait -> navigated to open.example/files/one");
    await save(h, shown, receipt);
    expect(fetched).toEqual([pdfAt]);
    expect(pageActions(h)).toEqual(["click", "pdf_begin", "pdf_chunk", "pdf_end"]);
  });

  test(`trial B2: goto, click, open, save_pdf saves the same bytes once (${receipt} receipt)`, async () => {
    const { h, fetched } = await openCopy({
      [openArticle]: `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p><button type="button">Formats</button></main>`,
    });
    await h.answer(await firstDecision(h), { kind: "goto", url: openArticle });
    const article = await h.decision(2);
    const button = documentIn(h).querySelector("button")!;
    button.addEventListener("click", () => button.insertAdjacentHTML("afterend", `<a href="${pdfAt}" target="_blank">Open PDF</a>`));
    await h.answer(article, { kind: "click", control: controlID(article, "Formats") });
    const menu = await h.decisionAfterWaits(3);
    expect(lastLine(menu)).toContain("+1 control");
    const link = controlID(menu, "Open PDF");
    await h.answer(menu, { kind: "open", control: link });
    const shown = await h.decision(4);
    expect(lastLine(shown)).toBe(`open ${link} -> opened open.example/files/one in a new tab; now viewing it`);
    await save(h, shown, receipt);
    expect(fetched).toEqual([pdfAt]);
    expect(h.tabs.created).toHaveLength(1);
    expect(pageActions(h)).toEqual(["click", "link", "pdf_begin", "pdf_chunk", "pdf_end"]);
  });
}

// --- churn ---------------------------------------------------------------------

const words = ["amber", "birch", "cedar", "delta", "ember", "fjord", "grove", "heath"];
/** One article that never comes back exactly as it was. */
const churned = (n: number) => `<h1>Example article</h1><p>Abstract text.</p><p>Published by an example society.</p>
<p>Checked at 10:0${n % 8}:17</p><p>Today: ${words[n % 8]}</p><button type="button">Read article</button>`;
type Choice = "click" | "wait";
const times = (n: number, ...choices: Choice[]): Choice[] => Array.from({ length: n }, () => choices).flat();
/** Four clicks and 56 waits, in the orders that spend the two bounds
 * differently: a dispatched click renews the waits. */
const orders: Record<string, Choice[]> = {
  "clicks first": [...times(4, "click"), ...times(56, "wait")],
  "waits after each click": times(4, "click", ...times(14, "wait")),
  "clicks that keep renewing the waits": [...times(4, "click", "wait", "wait"), ...times(48, "wait")],
};

for (const [order, script] of Object.entries(orders))
  test(`trial A3: four clicks and 56 waits on a churning page stop within 12 decisions, then the library refusal ends the browser's part (${order})`, async () => {
    expect(script.filter(choice => choice === "click")).toHaveLength(4);
    expect(script).toHaveLength(60);
    const h = await harness({ html: `<title>Example article</title><main>${churned(0)}</main>` });
    const main = h.win.document.querySelector("main")!;
    let render = 0;
    const churn = () => { main.innerHTML = churned(++render); };
    main.addEventListener("click", churn);
    const began = h.now();
    const ended = () => h.of("provider_drive_epoch_result_request").length > 0;
    await firstDecision(h);
    for (let n = 1; n <= script.length && !ended(); n++) {
      const frame = await h.decision(n);
      const kind = script[n - 1]!;
      await h.answer(frame, kind === "click" ? { kind, control: controlID(frame, "Read article") } : { kind });
      for (;;) {
        await until(() => ended() || decisions(h) > n || h.timers.some(timer => timer.ms === 1000));
        if (ended() || decisions(h) > n) break;
        if (kind === "wait") churn();
        await h.tick();
      }
    }
    expect(ended()).toBe(true);
    expect((await h.settle()).payload["outcome"]).toBe("unknown");
    expect(decisions(h)).toBeLessThanOrEqual(12);
    expect(h.now() - began).toBeLessThan(60_000);
    // The same click on the same churning page runs three times at most.
    expect(pageActions(h).length).toBeLessThanOrEqual(3);
    expect(gates(h).map(gate => gate.payload)).toEqual([{ ...epoch, gate: "budget_exhausted" }]);
    await until(() => outcomes(h).length === 1);

    const acted = pageActions(h).length;
    await libraryRefuses(h);
    // The failed open address is not opened again from the browser's side.
    expect(h.tabs.navigations).toEqual([]);
    expect(h.tabs.created).toEqual([]);
    expect(pageActions(h)).toHaveLength(acted);
  });

// --- a file that needs review --------------------------------------------------

for (const printed of ["10.1234/article", "10.1234//article"])
  test(`trial B1: two clicks deliver the PDF of a page that prints ${printed}, with no browser verdict on the paper`, async () => {
    const h = await harness({ html: `<title>Example article</title><main><h1>Example article</h1><p>DOI ${printed}</p>
<button type="button">Formats</button></main>` });
    const formats = h.win.document.querySelector("button")!;
    formats.addEventListener("click", () => formats.insertAdjacentHTML("afterend", `<button type="button">Download PDF</button>`));
    const first = await firstDecision(h);
    // The model gets the job's DOI and the page's own spelling, both as they are.
    expect(observationOf(first).doi).toBe(doi);
    expect(observationOf(first).text).toContain(`DOI ${printed}`);
    await h.answer(first, { kind: "click", control: controlID(first, "Formats") });
    const second = await h.decisionAfterWaits(2);
    h.setBeforePage(async request => {
      if (request.op === "click") await h.downloads.onCreated.emit({ id: 901, tabId: tabID, url: "https://unregistered.example/file", state: "in_progress" });
    });
    await h.answer(second, { kind: "click", control: controlID(second, "Download PDF") });
    await until(() => pageActions(h).length === 2);
    h.downloads.items.set(901, { id: 901, tabId: tabID, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 123, mime: "application/pdf", state: "complete" });
    const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
    const result = await h.settle();
    await completing;
    // "success" is the drive's: it delivered a file. No wrong_work, no gate
    // and no further question stands in for the daemon's review.
    expect(result.payload["outcome"]).toBe("success");
    expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual([901]);
    expect(outcomes(h)).toEqual([]);
    expect(gates(h)).toHaveLength(0);
    expect(decisions(h)).toBe(2);
    expect(pageActions(h)).toEqual(["click", "click"]);
  });

// --- a real credential prompt --------------------------------------------------

const accountPrompt = `<h1>Sign in</h1><form action="/session"><input type="email" name="email" aria-label="Email">
<button type="submit">Next</button></form>`;
const passwordPrompt = `<h1>Sign in</h1><input aria-label="Email"><input type="password" aria-label="Password">
<button type="button">Sign in</button>`;

for (const [prompt, html] of [["account", accountPrompt], ["password", passwordPrompt]] as const)
  test(`trial B3: after an open-copy failure, a library route that ends at a real ${prompt} prompt stays with the person`, async () => {
    const readerAt = "https://reader.example/session/one";
    const h = await harness({ html: articleHTML, sites: { [readerAt]: "<title>Reader</title><main><p>Loading the reader</p></main>" } });
    await h.answer(await firstDecision(h), { kind: "blocked", blocker: "other" });
    await h.settle();
    await until(() => outcomes(h).length === 1);
    const openGate = gates(h).map(gate => gate.payload);
    expect(openGate).toMatchObject([{ gate: "model_blocked", blocker: "other" }]);

    const after = await h.driveNext(libraryEpoch, libraryAt, `<title>Library</title><main><h1>Example article</h1>
<button type="button">Show options</button></main>`);
    const options = documentIn(h).querySelector("button")!;
    options.addEventListener("click", () => options.insertAdjacentHTML("afterend", `<a href="${readerAt}">Go to reader</a>`));
    const library = await h.decision(2);
    await h.answer(library, { kind: "click", control: controlID(library, "Show options") });
    const listed = await h.decisionAfterWaits(3);
    const link = controlID(listed, "Go to reader");
    await h.answer(listed, { kind: "open", control: link });
    const loading = await h.decision(4);
    expect(lastLine(loading)).toBe(`open ${link} -> navigated to reader.example/session/one`);
    await h.answer(loading, { kind: "wait" });
    await h.paused();
    // No prompt yet: nobody has been asked to sign in.
    expect(h.of("auth_pending")).toHaveLength(0);
    documentIn(h).querySelector("main")!.innerHTML = html;
    let stop: Record<string, unknown> = { ...libraryEpoch, gate: "credentials_required" };
    if (prompt === "account") {
      const asked = await h.decisionAfterWaits(5);
      await h.answer(asked, { kind: "blocked", blocker: "sign_in" });
      stop = { ...libraryEpoch, gate: "model_blocked", blocker: "sign_in", request_id: asked.payload["request_id"] };
    } else await h.tick();
    expect((await h.settle(after, libraryEpoch)).payload).toMatchObject({ ...libraryEpoch, outcome: "cancelled" });
    await until(() => h.job()?.status === "auth_pending");
    await h.loopEnded();
    expect(gates(h).map(gate => gate.payload)).toEqual([...openGate, stop]);
    // A password field stops the attempt before the model sees the page.
    expect(decisions(h)).toBe(prompt === "account" ? 5 : 4);

    // The prompt reports another load: still the person's, in the same tab.
    await h.tabs.completeNavigation(tabID);
    await flush();
    expect(h.job()).toMatchObject({ status: "auth_pending", tab_id: tabID });
    expect(h.job()).not.toHaveProperty("signin_unconfirmed", true);
    expect(h.drives().has(jobID)).toBe(false);
    expect(h.tabs.snapshot(tabID)?.url).toBe(readerAt);
    expect(h.of("auth_pending")).toHaveLength(1);
    expect(h.of("auth_returned")).toHaveLength(0);
    // The wait is not a failure, and papio typed and submitted nothing.
    expect(outcomes(h)).toEqual(["ui_changed"]);
    expect(pageActions(h)).toEqual(["click", "link"]);
    expect(h.of("provider_drive_epoch_start_request")).toHaveLength(2);
  });
