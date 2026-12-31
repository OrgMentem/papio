// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Agent actions v2 loop reach (dev/plans/agent-actions-v2/spec.md, sections
// 1.5 and 5): one attempt across documents and child tabs, open/goto/back,
// save_pdf through the offscreen document, a PDF tab, and the loop review's
// findings (bounded page calls, receipts, revisions, ownership).
import { afterEach, expect, test } from "bun:test";
import { AGENT_PDF_MAX_BYTES } from "../src/offscreen-save";
import { jobDownloadFilename, type ActiveJob, type StoreShape } from "../src/state";
import type { BrowserMessage } from "../src/protocol";
import type { DownloadItemLike } from "../src/background";
import {
  cleanup, controlID, doi, epoch, firstDecision, flush, gates, harness, host, jobID, observationOf, tabID, until, url, usernameFirstHTML,
  v2Features, type Harness,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

const other = "publisher.example";
const pdfBody = (size: number): Uint8Array<ArrayBuffer> => {
  const body = new Uint8Array(size);
  body.set([0x25, 0x50, 0x44, 0x46, 0x2d]);
  return body;
};
const pdfResponse = (body: Uint8Array<ArrayBuffer>, type = "application/pdf", status = 200) =>
  new Response(body, { status, headers: { "content-type": type, "content-length": String(body.length) } });
const pageState = () => (globalThis as { papioAgentPage?: { pdf?: unknown } }).papioAgentPage;
const track = (h: Harness) => Reflect.get(h.bridge, "downloads").get(jobID) as { ids: Set<number>; ambiguous: boolean; agentSave?: unknown } | undefined;
const history = (frame: BrowserMessage) => observationOf(frame).history;
/** A Chrome PDF viewer tab: no controls, the document is the PDF. */
const pdfTab = (h: Harness) => {
  h.win.document.body.innerHTML = '<embed type="application/pdf" src="about:blank">';
  Object.defineProperty(h.win.document, "contentType", { value: "application/pdf", configurable: true });
};
async function end(h: Harness, frame: BrowserMessage) {
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  return h.settle();
}
const released = (h: Harness) => {
  expect(h.drives().has(jobID)).toBe(false);
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
  expect(Object.keys(h.backend.store.providerDrainLeases ?? {})).toHaveLength(0);
};

// --- one attempt across documents --------------------------------------------

test("open on a link to another origin binds the new document; a handle from the old one is refused and history continues", async () => {
  const target = `https://${other}/article/full?token=SIGNED`;
  const h = await harness({
    html: `<title>Example article</title><main><h1>Example article</h1><a href="${target}">Full text</a></main>`,
    sites: { [target]: `<title>Full text</title><main><h1>Full text</h1><p>Body.</p><button type="button">Accept</button></main>` },
  });
  const first = await firstDecision(h);
  const link = controlID(first, "Full text");
  await h.answer(first, { kind: "open", control: link });
  const second = await h.decision(2);
  expect(h.tabs.navigations).toEqual([{ tabID, url: target }]);
  expect(observationOf(second).page).toMatchObject({ host: other, path: "/article/full" });
  const opened = `open ${link} -> navigated to ${other}/article/full`;
  expect(history(second)).toEqual([opened]);
  // Control ids restart in each document: the old handle, sent with the old
  // document's revision, is not applied to the new one.
  await h.answer(second, { kind: "click", control: link }, observationOf(first).revision);
  const third = await h.decision(3);
  expect(history(third)).toEqual([opened]);
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  const accept = controlID(third, "Accept");
  await h.answer(third, { kind: "click", control: accept });
  await h.tick();
  const fourth = await h.decision(4);
  expect(history(fourth)).toEqual([opened, `click ${accept} -> no page change`]);
  expect(h.pageCalls.filter(call => call.op === "click").map(call => call.id)).toEqual([accept]);
  await end(h, fourth);
  expect(gates(h)).toHaveLength(1);
  expect(JSON.stringify(h.frames)).not.toContain("SIGNED");
});

test("a navigation through a redirect chain over three hosts binds where it settles", async () => {
  const final = "https://c.example/final?sig=SIGNED";
  const h = await harness({ autoNavigate: false, sites: { [final]: "<title>Final</title><main><p>Final page</p></main>" } });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "goto", url: "https://a.example/go?next=1" });
  await until(() => h.tabs.navigations.length === 1);
  await h.tick();
  h.tabs.patch(tabID, { url: "https://b.example/hop" });
  await h.tick();
  await h.arrive(tabID, final, { transitionQualifiers: ["server_redirect"] });
  await h.tick();
  const second = await h.decision(2);
  expect(observationOf(second).page).toMatchObject({ host: "c.example", path: "/final" });
  expect(history(second)).toEqual(["goto -> navigated to c.example/final"]);
  expect(gates(h)).toHaveLength(0);
  await end(h, second);
  const wire = JSON.stringify(h.frames);
  expect(wire).not.toContain("SIGNED");
  expect(wire).not.toContain("a.example");
});

for (const commit of [{ transitionType: "typed" }, { transitionType: "link", transitionQualifiers: ["from_address_bar"] }])
  test(`an operator navigation (${commit.transitionQualifiers?.[0] ?? commit.transitionType}) ends the attempt without dispatching`, async () => {
    const h = await harness();
    const first = await firstDecision(h);
    await h.arrive(tabID, `https://${host}/elsewhere`, commit);
    await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
    const result = await h.settle();
    expect(result.payload["outcome"]).toBe("unknown");
    expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
    expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["authority_lost"]);
    expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  });

// --- child tabs --------------------------------------------------------------

test("open on a link that names a new tab: the worker opens it inactive beside its opener and the attempt follows it", async () => {
  const viewer = `https://viewer.example/doc?key=SIGNED`;
  const h = await harness({
    html: `<title>Example article</title><main><a href="${viewer}" target="_blank">Viewer</a></main>`,
    sites: { [viewer]: "<title>Viewer</title><main><p>Viewer page</p></main>" },
  });
  const first = await firstDecision(h);
  const link = controlID(first, "Viewer");
  await h.answer(first, { kind: "open", control: link });
  const second = await h.decision(2);
  expect(h.tabs.created).toEqual([expect.objectContaining({ url: viewer, active: false, openerTabId: tabID })]);
  expect(h.tabs.navigations).toHaveLength(0);
  expect(history(second)).toEqual([`open ${link} -> opened viewer.example/doc in a new tab; now viewing it`]);
  expect(observationOf(second).page).toMatchObject({ host: "viewer.example", path: "/doc" });
  const child = h.tabs.list().find(tab => tab.url === viewer)!.id!;
  expect(h.pageCalls.at(-1)?.tab).toBe(child);
  // The job keeps its own tab; the child is the attempt's.
  expect(h.job()?.tab_id).toBe(tabID);
  await end(h, second);
});

for (const opener of ["the bound tab", "another tab"] as const)
  test(`a tab the page opens is ${opener === "the bound tab" ? "adopted" : "not adopted when its opener is another tab"}`, async () => {
    const viewer = "https://viewer.example/doc";
    const h = await harness({
      html: `<title>Example article</title><main><h1>Example article</h1><button type="button">Open viewer</button></main>`,
      sites: { [viewer]: "<title>Viewer</title><main><p>Viewer page</p></main>" },
    });
    const first = await firstDecision(h);
    const button = controlID(first, "Open viewer");
    h.setBeforePage(async request => {
      if (request.op === "click") await h.pageOpens(90, viewer, opener === "the bound tab" ? tabID : 55);
    });
    await h.answer(first, { kind: "click", control: button });
    await h.tick();
    const second = await h.decision(2);
    if (opener === "the bound tab") {
      expect(history(second)).toEqual([`click ${button} -> opened viewer.example/doc in a new tab; now viewing it`]);
      expect(observationOf(second).page.host).toBe("viewer.example");
      expect(h.pageCalls.at(-1)?.tab).toBe(90);
    } else {
      expect(history(second)).toEqual([`click ${button} -> no page change`]);
      expect(observationOf(second).page.host).toBe(host);
      expect(h.pageCalls.every(call => call.tab === tabID)).toBe(true);
    }
    await end(h, second);
  });

// --- goto and back -------------------------------------------------------------

test("goto a host papio has no access to is a history line and no navigation", async () => {
  const h = await harness({ denied: ["closed.example"] });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "goto", url: "https://closed.example/paper?sid=SIGNED" });
  const second = await h.decision(2);
  expect(history(second)).toEqual(["goto -> no access to closed.example"]);
  expect(h.tabs.navigations).toHaveLength(0);
  expect(gates(h)).toHaveLength(0);
  await end(h, second);
  expect(JSON.stringify(h.frames)).not.toContain("SIGNED");
});

