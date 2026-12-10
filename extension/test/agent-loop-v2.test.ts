// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Agent actions v2 loop core (dev/plans/agent-actions-v2/spec.md, sections 1,
// 3, 5 and 6): admission, the decision round trip, single-document actions,
// history lines, gate notices and their follow-ups. Every outbound frame goes
// through the real protocol validator, and every observation comes from the
// real agentPage running on a happy-dom document.
import { afterEach, expect, test } from "bun:test";
import { Window } from "happy-dom";
import { Bridge, MIN_DAEMON_VERSION, executePlannedPageEffect, type BridgeDeps } from "../src/background";
import { agentDOM, agentPageReadiness } from "../src/agent-dom";
import { agentPage, type AgentPageRequest } from "../src/agent-page";
import { NATIVE_CLICK_ADOPTION_FEATURE } from "../src/native-download";
import { MAX_BROWSER_MESSAGE_BYTES, parseBrowserMessage, type AgentActionV2, type AgentObservationV2, type BrowserMessage } from "../src/protocol";
import { planExecution, planGeneric, type GenericCandidate } from "../src/plan";
import type { AdapterSpec } from "../src/adapters/types";
import { emptyStore, type ActiveJob, type StoreShape } from "../src/state";
import { FakeDownloads } from "./fake-downloads";
import { ChromeTabsFake, FakeEmitter, FakeWebNavigation } from "./fake-tabs";

const jobID = "job_agent_v2";
const tabID = 77;
const host = "unregistered.example";
const url = `https://${host}/article/one?session=QSECRET#frag`;
const doi = "10.1234/article";
const epoch = { drive_attempt_id: "agent-attempt-1", ordinal: 0, strategy: "generic" as const, revision: "1" };
const localEpoch = { ...epoch, attempt_count: 0 };
const v1Features = ["agent_fallback_v1", "provider_drive_epoch_v1", "effect_permit_v1"];
const v2Features = [...v1Features, "agent_actions_v2"];
const typed = "PRIVATE-INSTITUTION-VALUE";
// No DOI anywhere on the page: no meta tag, no DOI text, no DOI in the URL.
// The two selects break the wire's role rules as agentPage reports them: the
// worker leaves out a select with no option and drops options elsewhere.
const articleHTML = `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p>
<button type="button">Download PDF</button><a href="/article/one/pdf">PDF</a>
<select aria-label="Empty"></select><select role="combobox" aria-label="Sort"><option>Newest</option></select></main>`;
const adapter: AdapterSpec = { id: "test-adapter", version: "1", hosts: [host], classify: [] };

const saved = new Map<string, PropertyDescriptor | undefined>();
const restores: (() => void)[] = [];
afterEach(() => {
  for (const [key, descriptor] of saved) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor); else Reflect.deleteProperty(globalThis, key);
  }
  saved.clear();
  for (const restore of restores.splice(0)) restore();
});
function setGlobal(key: string, value: unknown) {
  if (!saved.has(key)) saved.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  Object.defineProperty(globalThis, key, { value, writable: true, configurable: true });
}
async function flush() { for (let i = 0; i < 100; i++) await Promise.resolve(); }
async function until(predicate: () => boolean) {
  for (let i = 0; i < 200; i++) {
    if (predicate()) return;
    await new Promise(resolve => setTimeout(resolve, 1));
  }
  expect(predicate()).toBe(true);
}
const observationOf = (frame: BrowserMessage) => frame.payload["observation"] as AgentObservationV2;
const controlID = (frame: BrowserMessage, label: string) => observationOf(frame).controls.find(control => control.label === label)!.id;

