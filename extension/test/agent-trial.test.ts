// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The action sequences the model chose for six trial requests (A, B), and the
// ways out of a failed save or an unchanged click (C), replayed on synthetic
// pages through the production v2 loop. Hosts, titles, DOIs and
// bytes are made up. These tests end at the browser's own reports: whether
// the file is the right paper, and which route comes next, is the daemon's
// decision and is tested in Go.
import { afterEach, expect, test } from "bun:test";
import type { AgentPageRequest } from "../src/agent-page";
import type { AgentActionV2, BrowserMessage } from "../src/protocol";
import {
  articleHTML, cleanup, controlID, doi, epoch, firstDecision, flush, gates, harness, host, jobID, observationOf, tabID, until, type Harness,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

const libraryEpoch = { ...epoch, drive_attempt_id: "agent-attempt-2", ordinal: 1 };
const libraryAt = "https://library.example/item/one";
const libraryRefusal = `<title>Library</title><main><h1>Not available</h1><p>Your library does not hold this title.</p>
<a href="/help">Help</a></main>`;

const outcomes = (h: Harness) => h.of("provider_outcome").map(frame => frame.payload["outcome"]);
const decisions = (h: Harness) => h.of("agent_decide_request_v2").length;
type PageAction = Exclude<AgentPageRequest["op"], "observe">;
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
const pdfResponse = () => new Response(file, { headers: { "content-type": "application/pdf", "content-length": String(file.length) } });

async function openCopy(sites: Record<string, string>) {
  const fetched: string[] = [];
  const h = await harness({ sites: { ...sites, [pdfAt]: pdfPage }, fetch: async address => {
    fetched.push(address);
    return pdfResponse();
  } });
  // Chrome's PDF viewer: the document is the PDF.
  h.setBeforePage((_request, tab) => {
    const page = documentIn(h, tab);
    if (page.location.href === pdfAt) Object.defineProperty(page, "contentType", { value: "application/pdf", configurable: true });
  });
  return { h, fetched };
}

/** Save the PDF the model is looking at, or the one behind the control that
 * `action` names. `early`: Chrome reports the file complete before
 * downloads.download returns its id; `late`: some seconds after. `after` and
 * `tuple` name a later drive, as driveNext returns it. */
async function save(h: Harness, frame: BrowserMessage, receipt: "early" | "late",
  { action = { kind: "save_pdf" }, after = 0, tuple = epoch }: { action?: AgentActionV2; after?: number; tuple?: typeof epoch } = {}) {
  const asked = decisions(h);
  const sent = (type: BrowserMessage["type"]) => h.frames.slice(after).filter(message => message.type === type);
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
  if (action.control === undefined) expect(observationOf(frame).page.content_type).toBe("application/pdf");
  await h.answer(frame, action);
  await until(() => h.downloads.started.length === 1);
  if (receipt === "late") {
    await h.downloads.onCreated.emit({ ...h.downloads.items.get(901)!, byExtensionId: "papio-extension-id" });
    for (let second = 0; second < 3; second++) await h.tick();
    // A download under way is neither a success nor a new question.
    expect(h.of("download_complete")).toHaveLength(0);
    expect(sent("provider_drive_epoch_result_request")).toHaveLength(0);
    completing = complete(901);
  }
  const result = await h.settle(after, tuple);
  await completing;
  await until(() => h.pageCalls.at(-1)?.op === "pdf_end");
  expect(result.payload["outcome"]).toBe("success");
  expect(decisions(h)).toBe(asked);
  expect(h.downloads.started).toHaveLength(1);
  // One file in all, credited to the drive that saved it.
  expect(h.of("download_complete").map(message => message.payload["producer"])).toEqual([{ effect_kind: "generic_drive", ...tuple }]);
  expect(h.offscreen.pdfs).toHaveLength(1);
  expect(new Uint8Array(await h.offscreen.pdfs[0]!.arrayBuffer())).toEqual(file);
  expect(sent("provider_outcome")).toHaveLength(0);
  expect(sent("agent_gate_v2")).toHaveLength(0);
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

// --- a failed save or an unchanged click ---------------------------------------

const linkAt = `https://${host}/article/one/pdf?sig=SIGNED`;
const copyAt = `https://${host}/article/one/copy?sig=SIGNED`;
const libraryPDF = "https://library.example/files/one?sig=SIGNED";
const refusal = (status: number) => new Response("<html>No access</html>", { status, headers: { "content-type": "text/html" } });
/** The control each PDF read named; undefined is the tab's own address. */
const reads = (h: Harness) => h.pageCalls.filter(call => call.op === "pdf_begin").map(call => call.id);

for (const alternative of ["another link", "the same link, opened"] as const)
  test(`trial C1: a repeated save_pdf that failed reads nothing again, and ${alternative} then saves the PDF once`, async () => {
    let opened = false;
    const h = await harness({
      html: `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p>
<a href="${linkAt}">PDF</a><a href="/article/one/draft">Draft</a><a href="${copyAt}">Accepted copy</a></main>`,
      sites: { [linkAt]: pdfPage },
      // The server refuses a read from the article page, not the viewer's own.
      fetch: async address => address === copyAt || (opened && address === linkAt) ? pdfResponse() : refusal(address === linkAt ? 403 : 404),
    });
    h.setBeforePage((_request, tab) => {
      const page = documentIn(h, tab);
      if (page.location.href === linkAt) Object.defineProperty(page, "contentType", { value: "application/pdf", configurable: true });
    });
    const first = await firstDecision(h);
    const pdf = controlID(first, "PDF");
    const again: AgentActionV2 = { kind: "save_pdf", control: pdf };
    await h.answer(first, again);
    const failed = await h.decisionAfterWaits(2);
    expect(lastLine(failed)).toContain(`save_pdf ${pdf} -> not a PDF (text/html, 403)`);
    await h.answer(failed, again);
    const refused = await h.decisionAfterWaits(3);
    expect(lastLine(refused)).toContain(`save_pdf ${pdf} -> not run`);

    if (alternative === "the same link, opened") {
      opened = true;
      await h.answer(refused, { kind: "open", control: pdf });
      const viewer = await h.decisionAfterWaits(4);
      expect(lastLine(viewer)).toBe(`open ${pdf} -> navigated to ${host}/article/one/pdf`);
      await save(h, viewer, "late");
      expect(reads(h)).toEqual([pdf, undefined]);
      return;
    }
    // Another link that fails too says nothing new about the first one.
    const draft = controlID(refused, "Draft");
    await h.answer(refused, { kind: "save_pdf", control: draft });
    const both = await h.decisionAfterWaits(4);
    expect(lastLine(both)).toContain(`save_pdf ${draft} -> not a PDF (text/html, 404)`);
    await h.answer(both, again);
    const still = await h.decisionAfterWaits(5);
    expect(lastLine(still)).toContain(`save_pdf ${pdf} -> not run`);
    const copy = controlID(still, "Accepted copy");
    await save(h, still, "early", { action: { kind: "save_pdf", control: copy } });
    expect(reads(h)).toEqual([pdf, draft, copy]);
  });

for (const ending of ["repeats a failed save", "refuses after a click that changed nothing"] as const)
  test(`trial C2: a model that ${ending} ends the publisher route, and the library route alone is credited with the PDF`, async () => {
    const h = await harness({
      providerHosts: [host],
      html: `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p>
<button type="button">Get access</button><a href="${linkAt}">PDF</a></main>`,
      fetch: async address => address === libraryPDF ? pdfResponse() : refusal(403),
    });
    let last = await firstDecision(h);
    if (ending === "repeats a failed save") {
      const again: AgentActionV2 = { kind: "save_pdf", control: controlID(last, "PDF") };
      for (let n = 2; n <= 4; n++) {
        await h.answer(last, again);
        last = await h.decisionAfterWaits(n);
      }
      await h.answer(last, again);
    } else {
      const button = controlID(last, "Get access");
      await h.answer(last, { kind: "click", control: button });
      last = await h.decisionAfterWaits(2);
      expect(lastLine(last)).toBe(`click ${button} -> no page change`);
      await h.answer(last, { kind: "blocked", blocker: "no_access" });
    }
    expect((await h.settle()).payload["outcome"]).toBe("unknown");
    await until(() => outcomes(h).length === 1);
    // A 403 body is not the model's word that there is no access: only the
    // explicit refusal reports no_entitlement.
    const ended: { outcome: string; gate: Record<string, unknown>; actions: PageAction[]; decisions: number } = ending === "repeats a failed save"
      ? { outcome: "ui_changed", gate: { ...epoch, gate: "budget_exhausted" }, actions: ["pdf_begin", "pdf_end"], decisions: 4 }
      : { outcome: "no_entitlement", gate: { ...epoch, gate: "model_blocked", blocker: "no_access", request_id: last.payload["request_id"] },
        actions: ["click"], decisions: 2 };
    expect(outcomes(h)).toEqual([ended.outcome]);
    expect(gates(h).map(gate => gate.payload)).toEqual([ended.gate]);
    expect(pageActions(h)).toEqual(ended.actions);
    expect(decisions(h)).toBe(ended.decisions);
    expect(h.downloads.started).toHaveLength(0);
    // Nothing here proves access either.
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
    expect(h.of("claim_observation").filter(frame => frame.payload["event_kind"] === "entitled_landing")).toHaveLength(0);

    const after = await h.driveNext(libraryEpoch, libraryAt, `<title>Library</title><main><h1>Example article</h1>
<a href="${libraryPDF}">PDF</a></main>`);
    const library = await h.decision(ended.decisions + 1);
    expect(observationOf(library).history).toEqual([]);
    const link = controlID(library, "PDF");
    // An answer to the publisher's last question has no authority here, even
    // when it names this page's revision and control.
    await h.answer(last, { kind: "open", control: link }, observationOf(library).revision);
    await flush();
    expect(pageActions(h)).toEqual(ended.actions);
    expect(h.tabs.navigations).toEqual([]);
    // Nor does the publisher's failed save count against the library's link.
    await save(h, library, "late", { action: { kind: "save_pdf", control: link }, after, tuple: libraryEpoch });
    expect(outcomes(h)).toEqual([ended.outcome]);
  });

test("trial C3: a no_access refusal is dropped when the unchanged click shows its PDF link while the model decides", async () => {
  const h = await harness({
    providerHosts: [host],
    html: `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p><button type="button">Get access</button></main>`,
    fetch: async address => address === linkAt ? pdfResponse() : refusal(404),
  });
  const first = await firstDecision(h);
  const button = controlID(first, "Get access");
  await h.answer(first, { kind: "click", control: button });
  const unchanged = await h.decisionAfterWaits(2);
  expect(lastLine(unchanged)).toBe(`click ${button} -> no page change`);
  documentIn(h).querySelector("button")!.insertAdjacentHTML("afterend", `<a href="${linkAt}">PDF</a>`);
  await h.answer(unchanged, { kind: "blocked", blocker: "no_access" });
  const shown = await h.decisionAfterWaits(3);
  // The refusal was about a page that is gone: no gate, no lost entitlement.
  expect(gates(h)).toHaveLength(0);
  expect(outcomes(h)).toEqual([]);
  await save(h, shown, "early", { action: { kind: "save_pdf", control: controlID(shown, "PDF") } });
  expect(pageActions(h)).toEqual(["click", "pdf_begin", "pdf_chunk", "pdf_end"]);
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
    // The page still offers its PDF controls: the model is asked once more.
    await h.answer(await firstDecision(h), { kind: "blocked", blocker: "other" });
    await h.answer(await h.decision(2), { kind: "blocked", blocker: "other" });
    await h.settle();
    await until(() => outcomes(h).length === 1);
    const openGate = gates(h).map(gate => gate.payload);
    expect(openGate).toMatchObject([{ gate: "model_blocked", blocker: "other" }]);

    const after = await h.driveNext(libraryEpoch, libraryAt, `<title>Library</title><main><h1>Example article</h1>
<button type="button">Show options</button></main>`);
    const options = documentIn(h).querySelector("button")!;
    options.addEventListener("click", () => options.insertAdjacentHTML("afterend", `<a href="${readerAt}">Go to reader</a>`));
    const library = await h.decision(3);
    await h.answer(library, { kind: "click", control: controlID(library, "Show options") });
    const listed = await h.decisionAfterWaits(4);
    const link = controlID(listed, "Go to reader");
    await h.answer(listed, { kind: "open", control: link });
    const loading = await h.decision(5);
    expect(lastLine(loading)).toBe(`open ${link} -> navigated to reader.example/session/one`);
    await h.answer(loading, { kind: "wait" });
    await h.paused();
    // No prompt yet: nobody has been asked to sign in.
    expect(h.of("auth_pending")).toHaveLength(0);
    documentIn(h).querySelector("main")!.innerHTML = html;
    let stop: Record<string, unknown> = { ...libraryEpoch, gate: "credentials_required" };
    if (prompt === "account") {
      const asked = await h.decisionAfterWaits(6);
      await h.answer(asked, { kind: "blocked", blocker: "sign_in" });
      stop = { ...libraryEpoch, gate: "model_blocked", blocker: "sign_in", request_id: asked.payload["request_id"] };
    } else await h.tick();
    expect((await h.settle(after, libraryEpoch)).payload).toMatchObject({ ...libraryEpoch, outcome: "cancelled" });
    await until(() => h.job()?.status === "auth_pending");
    await h.loopEnded();
    expect(gates(h).map(gate => gate.payload)).toEqual([...openGate, stop]);
    // A password field stops the attempt before the model sees the page.
    expect(decisions(h)).toBe(prompt === "account" ? 6 : 5);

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