test("a rejected goto and an open of the same link cost one navigation; another signed link still works", async () => {
  const bad = `https://${other}/paper?sig=EXPIRED`;
  const good = `https://${other}/paper?sig=RENEWED`;
  const h = await harness({
    html: `<main><a href="${bad}">Reader</a><a href="${good}">Other copy</a></main>`,
    sites: { [good]: "<main><h1>Full paper</h1></main>" },
  });
  const update = h.tabs.update.bind(h.tabs);
  const attempts: string[] = [];
  h.tabs.update = async (id, props) => {
    if (props.url) attempts.push(props.url);
    if (props.url === bad) throw new Error(`Could not load ${bad}`);
    return update(id, props);
  };
  const first = await firstDecision(h);
  await h.answer(first, { kind: "goto", url: bad });
  const second = await h.decision(2);
  expect(history(second)).toEqual(["goto -> the page did not load"]);
  await h.answer(second, { kind: "open", control: controlID(second, "Reader") });
  const third = await h.decision(3);
  expect(history(third).at(-1)).toContain("Choose another link or control");
  await h.answer(third, { kind: "open", control: controlID(third, "Other copy") });
  const fourth = await h.decision(4);
  expect(observationOf(fourth).page).toMatchObject({ host: other, path: "/paper" });
  expect(attempts).toEqual([bad, good]);
  expect(JSON.stringify(h.frames)).not.toMatch(/EXPIRED|RENEWED/);
  await end(h, fourth);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(1);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
});

test("a changed article can offer the same failed address again and deliver its attachment", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  const target = `https://${other}/paper.pdf?token=PRIVATE`;
  let attempts = 0;
  h.tabs.update = async id => {
    if (++attempts === 1) throw new Error("Failed to navigate");
    await h.downloads.onCreated.emit({ id: 950, url: target, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
    return h.tabs.snapshot(id)!;
  };
  await h.answer(first, { kind: "goto", url: target });
  const second = await h.decision(2);
  h.win.document.querySelector("p")!.textContent = "Your document is ready.";
  await h.answer(second, { kind: "wait" });
  const third = await h.decisionAfterWaits(3);
  expect(observationOf(third).revision).not.toBe(observationOf(second).revision);
  await h.answer(third, { kind: "goto", url: target });
  await until(() => track(h)?.ids.has(950) === true);
  h.downloads.items.set(950, { id: 950, url: target, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 99, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 950, state: { current: "complete" } });
  expect((await h.settle()).payload["outcome"]).toBe("success");
  await completing;
  expect(attempts).toBe(2);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  expect(JSON.stringify(h.frames)).not.toContain("PRIVATE");
});

test("a goto whose browser call has not settled cannot be sent a second time", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  const entered = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  h.tabs.update = async id => {
    entered.resolve();
    await release.promise;
    return h.tabs.snapshot(id)!;
  };
  await h.answer(first, { kind: "goto", url: `https://${other}/paper` });
  await entered.promise;
  await h.expire(20_000);
  await h.settle();
  release.resolve();
  await h.loopEnded();
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["navigation_failed"]);
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  released(h);
});

test("back with no earlier page is a history line; back with one binds the earlier document without ending the attempt", async () => {
  const none = await harness();
  const first = await firstDecision(none);
  await none.answer(first, { kind: "back" });
  expect(history(await none.decision(2))).toEqual(["back -> no earlier page"]);
  expect(gates(none)).toHaveLength(0);

  cleanup();
  const previous = `https://${host}/article/previous`;
  const h = await harness({ backTo: previous, sites: { [previous]: "<title>Previous</title><main><p>Earlier page</p></main>" } });
  const start = await firstDecision(h);
  await h.answer(start, { kind: "back" });
  const second = await h.decisionAfterWaits(2);
  expect(history(second)).toEqual([`back -> navigated to ${host}/article/previous`]);
  expect(gates(h)).toHaveLength(0);
  await end(h, second);
});

// --- save_pdf ------------------------------------------------------------------

test("a PDF tab is observed, and save_pdf makes its 2.5 MiB PDF the job's one tracked download, dropping every copy of the bytes", async () => {
  const size = 2.5 * 1024 * 1024;
  const fetched: string[] = [];
  const h = await harness({ fetch: async address => { fetched.push(address); return pdfResponse(pdfBody(size)); } });
  pdfTab(h);
  const first = await firstDecision(h);
  expect(observationOf(first).page).toMatchObject({ host, path: "/article/one", content_type: "application/pdf" });
  expect(observationOf(first).controls).toEqual([]);
  await h.answer(first, { kind: "save_pdf" });
  await until(() => h.downloads.started.length === 1);
  const started = h.downloads.started[0]!;
  expect(started).toMatchObject({ filename: jobDownloadFilename(jobID), conflictAction: "uniquify", saveAs: false });
  expect(started.url.startsWith("blob:chrome-extension://")).toBe(true);
  // The page read its own address with its own credentials, once.
  expect(fetched).toHaveLength(1);
  expect(fetched[0]!.startsWith(`https://${host}/article/one?session=QSECRET`)).toBe(true);
  await until(() => h.pageCalls.some(call => call.op === "pdf_end"));
  expect(h.pageCalls.filter(call => call.op === "pdf_chunk")).toHaveLength(3);
  expect(pageState()?.pdf).toBeUndefined();
  expect(track(h)?.ids).toEqual(new Set([901]));
  // The blob lives until its download ends.
  expect(h.offscreen).toMatchObject({ open: true, created: 1 });
  expect(h.offscreen.blobs.has(started.url)).toBe(true);
  await h.downloads.onCreated.emit({ id: 901, url: started.url, state: "in_progress", byExtensionId: "papio-extension-id" });
  h.downloads.items.set(901, { id: 901, url: started.url, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: size, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  const result = await h.settle();
  await completing;
  expect(result.payload["outcome"]).toBe("success");
  expect(h.of("download_complete")[0]?.payload["producer"]).toEqual({ effect_kind: "generic_drive", ...epoch });
  expect(h.offscreen).toMatchObject({ open: false, created: 1, closed: 1 });
  expect(h.offscreen.blobs.size).toBe(0);
  expect(gates(h)).toHaveLength(0);
  expect(JSON.stringify(h.frames)).not.toContain("QSECRET");
});

test("save_pdf reconciles a completed ID without onChanged and a late delta cannot report it twice", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  await h.answer(await firstDecision(h), { kind: "save_pdf" });
  await h.paused();
  h.downloads.items.set(901, { ...h.downloads.items.get(901)!, state: "complete", fileSize: 4096, mime: "application/pdf" });
  await h.tick();
  const result = await h.request("provider_drive_epoch_result_request");
  expect(result.payload).toMatchObject({ ...epoch, outcome: "success" });
  expect(h.offscreen.open).toBe(false);
  // The daemon has not answered. The file handler owns the result now.
  await h.tick();
  await h.loopEnded();
  released(h);
  await h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  await h.settle();
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  expect(h.of("download_started").map(frame => frame.payload["download_id"])).toEqual([901]);
  expect(h.of("download_complete").map(frame => frame.payload)).toEqual([{
    download_id: 901, filename: jobDownloadFilename(jobID).split("/").pop(), size_bytes: 4096,
    producer: { effect_kind: "generic_drive", ...epoch },
  }]);
  expect(gates(h)).toHaveLength(0);
});

for (const ending of ["html", "interrupted"] as const)
  test(`a quick ${ending} record without onChanged returns the receipt to the same agent`, async () => {
    const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
    pdfTab(h);
    await h.answer(await firstDecision(h), { kind: "save_pdf" });
    await h.paused();
    h.downloads.items.set(901, { ...h.downloads.items.get(901)!, state: ending === "html" ? "complete" : "interrupted", mime: "text/html" });
    const second = await h.decisionAfterWaits(2);
    expect(history(second)).toEqual(["save_pdf -> download started",
      ending === "html" ? "download -> not a PDF (text/html)" : "download -> interrupted"]);
    expect(h.offscreen.open).toBe(false);
    expect(h.job()?.generic_drive_epoch?.in_flight_download_id).toBeUndefined();
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
    await end(h, second);
  });

test("save_pdf at the page's 100 MiB cap is saved; one byte more is a history line", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(AGENT_PDF_MAX_BYTES)) });
  pdfTab(h);
  const first = await firstDecision(h);
  await h.answer(first, { kind: "save_pdf" });
  await until(() => h.downloads.started.length === 1);
  expect(h.pageCalls.filter(call => call.op === "pdf_chunk")).toHaveLength(100);
  expect(track(h)?.ids).toEqual(new Set([901]));

  cleanup();
  const over = await harness({ fetch: async () => pdfResponse(pdfBody(AGENT_PDF_MAX_BYTES + 1)) });
  pdfTab(over);
  const start = await firstDecision(over);
  await over.answer(start, { kind: "save_pdf" });
  expect(history(await over.decision(2))).toEqual(["save_pdf -> the file is too large"]);
  expect(over.downloads.started).toHaveLength(0);
  expect(over.offscreen.created).toBe(0);
}, 120_000);