async function harness(options: {
  features?: string[]; firefox?: boolean; html?: string; adapters?: AdapterSpec[]; title?: string; providerHosts?: string[];
  plan?: () => unknown; effect?: unknown; genericCandidates?: GenericCandidate[]; seed?: StoreShape;
} = {}) {
  const win = new Window({ url, settings: { enableJavaScriptEvaluation: false, disableCSSFileLoading: true, disableJavaScriptFileLoading: true, disableIframePageLoading: true } });
  win.document.write(options.html ?? articleHTML);
  setGlobal("document", win.document);
  setGlobal("papioAgentPage", undefined);
  // The v1 page function reads these globals.
  setGlobal("location", win.location);
  setGlobal("getComputedStyle", win.getComputedStyle.bind(win));
  setGlobal("HTMLElement", win.HTMLElement);
  setGlobal("papioArticleAgent", undefined);
  // happy-dom has no layout: every element gets a box. The prototype is
  // shared by every happy-dom window in this process, so restore it.
  const proto = win.Element.prototype as unknown as Record<string, unknown>;
  const rects = Object.getOwnPropertyDescriptor(proto, "getClientRects");
  proto["getClientRects"] = () => [{ width: 10, height: 10 }];
  restores.push(() => { if (rects) Object.defineProperty(proto, "getClientRects", rects); else delete proto["getClientRects"]; });
  const timers: { fn: () => void; ms: number }[] = [];
  let now = 1_700_000_000_000, seq = 1;
  const frames: BrowserMessage[] = [];
  const port = {
    onMessage: new FakeEmitter<[unknown]>(), onDisconnect: new FakeEmitter<[]>(),
    disconnect() {}, postMessage(message: unknown) { frames.push(parseBrowserMessage(message)); },
  };
  const tabs = new ChromeTabsFake();
  tabs.seed({ id: tabID, url, status: "complete" });
  const downloads = new FakeDownloads();
  if (options.firefox) Reflect.deleteProperty(downloads, "onDeterminingFilename");
  const backend = { store: emptyStore(), load: async () => backend.store, save: async (store: StoreShape) => { backend.store = store; } };
  const pageCalls: AgentPageRequest[] = [];
  let v1Calls = 0, effects = 0;
  let beforePage: ((request: AgentPageRequest) => Promise<void> | void) | undefined;
  const deps: BridgeDeps = {
    webNavigation: new FakeWebNavigation(),
    firefox: options.firefox ?? false,
    connectNative: () => port, manifestVersion: "0.1.0", randomUUID: () => crypto.randomUUID(), now: () => now,
    setTimeout: (fn, ms) => timers.push({ fn, ms }), backend, tabs, downloads,
    adapterSpecs: options.adapters ?? [],
    scripting: { executeScript: async injection => {
      if (injection.func === agentPage) {
        const request = injection.args![0] as AgentPageRequest;
        pageCalls.push(structuredClone(request));
        await beforePage?.(request);
        return [{ result: await agentPage(request) }];
      }
      if (injection.func === agentDOM) { v1Calls++; return [{ result: await agentDOM(injection.args![0] as never) }]; }
      if (injection.func === planGeneric) return [{ result: { evidence: [], candidates: options.genericCandidates ?? [] } }];
      if (injection.func === planExecution) {
        if (options.plan) return [{ result: options.plan() }];
        const [, spec, expected, policy] = injection.args as Parameters<typeof planExecution>;
        return [{ result: planExecution(win.document as unknown as Document, spec, expected, policy) }];
      }
      if (injection.func === executePlannedPageEffect) { effects++; return [{ result: options.effect }]; }
      if (injection.func === agentPageReadiness) return [];
      return [];
    } },
    permissions: { contains: async () => true },
    settings: { getTermsConsent: async () => undefined, setTermsConsent: async () => {}, getHandoffSurface: async () => "in-window", getInPageToast: async () => false },
    action: { setBadgeText: async () => {}, setBadgeBackgroundColor: async () => {} },
    alarms: { create: () => {}, onAlarm: new FakeEmitter<[{ name: string }]>() },
  };
  const bridge = new Bridge(deps);
  const inbound = async (type: BrowserMessage["type"], payload: Record<string, unknown>, scoped = true) => port.onMessage.emit({
    protocol: "papio-browser/1", type, msg_id: `agent-v2-test-${seq}`, seq: seq++, ...(scoped ? { job_id: jobID } : {}), payload,
  });
  backend.store = options.seed ?? emptyStore();
  await bridge.start();
  await inbound("hello_ack", { daemon_version: MIN_DAEMON_VERSION, role: "holder", browser_holder_generation: 1, features: options.features ?? v2Features }, false);
  const update = (reducer: (store: StoreShape) => StoreShape): Promise<void> => Reflect.get(bridge, "update").call(bridge, reducer);
  const job: ActiveJob = { job_id: jobID, tab_id: tabID, offered_at: now - 20_000, expires_at: now + 3600_000,
    status: "accepted", provider_hosts: options.providerHosts ?? [], access_mode: "delegated",
    expected: { doi, title: options.title ?? "Example article" }, generic_drive_epoch: localEpoch,
    unknown_count: 1, last_unknown_ms: now - 10_000 };
  await update(store => ({ ...store, ...(options.seed ?? {}), activeJobs: options.seed?.activeJobs ?? [job] }));
  Reflect.get(bridge, "handoffDrives").set(jobID, { tabID, token: {} });
  const of = (type: BrowserMessage["type"]) => frames.filter(frame => frame.type === type);
  const reply = (request: BrowserMessage, type: BrowserMessage["type"], payload: Record<string, unknown>) =>
    inbound(type, { request_id: request.payload["request_id"], ...payload });
  const request = async (type: BrowserMessage["type"], after = 0) => {
    await until(() => frames.slice(after).some(frame => frame.type === type));
    return frames.slice(after).find(frame => frame.type === type)!;
  };
  const decision = async (n: number) => {
    await until(() => of("agent_decide_request_v2").length >= n);
    return of("agent_decide_request_v2")[n - 1]!;
  };
  const answer = (frame: BrowserMessage, action: AgentActionV2, revision = observationOf(frame).revision) =>
    reply(frame, "agent_decide_result_v2", { observation_revision: revision, outcome: "decision", action });
  return {
    bridge, backend, frames, win, tabs, downloads, timers, pageCalls, update, inbound, reply, request, decision, answer, of,
    classify: () => Reflect.get(bridge, "maybeClassify").call(bridge, jobID, host) as Promise<void>,
    started: async (after = 0) => {
      const frame = await request("provider_drive_epoch_start_request", after);
      await reply(frame, "provider_drive_epoch_start_result", { ...epoch, outcome: "started" });
    },
    settle: async () => {
      const frame = await request("provider_drive_epoch_result_request");
      await reply(frame, "provider_drive_epoch_result", { ...epoch, outcome: "applied" });
      await flush();
      return frame;
    },
    tick: async () => {
      await until(() => timers.some(timer => timer.ms === 1000));
      const index = timers.findIndex(timer => timer.ms === 1000);
      now += 1000; timers.splice(index, 1)[0]!.fn(); await flush();
    },
    job: () => backend.store.activeJobs.find(entry => entry.job_id === jobID),
    drives: () => Reflect.get(bridge, "handoffDrives") as Map<string, unknown>,
    counts: () => ({ v1Calls, effects }),
    setBeforePage: (fn: (request: AgentPageRequest) => Promise<void> | void) => { beforePage = fn; },
  };
}
type Harness = Awaited<ReturnType<typeof harness>>;

