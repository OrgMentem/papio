// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Shared harness for the agent actions v2 loop tests (agent-loop-v2*.test.ts).
// Every outbound frame goes through the real protocol validator, every
// observation comes from the real agentPage on a happy-dom document (one per
// tab), and save_pdf runs through the real offscreen message handler.
import { expect } from "bun:test";
import { Window } from "happy-dom";
import { Bridge, MIN_DAEMON_VERSION, executePlannedPageEffect, type BridgeDeps } from "../src/background";
import { agentDOM, agentPageReadiness } from "../src/agent-dom";
import { agentPage, type AgentPageRequest } from "../src/agent-page";
import { offscreenSaveHandler } from "../src/offscreen-save";
import { parseBrowserMessage, type AgentActionV2, type AgentObservationV2, type BrowserMessage } from "../src/protocol";
import { planExecution, planGeneric, type GenericCandidate } from "../src/plan";
import type { AdapterSpec } from "../src/adapters/types";
import { emptyStore, type ActiveJob, type StoreShape } from "../src/state";
import { FakeDownloads } from "./fake-downloads";
import { ChromeTabsFake, FakeEmitter, FakeWebNavigation } from "./fake-tabs";

export const jobID = "job_agent_v2";
export const tabID = 77;
export const host = "unregistered.example";
export const url = `https://${host}/article/one?session=QSECRET#frag`;
export const doi = "10.1234/article";
export const epoch = { drive_attempt_id: "agent-attempt-1", ordinal: 0, strategy: "generic" as const, revision: "1" };
export const localEpoch = { ...epoch, attempt_count: 0 };
export const v1Features = ["agent_fallback_v1", "provider_drive_epoch_v1", "effect_permit_v1"];
export const v2Features = [...v1Features, "agent_actions_v2"];
export const typed = "PRIVATE-INSTITUTION-VALUE";
// No DOI anywhere on the page: no meta tag, no DOI text, no DOI in the URL.
// The two selects break the wire's role rules as agentPage reports them: the
// worker leaves out a select with no option and drops options elsewhere.
export const articleHTML = `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p>
<button type="button">Download PDF</button><a href="/article/one/pdf">PDF</a>
<select aria-label="Empty"></select><select role="combobox" aria-label="Sort"><option>Newest</option></select></main>`;
export const adapter: AdapterSpec = { id: "test-adapter", version: "1", hosts: [host], classify: [] };
/** A sign-in page that asks for the account first: its only form is an email
 * field and a submit button. No password field shows, so no page gate stops
 * the attempt before the model, and a sign_in blocker on it is confirmed. */
export const usernameFirstHTML = `<title>Sign in</title><main><h1>Sign in</h1><form action="/session">
<input type="email" name="email" aria-label="Email"><button type="submit">Next</button></form></main>`;

const saved = new Map<string, PropertyDescriptor | undefined>();
const restores: (() => void)[] = [];
/** Register with afterEach in every file that uses the harness. */
export function cleanup(): void {
  for (const [key, descriptor] of saved) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor); else Reflect.deleteProperty(globalThis, key);
  }
  saved.clear();
  for (const restore of restores.splice(0)) restore();
}
export function setGlobal(key: string, value: unknown): void {
  if (!saved.has(key)) saved.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  Object.defineProperty(globalThis, key, { value, writable: true, configurable: true });
}
export async function flush(): Promise<void> { for (let i = 0; i < 100; i++) await Promise.resolve(); }
export async function until(predicate: () => boolean): Promise<void> {
  for (let i = 0; i < 300; i++) {
    if (predicate()) return;
    await new Promise(resolve => setTimeout(resolve, 1));
  }
  expect(predicate()).toBe(true);
}
export const observationOf = (frame: BrowserMessage) => frame.payload["observation"] as AgentObservationV2;
export const controlID = (frame: BrowserMessage, label: string) =>
  observationOf(frame).controls.find(control => control.label === label)!.id;

const settings = { enableJavaScriptEvaluation: false, disableCSSFileLoading: true, disableJavaScriptFileLoading: true, disableIframePageLoading: true };

