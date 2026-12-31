// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";

import { Window } from "happy-dom";

import { extractPageDOI } from "../src/deliver";

import {
  acquireCurrentPage,
  sendCurrentPDF,
  collectPageMetadata,
  OPEN_HANDOFF_MESSAGE,
  OPEN_INBOX_MESSAGE,
  openInbox,
  openInstitutionSignIn,
  deriveSessionCardState,
  deriveSessionRows,
  type PopupSessionState,
  requestSessionState,
  readCurrentPageMetadata,
  refreshImpactSummary,
  refreshCaptureOptions,
  renderInstitutionSession,
  renderNeedsAttention,
  grantProviderAccess,
  renderDaemonStatus,
  renderAdapterControlNotice,
  renderPageContext,
  renderPageAcquire,
  renderImpactSummary,
  derivePulseDisplay,
  formatPulseWhen,
  renderInboxCount,
  renderWorkPulse,
  type PopupPulseCache,
  pageDeliveryJob,
  deliveryStatusText,
  readDeliveryFeedback,
  sessionWarmForJob,
  renderTermsConsent,
  renderResolverGrants,
  wireCapture,
  wireDevTools,
  wireHistoryLauncher,
  wireInboxLauncher,
  wirePrimaryShortcut,
  wirePageBulkScanLauncher,
  type PageBulkScanOutcome,
  wireSettings,
  startPageBulkScan,
  acknowledgeInPage,
  renderInPageAcknowledgement,
  announcePopupOperation,
  beginPopupOperation,
  finishPopupOperation,
  popupOperation,
  prunePopupOperations,
  PAGE_BULK_SCAN_MESSAGE,
  PAGE_CHANGED_MESSAGE,
  type InPageAcknowledgementKind,
  type PageActionBinding,
  renderLeftoverTabs,
  SESSION_PROBE_MESSAGE,
  SESSION_STATE_MESSAGE,
} from "../src/popup";
import { ACKNOWLEDGEMENT_FAILURES } from "../src/page-inject";
import { missingPublishers } from "../src/publisher-grants";
import type { ActiveJob, JobStatus } from "../src/state";
import {
  PDF_GRAB_REFUSAL_REASONS,
  type WorkPulseResponsePayload,
} from "../src/protocol";
import {
  PDF_GRAB_REFUSAL_COPY,
  pdfGrabRefusalText,
  sendPdfState,
} from "../src/deliver";
import { SESSION_STALE_MS, type KeepaliveOriginSnapshot } from "../src/keepalive";
import { PROVIDERS, SCENARIOS } from "../src/capture";

function popupDocument(): Document {
  const window = new Window();
  window.document.write(readFileSync(new URL("../src/popup.html", import.meta.url), "utf8"));
  Object.assign(globalThis, {
    document: window.document,
    Event: window.Event,
    HTMLElement: window.HTMLElement,
    HTMLButtonElement: window.HTMLButtonElement,
    HTMLSelectElement: window.HTMLSelectElement,
  });
  return window.document as unknown as Document;
}

function job(overrides: Partial<ActiveJob> = {}): ActiveJob {
  return {
    job_id: "job-1",
    tab_id: 17,
    offered_at: 1,
    expires_at: 2,
    status: "accepted",
    provider_hosts: ["www.jstor.org"],
    ...overrides,
  };
}

test("delivery feedback distinguishes viewer action from adopted success", () => {
  expect(deliveryStatusText({
    job_id: "job-viewer",
    initiated_at: 1,
    status: "waiting_manual",
    error: "Use the PDF viewer Download button — papio will adopt that authorized file",
  })).toMatch(/viewer Download button/i);
  expect(deliveryStatusText({
    job_id: "job-adopted",
    initiated_at: 2,
    status: "adopted",
  })).toBe("papio adopted PDF (validating)");
});

function pulseCache(overrides: Partial<WorkPulseResponsePayload> = {}): PopupPulseCache {
  return {
    pulse: {
      request_id: "pulse-1",
      schema: 1,
      generated_at: new Date().toISOString(),
      projection_complete: true,
      nonterminal_total: 0,
      in_flight: 0,
      continuing: 0,
      scheduled: 0,
      waiting_required: 0,
      stalled: 0,
      ...overrides,
    },
    receivedAt: Date.now(),
    workerEpoch: "worker-1",
  };
}

test("derives every typed pulse state without inventing progress", () => {
  expect(derivePulseDisplay(pulseCache({ in_flight: 2, nonterminal_total: 2 })).primary).toBe("Moving");
  expect(derivePulseDisplay(pulseCache({ waiting_required: 2, nonterminal_total: 2 })).primary).toBe("Waiting on you");
  expect(derivePulseDisplay(pulseCache({
    stalled: 1,
    nonterminal_total: 1,
    stall_episodes: [{
      episode_key: "episode-1",
      cause_kind: "delivery_poll_overdue",
      public_label: "Delivery poll overdue",
      since: new Date(Date.now() - 60_000).toISOString(),
      count: 1,
    }],
  })).primary).toBe("Stalled");
  expect(derivePulseDisplay(pulseCache({ scheduled: 1, nonterminal_total: 1 })).primary).toBe("Scheduled");
  expect(derivePulseDisplay(pulseCache({ last_finished_at: new Date(Date.now() - 7_200_000).toISOString() })).primaryText).toContain("last finished");
  expect(derivePulseDisplay(undefined).primary).toBe("Unknown");
});

test("uses counts-v3 turns for decisions while labelling pulse buckets as nonterminal", () => {
  const cache = pulseCache({ waiting_required: 34, nonterminal_total: 116 });
  const counts = { pending_total: 35, turns_required: 35 };
  const display = derivePulseDisplay(cache, "connected", Date.now(), 15_000, counts);
  expect(display.primaryText).toBe("Waiting on you · 35 decisions");
  expect(display.primaryText).not.toContain("34");
  expect(display.buckets).toContain("Nonterminal breakdown");
  // The bucket must NOT borrow "need you"; that phrase belongs to turns_required,
  // which the inbox renders and which legitimately differs from this bucket.
  expect(display.buckets).toContain("34 awaiting your turn");
  expect(display.buckets).not.toContain("need you");
  expect(display.buckets).toContain("0 in flight");
  expect(display.buckets).toContain("0 continuing");
  expect(display.buckets).toContain("0 scheduled");
  expect(display.buckets).toContain("0 stalled");
  const doc = popupDocument();
  renderWorkPulse(doc, cache, "connected", Date.now(), counts);
  // The popup prints the primary line, not the five-bucket inventory. Waiting on
  // you already owns the turn, so the companion adds nothing here.
  expect(doc.getElementById("popup-pulse-primary")?.textContent).toBe("Waiting on you · 35 decisions");
  expect(doc.getElementById("popup-pulse-buckets")).toBeNull();
  // Full validated measurements stay reachable without occupying a line.
  expect(doc.getElementById("popup-pulse")?.getAttribute("title")).toContain("Nonterminal breakdown");
  expect(doc.getElementById("popup-pulse")?.dataset.state).toBe("Waiting on you");
});

test("uses an honest pending-items label when counts-v3 is unavailable", () => {
  const display = derivePulseDisplay(
    pulseCache({ waiting_required: 2, nonterminal_total: 2 }),
    "connected",
    Date.now(),
    15_000,
    { pending_total: 3 },
  );
  expect(display.primaryText).toBe("Waiting on you · 3 pending items");
  expect(display.primaryText).not.toContain("decisions");
});


test("catch-up says newer Activity without an exact number across a retention gap", async () => {
  // A prior fixture leaves both `document` and a chrome stub global. Keep this
  // fresh module from running the real popup bootstrap and starting its timer.
  Object.assign(globalThis, { chrome: undefined });
  const popup = await import(`../src/popup.ts?catchup-gap=${Date.now()}`);
  const doc = popupDocument();
  const storage = {
    get: async () => ({ papio_popup_activity_seen_through_seq_v1: 100 }),
    set: async () => undefined,
  };
  Object.assign(globalThis, { chrome: { storage: { local: storage } } });
  await popup.renderPopupCatchup(doc, {
    entries: [{ seq: 58861, at: new Date().toISOString(), kind: "system", text: "retained" }],
    gap: true,
    paged: true,
  });
  const text = doc.getElementById("popup-catchup-text")?.textContent ?? "";
  expect(text).toContain("newer Activity is available");
  expect(text).not.toMatch(/\d/);
});

test("catch-up uses daemon new_count_since rather than the page size", async () => {
  // The preceding catch-up fixture leaves a usable chrome.storage stub behind.
  // Withhold it while this fresh module evaluates so its bootstrap stays quiet.
  Object.assign(globalThis, { chrome: undefined });
  const popup = await import(`../src/popup.ts?catchup-count=${Date.now()}`);
  const doc = popupDocument();
  const storage = {
    get: async () => ({ papio_popup_activity_seen_through_seq_v1: 100 }),
    set: async () => undefined,
  };
  Object.assign(globalThis, { chrome: { storage: { local: storage } } });
  await popup.renderPopupCatchup(doc, {
    entries: [{ seq: 101, at: new Date().toISOString(), kind: "system", text: "retained" }],
    newCountSince: 12,
    gap: false,
    paged: true,
  });
  expect(doc.getElementById("popup-catchup-text")?.textContent).toBe("While you were away: 12 updates");
});
test("does not classify an incomplete pulse from absent buckets", () => {
  const partial: PopupPulseCache = {
    pulse: {
      request_id: "pulse-partial",
      schema: 1,
      generated_at: new Date().toISOString(),
      projection_complete: false,
      scheduled: 1,
      nonterminal_total: 1,
    },
    receivedAt: Date.now(),
    workerEpoch: "worker-1",
  };
  expect(derivePulseDisplay(partial).primary).toBe("Unknown");
});

test("pulse freshness uses local receipt time and never invents ETA or percentage", () => {
  const cache = pulseCache({ in_flight: 3, nonterminal_total: 3, next_action: {
    at: new Date(Date.now() + 60_000).toISOString(),
    kind: "retry",
    source: "OpenAlex",
    count: 3,
  } });
  const display = derivePulseDisplay({ ...cache, receivedAt: Date.now() - 16_000 }, "connected");
  expect(display.primary).toBe("Unknown");
  expect(display.primaryText).toContain("Status as of");
  expect(display.primaryText).not.toMatch(/%|ETA|queue position/i);
});

test("a scheduled instant names the day whenever it is not today", () => {
  const now = new Date(2026, 7, 14, 18, 20).getTime();
  // The reported bug: a retry thirteen hours out rendered as a bare "at 08:00"
  // and read as imminent.
  expect(formatPulseWhen(new Date(2026, 7, 15, 8, 0).getTime(), now)).toMatch(/^tomorrow at /);
  expect(formatPulseWhen(new Date(2026, 7, 14, 18, 28).getTime(), now)).toMatch(/^at /);
  expect(formatPulseWhen(new Date(2026, 7, 17, 8, 0).getTime(), now)).toMatch(/^\w{3} at /);
  expect(formatPulseWhen(new Date(2026, 8, 3, 8, 0).getTime(), now)).toMatch(/at /);
  expect(formatPulseWhen(new Date(2026, 8, 3, 8, 0).getTime(), now)).not.toMatch(/tomorrow/);
  // An instant that passed while the popup was open is not a future promise.
  expect(formatPulseWhen(now - 1_000, now)).toBe("any moment");
});

test("the next action counts papers and the capacity line stays silent when idle", () => {
  const now = new Date(2026, 7, 14, 18, 20).getTime();
  const display = derivePulseDisplay(
    { ...pulseCache({
      waiting_required: 95,
      scheduled: 51,
      nonterminal_total: 146,
      next_action: { at: new Date(2026, 7, 15, 8, 0).toISOString(), kind: "retry", count: 51 },
      effect_capacity: { busy: 0, limit: 1 },
    }), receivedAt: now },
    "connected",
    now,
  );
  // Clock formatting follows the reader's locale; the day qualifier is ours.
  expect(display.next).toMatch(/^Next: retrying 51 papers tomorrow at \d{1,2}:00/);
  // "Acquisition effects 0/1 busy" named an internal mechanism and reported a
  // configured limit as news; nothing is held and nothing is queued.
  expect(display.capacity).toBe("");

  const constrained = derivePulseDisplay(
    { ...pulseCache({
      in_flight: 1,
      nonterminal_total: 4,
      effect_capacity: { busy: 1, limit: 1, waiting: 3 },
    }), receivedAt: now },
    "connected",
    now,
  );
  expect(constrained.capacity).toBe("3 waiting their turn — papio works on 1 at a time");
});

test("the popup paints no pulse line before it has state", () => {
  // Shipped markup, not a fixture: a default line here flashed on every open.
  const doc = popupDocument();
  expect(doc.getElementById("popup-pulse")?.hidden).toBe(true);
  expect(doc.getElementById("popup-pulse-primary")?.textContent).toBe("");
});

test("the latest cohort keeps its facts without keeping a line", () => {
  const doc = popupDocument();
  renderWorkPulse(doc, pulseCache({
    in_flight: 1,
    nonterminal_total: 2,
    latest_batch: {
      batch_id: "batch-1",
      started_at: new Date().toISOString(),
      membership: "complete",
      total: 2,
      settled: 0,
      nonterminal_total: 2,
    },
  }));
  expect(doc.getElementById("popup-pulse-primary")?.textContent).toContain("Moving");
  // The cohort is not drawn. It is one hover away, and — because a bare title
  // is not an accessibility path — it is also this section's description.
  const section = doc.getElementById("popup-pulse") as HTMLElement;
  const detail = doc.getElementById("popup-pulse-detail") as HTMLElement;
  expect(section.getAttribute("aria-describedby")).toBe("popup-pulse-detail");
  expect(section.getAttribute("title")).toContain("Last submission: 2 papers");
  expect(detail.textContent).toContain("Last submission: 2 papers");
  // Never drawn and never in the reading order twice: aria-describedby reads a
  // display:none target, so the description is the only place it is spoken.
  expect(detail.hidden).toBe(true);
  const drawn = [
    doc.getElementById("popup-pulse-primary"),
    doc.getElementById("popup-pulse-next"),
    doc.getElementById("popup-pulse-capacity"),
  ].filter((node): node is HTMLElement => node instanceof HTMLElement && !node.hidden);
  expect(drawn.map((node) => node.textContent).join(" ")).not.toContain("Last submission");
  renderWorkPulse(doc, undefined, "disconnected");
  expect(doc.getElementById("popup-pulse-primary")?.textContent).toBe("Progress unknown — the papio daemon isn't answering");
});

test("puts every current-page action in one rail, in the accepted hierarchy", () => {
  const doc = popupDocument();

  expect(doc.querySelector("h1")).toBeNull();
  // The header is two groups, not one row of three. Left: the brand and the
  // route to the researcher's own queue, which carries the popup's most
  // important number. Right: the idle acquire action and settings — acting on
  // this page, and configuring papio. Every acquire STATE element stays in the
  // rail, so a hoisted icon can never be the thing that reports a refusal, a
  // chooser, or an in-flight DOI.
  const headerActions = doc.querySelector(".header-actions");
  expect(Array.from(headerActions?.children ?? []).map((child) => child.id)).toEqual([
    "header-acquire-btn",
    "header-add-more",
    "settings-btn",
  ]);
  const headerLead = doc.querySelector(".header-lead");
  expect(Array.from(headerLead?.children ?? []).map((child) => child.className)).toEqual([
    "brand",
    "settings-btn",
  ]);
  expect(doc.getElementById("open-inbox-btn")?.closest(".header-lead")).toBe(headerLead);
  expect(doc.getElementById("open-inbox-btn")?.closest(".header-actions")).toBeNull();
  expect(doc.getElementById("header-acquire-btn")?.hidden).toBe(true);
  expect(doc.getElementById("page-acquire-btn")?.closest("header")).toBeNull();
  const rail = doc.getElementById("current-page-actions");
  expect(doc.getElementById("page-acquire-btn")?.closest("#current-page-actions")).toBe(rail);
  expect(doc.getElementById("page-bulk-scan-btn")?.closest("#current-page-actions")).toBe(rail);
  expect(doc.getElementById("page-acquire-status")?.closest("#current-page-actions")).toBe(rail);
  expect(doc.getElementById("page-bulk-scan-status")?.closest("#current-page-actions")).toBe(rail);
  expect(doc.getElementById("page-acquire-live")?.closest("#current-page-actions")).toBe(rail);
  // The standalone page-bulk card is gone.
  expect(doc.querySelector(".page-bulk-scan")).toBeNull();

  // Exact visible/DOM order of the popup's own sections.
  const order = Array.from(doc.querySelectorAll("main > section, main > details")).map(
    (node) => node.id || node.className,
  );
  expect(order).toEqual([
    "current-page-actions",
    "needs-you-section",
    "institution-session",
    "zotero-auto-fetch",
    "leftover-tabs",
    "popup-catchup",
    "resolver-grant",
    "terms-consent",
    "impact-summary",
    "capture",
  ]);
  // The global pulse still precedes the rail, and the abnormal daemon band
  // precedes both.
  const beforeMain = Array.from(doc.body.children).map((node) => node.id || node.tagName.toLowerCase());
  expect(beforeMain.indexOf("daemon-status")).toBeLessThan(beforeMain.indexOf("popup-pulse"));
  expect(beforeMain.indexOf("popup-pulse")).toBeLessThan(beforeMain.indexOf("main"));

  // Nothing in the rail reserves pixels while empty.
  expect(rail?.hidden).toBe(true);
  expect(doc.getElementById("page-acquire")?.hidden).toBe(true);
  expect(doc.getElementById("page-acquire-btn")?.hidden).toBe(true);
  expect(doc.getElementById("page-bulk-scan-btn")?.hidden).toBe(true);
  expect(doc.getElementById("page-bulk-consent")).toBeNull();
  expect(doc.getElementById("page-acquire-doi")).toBeNull();
  expect(doc.getElementById("page-acquire-context")).toBeNull();
  expect(doc.getElementById("daemon-footer")).toBeNull();
  expect(doc.getElementById("page-acquire-btn")?.querySelector("svg")).toBeNull();
  expect(doc.getElementById("page-acquire-btn")?.textContent).toBe("Acquire");
  expect(doc.getElementById("page-acquire-btn")?.classList.contains("primary")).toBe(true);
  expect(doc.getElementById("open-inbox-btn")?.getAttribute("aria-label")).toBe("Open inbox");
  expect(doc.getElementById("needs-you-section")?.hidden).toBe(true);

  // One stable announcer; local results carry no live role of their own.
  const announcer = doc.getElementById("popup-operation-status");
  expect(announcer?.getAttribute("role")).toBe("status");
  expect(announcer?.getAttribute("aria-live")).toBe("polite");
  for (const id of ["page-acquire-status", "page-bulk-scan-status", "page-acquire-live", "open-inbox-status"]) {
    expect(doc.getElementById(id)?.getAttribute("aria-live")).toBeNull();
  }
  // The daemon band and pulse keep their separate liveness responsibility.
  expect(doc.getElementById("daemon-status")?.getAttribute("aria-live")).toBe("polite");
  expect(doc.getElementById("popup-pulse-primary")?.getAttribute("aria-live")).toBe("polite");
});

test("capture selects offer every registered provider and scenario", () => {
  const doc = popupDocument();
  wireCapture(doc, ["page_capture_terms_v1"]);
  const values = (id: string): string[] =>
    Array.from(doc.querySelectorAll<HTMLOptionElement>(`#${id} option`)).map((o) => o.value);
  expect(values("capture-provider")).toEqual([...PROVIDERS]);
  expect(values("capture-scenario")).toEqual([...SCENARIOS]);
});

// The `terms` scenario rides the pre-existing page_capture scenario enum, so
// an old daemon that has never validated it would reject the whole frame —
// and a browser-protocol decode failure tears down the entire native-
// messaging session, not just that capture. The option must therefore stay
// unrendered (not merely disabled) until the daemon proves it can accept it.
test("offers the terms capture scenario once the daemon advertises the gate feature", () => {
  const doc = popupDocument();
  wireCapture(doc, ["page_capture_terms_v1"]);
  const values = Array.from(doc.querySelectorAll<HTMLOptionElement>("#capture-scenario option")).map(
    (o) => o.value,
  );
  expect(values).toEqual([...SCENARIOS]);
  expect(values).toContain("terms");
});

test("withholds the terms capture scenario from a daemon that lacks the gate feature", () => {
  const doc = popupDocument();
  wireCapture(doc, ["page_capture_v1"]);
  const values = Array.from(doc.querySelectorAll<HTMLOptionElement>("#capture-scenario option")).map(
    (o) => o.value,
  );
  expect(values).toEqual(SCENARIOS.filter((s) => s !== "terms"));
  expect(values).not.toContain("terms");
});

test("fails closed and withholds the terms capture scenario before daemon features are known", () => {
  const doc = popupDocument();
  wireCapture(doc);
  const values = Array.from(doc.querySelectorAll<HTMLOptionElement>("#capture-scenario option")).map(
    (o) => o.value,
  );
  expect(values).toEqual(SCENARIOS.filter((s) => s !== "terms"));
  expect(values).not.toContain("terms");
});

test("capture tools require a developer build and an unpacked manifest", () => {
  const flag = "__PAPIO_DEV_CAPTURE__";
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, flag);
  try {
    Object.defineProperty(globalThis, flag, { configurable: true, value: false });
    const releaseBuild = popupDocument();
    wireDevTools(releaseBuild, {});
    expect(releaseBuild.querySelector<HTMLElement>(".capture")?.hidden).toBe(true);
    expect(releaseBuild.querySelectorAll("#capture-provider option")).toHaveLength(0);

    Object.defineProperty(globalThis, flag, { configurable: true, value: true });
    const packed = popupDocument();
    wireDevTools(packed, { update_url: "https://clients2.google.com/service/update2/crx" });
    expect(packed.querySelector<HTMLElement>(".capture")?.hidden).toBe(true);
    expect(packed.querySelectorAll("#capture-provider option")).toHaveLength(0);

    const unpacked = popupDocument();
    wireDevTools(unpacked, {});
    expect(unpacked.querySelector<HTMLElement>(".capture")?.hidden).toBe(false);
    expect(unpacked.querySelectorAll("#capture-provider option")).toHaveLength(PROVIDERS.length);
    const capture = unpacked.querySelector<HTMLElement>(".capture");
    expect(capture?.tagName).toBe("DETAILS");
    expect(capture?.hasAttribute("open")).toBe(false);
  } finally {
    if (descriptor !== undefined) {
      Object.defineProperty(globalThis, flag, descriptor);
    } else {
      Reflect.deleteProperty(globalThis, flag);
    }
  }
});

test("capture wiring stays one-shot across repeated option refreshes", () => {
  const doc = popupDocument();
  const button = doc.getElementById("capture-btn");
  expect(button).toBeInstanceOf(HTMLButtonElement);
  if (!(button instanceof HTMLButtonElement)) throw new Error("capture button missing");

  const originalAddEventListener = button.addEventListener.bind(button);
  let clickListeners = 0;
  button.addEventListener = ((
    type: string,
    listener: EventListenerOrEventListenerObject,
    options?: boolean | AddEventListenerOptions,
  ) => {
    if (type === "click") clickListeners += 1;
    originalAddEventListener(type, listener, options);
  }) as typeof button.addEventListener;

  wireDevTools(doc, {});
  refreshCaptureOptions(doc, ["page_capture_terms_v1"]);
  refreshCaptureOptions(doc);
  wireCapture(doc, ["page_capture_terms_v1"]);

  expect(button.dataset.wired).toBe("1");
  expect(clickListeners).toBe(1);
});

test("capture option refresh preserves valid selections and safely replaces a gated scenario", () => {
  const doc = popupDocument();
  wireDevTools(doc, {});
  const provider = doc.getElementById("capture-provider");
  const scenario = doc.getElementById("capture-scenario");
  expect(provider).toBeInstanceOf(HTMLSelectElement);
  expect(scenario).toBeInstanceOf(HTMLSelectElement);
  if (!(provider instanceof HTMLSelectElement) || !(scenario instanceof HTMLSelectElement)) {
    throw new Error("capture selects missing");
  }

  provider.value = PROVIDERS[1]!;
  scenario.value = "drift";
  const staleProviderOption = doc.createElement("option");
  staleProviderOption.value = "stale";
  provider.append(staleProviderOption);
  refreshCaptureOptions(doc, ["page_capture_terms_v1"]);
  expect(provider.value).toBe(PROVIDERS[1]!);
  expect(scenario.value).toBe("drift");

  scenario.value = "terms";
  refreshCaptureOptions(doc);
  expect(scenario.value).toBe(SCENARIOS[0]!);
});

test("packed capture panels stay unwired and unpopulated during option refreshes", () => {
  const flag = "__PAPIO_DEV_CAPTURE__";
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, flag);
  try {
    Object.defineProperty(globalThis, flag, { configurable: true, value: true });
    const doc = popupDocument();
    wireDevTools(doc, { update_url: "https://updates.invalid/extension" });
    refreshCaptureOptions(doc, ["page_capture_terms_v1"]);

    const button = doc.getElementById("capture-btn");
    expect(button).toBeInstanceOf(HTMLButtonElement);
    expect(button instanceof HTMLButtonElement ? button.dataset.wired : undefined).toBeUndefined();
    expect(doc.querySelector<HTMLElement>(".capture")?.hidden).toBe(true);
    expect(doc.querySelectorAll("#capture-provider option")).toHaveLength(0);
    expect(doc.querySelectorAll("#capture-scenario option")).toHaveLength(0);
  } finally {
    if (descriptor !== undefined) {
      Object.defineProperty(globalThis, flag, descriptor);
    } else {
      Reflect.deleteProperty(globalThis, flag);
    }
  }
});