/** Start a no-adapter attempt and return its first decision request. */
async function firstDecision(h: Harness) {
  await h.classify();
  await h.started();
  return h.decision(1);
}
const gates = (h: Harness) => h.of("agent_gate_v2");

test("hello advertises agent_actions_v2 only where filename steering exists", async () => {
  const chrome = await harness();
  expect(chrome.frames[0]?.payload["features"]).toContain("agent_actions_v2");
  const firefox = await harness({ firefox: true });
  expect(firefox.frames[0]?.payload["features"]).not.toContain("agent_actions_v2");
});

test("a page with no DOI anywhere gets a v2 decision, its click is dispatched, and the PDF is adopted", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  const observation = observationOf(first);
  expect(observation).toMatchObject({ doi, title: "Example article", history: [], text_sources: ["institution", "doi", "title"] });
  expect(observation.page).toMatchObject({ host, path: "/article/one", http_status: 0 });
  expect(observation.controls.find(control => control.label === "Sort")).toMatchObject({ role: "combobox" });
  expect(observation.controls.find(control => control.label === "Sort")?.options).toBeUndefined();
  expect(observation.controls.some(control => control.label === "Empty")).toBe(false);
  expect(JSON.stringify(h.frames)).not.toContain("QSECRET");
  expect(h.of("agent_decide_request_v1")).toHaveLength(0);
  expect(h.counts().v1Calls).toBe(0);
  h.setBeforePage(async request => {
    if (request.op !== "click") return;
    // The producer is armed before the page function runs.
    expect(Reflect.get(h.bridge, "downloads").get(jobID).generic.epoch).toEqual(localEpoch);
    await h.downloads.onCreated.emit({ id: 901, tabId: tabID, url: `https://${host}/file`, state: "in_progress" });
  });
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  await until(() => h.pageCalls.some(call => call.op === "click"));
  h.downloads.items.set(901, { id: 901, tabId: tabID, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 123, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  const result = await h.settle();
  await completing;
  expect(result.payload["outcome"]).toBe("success");
  expect(h.of("download_complete")[0]?.payload["producer"]).toEqual({ effect_kind: "generic_drive", ...epoch });
  await h.tick();
  expect(gates(h)).toHaveLength(0);
  expect(h.of("provider_outcome")).toHaveLength(0);
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
});

test("type then click: the typed text reaches the page, history names only its source, and no frame carries it", async () => {
  const h = await harness({ html: `<title>Find your institution</title><main><h1>Find your institution</h1>
<input aria-label="Institution name"><button type="button">Continue</button></main>` });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "type", control: controlID(first, "Institution name"), text: typed });
  await h.tick();
  const second = await h.decision(2);
  expect(h.pageCalls.find(call => call.op === "type")).toMatchObject({ op: "type", text: typed });
  const typeLine = `type ${controlID(first, "Institution name")} institution -> page changed`;
  expect(observationOf(second).history).toEqual([typeLine]);
  await h.answer(second, { kind: "click", control: controlID(second, "Continue") });
  await h.tick();
  const third = await h.decision(3);
  expect(observationOf(third).history).toEqual([typeLine, `click ${controlID(second, "Continue")} -> nothing changed`]);
  await h.answer(third, { kind: "blocked", blocker: "other" });
  await h.settle();
  expect(JSON.stringify(h.frames)).not.toContain(typed);
});