test("a page download at the moment of a save stays the user's", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  const first = await firstDecision(h);
  h.setBeforePage(async request => {
    if (request.op === "pdf_chunk") await h.downloads.onCreated.emit({ id: 950, tabId: tabID, url: `https://${host}/supplement.pdf`,
      referrer: `https://${host}/article/one?session=QSECRET`, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
  });
  await h.answer(first, { kind: "save_pdf" });
  await until(() => h.downloads.started.length === 1);
  await until(() => h.pageCalls.some(call => call.op === "pdf_end"));
  expect(track(h)?.ids).toEqual(new Set([901]));
  expect(track(h)?.ambiguous).toBe(false);
  expect(h.job()?.generic_drive_epoch?.in_flight_download_id).not.toBe(950);
});

for (const failure of ["html", "fetch", "download"] as const)
  test(`save_pdf ${failure === "html" ? "of a body that is not a PDF" : failure === "fetch" ? "whose fetch fails" : "whose download is refused"} is a history line and leaves no bytes`, async () => {
    const h = await harness({ fetch: async () => {
      if (failure === "fetch") throw new TypeError("Failed to fetch");
      return failure === "html" ? pdfResponse(new TextEncoder().encode("<html>sign in</html>"), "text/html; charset=utf-8") : pdfResponse(pdfBody(4096));
    } });
    if (failure === "download") h.downloads.failDownload = true;
    pdfTab(h);
    const first = await firstDecision(h);
    await h.answer(first, { kind: "save_pdf" });
    const second = await h.decision(2);
    expect(history(second)).toEqual([failure === "html" ? "save_pdf -> not a PDF (text/html, 200)"
      : failure === "fetch" ? "save_pdf -> the PDF could not be fetched" : "save_pdf -> the PDF could not be saved"]);
    expect(h.pageCalls.some(call => call.op === "pdf_end")).toBe(true);
    expect(pageState()?.pdf).toBeUndefined();
    expect(h.offscreen.open).toBe(false);
    expect(h.offscreen.blobs.size).toBe(0);
    expect(h.offscreen.created).toBe(failure === "download" ? 1 : 0);
    expect(track(h)?.ids.size ?? 0).toBe(0);
    expect(track(h)?.agentSave).toBeUndefined();
    expect(gates(h)).toHaveLength(0);
    await end(h, second);
  });

test("save_pdf where Chrome has no offscreen documents is a history line", async () => {
  const h = await harness({ noOffscreen: true, fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  const first = await firstDecision(h);
  await h.answer(first, { kind: "save_pdf" });
  expect(history(await h.decision(2))).toEqual(["save_pdf -> not supported by this browser"]);
  expect(h.pageCalls.some(call => call.op === "pdf_begin")).toBe(false);
  expect(h.downloads.started).toHaveLength(0);
});

test("a worker restart between handing over the bytes and starting the download leaves no document, blob or half-tracked download", async () => {
  const first = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(first);
  const decision = await firstDecision(first);
  let seed: StoreShape | undefined;
  first.setHangPage(request => {
    if (request.op !== "pdf_chunk") return false;
    seed = JSON.parse(JSON.stringify(first.backend.store)) as StoreShape;
    return true;
  });
  await first.answer(decision, { kind: "save_pdf" });
  await until(() => seed !== undefined);
  expect(first.offscreen.open).toBe(true);
  const second = await harness({ seed: seed!, offscreenLeftOpen: true });
  expect(second.offscreen).toMatchObject({ open: false, closed: 1 });
  await Reflect.get(second.bridge, "reconcileGenericDownloads").call(second.bridge);
  await second.classify();
  const result = await second.settle();
  await until(() => second.of("provider_outcome").length === 1);
  expect(result.payload["outcome"]).toBe("unknown");
  expect(second.downloads.started).toHaveLength(0);
  expect(Reflect.get(second.bridge, "downloads").has(jobID)).toBe(false);
  expect(second.pageCalls).toHaveLength(0);
});

// --- a model that gives up beside the file ---------------------------------------

const giveUp = { kind: "blocked", blocker: "other" } as const;
const workFile = `/jnls/example/pdf/${doi}~a-table-of-synthetic-results`;
/** The toolbar's PDF button leads nowhere; the file link stands last. */
const fileLastPage = `<title>Example article</title><main><h1>Example article</h1><button type="button">PDF</button>
<p>Abstract text.</p><button type="button">Accept cookies</button><a href="${workFile}">Download PDF</a></main>`;
const pageReads = (h: Harness) => h.pageCalls.filter(call => call.op === "pdf_begin").map(call => call.id);
const refusedPDF = () => pdfResponse(new TextEncoder().encode("<html>No access</html>"), "text/html", 403);
/** The one started download completes and settles the attempt as a success. */
async function delivered(h: Harness) {
  await until(() => h.downloads.started.length === 1);
  await h.paused();
  h.downloads.items.set(901, { ...h.downloads.items.get(901)!, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 4096, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  expect((await h.settle()).payload["outcome"]).toBe("success");
  await completing;
  expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual([901]);
  expect(h.downloads.started).toHaveLength(1);
  expect(gates(h)).toHaveLength(0);
}
/** The attempt ended on the model's `other`; answers the operator detail. */
async function gaveUp(h: Harness, last: BrowserMessage): Promise<string> {
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  expect(gates(h).map(gate => gate.payload)).toEqual([{ ...epoch, gate: "model_blocked", blocker: "other", request_id: last.payload["request_id"] }]);
  await until(() => h.of("provider_outcome").length === 1);
  return String(h.of("provider_outcome")[0]!.payload["detail"]);
}

for (const kind of ["save_pdf", "open"] as const)
  test(`blocked other beside an untried file link asks once more and names the link; ${kind} then delivers the paper`, async () => {
    const h = await harness({ html: fileLastPage, sites: { [`https://${host}${workFile}`]: '<embed type="application/pdf" src="about:blank">' },
      fetch: async () => pdfResponse(pdfBody(4096)) });
    h.setBeforePage((_request, tab) => {
      const page = h.pages.get(tab)!.document;
      if (page.location.pathname === workFile) Object.defineProperty(page, "contentType", { value: "application/pdf", configurable: true });
    });
    const first = await firstDecision(h);
    const link = controlID(first, "Download PDF");
    await h.answer(first, giveUp);
    const second = await h.decision(2);
    expect(history(second)).toEqual([`blocked other -> untried: control ${link} "Download PDF". Try save_pdf or open on it.`]);
    expect(gates(h)).toHaveLength(0);
    expect(pageReads(h)).toEqual([]);
    await h.answer(second, { kind, control: link });
    if (kind === "open") await h.answer(await h.decisionAfterWaits(3), { kind: "save_pdf" });
    await delivered(h);
    expect(pageReads(h)).toEqual([kind === "open" ? undefined : link]);
  });

test("blocked other twice: the executor saves the one link that names the work, once", async () => {
  const fetched: string[] = [];
  const h = await harness({ html: fileLastPage, fetch: async address => { fetched.push(address); return pdfResponse(pdfBody(4096)); } });
  const first = await firstDecision(h);
  await h.answer(first, giveUp);
  await h.answer(await h.decision(2), giveUp);
  await delivered(h);
  expect(fetched).toEqual([`https://${host}${workFile}`]);
  expect(pageReads(h)).toEqual([controlID(first, "Download PDF")]);
  expect(h.of("agent_decide_request_v2")).toHaveLength(2);
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
});

test("blocked other twice: a file link that returns HTML is a history line, is not read again, and the stop says a file was there", async () => {
  const h = await harness({ html: fileLastPage, fetch: async () => refusedPDF() });
  const first = await firstDecision(h);
  const link = controlID(first, "Download PDF");
  await h.answer(first, giveUp);
  await h.answer(await h.decision(2), giveUp);
  const third = await h.decisionAfterWaits(3);
  expect(history(third).at(-1)).toContain(`save_pdf ${link} -> not a PDF (text/html, 403)`);
  await h.answer(third, giveUp);
  expect(await gaveUp(h, third)).toContain("Article agent stopped [model_blocked]: the decision model reported the page blocked (other): a PDF or file link was present but could not be read.");
  expect(pageReads(h)).toEqual([link]);
  expect(h.downloads.started).toHaveLength(0);
  expect(h.of("agent_decide_request_v2")).toHaveLength(3);
});

test("a file link the model already read without a PDF earns neither a second question nor a second read", async () => {
  const h = await harness({ html: `<main><h1>Example article</h1><a href="${workFile}">Download PDF</a></main>`, fetch: async () => refusedPDF() });
  const first = await firstDecision(h);
  const link = controlID(first, "Download PDF");
  await h.answer(first, { kind: "save_pdf", control: link });
  const second = await h.decisionAfterWaits(2);
  await h.answer(second, giveUp);
  expect(await gaveUp(h, second)).toContain("(other): a PDF or file link was present but could not be read.");
  expect(pageReads(h)).toEqual([link]);
});

test("a full file link beside a preview of the same DOI is the one the hint names and the executor saves", async () => {
  const fetched: string[] = [];
  const h = await harness({ html: `<main><h1>Example article</h1><a href="/preview/${doi}.pdf">Preview PDF</a><a href="/pdf/${doi}.pdf">PDF</a></main>`,
    fetch: async address => { fetched.push(address); return pdfResponse(pdfBody(4096)); } });
  const first = await firstDecision(h);
  expect(observationOf(first).controls.map(control => control.label)).toEqual(["Preview PDF", "PDF"]);
  await h.answer(first, giveUp);
  const second = await h.decision(2);
  expect(history(second).at(-1)).toContain(`control ${controlID(first, "PDF")} "PDF"`);
  await h.answer(second, giveUp);
  await delivered(h);
  expect(fetched).toEqual([`https://${host}/pdf/${doi}.pdf`]);
});

test("a tab whose initial route shows a PDF is saved at once when the model answers wait", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  await h.answer(await firstDecision(h), { kind: "wait" });
  await delivered(h);
  expect(pageReads(h)).toEqual([undefined]);
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
});

test("a goto away from a PDF tab runs, and the PDF is not read", async () => {
  const target = `https://${other}/article/full`;
  const h = await harness({ sites: { [target]: "<title>Full</title><main><button>Help</button></main>" }, fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  await h.answer(await firstDecision(h), { kind: "goto", url: target });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).page).toMatchObject({ host: other, path: "/article/full" });
  expect(h.tabs.navigations).toEqual([{ tabID, url: target }]);
  expect(pageReads(h)).toEqual([]);
  await end(h, second);
});

/** Every document at `path` is a PDF in Chrome's viewer. */
const showPDFAt = (h: Harness, path: string) => h.setBeforePage((_request, tab) => {
  const page = h.pages.get(tab)!.document;
  if (page.location.pathname === path) Object.defineProperty(page, "contentType", { value: "application/pdf", configurable: true });
});

for (const [name, path] of [
  ["another DOI", "/doi/pdf/10.9999/another"],
  ["a longer DOI", `/doi/pdf/${doi}.pub3`],
  ["a preview", `/preview/${doi}.pdf`],
  ["a supplement", `/doi/suppl/${doi}/suppl_file/one.pdf`],
  ["a versioned supplement", `/pdf/${doi}v2.sa1.pdf`],
  ["a media file", "/content/early/media-1.pdf"],
  ["no DOI, reached by a goto", "/files/one"],
] as const)
  test(`a PDF tab whose address names ${name} is never read by the executor`, async () => {
    const at = `https://${host}${path}`;
    const h = await harness({ sites: { [at]: '<embed type="application/pdf" src="about:blank">' }, fetch: async () => pdfResponse(pdfBody(4096)) });
    showPDFAt(h, path);
    await h.answer(await firstDecision(h), { kind: "goto", url: at });
    const second = await h.decisionAfterWaits(2);
    expect(observationOf(second).page).toMatchObject({ path, content_type: "application/pdf" });
    await h.answer(second, { kind: "wait" });
    await h.paused();
    h.pages.get(tabID)!.document.body.innerHTML = "<p>Page 1</p>";
    const third = await h.decisionAfterWaits(3);
    expect(history(third).at(-1)).toBe("wait -> page changed");
    await h.answer(third, giveUp);
    expect(await gaveUp(h, third)).toContain("(other): the page showed no usable control.");
    expect(pageReads(h)).toEqual([]);
    expect(h.downloads.started).toHaveLength(0);
  });

for (const [label, href, saved] of [["Download PDF", workFile, true], ["Read more", "/go/one", false]] as const)
  test(`a PDF at an address with no DOI, reached from ${saved ? "the work's file link, is saved on a wait" : "a neutral link, is not read"}`, async () => {
    const h = await harness({ autoNavigate: false, html: `<main><h1>Example article</h1><a href="${href}">${label}</a></main>`,
      fetch: async () => pdfResponse(pdfBody(4096)) });
    const at = "https://files.example/files/one";
    h.sites[at] = '<embed type="application/pdf" src="about:blank">';
    showPDFAt(h, "/files/one");
    const first = await firstDecision(h);
    await h.answer(first, { kind: "open", control: controlID(first, label) });
    await until(() => h.tabs.navigations.length === 1);
    await h.arrive(tabID, at, { transitionQualifiers: ["server_redirect"] });
    const second = await h.decisionAfterWaits(2);
    expect(observationOf(second).page).toMatchObject({ host: "files.example", content_type: "application/pdf" });
    await h.answer(second, { kind: "wait" });
    if (saved) {
      await delivered(h);
      expect(pageReads(h)).toEqual([undefined]);
      return;
    }
    await h.paused();
    expect(pageReads(h)).toEqual([]);
    expect(h.downloads.started).toHaveLength(0);
  });

test("an empty HTML document at the work's PDF address gets its first wait, is read once on the second, and later waits are waits", async () => {
  const at = `https://${host}/doi/pdf/${doi}`;
  const h = await harness({ sites: { [at]: "<title></title><main></main>" }, fetch: async () => refusedPDF() });
  await h.answer(await firstDecision(h), { kind: "goto", url: at });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).controls).toEqual([]);
  await h.answer(second, { kind: "wait" });
  await h.paused();
  expect(pageReads(h)).toEqual([]);
  h.pages.get(tabID)!.document.querySelector("main")!.innerHTML = "<p>Still nothing here</p>";
  const third = await h.decisionAfterWaits(3);
  expect(history(third).at(-1)).toBe("wait -> page changed");
  expect(pageReads(h)).toEqual([]);
  await h.answer(third, { kind: "wait" });
  const fourth = await h.decisionAfterWaits(4);
  expect(history(fourth).at(-1)).toBe("save_pdf -> not a PDF (text/html, 403)");
  await h.answer(fourth, { kind: "wait" });
  await h.paused();
  h.pages.get(tabID)!.document.querySelector("main")!.innerHTML = "<p>Nothing at all</p>";
  const fifth = await h.decisionAfterWaits(5);
  expect(history(fifth).at(-1)).toMatch(/^wait -> page changed/);
  // The document was tried: no second question, and the stop names the case.
  await h.answer(fifth, giveUp);
  expect(await gaveUp(h, fifth)).toContain("(other): a PDF or file link was present but could not be read.");
  expect(pageReads(h)).toEqual([undefined]);
});

for (const [name, controls, asked, detail] of [
  ["two different file links", `<a href="/doi/pdf/${doi}">Download PDF</a><a href="/doi/pdfdirect/${doi}">Accepted version PDF</a>`, 2,
    "a PDF or file link was present but could not be read."],
  ["a file link that names no work", `<a href="/article/one/pdf">Download PDF</a>`, 2, "a PDF or file link was present but could not be read."],
  ["only links for other DOIs", `<button>Help</button><a href="/doi/pdf/10.9999/another">Download PDF</a><a href="/doi/pdf/${doi}2">PDF</a>`, 1,
    "the page had controls but none led to the file."],
  ["only a preview of the work", `<a href="/preview/${doi}.pdf">Preview PDF</a>`, 1, "the page had controls but none led to the file."],
  ["only an abstract path under the work's DOI", `<a href="/doi/${doi}/pdf/abstract/en">PDF</a>`, 1, "the page had controls but none led to the file."],
  ["only a sample by its label", `<a href="/doi/pdf/${doi}">Sample PDF</a>`, 1, "the page had controls but none led to the file."],
  ["only the front matter", `<button>Help</button><a href="/doi/pdf/${doi}.fmatter">Download PDF</a>`, 1, "the page had controls but none led to the file."],
  ["only purchase and login controls", `<button>Purchase PDF</button><a href="/login">Log in to download</a>`, 1,
    "the page had controls but none led to the file."],
  ["no control at all", "", 1, "the page showed no usable control."],
] as const)
  test(`blocked other on a page with ${name}: the executor reads nothing and the stop says why`, async () => {
    const h = await harness({ html: `<title>Example article</title><main><h1>Example article</h1>${controls}</main>`,
      fetch: async () => pdfResponse(pdfBody(4096)) });
    let last = await firstDecision(h);
    for (let n = 2; n <= asked; n++) {
      await h.answer(last, giveUp);
      last = await h.decision(n);
    }
    await h.answer(last, giveUp);
    expect(await gaveUp(h, last)).toContain(`the decision model reported the page blocked (other): ${detail}`);
    expect(h.of("agent_decide_request_v2")).toHaveLength(asked);
    expect(h.pageCalls.filter(call => call.op !== "observe")).toHaveLength(0);
    expect(h.downloads.started).toHaveLength(0);
  });

// --- loop review findings -------------------------------------------------------

for (const op of ["observe", "click"] as const)
  test(`a page that never answers ${op} ends the attempt at the call's bound and frees every lane`, async () => {
    const h = await harness({ features: [...v2Features, "agent_admission_v1"] });
    h.setHangPage(request => request.op === op);
    if (op === "observe") {
      await h.classify();
      await h.started();
    } else {
      const first = await firstDecision(h);
      await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
    }
    await until(() => h.pageCalls.some(call => call.op === op));
    await h.expire(20_000);
    const result = await h.settle();
    expect(result.payload["outcome"]).toBe("unknown");
    expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["page_binding_failed"]);
    expect(h.of("agent_admission_v1").map(frame => frame.payload["reason"])).toEqual(
      op === "observe" ? ["loop_started", "no_observation"] : ["loop_started"]);
    await until(() => h.of("provider_outcome").length === 1);
    released(h);
    expect(Reflect.get(h.bridge, "agentLoops").has(jobID)).toBe(false);
  });

test("a click download Chrome reports without a tab is bound to the source document by referrer and time", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  h.setBeforePage(async request => {
    if (request.op === "click") await h.downloads.onCreated.emit({ id: 950, url: "https://cdn.files.example/x.pdf",
      referrer: `https://${host}/`, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
  });
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  await until(() => track(h)?.ids.has(950) === true);
  h.downloads.items.set(950, { id: 950, url: "https://cdn.files.example/x.pdf", filename: `/tmp/papio/${jobID}/x.pdf`, fileSize: 99, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 950, state: { current: "complete" } });
  const result = await h.settle();
  await completing;
  expect(result.payload["outcome"]).toBe("success");
});

test("two receipts for one click are retired and the epoch settles without choosing a file", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  h.setBeforePage(async request => {
    if (request.op !== "click") return;
    for (const id of [950, 951]) await h.downloads.onCreated.emit({ id, url: `https://cdn.files.example/${id}.pdf`,
      referrer: `https://${host}/`, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
  });
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  const result = await h.settle();
  expect(result.payload["outcome"]).toBe("unknown");
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["authority_lost"]);
  await until(() => h.of("provider_outcome").length === 1);
  expect(Reflect.get(h.bridge, "downloads").has(jobID)).toBe(false);
  released(h);
});

test("no_access reports once per drive epoch: the library attempt after a publisher refusal reports its own", async () => {
  const h = await harness({ providerHosts: [host] });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "blocked", blocker: "no_access" });
  await h.settle();
  await until(() => h.of("provider_outcome").length === 1);
  // The daemon offers the job again for its library route: same job id, the
  // next drive epoch.
  const library = { drive_attempt_id: "agent-attempt-2", ordinal: 1, strategy: "generic" as const, revision: "1" };
  const offered: ActiveJob = { job_id: jobID, tab_id: tabID, offered_at: h.now(), expires_at: h.now() + 3600_000,
    status: "accepted", provider_hosts: [host], access_mode: "delegated", expected: { doi, title: "Example article" },
    generic_drive_epoch: { ...library, attempt_count: 0 }, unknown_count: 1, last_unknown_ms: h.now() - 10_000 };
  await h.update(store => ({ ...store, activeJobs: [...store.activeJobs.filter(job => job.job_id !== jobID), offered] }));
  Reflect.get(h.bridge, "handoffDrives").set(jobID, { tabID, token: {} });
  const after = h.frames.length;
  await h.classify();
  const start = await h.request("provider_drive_epoch_start_request", after);
  await h.reply(start, "provider_drive_epoch_start_result", { ...library, outcome: "started" });
  await until(() => h.of("agent_decide_request_v2").length === 2);
  const second = h.of("agent_decide_request_v2")[1]!;
  await h.answer(second, { kind: "blocked", blocker: "no_access" });
  const result = await h.request("provider_drive_epoch_result_request", after);
  await h.reply(result, "provider_drive_epoch_result", { ...library, outcome: "applied" });
  await until(() => h.of("provider_outcome").length === 2);
  expect(h.of("provider_outcome").map(frame => frame.payload["outcome"])).toEqual(["no_entitlement", "no_entitlement"]);
});