test("renders actionable daemon problems without routine version diagnostics", () => {
  const doc = popupDocument();
  renderDaemonStatus(doc, { connectionStatus: "connected", daemonVersion: "0.1.0" });
  expect(doc.getElementById("daemon-status")?.hidden).toBe(true);

  Object.assign(globalThis, { __PAPIO_DAEMON_VERSION__: "0.2.0" });
  renderDaemonStatus(doc, {
    connectionStatus: "connected",
    daemonVersion: "0.1.0",
    daemonUpdateHint: true,
  });
  expect(doc.getElementById("daemon-status")?.hidden).toBe(false);
  expect(doc.getElementById("daemon-status-message")?.textContent).toBe(
    "papio 0.2.0 is available — daemon is v0.1.0",
  );

  renderDaemonStatus(doc, {
    connectionStatus: "connected",
    daemonVersion: "0.1.0-dev.abc123",
    daemonUpdateHint: true,
  });
  expect(doc.getElementById("daemon-status-message")?.textContent).toBe(
    "papio 0.2.0 is available — your daemon is a development build (v0.1.0-dev.abc123)",
  );
  expect(doc.getElementById("daemon-status-hint")?.textContent).toBe(
    "Update the source checkout, then run: make dev-deploy",
  );
  delete (globalThis as Record<string, unknown>).__PAPIO_DAEMON_VERSION__;

  renderDaemonStatus(doc, { connectionStatus: "disconnected" });
  expect(doc.getElementById("daemon-status")?.textContent).toContain("papio daemon isn't reachable");
  expect(doc.getElementById("daemon-status-hint")?.textContent).toBe("run: papio daemon status");
  expect(doc.getElementById("daemon-footer")).toBeNull();
});

test("a session held by another browser is not reported as an unreachable daemon", () => {
  const doc = popupDocument();
  renderDaemonStatus(doc, { connectionStatus: "session_elsewhere", daemonVersion: "0.21.0" });
  const card = doc.getElementById("daemon-status");
  expect(card?.hidden).toBe(false);
  // `papio daemon status` answers "ok" here, so it must not be the advice.
  expect(doc.getElementById("daemon-status-message")?.textContent).toBe(
    "another browser is holding your papio session — papio sends papers it finds to that one; Send PDF still works here",
  );
  expect(doc.getElementById("daemon-status-hint")?.textContent).toBe("run: papio browser use --latest");

  // The pulse band stays the daemon band's story, and says which one it is.
  renderWorkPulse(doc, undefined, "session_elsewhere", Date.now());
  expect(doc.getElementById("popup-pulse")?.hidden).toBe(true);
  expect(derivePulseDisplay(undefined, "session_elsewhere").primaryText).toBe(
    "Progress unknown — another browser holds the papio session",
  );
});

test("shows the DOI acquire icon with its tooltip even without a negotiated daemon", async () => {
  const doc = popupDocument();
  let calls = 0;
  renderPageAcquire(doc, async () => {
    calls += 1;
    throw new Error("papio daemon isn't reachable");
  });
  renderPageContext(doc, { url: "https://doi.org/10.1000/example", doi: "10.1000/example", tab_id: 1, tab_url: "https://doi.org/10.1000/example" }, []);

  const section = doc.getElementById("page-acquire");
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(section?.hidden).toBe(true);
  expect(button.disabled).toBe(false);
  // Idle and unary, so the offer is hoisted and the rail collapses.
  expect(button.hidden).toBe(true);
  expect(header.hidden).toBe(false);
  expect(header.title).toBe("Acquire this page · 10.1000/example");
  expect(header.getAttribute("aria-label")).toBe("Acquire this page · 10.1000/example");
  expect(button.title).toBe("Acquire this page · 10.1000/example");
  expect(button.getAttribute("aria-label")).toBe("Acquire this page · 10.1000/example");
  expect(button.getAttribute("aria-disabled")).toBe("false");
  expect(button.textContent).toBe("Acquire");
  button.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(calls).toBe(1);
  expect(button.disabled).toBe(false);
  expect(section?.hidden).toBe(false);
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe("papio daemon isn't reachable");
});

test("keeps a successfully queued acquisition disabled", async () => {
  const doc = popupDocument();
  renderPageAcquire(doc, async () => ({ job_id: "job_page_acquire_001" }));
  renderPageContext(doc, { url: "https://doi.org/10.1000/example", doi: "10.1000/example", tab_id: 1, tab_url: "https://doi.org/10.1000/example" }, []);

  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  button.click();
  await Promise.resolve();
  await Promise.resolve();

  expect(button.disabled).toBe(true);
  // No raw job id: the popup says whether the click landed, and the inbox owns
  // the durable identifier.
  expect(button.title).toBe("Added to papio");
  expect(button.getAttribute("aria-disabled")).toBe("true");
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe("Added to papio");
  expect(doc.getElementById("page-acquire-status")?.dataset.tone).toBe("success");
  expect(doc.getElementById("page-acquire-status")?.textContent).not.toContain("job_");
});

test("hides the header acquire action when the current page has no paper", () => {
  const doc = popupDocument();
  let calls = 0;
  renderPageAcquire(doc, async () => {
    calls += 1;
    return { job_id: "job_page_acquire_001" };
  });
  renderPageContext(doc, undefined, []);

  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  expect(button.hidden).toBe(true);
  expect(button.getAttribute("aria-disabled")).toBe("true");
  expect(doc.getElementById("page-acquire")?.hidden).toBe(true);
  expect(doc.getElementById("header-acquire-btn")?.hidden).toBe(true);
  button.click();
  expect(calls).toBe(0);
});

test("worker delivery feedback reaches the matching child PDF after storage drops its URL", async () => {
  const doc = popupDocument();
  const url = "https://pdf.sciencedirectassets.com/77/main.pdf?X-Amz-Signature=private-token";
  const message = "Choose Send this PDF in papio, then use the PDF viewer Download button.";
  Object.assign(globalThis, { chrome: { runtime: {
    sendMessage: async () => ({ ok: true, state: "failed", job_id: "job_child_pdf", message, url }),
  } } });
  const feedback = await readDeliveryFeedback({
    job_id: "job_child_pdf", initiated_at: 1, status: "failed", error: message,
  });
  renderPageAcquire(doc, async () => ({ error: "unused" }));
  renderPageContext(doc, { url, tab_url: url, tab_id: 77, kind: "pdf" }, [], feedback);
  expect(doc.getElementById("page-acquire")?.hidden).toBe(false);
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe(message);
  expect(doc.body.textContent).not.toContain("private-token");
  renderPageContext(doc, { url: "https://papers.example/other.pdf", tab_url: "https://papers.example/other.pdf", tab_id: 78, kind: "pdf" }, [], feedback);
  expect(doc.getElementById("page-acquire")?.hidden).toBe(true);
});

test("signed-viewer guidance survives worker sleep without arming a delivery", async () => {
  const doc = popupDocument();
  const url = "https://pdf.sciencedirectassets.com/77/main.pdf?X-Amz-Signature=private-token";
  const message = "Choose Send this PDF in papio, then use the PDF viewer Download button.";
  Object.assign(globalThis, { chrome: { runtime: {
    sendMessage: async () => ({ ok: true, state: "failed", job_id: "job_child_pdf", message }),
  } } });
  const feedback = await readDeliveryFeedback({
    job_id: "job_child_pdf", initiated_at: 1, status: "failed", error: message,
    page_identity: { tab_id: 77, nav_seq: 0, document_id: "pdf-77", source_url: "https://pdf.sciencedirectassets.com/77/main.pdf" },
  });
  renderPageAcquire(doc, async () => ({ error: "unused" }));
  renderPageContext(doc, { url, tab_url: url, tab_id: 77, kind: "pdf" }, [], feedback);
  expect(doc.getElementById("page-acquire")?.hidden).toBe(false);
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe(message);
  expect(doc.body.textContent).not.toContain("private-token");
  renderPageContext(doc, { url: "https://papers.example/other.pdf", tab_url: "https://papers.example/other.pdf", tab_id: 78, kind: "pdf" }, [], feedback);
  expect(doc.getElementById("page-acquire")?.hidden).toBe(true);
});

test("shows the PDF acquire icon with the PDF tooltip", () => {
  const doc = popupDocument();
  renderPageAcquire(doc, async () => ({ error: "unused" }), async () => ({ state: "sending", job_id: "job_1234567890abcdef" }));
  renderPageContext(
    doc,
    { url: "https://papers.example.edu/download/paper.pdf?download=1", kind: "pdf", tab_id: 17, tab_url: "https://papers.example.edu/download/paper.pdf?download=1" },
    [job({ job_id: "job_1234567890abcdef", tab_id: 17 })],
  );
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  // A live delivery job owns the rail's card; the offer itself is still one
  // clickable verb, so it is hoisted.
  expect(button.hidden).toBe(true);
  expect(header.hidden).toBe(false);
  expect(header.title).toBe("Send this PDF to papio");
  expect(button.title).toBe("Send this PDF to papio");
  expect(button.getAttribute("aria-label")).toBe("Send this PDF to papio");
  expect(button.textContent).toBe("Send PDF");
  expect(button.disabled).toBe(false);
  button.click();
});

test("Send PDF does not attach an Open pin job_id for a DOI-less unmatched tab", async () => {
  popupDocument();
  const sent: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      tabs: {
        query: async () => [{
          id: 77,
          url: "https://provider.example.edu/download/article.pdf",
          contentType: "application/pdf",
        }],
      },
      scripting: { executeScript: async () => { throw new Error("PDF viewer blocks scripting"); } },
      runtime: {
        sendMessage: async (message: unknown) => {
          sent.push(message);
          return { ok: true, state: "sending", message: "papio will identify this PDF from the file" };
        },
      },
    },
  });

  await expect(
    sendCurrentPDF({
      url: "https://provider.example.edu/download/article.pdf",
      kind: "pdf",
      tab_id: 77,
      tab_url: "https://provider.example.edu/download/article.pdf",
    }),
  ).resolves.toMatchObject({
    ok: true,
    state: "sending",
  });
  expect(sent).toEqual([{
    type: "papio.delivery.start",
    request: {
      tab_id: 77,
      url: "https://provider.example.edu/download/article.pdf",
    },
  }]);
});

test("pageDeliveryJob prefers tab then DOI", () => {
  const tabJob = job({
    job_id: "job_tab",
    tab_id: 11,
    status: "awaiting_download",
    expected: { doi: "10.1/tab" },
  });
  const doiJob = job({
    job_id: "job_doi",
    tab_id: 22,
    status: "awaiting_download",
    expected: { doi: "10.1/other" },
  });
  expect(pageDeliveryJob([tabJob, doiJob], { tab_id: 22 })).toBe(doiJob);
  // Same tab correlation wins over DOI uniqueness — find the tab first.
  expect(pageDeliveryJob([tabJob, doiJob], { tab_id: 11, doi: "10.1/other" })).toBe(tabJob);
  expect(pageDeliveryJob([doiJob], { doi: "10.1/other" })).toBe(doiJob);
  expect(pageDeliveryJob([doiJob], { tab_id: 99 })).toBeUndefined();
  expect(pageDeliveryJob([tabJob], { doi: "not-matching" })).toBeUndefined();
});
test("pageDeliveryJob normalizes DOI URL wrappers, labels, and case for routing", () => {
  const cases = [
    { page: "10.1000/url", expected: "https://doi.org/10.1000/url" },
    { page: "https://doi.org/10.1000/reversed", expected: "10.1000/reversed" },
    { page: "10.1000/dx", expected: "http://dx.doi.org/10.1000/dx" },
    { page: "http://dx.doi.org/10.1000/dx-reversed", expected: "10.1000/dx-reversed" },
    { page: "10.1000/labeled", expected: "  doi: 10.1000/labeled  " },
    { page: "10.1000/case", expected: "10.1000/CASE" },
  ];
  for (const [index, candidate] of cases.entries()) {
    const expected = job({
      job_id: `job-normalized-${index}`,
      expected: { doi: candidate.expected },
    });
    expect(pageDeliveryJob([expected], { doi: candidate.page })).toBe(expected);
  }
});

test("pageDeliveryJob preserves repeated DOI suffix slashes in both routing directions", () => {
  const doubledDOI = "10.48612//monograph-2025-2";
  const singleDOI = "10.48612/monograph-2025-2";
  const doubled = job({
    job_id: "job-doubled",
    expected: { doi: doubledDOI },
  });
  const single = job({
    job_id: "job-single",
    expected: { doi: singleDOI },
  });

  expect(pageDeliveryJob([doubled], { doi: doubledDOI })).toBe(doubled);
  expect(pageDeliveryJob([doubled], { doi: singleDOI })).toBeUndefined();
  expect(pageDeliveryJob([single], { doi: doubledDOI })).toBeUndefined();
  expect(pageDeliveryJob([single], { doi: singleDOI })).toBe(single);
});

test("pageDeliveryJob rejects a genuinely different DOI", () => {
  const expected = job({
    expected: { doi: "10.1000/expected" },
  });
  expect(pageDeliveryJob([expected], { doi: "10.1000/different" })).toBeUndefined();
});

test("does not send a DOI-less scraped page to the daemon", async () => {
  popupDocument();
  let messages = 0;
  Object.assign(globalThis, {
    chrome: {
      tabs: {
        // Binding validation re-reads the active tab, so the fake must answer
        // with the same tab id and byte-identical URL the binding carries.
        query: async () => [{ id: 1, url: "https://publisher.example.edu/article/42" }],
      },
      scripting: {
        executeScript: async () => [{
          result: { url: "https://publisher.example.edu/article/42", title: "A DOI-less page" },
        }],
      },
      runtime: {
        sendMessage: async () => {
          messages += 1;
          return { job_id: "job_page_acquire_001" };
        },
      },
    },
  });

  await expect(
    acquireCurrentPage({
      url: "https://publisher.example.edu/article/42",
      title: "A DOI-less page",
      tab_id: 1,
      tab_url: "https://publisher.example.edu/article/42",
    }),
  ).resolves.toEqual({ error: "no DOI found on this page" });
  expect(messages).toBe(0);
});

test("renders a live, honest status card for a local in-flight acquisition", () => {
  const doc = popupDocument();
  const now = Date.now();
  let openedInbox = 0;
  let openedTab = 0;
  renderPageContext(
    doc,
    { url: "https://doi.org/10.1000/example", doi: "10.1000/example", tab_id: 1, tab_url: "https://doi.org/10.1000/example" },
    [job({ expected: { title: "A paper in progress", doi: "doi:10.1000/example" }, status: "auth_pending" })],
    undefined,
    [{
      seq: 2,
      at: new Date(now - 11 * 60_000).toISOString(),
      job_id: "job-1",
      kind: "browser.handoff_offered",
      text: "Institution access handoff offered",
      title: "A paper in progress",
    }],
    {
      openInbox: async () => { openedInbox += 1; },
      goToTab: async () => { openedTab += 1; },
    },
  );

  // No dead control beside the live card: it stated this same job's standing,
  // less precisely, in a button nobody could press.
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  expect(button.hidden).toBe(true);
  expect(button.disabled).toBe(true);
  expect(button.getAttribute("aria-disabled")).toBe("true");
  expect(doc.getElementById("page-acquire")?.hidden).toBe(false);
  expect(doc.getElementById("page-acquire-live")?.hidden).toBe(false);
  expect(doc.getElementById("page-acquire-live-title")?.textContent).toBe("A paper in progress");
  const live = doc.getElementById("page-acquire-live-status") as HTMLElement;
  // The stall warning stays visible; the event that has not moved does not.
  expect(live.firstChild?.textContent).toBe("No progress for 11m · Waiting on you to sign in · 11m ago");
  expect(live.getAttribute("title")).toContain("last: Institution access handoff offered");
  expect(live.querySelector(".visually-hidden")?.textContent).toBe(
    " · last: Institution access handoff offered",
  );
  const inbox = doc.getElementById("page-acquire-open-inbox") as HTMLButtonElement;
  const tab = doc.getElementById("page-acquire-go-tab") as HTMLButtonElement;
  expect(tab.hidden).toBe(false);
  inbox.click();
  tab.click();
  expect(openedInbox).toBe(1);
  expect(openedTab).toBe(1);
});

// The rail is 330px wide and a DOI is 25 characters of punctuation. The label
// has always gone through shortAcquireLabel, which truncates it; this pins the
// contract, so a future label built without setAcquireButton cannot quietly put
// an identifier back on the surface, and no future shortening can take the DOI
// out of the accessible name while it is the thing the button acts on. It holds
// for the hoisted control too: an icon's accessible name is the only place the
// researcher can still learn what the click will act on.
test("no surface draws a DOI and neither control drops it from the accessible name", () => {
  const doc = popupDocument();
  const doi = "10.1177/15480518221144895";
  renderPageContext(
    doc,
    { url: `https://doi.org/${doi}`, doi, tab_id: 1, tab_url: `https://doi.org/${doi}` },
    [],
  );
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(header.hidden).toBe(false);
  expect(button.hidden).toBe(true);
  expect(button.disabled).toBe(false);
  expect(button.textContent).toBe("Acquire");
  expect(doc.getElementById("current-page-actions")?.textContent).not.toContain(doi);
  expect(header.textContent).not.toContain(doi);
  // One hover and one accessible name away, in full, on both.
  for (const el of [button, header]) {
    expect(el.getAttribute("title")).toBe(`Acquire this page · ${doi}`);
    expect(el.getAttribute("aria-label")).toBe(`Acquire this page · ${doi}`);
  }
});
test("scopes live auth-pending warmth to its demanded resolver origin", () => {
  const now = Date.now();
  const originA = "https://resolver-a.example.edu";
  const originB = "https://resolver-b.example.edu";
  const liveJob = job({
    job_id: "job-b",
    status: "auth_pending",
    expected: { title: "Paper B", doi: "10.1000/paper-b" },
  });
  const originSnapshot = (origin: string, warm: boolean) => ({
    origin,
    authenticated: warm,
    verdict: warm ? ("in" as const) : ("out" as const),
    probeSource: warm ? ("live_tab" as const) : ("none" as const),
    lastProbeOutcome: warm ? ("markers" as const) : ("no_markers" as const),
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: warm,
    pausedForReauth: false,
    lastProbeAt: now,
    dirtySince: null,
  });
  const session = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    verdict: "in" as const,
    probeSource: "live_tab" as const,
    lastProbeOutcome: "markers" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: true,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: originA,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemandComplete: true,
    authDemand: [{ job_id: liveJob.job_id, origin: originB }],
    origins: [originSnapshot(originA, true), originSnapshot(originB, false)],
  };
  const activity = [{
    seq: 1,
    at: new Date(now).toISOString(),
    job_id: liveJob.job_id,
    kind: "browser.auth_pending" as const,
    text: "Waiting on you to sign in",
  }];
  const page = { url: "https://doi.org/10.1000/paper-b", doi: "10.1000/paper-b", tab_id: 1, tab_url: "https://doi.org/10.1000/paper-b" };

  expect(sessionWarmForJob(session, liveJob.job_id)).toBe(false);
  const waitingDoc = popupDocument();
  renderPageContext(waitingDoc, page, [liveJob], undefined, activity, {}, session);
  expect(waitingDoc.getElementById("page-acquire-live-status")?.textContent).toContain(
    "Waiting on you to sign in",
  );
  expect(waitingDoc.getElementById("page-acquire-live-status")?.textContent).not.toContain("Signed in");

  const warmB = {
    ...session,
    origins: [originSnapshot(originA, false), originSnapshot(originB, true)],
  };
  expect(sessionWarmForJob(warmB, liveJob.job_id)).toBe(true);
  const signedInDoc = popupDocument();
  renderPageContext(signedInDoc, page, [liveJob], undefined, activity, {}, warmB);
  expect(signedInDoc.getElementById("page-acquire-live-status")?.textContent).toContain("Signed in");

  const { authDemand: _dropped, authDemandComplete: _oldWorker, ...legacySession } = session;
  expect(sessionWarmForJob(legacySession, liveJob.job_id, true)).toBe(true);
  expect(sessionWarmForJob({ ...legacySession, authDemandComplete: true }, liveJob.job_id, true)).toBe(false);
});
test("demanded warmth requires one exact fresh authenticated non-checking snapshot", () => {
  const now = Date.now();
  const origin = "https://resolver.example.edu";
  const warmSnapshot = {
    origin,
    authenticated: true,
    verdict: "in" as const,
    probeSource: "live_tab" as const,
    lastProbeOutcome: "markers" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: true,
    pausedForReauth: false,
    lastProbeAt: now,
    dirtySince: null,
  };
  const session = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    verdict: "in" as const,
    probeSource: "live_tab" as const,
    lastProbeOutcome: "markers" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: true,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: origin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemandComplete: true,
    authDemand: [{ job_id: "demanded-job", origin }],
    origins: [warmSnapshot],
  };

  expect(sessionWarmForJob(session, "demanded-job")).toBe(true);
  expect(sessionWarmForJob({ ...session, origins: [] }, "demanded-job")).toBe(false);
  expect(
    sessionWarmForJob(
      { ...session, origins: [{ ...warmSnapshot, checking: true }] },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      { ...session, origins: [{ ...warmSnapshot, authenticated: false }] },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      {
        ...session,
        origins: [{ ...warmSnapshot, hostPermission: "required" as const }],
      },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      {
        ...session,
        origins: [
          {
            ...warmSnapshot,
            lastProbeOutcome: "no_tab" as const,
            lastProbeAt: now + 1,
          },
        ],
      },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      {
        ...session,
        authDemand: [
          { job_id: "demanded-job", origin },
          { job_id: "demanded-job", origin },
        ],
      },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      {
        ...session,
        authDemand: [
          { job_id: "demanded-job", origin },
          { job_id: "demanded-job", origin: "https://other-resolver.example.edu" },
        ],
      },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      { ...session, origins: [{ ...warmSnapshot, lastVerdictAt: now - 10 * 60 * 1000 - 1 }] },
      "demanded-job",
    ),
  ).toBe(false);
  expect(
    sessionWarmForJob(
      { ...session, origins: [{ ...warmSnapshot, lastVerdictAt: now + 60_000 }] },
      "demanded-job",
    ),
  ).toBe(false);
  const futureSnapshot = { ...warmSnapshot, lastVerdictAt: now + 60_000 };
  expect(
    deriveSessionCardState({
      ...session,
      ...futureSnapshot,
      resolverOrigin: origin,
    }).action,
  ).toBe("signin");
  expect(
    deriveSessionRows({ ...session, origins: [futureSnapshot] })[0]?.action,
  ).toBe("signin");
});



test("merges auth-pending paper rows into the institution session card", async () => {
  const doc = popupDocument();
  const requests: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async (message: unknown) => {
          requests.push(message);
          return { ok: true, opened: true };
        },
      },
    },
  });

  renderNeedsAttention(doc, [
    job({
      status: "auth_pending",
      expected: { title: "A paper awaiting institutional access", doi: "10.1000/example" },
    }),
  ]);

  const session = doc.getElementById("institution-session");
  const waiting = doc.getElementById("institution-session-waiting");
  expect(session?.hidden).toBe(false);
  expect(waiting?.hidden).toBe(false);
  // One row states itself: its own button says Focus and the card heading
  // already says Institution session.
  expect(doc.getElementById("institution-session-waiting-heading")?.hidden).toBe(true);
  expect(waiting?.querySelector(".institution-session-waiting-title")?.textContent).toBe(
    "A paper awaiting institutional access",
  );
  expect(doc.getElementById("needs-you-section")?.hidden).toBe(true);
  const button = waiting?.querySelector("button") as HTMLButtonElement;
  expect(button.textContent).toBe("Focus");
  button.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(requests).toEqual([{ type: OPEN_HANDOFF_MESSAGE, request: { job_id: "job-1" } }]);
  expect(button.textContent).toBe("Focus");
  renderNeedsAttention(doc, []);
  expect(waiting?.hidden).toBe(true);
  expect(session?.hidden).toBe(true);
});

test("a cold institutional handoff renders an explicit Open action", async () => {
  const doc = popupDocument();
  const opened: string[] = [];
  renderNeedsAttention(
    doc,
    [
      job({
        job_id: "job-cold-institution",
        tab_id: -1,
        status: "queued",
        requires_auth: true,
        engagement_required: true,
        expected: { title: "A paper needing institutional access" },
      }),
    ],
    [],
    async (jobID) => {
      opened.push(jobID);
    },
  );

  const waiting = doc.getElementById("institution-session-waiting");
  expect(waiting?.hidden).toBe(false);
  // A sub-heading above a single row whose button says Open restates the row.
  const heading = doc.getElementById("institution-session-waiting-heading");
  expect(heading?.hidden).toBe(true);
  expect(heading?.textContent).toBe("Open institutional access");
  const button = waiting?.querySelector("button") as HTMLButtonElement;
  expect(button.textContent).toBe("Open");
  button.click();
  expect(button.textContent).toBe("Opening…");
  await Promise.resolve();
  await Promise.resolve();
  expect(opened).toEqual(["job-cold-institution"]);
  expect(button.disabled).toBe(false);
  expect(button.textContent).toBe("Open");
});

// Measured live 2026-09-24: eight papers whose sign-in tabs the drive timeout
// had closed stayed auth_pending without engagement_required, and the popup
// listed every one of them under Focus with no tab to focus.
test("a sign-in paper whose tab is gone offers Open, not Focus", () => {
  const doc = popupDocument();
  renderNeedsAttention(
    doc,
    [
      job({
        job_id: "job-timed-out-sign-in",
        tab_id: -1,
        status: "auth_pending",
        requires_auth: true,
        expected: { title: "A paper whose sign-in timed out" },
      }),
      job({ job_id: "job-live-sign-in", status: "auth_pending", requires_auth: true }),
    ],
    [],
    async () => {},
  );

  const heading = doc.getElementById("institution-session-waiting-heading");
  expect(heading?.textContent).toBe("Open institutional access");
  const labels = [...doc.querySelectorAll(".institution-session-waiting-row button")].map(
    (button) => button.textContent,
  );
  expect(labels).toEqual(["Open", "Focus"]);
});

test("a cold engagement failure displays its structured reason", async () => {
  const doc = popupDocument();
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async () => ({
          ok: false,
          error: {
            code: "missing_claim",
            message: "The handoff is missing institution identity metadata",
          },
        }),
      },
    },
  });
  renderNeedsAttention(doc, [
    job({
      job_id: "job-cold-invalid",
      tab_id: -1,
      status: "queued",
      requires_auth: true,
      engagement_required: true,
    }),
  ]);

  const waiting = doc.getElementById("institution-session-waiting");
  const button = waiting?.querySelector("button") as HTMLButtonElement;
  button.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(button.textContent).toBe("Try again");
  const failure = waiting?.querySelector(".institution-session-waiting-status") as HTMLElement;
  expect(failure.hidden).toBe(false);
  expect(failure.textContent).toBe("The handoff is missing institution identity metadata");
});