test("a covered control is not clicked and the history line names the one covering control", async () => {
  const h = await harness({ html: `<main><h1>Example</h1><button type="button">Download PDF</button></main>
<div id="banner" role="dialog" aria-label="Cookie consent"><p>We use cookies.</p><button type="button">Reject all</button></div>` });
  h.win.document.elementFromPoint = (() => h.win.document.querySelector("#banner button")) as never;
  const first = await firstDecision(h);
  let clicks = 0;
  h.win.document.querySelector("main button")!.addEventListener("click", () => { clicks++; });
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  const second = await h.decision(2);
  expect(observationOf(second).history).toEqual([`click ${controlID(first, "Download PDF")} -> covered by button "Reject all"`]);
  expect(clicks).toBe(0);
  await h.answer(second, { kind: "blocked", blocker: "other" });
  await h.settle();
});

for (const ending of ["html", "interrupted"] as const)
  test(`a download that ${ending === "html" ? "is not a PDF" : "is interrupted"} becomes a history line and the model decides again in the same attempt`, async () => {
    const h = await harness();
    const first = await firstDecision(h);
    h.setBeforePage(async request => {
      if (request.op === "click") await h.downloads.onCreated.emit({ id: 901, tabId: tabID, url: `https://${host}/file`, state: "in_progress" });
    });
    await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
    await until(() => h.pageCalls.some(call => call.op === "click"));
    if (ending === "html") {
      h.downloads.items.set(901, { id: 901, tabId: tabID, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 12, mime: "text/html", state: "complete" });
      await h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
    } else {
      await h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" } });
    }
    await h.tick();
    const second = await h.decision(2);
    expect(observationOf(second).history).toEqual([`click ${controlID(first, "Download PDF")} -> download started`,
      ending === "html" ? "download -> not a PDF (text/html)" : "download -> interrupted"]);
    expect(h.downloads.removedFiles).toEqual([901]);
    expect(h.job()?.generic_drive_epoch?.in_flight_download_id).toBeUndefined();
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
    await h.answer(second, { kind: "blocked", blocker: "other" });
    expect((await h.settle()).payload["outcome"]).toBe("unknown");
    expect(h.of("provider_outcome").map(frame => frame.payload["outcome"])).toEqual(["ui_changed"]);
  });