for (const kind of ["blocked", "scroll"] as const)
  test(`a ${kind} decision about a document replaced at the same address is not applied`, async () => {
    const h = await harness({ providerHosts: [host], sites: { [url]: "<title>Example article</title><main><h1>Replaced</h1><p>Other text.</p></main>" } });
    const first = await firstDecision(h);
    await h.arrive(tabID, url, { transitionQualifiers: ["client_redirect"] });
    await h.answer(first, kind === "blocked" ? { kind, blocker: "no_access" } : { kind, direction: "down" });
    const second = await h.decision(2);
    expect(gates(h)).toHaveLength(0);
    expect(h.of("provider_outcome")).toHaveLength(0);
    expect(h.pageCalls.some(call => call.op === "scroll")).toBe(false);
    expect(observationOf(second).text.join(" ")).toContain("Replaced");
    await end(h, second);
  });

test("an address written in page text reaches no frame with its query", async () => {
  const h = await harness({ html: `<title>Example article</title><main><h1>Example article</h1>
<p>Mirror at files.example/paper.pdf?TEXTSECRET today</p><button type="button">files.example/get#LABELSECRET</button></main>` });
  const first = await firstDecision(h);
  expect(observationOf(first).text.join(" ")).toContain("files.example/paper.pdf");
  expect(observationOf(first).controls.map(control => control.label)).toContain("files.example/get");
  await end(h, first);
  const wire = JSON.stringify(h.frames);
  expect(wire).not.toContain("TEXTSECRET");
  expect(wire).not.toContain("LABELSECRET");
});