test("a waiting_for_session paper renders no Focus action and distinct copy, unlike a plain auth_pending paper", () => {
  const doc = popupDocument();
  const focused: string[] = [];
  renderNeedsAttention(
    doc,
    [
      job({
        job_id: "job-own-signin",
        status: "auth_pending",
        expected: { title: "Waiting on my own sign-in" },
      }),
      job({
        job_id: "job-waiting-sibling",
        status: "auth_pending",
        waiting_for_session: true,
        expected: { title: "Deferring to a sibling paper" },
      }),
    ],
    [],
    async (jobID) => {
      focused.push(jobID);
    },
  );

  const rows = doc.querySelectorAll(".institution-session-waiting-row");
  expect(rows).toHaveLength(2);
  // Two rows are a group, so the sub-heading earns its line back.
  const groupHeading = doc.getElementById("institution-session-waiting-heading");
  expect(groupHeading?.hidden).toBe(false);
  expect(groupHeading?.textContent).toBe("Waiting on your sign-in");

  const ownRow = rows[0] as HTMLElement;
  expect(ownRow.querySelector(".institution-session-waiting-title")?.textContent).toBe(
    "Waiting on my own sign-in",
  );
  const ownButton = ownRow.querySelector("button") as HTMLButtonElement;
  expect(ownButton.textContent).toBe("Focus");
  const ownStatus = ownRow.querySelector(".institution-session-waiting-status") as HTMLElement;
  expect(ownStatus.hidden).toBe(true);
  expect(ownStatus.textContent).toBe("");
  ownButton.click();
  expect(focused).toEqual(["job-own-signin"]);

  const waitingRow = rows[1] as HTMLElement;
  expect(waitingRow.querySelector(".institution-session-waiting-title")?.textContent).toBe(
    "Deferring to a sibling paper",
  );
  expect(waitingRow.querySelector("button")).toBeNull();
  expect(waitingRow.querySelector(".institution-session-waiting-status")?.textContent).toBe(
    "Waiting for the institution sign-in — another paper's tab is at the login page",
  );
});

test("uses a DOI then job id when an awaiting sign-in has no paper title", () => {
  const doc = popupDocument();
  renderNeedsAttention(
    doc,
    [
      job({ job_id: "job-with-doi", status: "auth_pending", expected: { doi: "10.1000/fallback" } }),
      job({ job_id: "job-without-identity", status: "auth_pending" }),
    ],
    [],
    async () => {},
  );

  const labels = Array.from(doc.querySelectorAll(".institution-session-waiting-title")).map(
    (paper) => paper.textContent,
  );
  expect(labels).toEqual(["10.1000/fallback", "job-without-identity"]);
});
test("surfaces a blocked security check with a go-to-tab action", async () => {
  const doc = popupDocument();
  const focused: string[] = [];
  renderNeedsAttention(
    doc,
    [job({ job_id: "job-challenge", status: "auth_pending", challenge_blocked: true, challenge_host: "ScienceDirect.com" })],
    [],
    async (jobID) => {
      focused.push(jobID);
    },
  );

  const section = doc.getElementById("needs-you-section");
  expect(section?.hidden).toBe(false);
  expect(doc.getElementById("institution-session-waiting")?.hidden).toBe(true);
  // The heading names where these blockers live and never renames itself per
  // kind; ADR-0023 keeps "Needs you" for the daemon's own turns.
  expect(doc.getElementById("needs-you-heading")?.textContent).toBe("Do this in the browser");
  expect(section?.querySelector(".needs-you-paper")?.textContent).toBe(
    "Security check — sciencedirect.com",
  );
  // One ask = one row: the reason is NOT restated on the row. It is the one
  // reassurance that stops someone closing the tab early, so it stays visible
  // exactly once, as the section message, and the control describes itself from
  // there instead of repeating it on hover.
  const message = doc.getElementById("needs-you-message") as HTMLElement;
  expect(message.hidden).toBe(false);
  expect(message.textContent).toBe("Solve the check in the open tab — papio resumes on its own.");
  expect(
    Array.from(section?.querySelectorAll(".needs-you-item p") ?? [])
      .filter((node): node is HTMLElement => node instanceof HTMLElement && !node.hidden)
      .map((node) => node.textContent),
  ).toEqual(["Security check — sciencedirect.com"]);
  const button = section?.querySelector("#needs-you-list button") as HTMLButtonElement;
  expect(button.getAttribute("aria-describedby")).toBe("needs-you-message");
  expect(button.getAttribute("title")).toBeNull();
  expect(button.textContent).toBe("Open tab");
  button.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(focused).toEqual(["job-challenge"]);
});


test("surfaces each blocked provider host once with a one-click grant", async () => {
  const doc = popupDocument();
  const granted: string[] = [];
  renderNeedsAttention(
    doc,
    [],
    ["journals.sagepub.com", "JOURNALS.SAGEPUB.COM", "www.sciencedirect.com"],
    async () => {},
    [],
    async () => {},
    async (host) => {
      granted.push(host);
      return true;
    },
  );

  const section = doc.getElementById("needs-you-section");
  expect(section?.hidden).toBe(false);
  expect(doc.getElementById("needs-you-heading")?.textContent).toBe("Do this in the browser");
  expect(doc.getElementById("needs-you-message")?.textContent).toBe("2 things to clear here");
  expect(doc.getElementById("needs-you-more-sites")?.textContent).toContain("Review access for 2 sites");
  expect(Array.from(section?.querySelectorAll(".needs-you-paper") ?? []).map((item) => item.textContent)).toEqual([
    "journals.sagepub.com",
    "www.sciencedirect.com",
  ]);
  const buttons = Array.from(section?.querySelectorAll(".needs-you-item button") ?? []) as HTMLButtonElement[];
  expect(buttons.map((button) => button.textContent)).toEqual(["Allow", "Allow"]);
  buttons[0]?.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(granted).toEqual(["journals.sagepub.com"]);
  // The button keeps naming its action; the outcome lives in the row's own
  // persistent, non-live result so a rerender cannot erase it.
  expect(buttons[0]?.textContent).toBe("Allow");
  const result = section?.querySelectorAll(".popup-result")[0] as HTMLElement | undefined;
  expect(result?.textContent).toBe("Allowed");
  expect(result?.dataset.tone).toBe("success");
  expect(result?.getAttribute("aria-live")).toBeNull();
  expect(doc.getElementById("popup-operation-status")?.textContent).toBe("Allowed");
});

// One ask = one row. A lone row is fully stated by its own title and its own
// button, so a section message above it can only restate it. The explanation
// moves onto the control it explains — on hover, and, because a bare `title` is
// neither a keyboard nor a screen-reader path, as a description that is in the
// accessibility tree and not in the layout.
test("a lone blocked source drops the section message and describes its own control", () => {
  const doc = popupDocument();
  renderNeedsAttention(
    doc,
    [],
    ["journals.sagepub.com"],
    async () => {},
    [],
    async () => {},
    async () => true,
  );
  const message = doc.getElementById("needs-you-message") as HTMLElement;
  expect(message.hidden).toBe(true);
  expect(message.textContent).toBe("");
  const rows = Array.from(doc.querySelectorAll("#needs-you-list .needs-you-item"));
  expect(rows).toHaveLength(1);
  const row = rows[0] as HTMLElement;
  expect(row.querySelector(".needs-you-paper")?.textContent).toBe("journals.sagepub.com");
  // The row draws exactly one line of prose: its own title.
  expect(
    Array.from(row.querySelectorAll("p"))
      .filter((node) => !node.hidden)
      .map((node) => node.textContent),
  ).toEqual(["journals.sagepub.com"]);
  const reason = "papio needs your permission to reach this source.";
  const button = row.querySelector("button") as HTMLButtonElement;
  expect(button.textContent).toBe("Allow");
  expect(button.getAttribute("title")).toBe(reason);
  const described = doc.getElementById(button.getAttribute("aria-describedby") ?? "");
  expect(described?.textContent).toBe(reason);
  // Read once, as the description; display:none keeps it out of the layout and
  // out of the reading order.
  expect(described?.hidden).toBe(true);
});

test("the popup does not infer a missing grant from an unavailable live permission check", () => {
  const doc = popupDocument();
  renderNeedsAttention(doc, [], ["papers.example"], undefined, [], undefined, undefined, [], null);
  const button = doc.querySelector<HTMLButtonElement>("#needs-you-list button")!;
  expect(button.textContent).toBe("Settings");
  expect(button.title).toContain("Could not check site access");
});

test("a popup restore requests only the lost host during the click and checks effective access", async () => {
  const doc = popupDocument();
  const host = "www.sciencedirect.com";
  const requested: string[][] = [];
  Object.assign(globalThis, {
    chrome: {
      permissions: {
        request: async ({ origins }: { origins: string[] }) => {
          requested.push(origins);
          return true;
        },
        contains: async () => false,
      },
    },
  });
  renderNeedsAttention(doc, [], [host, "waiting.example", "covered.press.example", "bad.example/path"],
    undefined, [], undefined, undefined, [], {
      observed: new Set([host, "covered.press.example"]), missing: new Set([`https://${host}/*`, "https://waiting.example/*"]),
    });
  const buttons = Array.from(doc.querySelectorAll<HTMLButtonElement>("#needs-you-list .needs-you-item button"));
  expect(buttons.map((button) => button.textContent)).toEqual(["Restore", "Allow"]);
  expect(buttons[0]!.title).toContain("Previously allowed");
  expect(requested).toEqual([]);
  buttons[0]!.click();
  expect(requested).toEqual([[`https://${host}/*`]]);
  await flushMicrotasks();
  expect(doc.querySelector("#needs-you-list .popup-result")?.textContent).toContain("Not allowed");
  expect(buttons[0]!.disabled).toBe(false);
});

test("provider grant requests the exact normalized https origin and rejects paths", async () => {
  const requested: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      permissions: {
        request: async (permission: unknown) => {
          requested.push(permission);
          return true;
        },
        contains: async () => true,
      },
    },
  });

  expect(await grantProviderAccess(" Journals.SAGEPUB.COM ")).toBe(true);
  expect(await grantProviderAccess("journals.sagepub.com/redirect")).toBe(false);
  expect(await grantProviderAccess("*")).toBe(false);
  expect(await grantProviderAccess("*.example.org")).toBe(false);
  expect(requested).toEqual([{ origins: ["https://journals.sagepub.com/*"] }]);
});

test("a first popup grant cannot add a PDF delivery wildcard to the named site", async () => {
  const requested: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      permissions: {
        request: async (permission: unknown) => {
          requested.push(permission);
          return true;
        },
        contains: async () => true,
      },
    },
  });

  expect(await grantProviderAccess("www.sciencedirect.com")).toBe(true);
  expect(requested).toEqual([{ origins: ["https://www.sciencedirect.com/*"] }]);
});

test("a first grant the browser did not apply is not reported as allowed", async () => {
  Object.assign(globalThis, {
    chrome: { permissions: { request: async () => true, contains: async () => false } },
  });
  expect(await grantProviderAccess("journals.sagepub.com")).toBe(false);
});

test("a paper blocked on site access names itself on the grant, not in the sign-in list", () => {
  const doc = popupDocument();
  renderNeedsAttention(
    doc,
    [
      job({
        job_id: "blocked",
        status: "queued",
        engagement_required: true,
        parked_with_tab: true,
        blocked_provider_host: "journals.sagepub.com",
        expected: { title: "A blocked paper" },
      }),
      // A real sign-in still needs its own row beside the grant.
      job({
        job_id: "both",
        status: "auth_pending",
        blocked_provider_host: "proxy.example.edu",
        expected: { title: "A sign-in paper" },
      }),
    ],
    // The first three sites no longer hold up a paper.
    ["old-a.example", "old-b.example", "old-c.example", "journals.sagepub.com", "proxy.example.edu"],
  );
  const rows = Array.from(doc.querySelectorAll("#needs-you-list .needs-you-item"));
  expect(rows.map((row) => row.querySelector(".needs-you-paper")?.textContent)).toEqual([
    "journals.sagepub.com", "proxy.example.edu", "old-a.example",
  ]);
  expect(rows[0]?.querySelector(".needs-you-detail")?.textContent).toBe("Needed for: A blocked paper");
  expect(rows[2]?.querySelector(".needs-you-detail")).toBeNull();
  const signIns = Array.from(doc.querySelectorAll(".institution-session-waiting-title"));
  expect(signIns.map((node) => node.textContent)).toEqual(["A sign-in paper"]);
});

test("a refusal after a repaint reaches the visible row and leaves it ready to retry", async () => {
  const doc = popupDocument();
  const { promise, resolve } = Promise.withResolvers<boolean>();
  const render = (): void =>
    renderNeedsAttention(doc, [], ["a-b.example", "a.b.example"], undefined, [], undefined, () => promise);
  render();
  doc.querySelector<HTMLButtonElement>("#needs-you-list button")!.click();
  render();
  (doc.activeElement as HTMLElement | null)?.blur();
  resolve(false);
  await flushMicrotasks();
  const rows = Array.from(doc.querySelectorAll("#needs-you-list .needs-you-item"));
  const button = rows[0]!.querySelector("button")!;
  expect(button.disabled).toBe(false);
  expect(button.textContent).toBe("Allow");
  expect(doc.activeElement).toBe(button);
  expect(rows[0]!.querySelector(".popup-result")?.textContent).toContain("Not allowed");
  expect(rows[1]!.querySelector<HTMLElement>(".popup-result")?.hidden).toBe(true);
});

test("the current paper says it waits for site access only while the site is still blocked", () => {
  const doc = popupDocument();
  const page = { ...binding(), doi: "10.1234/blocked" };
  const blockedJob = job({ blocked_provider_host: "journals.sagepub.com", expected: { doi: "10.1234/blocked" } });
  const standing = (blockedProviderHosts: string[]): string | null | undefined => {
    renderPageContext(doc, page, [blockedJob], undefined, [], {}, false, { blockedProviderHosts });
    return doc.getElementById("page-acquire-live-status")?.textContent;
  };
  expect(standing(["journals.sagepub.com"])).toBe("Waiting for access to journals.sagepub.com");
  expect(standing([])).not.toContain("access to");
});

test("opens the singleton inbox through the broker when it acknowledges", async () => {
  const requests: unknown[] = [];
  const created: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      runtime: { sendMessage: async (message: unknown) => { requests.push(message); return { opened: true }; } },
      tabs: { create: async (options: unknown) => { created.push(options); } },
    },
  });

  await openInbox();
  expect(requests).toEqual([{ type: OPEN_INBOX_MESSAGE }]);
  expect(created).toEqual([]);
});

test("falls back to a direct inbox tab when the broker does not answer", async () => {
  const doc = popupDocument();
  const created: unknown[] = [];
  let closed = 0;
  const { promise: dismissed, resolve: onClose } = Promise.withResolvers<void>();
  Object.assign(globalThis, {
    chrome: {
      runtime: { sendMessage: async () => undefined },
      tabs: { create: async (options: unknown) => { created.push(options); } },
    },
    window: { close: () => { closed += 1; onClose(); } },
  });
  wireInboxLauncher(doc);

  (doc.getElementById("open-inbox-btn") as HTMLButtonElement).click();
  await dismissed;
  expect(created).toEqual([{ url: "dist/inbox.html" }]);
  // The popup dismisses itself once the inbox is open (Firefox keeps it open otherwise).
  expect(closed).toBe(1);
});

test("renderImpactSummary fills the impact card with real values", () => {
  const doc = popupDocument();
  renderImpactSummary(doc, { acquired_total: 42, failed_total: 14 });

  expect(doc.getElementById("impact-summary")?.hidden).toBe(false);
  // Both figures are measured: 42 acquired jobs, 42 of 56 finished jobs succeeded.
  expect(doc.getElementById("impact-acquired")?.textContent).toBe("42");
  expect(doc.getElementById("impact-success-rate")?.textContent).toBe("75%");
});

test("the impact footer is one measured line — never an invented time saved", () => {
  const doc = popupDocument();
  renderImpactSummary(doc, { acquired_total: 42, failed_total: 14 });

  // papio measures counts, not clocks: no estimated-time-saved figure, ETA, or
  // acquisition-progress percentage may return to this footer under any wording.
  expect(doc.getElementById("impact-time-saved")).toBeNull();
  const section = doc.getElementById("impact-summary") as HTMLElement;
  expect(section.textContent).not.toMatch(/saved|hours?\b|\bh\b|minutes|remaining|eta/i);
  // One line, one link. The heading and the two-cell metric grid are gone.
  expect(section.querySelector("h2")).toBeNull();
  expect(section.querySelectorAll(".impact-metric")).toHaveLength(0);
  expect(doc.getElementById("impact-header")).toBeNull();
  expect(section.querySelector(".impact-line")?.textContent?.replace(/\s+/g, " ").trim()).toBe(
    "42 acquired · 75% success",
  );
  expect(doc.getElementById("view-history-btn")?.textContent).toBe("View history");
  expect(doc.getElementById("view-history-btn")?.parentElement).toBe(section);
});

test("renderImpactSummary hides the impact card when stats are unavailable", () => {
  const doc = popupDocument();
  // Force it visible first so hiding it is a real assertion, not a no-op
  // against popup.html's default hidden state.
  (doc.getElementById("impact-summary") as HTMLElement).hidden = false;

  renderImpactSummary(doc, null);

  expect(doc.getElementById("impact-summary")?.hidden).toBe(true);
});

test("refreshImpactSummary populates the impact card from a daemon stats reply", async () => {
  const doc = popupDocument();
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async () => ({
          ok: true,
          stats: {
            generated_at: "2026-07-25T08:00:00Z",
            acquired_total: 42,
            failed_total: 14,
            handoffs_required: 9,
            access: { open_access: 18, institutional: 20, licensed_api: 3, other: 1 },
            series: [],
          },
        }),
      },
    },
  });

  await refreshImpactSummary(doc);

  expect(doc.getElementById("impact-summary")?.hidden).toBe(false);
  expect(doc.getElementById("impact-acquired")?.textContent).toBe("42");
  expect(doc.getElementById("impact-success-rate")?.textContent).toBe("75%");
});

test("refreshImpactSummary hides the impact card when the daemon cannot serve stats", async () => {
  const doc = popupDocument();
  (doc.getElementById("impact-summary") as HTMLElement).hidden = false;
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async () => ({ ok: false, error: { code: "timeout", message: "no reply" } }),
      },
    },
  });

  await refreshImpactSummary(doc);

  expect(doc.getElementById("impact-summary")?.hidden).toBe(true);
});

test("history launcher opens the manifest-derived history page and closes the popup", async () => {
  const doc = popupDocument();
  const created: unknown[] = [];
  let closed = 0;
  const { promise: dismissed, resolve: onClose } = Promise.withResolvers<void>();
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        // A relocated popup page (not the dist/popup.html default) proves the
        // history URL is derived from the manifest and not a hardcoded
        // sibling literal: pre-fix code always opened "dist/history.html"
        // regardless of where the manifest actually declares the popup.
        getManifest: () => ({ action: { default_popup: "dist/ui/popup.html" } }),
        getURL: (path: string) => path,
      },
      tabs: { create: async (options: unknown) => { created.push(options); } },
    },
    window: { close: () => { closed += 1; onClose(); } },
  });
  wireHistoryLauncher(doc);

  (doc.getElementById("view-history-btn") as HTMLButtonElement).click();
  await dismissed;
  expect(created).toEqual([{ url: "dist/ui/history.html" }]);
  expect(closed).toBe(1);
});

// A rejected tabs.create used to escape as an unhandled rejection: the history
// page never opened and the popup said nothing at all.
test("history launcher keeps the popup open and announces a failed tab creation", async () => {
  const doc = popupDocument();
  let closed = 0;
  let rejection: Promise<unknown> | undefined;
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        getManifest: () => ({ action: { default_popup: "dist/popup.html" } }),
        getURL: (path: string) => path,
      },
      // The launcher registers its rejection handler on this exact promise
      // before the test awaits it, so awaiting the settled rejection is enough
      // to observe the handler's effect. No timer, no guessed delay.
      tabs: {
        create: () => {
          rejection = Promise.reject(new Error("Tab creation blocked"));
          return rejection;
        },
      },
    },
    window: { close: () => { closed += 1; } },
  });
  wireHistoryLauncher(doc);

  (doc.getElementById("view-history-btn") as HTMLButtonElement).click();
  await rejection?.catch(() => undefined);
  expect(closed).toBe(0);
  expect((doc.getElementById("popup-operation-status") as HTMLElement).textContent).toBe("Tab creation blocked");
});

test("Enter invokes the primary acquisition action", async () => {
  const doc = popupDocument();
  let calls = 0;
  renderPageAcquire(doc, async () => {
    calls += 1;
    return { job_id: "job_page_acquire_001" };
  });
  wirePrimaryShortcut(doc);
  renderPageContext(doc, { url: "https://doi.org/10.1000/example", doi: "10.1000/example", tab_id: 1, tab_url: "https://doi.org/10.1000/example" }, []);

  doc.dispatchEvent(new doc.defaultView!.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
  await Promise.resolve();
  await Promise.resolve();
  expect(calls).toBe(1);
});

test("keeps the informed-consent guidance available", () => {
  const doc = popupDocument();
  const choices: string[] = [];
  renderTermsConsent(doc, [job({ needs_terms_consent: true })], undefined, (choice) => choices.push(choice));

  expect(doc.getElementById("terms-consent")?.hidden).toBe(false);
  (doc.getElementById("terms-consent-enable") as HTMLButtonElement).click();
  expect(choices).toEqual(["accept"]);
});

test("settings cog opens the options page and closes the popup", () => {
  const doc = popupDocument();
  let opened = 0;
  let closed = 0;
  Object.assign(globalThis, {
    chrome: { runtime: { openOptionsPage: () => { opened += 1; return Promise.resolve(); } } },
    window: { close: () => { closed += 1; } },
  });
  wireSettings(doc);
  const button = doc.getElementById("settings-btn") as unknown as HTMLButtonElement;
  button.click();
  expect(opened).toBe(1);
  expect(closed).toBe(1);
});

test("renders a one-click library grant for ungranted resolvers", () => {
  const doc = popupDocument();
  const grants: string[][] = [];
  renderResolverGrants(doc, ["https://onesearch.library.example.edu"], (origins) => grants.push(origins));

  const section = doc.getElementById("resolver-grant");
  expect(section?.hidden).toBe(false);
  expect(section?.textContent).toContain("onesearch.library.example.edu");
  const button = section?.querySelector("button") as HTMLButtonElement | null;
  expect(button?.textContent).toBe("Allow library access");

  button?.click();
  expect(grants).toEqual([["https://onesearch.library.example.edu"]]);
  expect(button?.disabled).toBe(true);
});

test("hides the library grant prompt when every resolver is granted", () => {
  const doc = popupDocument();
  renderResolverGrants(doc, [], () => {});
  const section = doc.getElementById("resolver-grant");
  expect(section?.hidden).toBe(true);
  expect(section?.children.length).toBe(0);
});

// --- page probe + shared extraction ---------------------------------------
// SAGE (Atypon) abstract pages carry no citation_doi; the chain must fall back
// through publication_doi, dc.Identifier[scheme=doi], and the URL path. The
// injected harvester decides nothing, so these exercise the composed path the
// popup actually runs: harvest in page scope, extract in extension scope.

function pageDOI(): string | undefined {
  return extractPageDOI(collectPageMetadata().probe);
}

function pageDocument(html: string, href: string): void {
  const window = new Window({ url: href });
  window.document.write(html);
  Object.assign(globalThis, { document: window.document, location: new URL(href) });
}

test("collectPageMetadata prefers citation_doi when present", () => {
  pageDocument(
    `<html><head><meta name="citation_doi" content=" 10.1002/prefer "><meta name="publication_doi" content="10.9999/wrong"><meta name="citation_title" content="Preferred"></head></html>`,
    "https://onlinelibrary.wiley.com/doi/10.1002/prefer",
  );
  const page = collectPageMetadata();
  expect(pageDOI()).toBe("10.1002/prefer");
  expect(page.title).toBe("Preferred");
});

test("collectPageMetadata reads SAGE publication_doi and dc.Identifier", () => {
  pageDocument(
    `<html><head><meta name="dc.Identifier" scheme="publisher-id" content="10.1177_1071181319631264"><meta name="dc.Identifier" scheme="doi" content="10.1177/1071181319631264"><title>Trust Engineering</title></head></html>`,
    "https://journals.sagepub.com/doi/abs/10.1177/1071181319631264",
  );
  expect(pageDOI()).toBe("10.1177/1071181319631264");

  pageDocument(
    `<html><head><meta name="publication_doi" content="10.1177/1071181319631264"></head></html>`,
    "https://journals.sagepub.com/doi/abs/10.1177/1071181319631264",
  );
  expect(pageDOI()).toBe("10.1177/1071181319631264");
});

test("collectPageMetadata falls back to a DOI-shaped URL path", () => {
  pageDocument(
    `<html><head><title>Bare page</title></head></html>`,
    "https://journals.sagepub.com/doi/abs/10.1177/1071181319631264?journalCode=pro",
  );
  expect(pageDOI()).toBe("10.1177/1071181319631264");
});

test("collectPageMetadata reports no DOI on DOI-less pages", () => {
  pageDocument(
    `<html><head><title>News article</title></head></html>`,
    "https://example.com/news/story-42",
  );
  expect(pageDOI()).toBeUndefined();
  const page = collectPageMetadata();
  expect(page.title).toBe("News article");
});

test("collectPageMetadata classifies a JSTOR stable landing as its documented DOI", () => {
  const fixture = readFileSync(new URL("../fixtures/jstor/success.html", import.meta.url), "utf8")
    .replaceAll("2095101", "20183234");
  pageDocument(fixture, "https://www.jstor.org/stable/20183234");
  expect(pageDOI()).toBe("10.2307/20183234");
});

test("collectPageMetadata finds a DOI in visible body text after metadata and links", () => {
  pageDocument(
    `<html><head><title>Visible paper</title></head><body><p>The DOI is 10.1000/body-layer.</p></body></html>`,
    "https://publisher.example/article",
  );
  expect(pageDOI()).toBe("10.1000/body-layer");
});

test("openInstitutionSignIn surfaces the background failure reason", async () => {
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async () => ({
          ok: false,
          error: { code: "resolver_unavailable", message: "No resolver configured yet — open a paper first" },
        }),
      },
    },
  });
  await expect(openInstitutionSignIn()).rejects.toThrow("No resolver configured yet — open a paper first");
});