for (const kind of ["open", "goto", "back", "save_pdf"] as const)
  test(`${kind} ends its step with a history line, asks again and leaves the job driveable`, async () => {
    const h = await harness();
    const first = await firstDecision(h);
    const action: AgentActionV2 = kind === "open" ? { kind, control: controlID(first, "PDF") }
      : kind === "goto" ? { kind, url: `https://${host}/article/one/pdf` } : { kind };
    await h.answer(first, action);
    const second = await h.decision(2);
    expect(observationOf(second).history).toEqual([`${kind} -> not available on this page`]);
    expect(gates(h)).toHaveLength(0);
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
    expect(h.drives().has(jobID)).toBe(true);
    expect(h.job()).toMatchObject({ status: "accepted" });
    expect(h.job()?.generic_terminal).toBeUndefined();
    expect(h.tabs.navigations).toHaveLength(0);
    expect(h.tabs.created).toHaveLength(0);
    expect(h.downloads.started).toHaveLength(0);
  });

test("a decision about an older observation revision is not dispatched", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") }, "f".repeat(64));
  const second = await h.decision(2);
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  await h.answer(second, { kind: "blocked", blocker: "other" });
  await h.settle();
});

test("a result for another request id is not dispatched", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  await h.inbound("agent_decide_result_v2", { request_id: "another-request", observation_revision: observationOf(first).revision,
    outcome: "decision", action: { kind: "click", control: controlID(first, "Download PDF") } });
  await flush();
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  await h.answer(first, { kind: "blocked", blocker: "other" });
  await h.settle();
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
});

for (const change of ["holder", "navigation"] as const)
  test(`a decision that arrives after the ${change === "holder" ? "holder changed" : "tab navigated by itself"} is not dispatched`, async () => {
    const h = await harness();
    const first = await firstDecision(h);
    if (change === "holder") Reflect.set(h.bridge, "lastKnownBrowserHolderGeneration", 2);
    else h.tabs.patch(tabID, { url: `https://${host}/somewhere/else` });
    await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
    const result = await h.settle();
    expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
    expect(result.payload["outcome"]).toBe("unknown");
    expect(gates(h).map(frame => frame.payload)).toEqual([{ ...epoch, gate: change === "holder" ? "authority_lost" : "page_binding_failed" }]);
  });

const keptTab = (h: Harness) => {
  expect(h.tabs.removed).toHaveLength(0);
  expect(h.drives().has(jobID)).toBe(false);
  expect(h.of("provider_outcome")).toHaveLength(0);
};
for (const [gate, html, followUp] of [
  ["credentials_required", `<main><h1>Sign in</h1><label>Password <input type="password"></label><button type="button">Sign in</button></main>`, "sign_in"],
  ["challenge_required", `<main><h1>Checking your browser</h1><div class="g-recaptcha" data-sitekey="key"></div><button type="button">Continue</button></main>`, "challenge"],
  ["consent_required", `<main><h1>Example</h1></main><div role="dialog"><p>Please accept the licence agreement.</p><button type="button">I agree</button></div>`, "park"],
  ["payment_required", `<main><h1>Buy this article</h1><input autocomplete="cc-number" aria-label="Card"><button type="button">Pay</button></main>`, "park"],
  ["human_action_required", `<main><h1>Example</h1></main><div role="dialog"><p>Use document delivery for this item.</p><button type="button">Continue</button></div>`, "park"],
] as const) test(`human gate ${gate}: one gate notice, a cancelled epoch, and the tab kept for the user`, async () => {
  const h = await harness({ html, providerHosts: [host] });
  await h.classify();
  await h.started();
  const result = await h.settle();
  expect(h.of("agent_decide_request_v2")).toHaveLength(0);
  expect(gates(h).map(frame => frame.payload)).toEqual([{ ...epoch, gate }]);
  expect(h.frames.indexOf(gates(h)[0]!)).toBeLessThan(h.frames.indexOf(result));
  expect(result.payload["outcome"]).toBe("cancelled");
  keptTab(h);
  expect(Reflect.get(h.job()!, "agent_fallback_attempt")).toBeUndefined();
  if (followUp === "sign_in") {
    expect(h.job()?.status).toBe("auth_pending");
    expect(h.of("auth_pending")).toHaveLength(1);
  } else if (followUp === "challenge") {
    expect(h.job()?.challenge_blocked).toBe(true);
    expect(h.of("error").map(frame => frame.payload["code"])).toEqual(["challenge_blocked"]);
  } else {
    expect(h.job()).toMatchObject({ status: "queued", engagement_required: true, parked_with_tab: true });
  }
});