export interface HarnessOptions {
  features?: string[]; firefox?: boolean; html?: string; adapters?: AdapterSpec[]; title?: string; providerHosts?: string[];
  plan?: () => unknown; effect?: unknown; genericCandidates?: GenericCandidate[]; seed?: StoreShape;
  /** Pages the tabs reach, by full address; others show a blank page. */
  sites?: Record<string, string>;
  /** Hosts papio has no access to. */
  denied?: string[];
  /** Navigations the loop starts complete at once unless false. */
  autoNavigate?: boolean;
  /** Where history back lands; undefined means the tab has no earlier page. */
  backTo?: string;
  /** The transition type Chrome keeps on that history entry (a typed address
   * stays "typed" when traversed back to). */
  backTransition?: string;
  /** No chrome.offscreen (an old Chrome). */
  noOffscreen?: boolean;
  /** The page's fetch for pdf_begin. */
  fetch?: (address: string) => Promise<Response>;
  /** An offscreen document a dead worker left open. */
  offscreenLeftOpen?: boolean;
  /** The daemon's configured institution origins (hello_ack). */
  resolverOrigins?: string[];
  /** The tabs live in papio's work window, so papio may close the tabs it
   * owns there (SurfaceLifecycle.closeOwnedTab). */
  workWindow?: boolean;
  /** More fields on the job under test. */
  job?: Partial<ActiveJob>;
}