test("readCurrentPageMetadata keeps JSTOR detection when page scripting is unavailable", async () => {
  popupDocument();
  Object.assign(globalThis, {
    chrome: {
      tabs: {
        query: async () => [{ id: 7, url: "https://www.jstor.org/stable/20183234" }],
      },
      scripting: {
        executeScript: async () => {
          throw new Error("script unavailable");
        },
      },
    },
  });
  await expect(readCurrentPageMetadata()).resolves.toMatchObject({
    doi: "10.2307/20183234",
    kind: "doi",
  });
});

test("SAGE's epub journal viewer becomes a direct Send PDF surface", async () => {
  const viewerURL = "https://journals.sagepub.com/doi/epub/10.1177/14757257231222647";
  Object.assign(globalThis, {
    chrome: {
      tabs: {
        query: async () => [{ id: 17, url: viewerURL, title: "Against All Odds" }],
      },
      scripting: {
        executeScript: async () => [{
          result: {
            url: viewerURL,
            probe: { meta: [{ name: "citation_doi", content: "10.1177/14757257231222647" }], href: viewerURL },
            title: "Against All Odds",
          },
        }],
      },
    },
  });
  await expect(readCurrentPageMetadata()).resolves.toEqual({
    url: "https://journals.sagepub.com/doi/pdf/10.1177/14757257231222647?download=true",
    doi: "10.1177/14757257231222647",
    title: "Against All Odds",
    kind: "pdf",
    tab_id: 17,
    tab_url: viewerURL,
  });
});

test("Taylor and Francis's epdf viewer becomes a direct Send PDF surface", async () => {
  const viewerURL = "https://www.tandfonline.com/doi/epdf/10.1080/10705511.2018.1431046?needAccess=true";
  Object.assign(globalThis, {
    chrome: {
      tabs: { query: async () => [{ id: 18, url: viewerURL, title: "Drawing Conclusions" }] },
      scripting: {
        executeScript: async () => [{
          result: {
            url: viewerURL,
            probe: { meta: [{ name: "citation_doi", content: "10.1080/10705511.2018.1431046" }], href: viewerURL },
            title: "Drawing Conclusions",
          },
        }],
      },
    },
  });
  await expect(readCurrentPageMetadata()).resolves.toEqual({
    url: "https://www.tandfonline.com/doi/pdf/10.1080/10705511.2018.1431046?download=true",
    doi: "10.1080/10705511.2018.1431046",
    title: "Drawing Conclusions",
    kind: "pdf",
    tab_id: 18,
    tab_url: viewerURL,
  });
});

test("Cell's PII PDF response becomes Send PDF even when scripting is unavailable", async () => {
  const viewerURL = "https://www.cell.com/action/showPdf?pii=S2405-8440%2817%2930127-5";
  Object.assign(globalThis, {
    chrome: {
      tabs: { query: async () => [{ id: 19, url: viewerURL, title: "Latent profile analysis" }] },
      scripting: { executeScript: async () => { throw new Error("PDF viewer blocks scripting"); } },
    },
  });
  await expect(readCurrentPageMetadata()).resolves.toEqual({
    url: viewerURL,
    title: "Latent profile analysis",
    kind: "pdf",
    tab_id: 19,
    tab_url: viewerURL,
  });
});

test("institution session uses the shared card/button styles and explains missing resolver", () => {
  const doc = popupDocument();
  renderInstitutionSession(doc, {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    pausedForReauth: false,
    lastProbeAt: null,
    resolverOrigin: null,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  });
  expect(doc.getElementById("institution-session")?.classList.contains("launcher-action")).toBe(true);
  expect(doc.getElementById("institution-session-signin")?.classList.contains("primary")).toBe(true);
  // No resolver: the host slot stays empty and the status line carries the
  // label plus the one actionable hint.
  expect(doc.getElementById("institution-session-origin")?.textContent).toBe("");
  expect(doc.getElementById("institution-session-status")?.textContent).toBe(
    "No resolver configured yet · Open a paper first",
  );
  expect(doc.getElementById("institution-session-dismiss")).toBeNull();
});

test("unblocked notice shows once per release stamp and does not resurrect on polls", async () => {
  const doc = popupDocument();
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    pausedForReauth: false,
    lastProbeAt: Date.now(),
    resolverOrigin: "https://example.primo.exlibrisgroup.com",
    lastAuthReturnedAt: Date.now(),
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 1,
    releasedAuthJobsAt: 1_754_200_000_000,
  };
  renderInstitutionSession(doc, state);
  const notice = doc.getElementById("institution-session-unblocked");
  expect(notice?.hidden).toBe(false);
  expect(notice?.textContent).toBe("Sign-in unblocked 1 item");

  // Simulate the fade timer having hidden the notice, then a 5s session poll
  // re-delivering the same cumulative snapshot: it must stay hidden.
  if (notice instanceof HTMLElement) notice.hidden = true;
  renderInstitutionSession(doc, { ...state });
  expect(notice?.hidden).toBe(true);

  // A NEW release event (fresh stamp) re-announces.
  renderInstitutionSession(doc, { ...state, releasedAuthJobs: 2, releasedAuthJobsAt: 1_754_200_060_000 });
  expect(notice?.hidden).toBe(false);
  expect(notice?.textContent).toBe("Sign-in unblocked 2 items");
});

test("institution sign-in errors return to a working sign-in button with the reason", async () => {
  const doc = popupDocument();
  let attempts = 0;
  renderInstitutionSession(
    doc,
    {
      enabled: true,
      intervalMinutes: 4,
      authenticated: false,
      pausedForReauth: true,
      lastProbeAt: null,
      resolverOrigin: "https://resolver.example.edu",
      lastAuthReturnedAt: null,
      queuedAuthJobs: 0,
      stalledAuthJobs: [],
      releasedAuthJobs: 0,
    },
    async () => {
      attempts += 1;
      throw new Error("Could not open the institution sign-in");
    },
  );
  const button = doc.getElementById("institution-session-signin") as HTMLButtonElement;
  button.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(attempts).toBe(1);
  expect(button.textContent).toBe("Sign in");
  expect(button.disabled).toBe(false);
  expect(doc.getElementById("institution-session-status")?.textContent).toBe(
    "Could not open the institution sign-in",
  );
});
test("session card matrix propagates probe outcomes without hijacking a decided verdict", () => {
  const now = Date.now();
  const base = {
    enabled: true,
    intervalMinutes: 4,
    pausedForReauth: false,
    checking: false,
    likelyAuthenticated: false,
    lastProbeAt: now,
    resolverOrigin: "https://example.primo.exlibrisgroup.com",
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  };

  const noTab = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "unknown",
    probeSource: "none",
    lastProbeOutcome: "no_tab",
    lastVerdictAt: now,
  });
  expect(noTab.label).toBe("No library page open — open your library to verify");

  const noMarkers = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "unknown",
    probeSource: "live_tab",
    lastProbeOutcome: "no_markers",
    lastVerdictAt: now,
  });
  expect(noMarkers.label).toBe("Signed-in state unclear on this page");
  expect(noMarkers.detail).toBe("papio inspected your library tab but found no sign-in indicators");
  expect(noMarkers.action).toBe("signin");

  const failed = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "unknown",
    probeSource: "live_tab",
    lastProbeOutcome: "scan_failed",
    lastVerdictAt: now,
  });
  expect(failed.label).toBe("papio couldn't read the library page — open it to retry");
  expect(failed.detail).toBe("");

  const partialScan = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "unknown",
    probeSource: "live_tab",
    lastProbeOutcome: "partial_scan",
    lastVerdictAt: now,
  });
  expect(partialScan.label).toBe("Too many library tabs to check reliably");

  const conflict = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "unknown",
    probeSource: "live_tab",
    lastProbeOutcome: "conflict",
    lastVerdictAt: now,
  });
  expect(conflict.label).toBe("Your library tabs disagree — open your library page");

  const unknown = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "unknown",
    probeSource: "none",
    lastVerdictAt: now,
  });
  expect(unknown.label).toBe("Session unknown — open your library page to verify");
  expect(unknown.action).toBe("signin");
  expect(unknown.detail).toContain("no probe evidence");

  const signedOut = deriveSessionCardState({
    ...base,
    authenticated: false,
    verdict: "out",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now,
  });
  expect(signedOut.label).toBe("Signed out or expired");
  expect(signedOut.detail).toContain("via your library tab");

  const warm = deriveSessionCardState({
    ...base,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now,
  });
  expect(warm.label).toContain("Signed in");
  // A fresh verdict prints no age: "just now" is true of every line the moment
  // it renders, so it spent a line saying nothing.
  expect(warm.detail).toBe("via your library tab");
  const aged = deriveSessionCardState({
    ...base,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now - 20 * 60_000,
  });
  // Two times, two homes. This state reports a verdict confirmed 20m ago AND a
  // recheck running now, so the age binds into the label beside the verdict it
  // measures; leaving it on the end of the detail chain produced "Signed in —
  // rechecking now · via your library tab · 1h ago", where the age reads as
  // the age of the recheck.
  expect(aged.label).toBe("Signed in 20m ago — due a recheck");
  expect(aged.detail).toBe("via your library tab");
  // A warm session offers no sign-in action — the button is hidden, not dead.
  expect(warm.action).toBe("none");

  // A decided verdict is authoritative: a stale/contradictory outcome left
  // over from an earlier probe attempt must never downgrade a fresh "in"
  // verdict back to outcome-explanation copy. This is the exact regression
  // the ProbeOutcome/verdict split exists to prevent.
  const warmDespiteStaleOutcome = deriveSessionCardState({
    ...base,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "no_tab",
    lastVerdictAt: now,
  });
  expect(warmDespiteStaleOutcome.label).toContain("Signed in");
});

test("a newer inconclusive recheck replaces stale verdict copy without changing the verdict", () => {
  const now = Date.now();
  const base = {
    enabled: true,
    intervalMinutes: 4,
    pausedForReauth: false,
    checking: false,
    likelyAuthenticated: false,
    lastProbeAt: now,
    resolverOrigin: "https://example.primo.exlibrisgroup.com",
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  };
  const expected: Record<string, string> = {
    no_tab: "Signed in recently — no library page open to recheck",
    no_markers: "Signed-in state unclear on this page",
    scan_failed: "papio couldn't read the library page — open it to retry",
    partial_scan: "Too many library tabs to check reliably",
    conflict: "Your library tabs disagree — open your library page",
  };

  for (const [outcome, label] of Object.entries(expected)) {
    const card = deriveSessionCardState({
      ...base,
      authenticated: true,
      verdict: "in",
      probeSource: "live_tab",
      lastProbeOutcome: outcome as "no_tab",
      lastVerdictAt: now - 1,
    });
    expect(card.label).toBe(label);
    expect(card.label).not.toContain("Signed out");
    if (outcome === "no_tab") {
      expect(card.detail).toBe("via your library tab");
      expect(card.action).toBe("none");
    } else if (outcome !== "no_markers") {
      expect(card.detail).toBe("");
    }
  }

  const blocker = deriveSessionCardState({
    ...base,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "scan_failed",
    lastVerdictAt: now - 1,
    hostPermission: "required",
  });
  expect(blocker).toEqual({
    label: "Library page access required",
    detail: "Allow papio to check example.primo.exlibrisgroup.com",
    action: "grant",
  });
});

test("an inconclusive recheck still names its outcome", () => {
  // Inverse guard for the test above. A suite that only FORBIDS a string
  // passes trivially against an empty card, so every inconclusive outcome is
  // asserted to carry its own distinct, actionable copy.
  const now = Date.now();
  const base = {
    enabled: true,
    intervalMinutes: 4,
    pausedForReauth: false,
    checking: false,
    likelyAuthenticated: false,
    lastProbeAt: now,
    resolverOrigin: "https://example.primo.exlibrisgroup.com",
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  };
  const expected: Record<string, string> = {
    no_tab: "No library page open — open your library to verify",
    no_markers: "Signed-in state unclear on this page",
    scan_failed: "papio couldn't read the library page — open it to retry",
    partial_scan: "Too many library tabs to check reliably",
    conflict: "Your library tabs disagree — open your library page",
  };
  const seen = new Set<string>();
  for (const [outcome, label] of Object.entries(expected)) {
    const card = deriveSessionCardState({
      ...base,
      authenticated: false,
      verdict: "unknown",
      probeSource: "none",
      lastProbeOutcome: outcome as "no_tab",
      lastVerdictAt: null,
    });
    expect(card.label).toBe(label);
    expect(card.action).toBe("signin");
    seen.add(card.label);
  }
  // Distinct copy per outcome: collapsing two onto one string would still
  // satisfy every assertion above.
  expect(seen.size).toBe(Object.keys(expected).length);
});

test("an origin that never landed a decisive verdict resolves to its honest probe outcome, not an eternal spinner", () => {
  // Regression for the "Checking session…" that never resolves: commitOriginProbe()
  // (keepalive.ts) only ever sets lastVerdictAt on a DECISIVE commit, so an origin
  // whose every probe has been inconclusive (no_tab, no_markers, …) keeps
  // lastVerdictAt === null forever — this is the everyday steady state whenever no
  // library tab is open, not a rare edge case. The old staleness gate ran before the
  // lastProbeOutcome switch and treated "no fresh verdict" as "still checking",
  // permanently hiding every honest outcome label below behind "Checking session…"
  // once `checking` flipped back to false.
  const now = Date.now();
  const base = {
    enabled: true,
    intervalMinutes: 4,
    pausedForReauth: false,
    checking: false,
    likelyAuthenticated: false,
    lastProbeAt: now,
    resolverOrigin: "https://example.primo.exlibrisgroup.com",
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authenticated: false,
    verdict: "unknown" as const,
    probeSource: "none" as const,
    lastVerdictAt: null,
  };

  const neverProbed = deriveSessionCardState({ ...base });
  expect(neverProbed.label).toBe("Session unknown — open your library page to verify");
  expect(neverProbed.label).not.toBe("Checking session…");

  const noTabForever = deriveSessionCardState({ ...base, lastProbeOutcome: "no_tab" });
  expect(noTabForever.label).toBe("No library page open — open your library to verify");
  expect(noTabForever.label).not.toBe("Checking session…");

  const noMarkersForever = deriveSessionCardState({
    ...base,
    probeSource: "live_tab",
    lastProbeOutcome: "no_markers",
  });
  expect(noMarkersForever.label).toBe("Signed-in state unclear on this page");
  expect(noMarkersForever.label).not.toBe("Checking session…");

  // A decisive verdict that has aged past SESSION_STALE_MS remains evidence:
  // the popup says what it last verified while scheduling one bounded recheck,
  // rather than falsely presenting the durable `in` verdict as unknown.
  const agedWarm = deriveSessionCardState({
    ...base,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now - (SESSION_STALE_MS + 1),
  });
  expect(agedWarm.label).toBe("Signed in 2m ago — due a recheck");
  expect(agedWarm.action).toBe("none");
  expect(agedWarm.label).not.toContain("unknown");
});

test("session status lines omit degenerate probe detail and retain real evidence", () => {
  const now = Date.now();
  const defaultOrigin = "https://example.primo.exlibrisgroup.com";
  const collegeOrigin = "https://onesearch.library.example-college.edu";
  const base = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "unknown" as const,
    probeSource: "none" as const,
    lastVerdictAt: null,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: null,
    resolverOrigin: defaultOrigin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  };

  const single = popupDocument();
  renderInstitutionSession(single, {
    ...base,
    probeSource: "live_tab",
  });
  // The label doesn't end in an ellipsis (unlike the in-flight "Checking
  // session…" copy), so sessionRowText() does NOT swallow the detail —
  // "via your library tab" is real evidence (a matching tab was actually
  // inspected) and must survive alongside the honest outcome label, which
  // is exactly what "retain real evidence" in this test's name means.
  expect(single.getElementById("institution-session-status")?.textContent).toBe(
    "Session unknown — open your library page to verify · via your library tab",
  );

  const multiple = popupDocument();
  renderInstitutionSession(multiple, {
    ...base,
    origins: [
      {
        origin: defaultOrigin,
        authenticated: false,
        verdict: "unknown",
        probeSource: "none",
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: collegeOrigin,
        authenticated: false,
        verdict: "out",
        probeSource: "live_tab",
        lastProbeOutcome: "markers",
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
    ],
  });
  const statuses = multiple.querySelectorAll<HTMLElement>(
    "#institution-session-rows .institution-session-status",
  );
  expect(statuses[0]?.textContent).toBe("Session unknown — open your library page to verify");
  // The retained evidence is which tab saw it; a fresh verdict adds no age,
  // because "just now" is true of every line at the moment it renders.
  expect(statuses[1]?.textContent).toBe("Signed out or expired · via your library tab");
});

test("renders independent multi-origin session rows and targets each sign-in origin", async () => {
  const now = Date.now();
  const defaultOrigin = "https://example.primo.exlibrisgroup.com";
  const collegeOrigin = "https://onesearch.library.example-college.edu";
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "unknown" as const,
    probeSource: "none" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: defaultOrigin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    origins: [
      {
        origin: defaultOrigin,
        authenticated: false,
        verdict: "unknown" as const,
        probeSource: "none" as const,
        lastProbeOutcome: "no_markers" as const,
        lastVerdictAt: null,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: collegeOrigin,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "live_tab" as const,
        lastProbeOutcome: "markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
    ],
  };
  expect(deriveSessionRows(state)).toEqual([
    expect.objectContaining({ origin: defaultOrigin, action: "signin" }),
    expect.objectContaining({ origin: collegeOrigin, label: "Signed out or expired", action: "signin" }),
  ]);

  const doc = popupDocument();
  const targets: string[] = [];
  renderInstitutionSession(doc, state, async (origin) => {
    if (origin !== undefined) targets.push(origin);
  });
  const rows = doc.querySelectorAll(".institution-session-origin-row");
  expect(rows).toHaveLength(2);
  expect(rows[0]?.textContent).toContain("example.primo.exlibrisgroup.com");
  expect(rows[1]?.textContent).toContain("onesearch.library.example-college.edu");
  expect(doc.getElementById("institution-session-row")).toBeNull();
  const buttons = Array.from(doc.querySelectorAll<HTMLButtonElement>(".institution-session-origin-row button"));
  expect(buttons).toHaveLength(2);
  expect(buttons[0]?.hidden).toBe(false);
  expect(buttons[1]?.hidden).toBe(false);
  expect(buttons[1]?.getAttribute("aria-describedby")).toBe("institution-session-status-1");
  buttons[1]?.click();
  await Promise.resolve();
  expect(buttons[0]?.id).toBe(
    "institution-session-action-example-primo-exlibrisgroup-com",
  );
  expect(targets).toEqual([collegeOrigin]);
});

test("the session blocker requests only its own resolver grant", async () => {
  const origin = "https://example.primo.exlibrisgroup.com";
  const doc = popupDocument();
  const grants: string[] = [];
  renderInstitutionSession(
    doc,
    {
      enabled: true,
      intervalMinutes: 4,
      authenticated: true,
      verdict: "in",
      probeSource: "live_tab",
      lastProbeOutcome: "markers",
      lastVerdictAt: Date.now(),
      checking: false,
      likelyAuthenticated: false,
      pausedForReauth: false,
      lastProbeAt: Date.now(),
      resolverOrigin: origin,
      hostPermission: "required",
      lastAuthReturnedAt: null,
      queuedAuthJobs: 0,
      stalledAuthJobs: [],
      releasedAuthJobs: 0,
    },
    async () => {},
    [],
    async (target) => {
      grants.push(target);
    },
  );

  const button = doc.getElementById(
    "institution-session-signin",
  ) as HTMLButtonElement;
  const status = doc.getElementById("institution-session-status");
  expect(button.textContent).toBe("Allow");
  expect(button.getAttribute("aria-label")).toBe(
    "Allow papio to check example.primo.exlibrisgroup.com",
  );
  expect(status?.getAttribute("role")).toBe("status");
  expect(status?.getAttribute("aria-live")).toBe("polite");
  button.click();
  await Promise.resolve();
  expect(grants).toEqual([origin]);
});

test("the default session grant action calls the browser permission API in the click", async () => {
  const origin = "https://example.primo.exlibrisgroup.com";
  const originalChrome = globalThis.chrome;
  const requested: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      permissions: {
        request: async (value: unknown) => {
          requested.push(value);
          return false;
        },
      },
    },
  });
  try {
    const doc = popupDocument();
    renderInstitutionSession(doc, {
      enabled: true,
      intervalMinutes: 4,
      authenticated: false,
      verdict: "unknown",
      probeSource: "none",
      lastVerdictAt: null,
      checking: false,
      likelyAuthenticated: false,
      pausedForReauth: false,
      lastProbeAt: null,
      resolverOrigin: origin,
      hostPermission: "required",
      lastAuthReturnedAt: null,
      queuedAuthJobs: 0,
      stalledAuthJobs: [],
      releasedAuthJobs: 0,
    });
    (
      doc.getElementById(
        "institution-session-signin",
      ) as HTMLButtonElement
    ).click();
    await Promise.resolve();
    await Promise.resolve();
    expect(requested).toEqual([{ origins: [`${origin}/*`] }]);
  } finally {
    globalThis.chrome = originalChrome;
  }
});

test("a session action stays pending across a repaint", async () => {
  const origin = "https://pending.primo.exlibrisgroup.com";
  const doc = popupDocument();
  const gate = Promise.withResolvers<void>();
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "unknown" as const,
    probeSource: "none" as const,
    lastVerdictAt: null,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: null,
    resolverOrigin: origin,
    hostPermission: "required" as const,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  };
  const grant = async (): Promise<void> => gate.promise;
  renderInstitutionSession(doc, state, async () => {}, [], grant);
  const button = doc.getElementById(
    "institution-session-signin",
  ) as HTMLButtonElement;
  button.click();
  expect(button.disabled).toBe(true);
  expect(button.textContent).toBe("Requesting…");

  renderInstitutionSession(doc, state, async () => {}, [], grant);
  expect(button.disabled).toBe(true);
  expect(button.textContent).toBe("Requesting…");

  gate.resolve();
  await flushMicrotasks();
  expect(button.disabled).toBe(false);
  expect(button.textContent).toBe("Allow");
});

test("a settled session action repaints the row the researcher can see", async () => {
  const now = Date.now();
  const defaultOrigin = "https://example.primo.exlibrisgroup.com";
  const collegeOrigin = "https://onesearch.library.example-college.edu";
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "unknown" as const,
    probeSource: "none" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: defaultOrigin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    origins: [
      {
        origin: defaultOrigin,
        authenticated: false,
        verdict: "unknown" as const,
        probeSource: "none" as const,
        lastProbeOutcome: "no_markers" as const,
        lastVerdictAt: null,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: collegeOrigin,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "live_tab" as const,
        lastProbeOutcome: "markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
    ],
  };
  const doc = popupDocument();
  const gate = Promise.withResolvers<void>();
  const signIn = async (): Promise<void> => gate.promise;
  renderInstitutionSession(doc, state, signIn);
  const before = Array.from(
    doc.querySelectorAll<HTMLButtonElement>(
      ".institution-session-origin-row button",
    ),
  );
  before[1]?.click();
  expect(before[1]?.disabled).toBe(true);
  expect(before[1]?.textContent).toBe("Opening…");

  // A refresh lands while the sign-in is still in flight. renderSessionRows
  // replaces every row, so the element the click captured is now detached.
  renderInstitutionSession(doc, state, signIn);
  const after = Array.from(
    doc.querySelectorAll<HTMLButtonElement>(
      ".institution-session-origin-row button",
    ),
  );
  expect(after[1]).not.toBe(before[1]);
  expect(after[1]?.disabled).toBe(true);
  expect(after[1]?.textContent).toBe("Opening…");

  gate.resolve();
  await flushMicrotasks();
  // Repainting the detached button left this one disabled on "Opening…"
  // until the next refresh, so the researcher could not retry.
  expect(after[1]?.disabled).toBe(false);
  expect(after[1]?.textContent).toBe("Sign in");
});
test("binds waiting demand to its warm origin instead of a stale secondary row", () => {
  const now = Date.now();
  const originA = "https://resolver.example.edu";
  const originB = "https://stale.other.example";
  const waitingJob = job({
    job_id: "waiting-a",
    status: "auth_pending",
    waiting_for_session: true,
    expected: { title: "Paper A" },
  });
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    verdict: "in" as const,
    probeSource: "live_tab" as const,
    lastProbeOutcome: "markers" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: originA,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 1,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemand: [{ job_id: waitingJob.job_id, origin: originA }],
    origins: [
      {
        origin: originA,
        authenticated: true,
        verdict: "in" as const,
        probeSource: "live_tab" as const,
        lastProbeOutcome: "markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: originB,
        authenticated: true,
        verdict: "in" as const,
        probeSource: "keepalive_tab" as const,
        lastProbeOutcome: "markers" as const,
        lastVerdictAt: now - 34 * 60 * 60 * 1000,
        checking: false,
        likelyAuthenticated: true,
        pausedForReauth: false,
        lastProbeAt: now - 34 * 60 * 60 * 1000,
        dirtySince: null,
      },
    ],
  };
  expect(deriveSessionRows(state)).toEqual([
    expect.objectContaining({ origin: originA, label: "Signed in" }),
  ]);
  const doc = popupDocument();
  renderInstitutionSession(doc, state);
  renderNeedsAttention(
    doc,
    [waitingJob],
    [],
    async () => {},
    [],
    async () => {},
    async () => true,
    state.authDemand,
  );
  expect(doc.getElementById("institution-session-origin")?.textContent).toBe("resolver.example.edu");

  expect(doc.querySelector(".institution-session-origin-row")).toBeNull();
  expect(doc.getElementById("institution-session-waiting")?.textContent).toContain("resolver.example.edu");
});
test("hides unrelated session rows when a waiting job has no safe origin binding", async () => {
  const now = Date.now();
  const originA = "https://resolver-a.example.edu";
  const originB = "https://resolver-b.example.edu";
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "out" as const,
    probeSource: "none" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: originA,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemand: [],
    authDemandComplete: true as const,
    origins: [
      {
        origin: originA,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "live_tab" as const,
        lastProbeOutcome: "markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: true,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: originB,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "none" as const,
        lastProbeOutcome: "no_markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
    ],
  };
  const waitingJob = job({
    job_id: "unmapped-waiting",
    status: "auth_pending",
    engagement_required: true,
    tab_id: -1,
  });

  expect(deriveSessionRows(state, [waitingJob])).toEqual([]);
  expect(deriveSessionRows(state)).toHaveLength(2);

  const doc = popupDocument();
  const opened: string[] = [];
  const signedIn: (string | undefined)[] = [];
  const signIn = async (origin?: string): Promise<void> => { signedIn.push(origin); };
  // Match refresh(): session copy first, then waiting work. The next poll
  // used to turn the suppressed rows into "All institutions signed in".
  renderInstitutionSession(doc, state, signIn, [waitingJob]);
  renderNeedsAttention(doc, [waitingJob], [], async (jobID) => { opened.push(jobID); });
  for (let poll = 0; poll < 2; poll++) {
    expect(doc.getElementById("institution-session")?.hidden).toBe(false);
    expect(doc.getElementById("institution-session-status")?.textContent).toBe(
      "Institution sign-in not confirmed",
    );
    expect(doc.getElementById("institution-session-origin")?.textContent).toBe("");
    expect(doc.querySelector(".institution-session-origin-row")).toBeNull();
    expect((doc.getElementById("institution-session-signin") as HTMLButtonElement).hidden).toBe(true);
    renderInstitutionSession(doc, state, signIn, [waitingJob]);
  }
  const open = doc.querySelector<HTMLButtonElement>(".institution-session-waiting-row button");
  expect(open?.textContent).toBe("Open");
  open?.click();
  await flushMicrotasks();
  expect(opened).toEqual([waitingJob.job_id]);
  expect(signedIn).toEqual([]);
});