for (const blocker of ["no_access", "sign_in", "challenge", "payment", "terms", "not_found", "other"] as const)
  test(`model blocker ${blocker}: one gate notice naming it and its decision, then its follow-up`, async () => {
    const h = await harness({ providerHosts: [host] });
    const first = await firstDecision(h);
    await h.answer(first, { kind: "blocked", blocker });
    // A result delivered twice is answered once.
    await h.answer(first, { kind: "blocked", blocker });
    const result = await h.settle();
    await flush();
    expect(gates(h).map(frame => frame.payload)).toEqual([{ ...epoch, gate: "model_blocked", blocker, request_id: first.payload["request_id"] }]);
    expect(h.frames.indexOf(gates(h)[0]!)).toBeLessThan(h.frames.indexOf(result));
    const outcomes = h.of("provider_outcome").map(frame => frame.payload["outcome"]);
    if (blocker === "no_access") {
      expect(result.payload["outcome"]).toBe("unknown");
      expect(outcomes).toEqual(["no_entitlement"]);
    } else if (blocker === "sign_in") {
      expect(result.payload["outcome"]).toBe("cancelled");
      keptTab(h);
      expect(h.job()?.status).toBe("auth_pending");
      expect(h.of("auth_pending")).toHaveLength(1);
    } else if (blocker === "challenge") {
      expect(result.payload["outcome"]).toBe("cancelled");
      keptTab(h);
      expect(h.job()?.challenge_blocked).toBe(true);
    } else {
      expect(result.payload["outcome"]).toBe("unknown");
      expect(outcomes).toEqual(["ui_changed"]);
    }
    expect(h.pageCalls.filter(call => call.op !== "observe")).toHaveLength(0);
  });

test("the encoded request stays under the frame cap for a maximum-size page and a full history", async () => {
  const wide = (n: number) => "\u{1D538}".repeat(n); // 4 UTF-8 bytes each
  const text = Array.from({ length: 130 }, (_, i) => `<p>${i} ${wide(300)}</p>`).join("");
  const options = Array.from({ length: 30 }, (_, i) => `<option>${i}${wide(100)}</option>`).join("");
  const controls = Array.from({ length: 40 }, (_, i) =>
    `<label>${i}${wide(300)}<select>${options}</select></label><a href="/x/${i}/${"p".repeat(400)}">${i}${wide(300)}</a>`).join("");
  const h = await harness({ html: `<title>${wide(400)}</title><main><button id="cover" type="button">${wide(300)}</button>${text}${controls}</main>`,
    title: wide(400) });
  // Every click is covered by a control with a long label: a full history of
  // the longest lines the executor writes.
  h.win.document.elementFromPoint = (() => h.win.document.getElementById("cover")) as never;
  let frame = await firstDecision(h);
  const target = observationOf(frame).controls.find(control => control.role === "link")!.id;
  for (let n = 2; n <= 14; n++) {
    await h.answer(frame, { kind: "click", control: target });
    frame = await h.decision(n);
  }
  const observation = observationOf(frame);
  expect(observation.history).toHaveLength(12);
  expect(observation.history.every(line => Array.from(line).length === 200)).toBe(true);
  const bytes = new TextEncoder().encode(JSON.stringify(frame)).byteLength;
  expect(bytes).toBeLessThanOrEqual(MAX_BROWSER_MESSAGE_BYTES);
  expect(bytes).toBeGreaterThan(MAX_BROWSER_MESSAGE_BYTES - 32 * 1024);
  expect(gates(h)).toHaveLength(0);
}, 60_000);