export async function harness(options: HarnessOptions = {}) {
  const pages = new Map<number, Window>();
  const sites = { ...(options.sites ?? {}) };
  const makePage = (address: string, html: string): Window => {
    const win = new Window({ url: address, settings });
    win.document.write(html);
    return win;
  };
  const win = makePage(url, options.html ?? articleHTML);
  pages.set(tabID, win);
  setGlobal("document", win.document);
  setGlobal("papioAgentPage", undefined);
  // The v1 page function reads these globals.
  setGlobal("location", win.location);
  setGlobal("getComputedStyle", win.getComputedStyle.bind(win));
  setGlobal("HTMLElement", win.HTMLElement);
  setGlobal("papioArticleAgent", undefined);
  if (options.fetch !== undefined) setGlobal("fetch", (input: string) => options.fetch!(String(input)));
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
  const webNavigation = new FakeWebNavigation();
  const downloads = new FakeDownloads();
  if (options.firefox) Reflect.deleteProperty(downloads, "onDeterminingFilename");
  const backend = { store: emptyStore(), load: async () => backend.store, save: async (store: StoreShape) => { backend.store = store; } };
  const pageCalls: (AgentPageRequest & { tab: number })[] = [];
  let v1Calls = 0, effects = 0, plans = 0;
  let beforePage: ((request: AgentPageRequest, tab: number) => Promise<void> | void) | undefined;
  let hangPage: ((request: AgentPageRequest) => boolean) | undefined;
  /** A tab arrives at an address: its document, the commit, the load end. */
  const arrive = async (tab: number, address: string, commit: { transitionType?: string; transitionQualifiers?: string[] } = {}) => {
    pages.set(tab, makePage(address, sites[address] ?? "<title>Blank</title><main><p>Blank</p></main>"));
    await webNavigation.onCommitted.emit({ tabId: tab, frameId: 0, url: address, transitionType: commit.transitionType ?? "link",
      transitionQualifiers: commit.transitionQualifiers ?? [] });
    await tabs.completeNavigation(tab, address);
  };
  const originalUpdate = tabs.update.bind(tabs);
  tabs.update = (async (id: number, properties: { url?: string; active?: boolean }) => {
    const result = await originalUpdate(id, properties);
    if (properties.url !== undefined && options.autoNavigate !== false) await arrive(id, properties.url);
    return result;
  }) as typeof tabs.update;
  const originalCreate = tabs.create.bind(tabs);
  tabs.create = (async (properties: Parameters<typeof tabs.create>[0]) => {
    const tab = await originalCreate(properties);
    tabs.patch(tab.id!, { status: "complete" });
    pages.set(tab.id!, makePage(properties.url, sites[properties.url] ?? "<title>Blank</title><main><p>Blank</p></main>"));
    return tabs.snapshot(tab.id!)!;
  }) as typeof tabs.create;
  // The offscreen document, run through its real message handler.
  const blobs = new Set<string>();
  let blobCount = 0;
  /** Every PDF handed over for saving, kept after its URL is revoked. */
  const pdfs: Blob[] = [];
  const offscreenState = { open: options.offscreenLeftOpen === true, created: 0, closed: 0, blobs, pdfs };
  const handler = offscreenSaveHandler("papio-extension-id", {
    create: (made) => {
      const blob = `blob:chrome-extension://papio-extension-id/${++blobCount}`;
      blobs.add(blob);
      pdfs.push(made);
      return blob;
    },
    revoke: (blob) => { blobs.delete(blob); },
  });
  const deps: BridgeDeps = {
    webNavigation,
    firefox: options.firefox ?? false,
    connectNative: () => port, manifestVersion: "0.1.0", randomUUID: () => crypto.randomUUID(), now: () => now,
    setTimeout: (fn, ms) => timers.push({ fn, ms }), backend, tabs, downloads,
    adapterSpecs: options.adapters ?? [],
    scripting: { executeScript: async injection => {
      const tab = injection.target.tabId;
      if (injection.func === agentPage) {
        const request = injection.args![0] as AgentPageRequest;
        pageCalls.push({ ...structuredClone(request), tab });
        await beforePage?.(request, tab);
        if (hangPage?.(request)) return Promise.withResolvers<never>().promise;
        const page = pages.get(tab);
        if (page === undefined) throw new Error("no document in this tab");
        setGlobal("document", page.document);
        return [{ result: await agentPage(request) }];
      }
      if (injection.func.name === "agentV2HistoryBack") {
        if (options.backTo === undefined) return [{ result: false }];
        const back = options.backTo;
        queueMicrotask(() => void arrive(tab, back, { transitionType: options.backTransition ?? "link", transitionQualifiers: ["forward_back"] }));
        return [{ result: true }];
      }
      if (injection.func === agentDOM) { v1Calls++; return [{ result: await agentDOM(injection.args![0] as never) }]; }
      if (injection.func === planGeneric) return [{ result: { evidence: [], candidates: options.genericCandidates ?? [] } }];
      if (injection.func === planExecution) {
        plans++;
        if (options.plan) return [{ result: options.plan() }];
        const [, spec, expected, policy] = injection.args as Parameters<typeof planExecution>;
        return [{ result: planExecution(pages.get(tab)!.document as unknown as Document, spec, expected, policy) }];
      }
      if (injection.func === executePlannedPageEffect) {
        effects++;
        if (options.effect !== executePlannedPageEffect) return [{ result: options.effect }];
        const current = pages.get(tab)!;
        setGlobal("document", current.document);
        setGlobal("location", current.location);
        return [{ result: await executePlannedPageEffect(...injection.args as Parameters<typeof executePlannedPageEffect>) }];
      }
      if (injection.func === agentPageReadiness) return [];
      return [];
    } },
    permissions: { contains: async ({ origins }) => !origins.some(origin => (options.denied ?? []).some(denied => origin.includes(`//${denied}/`))) },
    settings: { getTermsConsent: async () => undefined, setTermsConsent: async () => {}, getHandoffSurface: async () => "in-window", getInPageToast: async () => false },
    action: { setBadgeText: async () => {}, setBadgeBackgroundColor: async () => {} },
    alarms: { create: () => {}, onAlarm: new FakeEmitter<[{ name: string }]>() },
    runtimeSendMessage: async (message) => offscreenState.open ? handler(message, { id: "papio-extension-id" }) : undefined,
    ...(options.noOffscreen ? {} : { offscreen: {
      createDocument: async () => {
        if (offscreenState.open) throw new Error("Only a single offscreen document may be created.");
        offscreenState.open = true;
        offscreenState.created++;
      },
      closeDocument: async () => {
        if (!offscreenState.open) throw new Error("No current offscreen document.");
        offscreenState.open = false;
        offscreenState.closed++;
        blobs.clear();
      },
    } }),
  };
  const bridge = new Bridge(deps);
  const inbound = async (type: BrowserMessage["type"], payload: Record<string, unknown>, scoped = true, job = jobID) => port.onMessage.emit({
    protocol: "papio-browser/1", type, msg_id: `agent-v2-test-${seq}`, seq: seq++, ...(scoped ? { job_id: job } : {}), payload,
  });
  backend.store = options.seed ?? emptyStore();
  await bridge.start();
  await inbound("hello_ack", { daemon_version: MIN_DAEMON_VERSION, role: "holder", browser_holder_generation: 1, features: options.features ?? v2Features,
    ...(options.resolverOrigins === undefined ? {} : { resolver_origins: options.resolverOrigins }) }, false);
  const update = (reducer: (store: StoreShape) => StoreShape): Promise<void> => Reflect.get(bridge, "update").call(bridge, reducer);
  const job: ActiveJob = { job_id: jobID, tab_id: tabID, offered_at: now - 20_000, expires_at: now + 3600_000,
    status: "accepted", provider_hosts: options.providerHosts ?? [], access_mode: "delegated",
    expected: { doi, title: options.title ?? "Example article" }, generic_drive_epoch: localEpoch,
    unknown_count: 1, last_unknown_ms: now - 10_000, ...options.job };
  await update(store => ({ ...store, ...(options.seed ?? {}), activeJobs: options.seed?.activeJobs ?? [job],
    ...(options.workWindow ? { workWindowID: 1 } : {}) }));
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
  /** The nth decision request, letting the loop's one-second waits pass. */
  const decisionAfterWaits = async (n: number) => {
    for (let turn = 0; turn < 120; turn++) {
      await until(() => of("agent_decide_request_v2").length >= n || timers.some(timer => timer.ms === 1000));
      if (of("agent_decide_request_v2").length >= n) return of("agent_decide_request_v2")[n - 1]!;
      const index = timers.findIndex(timer => timer.ms === 1000);
      now += 1000; timers.splice(index, 1)[0]!.fn(); await flush();
    }
    return decision(n);
  };
  const answer = (frame: BrowserMessage, action: AgentActionV2, revision = observationOf(frame).revision) =>
    reply(frame, "agent_decide_result_v2", { observation_revision: revision, outcome: "decision", action });
  const fire = async (ms: number) => {
    await until(() => timers.some(timer => timer.ms === ms));
    const index = timers.findIndex(timer => timer.ms === ms);
    now += ms; timers.splice(index, 1)[0]!.fn(); await flush();
  };
  /** Every timer of this length that is pending now runs: the bound of a
   * call that never answered elapses. */
  const expire = async (ms: number) => {
    const due = timers.filter(timer => timer.ms === ms);
    for (const timer of due) timers.splice(timers.indexOf(timer), 1);
    now += ms;
    for (const timer of due) timer.fn();
    await flush();
  };
  /** The page opens a tab (window.open or a target=_blank link). */
  const pageOpens = async (child: number, address: string, opener = tabID) => {
    tabs.seed({ id: child, url: address, status: "complete", openerTabId: opener });
    pages.set(child, makePage(address, sites[address] ?? "<title>Blank</title><main><p>Blank</p></main>"));
    await tabs.onUpdated.emit(child, { status: "complete" }, tabs.snapshot(child)!);
  };
  const classify = (at: string = host) => Reflect.get(bridge, "maybeClassify").call(bridge, jobID, at) as Promise<void>;
  const started = async (after = 0, tuple: typeof epoch = epoch) => {
    const frame = await request("provider_drive_epoch_start_request", after);
    await reply(frame, "provider_drive_epoch_start_result", { ...tuple, outcome: "started" });
  };
  /** The attempt ended, its follow-up included. */
  const loopEnded = () => until(() => !(Reflect.get(bridge, "agentLoops") as Map<string, unknown>).has(jobID));
  /** The job's next route under the next drive tuple, already loaded in its
   * tab: the state after the daemon's successor offer. Which route the daemon
   * offers is its own choice, tested in Go. Returns the frame index at which
   * this drive begins, for `settle`. */
  const driveNext = async (tuple: typeof epoch, address: string, html: string): Promise<number> => {
    const drives = Reflect.get(bridge, "handoffDrives") as Map<string, unknown>;
    await loopEnded();
    await until(() => !drives.has(jobID));
    const after = frames.length;
    const { hostname } = new URL(address);
    sites[address] = html;
    pages.set(tabID, makePage(address, html));
    tabs.seed({ id: tabID, url: address, status: "complete" });
    const next: ActiveJob = { ...job, offered_at: now, expires_at: now + 3600_000, provider_hosts: [hostname],
      generic_drive_epoch: { ...tuple, attempt_count: 0 }, last_unknown_ms: now - 10_000 };
    await update(store => ({ ...store, activeJobs: [...store.activeJobs.filter(entry => entry.job_id !== jobID), next] }));
    drives.set(jobID, { tabID, token: {} });
    await classify(hostname);
    await started(after, tuple);
    return after;
  };
  return {
    bridge, backend, frames, win, pages, tabs, webNavigation, downloads, timers, pageCalls, update, inbound, reply, request, decision, decisionAfterWaits, answer, of,
    arrive, pageOpens, expire, offscreen: offscreenState, sites, classify, started, loopEnded, driveNext,
    settle: async (after = 0, tuple: typeof epoch = epoch) => {
      const frame = await request("provider_drive_epoch_result_request", after);
      await reply(frame, "provider_drive_epoch_result", { ...tuple, outcome: "applied" });
      await flush();
      return frame;
    },
    tick: () => fire(1000),
    fire,
    advance: (ms: number) => { now += ms; },
    now: () => now,
    job: () => backend.store.activeJobs.find(entry => entry.job_id === jobID),
    drives: () => Reflect.get(bridge, "handoffDrives") as Map<string, unknown>,
    counts: () => ({ v1Calls, effects, plans }),
    /** The loop waits on its one-second timer again: the page call it made
     * after the last tick has finished. */
    paused: () => until(() => timers.some(timer => timer.ms === 1000)),
    setBeforePage: (fn: (request: AgentPageRequest, tab: number) => Promise<void> | void) => { beforePage = fn; },
    setHangPage: (fn: (request: AgentPageRequest) => boolean) => { hangPage = fn; },
  };
}
export type Harness = Awaited<ReturnType<typeof harness>>;

/** Start a no-adapter attempt and return its first decision request. */
export async function firstDecision(h: Harness): Promise<BrowserMessage> {
  await h.classify();
  await h.started();
  return h.decision(1);
}
export const gates = (h: Harness) => h.of("agent_gate_v2");