function freshInstitutionSessions(now: number): PopupSessionState {
  const origins: KeepaliveOriginSnapshot[] = [
    "https://resolver-a.example.edu",
    "https://resolver-b.example.edu",
  ].map((origin) => ({
    origin,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    dirtySince: null,
  }));
  return {
    ...origins[0]!,
    enabled: true,
    intervalMinutes: 4,
    resolverOrigin: origins[0]!.origin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemand: [],
    authDemandComplete: true,
    origins,
  };
}

const unverifiedSessionCases: [string, Partial<KeepaliveOriginSnapshot>][] = [
  ["stale", { lastVerdictAt: Date.now() - 11 * 60_000 }],
  ["unknown", { verdict: "unknown", authenticated: false }],
  ["signed out", { verdict: "out", authenticated: false, pausedForReauth: true }],
  ["inconsistent", { authenticated: false }],
  ["missing timestamp", { lastVerdictAt: null }],
  ["invalid timestamp", { lastVerdictAt: Number.NaN }],
  ["future timestamp", { lastVerdictAt: Date.now() + 60_000 }],
  ["invalid origin", { origin: "not-an-origin" }],
  ["checking", { checking: true }],
  ["paused", { pausedForReauth: true }],
  ["permission required", { hostPermission: "required" }],
  ["inconclusive recheck", { lastProbeOutcome: "no_tab", lastProbeAt: Date.now() + 60_000 }],
];
for (const [name, patch] of unverifiedSessionCases) {
  test(`suppressed ${name} session evidence cannot claim all institutions signed in`, () => {
    const state = freshInstitutionSessions(Date.now());
    // A fresh primary summary cannot stand in for a different institution.
    state.origins![1] = { ...state.origins![1]!, ...patch };
    const waitingJob = job({ status: "auth_pending", engagement_required: true, tab_id: -1 });
    const doc = popupDocument();
    renderNeedsAttention(doc, [waitingJob]);
    expect(deriveSessionRows(state, [waitingJob])).toEqual([]);
    renderInstitutionSession(doc, state, async () => {}, [waitingJob]);
    expect(doc.getElementById("institution-session")?.hidden).toBe(false);
    expect(doc.getElementById("institution-session-status")?.textContent).toBe(
      "Institution sign-in not confirmed",
    );
    expect((doc.getElementById("institution-session-signin") as HTMLButtonElement).hidden).toBe(true);
  });
}

test("all fresh signed-in institutions stay quiet and can support a release summary", () => {
  const now = Date.now();
  const state = freshInstitutionSessions(now);
  const doc = popupDocument();
  renderInstitutionSession(doc, state);
  expect(doc.getElementById("institution-session")?.hidden).toBe(true);
  renderInstitutionSession(doc, { ...state, releasedAuthJobs: 2, releasedAuthJobsAt: now });
  expect(doc.getElementById("institution-session")?.hidden).toBe(false);
  expect(doc.getElementById("institution-session-status")?.textContent).toBe("All institutions signed in");
  expect(doc.getElementById("institution-session-unblocked")?.textContent).toContain("Sign-in unblocked 2 items");
});
// A tracked return advances its job to awaiting_download while requires_auth
// stays true, and sessionAuthDemand reports only auth_pending work - so the
// suppression gate fired and hid the card at exactly the moment the researcher
// had just signed in and the fresh recheck result mattered. Suppression is for
// work still WAITING with no bindable institution, not for work that already
// used its binding.
test("keeps the session card after a tracked return advances its job", () => {
  const now = Date.now();
  const originA = "https://resolver-a.example.edu";
  const originB = "https://resolver-b.example.edu";
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "out" as const,
    probeSource: "none" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: originA,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemand: [],
    origins: [
      {
        origin: originA,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "none" as const,
        lastProbeOutcome: "no_markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: originB,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "none" as const,
        lastProbeOutcome: "no_markers" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
    ],
  };
  const returned = job({
    job_id: "tracked-returned",
    status: "awaiting_download",
    requires_auth: true,
  });
  expect(deriveSessionRows(state, [returned])).toHaveLength(2);

  // Still waiting, still unbindable: suppression stands.
  const waiting = job({ job_id: "unmapped-waiting", status: "auth_pending" });
  expect(deriveSessionRows(state, [waiting])).toEqual([]);
});
test("waiting demand for origin B cannot display origin A as its blocker", () => {
  const now = Date.now();
  const originA = "https://resolver.example.edu";
  const originB = "https://other-resolver.example.edu";
  const waitingJob = job({ job_id: "waiting-b", status: "auth_pending", waiting_for_session: true });
  const state = {
    enabled: true,
    intervalMinutes: 4,
    authenticated: false,
    verdict: "out" as const,
    probeSource: "none" as const,
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: originB,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 1,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    authDemand: [{ job_id: waitingJob.job_id, origin: originB }],
    origins: [
      {
        origin: originA,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "none" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
      {
        origin: originB,
        authenticated: false,
        verdict: "out" as const,
        probeSource: "none" as const,
        lastVerdictAt: now,
        checking: false,
        likelyAuthenticated: false,
        pausedForReauth: false,
        lastProbeAt: now,
        dirtySince: null,
      },
    ],
  };
  expect(deriveSessionRows(state).map((row) => row.origin)).toEqual([originB]);
  const doc = popupDocument();
  renderInstitutionSession(doc, state);
  renderNeedsAttention(
    doc,
    [waitingJob],
    [],
    async () => {},
    [],
    async () => {},
    async () => true,
    state.authDemand,
  );
  expect(doc.getElementById("institution-session-waiting")?.textContent).toContain("other-resolver.example.edu");
  expect(doc.querySelector(".institution-session-waiting-status")?.textContent).toBe(
    "Waiting for other-resolver.example.edu sign-in — another paper's tab is at the login page",
  );
});



test("a calm warm session renders no institution card at all", () => {
  const now = Date.now();
  const origin = "https://example.primo.exlibrisgroup.com";
  const doc = popupDocument();
  renderInstitutionSession(doc, {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: origin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    origins: [{
      origin,
      authenticated: true,
      verdict: "in",
      probeSource: "live_tab",
      lastProbeOutcome: "markers",
      lastVerdictAt: now,
      checking: false,
      likelyAuthenticated: false,
      pausedForReauth: false,
      lastProbeAt: now,
      dirtySince: null,
    }],
  });
  // Quiet means live: a warm, freshly-verified session with nothing waiting
  // is the assumed steady state and earns zero pixels.
  expect(doc.getElementById("institution-session")?.hidden).toBe(true);

  // The same session gone stale earns the card back.
  const staleDoc = popupDocument();
  const stale = 11 * 60 * 1000;
  renderInstitutionSession(staleDoc, {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now - stale,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now - stale,
    resolverOrigin: origin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
    origins: [{
      origin,
      authenticated: true,
      verdict: "in",
      probeSource: "live_tab",
      lastProbeOutcome: "markers",
      lastVerdictAt: now - stale,
      checking: false,
      likelyAuthenticated: false,
      pausedForReauth: false,
      lastProbeAt: now - stale,
      dirtySince: null,
    }],
  });
  expect(staleDoc.getElementById("institution-session")?.hidden).toBe(false);
});

test("leftover-tabs card stays hidden at zero and renders a pluralized count", () => {
  const doc = popupDocument();
  renderLeftoverTabs(doc, 0, async () => 0);
  const section = doc.getElementById("leftover-tabs");
  expect(section?.hasAttribute("hidden")).toBe(true);

  renderLeftoverTabs(doc, 3, async () => 3);
  expect(section?.hasAttribute("hidden")).toBe(false);
  expect(doc.getElementById("leftover-tabs-message")?.textContent).toContain("3 papio tabs");

  renderLeftoverTabs(doc, 1, async () => 1);
  expect(doc.getElementById("leftover-tabs-message")?.textContent).toContain("1 papio tab");
});

// popup.html shipped "Close them" on this control, and renderLeftoverTabs
// overwrote it with "Review in browser" before the card could ever be shown:
// a string readable only in the source, promising an action papio does not
// take (it focuses one tab; the operator closes it).
test("the leftover-tabs control ships the label it renders", () => {
  const doc = popupDocument();
  const button = doc.getElementById("leftover-tabs-cleanup") as HTMLButtonElement;
  expect(button.textContent).toBe("Review in browser");
  renderLeftoverTabs(doc, 2, async () => 0);
  expect(button.textContent).toBe("Review in browser");
  expect(doc.getElementById("leftover-tabs")?.textContent).not.toContain("Close them");
});

test("leftover-tabs cleanup uses the latest callback after a rerender", async () => {
  const doc = popupDocument();
  const calls: string[] = [];
  renderLeftoverTabs(doc, 1, async () => {
    calls.push("old");
    return 1;
  });
  renderLeftoverTabs(doc, 1, async () => {
    calls.push("new");
    return 1;
  });
  (doc.getElementById("leftover-tabs-cleanup") as HTMLButtonElement).click();
  await Promise.resolve();
  await Promise.resolve();
  expect(calls).toEqual(["new"]);
});

test("leftover-tabs review keeps the card and a failure re-arms the button", async () => {
  const doc = popupDocument();
  let calls = 0;
  renderLeftoverTabs(doc, 2, async () => {
    calls += 1;
    if (calls === 1) throw new Error("cleanup blocked");
    return 2;
  });
  const section = doc.getElementById("leftover-tabs");
  const button = doc.getElementById("leftover-tabs-cleanup") as HTMLButtonElement;

  button.click();
  expect(button.disabled).toBe(true);
  await Promise.resolve();
  await Promise.resolve();
  // First attempt failed: the card persists and the button re-arms.
  expect(section?.hasAttribute("hidden")).toBe(false);
  expect(button.disabled).toBe(false);
  expect(button.textContent).toBe("Review in browser");

  button.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(calls).toBe(2);
  expect(section?.hasAttribute("hidden")).toBe(false);
  expect(button.disabled).toBe(false);
  expect(button.textContent).toBe("Review in browser");
});

test("a release notice keeps the card with a warm summary, never a bare heading", () => {
  const now = Date.now();
  const origin = "https://example.primo.exlibrisgroup.com";
  const doc = popupDocument();
  renderInstitutionSession(doc, {
    enabled: true,
    intervalMinutes: 4,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: now,
    checking: false,
    likelyAuthenticated: false,
    pausedForReauth: false,
    lastProbeAt: now,
    resolverOrigin: origin,
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 1,
    releasedAuthJobsAt: now,
    origins: [{
      origin,
      authenticated: true,
      verdict: "in",
      probeSource: "live_tab",
      lastProbeOutcome: "markers",
      lastVerdictAt: now,
      checking: false,
      likelyAuthenticated: false,
      pausedForReauth: false,
      lastProbeAt: now,
      dirtySince: null,
    }],
  });
  expect(doc.getElementById("institution-session")?.hidden).toBe(false);
  expect(doc.getElementById("institution-session-status")?.textContent).toBe("All institutions signed in");
  expect(doc.getElementById("institution-session-unblocked")?.textContent).toContain(
    "Sign-in unblocked 1 item",
  );
  expect((doc.getElementById("institution-session-signin") as HTMLButtonElement).hidden).toBe(true);
});

// `captureFixture`'s send step routes through `encodePageCapture`'s real
// `CompressionStream("gzip")` pipeline, which settles on a real event-loop
// turn the click handler's fire-and-forget `.then()` doesn't expose to the
// caller. Rather than guess a wait duration, the fake `sendMessage` below
// signals a `Promise.withResolvers()` gate the instant the pipeline reaches
// it (i.e. once gzip has already finished) — the test awaits that real
// signal, then a few microtask flushes for the remaining `.then()` chain
// back into `statusEl.textContent`.
async function flushMicrotasks(rounds = 10): Promise<void> {
  for (let i = 0; i < rounds; i++) await Promise.resolve();
}

test("capture panel status line surfaces the daemon-upgrade reason from a structured capture_failed refusal", async () => {
  const doc = popupDocument();
  wireCapture(doc, ["page_capture_terms_v1"]);
  const { promise: sent, resolve: onSent } = Promise.withResolvers<void>();
  Object.assign(globalThis, {
    chrome: {
      tabs: { query: async () => [{ id: 7 }] },
      scripting: {
        executeScript: async () => [{
          result: {
            html: "<html><body><h1>Trust</h1></body></html>",
            origin: "https://www.proquest.com",
            path: "/docview/1",
          },
        }],
      },
      runtime: {
        // Mirrors background.ts's runtimeFailure("capture_failed", …) shape
        // for a daemon too old to accept the `terms` scenario.
        sendMessage: async () => {
          onSent();
          return {
            ok: false,
            error: {
              code: "capture_failed",
              message:
                "The connected daemon does not support terms captures; upgrade the daemon to send this scenario",
            },
          };
        },
      },
    },
  });

  const provider = doc.getElementById("capture-provider") as HTMLSelectElement;
  const scenario = doc.getElementById("capture-scenario") as HTMLSelectElement;
  provider.value = "proquest";
  scenario.value = "terms";
  const button = doc.getElementById("capture-btn") as HTMLButtonElement;
  button.click();
  await sent;
  await flushMicrotasks();

  expect(doc.getElementById("capture-status")?.textContent).toBe(
    "The connected daemon does not support terms captures; upgrade the daemon to send this scenario",
  );
  expect(button.disabled).toBe(false);
});

test("capture panel status line falls back to the generic message when the refusal carries no reason", async () => {
  const doc = popupDocument();
  wireCapture(doc, ["page_capture_terms_v1"]);
  const { promise: sent, resolve: onSent } = Promise.withResolvers<void>();
  Object.assign(globalThis, {
    chrome: {
      tabs: { query: async () => [{ id: 7 }] },
      scripting: {
        executeScript: async () => [{
          result: {
            html: "<html><body><h1>Trust</h1></body></html>",
            origin: "https://www.proquest.com",
            path: "/docview/1",
          },
        }],
      },
      runtime: {
        // A dropped connection or malformed reply carries no `error`; the
        // operator must still see something actionable, not "undefined".
        sendMessage: async () => {
          onSent();
          return undefined;
        },
      },
    },
  });

  const provider = doc.getElementById("capture-provider") as HTMLSelectElement;
  const scenario = doc.getElementById("capture-scenario") as HTMLSelectElement;
  provider.value = "proquest";
  scenario.value = "success";
  const button = doc.getElementById("capture-btn") as HTMLButtonElement;
  button.click();
  await sent;
  await flushMicrotasks();

  expect(doc.getElementById("capture-status")?.textContent).toBe("could not send the capture to papio");
  expect(button.disabled).toBe(false);
});

// refresh()'s probe/snapshot split (`sessionProbedThisPopup` in popup.ts) is
// module-level state, so each fixture needs its own fresh module instance —
// the same versioned-specifier pattern history.test.ts/inbox.test.ts/
// options.test.ts already use for their own module-local UI state. `chrome`
// is withheld from globalThis until AFTER the import completes: popup.ts's
// own import-time bootstrap (guarded on `typeof chrome !== "undefined"`)
// would otherwise fire a real refresh and start a real 5-second
// setInterval, and the whole point here is to drive `refresh()` by hand.
let popupRefreshImportSerial = 0;

function sessionReplyFixture(overrides: Record<string, unknown> = {}): { state: Record<string, unknown> } {
  return {
    state: {
      enabled: true,
      authenticated: true,
      pausedForReauth: false,
      lastProbeAt: null,
      lastAuthReturnedAt: null,
      queuedAuthJobs: 0,
      stalledAuthJobs: [],
      releasedAuthJobs: 0,
      resolverOrigin: "https://resolver.example.edu",
      ...overrides,
    },
  };
}

async function popupRefreshHarness(
  reply: (message: Record<string, unknown>) => unknown = () => sessionReplyFixture(),
): Promise<{
  document: Document;
  refresh: () => Promise<void>;
  startPopupRefresh: () => void;
  requests: Record<string, unknown>[];
}> {
  const window = new Window();
  window.document.write(readFileSync(new URL("../src/popup.html", import.meta.url), "utf8"));
  Object.assign(globalThis, {
    document: window.document,
    Event: window.Event,
    HTMLElement: window.HTMLElement,
    HTMLButtonElement: window.HTMLButtonElement,
    HTMLSelectElement: window.HTMLSelectElement,
    // A prior test may have left a stub `chrome` on globalThis: hold it at
    // `undefined` through the import so popup.ts's own bootstrap (guarded on
    // `typeof chrome !== "undefined"`) stays skipped regardless of test order.
    chrome: undefined,
  });
  popupRefreshImportSerial += 1;
  const popup = (await import(`../src/popup.ts?popup-refresh-test=${popupRefreshImportSerial}`)) as {
    refresh: () => Promise<void>;
    startPopupRefresh: () => void;
  };
  const requests: Record<string, unknown>[] = [];
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async (message: Record<string, unknown>) => {
          requests.push(message);
          return reply(message);
        },
      },
      storage: { local: { get: async () => ({}) } },
      tabs: { query: async () => [] },
    },
  });
  return {
    document: window.document as unknown as Document,
    refresh: popup.refresh,
    startPopupRefresh: popup.startPopupRefresh,
    requests,
  };
}

function sessionMessageTypes(requests: Record<string, unknown>[]): unknown[] {
  return requests
    .filter((r) => r["type"] === SESSION_PROBE_MESSAGE || r["type"] === SESSION_STATE_MESSAGE)
    .map((r) => r["type"]);
}

test("the popup's first refresh sends exactly one session probe, never a snapshot read", async () => {
  const h = await popupRefreshHarness();
  await h.refresh();
  expect(sessionMessageTypes(h.requests)).toEqual([SESSION_PROBE_MESSAGE]);
});

test("the popup says papio is paused, and hides the notice after resume", async () => {
  let pause: unknown = {
    ok: true,
    paused: true,
    reason: "<b>library</b> maintenance",
    paused_at: "2026-01-02T03:04:05Z",
  };
  const h = await popupRefreshHarness((message) =>
    message["type"] === "papio.system.pause" ? pause : sessionReplyFixture(),
  );
  const band = h.document.getElementById("acquisition-pause")!;
  expect(band.hidden).toBe(true);
  await h.refresh();
  expect(band.hidden).toBe(false);
  expect(h.document.getElementById("acquisition-pause-message")?.textContent).toBe(
    `papio is paused since ${new Date("2026-01-02T03:04:05Z").toLocaleString()}`,
  );
  const hint = h.document.getElementById("acquisition-pause-hint")!;
  expect(hint.textContent).toBe(
    "<b>library</b> maintenance · Papers wait. To continue, run papio resume.",
  );
  expect(hint.querySelector("b")).toBeNull();

  pause = { ok: true, paused: false };
  await h.refresh();
  expect(band.hidden).toBe(true);
  pause = { ok: false, error: { code: "native_unavailable", message: "no daemon" } };
  await h.refresh();
  expect(band.hidden).toBe(true);
});

test("every refresh after the first reads a snapshot instead of repeating the probe", async () => {
  const h = await popupRefreshHarness();
  await h.refresh();
  await h.refresh();
  await h.refresh();
  expect(sessionMessageTypes(h.requests)).toEqual([
    SESSION_PROBE_MESSAGE,
    SESSION_STATE_MESSAGE,
    SESSION_STATE_MESSAGE,
  ]);
});

test("the 2-second checking retry reads a snapshot, never re-injecting a probe", async () => {
  const originalSetTimeout = globalThis.setTimeout;
  const retries: Array<() => void> = [];
  globalThis.setTimeout = ((callback: () => void, delay?: number) => {
    if (delay === 2_000) {
      retries.push(callback);
      return 0;
    }
    return originalSetTimeout(callback, delay);
  }) as typeof globalThis.setTimeout;
  try {
    const h = await popupRefreshHarness(() => sessionReplyFixture({ checking: true }));
    await h.refresh();
    expect(sessionMessageTypes(h.requests)).toEqual([SESSION_PROBE_MESSAGE]);
    expect(retries).toHaveLength(1);

    h.requests.length = 0;
    retries[0]?.();
    await flushMicrotasks();
    // The retry reads a snapshot; it must never re-inject the probe. Its repaint
    // now goes through refresh() so it sits inside the generation fence, which is
    // why other refresh reads appear here too.
    expect(sessionMessageTypes(h.requests)).toContain(SESSION_STATE_MESSAGE);
    expect(sessionMessageTypes(h.requests)).not.toContain(SESSION_PROBE_MESSAGE);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }
});

test("a stale decisive session schedules one re-probe without discarding its verdict", async () => {
  const originalSetTimeout = globalThis.setTimeout;
  const retries: Array<() => void> = [];
  globalThis.setTimeout = ((callback: () => void, delay?: number) => {
    if (delay === 2_000) {
      retries.push(callback);
      return 0;
    }
    return originalSetTimeout(callback, delay);
  }) as typeof globalThis.setTimeout;
  try {
    const lastVerdictAt = Date.now() - (SESSION_STALE_MS + 1);
    const h = await popupRefreshHarness(() =>
      sessionReplyFixture({
        authenticated: true,
        verdict: "in",
        probeSource: "live_tab",
        lastProbeOutcome: "markers",
        lastProbeAt: lastVerdictAt,
        lastVerdictAt,
      }),
    );
    await h.refresh();
    expect(sessionMessageTypes(h.requests)).toEqual([SESSION_PROBE_MESSAGE]);
    expect(retries).toHaveLength(1);

    h.requests.length = 0;
    retries[0]?.();
    await flushMicrotasks();
    // A stale decisive verdict earns exactly one re-probe.
    expect(sessionMessageTypes(h.requests)[0]).toBe(SESSION_PROBE_MESSAGE);
    expect(
      sessionMessageTypes(h.requests).filter((type) => type === SESSION_PROBE_MESSAGE),
    ).toHaveLength(1);

    h.requests.length = 0;
    await h.refresh();
    // Later refreshes are snapshot-only, and the stale verdict does not schedule
    // a second retry.
    expect(sessionMessageTypes(h.requests)).toEqual([SESSION_STATE_MESSAGE]);
    expect(retries).toHaveLength(1);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }
});
test("malformed demand metadata falls back to the legacy session state", async () => {
  Object.assign(globalThis, {
    chrome: {
      runtime: {
        sendMessage: async () =>
          sessionReplyFixture({
            authDemand: [{ job_id: "waiting-a", origin: "https://resolver.example.edu", extra: true }],
          }),
      },
    },
  });
  const state = await requestSessionState();
  expect(state).toBeDefined();
  expect(state?.authDemand).toBeUndefined();
  expect(state?.resolverOrigin).toBe("https://resolver.example.edu");
});
test("signed adapter control is diagnosed in plain language and hidden when there is nothing to say", async () => {
  const doc = popupDocument();
  const card = doc.getElementById("adapter-control-status");
  expect(card?.hidden).toBe(true);

  renderAdapterControlNotice(doc, undefined);
  expect(card?.hidden).toBe(true);

  renderAdapterControlNotice(doc, { kind: "paused" });
  expect(card?.hidden).toBe(false);
  expect(doc.getElementById("adapter-control-status-message")?.textContent).toBe(
    "Automation paused: papio could not confirm its safety settings",
  );

  renderAdapterControlNotice(doc, { kind: "suspended", adapters: ["sciencedirect", "jstor"] });
  expect(card?.hidden).toBe(false);
  expect(doc.getElementById("adapter-control-status-message")?.textContent).toBe(
    "Automatic download is paused for: sciencedirect, jstor (suspended by papio — assisted mode)",
  );
  expect(doc.getElementById("adapter-control-status-hint")?.textContent).toContain("open these papers yourself");
  // The daemon card is a different story and is left alone.
  expect(doc.getElementById("daemon-status")?.hidden).toBe(true);

  renderAdapterControlNotice(doc, undefined);
  expect(card?.hidden).toBe(true);
  expect(doc.getElementById("adapter-control-status-message")?.textContent).toBe("");
});