test("a worker restart in the middle of an attempt neither repeats an action nor keeps the drive slot", async () => {
  const first = await harness();
  const decision = await firstDecision(first);
  await first.answer(decision, { kind: "click", control: controlID(decision, "Download PDF") });
  await until(() => first.pageCalls.some(call => call.op === "click"));
  const seed = JSON.parse(JSON.stringify(first.backend.store)) as StoreShape;
  const second = await harness({ seed });
  await Reflect.get(second.bridge, "reconcileGenericDownloads").call(second.bridge);
  await second.classify();
  await flush();
  expect(second.pageCalls).toHaveLength(0);
  expect(second.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(second.of("agent_decide_request_v2")).toHaveLength(0);
  expect(gates(second).map(frame => frame.payload)).toEqual([{ ...epoch, gate: "authority_lost" }]);
  expect(second.of("provider_outcome").map(frame => frame.payload["outcome"])).toEqual(["ui_changed"]);
  expect(second.drives().has(jobID)).toBe(false);
  expect(Reflect.get(second.bridge, "effectGovernorOwner")).toBeUndefined();
  expect(Object.keys(second.backend.store.providerDrainLeases ?? {})).toHaveLength(0);
});

// Admission (spec 1.4).

test("admission: an adapter verdict of unknown starts the v2 loop", async () => {
  const h = await harness({ adapters: [adapter] });
  await firstDecision(h);
  expect(h.of("agent_decide_request_v1")).toHaveLength(0);
});

const plan = (kind: "article" | "login", method: "url" | null = "url") => ({
  adapter_id: adapter.id, adapter_version: adapter.version,
  verdict: { kind, adapter_id: adapter.id, adapter_version: adapter.version, evidence: [] },
  decisive_rule: "rule:test", target_ref: method === null ? null : { selector: "a", shadow_selector: null, fingerprint: "f" },
  method, url: null, required_consequence: method === null ? "none" : "download", access_mode: "delegated", terms_consent: null,
  expected_work: { kind: "doi", value: doi }, effect_graph: null, route_origin: null,
  revalidation: { target_cardinality: 1, max_selector_length: 100, max_wait_ms: 0 },
});
const downloadAdapter: AdapterSpec = { ...adapter, download: { selector: "a", requireKind: "article", method: "url" } };

const refusedPlan = () => ({ assisted: "declared work evidence is missing",
  verdict: { kind: "article", adapter_id: adapter.id, adapter_version: adapter.version, evidence: [] } });

test("admission: an adapter plan the planner refused starts the v2 loop once its render window has passed", async () => {
  const h = await harness({ adapters: [adapter], plan: refusedPlan });
  await firstDecision(h);
  expect(h.of("provider_outcome")).toHaveLength(0);
});

test("admission: an adapter plan refused inside its render window waits for the window", async () => {
  const h = await harness({ adapters: [adapter], plan: refusedPlan });
  await h.update(store => ({ ...store, activeJobs: store.activeJobs.map(entry => ({ ...entry, last_unknown_ms: 1_700_000_000_000 })) }));
  await h.classify();
  await flush();
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.of("provider_outcome")).toHaveLength(0);
});

test("an expected DOI that is not a normalized DOI skips v2 before any page action", async () => {
  const h = await harness();
  await h.update(store => ({ ...store, activeJobs: store.activeJobs.map(entry => ({ ...entry, expected: { doi: "PRIVATEINVALID" } })) }));
  await h.classify();
  await flush();
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.pageCalls).toHaveLength(0);
  expect(String(h.of("provider_outcome")[0]?.payload["detail"])).toContain("this attempt has no DOI");
  expect(JSON.stringify(h.frames)).not.toContain("PRIVATEINVALID");
});