test("a sign-in stop records the human wait and frees the drive before it settles the epoch", async () => {
  const h = await harness({ providerHosts: [host], html: usernameFirstHTML });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "blocked", blocker: "sign_in" });
  const result = await h.request("provider_drive_epoch_result_request");
  expect(h.job()).toMatchObject({ status: "auth_pending" });
  expect(h.job()?.generic_terminal).toBe(true);
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
  expect(h.drives().has(jobID)).toBe(false);
  await h.reply(result, "provider_drive_epoch_result", { ...epoch, outcome: "applied" });
});

test("an adapter download that starts while the agent waits for the slot keeps the job, and no epoch starts", async () => {
  const h = await harness();
  const holder = Reflect.get(h.bridge, "claimEffectGovernor").call(h.bridge, "job_other") as string;
  await h.classify();
  await until(() => h.timers.some(timer => timer.ms === 1000));
  Reflect.get(h.bridge, "downloads").set(jobID, { ids: new Set([960]), ambiguous: false, directOffer: false });
  await h.update(store => ({ ...store, activeJobs: store.activeJobs.map(job => job.job_id === jobID ? { ...job, download_initiated: true } : job) }));
  Reflect.get(h.bridge, "releaseEffectGovernor").call(h.bridge, "job_other", holder);
  await h.tick();
  await flush();
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.of("agent_decide_request_v2")).toHaveLength(0);
  expect(gates(h)).toHaveLength(0);
  expect(h.of("provider_outcome")).toHaveLength(0);
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
  expect(track(h)?.ids).toEqual(new Set([960]));
});

test("a download click waits for its receipt before the model is asked again, and says so when none comes", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  const button = controlID(first, "Download PDF");
  await h.answer(first, { kind: "click", control: button });
  for (let i = 0; i < 3; i++) await h.tick();
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  expect(h.pageCalls.filter(call => call.op === "click")).toHaveLength(1);
  h.advance(45_000);
  const second = await h.decisionAfterWaits(2);
  expect(history(second)).toEqual([`click ${button} -> no download started`]);
  await end(h, second);
});

// --- reach and lane review (second round) ---------------------------------------

const openViewerHTML = `<title>Example article</title><main><h1>Example article</h1><button type="button">Open viewer</button></main>`;

for (const when of ["existed before the click", "appears with no agent action pending"] as const)
  test(`a tab with the bound tab as opener that ${when} is not adopted`, async () => {
    const viewer = "https://viewer.example/doc";
    const h = await harness({ html: openViewerHTML, sites: { [viewer]: "<title>Viewer</title><main><p>Viewer</p></main>" } });
    if (when === "existed before the click") await h.pageOpens(91, viewer);
    const first = await firstDecision(h);
    if (when === "existed before the click") {
      const button = controlID(first, "Open viewer");
      // The person's old tab from this page reloads while the click runs.
      h.setBeforePage(async request => {
        if (request.op === "click") await h.tabs.onUpdated.emit(91, { status: "complete" }, h.tabs.snapshot(91)!);
      });
      await h.answer(first, { kind: "click", control: button });
      await h.tick();
      const second = await h.decision(2);
      expect(observationOf(second).history).toEqual([`click ${button} -> no page change`]);
      expect(observationOf(second).page.host).toBe(host);
      await end(h, second);
    } else {
      // The person opens a tab from the page while the model thinks.
      await h.pageOpens(92, viewer);
      await h.answer(first, { kind: "scroll", direction: "down" });
      await h.tick();
      const second = await h.decision(2);
      expect(observationOf(second).page.host).toBe(host);
      expect(h.pageCalls.every(call => call.tab === tabID)).toBe(true);
      await end(h, second);
    }
  });

for (const referrer of ["origin", "document"] as const)
  test(`a click download with a${referrer === "origin" ? "n origin-only" : " document"} referrer while the person has another tab on that origin is ${referrer === "origin" ? "not claimed" : "claimed"}`, async () => {
    const h = await harness();
    h.tabs.seed({ id: 55, url: `https://${host}/another/article`, status: "complete" });
    const first = await firstDecision(h);
    h.setBeforePage(async request => {
      if (request.op === "click") await h.downloads.onCreated.emit({ id: 950, url: "https://cdn.files.example/x.pdf",
        referrer: referrer === "origin" ? `https://${host}/` : `https://${host}/article/one?session=QSECRET`,
        startTime: new Date(h.now()).toISOString(), state: "in_progress" });
    });
    await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
    await until(() => h.pageCalls.some(call => call.op === "click"));
    await flush();
    expect(track(h)?.ids.has(950) ?? false).toBe(referrer === "document");
  });

test("a goto that loads a direct attachment binds its download by the address it loaded and ends the navigation wait", async () => {
  const attachment = "https://cdn.files.example/paper.pdf?sig=SIGNED";
  const h = await harness();
  const first = await firstDecision(h);
  // Chrome starts a download and commits no page: the tab stays where it was.
  h.tabs.update = (async (id: number) => {
    await h.downloads.onCreated.emit({ id: 950, url: attachment, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
    return h.tabs.snapshot(id)!;
  }) as typeof h.tabs.update;
  await h.answer(first, { kind: "goto", url: attachment });
  await until(() => track(h)?.ids.has(950) === true);
  h.downloads.items.set(950, { id: 950, url: attachment, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 99, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 950, state: { current: "complete" } });
  const result = await h.settle();
  await completing;
  expect(result.payload["outcome"]).toBe("success");
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  expect(JSON.stringify(h.frames)).not.toContain("SIGNED");
});

test("the agent's own Back to a history entry Chrome keeps as typed does not end the attempt", async () => {
  const previous = `https://${host}/article/previous`;
  const h = await harness({ backTo: previous, backTransition: "typed", sites: { [previous]: "<title>Previous</title><main><p>Earlier</p></main>" } });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "back" });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).history).toEqual([`back -> navigated to ${host}/article/previous`]);
  expect(gates(h)).toHaveLength(0);
  await end(h, second);
});