test("a session reply carries a well-formed control notice and drops a malformed one without losing the session", async () => {
  const reply = (adapterControl: unknown) => ({ ...sessionReplyFixture(), adapterControl });
  const ask = async (adapterControl: unknown) => {
    Object.assign(globalThis, {
      chrome: { runtime: { sendMessage: async () => reply(adapterControl) } },
    });
    return requestSessionState();
  };

  expect((await ask({ kind: "paused" }))?.adapterControl).toEqual({ kind: "paused" });
  expect((await ask({ kind: "suspended", adapters: ["sciencedirect"] }))?.adapterControl).toEqual({
    kind: "suspended",
    adapters: ["sciencedirect"],
  });
  for (const malformed of [
    { kind: "paused", extra: true },
    { kind: "suspended", adapters: [] },
    { kind: "suspended", adapters: ["<b>x</b>"] },
    { kind: "suspended", adapters: [7] },
    { kind: "suspended", adapters: ["alpha"], extra: true },
    { kind: "unknown" },
    "paused",
    null,
  ]) {
    const state = await ask(malformed);
    // A diagnosis, never a decision input: dropped, session intact.
    expect(state, JSON.stringify(malformed)).toBeDefined();
    expect(state?.adapterControl, JSON.stringify(malformed)).toBeUndefined();
    expect(state?.resolverOrigin).toBe("https://resolver.example.edu");
  }
});

test("the popup paints the control notice from the session reply on refresh", async () => {
  const paused = await popupRefreshHarness(() => ({
    ...sessionReplyFixture(),
    adapterControl: { kind: "paused" },
  }));
  await paused.refresh();
  expect(paused.document.getElementById("adapter-control-status")?.hidden).toBe(false);
  expect(paused.document.getElementById("adapter-control-status-message")?.textContent).toBe(
    "Automation paused: papio could not confirm its safety settings",
  );

  const quiet = await popupRefreshHarness();
  await quiet.refresh();
  expect(quiet.document.getElementById("adapter-control-status")?.hidden).toBe(true);
});
test("rejects malformed core and per-origin session origins", async () => {
  const malformedOrigins = [
    "https://resolver.example.edu/path",
    "https://resolver.example.edu?query=1",
    "https://resolver.example.edu#fragment",
    "https://user:password@resolver.example.edu",
  ];
  for (const resolverOrigin of malformedOrigins) {
    Object.assign(globalThis, {
      chrome: {
        runtime: {
          sendMessage: async () => sessionReplyFixture({ resolverOrigin }),
        },
      },
    });
    await expect(requestSessionState()).resolves.toBeUndefined();
  }

  const validSnapshot = {
    origin: "https://resolver.example.edu",
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: Date.now(),
    checking: false,
    likelyAuthenticated: true,
    pausedForReauth: false,
    lastProbeAt: Date.now(),
  };
  for (const origin of malformedOrigins) {
    Object.assign(globalThis, {
      chrome: {
        runtime: {
          sendMessage: async () =>
            sessionReplyFixture({
              origins: [{ ...validSnapshot, origin }],
            }),
        },
      },
    });
    await expect(requestSessionState()).resolves.toBeUndefined();
  }
});

test("popup with a known job in PDF context does not show no-DOI copy", async () => {
  const doc = popupDocument();
  const fakeSend = async () => ({
    ok: true as const,
    state: "sending" as const,
    message: "papio will identify this PDF from the file",
  });
  renderPageAcquire(doc, async () => ({ ok: true, state: "sending", job_id: "unused" }), fakeSend);
  // The durable `manual_delivery_target` pin no longer exists — the volatile
  // one-shot nonce replaced it. Page identity now flows through the
  // `needs_choice` offer + `choice` consumption, not through a stored flag.
  // This exercises the equivalent guarantee via the ordinary awaiting job that
  // a tab-correlated PDF already has.
  const awaiting = job({
    job_id: "job_manual_1",
    tab_id: 42,
    status: "awaiting_download",
  });
  expect(pageDeliveryJob([awaiting], { tab_id: 42 })).toBe(awaiting);
  renderPageContext(
    doc,
    { url: "https://provider.example.edu/download/paper.pdf", kind: "pdf", tab_id: 42, tab_url: "https://provider.example.edu/download/paper.pdf" },
    [awaiting],
  );
  expect(doc.documentElement.innerHTML).not.toContain("This PDF has no DOI to queue");

  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  expect(button.disabled).toBe(false);
  button.click();
  await Promise.resolve();
  await Promise.resolve();

  const txt = doc.getElementById("page-acquire-status")?.textContent ?? "";
  expect(txt).not.toMatch(/This PDF has no DOI to queue/);
});

test("knownJob PDF context never contains This PDF has no DOI to queue", () => {
  // Direct string search in built popup module text
  const fs = require("node:fs") as typeof import("node:fs");
  const popupSrc = fs.readFileSync(new URL("../src/popup.ts", import.meta.url), "utf8");
  expect(popupSrc).not.toContain("This PDF has no DOI to queue");
});

// ---------------------------------------------------------------------------
// The current-page rail: bound, refresh-safe actions (ADR-0023 Decision 1's
// popup responsibility) and ADR-0019 Decision 2's scanner consent.
// ---------------------------------------------------------------------------

/** A binding for a page the rail can act on. `tab_url` is the unrewritten tab
 * address, which is what validation compares. */
function binding(overrides: Partial<PageActionBinding> = {}): PageActionBinding {
  const url = overrides.url ?? "https://scholar.example.edu/refs";
  return {
    url,
    kind: "landing",
    tab_id: 42,
    tab_url: overrides.tab_url ?? url,
    ...overrides,
  } as PageActionBinding;
}

/** A chrome stub whose active tab matches `tab`, so binding validation passes
 * unless a test deliberately moves it. */
function tabChrome(
  tab: { id?: number; url?: string; contentType?: string },
  onMessage: (message: Record<string, unknown>) => unknown = () => ({ ok: true }),
): { sent: Record<string, unknown>[]; injections: unknown[] } {
  const sent: Record<string, unknown>[] = [];
  const injections: unknown[] = [];
  Object.assign(globalThis, {
    chrome: {
      tabs: { query: async () => (tab.id === undefined ? [] : [tab]) },
      scripting: {
        executeScript: async (injection: unknown) => {
          injections.push(injection);
          return [{ result: undefined }];
        },
      },
      storage: { local: { get: async () => ({}) } },
      runtime: {
        sendMessage: async (message: Record<string, unknown>) => {
          sent.push(message);
          return onMessage(message);
        },
      },
    },
  });
  return { sent, injections };
}

test("an idle DOI page moves both adds into the one header control", () => {
  const doc = popupDocument();
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }), []);

  const acquire = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  const more = doc.getElementById("header-add-more") as HTMLButtonElement;
  const scan = doc.getElementById("page-bulk-scan-btn") as HTMLButtonElement;
  expect(header.hidden).toBe(false);
  // Accented, not a third grey glyph beside inbox and settings.
  expect(header.classList.contains("header-acquire")).toBe(true);
  // Both rail controls are now carried by the header, so the rail is empty and
  // reserves no pixels on a single-paper page. That is the whole point of the
  // change: the body says nothing about the current page unless it must.
  expect(acquire.hidden).toBe(true);
  expect(acquire.classList.contains("primary")).toBe(true);
  expect(scan.hidden).toBe(true);
  expect(scan.textContent).toBe("Select papers on this page");
  expect(doc.getElementById("current-page-actions")?.hidden).toBe(true);
  // Two offers, so the second one gets its own deliberate target.
  expect(more.hidden).toBe(false);
  // Enter still means the specific action, wherever it now lives.
  expect(header.dataset.primaryAction).toBe("true");
  expect(acquire.dataset.primaryAction).toBeUndefined();
  expect(scan.dataset.primaryAction).toBeUndefined();
});

test("a PDF page carries Send PDF in the header and keeps the bulk option", () => {
  const doc = popupDocument();
  renderPageContext(
    doc,
    binding({ url: "https://papers.example.edu/a.pdf", kind: "pdf", tab_url: "https://papers.example.edu/a.pdf" }),
    [],
  );
  const acquire = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  const scan = doc.getElementById("page-bulk-scan-btn") as HTMLButtonElement;
  expect(acquire.hidden).toBe(true);
  expect(header.hidden).toBe(false);
  expect(header.title).toBe("Send this PDF to papio");
  expect(acquire.title).toBe("Send this PDF to papio");
  // A PDF with no DOI still offers the specific action, so the split control
  // keeps its chevron for the bulk alternative.
  expect(scan.hidden).toBe(true);
  expect((doc.getElementById("header-add-more") as HTMLButtonElement).hidden).toBe(false);
  expect(header.dataset.primaryAction).toBe("true");
});

/** The PDF page every Send-PDF state test renders against: no live job, no page
 * DOI, so identification genuinely needs the daemon's grab lane. */
function pdfBinding(): PageActionBinding {
  return binding({
    url: "https://papers.example.edu/a.pdf",
    kind: "pdf",
    tab_url: "https://papers.example.edu/a.pdf",
  });
}

test("a pending session with the grab features renders Send PDF enabled and sends", async () => {
  const doc = popupDocument();
  const sent: string[] = [];
  renderPageAcquire(
    doc,
    async () => ({ error: "unused" }),
    async (bound) => {
      sent.push(bound.url);
      return { state: "sending" };
    },
  );
  // `session_elsewhere` IS the acknowledged-but-pending role. Before this fix
  // that session had no features at all and Send PDF failed at click time with
  // the daemon's own arbitration vocabulary.
  renderPageContext(doc, pdfBinding(), [], undefined, [], {}, false, {
    connectionStatus: "session_elsewhere",
    daemonFeatures: ["pdf_grab_v1", "effect_permit_v1"],
  });

  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(button.disabled).toBe(false);
  expect(button.dataset.sendPdf).toBe("ready");
  expect(header.title).toBe("Send this PDF to papio");
  expect(header.dataset.primaryAction).toBe("true");

  // The live path now: the header control forwards a real click to the rail's
  // own handler, which remains the only holder of the binding and the mode.
  header.click();
  await flushMicrotasks();
  expect(sent).toEqual(["https://papers.example.edu/a.pdf"]);
});

test("a daemon without the grab features renders Send PDF disabled carrying its remedy, and no click is dispatched", async () => {
  const doc = popupDocument();
  let clicks = 0;
  renderPageAcquire(
    doc,
    async () => ({ error: "unused" }),
    async () => {
      clicks += 1;
      return { state: "sending" };
    },
  );
  wirePrimaryShortcut(doc);
  renderPageContext(doc, pdfBinding(), [], undefined, [], {}, false, {
    connectionStatus: "connected",
    daemonFeatures: ["page_acquire"],
  });

  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const remedy = "papio needs an update — run papio doctor.";
  expect(button.disabled).toBe(true);
  expect(button.getAttribute("aria-disabled")).toBe("true");
  expect(button.dataset.sendPdf).toBe("refused");
  // A refusal carries a remedy, so it stays where it can be read without
  // hovering. The header still offers the bulk add — that action is genuinely
  // available and the refusal says nothing about it — but it must NOT claim the
  // Enter target, or a press would fire bulk selection at a researcher whose
  // specific action just explained why it could not run.
  expect(button.hidden).toBe(false);
  const headerDuringRefusal = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(headerDuringRefusal.hidden).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(false);
  expect(headerDuringRefusal.dataset.primaryAction).toBeUndefined();
  expect((doc.getElementById("header-add-more") as HTMLButtonElement).hidden).toBe(true);
  expect(button.title).toBe(remedy);
  expect(button.getAttribute("aria-label")).toBe(
    `Send this PDF to papio — ${remedy}`,
  );
  // The remedy is readable without hovering the dead control.
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe(remedy);
  // Enter still resolves to THIS button, so its refusal is what stops the send.
  expect(button.dataset.primaryAction).toBe("true");

  button.click();
  doc.dispatchEvent(
    new doc.defaultView!.KeyboardEvent("keydown", { key: "Enter", bubbles: true }),
  );
  await flushMicrotasks();
  expect(clicks).toBe(0);
});

// The hoist is derived from the control's settled state rather than decided per
// branch, so the cases that must NOT reach the header are the contract. A
// pending click is the one that would otherwise leave two live controls for the
// same action: the researcher's own click has to be answered where the answer
// will appear.
//
// The bulk offer is independent and must SURVIVE, which is the bug this pins:
// renderHeaderAddControl hides the bulk control when it takes it, so reading
// `hidden` back concluded the page had stopped being scannable and silently
// dropped "add all papers" for the whole of the pending click and its result.
test("a click hands the specific action back to the rail and keeps the bulk offer", async () => {
  const doc = popupDocument();
  const acquisition = Promise.withResolvers<{ job_id: string }>();
  renderPageAcquire(doc, () => acquisition.promise);
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }), []);

  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  const more = doc.getElementById("header-add-more") as HTMLButtonElement;
  expect(header.hidden).toBe(false);
  expect(more.hidden).toBe(false);

  header.click();
  await flushMicrotasks();
  // The specific action is answered in the rail, where its answer appears.
  expect(button.hidden).toBe(false);
  expect(button.disabled).toBe(true);
  expect(button.textContent).toBe("Acquiring…");
  // The page is still scannable, so the header still offers the bulk add — and
  // with only one offer left, the chevron goes away.
  expect(header.hidden).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(false);
  expect(more.hidden).toBe(true);
  // The rail owns the Enter target while its control is visible.
  expect(header.dataset.primaryAction).toBeUndefined();
  expect(button.dataset.primaryAction).toBe("true");

  // And the answer is a state, so it stays in the rail too.
  acquisition.resolve({ job_id: "job_page_acquire_001" });
  await flushMicrotasks();
  expect(button.hidden).toBe(false);
  expect(button.title).toBe("Added to papio");
  expect(header.hidden).toBe(false);
});

// The header can be the ONLY visible representation of the bulk control, so an
// enabled-state change it does not see leaves it looking live while its click
test("the header goes inert while its bulk scan is in flight", async () => {
  const doc = popupDocument();
  const scan = Promise.withResolvers<PageBulkScanOutcome>();
  wirePageBulkScanLauncher(doc, () => scan.promise);
  renderPageAcquire(doc, async () => ({ job_id: "job_1" }));
  renderPageContext(doc, binding({ url: "https://library.example.edu/list" }), []);

  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(header.hidden).toBe(false);

  // Through the header, which is this page's only visible add control.
  header.click();
  await flushMicrotasks();
  // Nothing to offer while the scan runs, so the header must not invite a click.
  expect(header.hidden).toBe(true);
  scan.resolve({ ok: false, error: "Could not scan this page" });
  await flushMicrotasks();
  // The offer returns with the control, and the failure is readable in the rail.
  expect(header.hidden).toBe(false);
  expect((doc.getElementById("page-bulk-scan-status") as HTMLElement).hidden).toBe(false);
});

// A page with nothing to scan must not keep a stale claim on the bulk control:
// the header stayed visible, took the Enter target, and a press started a scan
// on a page that had no scan to run.
test("the header retires its claim when the page stops being scannable", () => {
  const doc = popupDocument();
  const scan = doc.getElementById("page-bulk-scan-btn") as HTMLButtonElement;
  renderPageContext(doc, binding({ url: "https://library.example.edu/list" }), []);
  expect(scan.dataset.headerOwned).toBe("1");

  renderPageContext(doc, undefined, []);
  expect(scan.dataset.headerOwned).toBeUndefined();
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(header.hidden).toBe(true);
  expect(header.dataset.primaryAction).toBeUndefined();
  expect(scan.dataset.primaryAction).toBeUndefined();
});

// Collapsing the row must not strand focus on a hidden descendant: a scan that
// fails validation leaves the popup open, and the researcher needs a control.
test("choosing the bulk add moves focus off the row before collapsing it", async () => {
  const doc = popupDocument();
  wirePageBulkScanLauncher(doc, async () => ({ ok: false, error: "no" }));
  renderPageAcquire(doc, async () => ({ job_id: "job_1" }));
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }), []);

  const more = doc.getElementById("header-add-more") as HTMLButtonElement;
  more.click();
  expect(doc.activeElement?.id).toBe("header-add-many");

  (doc.getElementById("header-add-many") as HTMLButtonElement).click();
  await flushMicrotasks();
  expect((doc.getElementById("header-add-menu") as HTMLElement).hidden).toBe(true);
  // Focus is on a visible control, never on the hidden row.
  const active = doc.activeElement as HTMLElement | null;
  expect(active?.id).not.toBe("header-add-many");
  expect(active?.hidden === true).toBe(false);
});

test("an in-flight acquisition offers no specific control, leaving the live card to speak", () => {
  const doc = popupDocument();
  renderPageContext(
    doc,
    binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }),
    [job({ expected: { doi: "10.1000/x", title: "Paper" } })],
  );
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(button.hidden).toBe(true);
  expect(doc.getElementById("page-acquire-live")?.hidden).toBe(false);
  // The header keeps the bulk offer, which this job's standing says nothing
  // about. It also becomes the Enter target, and correctly so: the specific
  // action is genuinely unavailable, so bulk is the only thing a press could
  // mean. That is the opposite of the refusal case, where the specific control
  // stays VISIBLE carrying its remedy and therefore keeps the mark.
  expect(header.hidden).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(false);
  expect(header.dataset.primaryAction).toBe("true");
});

test("renderPageContext recognizes a URL-form page DOI for a bare expected DOI", () => {
  const doc = popupDocument();
  renderPageContext(
    doc,
    binding({
      url: "https://doi.org/10.1000/render",
      doi: "https://doi.org/10.1000/render",
      tab_url: "https://doi.org/10.1000/render",
    }),
    [job({ expected: { doi: "10.1000/render", title: "Paper" } })],
  );
  expect((doc.getElementById("page-acquire-btn") as HTMLButtonElement).hidden).toBe(true);
  expect(doc.getElementById("page-acquire-live")?.hidden).toBe(false);
});

// `.settings-btn` declares its own `display`, which outranks the user-agent
// `[hidden]` rule. Without an explicit override the hoisted control would stay
// on screen through every state that belongs to the rail - and `hidden` is the
// only thing renderHeaderAddControl sets, so no DOM test sees the difference.
test("the hoisted control's hidden state is not defeated by its own display rule", () => {
  const html = readFileSync(new URL("../src/popup.html", import.meta.url), "utf8");
  const styles = [...html.matchAll(/<style>([\s\S]*?)<\/style>/g)].map((m) => m[1]).join("\n");
  expect(styles).toMatch(/\.header-acquire\[hidden\]\s*\{[^}]*display:\s*none/);
});

test("an extension the daemon will not talk to names its own remedy, DOI or not", () => {
  for (const page of [pdfBinding(), binding({ url: "https://papers.example.edu/b.pdf", kind: "pdf", doi: "10.1000/x", tab_url: "https://papers.example.edu/b.pdf" })]) {
    const doc = popupDocument();
    renderPageContext(doc, page, [], undefined, [], {}, false, {
      connectionStatus: "extension_outdated",
      daemonFeatures: ["pdf_grab_v1", "effect_permit_v1"],
    });
    const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    expect(button.title).toBe("Reload the papio extension to finish updating.");
  }
});

test("an unreachable daemon leaves Send PDF enabled: nothing is known to be missing", () => {
  const doc = popupDocument();
  renderPageContext(doc, pdfBinding(), [], undefined, [], {}, false, {
    connectionStatus: "disconnected",
    daemonFeatures: [],
  });
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  // The click reconnects and reports; a disabled button here would assert a
  // capability gap nobody has confirmed.
  expect(button.disabled).toBe(false);
  expect(button.dataset.sendPdf).toBe("ready");
});

test("a PDF with its own DOI never needs the grab lane, so its features cannot disable it", () => {
  const doc = popupDocument();
  renderPageContext(
    doc,
    binding({
      url: "https://papers.example.edu/c.pdf",
      kind: "pdf",
      doi: "10.1000/x",
      tab_url: "https://papers.example.edu/c.pdf",
    }),
    [],
    undefined,
    [],
    {},
    false,
    { connectionStatus: "connected", daemonFeatures: [] },
  );
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  expect(button.disabled).toBe(false);
});

test("an in-flight delivery still disables Send PDF, and says so as progress not refusal", () => {
  const doc = popupDocument();
  renderPageContext(
    doc,
    pdfBinding(),
    [],
    {
      job_id: "job_inflight",
      url: "https://papers.example.edu/a.pdf",
      initiated_at: 1,
      status: "sending",
    },
    [],
    {},
    false,
    {
      connectionStatus: "connected",
      daemonFeatures: ["pdf_grab_v1", "effect_permit_v1"],
    },
  );
  const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  expect(button.dataset.sendPdf).toBe("in_flight");
  expect(button.title).toBe("Send this PDF to papio");
});

test("sendPdfState refuses only what it knows, and every refusal it names has copy", () => {
  const base = {
    daemonFeatures: ["pdf_grab_v1", "effect_permit_v1"],
    needsGrab: true,
    deliveryStatus: undefined,
  };
  // A pending role, expressed as the status it produces, is READY. This is the
  // whole bug: holdership has no say over user-initiated, self-routing work.
  expect(sendPdfState({ ...base, connectionStatus: "session_elsewhere" })).toEqual({
    kind: "ready",
  });
  expect(sendPdfState({ ...base, connectionStatus: "connected" })).toEqual({
    kind: "ready",
  });
  const unsupported = sendPdfState({
    connectionStatus: "connected",
    daemonFeatures: ["pdf_grab_v1"],
    needsGrab: true,
    deliveryStatus: undefined,
  });
  expect(unsupported).toEqual({
    kind: "refused",
    reason: "daemon_unsupported",
    message: PDF_GRAB_REFUSAL_COPY.daemon_unsupported,
  });
  // An out-of-date daemon still acknowledged its features; if it advertises the
  // grab lane the button works, and if it does not the remedy is the daemon's.
  expect(
    sendPdfState({ ...base, connectionStatus: "daemon_outdated" }),
  ).toEqual({ kind: "ready" });

  for (const reason of PDF_GRAB_REFUSAL_REASONS) {
    expect(PDF_GRAB_REFUSAL_COPY[reason].length).toBeGreaterThan(0);
  }
});

test("no Send-PDF string this popup can render names holdership or permits", () => {
  const jargon = /holder|permit|negotiat/i;
  const rendered: string[] = [];
  for (const daemon of [
    { connectionStatus: "connected" as const, daemonFeatures: [] },
    { connectionStatus: "extension_outdated" as const, daemonFeatures: [] },
    { connectionStatus: "session_elsewhere" as const, daemonFeatures: [] },
    { connectionStatus: "daemon_outdated" as const, daemonFeatures: [] },
  ]) {
    const doc = popupDocument();
    renderPageContext(doc, pdfBinding(), [], undefined, [], {}, false, daemon);
    const button = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
    rendered.push(
      button.textContent ?? "",
      button.title,
      button.getAttribute("aria-label") ?? "",
      doc.getElementById("page-acquire-status")?.textContent ?? "",
    );
  }
  rendered.push(...Object.values(PDF_GRAB_REFUSAL_COPY));
  rendered.push(pdfGrabRefusalText(undefined, "held by the current holder"));
  expect(rendered.some((text) => text.length > 0)).toBe(true);
  for (const text of rendered) expect(text).not.toMatch(jargon);
});

test("an ordinary HTTPS page without a DOI offers bulk selection from the header alone", () => {
  const doc = popupDocument();
  renderPageContext(doc, binding({ url: "https://library.example.edu/list" }), []);

  const acquire = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  const scan = doc.getElementById("page-bulk-scan-btn") as HTMLButtonElement;
  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  // No disabled Acquire placeholder: a permanently dead control teaches
  // nothing. And no rail card either — the header carries the one offer.
  expect(acquire.hidden).toBe(true);
  expect(scan.hidden).toBe(true);
  expect(doc.getElementById("current-page-actions")?.hidden).toBe(true);
  expect(header.hidden).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(false);
  // One offer, so no chevron; Enter falls to the header, which performs it.
  expect((doc.getElementById("header-add-more") as HTMLButtonElement).hidden).toBe(true);
  expect(acquire.dataset.primaryAction).toBeUndefined();
});

test("a restricted or absent page hides both actions and collapses the rail", () => {
  const doc = popupDocument();
  for (const page of [
    undefined,
    binding({ url: "chrome://settings", tab_url: "chrome://settings" }),
    binding({ url: "http://insecure.example.edu/x", tab_url: "http://insecure.example.edu/x" }),
    binding({ url: "not a url", tab_url: "not a url" }),
  ]) {
    renderPageContext(doc, page, []);
    expect((doc.getElementById("page-acquire-btn") as HTMLButtonElement).hidden).toBe(true);
    expect((doc.getElementById("page-bulk-scan-btn") as HTMLButtonElement).hidden).toBe(true);
    expect(doc.getElementById("current-page-actions")?.hidden).toBe(true);
  }
});

test("Enter activates whichever rail action is marked primary", async () => {
  const doc = popupDocument();
  let acquired = 0;
  let scanned = 0;
  renderPageAcquire(doc, async () => {
    acquired += 1;
    return { job_id: "job_1" };
  });
  wirePageBulkScanLauncher(doc, async () => {
    scanned += 1;
    return { ok: true };
  });
  wirePrimaryShortcut(doc);
  const press = (): void => {
    doc.dispatchEvent(new doc.defaultView!.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
  };

  // Bulk-only page: Enter scans.
  renderPageContext(doc, binding({ url: "https://library.example.edu/list" }), []);
  press();
  await flushMicrotasks();
  expect(scanned).toBe(1);
  expect(acquired).toBe(0);

  // DOI page: Enter acquires, never the bulk action.
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }), []);
  press();
  await flushMicrotasks();
  expect(acquired).toBe(1);
  expect(scanned).toBe(1);

  // Restricted page: Enter does nothing at all.
  renderPageContext(doc, undefined, []);
  press();
  await flushMicrotasks();
  expect(acquired).toBe(1);
  expect(scanned).toBe(1);
});

test("readCurrentPageMetadata refuses to fuse metadata from a page that changed under the probe", async () => {
  let queries = 0;
  Object.assign(globalThis, {
    chrome: {
      tabs: {
        query: async () => {
          queries += 1;
          // The probe round trip is where a navigation can land, so the second
          // read intentionally reports a different address.
          return queries === 1
            ? [{ id: 5, url: "https://a.example.edu/one" }]
            : [{ id: 5, url: "https://a.example.edu/two" }];
        },
      },
      scripting: {
        executeScript: async () => [{ result: { url: "https://a.example.edu/one", doi: "10.1000/one" } }],
      },
    },
  });
  await expect(readCurrentPageMetadata()).rejects.toThrow(PAGE_CHANGED_MESSAGE);
  expect(queries).toBe(2);
});