test("a daemon that stops returning agent_actions_v2 mid-attempt ends the attempt without a notice it cannot parse", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  await h.inbound("hello_ack", { daemon_version: MIN_DAEMON_VERSION, role: "holder", browser_holder_generation: 1, features: v1Features }, false);
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  const result = await h.settle();
  expect(result.payload["outcome"]).toBe("unknown");
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  expect(gates(h)).toHaveLength(0);
  expect(h.of("agent_decide_request_v1")).toHaveLength(0);
});

test("admission: an adapter effect that refused starts the v2 loop", async () => {
  const h = await harness({ adapters: [downloadAdapter], plan: () => plan("article"), effect: { ok: false, why: "target missing" } });
  await h.classify();
  await h.started();
  await h.decision(1);
  expect(h.counts().effects).toBe(1);
  expect(h.downloads.started).toHaveLength(0);
});

test("admission: an adapter whose effect starts a download stays first and the agent does not start", async () => {
  const h = await harness({ adapters: [downloadAdapter], plan: () => plan("article"), effect: { ok: true, url: `https://${host}/file.pdf` } });
  await h.classify();
  await flush();
  expect(h.downloads.started.map(item => item.url)).toEqual([`https://${host}/file.pdf`]);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.pageCalls).toHaveLength(0);
});

test("admission: an adapter download that returned HTML hands the page to the v2 loop", async () => {
  const h = await harness({ adapters: [downloadAdapter], plan: () => plan("article"), effect: { ok: true, url: `https://${host}/file.pdf` } });
  await h.classify();
  await until(() => h.downloads.started.length === 1);
  h.downloads.items.set(901, { id: 901, tabId: tabID, url: `https://${host}/file.pdf`, filename: `/tmp/papio/${jobID}/file.pdf`, fileSize: 12, mime: "text/html", state: "complete" });
  await h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  await h.started();
  await h.decision(1);
  expect(h.job()).toMatchObject({ status: "accepted", download_initiated: false });
  expect(h.job()?.parked_with_tab).toBeUndefined();
});

test("admission: a login verdict is handled as today and the agent does not start", async () => {
  const h = await harness({ adapters: [adapter], plan: () => plan("login", null) });
  await h.classify();
  await flush();
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.pageCalls).toHaveLength(0);
});

const candidate: GenericCandidate = { strategy_id: "generic-citation-pdf/1", strategy_version: "1", url: `https://${host}/file.pdf` };

test("admission: a generic candidate whose download failed hands its started epoch to the v2 loop", async () => {
  const h = await harness({ genericCandidates: [candidate] });
  h.downloads.failDownload = true;
  const classifying = h.classify();
  await h.started();
  await classifying;
  await h.started(h.frames.indexOf(h.of("provider_drive_epoch_start_request")[0]!) + 1);
  const first = await h.decision(1);
  await h.answer(first, { kind: "blocked", blocker: "other" });
  const result = await h.settle();
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  expect(result.payload["detail"]).toContain("browser download initiation failed");
});

test("admission: a download that returned HTML hands the page to the v2 loop", async () => {
  const h = await harness({ genericCandidates: [candidate] });
  const classifying = h.classify();
  await h.started();
  await classifying;
  await until(() => h.downloads.started.length === 1);
  h.downloads.items.set(901, { id: 901, tabId: tabID, url: candidate.url, finalUrl: url, filename: `/tmp/papio/${jobID}/one.pdf`, mime: "text/html", state: "complete" });
  const before = h.frames.length;
  void h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  await h.started(before);
  await h.decision(1);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
});

for (const variant of ["daemon without v2", "Firefox"] as const)
  test(`a ${variant} runs the v1 loop`, async () => {
    const h = await harness(variant === "Firefox"
      ? { firefox: true, features: [...v2Features, NATIVE_CLICK_ADOPTION_FEATURE] }
      : { features: v1Features, html: `<meta name="citation_doi" content="${doi}">${articleHTML}` });
    await h.classify();
    await h.started();
    await h.request("agent_decide_request_v1");
    expect(h.of("agent_decide_request_v2")).toHaveLength(0);
    expect(h.pageCalls).toHaveLength(0);
  });