test("a download the person starts while save_pdf reads the PDF stays theirs", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  const first = await firstDecision(h);
  h.setBeforePage(async request => {
    if (request.op === "pdf_begin") await h.downloads.onCreated.emit({ id: 950, tabId: tabID, url: `https://${host}/supplement.pdf`,
      referrer: `https://${host}/article/one?session=QSECRET`, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
  });
  await h.answer(first, { kind: "save_pdf" });
  await until(() => h.downloads.started.length === 1);
  await until(() => h.pageCalls.some(call => call.op === "pdf_end"));
  expect(track(h)?.ids).toEqual(new Set([901]));
  expect(track(h)?.ambiguous).toBe(false);
});

test("a cancel during the chunk transfer starts no download and drops the bytes", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(3.5 * 1024 * 1024)) });
  pdfTab(h);
  const first = await firstDecision(h);
  h.setBeforePage(async request => {
    if (request.op === "pdf_chunk" && request.index === 1) await h.inbound("cancel", {});
  });
  await h.answer(first, { kind: "save_pdf" });
  await until(() => h.pageCalls.some(call => call.op === "pdf_end"));
  await flush();
  expect(h.downloads.started).toHaveLength(0);
  // No chunk moves after the cancel.
  expect(h.pageCalls.filter(call => call.op === "pdf_chunk").map(call => call.index)).toEqual([0, 1]);
  expect(h.offscreen.open).toBe(false);
  expect(h.offscreen.blobs.size).toBe(0);
});

for (const ending of ["complete", "interrupted"] as const)
  test(`a save download that is ${ending} before downloads.download returns releases the blob at once${ending === "interrupted" ? " and leaves no receipt" : ""}`, async () => {
    const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
    pdfTab(h);
    const first = await firstDecision(h);
    h.downloads.afterCreate = async (id) => {
      const item = h.downloads.items.get(id)!;
      await h.downloads.onCreated.emit(item);
      if (ending === "complete")
        h.downloads.items.set(id, { ...item, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 4096, mime: "application/pdf", state: "complete" });
      // Chrome does not wait for the handlers before download() resolves.
      void h.downloads.onChanged.emit({ id, state: { current: ending } });
      await flush();
    };
    await h.answer(first, { kind: "save_pdf" });
    await until(() => h.downloads.started.length === 1);
    await until(() => !h.offscreen.open);
    expect(h.offscreen.blobs.size).toBe(0);
    if (ending === "complete") {
      expect((await h.settle()).payload["outcome"]).toBe("success");
      return;
    }
    const second = await h.decisionAfterWaits(2);
    expect(observationOf(second).history).toEqual(["save_pdf -> download started", "download -> interrupted"]);
    expect(track(h)?.ids.size ?? 0).toBe(0);
    await end(h, second);
  });

test("a saved PDF whose download is interrupted later may be saved again on the unchanged page, and only the second file is the job's", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(4096)) });
  pdfTab(h);
  const saves = () => h.pageCalls.filter(call => call.op === "pdf_end").length;
  const first = await firstDecision(h);
  await h.answer(first, { kind: "save_pdf" });
  await until(() => saves() === 1);
  expect(track(h)?.ids).toEqual(new Set([901]));
  await h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" } });
  const second = await h.decisionAfterWaits(2);
  expect(history(second)).toEqual(["save_pdf -> download started", "download -> interrupted"]);
  // The read worked: this is not the failed read that is refused unrun.
  await h.answer(second, { kind: "save_pdf" });
  await until(() => saves() === 2);
  expect(track(h)?.ids).toEqual(new Set([902]));
  h.downloads.items.set(902, { ...h.downloads.items.get(902)!, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 4096, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 902, state: { current: "complete" } });
  expect((await h.settle()).payload["outcome"]).toBe("success");
  await completing;
  expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual([902]);
  expect(h.offscreen).toMatchObject({ open: false, created: 2, closed: 2 });
  expect(gates(h)).toHaveLength(0);
});

for (const [choice, action] of [["a no_access refusal", { kind: "blocked", blocker: "no_access" }], ["a save_pdf", { kind: "save_pdf" }]] as const)
  test(`${choice} chosen after an unchanged click has no effect once the person has navigated the tab`, async () => {
    const fetched: string[] = [];
    const h = await harness({ providerHosts: [host], html: openViewerHTML,
      fetch: async address => { fetched.push(address); return pdfResponse(pdfBody(4096)); } });
    const first = await firstDecision(h);
    const button = controlID(first, "Open viewer");
    await h.answer(first, { kind: "click", control: button });
    const second = await h.decisionAfterWaits(2);
    expect(history(second)).toEqual([`click ${button} -> no page change`]);
    await h.arrive(tabID, `https://${host}/elsewhere`, { transitionType: "typed" });
    await h.answer(second, action);
    expect((await h.settle()).payload["outcome"]).toBe("unknown");
    await h.loopEnded();
    // The person's page is not evidence about the paper's entitlement.
    expect(gates(h).map(frame => frame.payload)).toEqual([{ ...epoch, gate: "authority_lost" }]);
    expect(h.of("provider_outcome").map(frame => frame.payload["outcome"])).not.toContain("no_entitlement");
    expect(fetched).toEqual([]);
    expect(h.downloads.started).toHaveLength(0);
    expect(h.of("agent_decide_request_v2")).toHaveLength(2);
  });

test("a person who navigates the tab while save_pdf moves the bytes ends the attempt with no download and no bytes left", async () => {
  const h = await harness({ fetch: async () => pdfResponse(pdfBody(3.5 * 1024 * 1024)) });
  pdfTab(h);
  const first = await firstDecision(h);
  h.setBeforePage(async request => {
    if (request.op === "pdf_chunk" && request.index === 1) await h.arrive(tabID, `https://${host}/elsewhere`, { transitionType: "typed" });
  });
  await h.answer(first, { kind: "save_pdf" });
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  expect(gates(h).map(frame => frame.payload)).toEqual([{ ...epoch, gate: "authority_lost" }]);
  expect(h.pageCalls.filter(call => call.op === "pdf_chunk").map(call => call.index)).toEqual([0, 1]);
  expect(h.downloads.started).toHaveLength(0);
  expect(h.offscreen.open).toBe(false);
  expect(h.offscreen.blobs.size).toBe(0);
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
});

// --- live run 2026-12-11: open follows, one child tab, no progress ----------

const media = "https://media.publisher.example/media/doc/abc?sig=SIGNED";
/** A document page whose "Download PDF" control is an ordinary anchor that
 * opens the file's address on a media host in a new tab: no download
 * attribute declares a file. */
const docview = `<title>Document</title><main><h1>Document</h1>
<a title="Download PDF" target="_blank" href="${media}"><span></span></a></main>`;

// --- an explicit PDF download anchor -------------------------------------------

const cdn = "https://cdn.files.example/m/7f3a9c?sig=SIGNED&exp=9";
/** A document page whose file control is an explicit PDF download anchor on
 * another https host (role=button, target=_blank, an opaque address with a
 * signed query), beside a viewer link that only says PDF. */
const declaredPage = `<title>Document</title><main><h1>Document</h1>
<a role="button" title="Download PDF" download="Document.pdf" target="_blank" href="${cdn}#page=2"><span></span></a>
<a href="/docview/1/fulltextPDF">PDF</a></main>`;
const fileDownload = { url: cdn, filename: jobDownloadFilename(jobID), conflictAction: "uniquify" as const, saveAs: false as const };

for (const kind of ["click", "open", "save_pdf"] as const)
  test(`${kind} on an explicit PDF download anchor is one browser download of its live address, owned by the id Chrome returns`, async () => {
    const fetched: string[] = [];
    const h = await harness({ html: declaredPage, fetch: async address => { fetched.push(address); return pdfResponse(pdfBody(4096)); } });
    const first = await firstDecision(h);
    const file = observationOf(first).controls.find(control => control.label === "Download PDF")!;
    expect(file).toEqual({ id: expect.any(String), role: "link", label: "Download PDF", disabled: false, pdf: true, href: "cdn.files.example/m/7f3a9c" });
    expect(observationOf(first).controls.find(control => control.label === "PDF")?.pdf).toBeUndefined();
    await h.answer(first, { kind, control: file.id });
    await until(() => h.downloads.started.length === 1);
    // The query goes to the browser; the fragment does not.
    expect(h.downloads.started).toEqual([fileDownload]);
    expect(track(h)?.ids).toEqual(new Set([901]));
    expect(track(h)?.agentSave).toEqual({ url: cdn, id: 901 });
    // No tab, no navigation, no page read of the file, no click.
    expect(h.tabs.created).toHaveLength(0);
    expect(h.tabs.navigations).toHaveLength(0);
    expect(fetched).toEqual([]);
    expect(h.offscreen.created).toBe(0);
    await h.downloads.onCreated.emit({ id: 901, url: cdn, state: "in_progress", byExtensionId: "papio-extension-id" });
    expect(h.job()?.generic_drive_epoch?.in_flight_download_id).toBe(901);
    h.downloads.items.set(901, { id: 901, url: cdn, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 4096, mime: "application/pdf", state: "complete" });
    const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
    const result = await h.settle();
    await completing;
    expect(result.payload["outcome"]).toBe("success");
    expect(h.of("download_complete")[0]?.payload["producer"]).toEqual({ effect_kind: "generic_drive", ...epoch });
    expect(h.downloads.started).toHaveLength(1);
    expect(gates(h)).toHaveLength(0);
    expect(JSON.stringify(h.frames)).not.toContain("SIGNED");
    expect(JSON.stringify(h.frames)).not.toContain("exp=");
  });