test("a bound action makes no request once the tab or its URL has changed", async () => {
  const moved = tabChrome({ id: 42, url: "https://elsewhere.example.edu/other" });
  await expect(
    acquireCurrentPage(binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x", tab_url: "https://doi.org/10.1000/x" })),
  ).rejects.toThrow(PAGE_CHANGED_MESSAGE);
  expect(moved.sent).toEqual([]);

  const otherTab = tabChrome({ id: 99, url: "https://doi.org/10.1000/x" });
  await expect(
    sendCurrentPDF(binding({ url: "https://doi.org/10.1000/x.pdf", kind: "pdf", tab_url: "https://doi.org/10.1000/x.pdf" })),
  ).rejects.toThrow(PAGE_CHANGED_MESSAGE);
  expect(otherTab.sent).toEqual([]);

  const navigated = tabChrome({ id: 42, url: "https://elsewhere.example.edu/other" });
  await expect(
    startPageBulkScan(binding({ url: "https://scholar.example.edu/refs" })),
  ).resolves.toEqual({ ok: false, code: "page_changed", error: PAGE_CHANGED_MESSAGE });
  expect(navigated.sent).toEqual([]);
});

test("a bound scan sends the bound tab and its bare origin as expected_origin", async () => {
  const stub = tabChrome({ id: 42, url: "https://scholar.example.edu/refs" }, () => ({ ok: true, scan_id: "scan-1" }));
  await expect(startPageBulkScan(binding())).resolves.toEqual({ ok: true });
  expect(stub.sent).toEqual([{
    type: PAGE_BULK_SCAN_MESSAGE,
    request: { tab_id: 42, expected_origin: "https://scholar.example.edu" },
  }]);
});

test("a non-HTTPS bound page is refused before any scan request leaves the popup", async () => {
  const stub = tabChrome({ id: 42, url: "chrome://settings" });
  const result = await startPageBulkScan(binding({ url: "chrome://settings", tab_url: "chrome://settings" }));
  expect(result.ok).toBe(false);
  expect(result.code).toBe("invalid_page");
  expect(stub.sent).toEqual([]);
});

// ADR-0019 Decision 2 (amended): the per-site consent gate is gone. Decision 1
// already forbids ambient scanning outright, so an explicit click on an
// explicit control IS the consent, and papio is local-only.
test("a scan on a never-before-scanned site proceeds with no consent step", async () => {
  const doc = popupDocument();
  const scans: PageActionBinding[] = [];
  wirePageBulkScanLauncher(doc, async (bound) => {
    scans.push(bound);
    return { ok: true };
  });
  renderPageContext(doc, binding(), []);
  (doc.getElementById("page-bulk-scan-btn") as HTMLButtonElement).click();
  await flushMicrotasks();

  expect(scans).toHaveLength(1);
  expect(scans[0]?.url).toBe("https://scholar.example.edu/refs");
  // Nothing asked, nothing stored, no prompt left in the document at all.
  expect(doc.getElementById("page-bulk-consent")).toBeNull();
  // The pending line is still up because the popup is about to close with the
  // workspace tab taking focus. What matters is that it is not an error.
  expect((doc.getElementById("page-bulk-scan-status") as HTMLElement).dataset.tone).not.toBe("error");
});

// A page with no specific paper offers only "everything here", so the header
// carries the multi-add glyph and there is nothing to disambiguate.
test("a page with no specific paper shows the multi-add glyph and acts directly", async () => {
  const doc = popupDocument();
  let scans = 0;
  wirePageBulkScanLauncher(doc, async () => {
    scans += 1;
    return { ok: true };
  });
  renderPageAcquire(doc, async () => ({ job_id: "job_1" }));
  renderPageContext(doc, binding(), []);

  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  expect(header.hidden).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-one")?.hasAttribute("hidden")).toBe(true);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(false);
  // One offer, so no chevron and no row.
  expect((doc.getElementById("header-add-more") as HTMLButtonElement).hidden).toBe(true);
  header.click();
  await flushMicrotasks();
  expect(scans).toBe(1);
  expect((doc.getElementById("header-add-menu") as HTMLElement).hidden).toBe(true);
});

// The common case must never cost two clicks: with both offers present the main
// control still adds THIS paper, and the other option waits behind its chevron.
test("a paper page that is also scannable adds the paper on one click", async () => {
  const doc = popupDocument();
  let scans = 0;
  let acquires = 0;
  wirePageBulkScanLauncher(doc, async () => {
    scans += 1;
    return { ok: true };
  });
  renderPageAcquire(doc, async () => {
    acquires += 1;
    return { job_id: "job_1" };
  });
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }), []);

  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  const more = doc.getElementById("header-add-more") as HTMLButtonElement;
  // A specific paper is on offer, so the glyph says so and the chevron appears.
  expect(doc.getElementById("header-acquire-glyph-one")?.hasAttribute("hidden")).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(true);
  expect(more.hidden).toBe(false);
  // The accessible name still carries the DOI, so an icon never hides its target.
  expect(header.getAttribute("aria-label")).toContain("10.1000/x");

  header.click();
  await flushMicrotasks();
  expect(acquires).toBe(1);
  expect(scans).toBe(0);
});

// The other option is reachable, deliberate, and keyboard-safe.
test("the chevron expands a layout row offering the bulk add", async () => {
  const doc = popupDocument();
  let scans = 0;
  wirePageBulkScanLauncher(doc, async () => {
    scans += 1;
    return { ok: true };
  });
  renderPageAcquire(doc, async () => ({ job_id: "job_1" }));
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }), []);

  const more = doc.getElementById("header-add-more") as HTMLButtonElement;
  const menu = doc.getElementById("header-add-menu") as HTMLElement;
  expect(menu.hidden).toBe(true);
  expect(more.getAttribute("aria-expanded")).toBe("false");

  more.click();
  expect(menu.hidden).toBe(false);
  expect(more.getAttribute("aria-expanded")).toBe("true");
  expect(doc.getElementById("header-add-many")?.textContent).toBe("Add all papers in this tab");
  // Focus lands inside the row, so a keyboard user is never stranded.
  expect(doc.activeElement?.id).toBe("header-add-many");
  doc.activeElement?.dispatchEvent(new doc.defaultView!.KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
  expect(menu.hidden).toBe(true);
  expect(doc.activeElement).toBe(more);
  expect(scans).toBe(0);
  more.click();

  (doc.getElementById("header-add-many") as HTMLButtonElement).click();
  await flushMicrotasks();
  expect(scans).toBe(1);
  expect(menu.hidden).toBe(true);
  expect(more.getAttribute("aria-expanded")).toBe("false");
});

test("following citations is offered only for a DOI page and a daemon that manages watches", async () => {
  const doc = popupDocument();
  const page = binding({ url: "https://doi.org/10.1000/x", doi: "https://doi.org/10.1000/X" });
  const follow = doc.getElementById("header-follow-citations") as HTMLButtonElement;
  renderPageAcquire(doc, async () => ({ job_id: "job_1" }));
  const render = (target: PageActionBinding, daemonFeatures: string[]): void =>
    renderPageContext(doc, target, [], undefined, [], {}, false, { connectionStatus: "connected", daemonFeatures });

  render(page, []);
  expect(follow.hidden).toBe(true);
  render(binding({ url: "https://example.test/" }), ["watch_manage_v1"]);
  expect(follow.hidden).toBe(true);
  render(page, ["watch_manage_v1"]);
  expect(follow.hidden).toBe(false);

  const sent: unknown[] = [];
  const stored: Record<string, unknown>[] = [];
  const previous = globalThis.chrome;
  const previousWindow = globalThis.window;
  let closed = 0;
  Object.assign(globalThis, {
    window: { close: () => { closed += 1; } },
    chrome: {
      runtime: { sendMessage: async (message: unknown) => { sent.push(message); return { opened: true }; } },
      storage: { session: { set: async (value: Record<string, unknown>) => { stored.push(value); } } },
    },
  });
  try {
    (doc.getElementById("header-add-more") as HTMLButtonElement).click();
    follow.click();
    await flushMicrotasks();
    await flushMicrotasks();
  } finally {
    Object.assign(globalThis, { chrome: previous, window: previousWindow });
  }
  expect(stored).toHaveLength(1);
  expect(stored[0]!["papio_citation_follow_v1"]).toMatchObject({ doi: "10.1000/x" });
  // The popup opens the inbox and asks for nothing else.
  expect(sent).toEqual([{ type: "papio.openInbox" }]);
  expect(closed).toBe(1);
});

// The bulk offer must NOT be derived from the specific control's state. Acquire
// hides itself while a job for that DOI is in flight, and hanging bulk off the
// same condition made "add all papers" vanish for the whole acquisition.
test("bulk selection survives an in-flight acquisition on the same page", () => {
  const doc = popupDocument();
  const page = binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" });
  renderPageContext(doc, page, [job({ expected: { doi: "10.1000/x", title: "Paper" } })]);

  const header = doc.getElementById("header-acquire-btn") as HTMLButtonElement;
  // The specific action is gone — the live card below states that job's standing
  // — but the page is still scannable, so the header still offers the bulk add.
  expect(header.hidden).toBe(false);
  expect(doc.getElementById("header-acquire-glyph-many")?.hasAttribute("hidden")).toBe(false);
  // One offer again, so the chevron goes away with the specific action.
  expect((doc.getElementById("header-add-more") as HTMLButtonElement).hidden).toBe(true);
});

// A page offering neither add has no header control at all, and no stray row.
test("a page with nothing to add hides the header control and its menu", () => {
  const doc = popupDocument();
  renderPageContext(doc, undefined, []);
  expect((doc.getElementById("header-acquire-btn") as HTMLButtonElement).hidden).toBe(true);
  expect((doc.getElementById("header-add-more") as HTMLButtonElement).hidden).toBe(true);
  expect((doc.getElementById("header-add-menu") as HTMLElement).hidden).toBe(true);
});

test("a rail result survives a rerender and is keyed to its own page", async () => {
  const doc = popupDocument();
  renderPageAcquire(doc, async () => ({ job_id: "job_1" }));
  const first = binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" });
  renderPageContext(doc, first, []);
  (doc.getElementById("page-acquire-btn") as HTMLButtonElement).click();
  await flushMicrotasks();
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe("Added to papio");

  // A five-second refresh of the SAME page keeps the result.
  renderPageContext(doc, first, []);
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe("Added to papio");

  // Rendering a DIFFERENT page must not show the first page's outcome.
  renderPageContext(doc, binding({ url: "https://doi.org/10.1000/y", doi: "10.1000/y" }), []);
  expect((doc.getElementById("page-acquire-status") as HTMLElement).hidden).toBe(true);

  // Returning to the first page recovers it: the result is owned by the page.
  renderPageContext(doc, first, []);
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe("Added to papio");
});

test("a stale generation cannot overwrite a newer operation's result", () => {
  const doc = popupDocument();
  const stale = beginPopupOperation(doc, "page:k:doi", "k", "Acquiring…");
  const fresh = beginPopupOperation(doc, "page:k:doi", "k", "Acquiring…");
  expect(fresh).toBeGreaterThan(stale);

  expect(finishPopupOperation(doc, "page:k:doi", stale, { ownerKey: "k", text: "old", tone: "error" })).toBe(false);
  expect(popupOperation(doc, "page:k:doi")?.phase).toBe("pending");
  expect(finishPopupOperation(doc, "page:k:doi", fresh, { ownerKey: "k", text: "new", tone: "success" })).toBe(true);
  expect(popupOperation(doc, "page:k:doi")?.text).toBe("new");

  // A reply whose owner has been replaced underneath it is also refused.
  const next = beginPopupOperation(doc, "page:k:doi", "k2", "Acquiring…");
  expect(finishPopupOperation(doc, "page:k:doi", next, { ownerKey: "k", text: "wrong owner", tone: "success" })).toBe(false);
});

test("operation state is dropped only when its owner disappears", () => {
  const doc = popupDocument();
  beginPopupOperation(doc, "provider:a.example", "a.example", "Allowing…");
  beginPopupOperation(doc, "provider:b.example", "b.example", "Allowing…");
  prunePopupOperations(doc, (owner) => owner === "a.example");
  expect(popupOperation(doc, "provider:a.example")).toBeDefined();
  expect(popupOperation(doc, "provider:b.example")).toBeUndefined();
});

test("the stable announcer speaks a transition once, not on every rerender", () => {
  const doc = popupDocument();
  const announcer = doc.getElementById("popup-operation-status") as HTMLElement;
  announcePopupOperation(doc, "Acquiring…");
  expect(announcer.textContent).toBe("Acquiring…");
  announcer.textContent = "";
  // Identical text is not re-spoken: a rerender is not a transition.
  announcePopupOperation(doc, "Acquiring…");
  expect(announcer.textContent).toBe("");
  announcePopupOperation(doc, "Added to papio");
  expect(announcer.textContent).toBe("Added to papio");
});

test("the pulse companion names simultaneous work the primary line does not", () => {
  const moving = derivePulseDisplay(
    pulseCache({ in_flight: 2, scheduled: 3, stalled: 1, nonterminal_total: 6 }),
    "connected",
    Date.now(),
    15_000,
    { pending_total: 4, turns_required: 4 },
  );
  expect(moving.primary).toBe("Moving");
  expect(moving.companion).toBe("4 decisions waiting · 3 scheduled · 1 stalled");

  // Zero is omitted, and the primary's own class is never repeated.
  const scheduled = derivePulseDisplay(
    pulseCache({ scheduled: 2, nonterminal_total: 2 }),
    "connected",
    Date.now(),
    15_000,
    { pending_total: 0, turns_required: 0 },
  );
  expect(scheduled.primary).toBe("Scheduled");
  expect(scheduled.companion).toBe("");

  // An inexact measurement contributes nothing rather than a guess.
  const noCounts = derivePulseDisplay(
    pulseCache({ in_flight: 1, nonterminal_total: 1 }),
    "connected",
  );
  expect(noCounts.companion).toBe("");
});

test("the popup pulse draws no cohort line and hides while disconnected", () => {
  const doc = popupDocument();
  renderWorkPulse(
    doc,
    pulseCache({
      in_flight: 1,
      nonterminal_total: 1,
      next_action: { kind: "retry", at: new Date().toISOString() },
      effect_capacity: { busy: 1, limit: 2 },
      latest_batch: { membership: "complete", total: 2, settled: 2 },
    } as Partial<WorkPulseResponsePayload>),
    "connected",
    Date.now(),
    { pending_total: 2, turns_required: 2 },
  );
  const visible = [
    doc.getElementById("popup-pulse-primary"),
    doc.getElementById("popup-pulse-next"),
    doc.getElementById("popup-pulse-capacity"),
  ].filter((node): node is HTMLElement => node instanceof HTMLElement && !node.hidden);
  // Three drawn lines is the ceiling and the cohort is not one of them: with
  // capacity actually constraining, this is the widest the pulse ever gets.
  expect(visible.length).toBe(3);
  expect(visible[0]?.textContent).toBe("Moving · 1 paper · 2 decisions waiting");
  expect(doc.getElementById("popup-pulse-capacity")?.hidden).toBe(false);
  expect(doc.getElementById("popup-pulse-batch")).toBeNull();
  expect(visible.map((node) => node.textContent).join(" ")).not.toContain("Last submission");

  // Disconnected belongs to the daemon band alone.
  renderWorkPulse(doc, undefined, "disconnected");
  expect(doc.getElementById("popup-pulse")?.hidden).toBe(true);
});

test("browser blockers keep their three row classes in order and invent no Downloads row", () => {
  const doc = popupDocument();
  renderNeedsAttention(
    doc,
    [
      job({ job_id: "job-challenge", challenge_blocked: true, challenge_host: "sciencedirect.com", tab_id: 3 }),
      job({ job_id: "job-stalled", tab_id: 4 }),
    ],
    ["a.example.edu", "b.example.edu", "c.example.edu"],
    async () => {},
    ["job-stalled"],
    async () => {},
    async () => true,
  );
  const rows = Array.from(doc.querySelectorAll("#needs-you-list .needs-you-item"));
  // One challenge, then one auth retry, then provider permissions, capped at 3.
  expect(rows).toHaveLength(3);
  expect(rows[0]?.querySelector(".needs-you-paper")?.textContent).toBe("Security check — sciencedirect.com");
  expect(rows[1]?.querySelector("button")?.textContent).toBe("Retry now");
  expect(rows[2]?.querySelector(".needs-you-paper")?.textContent).toBe("a.example.edu");
  // Three rows of three different kinds: one instruction cannot honestly
  // describe them, so the message counts instead of instructing.
  expect(doc.getElementById("needs-you-message")?.textContent).toBe("3 things to clear here");
  // The overflow route is stated once, by the control that carries it. Sites
  // go to Settings: the inbox has no way to allow one.
  const overflow = Array.from(doc.querySelectorAll("#needs-you-list > button"));
  expect(overflow.map((node) => node.textContent)).toEqual(["Review access for 3 sites in Settings"]);
  expect(doc.getElementById("needs-you-message")?.textContent).not.toContain("more in inbox");
  // No Downloads projection exists in the store, so no Downloads row may appear.
  expect(doc.getElementById("needs-you-section")?.textContent).not.toMatch(/download/i);
});

test("the popup counts a job-only blocker after a grant lapses but skips covered or library sites", () => {
  const doc = popupDocument();
  Object.assign(globalThis, { chrome: { runtime: { getManifest: () => ({ host_permissions: ["https://required.example/*"] }) } } });
  const jobs = [job({ blocked_provider_host: "paper.example", expected: { title: "Waiting paper" } })];
  const store = {
    activeJobs: jobs,
    blockedProviderHosts: ["required.example", "library.example", "a.covered.example"],
    resolverOrigins: ["https://library.example"],
  };
  const observed = new Set(["paper.example"]);
  const access = missingPublishers(store, ["https://*.covered.example/*"], ["old.example"], observed);
  renderNeedsAttention(doc, jobs, access.blocked, undefined, [], undefined, undefined, [], { ...access, observed });
  expect(doc.getElementById("needs-you-more-sites")?.textContent).toContain("Review access for 2 sites");
  expect(doc.querySelector(".needs-you-detail")?.textContent).toContain("Waiting paper");
  expect(doc.querySelector("#needs-you-list button")?.textContent).toBe("Restore");
  const covered = missingPublishers(store, ["https://*/*"], ["old.example"], observed);
  renderNeedsAttention(doc, jobs, covered.blocked, undefined, [], undefined, undefined, [], { ...covered, observed });
  expect(doc.getElementById("needs-you-section")?.hidden).toBe(true);
});

test("previously blocked sites offer one review without reviving a cancelled paper", () => {
  const doc = popupDocument();
  renderNeedsAttention(doc, [], [], undefined, [], undefined, undefined, [], {
    observed: new Set(), missing: new Set(["https://a.example/*", "https://b.example/*"]),
  });
  expect(doc.getElementById("needs-you-section")?.hidden).toBe(false);
  expect(doc.getElementById("needs-you-more-sites")?.textContent).toContain("Review access for 2 sites");
  expect(doc.querySelector("#needs-you-list .needs-you-item")).toBeNull();
});

test("a blocker's pending state survives a rerender instead of reverting", async () => {
  const doc = popupDocument();
  const { promise, resolve } = Promise.withResolvers<boolean>();
  const render = (): void => {
    renderNeedsAttention(
      doc,
      [],
      ["a.example.edu"],
      async () => {},
      [],
      async () => {},
      async () => promise,
    );
  };
  render();
  const button = doc.querySelector("#needs-you-list button") as HTMLButtonElement;
  button.click();
  await flushMicrotasks();
  expect(button.textContent).toBe("Allowing…");

  // The five-second repaint rebuilds the row; the in-flight grant must not look
  // idle and clickable again while it is still running.
  render();
  const rebuilt = doc.querySelector("#needs-you-list button") as HTMLButtonElement;
  expect(rebuilt.textContent).toBe("Allowing…");
  expect(rebuilt.disabled).toBe(true);

  resolve(true);
  await flushMicrotasks();
  render();
  const settled = doc.querySelector("#needs-you-list button") as HTMLButtonElement;
  expect(settled.disabled).toBe(false);
  expect(doc.querySelector("#needs-you-list .popup-result")?.textContent).toBe("Allowed");
});

// ---------------------------------------------------------------------------
// ADR-0023's sixth surface: the transient host-page acknowledgement.
// ---------------------------------------------------------------------------

/** A host page for the injected acknowledgement.
 *
 * `setTimeout` is captured rather than scheduled: the chip's real dwell is three
 * seconds, and leaving live timers behind in bun's shared process is a source of
 * cross-file nondeterminism. Capturing them also makes the dwell and the removal
 * directly assertable instead of waited on. */
function ackPage(): {
  window: Window;
  document: Document;
  timers: { fn: () => void; ms: number }[];
  runTimers: () => void;
} {
  const window = new Window();
  window.document.write("<!doctype html><html><body><p>An article</p></body></html>");
  const timers: { fn: () => void; ms: number }[] = [];
  (window as unknown as { setTimeout: unknown }).setTimeout = (fn: () => void, ms: number) => {
    timers.push({ fn, ms });
    return timers.length;
  };
  Object.assign(globalThis, {
    document: window.document,
    window,
    requestAnimationFrame: (cb: () => void) => {
      cb();
      return 0;
    },
    HTMLElement: window.HTMLElement,
  });
  const runTimers = (): void => {
    // Drain in insertion order; the exit timer is queued by the dwell timer.
    for (let index = 0; index < timers.length; index += 1) timers[index]!.fn();
  };
  return { window, document: window.document as unknown as Document, timers, runTimers };
}

test("the host-page acknowledgement mounts one open shadow host with closed copy only", () => {
  const page = ackPage();
  renderInPageAcknowledgement("queued");
  const host = page.document.getElementById("papio-extension-action-ack-v1");
  expect(host).not.toBeNull();
  expect(host?.shadowRoot).not.toBeNull();
  // Announced already by the popup; a second announcement would be a duplicate.
  expect(host?.getAttribute("aria-hidden")).toBe("true");
  expect(host?.shadowRoot?.textContent).toBe("✓Added to papio");
  // Nothing identifying, and nothing interactive.
  expect(host?.shadowRoot?.querySelectorAll("button, a, input")).toHaveLength(0);
  expect((host as HTMLElement).style.pointerEvents).toBe("none");
});

test("each acknowledgement kind maps to exactly its own label and tone", () => {
  const expected: Record<string, { text: string; ink: string }> = {
    queued: { text: "✓Added to papio", ink: "#245e45" },
    already_queued: { text: "•Already in papio", ink: "#12549b" },
    pdf_started: { text: "→papio is handling this PDF", ink: "#426789" },
    pdf_received: { text: "✓PDF received by papio", ink: "#245e45" },
  };
  for (const [kind, want] of Object.entries(expected)) {
    const page = ackPage();
    renderInPageAcknowledgement(kind as InPageAcknowledgementKind);
    const host = page.document.getElementById("papio-extension-action-ack-v1");
    expect(host?.shadowRoot?.textContent).toBe(want.text);
    const chip = host?.shadowRoot?.firstElementChild as HTMLElement;
    expect(chip.style.color).toBe(want.ink);
    // PDF-started must never claim adoption.
    if (kind === "pdf_started") expect(want.text).not.toMatch(/adopt|received|added/i);
  }
});

test("an acknowledgement with no popup behind it announces itself, failures included", () => {
  const expected: [InPageAcknowledgementKind, string][] = [
    ["queued", "✓Added to papio"],
    ["already_held", "•You already have this paper"],
    ["no_identifier", "!No DOI, arXiv ID, PMID or PMCID found"],
    ["several_identifiers", "!Select one identifier at a time"],
    ["unavailable", "!papio is not connected"],
    ["failed", "!papio could not add this paper"],
  ];
  for (const [kind, text] of expected) {
    const page = ackPage();
    renderInPageAcknowledgement(kind, true, (ACKNOWLEDGEMENT_FAILURES as Record<string, string>)[kind]);
    const host = page.document.getElementById("papio-extension-action-ack-v1");
    expect(host?.getAttribute("role")).toBe("status");
    expect(host?.hasAttribute("aria-hidden")).toBe(false);
    expect(host?.shadowRoot?.textContent).toBe(text);
  }
});

test("a second acknowledgement replaces the first host rather than stacking", () => {
  const page = ackPage();
  renderInPageAcknowledgement("queued");
  renderInPageAcknowledgement("already_queued");
  expect(page.document.querySelectorAll("#papio-extension-action-ack-v1")).toHaveLength(1);
  expect(
    page.document.getElementById("papio-extension-action-ack-v1")?.shadowRoot?.textContent,
  ).toBe("•Already in papio");
});

test("the acknowledgement installs no observer, listener, or persistence", () => {
  const page = ackPage();
  renderInPageAcknowledgement("queued");
  // Nothing was written to the page beyond the one host element.
  expect(page.document.body.querySelectorAll("*")).toHaveLength(1);
  expect(page.document.documentElement.querySelectorAll("script, link")).toHaveLength(0);
});

test("acknowledgeInPage injects only under the all-requests preference", async () => {
  for (const [mode, expectedInjections] of [["all", 1], ["errors", 0], ["off", 0]] as const) {
    const stub = tabChrome({ id: 42, url: "https://scholar.example.edu/refs" });
    Object.assign(globalThis, {
      chrome: {
        ...(globalThis as unknown as { chrome: Record<string, unknown> }).chrome,
        storage: { local: { get: async () => ({ papio_success_ack_mode_v1: mode }) } },
      },
    });
    await acknowledgeInPage(binding(), "queued");
    expect(stub.injections).toHaveLength(expectedInjections);
  }
});

test("acknowledgeInPage skips a page that changed after the click", async () => {
  const stub = tabChrome({ id: 42, url: "https://elsewhere.example.edu/other" });
  Object.assign(globalThis, {
    chrome: {
      ...(globalThis as unknown as { chrome: Record<string, unknown> }).chrome,
      storage: { local: { get: async () => ({ papio_success_ack_mode_v1: "all" }) } },
    },
  });
  await acknowledgeInPage(binding(), "queued");
  expect(stub.injections).toHaveLength(0);
});