test("while an explicit PDF download starts, a download of the very same address and query, or of the same route, is never the job's; the job's own completes early and stays the job's", async () => {
  const h = await harness({ html: declaredPage });
  const first = await firstDecision(h);
  const steered = new Map<number, string>();
  const created = async (item: DownloadItemLike) => {
    await h.downloads.onCreated.emit(item);
    await h.downloads.onDeterminingFilename.emit(item, suggestion => steered.set(item.id, suggestion.filename));
  };
  h.downloads.afterCreate = async (id) => {
    const item = h.downloads.items.get(id)!;
    const startTime = new Date(h.now()).toISOString();
    // The person downloads the same file from the same page at the same
    // moment, and another extension the same route with another query.
    const twin: DownloadItemLike = { id: 950, tabId: tabID, url: cdn, referrer: url, startTime, filename: "Document.pdf", state: "in_progress" };
    const route: DownloadItemLike = { id: 951, url: "https://cdn.files.example/m/7f3a9c?sig=OTHER", referrer: "https://cdn.files.example/", startTime,
      filename: "Document.pdf", byExtensionId: "other-extension", state: "in_progress" };
    await created(twin);
    await created(route);
    await created(item);
    for (const other of [twin, route]) {
      h.downloads.items.set(other.id, { ...other, filename: "/Users/someone/Downloads/Document.pdf", fileSize: 4096, mime: "application/pdf", state: "complete" });
      void h.downloads.onChanged.emit({ id: other.id, state: { current: "complete" } });
    }
    h.downloads.items.set(id, { ...item, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 4096, mime: "application/pdf", state: "complete" });
    // Chrome does not wait for the handlers before download() resolves.
    void h.downloads.onChanged.emit({ id, state: { current: "complete" } });
    await flush();
  };
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started).toEqual([fileDownload]);
  expect((await h.settle()).payload["outcome"]).toBe("success");
  // Nothing was steered: the job's own file keeps the name papio asked for.
  expect(steered).toEqual(new Map());
  expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual([901]);
  expect(h.of("download_started").map(frame => frame.payload["download_id"])).toEqual([901]);
  expect(JSON.stringify(h.frames)).not.toContain("someone");
});

test("an explicit PDF download starts only from the revision the action named, while the attempt still holds the job", async () => {
  const h = await harness({ html: declaredPage });
  const first = await firstDecision(h);
  const fresh = "https://cdn.files.example/m/7f3a9c?sig=FRESH";
  let swapped = false;
  // The page swaps in a new signed address after the action read the old one.
  h.setBeforePage(request => {
    if (request.op === "observe" && h.pageCalls.at(-2)?.op === "link" && !swapped) {
      swapped = true;
      h.win.document.querySelector("a[download]")!.setAttribute("href", fresh);
    }
  });
  const old = controlID(first, "Download PDF");
  await h.answer(first, { kind: "open", control: old });
  const second = await h.decision(2);
  expect(history(second)).toEqual([`open ${old} -> the page changed before the action`]);
  expect(h.downloads.started).toHaveLength(0);
  // A fresh observation binds the fresh address, which then downloads.
  await h.answer(second, { kind: "open", control: controlID(second, "Download PDF") });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started).toEqual([{ ...fileDownload, url: fresh }]);
  expect(track(h)?.ids).toEqual(new Set([901]));

  cleanup();
  const cancelled = await harness({ html: declaredPage });
  const start = await firstDecision(cancelled);
  // The job is cancelled while the worker re-reads the page.
  cancelled.setBeforePage(async request => {
    if (request.op === "observe" && cancelled.pageCalls.at(-2)?.op === "click") await cancelled.inbound("cancel", {});
  });
  await cancelled.answer(start, { kind: "click", control: controlID(start, "Download PDF") });
  await until(() => cancelled.pageCalls.filter(call => call.op === "observe").length >= 2);
  await flush();
  expect(cancelled.downloads.started).toHaveLength(0);
});

test("an explicit PDF download anchor whose page changed, whose host papio may not read, or whose download Chrome refuses starts nothing and is a history line", async () => {
  const h = await harness({ html: declaredPage });
  const first = await firstDecision(h);
  const file = controlID(first, "Download PDF");
  h.setBeforePage(request => {
    if (request.op === "click") h.win.document.querySelector("main")!.insertAdjacentHTML("beforeend", "<button>Changed</button>");
  });
  await h.answer(first, { kind: "click", control: file });
  const second = await h.decision(2);
  expect(history(second)).toEqual([
    `click ${file} -> the page changed before the action`,
    "page changed: +1 control",
  ]);
  expect(h.downloads.started).toHaveLength(0);
  expect(h.tabs.created).toHaveLength(0);
  h.setBeforePage(() => {});
  h.downloads.failDownload = true;
  const again = controlID(second, "Download PDF");
  await h.answer(second, { kind: "open", control: again });
  const third = await h.decision(3);
  expect(history(third)).toEqual([...history(second), `open ${again} -> the download did not start`]);
  expect(h.downloads.started).toEqual([fileDownload]);
  expect(track(h)?.ids.size ?? 0).toBe(0);
  expect(track(h)?.agentSave).toBeUndefined();
  await end(h, third);

  cleanup();
  const denied = await harness({ html: declaredPage, denied: ["cdn.files.example"] });
  const start = await firstDecision(denied);
  const id = controlID(start, "Download PDF");
  await denied.answer(start, { kind: "save_pdf", control: id });
  expect(history(await denied.decision(2))).toEqual(["save_pdf -> no access to cdn.files.example"]);
  expect(denied.downloads.started).toHaveLength(0);
  expect(denied.tabs.created).toHaveLength(0);
});

test("open on a new-tab link to a PDF: the next observation is the child's PDF, and save_pdf there makes the job's one download", async () => {
  const fetched: string[] = [];
  const h = await harness({ html: docview, sites: { [media]: '<embed type="application/pdf" src="about:blank">' },
    fetch: async address => { fetched.push(address); return pdfResponse(pdfBody(4096)); } });
  // The child shows the file in Chrome's PDF viewer.
  h.setBeforePage((_request, tab) => {
    if (tab !== tabID) Object.defineProperty(h.pages.get(tab)!.document, "contentType", { value: "application/pdf", configurable: true });
  });
  const first = await firstDecision(h);
  const link = observationOf(first).controls.find(control => control.label === "Download PDF")!;
  expect(link).toMatchObject({ role: "link", pdf: true, new_tab: true, href: "media.publisher.example/media/doc/abc" });
  await h.answer(first, { kind: "open", control: link.id });
  const second = await h.decision(2);
  const child = h.tabs.list().find(tab => tab.url === media)!.id!;
  expect(history(second)).toEqual([`open ${link.id} -> opened media.publisher.example/media/doc/abc in a new tab; now viewing it`]);
  expect(observationOf(second).page).toMatchObject({ host: "media.publisher.example", path: "/media/doc/abc", content_type: "application/pdf" });
  expect(h.pageCalls.at(-1)?.tab).toBe(child);
  await h.answer(second, { kind: "save_pdf" });
  await until(() => h.downloads.started.length === 1);
  // The child read its own address, with its own credentials.
  expect(fetched).toEqual([media]);
  expect(h.pageCalls.filter(call => call.op === "pdf_begin").map(call => call.tab)).toEqual([child]);
  expect(track(h)?.ids).toEqual(new Set([901]));
  expect(h.tabs.created).toHaveLength(1);
  expect(JSON.stringify(h.frames)).not.toContain("SIGNED");
});

test("a pending child save frees the drive for a queued paper even if the exact search hangs, then delivers once", async () => {
  const h = await harness({ workWindow: true, html: docview, sites: { [media]: '<embed type="application/pdf" src="about:blank">' },
    fetch: async () => pdfResponse(pdfBody(4096)) });
  h.setBeforePage((_request, tab) => {
    if (tab !== tabID) Object.defineProperty(h.pages.get(tab)!.document, "contentType", { value: "application/pdf", configurable: true });
  });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "open", control: controlID(first, "Download PDF") });
  const second = await h.decision(2);
  const child = h.tabs.list().find(tab => tab.url === media)!.id!;
  const peer = "job_receipt_peer", peerURL = "https://queued.example/article";
  await h.inbound("job_offer", { openurl: peerURL, provider_hosts: ["queued.example"], access_mode: "delegated",
    expires_at: "2030-01-01T00:00:00Z", requires_auth: false }, true, peer);
  await until(() => h.backend.store.activeJobs.some(job => job.job_id === peer));
  expect(h.backend.store.activeJobs.find(job => job.job_id === peer)?.tab_id).toBe(-1);
  await h.answer(second, { kind: "save_pdf" });
  await h.paused();
  const search = h.downloads.search.bind(h.downloads);
  const stalled = Promise.withResolvers<DownloadItemLike[]>();
  h.downloads.search = query => query.id === 901 ? stalled.promise : search(query);
  await h.tick();
  h.advance(4_000);
  await h.tick();
  await h.loopEnded();
  await until(() => h.drives().has(peer));
  expect(h.tabs.created.map(tab => tab.url)).toEqual([media, peerURL]);
  expect(h.drives().has(jobID)).toBe(false);
  expect(h.tabs.snapshot(child)?.url).toBe(media);
  expect(h.offscreen.open).toBe(true);
  expect(h.job()).toMatchObject({ download_initiated: true, parked_with_tab: true, generic_drive_epoch: { ...epoch, in_flight_download_id: 901 } });
  expect(track(h)?.ids).toEqual(new Set([901]));
  await h.classify();
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
  expect(h.of("agent_decide_request_v2")).toHaveLength(2);
  expect(h.downloads.started).toHaveLength(1);
  expect(gates(h)).toHaveLength(0);

  h.downloads.search = search;
  h.downloads.items.set(901, { ...h.downloads.items.get(901)!, state: "complete", fileSize: 4096, mime: "application/pdf" });
  const completed = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  expect((await h.settle()).payload).toMatchObject({ ...epoch, outcome: "success" });
  await completed;
  stalled.resolve([{ id: 901, state: "interrupted" }]);
  await flush();
  expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual([901]);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  expect(h.downloads.removedFiles).toEqual([]);
  expect(h.drives().has(peer)).toBe(true);
  expect(h.offscreen.open).toBe(false);
});

for (const lostAt of ["search", "reply", "delivery", "interruption"] as const)
  test(`a port loss during detached ${lostAt} keeps only the exact receipt for the new holder`, async () => {
    const h = await harness({ html: declaredPage });
    const first = await firstDecision(h);
    await h.answer(first, { kind: "open", control: controlID(first, "Download PDF") });
    await h.tick();
    h.advance(4_000);
    await h.tick();
    await h.loopEnded();
    released(h);

    const search = h.downloads.search.bind(h.downloads);
    const stale = Promise.withResolvers<DownloadItemLike[]>();
    if (lostAt === "search") h.downloads.search = query => query.id === 901 ? stale.promise : search(query);
    const hostRead = Promise.withResolvers<void>();
    let reading = false;
    if (lostAt === "delivery") {
      const get = h.tabs.get.bind(h.tabs);
      h.tabs.get = async id => {
        if (id === tabID && h.job()?.generic_terminal && !reading) {
          reading = true;
          await hostRead.promise;
        }
        return get(id);
      };
    }
    h.downloads.items.set(901, { ...h.downloads.items.get(901)!, fileSize: 4096, mime: "application/pdf",
      state: lostAt === "interruption" ? "interrupted" : "complete" });
    await h.expire(5_000);
    if (lostAt === "delivery") {
      await h.settle();
      await until(() => reading);
    } else if (lostAt !== "search") await h.request("provider_drive_epoch_result_request");
    expect(h.downloads.erased).toEqual([]);

    // The harness keeps one emitter. A distinct port excludes its old listener.
    const port = Reflect.get(h.bridge, "port");
    Reflect.get(h.bridge, "deps").connectNative = () => ({ ...port });
    const daemon_version = h.backend.store.daemonVersion;
    await port.onDisconnect.emit();
    const after = h.frames.length;
    await h.tick();
    h.downloads.search = search;
    await h.inbound("hello_ack", { daemon_version, role: "pending", features: v2Features }, false);
    expect(h.frames.slice(after).some(frame => frame.type === "provider_drive_epoch_result_request")).toBe(false);
    expect(h.of("download_complete")).toHaveLength(0);
    await h.inbound("hello_ack", { daemon_version, role: "holder", browser_holder_generation: 2, features: v2Features }, false);
    stale.resolve([{ id: 901, state: "interrupted" }]);
    hostRead.resolve();
    if (lostAt !== "delivery") {
      const result = await h.request("provider_drive_epoch_result_request", after);
      expect(result.payload).toMatchObject({ ...epoch, outcome: lostAt === "interruption" ? "cancelled" : "success" });
      await h.reply(result, "provider_drive_epoch_result", { ...epoch, outcome: lostAt === "reply" ? "duplicate" : "applied" });
    }
    await until(() => !track(h));
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(lostAt === "search" || lostAt === "delivery" ? 1 : 2);
    expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual(lostAt === "interruption" ? [] : [901]);
    expect(h.downloads.erased).toEqual(lostAt === "interruption" ? [901] : []);
    expect(h.of("provider_drive_epoch_start_request")).toHaveLength(1);
    expect(h.downloads.started).toEqual([fileDownload]);
    released(h);
  });

for (const ending of ["complete", "interrupted", "html", "superseded"] as const)
  test(`a detached download (${ending}) reconciles only its own epoch and never restarts an action`, async () => {
    const h = await harness({ html: declaredPage });
    const first = await firstDecision(h);
    await h.answer(first, { kind: "open", control: controlID(first, "Download PDF") });
    await h.tick();
    h.advance(4_000);
    await h.tick();
    await h.loopEnded();
    released(h);
    expect(h.job()?.generic_drive_epoch?.in_flight_download_id).toBe(901);
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
    expect(h.of("download_complete")).toHaveLength(0);
    if (ending === "superseded") {
      await h.update(store => ({ ...store, activeJobs: store.activeJobs.map(job => ({ ...job,
        generic_drive_epoch: { ...epoch, ordinal: 1, attempt_count: 0 }, download_initiated: false })) }));
    }
    h.downloads.items.set(901, { ...h.downloads.items.get(901)!, state: ending === "interrupted" ? "interrupted" : "complete",
      fileSize: 4096, mime: ending === "html" ? "text/html" : "application/pdf" });
    // There was no state delta. The next exact read must suffice.
    await h.expire(5_000);
    if (ending === "superseded") {
      await h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
      expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
      expect(h.job()?.generic_drive_epoch?.ordinal).toBe(1);
    } else {
      const result = await h.settle();
      expect(result.payload).toMatchObject({ ...epoch,
        outcome: ending === "interrupted" ? "cancelled" : ending === "html" ? "html" : "success" });
    }
    expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual(ending === "complete" ? [901] : []);
    expect(h.of("agent_decide_request_v2")).toHaveLength(1);
    expect(h.of("provider_drive_epoch_start_request")).toHaveLength(1);
    expect(h.downloads.started).toEqual([fileDownload]);
    expect(gates(h)).toHaveLength(0);
  });

test("open repeated on the same new-tab link with no change ends the attempt at the third repeat; the one child tab is reused, then closed", async () => {
  // The address answers with the same document page again, as a media link
  // without its session does.
  const h = await harness({ workWindow: true, autoNavigate: false, providerHosts: [host], html: docview, sites: { [media]: docview } });
  const first = await firstDecision(h);
  const opened = controlID(first, "Download PDF");
  await h.answer(first, { kind: "open", control: opened });
  let frame = await h.decision(2);
  const child = h.tabs.list().find(tab => tab.url === media)!.id!;
  const lines = [`open ${opened} -> opened media.publisher.example/media/doc/abc in a new tab; now viewing it`];
  expect(history(frame)).toEqual(lines);
  for (let repeat = 1; repeat <= 3; repeat++) {
    const id = controlID(frame, "Download PDF");
    await h.answer(frame, { kind: "open", control: id });
    // From the child the address loads in the child: no second tab.
    await until(() => h.tabs.navigations.length === repeat);
    expect(h.tabs.navigations[repeat - 1]).toEqual({ tabID: child, url: media });
    await h.arrive(child, media);
    await h.tick();
    if (repeat === 3) break;
    frame = await h.decision(repeat + 2);
    lines.push(`open ${id} -> no page change${repeat === 2 ? ". No progress twice. Another unchanged repeat ends this attempt. Choose a different route." : ""}`);
    expect(history(frame)).toEqual(lines);
  }
  // The third open that left the page as it was ends the attempt; the model
  // is not asked again.
  const result = await h.settle();
  expect(result.payload["outcome"]).toBe("unknown");
  expect(gates(h).map(gate => gate.payload["gate"])).toEqual(["budget_exhausted"]);
  expect(h.of("agent_decide_request_v2")).toHaveLength(4);
  await until(() => h.of("provider_outcome").length === 1);
  expect(String(h.of("provider_outcome")[0]!.payload["detail"])).toContain("the same action on the same control changed nothing three times");
  // One child tab in all, closed with the attempt; the job keeps its own tab.
  expect(h.tabs.created).toHaveLength(1);
  await until(() => h.tabs.removed.includes(child));
  expect(h.tabs.list().map(tab => tab.id)).toEqual([tabID]);
});

test("history says what the last action did: the page loaded again is no page change, new content at the same address is a page change", async () => {
  const page = `<title>Document</title><main><h1>Document</h1><a href="${url}">PDF</a><p id="status">Preparing</p></main>`;
  const h = await harness({ autoNavigate: false, html: page, sites: { [url]: page } });
  const first = await firstDecision(h);
  const same = controlID(first, "PDF");
  await h.answer(first, { kind: "open", control: same });
  await until(() => h.tabs.navigations.length === 1);
  await h.arrive(tabID, url);
  await h.tick();
  const second = await h.decision(2);
  // A new document that shows the same page is not "page changed".
  expect(observationOf(second).revision).not.toBe(observationOf(first).revision);
  expect(history(second)).toEqual([`open ${same} -> no page change`]);
  await h.answer(second, { kind: "wait" });
  await h.tick();
  await h.paused();
  h.pages.get(tabID)!.document.getElementById("status")!.textContent = "Your file is ready";
  await h.tick();
  const third = await h.decision(3);
  expect(history(third)).toEqual([`open ${same} -> no page change`, "wait -> page changed"]);
  await end(h, third);
});