test("acknowledgeInPage swallows a refused injection and asks for nothing more", async () => {
  Object.assign(globalThis, {
    chrome: {
      tabs: { query: async () => [{ id: 42, url: "https://scholar.example.edu/refs" }] },
      storage: { local: { get: async () => ({ papio_success_ack_mode_v1: "all" }) } },
      scripting: {
        executeScript: async () => {
          throw new Error("Cannot access a chrome:// URL");
        },
      },
    },
  });
  await expect(acknowledgeInPage(binding(), "queued")).resolves.toBeUndefined();
});

test("acknowledgeInPage fails closed when the preference cannot be read at all", async () => {
  const stub = tabChrome({ id: 42, url: "https://scholar.example.edu/refs" });
  Object.assign(globalThis, {
    chrome: {
      ...(globalThis as unknown as { chrome: Record<string, unknown> }).chrome,
      storage: undefined,
    },
  });
  await acknowledgeInPage(binding(), "queued");
  expect(stub.injections).toHaveLength(0);
});

test("only a validated success earns an acknowledgement, and never an error or a bulk scan", async () => {
  const kinds: string[] = [];
  const run = async (
    mode: "doi" | "pdf",
    response: Record<string, unknown>,
  ): Promise<void> => {
    const doc = popupDocument();
    renderPageAcquire(
      doc,
      async () => response,
      async () => response,
      async (_bound, kind) => {
        kinds.push(kind);
      },
    );
    renderPageContext(
      doc,
      mode === "pdf"
        ? binding({ url: "https://papers.example.edu/a.pdf", kind: "pdf", tab_url: "https://papers.example.edu/a.pdf" })
        : binding({ url: "https://doi.org/10.1000/x", doi: "10.1000/x" }),
      [],
    );
    (doc.getElementById("page-acquire-btn") as HTMLButtonElement).click();
    await flushMicrotasks();
  };

  await run("doi", { job_id: "job_1" });
  await run("doi", { job_id: "job_1", duplicate: true });
  await run("pdf", { state: "sending" });
  await run("pdf", { state: "downloaded" });
  await run("pdf", { state: "adopted" });
  expect(kinds).toEqual(["queued", "already_queued", "pdf_started", "pdf_started", "pdf_received"]);

  // Errors, empty acknowledgements, and unrelated states earn nothing.
  kinds.length = 0;
  await run("doi", { error: "no DOI found on this page" });
  await run("doi", {});
  await run("pdf", { state: "failed" });
  await run("pdf", { error: { code: "nope", message: "refused" } });
  expect(kinds).toEqual([]);
});

test("a slower earlier refresh cannot paint over a newer one", async () => {
  const slow = Promise.withResolvers<unknown>();
  let countsCalls = 0;
  const countsReply = (turns: number): unknown => ({
    ok: true,
    counts: {
      pending_total: turns,
      turns_required: turns,
      watch_hits: 0,
      actions: turns,
      retractions: 0,
    },
  });
  const h = await popupRefreshHarness((message) => {
    if (message["type"] === "papio.triage.counts") {
      countsCalls += 1;
      // The FIRST refresh's slow input resolves last, which is exactly the
      // reverse-order case the generation fence exists for.
      return countsCalls === 1 ? slow.promise : countsReply(2);
    }
    if (message["type"] === "papio.work.pulse") {
      return {
        ok: true,
        available: true,
        received_at: Date.now(),
        worker_epoch: "worker-1",
        pulse: {
          request_id: "pulse-1",
          schema: 1,
          generated_at: new Date().toISOString(),
          projection_complete: true,
          nonterminal_total: 1,
          in_flight: 0,
          continuing: 0,
          scheduled: 0,
          waiting_required: 1,
          stalled: 0,
        },
      };
    }
    return sessionReplyFixture();
  });
  // A connected daemon: pulse is hidden entirely while disconnected, so the
  // painted line would otherwise be the daemon band's story instead.
  Object.assign(globalThis, {
    chrome: {
      ...(globalThis as unknown as { chrome: Record<string, unknown> }).chrome,
      storage: {
        local: {
          get: async () => ({ papio_state_v1: { activeJobs: [], connectionStatus: "connected" } }),
          set: async () => {},
        },
      },
    },
  });

  const first = h.refresh();
  // Let the older refresh get past its store read and actually issue its slow
  // wave-2 requests, so this exercises reverse-order resolution rather than the
  // trivial case where the older wave is fenced before it starts.
  await flushMicrotasks();
  expect(countsCalls).toBe(1);
  const second = h.refresh();
  await second;
  expect(h.document.getElementById("popup-pulse-primary")?.textContent).toBe(
    "Waiting on you · 2 decisions",
  );

  slow.resolve(countsReply(99));
  await first;
  // The older wave finished last and must have abandoned its writes.
  expect(h.document.getElementById("popup-pulse-primary")?.textContent).toBe(
    "Waiting on you · 2 decisions",
  );
  expect(h.document.getElementById("popup-pulse-primary")?.textContent).not.toContain("99");
});

test("the periodic tick skips while a refresh is still running instead of starving it", async () => {
  const held = Promise.withResolvers<unknown>();
  let countsCalls = 0;
  const h = await popupRefreshHarness((message) => {
    if (message["type"] === "papio.triage.counts") {
      countsCalls += 1;
      // Stands in for a daemon-unreachable read waiting out its hello timeout:
      // slower than the five-second interval.
      return countsCalls === 1 ? held.promise : { ok: false };
    }
    return sessionReplyFixture();
  });

  const originalSetInterval = globalThis.setInterval;
  let tick: (() => void) | undefined;
  globalThis.setInterval = ((callback: () => void) => {
    tick = callback;
    return 0;
  }) as typeof globalThis.setInterval;
  try {
    h.startPopupRefresh();
    expect(tick).toBeDefined();
    tick?.();
    await flushMicrotasks();
    expect(countsCalls).toBe(1);

    // Two more ticks land while the first wave is still in flight. Each one used
    // to bump the generation and cancel the wave before it could paint, so the
    // popup never painted again; they must be skipped instead.
    tick?.();
    tick?.();
    await flushMicrotasks();
    expect(countsCalls).toBe(1);

    held.resolve({ ok: false });
    await flushMicrotasks();
    // Once the wave has settled, the next tick is free to run.
    tick?.();
    await flushMicrotasks();
    expect(countsCalls).toBe(2);
  } finally {
    globalThis.setInterval = originalSetInterval;
  }
});

test("the acknowledgement dwells three seconds and then removes itself entirely", () => {
  const page = ackPage();
  renderInPageAcknowledgement("queued");
  expect(page.document.getElementById("papio-extension-action-ack-v1")).not.toBeNull();
  // One dwell timer, at exactly the ratified three seconds.
  expect(page.timers.map((timer) => timer.ms)).toEqual([3000]);

  page.runTimers();
  // The dwell queued the exit, and the host is gone once that runs.
  expect(page.timers.map((timer) => timer.ms)).toEqual([3000, 140]);
  expect(page.document.getElementById("papio-extension-action-ack-v1")).toBeNull();
  // Nothing of the chip survives in the page.
  expect(page.document.body.querySelectorAll("*")).toHaveLength(1);
});

test("needs_choice renders one keyboard-operable row per candidate with the right titles", async () => {
  const doc = popupDocument();
  let calls = 0;
  renderPageAcquire(
    doc,
    async () => ({ job_id: "unused" }),
    async () => ({
      ok: true,
      state: "needs_choice",
      choice: {
        interaction: "nonce-1",
        candidates: [
          { job_id: "job-a", title: "Paper A" },
          { job_id: "job-b", title: "Paper B" },
        ],
      },
    }),
  );
  renderPageContext(doc, { url: "https://example.com/paper.pdf", kind: "pdf", tab_id: 42, tab_url: "https://example.com/paper.pdf" }, []);
  const btn = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  btn.click();
  await Promise.resolve();
  await Promise.resolve();
  const choice = doc.getElementById("page-acquire-choice") as HTMLElement;
  expect(choice.hidden).toBe(false);
  const question = choice.querySelector(".page-acquire-choice-question");
  expect(question?.textContent).toBe("Which paper is this?");
  // No internals vocabulary in user-facing copy.
  expect(choice.textContent).not.toMatch(/nonce|interaction|eligible|candidate|holder|effect permit/i);
  const rows = [...choice.querySelectorAll(".page-acquire-choice-option")] as HTMLButtonElement[];
  expect(rows).toHaveLength(2);
  expect(rows[0]?.textContent).toBe("Paper A");
  expect(rows[1]?.textContent).toBe("Paper B");
  for (const row of rows) {
    expect(row instanceof HTMLButtonElement).toBe(true);
    expect(row.type).toBe("button");
    expect(row.disabled).toBe(false);
  }
  // Live region announces the chooser.
  expect(doc.getElementById("popup-operation-status")?.textContent).toMatch(/Which paper is this\?/);
  // No innerHTML usage — markup built with DOM APIs.
  expect(doc.getElementById("page-acquire")?.innerHTML).not.toContain("innerHTML");
  void calls;
});

test("choosing a row sends one correctly-shaped follow-up and paints its result", async () => {
  const doc = popupDocument();
  const sent: Record<string, unknown>[] = [];
  const origUrl = "https://example.com/paper.pdf";
  renderPageAcquire(
    doc,
    async () => ({ job_id: "unused" }),
    async (binding, choice) => {
      sent.push({ binding: { tab_id: binding.tab_id, url: binding.url }, choice });
      // First call: needs_choice; second call (choice present): terminal.
      if (choice !== undefined && typeof choice !== "string") {
        return { ok: true, state: "sending", job_id: (choice as { job_id: string }).job_id };
      }
      return {
        ok: true,
        state: "needs_choice",
        choice: {
          interaction: "nonce-abc",
          candidates: [
            { job_id: "job-a", title: "Paper A" },
            { job_id: "job-b", title: "Paper B" },
          ],
        },
      };
    },
  );
  renderPageContext(doc, { url: origUrl, kind: "pdf", tab_id: 7, tab_url: origUrl }, []);
  const btn = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  btn.click();
  await Promise.resolve();
  await Promise.resolve();
  const choice = doc.getElementById("page-acquire-choice") as HTMLElement;
  const rows = [...choice.querySelectorAll(".page-acquire-choice-option")] as HTMLButtonElement[];
  // Pick the second paper — the binding captured before the first await must still be used.
  rows[1]!.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(sent).toHaveLength(2);
  // First send is the original click without choice.
  expect(sent[0]!["choice"]).toBeUndefined();
  // Second send carries the same tab_id/url plus the typed choice.
  const second = sent[1] as { binding: { tab_id: number; url: string }; choice: { interaction: string; job_id: string } };
  expect(second.binding.tab_id).toBe(7);
  expect(second.binding.url).toBe(origUrl);
  expect(second.choice.interaction).toBe("nonce-abc");
  expect(second.choice.job_id).toBe("job-b");
  // Chooser is gone once a terminal reply arrives.
  expect(choice.hidden).toBe(true);
  expect(choice.children).toHaveLength(0);
  // Terminal copy is painted through the existing pdfDeliveryCopy path.
  expect(doc.getElementById("page-acquire-status")?.textContent).toMatch(/Sending PDF to papio/);
});

test("expired choice failure paints the background message without retry", async () => {
  const doc = popupDocument();
  renderPageAcquire(
    doc,
    async () => ({ job_id: "unused" }),
    async (_binding, choice) => {
      if (choice !== undefined && typeof choice !== "string") {
        return { ok: false, state: "failed", message: "That choice expired — click Send this PDF again." } as unknown as Record<string, unknown> as never;
      }
      return {
        ok: true,
        state: "needs_choice",
        choice: { interaction: "nonce-exp", candidates: [{ job_id: "job-a", title: "Paper A" }] },
      } as unknown as Record<string, unknown> as never;
    },
  );
  renderPageContext(doc, { url: "https://example.com/paper.pdf", kind: "pdf", tab_id: 9, tab_url: "https://example.com/paper.pdf" }, []);
  const btn = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  btn.click();
  await Promise.resolve();
  await Promise.resolve();
  const choice = doc.getElementById("page-acquire-choice") as HTMLElement;
  const row = choice.querySelector(".page-acquire-choice-option") as HTMLButtonElement;
  row.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(choice.hidden).toBe(true);
  expect(doc.getElementById("page-acquire-status")?.textContent).toBe("That choice expired — click Send this PDF again.");
});

test("dismissing the chooser hides it without sending", async () => {
  const doc = popupDocument();
  let sends = 0;
  renderPageAcquire(
    doc,
    async () => ({ job_id: "unused" }),
    async () => {
      sends += 1;
      return {
        ok: true,
        state: "needs_choice",
        choice: { interaction: "nonce-d", candidates: [{ job_id: "job-a", title: "Paper A" }] },
      } as unknown as Record<string, unknown> as never;
    },
  );
  renderPageContext(doc, { url: "https://example.com/paper.pdf", kind: "pdf", tab_id: 5, tab_url: "https://example.com/paper.pdf" }, []);
  const btn = doc.getElementById("page-acquire-btn") as HTMLButtonElement;
  btn.click();
  await Promise.resolve();
  await Promise.resolve();
  expect(sends).toBe(1);
  const choice = doc.getElementById("page-acquire-choice") as HTMLElement;
  const dismiss = choice.querySelector(".page-acquire-choice-dismiss") as HTMLButtonElement;
  dismiss.click();
  expect(choice.hidden).toBe(true);
  expect(choice.children).toHaveLength(0);
  expect(sends).toBe(1);
});

// A browser-action popup has no independent viewport: Chrome derives the popup
// window's size from this document's own layout, so a viewport-relative length
// defines the width in terms of itself. The fixed point is not guaranteed to
// exist, and on the operator's browser it did not - the popup oscillated
// between 364px and 394px at frame rate, indefinitely, with nobody touching
// it. Nothing about that is visible to a DOM test, which is why this one reads
// the stylesheet as text: the rule is "no viewport units in the popup", and it
// is the only place in the extension where that rule holds (inbox.html is a
// real tab and uses them correctly).
test("the popup stylesheet declares no viewport-relative length", () => {
  const html = readFileSync(new URL("../src/popup.html", import.meta.url), "utf8");
  const styles = [...html.matchAll(/<style>([\s\S]*?)<\/style>/g)].map((m) => m[1]);
  expect(styles.length).toBeGreaterThan(0);
  const declarations = styles
    .join("\n")
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .split("\n");
  const offenders = declarations.filter((line) =>
    /(?:^|[\s:(,])-?\d*\.?\d+(?:vw|vh|vmin|vmax|dvw|dvh|svw|svh|lvw|lvh)\b/.test(line),
  );
  expect(offenders).toEqual([]);
});

// "Waiting on you · 125 decisions" named the researcher as the blocker and then
// offered nothing: the only buttons in the popup were about the current page.
// The count is the most important fact in the lens, so it carries the route —
// and it now does so as the header inbox control itself, which is one element
// instead of a card, a count line, and a button on its own row.
test("the header inbox control carries the decision count and its route", () => {
  const doc = popupDocument();
  const display = renderInboxCount(doc, { pending_total: 35, turns_required: 35, required_turns_complete: true }, "required");
  expect(display.showsExactTurns).toBe(true);
  const button = doc.getElementById("open-inbox-btn");
  expect(doc.getElementById("open-inbox-count")?.textContent).toBe("35");
  expect(doc.getElementById("open-inbox-count")?.hidden).toBe(false);
  expect(button?.classList.contains("has-count")).toBe(true);
  // The label keeps its verb: a screen reader must never hear a bare number.
  expect(button?.getAttribute("aria-label")).toBe("Open inbox · 35 decisions waiting");

  let opened = 0;
  wireInboxLauncher(doc, async () => {
    opened += 1;
  });
  (button as HTMLButtonElement).click();
  expect(opened).toBe(1);

  // One decision is not "1 decisions", in the accessible name either.
  renderInboxCount(doc, { pending_total: 1, turns_required: 1, required_turns_complete: true }, "required");
  expect(doc.getElementById("open-inbox-btn")?.getAttribute("aria-label")).toBe("Open inbox · 1 decision waiting");
});

// ADR-0023 Decision 7 ratifies a browser-local count mode. A header count is a
// browser-local count, so "No number" must not be undone one click inside the
// popup, and "Everything pending" is an inventory rather than a decision count.
test("the header count obeys the researcher's count mode", () => {
  const doc = popupDocument();
  const counts = { pending_total: 35, turns_required: 12, required_turns_complete: true };

  const off = renderInboxCount(doc, counts, "off");
  expect(off.text).toBe("");
  expect(off.showsExactTurns).toBe(false);
  expect(doc.getElementById("open-inbox-count")?.hidden).toBe(true);
  expect(doc.getElementById("open-inbox-btn")?.classList.contains("has-count")).toBe(false);
  expect(doc.getElementById("open-inbox-btn")?.getAttribute("aria-label")).toBe("Open inbox");

  // Mode "all" prints the pending inventory, and must NOT claim to be the
  // decision count — so it can never license hiding the pulse card.
  const all = renderInboxCount(doc, counts, "all");
  expect(all.text).toBe("35");
  expect(all.showsExactTurns).toBe(false);
  expect(doc.getElementById("open-inbox-btn")?.getAttribute("aria-label")).toBe("Open inbox · 35 pending items");
});

// `required_turns_complete` describes the per-ITEM projection LIST, not the
// count. Past its cap the daemon drops the list and keeps the attention count
// exact (internal/triage/triage.go:1006-1011), which is why the inbox shows the
// exact total there too (inbox.ts:2240-2243, inbox.test.ts:367-375). Gating the
// header number on that flag hid an exact daemon-supplied count on a live
// 97-decision queue and left the pulse card as the only place showing it.
//
// The toolbar badge does blank itself there (background.ts:657-662), for a
// reason that does not transfer: a 16px square cannot render four digits. This
// control is `width: auto` and caps at 999+.
test("the header count shows the exact total even without the per-item projection", () => {
  const doc = popupDocument();
  for (const counts of [
    { pending_total: 97, turns_required: 97 },
    { pending_total: 97, turns_required: 97, required_turns_complete: false },
    { pending_total: 97, turns_required: 97, required_turns_complete: true },
  ]) {
    const display = renderInboxCount(doc, counts, "required");
    expect(display.text).toBe("97");
    expect(display.exact).toBe(97);
    // The count is exact, so it may license hiding the pulse card's own line.
    expect(display.showsExactTurns).toBe(true);
  }
});

// A number is still refused where there is genuinely nothing to say.
test("the header count stays empty when there is no count to show", () => {
  const doc = popupDocument();
  // Nothing waiting is not a count.
  expect(renderInboxCount(doc, { pending_total: 9, turns_required: 0, required_turns_complete: true }, "required").text).toBe("");
  // A daemon below schema 3 sends no turns_required at all.
  expect(renderInboxCount(doc, { pending_total: 9 }, "required").text).toBe("");
  expect(renderInboxCount(doc, undefined, "required").text).toBe("");
});

// turns_required validates to 1,000,000 on the wire and no header control
// renders that legibly. Three digits do fit, so the cap is 999 and only a
// genuinely four-digit queue is abbreviated. The cap is display-only: the exact
// figure stays in the accessible name, so nothing reached by keyboard or screen
// reader is capped.
test("the header count shows three digits and caps only beyond them", () => {
  const doc = popupDocument();
  const paint = (turns: number) =>
    renderInboxCount(doc, { pending_total: 0, turns_required: turns, required_turns_complete: true }, "required");

  // The count the operator actually reported seeing. It is not abbreviated.
  paint(102);
  expect(doc.getElementById("open-inbox-count")?.textContent).toBe("102");
  expect(doc.getElementById("open-inbox-btn")?.getAttribute("aria-label")).toBe("Open inbox · 102 decisions waiting");

  paint(999);
  expect(doc.getElementById("open-inbox-count")?.textContent).toBe("999");

  // Four digits is the first abbreviation, and the exact figure survives in the
  // accessible name.
  paint(1000);
  expect(doc.getElementById("open-inbox-count")?.textContent).toBe("999+");
  expect(doc.getElementById("open-inbox-btn")?.getAttribute("aria-label")).toBe("Open inbox · 1000 decisions waiting");
});

// The card may only go quiet when the badge is carrying that exact figure AND
// the card has nothing else to say. Every other state keeps it.
test("the pulse card yields to the badge only when the count is all it has", () => {
  const doc = popupDocument();
  const counts = { pending_total: 35, turns_required: 35, required_turns_complete: true };
  const bare = pulseCache({ waiting_required: 35, nonterminal_total: 35 });

  renderWorkPulse(doc, bare, "connected", Date.now(), counts, true);
  expect(doc.getElementById("popup-pulse")?.hidden).toBe(true);

  // Same pulse, badge not carrying it: the count must stay on screen.
  renderWorkPulse(doc, bare, "connected", Date.now(), counts, false);
  expect(doc.getElementById("popup-pulse")?.hidden).toBe(false);
  expect(doc.getElementById("popup-pulse-primary")?.textContent).toContain("35 decisions");

  // papio working is not the researcher's turn, so the card is never redundant.
  renderWorkPulse(doc, pulseCache({ in_flight: 2, nonterminal_total: 2 }), "connected", Date.now(), {
    pending_total: 9,
    turns_required: 9,
    required_turns_complete: true,
  }, true);
  expect(doc.getElementById("popup-pulse-primary")?.textContent).toContain("Moving");
  expect(doc.getElementById("popup-pulse")?.hidden).toBe(false);
});

// Unlabelled, this line read as papio's whole library sitting beside a
// different total on the line directly above it, and "remaining" read as more
// things being asked of the reader.
test("the batch line says which papers it is counting", () => {
  const display = derivePulseDisplay(
    pulseCache({
      waiting_required: 1,
      nonterminal_total: 72,
      latest_batch: {
        batch_id: "batch-1",
        started_at: new Date(Date.now() - 3_600_000).toISOString(),
        membership: "complete",
        total: 199,
        settled: 127,
        nonterminal_total: 72,
      },
    }),
    "connected",
    Date.now(),
    15_000,
    { pending_total: 125, turns_required: 125 },
  );
  expect(display.batch).toBe("Last submission: 199 papers · 127 settled · 72 still open");
  expect(display.batch).not.toContain("remaining");
});

// The timeline's vocabulary (internal/store/activitytext.go) names past EVENTS.
// "Institution login returned" is right in a history and reads as an
// unexplained instruction on a status line - measured on the operator's own
// screen, where it sat under a paper title with no statement of what papio
// wanted next. It is a record; it stays a record, and it stays off the one line
// that says where the paper is now.
test("the live status draws one standing line and demotes the past event", () => {
  const now = Date.now();
  const render = (doc: Document, status: JobStatus, kind: string, text: string) =>
    renderPageContext(
      doc,
      { url: "https://doi.org/10.1000/echo", doi: "10.1000/echo", tab_id: 1, tab_url: "https://doi.org/10.1000/echo" },
      [job({ expected: { title: "An echoed paper", doi: "doi:10.1000/echo" }, status })],
      undefined,
      [{ seq: 2, at: new Date(now - 3 * 60_000).toISOString(), job_id: "job-1", kind, text, title: "An echoed paper" }],
      { openInbox: async () => {}, goToTab: async () => {} },
    );

  const echo = popupDocument();
  render(echo, "accepted", "browser.auth_returned", "Institution login returned");
  const status = echo.getElementById("page-acquire-live-status") as HTMLElement;
  // One drawn line, and it is the standing — dated, not narrated.
  const drawn = status.firstChild?.textContent ?? "";
  expect(drawn).toBe("Acquisition accepted · 3m ago");
  expect(drawn).not.toContain("Institution login returned");
  // The event rides the line it explains: on hover, and in the accessibility
  // tree through a companion the layout does not draw.
  expect(status.getAttribute("title")).toBe(
    "Acquisition accepted · 3m ago · last: Institution login returned",
  );
  expect(status.querySelector(".visually-hidden")?.textContent).toBe(
    " · last: Institution login returned",
  );

  // An explicit ask already states what is wanted; prefixing it would bury the
  // one line that is not a record.
  // The live ask path is text-driven: JobStatus carries only browser-side
  // values, and the daemon's own awaiting_human arrives inside the text.
  const ask = popupDocument();
  render(ask, "auth_pending", "browser.auth_pending", "Still waiting on you at the publisher");
  const askStatus = ask.getElementById("page-acquire-live-status") as HTMLElement;
  expect(askStatus.textContent?.toLowerCase()).toContain("waiting on you");
  expect(askStatus.textContent).not.toContain("· last:");
  expect(askStatus.querySelector(".visually-hidden")).toBeNull();
  expect(askStatus.getAttribute("title")).toBeNull();
});

// The `checking` branch returns earlier in the same function, so reaching the
// aged branches PROVES no probe is in flight. "rechecking now" was therefore
// unassertable there - a claim about an activity papio had already ruled out -
// while "due a recheck" is a fact about the schedule: keep-warm is on and the
// verdict has aged past its window.
test("an aged verdict never claims a check that is not running", () => {
  const base = {
    enabled: true,
    intervalMinutes: 5,
    pausedForReauth: false,
    lastProbeAt: Date.now(),
    resolverOrigin: "https://resolver.example.edu",
    lastAuthReturnedAt: null,
    queuedAuthJobs: 0,
    stalledAuthJobs: [],
    releasedAuthJobs: 0,
  };
  const aged = deriveSessionCardState({
    ...base,
    authenticated: true,
    verdict: "in",
    probeSource: "live_tab",
    lastProbeOutcome: "markers",
    lastVerdictAt: Date.now() - 60 * 60_000,
    checking: false,
  });
  expect(aged.label).toBe("Signed in 1h ago — due a recheck");
  expect(aged.label).not.toContain("now");

  // A probe that IS in flight owns the other wording, and never carries an age
  // for a verdict it has not reached yet.
  const live = deriveSessionCardState({ ...base, authenticated: true, verdict: "in", checking: true });
  expect(live.label).toBe("Checking session…");
  expect(live.label).not.toContain("due a recheck");
});
