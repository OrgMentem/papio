// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Agent actions v2 loop core (dev/plans/agent-actions-v2/spec.md, sections 1,
// 3, 5 and 6): admission, the decision round trip, actions on the bound
// document, history lines, gate notices and their follow-ups.
import { afterEach, expect, test } from "bun:test";
import { MIN_DAEMON_VERSION } from "../src/background";
import { NATIVE_CLICK_ADOPTION_FEATURE } from "../src/native-download";
import { MAX_BROWSER_MESSAGE_BYTES, type AgentActionV2, type BrowserMessage } from "../src/protocol";
import type { GenericCandidate } from "../src/plan";
import type { AdapterSpec } from "../src/adapters/types";
import type { StoreShape } from "../src/state";
import {
  adapter, articleHTML, cleanup, controlID, doi, epoch, firstDecision, flush, gates, harness, host, jobID, localEpoch,
  observationOf, tabID, typed, until, url, usernameFirstHTML, v1Features, v2Features, type Harness,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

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
  expect(observationOf(third).history).toEqual([typeLine, `click ${controlID(second, "Continue")} -> no page change`]);
  await h.answer(third, { kind: "blocked", blocker: "not_found" });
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
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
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
    await h.answer(second, { kind: "blocked", blocker: "not_found" });
    expect((await h.settle()).payload["outcome"]).toBe("unknown");
    expect(h.of("provider_outcome").map(frame => frame.payload["outcome"])).toEqual(["ui_changed"]);
  });

test("a decision about an older observation revision is not dispatched", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") }, "f".repeat(64));
  const second = await h.decision(2);
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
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
  await h.answer(first, { kind: "blocked", blocker: "not_found" });
  await h.settle();
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
});

test("a decision that arrives after the holder changed is not dispatched", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  Reflect.set(h.bridge, "lastKnownBrowserHolderGeneration", 2);
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  const result = await h.settle();
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  expect(result.payload["outcome"]).toBe("unknown");
  expect(gates(h).map(frame => frame.payload)).toEqual([{ ...epoch, gate: "authority_lost" }]);
});

for (const action of [{ kind: "scroll", direction: "down" }, { kind: "back" }, { kind: "blocked", blocker: "no_access" }] as const)
  test(`an operator commit during the last revision read cancels ${action.kind}`, async () => {
    const h = await harness({ backTo: `https://${host}/prior` });
    const first = await firstDecision(h);
    h.setBeforePage(async request => {
      if (request.op === "observe")
        await h.webNavigation.onCommitted.emit({ tabId: tabID, frameId: 0, url, transitionType: "typed" });
    });
    await h.answer(first, action);
    await h.settle();
    expect(h.tabs.snapshot(tabID)?.url).toBe(url);
    expect(h.pageCalls.some(call => call.op === "scroll")).toBe(false);
    expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["authority_lost"]);
    expect(h.of("provider_outcome").some(frame => frame.payload["outcome"] === "no_entitlement")).toBe(false);
  });

test("a decision about a document the tab left by itself is not applied, and the new document is observed", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  h.tabs.patch(tabID, { url: `https://${host}/somewhere/else` });
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  const second = await h.decision(2);
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
  expect(gates(h)).toHaveLength(0);
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
  await h.settle();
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
    // `other` is accepted at once only where no way to a file is left untried.
    const h = await harness({ providerHosts: [host], ...(blocker === "sign_in" ? { html: usernameFirstHTML }
      : blocker === "other" ? { html: "<main><h1>Example article</h1><button>Help</button></main>" } : {}) });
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

// Live run 2026-12-11: a platform PDF viewer still showing its loading shell,
// with an account button in its header, was reported as a sign-in page and
// held its institution's next paper for 25 minutes.
const loadingViewer = `<title>Viewer</title><header><button type="button">MyAccount</button></header>
<main><p>Loading...</p></main>`;

test("wait on a page that is still loading observes again as soon as the page changes, not after a fixed pause", async () => {
  const h = await harness({ html: loadingViewer });
  const first = await firstDecision(h);
  expect(observationOf(first).text).toContain("Loading...");
  await h.answer(first, { kind: "wait" });
  await h.tick();
  await h.paused();
  // Still loading after the first second: the model is not asked again.
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  h.win.document.querySelector("main")!.innerHTML = `<h1>Example article</h1><button type="button">Download</button>`;
  await h.tick();
  const second = await h.decision(2);
  expect(observationOf(second).controls.map(control => control.label)).toContain("Download");
  expect(observationOf(second).history).toEqual(["wait -> page changed: +1 control"]);
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

const preparing = `<title>Example article</title><main><h1>Example article</h1><p>Preparing</p><button type="button">Help</button></main>`;
const lastWait = "The next wait is the last.";
const noWaits = "Another wait ends this attempt.";
/** Answer `frame` with a wait that the page ends by rewriting its text and
 * its controls, and return decision request `n`. */
async function churnedWait(h: Harness, frame: BrowserMessage, n: number, more = ""): Promise<BrowserMessage> {
  await h.answer(frame, { kind: "wait" });
  await h.paused();
  h.pages.get(tabID)!.document.querySelector("main")!.innerHTML =
    `<h1>Example article</h1><p>Still preparing${" and preparing".repeat(n)}</p>${`<button type="button">Help</button>`.repeat(n % 3 + 1)}${more}`;
  await h.tick();
  return h.decision(n);
}
const waitExhausted = async (h: Harness) => {
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  expect(gates(h).map(gate => gate.payload)).toEqual([{ ...epoch, gate: "budget_exhausted" }]);
  await until(() => h.of("provider_outcome").length === 1 && !h.drives().has(jobID));
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
};

test("a page that rewrites itself on every wait does not renew the waits: the model is warned, then the attempt ends and frees the drive", async () => {
  const h = await harness({ html: preparing });
  const second = await churnedWait(h, await firstDecision(h), 2);
  expect(observationOf(second).history.at(-1)).not.toContain(lastWait);
  const third = await churnedWait(h, second, 3);
  expect(observationOf(third).history.at(-1)).toMatch(/^wait -> page changed/);
  expect(observationOf(third).history.at(-1)).toContain(lastWait);
  const fourth = await churnedWait(h, third, 4);
  expect(observationOf(fourth).history.at(-1)).toMatch(/^wait -> page changed/);
  expect(observationOf(fourth).history.at(-1)).toContain(noWaits);
  await h.answer(fourth, { kind: "wait" });
  await waitExhausted(h);
  expect(h.of("agent_decide_request_v2")).toHaveLength(4);
});

test("a page that stays as it was ends the attempt at the third wait", async () => {
  const h = await harness({ html: preparing });
  let frame = await firstDecision(h);
  for (let n = 2; n <= 4; n++) {
    await h.answer(frame, { kind: "wait" });
    await h.paused();
    h.advance(20_000);
    await h.tick();
    if (n < 4) frame = await h.decision(n);
  }
  expect(observationOf(frame).history.at(-1)).toContain(lastWait);
  await waitExhausted(h);
  expect(h.of("agent_decide_request_v2")).toHaveLength(3);
});

test("a PDF control that the last wait reveals can still be clicked, and its download is adopted", async () => {
  const h = await harness({ html: preparing });
  let frame = await firstDecision(h);
  for (let n = 2; n <= 4; n++)
    frame = await churnedWait(h, frame, n, n === 4 ? `<button type="button">Download PDF</button>` : "");
  h.setBeforePage(async request => {
    if (request.op === "click") await h.downloads.onCreated.emit({ id: 901, tabId: tabID, url: `https://${host}/file`, state: "in_progress" });
  });
  await h.answer(frame, { kind: "click", control: controlID(frame, "Download PDF") });
  await until(() => h.pageCalls.some(call => call.op === "click"));
  h.downloads.items.set(901, { id: 901, tabId: tabID, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 123, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  const result = await h.settle();
  await completing;
  expect(result.payload["outcome"]).toBe("success");
  expect(gates(h)).toHaveLength(0);
});

test("a click renews the waits, a scroll does not", async () => {
  const h = await harness({ html: preparing });
  let frame = await churnedWait(h, await firstDecision(h), 2);
  frame = await churnedWait(h, frame, 3);
  expect(observationOf(frame).history.at(-1)).toContain(lastWait);
  await h.answer(frame, { kind: "click", control: controlID(frame, "Help") });
  await h.tick();
  frame = await churnedWait(h, await h.decision(4), 5);
  expect(observationOf(frame).history.at(-1)).not.toContain(lastWait);
  await h.answer(frame, { kind: "scroll", direction: "down" });
  await h.tick();
  frame = await churnedWait(h, await h.decision(6), 7);
  expect(observationOf(frame).history.at(-1)).toContain(lastWait);
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a wait that reaches a new page renews the waits, a return to a page already seen does not", async () => {
  const next = `https://${host}/article/two`;
  const h = await harness({ html: preparing, sites: { [url]: preparing, [next]: preparing } });
  let frame = await churnedWait(h, await firstDecision(h), 2);
  frame = await churnedWait(h, frame, 3);
  const arriveDuringWait = async (address: string, n: number) => {
    await h.answer(frame, { kind: "wait" });
    await h.paused();
    await h.arrive(tabID, address);
    await h.tick();
    return h.decision(n);
  };
  frame = await arriveDuringWait(next, 4);
  expect(observationOf(frame).history.at(-1)).toBe(`wait -> navigated to ${host}/article/two`);
  frame = await churnedWait(h, frame, 5);
  expect(observationOf(frame).history.at(-1)).not.toContain(lastWait);
  frame = await arriveDuringWait(url, 6);
  expect(observationOf(frame).history.at(-1)).toContain(lastWait);
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("an address whose query changes during every decision does not make waits free", async () => {
  const h = await harness({ html: preparing });
  let frame = await firstDecision(h);
  for (let n = 2; n <= 5; n++) {
    h.tabs.patch(tabID, { url: `https://${host}/article/one?poll=${n}` });
    await h.answer(frame, { kind: "wait" });
    if (n < 5) frame = await h.decision(n);
  }
  expect(observationOf(frame).history.at(-1)).toContain(noWaits);
  await waitExhausted(h);
  expect(h.of("agent_decide_request_v2")).toHaveLength(4);
});

test("a sign_in blocker on a page with no sign-in form waits for the page to change and asks again, at most twice, then waits for the person without holding the institution", async () => {
  const h = await harness({ html: loadingViewer, providerHosts: [host] });
  let frame = await firstDecision(h);
  for (const [n, shown] of [[2, "<p>Loading the document</p>"], [3, "<p>Almost there</p>"]] as const) {
    await h.answer(frame, { kind: "blocked", blocker: "sign_in" });
    await h.tick();
    await h.paused();
    expect(gates(h)).toHaveLength(0);
    h.win.document.querySelector("main")!.innerHTML = shown;
    await h.tick();
    frame = await h.decision(n);
    expect(gates(h)).toHaveLength(0);
    expect(observationOf(frame).history.at(-1)).toBe("blocked sign_in (no sign-in form on this page) -> page changed");
  }
  // The re-checks are spent: the next sign_in on a page with no sign-in form
  // stops at once.
  await h.answer(frame, { kind: "blocked", blocker: "sign_in" });
  const result = await h.settle();
  expect(result.payload["outcome"]).toBe("cancelled");
  expect(gates(h).map(gate => gate.payload)).toEqual([{ ...epoch, gate: "model_blocked", blocker: "sign_in", request_id: frame.payload["request_id"] }]);
  await until(() => h.job()?.status === "auth_pending");
  expect(h.job()).toMatchObject({ status: "auth_pending", signin_unconfirmed: true });
  expect(h.backend.store.signInWallsByOrigin ?? {}).toEqual({});
});

test("a sign_in blocker on a page with no sign-in form that stays as it was is accepted once the re-check window passes", async () => {
  const h = await harness({ html: loadingViewer, providerHosts: [host] });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "blocked", blocker: "sign_in" });
  await h.paused();
  h.advance(30_000);
  await h.tick();
  const result = await h.settle();
  expect(result.payload["outcome"]).toBe("cancelled");
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  expect(gates(h).map(gate => gate.payload["blocker"])).toEqual(["sign_in"]);
  expect(h.job()).toMatchObject({ status: "auth_pending", signin_unconfirmed: true });
});

test("a packaged adapter neither classifies nor reports while the agent drives its host, and the agent's own failure names no adapter", async () => {
  const h = await harness({ adapters: [adapter], providerHosts: [host] });
  const first = await firstDecision(h);
  const plans = h.counts().plans;
  // A classification retry and a load event for the agent's tab.
  await h.classify();
  await h.tabs.onUpdated.emit(tabID, { status: "complete" }, h.tabs.snapshot(tabID)!);
  await flush();
  expect(h.counts().plans).toBe(plans);
  expect(h.of("provider_outcome")).toHaveLength(0);
  await h.answer(first, { kind: "blocked", blocker: "not_found" });
  await h.settle();
  await until(() => h.of("provider_outcome").length === 1);
  const outcome = h.of("provider_outcome")[0]!.payload;
  expect(outcome).toMatchObject({ outcome: "ui_changed", host });
  expect(outcome["adapter_id"]).toBeUndefined();
  expect(outcome["adapter_version"]).toBeUndefined();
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
  // the longest lines the executor writes. A different control each time:
  // the same one three times would end the attempt (the repeat bound).
  h.win.document.elementFromPoint = (() => h.win.document.getElementById("cover")) as never;
  let frame = await firstDecision(h);
  for (let n = 2; n <= 14; n++) {
    const targets = observationOf(frame).controls.filter(control => control.role === "link" || control.role === "select");
    await h.answer(frame, { kind: "click", control: targets[n % targets.length]!.id });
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

test("a worker restart in the middle of an attempt settles its exact epoch, repeats no action and frees the drive slot", async () => {
  const first = await harness();
  const decision = await firstDecision(first);
  await first.answer(decision, { kind: "scroll", direction: "down" });
  await until(() => first.pageCalls.some(call => call.op === "scroll"));
  const seed = JSON.parse(JSON.stringify(first.backend.store)) as StoreShape;
  const second = await harness({ seed });
  await Reflect.get(second.bridge, "reconcileGenericDownloads").call(second.bridge);
  await second.classify();
  const result = await second.settle();
  await until(() => second.of("provider_outcome").length === 1);
  expect(result.payload).toMatchObject({ ...epoch, outcome: "unknown" });
  expect(second.frames.indexOf(result)).toBeLessThan(second.frames.indexOf(second.of("provider_outcome")[0]!));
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

const admission = "agent_admission_v1";
const admissions = (h: Harness) => h.of(admission).map(frame => frame.payload);

test("admission: an unknown adapter verdict precedes a loop, not an extra decision", async () => {
  const h = await harness({ adapters: [adapter], features: [...v2Features, admission] });
  await firstDecision(h);
  await h.classify();
  expect(admissions(h)).toEqual([{ ...epoch, reason: "adapter_selected" }, { ...epoch, reason: "loop_started" }]);
  expect(h.of("agent_decide_request_v2")).toHaveLength(1);
});

test("admission: no backend or drive capability means no model request", async () => {
  for (const [feature, reason] of [["provider_drive_epoch_v1", "backend_feature_missing"], ["agent_actions_v2", "drive_features_missing"]] as const) {
    const h = await harness({ features: [admission, feature] });
    await h.classify();
    expect(admissions(h)).toEqual([{ ...epoch, reason }]);
    expect(h.of("agent_decide_request_v2")).toHaveLength(0);
    expect(h.of("agent_decide_request_v1")).toHaveLength(0);
  }
});

test("admission: only a negotiated current epoch can report a permission refusal", async () => {
  for (const enabled of [false, true]) {
    const h = await harness({ denied: [host], features: enabled ? [...v2Features, admission] : v2Features });
    await h.classify();
    expect(admissions(h)).toEqual(enabled ? [{ ...epoch, reason: "permission_missing" }] : []);
    expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  }
});

test("admission: an adapter verdict of unknown starts the v2 loop", async () => {
  const h = await harness({ adapters: [adapter] });
  await firstDecision(h);
  expect(h.of("agent_decide_request_v1")).toHaveLength(0);
});

const plan = (kind: "article", method: "url" | null = "url") => ({
  adapter_id: adapter.id, adapter_version: adapter.version,
  verdict: { kind, adapter_id: adapter.id, adapter_version: adapter.version, evidence: [] },
  decisive_rule: "rule:test", target_ref: method === null ? null : { selector: "a", shadow_selector: null, fingerprint: "f" },
  method, url: null, required_consequence: method === null ? "none" : "download", access_mode: "delegated", terms_consent: null,
  expected_work: { kind: "doi", value: doi }, effect_graph: null, route_origin: null,
  revalidation: { target_cardinality: 1, max_selector_length: 100, max_wait_ms: 0 },
});
const downloadAdapter: AdapterSpec = { ...adapter, download: { selector: "a", requireKind: "article", method: "url" } };

// Paired offline policy evaluation. The scripted chooser sees only the
// observation. Score the DOM effect, not a predicted or fabricated download.
const routes = {
  text: `<button>Formats</button>`,
  icon: `<button aria-label="Formats"><span>+</span></button>`,
  nested: `<button><span>Formats</span></button>`,
  menu: `<button aria-expanded="false" aria-haspopup="menu">Formats</button>`,
  toolbar: `<div role="toolbar"><button>Formats</button></div>`,
  title: `<button title="Formats" aria-label="Formats"></button>`,
};
const distractions = {
  citation: `<button>Cite</button>`,
  disabled: `<button disabled>Formats</button>`,
  related: `<a href="/related?session=QSECRET">Related work</a>`,
  search: `<input type="search" aria-label="Search">`,
  sort: `<select aria-label="Order"><option>Recent</option></select>`,
};
for (const [layout, route] of Object.entries(routes)) {
  for (const [noise, distractor] of Object.entries(distractions)) {
    for (const mode of ["enabled", "no-v2", "no-backend", "no-telemetry"] as const) {
      test(`article opportunity: ${layout}, ${noise}, ${mode}`, async () => {
        const features = mode === "no-telemetry" ? v2Features :
          [...(mode === "no-v2" ? v1Features : mode === "no-backend" ? [] : v2Features), admission];
        const h = await harness({ features, adapters: [adapter], plan: () => plan("article", null),
          job: { unknown_count: 0 }, html: `<title>Article</title><main>${distractor}<section>${route}</section></main>` });
        const target = h.win.document.querySelector("section button")!;
        target.addEventListener("click", () => {
          target.setAttribute("aria-expanded", "true");
          target.insertAdjacentHTML("afterend", `<button>Read article</button>`);
        });
        await h.classify();
        await flush();
        if (mode === "no-v2" || mode === "no-backend") {
          expect(admissions(h).map(frame => frame["reason"])).toEqual(["adapter_selected",
            mode === "no-v2" ? "v2_feature_missing" : "backend_feature_missing"]);
          expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
          expect(h.pageCalls).toHaveLength(0);
          return;
        }
        await h.started();
        const first = await h.decision(1);
        const choice = observationOf(first).controls.find(c => !c.disabled && c.label === "Formats")!;
        await h.answer(first, { kind: "click", control: choice.id });
        const second = await h.decisionAfterWaits(2);
        expect(observationOf(second).controls.some(c => c.label === "Read article")).toBe(true);
        expect(observationOf(second).history[0]).toContain("+1 control");
        if (layout === "menu") expect(observationOf(second).history[0]).toContain("expanded");
        expect(JSON.stringify(h.frames)).not.toContain("QSECRET");
        await h.answer(second, { kind: "blocked", blocker: "not_found" });
        await h.settle();
        expect(h.of("agent_decide_request_v2")).toHaveLength(2);
        expect(admissions(h).map(frame => frame["reason"])).toEqual(mode === "no-telemetry" ? [] : ["adapter_selected", "loop_started"]);
      });
    }
  }
}

test("a classification-only article cannot spend a replacement offer while the planner is running", async () => {
  let changed: Promise<void> | undefined;
  const h = await harness({ adapters: [adapter], plan: () => {
    changed = h.update(store => ({ ...store, activeJobs: store.activeJobs.map(job => ({
      ...job, generic_drive_epoch: { ...localEpoch, ordinal: localEpoch.ordinal + 1 },
    })) }));
    return plan("article", null);
  } });
  await h.classify();
  await changed;
  await flush();
  expect(h.job()?.generic_drive_epoch?.ordinal).toBe(localEpoch.ordinal + 1);
  expect(h.job()?.unknown_count).toBe(1);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.pageCalls).toHaveLength(0);
});

test("a menu that moves as it expands reports only the controls the model can see", async () => {
  const h = await harness({ html: `<main><button aria-expanded="false" aria-controls="panel">Formats</button><div id="panel"></div></main>` });
  const button = h.win.document.querySelector("button")!;
  button.addEventListener("click", () => {
    button.insertAdjacentHTML("beforebegin", `<select aria-label="Empty"></select><button>Cite</button>`);
    button.setAttribute("aria-expanded", "true");
    h.win.document.getElementById("panel")!.innerHTML = "<button>Read</button>";
  });
  const first = await firstDecision(h);
  const menu = controlID(first, "Formats");
  await h.answer(first, { kind: "click", control: menu });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).history).toEqual([`click ${menu} -> page changed: +2 controls, control ${menu} expanded`]);
  expect(observationOf(second).text).toContain(`Control ${menu}: controls ${controlID(second, "Read")}`);
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a redirect during a decision clears the previous page's repeat budget at the same control position", async () => {
  const h = await harness({ html: "<main><button>More</button></main>" });
  let frame = await firstDecision(h);
  for (let n = 2; n <= 3; n++) {
    await h.answer(frame, { kind: "click", control: controlID(frame, "More") });
    frame = await h.decisionAfterWaits(n);
  }
  expect(observationOf(frame).history.at(-1)).toContain("different route");
  h.tabs.patch(tabID, { url: `https://${host}/next` });
  h.win.document.querySelector("button")!.textContent = "Continue";
  await h.answer(frame, { kind: "click", control: controlID(frame, "More") });
  const next = await h.decision(4);
  await h.answer(next, { kind: "click", control: controlID(next, "Continue") });
  const after = await h.decisionAfterWaits(5);
  expect(observationOf(after).history.at(-1)).toBe(`click ${controlID(next, "Continue")} -> no page change`);
  await h.answer(after, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("rerendered control ids in menu hints do not reset an unchanged attempt", async () => {
  const html = `<button aria-controls="panel">Formats</button><div id="panel"><button>Read</button></div>`;
  const h = await harness({ html: `<main>${html}</main>` });
  const main = h.win.document.querySelector("main")!;
  main.addEventListener("click", () => { main.innerHTML = html; });
  let frame = await firstDecision(h);
  for (let n = 1; n <= 3; n++) {
    const control = controlID(frame, "Formats");
    expect(observationOf(frame).text).toContain(`Control ${control}: controls ${controlID(frame, "Read")}`);
    await h.answer(frame, { kind: "click", control });
    await h.tick();
    if (n < 3) frame = await h.decision(n + 1);
  }
  await h.settle();
  expect(gates(h).map(gate => gate.payload["gate"])).toEqual(["budget_exhausted"]);
});

test("identical sibling buttons have separate repeat budgets and a warning before exhaustion", async () => {
  const h = await harness({ features: [...v2Features, admission], html: `<main><button>More</button><button>More</button></main>` });
  let frame = await firstDecision(h);
  for (const [i, index] of [0, 0, 1, 0].entries()) {
    const obs = observationOf(frame);
    if (i === 2) expect(obs.history.at(-1)).toContain("different route");
    await h.answer(frame, { kind: "click", control: obs.controls[index!]!.id });
    await h.tick();
    if (i < 3) frame = await h.decision(i + 2);
  }
  await h.settle();
  expect(h.of("agent_decide_request_v2")).toHaveLength(4);
  expect(admissions(h).at(-1)).toEqual({ ...epoch, reason: "budget_exhausted" });
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["budget_exhausted"]);
});

// Repeated actions on pages that never come back exactly as they were.

const words = ["amber", "birch", "cedar", "delta", "ember", "fjord", "grove", "heath"];
/** Render `n` of one article: another clock, request id and tip, other
 * unrelated links before the controls, and new control ids. */
const churned = (n: number) => `<h1>Example article</h1><p>Abstract text.</p><p>Published by an example society.</p>
<p>Checked at 10:0${n}:17, request a${n}f93c0${n}</p><p>Today: ${words[n]}</p>
<a href="/topics/${words[n]}?nonce=${n}">${words[n]} news</a>${n % 2 ? `<a href="/topics/${words[n]}/more">More ${words[n]}</a>` : ""}
<button type="button">Try again</button><button type="button">Formats</button>`;
const notRun = "not run: it led nowhere new before";
const clicksOf = (h: Harness) => h.pageCalls.filter(call => call.op === "click").length;
/** Three clicks on "Try again", each answered by nothing but churn. */
async function churnedClicks(waits: boolean) {
  const h = await harness({ html: `<title>Example article</title><main>${churned(0)}</main>` });
  const main = h.win.document.querySelector("main")!;
  let render = 0;
  main.addEventListener("click", event => {
    if ((event.target as unknown as Element).textContent === "Formats") main.insertAdjacentHTML("beforeend", `<button type="button">Download PDF</button>`);
    else main.innerHTML = churned(++render);
  });
  let n = 1;
  let frame = await firstDecision(h);
  const advice: string[] = [];
  for (let click = 1; click <= 3; click++) {
    await h.answer(frame, { kind: "click", control: controlID(frame, "Try again") });
    frame = await h.decisionAfterWaits(++n);
    advice.push(observationOf(frame).history.at(-1)!);
    if (!waits) continue;
    await h.answer(frame, { kind: "wait" });
    await h.paused();
    main.innerHTML = churned(++render);
    frame = await h.decisionAfterWaits(++n);
    expect(observationOf(frame).history.at(-1)).toMatch(/^wait -> page changed/);
  }
  expect(advice[0]).not.toContain("progress");
  expect(advice[1]).toContain("After one more try this action is refused");
  expect(advice[2]).toContain("will not run again here");
  expect(clicksOf(h)).toBe(3);
  return { h, frame, n };
}

for (const waits of [false, true])
  test(`a click that only churns the page is refused after three tries${waits ? " with waits between them" : ""}; another action still runs and frees it`, async () => {
    const run = await churnedClicks(waits);
    const h = run.h;
    let { frame, n } = run;
    await h.answer(frame, { kind: "click", control: controlID(frame, "Try again") });
    frame = await h.decisionAfterWaits(++n);
    expect(observationOf(frame).history.at(-1)).toContain(notRun);
    expect(clicksOf(h)).toBe(3);
    await h.answer(frame, { kind: "click", control: controlID(frame, "Formats") });
    frame = await h.decisionAfterWaits(++n);
    // The menu is a new state: the old action may work now.
    await h.answer(frame, { kind: "click", control: controlID(frame, "Try again") });
    frame = await h.decisionAfterWaits(++n);
    expect(clicksOf(h)).toBe(5);
    await h.answer(frame, { kind: "click", control: controlID(frame, "Formats") });
    frame = await h.decisionAfterWaits(++n);
    h.setBeforePage(async request => {
      if (request.op === "click") await h.downloads.onCreated.emit({ id: 901, tabId: tabID, url: `https://${host}/file`, state: "in_progress" });
    });
    await h.answer(frame, { kind: "click", control: controlID(frame, "Download PDF") });
    await until(() => clicksOf(h) === 7);
    h.downloads.items.set(901, { id: 901, tabId: tabID, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 123, mime: "application/pdf", state: "complete" });
    const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
    expect((await h.settle()).payload["outcome"]).toBe("success");
    await completing;
    expect(gates(h)).toHaveLength(0);
  });

test("a model that keeps choosing a refused action ends the attempt without another dispatch", async () => {
  const run = await churnedClicks(false);
  const h = run.h;
  let { frame, n } = run;
  for (let refusal = 1; refusal <= 3; refusal++) {
    await h.answer(frame, { kind: "click", control: controlID(frame, "Try again") });
    if (refusal < 3) frame = await h.decisionAfterWaits(++n);
  }
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  expect(gates(h).map(gate => gate.payload)).toEqual([{ ...epoch, gate: "budget_exhausted" }]);
  await until(() => h.of("provider_outcome").length === 1);
  expect(String(h.of("provider_outcome")[0]!.payload["detail"])).toContain("had already led nowhere new");
  expect(clicksOf(h)).toBe(3);
  expect(h.of("agent_decide_request_v2")).toHaveLength(6);
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
});

test("a sign-in page that arrives with the last refused choice still goes to the person", async () => {
  const run = await churnedClicks(false);
  const h = run.h;
  let { frame, n } = run;
  for (let refusal = 1; refusal <= 3; refusal++) {
    if (refusal === 3) h.win.document.querySelector("main")!.innerHTML =
      `<h1>Sign in</h1><label>Password <input type="password"></label><button type="button">Sign in</button>`;
    await h.answer(frame, { kind: "click", control: controlID(frame, "Try again") });
    if (refusal < 3) frame = await h.decisionAfterWaits(++n);
  }
  expect((await h.settle()).payload["outcome"]).toBe("cancelled");
  expect(gates(h).map(gate => gate.payload["gate"])).toEqual(["credentials_required"]);
  expect(clicksOf(h)).toBe(3);
});

const readsOf = (h: Harness) => h.pageCalls.filter(call => call.op === "pdf_begin").length;
const refusedBody = (status: number) => new Response("<html>No access</html>", { status, headers: { "content-type": "text/html" } });

for (const ending of ["complete", "interrupted"] as const)
  test(`save_pdf: a download ${ending} during ID persistence frees the offscreen document for the next save`, async () => {
    const h = await harness({ fetch: async () => new Response("%PDF-1.7 example") });
    const first = await firstDecision(h);
    // Let download() return the ID, but hold the storage write. Chrome
    // delivers terminal events independently of that write.
    const writing = Promise.withResolvers<void>();
    const resume = Promise.withResolvers<void>();
    const save = h.backend.save;
    h.backend.save = async store => {
      if (store.activeJobs.some(job => job.generic_drive_epoch?.in_flight_download_id === 901)) {
        writing.resolve();
        await resume.promise;
      }
      await save(store);
    };
    await h.answer(first, { kind: "save_pdf", control: controlID(first, "PDF") });
    await writing.promise;
    h.downloads.items.set(901, { ...h.downloads.items.get(901)!, filename: `/tmp/papio/${jobID}/paper.pdf`,
      fileSize: 16, mime: "application/pdf", state: ending });
    const terminal = h.downloads.onChanged.emit({ id: 901, state: { current: ending } });
    await until(() => !h.offscreen.open);
    expect(h.offscreen.blobs.size).toBe(0);
    resume.resolve();
    let after = 0, tuple = epoch;
    if (ending === "complete") {
      await h.paused();
      expect((await h.settle()).payload["outcome"]).toBe("success");
      await terminal;
      await h.tick();
      tuple = { ...epoch, drive_attempt_id: "agent-attempt-2", ordinal: 1 };
      after = await h.driveNext(tuple, `https://${host}/article/two`, articleHTML);
    } else {
      await terminal;
      expect(h.of("download_complete")).toHaveLength(0);
    }
    const second = await h.decisionAfterWaits(2);
    await h.answer(second, { kind: "save_pdf", control: controlID(second, "PDF") });
    await until(() => h.downloads.started.length === 2);
    await h.paused();
    expect(h.offscreen).toMatchObject({ open: true, created: 2, closed: 1 });
    h.downloads.items.set(902, { ...h.downloads.items.get(902)!, filename: `/tmp/papio/${jobID}/paper.pdf`,
      fileSize: 16, mime: "application/pdf", state: "complete" });
    const completing = h.downloads.onChanged.emit({ id: 902, state: { current: "complete" } });
    expect((await h.settle(after, tuple)).payload["outcome"]).toBe("success");
    await completing;
    expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual(ending === "complete" ? [901, 902] : [902]);
    expect(h.offscreen).toMatchObject({ open: false, created: 2, closed: 2 });
    expect(gates(h)).toHaveLength(0);
  });

test("save_pdf: completion before the ID arrives frees the blob and survives a stalled ID write", async () => {
  const h = await harness({ fetch: async () => new Response("%PDF-1.7 example") });
  const first = await firstDecision(h);
  const writing = Promise.withResolvers<void>();
  const resume = Promise.withResolvers<void>();
  const save = h.backend.save;
  h.backend.save = async store => {
    if (store.activeJobs.some(job => job.generic_drive_epoch?.in_flight_download_id === 901)) {
      writing.resolve();
      await resume.promise;
    }
    await save(store);
  };
  h.downloads.afterCreate = async id => {
    h.downloads.items.set(id, { ...h.downloads.items.get(id)!, filename: `/tmp/papio/${jobID}/paper.pdf`,
      fileSize: 16, mime: "application/pdf", state: "complete" });
    await h.downloads.onChanged.emit({ id, state: { current: "complete" } });
  };
  await h.answer(first, { kind: "save_pdf", control: controlID(first, "PDF") });
  await writing.promise;
  await until(() => !h.offscreen.open);
  expect(h.offscreen.blobs.size).toBe(0);
  await h.expire(20_000);
  await until(() => h.downloads.searches.some(query => query.id === 901));
  resume.resolve();
  expect((await h.settle()).payload["outcome"]).toBe("success");
  expect(h.of("download_complete").map(frame => frame.payload["download_id"])).toEqual([901]);
});

test("save_pdf: a file discarded before the ID arrives does not block the next action", async () => {
  const h = await harness({ fetch: async () => new Response("%PDF-1.7 example") });
  const first = await firstDecision(h);
  h.downloads.afterCreate = async id => {
    const item = h.downloads.items.get(id)!;
    await h.downloads.onCreated.emit(item);
    h.downloads.items.set(id, { ...item, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 16, state: "complete" });
    await h.downloads.onChanged.emit({ id, state: { current: "complete" } });
  };
  await h.answer(first, { kind: "save_pdf", control: controlID(first, "PDF") });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).history).toContain("download -> not a PDF (unknown type)");
  expect(h.job()?.generic_drive_epoch?.in_flight_download_id).toBeUndefined();
  expect(h.offscreen.open).toBe(false);
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("save_pdf: a busy offscreen document costs one call, and the expired turn cannot start a download later", async () => {
  const h = await harness({ fetch: async () => new Response("%PDF-1.7 example") });
  const first = await firstDecision(h);
  const previous = Promise.withResolvers<void>();
  Reflect.set(h.bridge, "offscreenTail", previous.promise);
  await h.answer(first, { kind: "save_pdf", control: controlID(first, "PDF") });
  await until(() => readsOf(h) === 1);
  await flush();
  await h.expire(20_000);
  const second = await h.decision(2);
  expect(observationOf(second).history).toContain("save_pdf -> another PDF is still saving");
  expect(Reflect.get(globalThis, "papioAgentPage")?.pdf).toBeUndefined();
  previous.resolve();
  await flush();
  expect(h.offscreen.created).toBe(0);
  expect(h.downloads.started).toHaveLength(0);
  await h.answer(second, { kind: "save_pdf", control: controlID(second, "PDF") });
  await until(() => h.downloads.started.length === 1);
  await h.paused();
  await h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" } });
  const third = await h.decisionAfterWaits(3);
  expect(h.offscreen).toMatchObject({ open: false, created: 1, closed: 1 });
  await h.answer(third, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("save_pdf: the fetch and every chunk share one budget; a stalled second chunk frees the drive", async () => {
  const bytes = new Uint8Array(2 * (1 << 20) + 1);
  bytes.set(new TextEncoder().encode("%PDF-"));
  const h = await harness({ fetch: async () => new Response(bytes) });
  const first = await firstDecision(h);
  h.setBeforePage(request => {
    if (request.op === "pdf_begin") h.advance(110_000);
    if (request.op === "pdf_chunk" && request.index === 0) h.advance(7_000);
  });
  h.setHangPage(request => request.op === "pdf_chunk" && request.index === 1);
  await h.answer(first, { kind: "save_pdf", control: controlID(first, "PDF") });
  await until(() => h.pageCalls.some(call => call.op === "pdf_chunk" && call.index === 1));
  await h.expire(3_000);
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  await h.loopEnded();
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["page_binding_failed"]);
  expect(h.pageCalls.filter(call => call.op === "pdf_chunk").map(call => call.index)).toEqual([0, 1]);
  expect(h.pageCalls.some(call => call.op === "pdf_end")).toBe(true);
  expect(h.offscreen).toMatchObject({ open: false, created: 1, closed: 1 });
  expect(h.downloads.started).toHaveLength(0);
  expect(Reflect.get(h.bridge, "effectGovernorOwner")).toBeUndefined();
});

test("save_pdf: losing the holder during the last chunk creates neither a blob nor a download", async () => {
  const h = await harness({ fetch: async () => new Response("%PDF-1.7 example") });
  const first = await firstDecision(h);
  h.setBeforePage(request => {
    if (request.op === "pdf_chunk") Reflect.set(h.bridge, "lastKnownBrowserHolderGeneration", 2);
  });
  await h.answer(first, { kind: "save_pdf", control: controlID(first, "PDF") });
  expect((await h.settle()).payload["outcome"]).toBe("unknown");
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["authority_lost"]);
  expect(h.offscreen).toMatchObject({ open: false, created: 1, closed: 1, pdfs: [] });
  expect(h.downloads.started).toHaveLength(0);
});

test("a page change after a failed save ends the failure hint even when the PDF control keeps its ID", async () => {
  const h = await harness({ fetch: async () => refusedBody(403) });
  const first = await firstDecision(h);
  const pdf = controlID(first, "PDF");
  h.setBeforePage(request => {
    if (request.op === "pdf_end") h.win.document.querySelector("p")!.textContent = "Full text is now available.";
  });
  await h.answer(first, { kind: "save_pdf", control: pdf });
  const second = await h.decision(2);
  expect(controlID(second, "PDF")).toBe(pdf);
  expect(observationOf(second).history.at(-2)).toContain(`save_pdf ${pdf} -> not a PDF`);
  expect(observationOf(second).history.at(-1)).toBe("page changed");
  await h.answer(second, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a link whose save_pdf returned HTML is not read again on the unchanged page; the model hears which control failed and can open it", async () => {
  let fetches = 0;
  const h = await harness({
    fetch: async () => { fetches++; return refusedBody(403); },
    sites: { [`https://${host}/article/one/pdf`]: "<title>No access</title><main><h1>Purchase access</h1></main>" },
  });
  const first = await firstDecision(h);
  const pdf = controlID(first, "PDF");
  await h.answer(first, { kind: "save_pdf", control: pdf });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).history).toEqual([
    `save_pdf ${pdf} -> not a PDF (text/html, 403). Try open ${pdf} to read what the link returns, or another control`]);
  const spent = fetches;
  await h.answer(second, { kind: "save_pdf", control: pdf });
  const third = await h.decisionAfterWaits(3);
  expect(observationOf(third).history.at(-1)).toContain(`save_pdf ${pdf} -> not run: it failed and the page has not changed. Try open ${pdf}`);
  expect(readsOf(h)).toBe(1);
  expect(fetches).toBe(spent);
  await h.answer(third, { kind: "open", control: pdf });
  const fourth = await h.decisionAfterWaits(4);
  expect(observationOf(fourth).history.at(-1)).toBe(`open ${pdf} -> navigated to ${host}/article/one/pdf`);
  expect(observationOf(fourth).text.join(" ")).toContain("Purchase access");
  expect(gates(h)).toHaveLength(0);
  await h.answer(fourth, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a PDF the server prepares after a failed save_pdf is saved by the same action after a wait, though the page never changed", async () => {
  let ready = false;
  const h = await harness({ fetch: async () => ready
    ? new Response("%PDF-1.7 example", { headers: { "content-type": "application/pdf" } }) : refusedBody(202) });
  const first = await firstDecision(h);
  const pdf = controlID(first, "PDF");
  await h.answer(first, { kind: "save_pdf", control: pdf });
  const second = await h.decisionAfterWaits(2);
  await h.answer(second, { kind: "save_pdf", control: pdf });
  const third = await h.decisionAfterWaits(3);
  expect(readsOf(h)).toBe(1);
  ready = true;
  await h.answer(third, { kind: "wait" });
  await h.paused();
  const fourth = await h.decisionAfterWaits(4);
  expect(observationOf(fourth).revision).toBe(observationOf(first).revision);
  await h.answer(fourth, { kind: "save_pdf", control: pdf });
  await until(() => h.downloads.started.length === 1);
  await h.paused();
  h.downloads.items.set(901, { ...h.downloads.items.get(901)!, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 16, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  expect((await h.settle()).payload["outcome"]).toBe("success");
  await completing;
  expect(gates(h)).toHaveLength(0);
});

test("a save_pdf that keeps failing on a page that churns is refused after three reads", async () => {
  const render = (n: number) => `${churned(n)}<a href="/article/one/pdf">Download PDF</a>`;
  const h = await harness({ html: `<title>Example article</title><main>${render(0)}</main>`, fetch: async () => refusedBody(403) });
  const main = h.win.document.querySelector("main")!;
  let shown = 0;
  h.setBeforePage(request => { if (request.op === "pdf_end") main.innerHTML = render(++shown); });
  let frame = await firstDecision(h);
  for (let attempt = 1; attempt <= 3; attempt++) {
    const pdf = controlID(frame, "Download PDF");
    await h.answer(frame, { kind: "save_pdf", control: pdf });
    frame = await h.decisionAfterWaits(attempt + 1);
    expect(readsOf(h)).toBe(attempt);
    const { history } = observationOf(frame);
    expect(history).toHaveLength(attempt * 2);
    expect(history.at(-2)).toContain(`save_pdf ${pdf} -> not a PDF (text/html, 403)`);
    const change = history.at(-1)!;
    expect(change).toStartWith(`page changed: ${attempt === 2 ? "-1" : "+1"} control`);
    if (attempt === 2) expect(change).toContain("After one more try this action is refused");
    if (attempt === 3) expect(change).toContain("will not run again here");
  }
  const pdf = controlID(frame, "Download PDF");
  const beforeRefusal = observationOf(frame).history;
  await h.answer(frame, { kind: "save_pdf", control: pdf });
  frame = await h.decisionAfterWaits(5);
  expect(observationOf(frame).history).toEqual([...beforeRefusal, expect.stringContaining(`save_pdf ${pdf} -> ${notRun}`)]);
  expect(readsOf(h)).toBe(3);
  expect(gates(h)).toHaveLength(0);
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

const articleAt = `https://${host}/article/one`;
const readerAt = `https://${host}/article/two`;
const loopArticle = (n: number) => `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p>
<p>Visit ${n}</p><p>Today: ${words[n]}</p><a href="${readerAt}">Reader</a><button type="button">Next view</button></main>`;
const loopReader = (n: number) => `<title>Reader</title><main><h1>Reader</h1><p>Nothing to read here.</p>
<p>Visit ${n}</p><p>Today: ${words[n]}</p><button type="button">Next view</button><button type="button">Formats</button></main>`;
for (const route of ["back", "goto", "click", "mixed"] as const)
  for (const waits of [false, true])
    test(`two pages that lead back to each other by ${route}${waits ? " with waits between them" : ""} are a loop: it is refused and another action still runs`, async () => {
      const h = await harness({ html: loopArticle(0), backTo: articleAt, sites: {} });
      let arrivals = 0;
      h.webNavigation.onCommitted.addListener(() => { arrivals++; });
      let n = 1;
      let frame = await firstDecision(h);
      const move = async (step: number) => {
        const away = step % 2 === 1;
        // The query changes on every visit; it never tells pages apart.
        const target = away ? readerAt : route === "goto" ? `${articleAt}?visit=${step}` : articleAt;
        h.sites[target] = away ? loopReader(step) : loopArticle(step);
        const kind = route === "mixed" ? (["open", "back", "click", "goto"] as const)[(step - 1) % 4]!
          : route === "click" ? "click" : away ? "open" : route;
        if (kind === "click") {
          h.pages.get(tabID)!.document.querySelector("button")!.addEventListener("click", () => void h.arrive(tabID, target));
          await h.answer(frame, { kind, control: controlID(frame, "Next view") });
        } else if (kind === "open") await h.answer(frame, { kind, control: controlID(frame, "Reader") });
        else await h.answer(frame, kind === "goto" ? { kind, url: target } : { kind });
        frame = await h.decisionAfterWaits(++n);
      };
      for (let step = 1; step <= 5; step++) {
        await move(step);
        expect(arrivals).toBe(step);
        const line = observationOf(frame).history.at(-1)!;
        expect(line).toContain("navigated to");
        if (step < 4) expect(line).not.toContain("already seen");
        if (step === 4) expect(line).toContain("already seen");
        if (step === 5) expect(line).toContain("will not run again");
        if (!waits) continue;
        await h.answer(frame, { kind: "wait" });
        await h.paused();
        h.pages.get(tabID)!.document.querySelectorAll("p")[2]!.textContent = `Today: ${words[step + 1]}`;
        frame = await h.decisionAfterWaits(++n);
      }
      await move(6);
      expect(arrivals).toBe(5);
      expect(observationOf(frame).history.at(-1)).toContain(notRun);
      expect(observationOf(frame).page.path).toBe("/article/two");
      const formats = controlID(frame, "Formats");
      await h.answer(frame, { kind: "click", control: formats });
      frame = await h.decisionAfterWaits(++n);
      expect(observationOf(frame).history.at(-1)).toBe(`click ${formats} -> no page change`);
      expect(gates(h)).toHaveLength(0);
      expect(JSON.stringify(h.frames)).not.toContain("visit=");
      await h.answer(frame, { kind: "blocked", blocker: "not_found" });
      await h.settle();
    });

const fields = ["Country", "Region", "City", "Library type", "Library", "Branch"];
for (const [name, label, render] of [
  ["a form whose fields change", "Continue", (n: number) => `<h1>Find your library</h1><p>Answer to go on.</p>
<label>${fields[n]} <input type="text"></label><button type="button">Continue</button>`],
  ["numbered steps", "Continue", (n: number) => `<h1>Before you read</h1><p>Read the note.</p><p>Step ${n + 1} of 6</p>
<button type="button">Continue</button>`],
  ["a list that grows", "Load more", (n: number) => `<h1>All issues</h1><p>Shown ${n + 1}</p>
${Array.from({ length: n + 1 }, (_, i) => `<a href="/issue/${i}">Issue ${i}</a>`).join("")}<button type="button">Load more</button>`],
] as const) test(`the same control clicked five times through ${name} is never refused`, async () => {
  const h = await harness({ html: `<title>Example</title><main>${render(0)}</main>` });
  const main = h.win.document.querySelector("main")!;
  let step = 0;
  main.addEventListener("click", () => { main.innerHTML = render(++step); });
  let frame = await firstDecision(h);
  for (let n = 1; n <= 5; n++) {
    await h.answer(frame, { kind: "click", control: controlID(frame, label) });
    frame = await h.decisionAfterWaits(n + 1);
    expect(observationOf(frame).history.at(-1)).toMatch(/^click c\d+ -> page changed(?:: \+1 control)?$/);
  }
  expect(clicksOf(h)).toBe(5);
  expect(gates(h)).toHaveLength(0);
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

/** A results page with no page number: a heading, `fixed` links that never
 * change, article links and "Next". */
const results = (titles: readonly string[], fixed: number) => `<h1>Results</h1><p>Articles in this collection.</p>
${Array.from({ length: fixed }, (_, i) => `<a href="/subject/${i}">Subject ${i}</a>`).join("")}
${titles.map(title => `<a href="/article/${title}">Study of ${title}</a>`).join("")}<button type="button">Next</button>`;
const pageOf = (n: number) => ["coast", "forest", "river", "valley"].map(place => `${words[n]}-${place}`);
/** Answer "Next" with render 1, 2, ... of the list. */
async function pagedList(fixed: number, render: (n: number) => readonly string[]) {
  const h = await harness({ html: `<title>Results</title><main>${results(render(0), fixed)}</main>` });
  const main = h.win.document.querySelector("main")!;
  let shown = 0;
  main.addEventListener("click", () => { main.innerHTML = results(render(++shown), fixed); });
  let frame = await firstDecision(h);
  let n = 1;
  const next = async () => {
    await h.answer(frame, { kind: "click", control: controlID(frame, "Next") });
    frame = await h.decisionAfterWaits(++n);
    return observationOf(frame).history.at(-1)!;
  };
  const end = async () => {
    expect(gates(h)).toHaveLength(0);
    await h.answer(frame, { kind: "blocked", blocker: "not_found" });
    await h.settle();
  };
  return { h, next, end };
}

for (const fixed of [0, 20]) test(`Next through result pages of the same size, heading and text is never refused beside ${fixed} fixed links`, async () => {
  const { h, next, end } = await pagedList(fixed, pageOf);
  for (let click = 1; click <= 6; click++) {
    expect(await next()).toMatch(/^click c\d+ -> page changed$/);
    expect(clicksOf(h)).toBe(click);
  }
  await end();
});

for (const fixed of [0, 20]) test(`Next that replaces only a minority of the links is refused after three tries beside ${fixed} fixed links`, async () => {
  const { h, next, end } = await pagedList(fixed, n => [...pageOf(0), `${words[n]}-news`]);
  expect(await next()).not.toContain("progress");
  expect(await next()).toContain("After one more try this action is refused");
  expect(await next()).toContain("will not run again here");
  expect(await next()).toContain(notRun);
  expect(clicksOf(h)).toBe(3);
  await end();
});

for (const fixed of [0, 20]) test(`Next that only alternates between two result pages is a loop beside ${fixed} fixed links`, async () => {
  const { h, next, end } = await pagedList(fixed, n => pageOf(n % 2));
  for (let click = 1; click <= 3; click++) expect(await next()).not.toContain("already seen");
  expect(await next()).toContain("already seen");
  expect(await next()).toContain("will not run again");
  expect(await next()).toContain(notRun);
  expect(clicksOf(h)).toBe(5);
  await end();
});

/** goto addresses that differ only in their query and all show the page the
 * attempt is already on. */
async function unchangedGotos() {
  const html = `<title>Example article</title><main><h1>Example article</h1><p>Abstract text.</p></main>`;
  const h = await harness({ html });
  const go = async (frame: BrowserMessage, id: string) => {
    const target = `https://${host}/article/one?id=${id}`;
    h.sites[target] = html;
    await h.answer(frame, { kind: "goto", url: target });
  };
  return { h, go, frame: await firstDecision(h) };
}

test("goto addresses that differ only in their query have separate repeat budgets", async () => {
  const run = await unchangedGotos();
  const { h, go } = run;
  let frame = run.frame;
  for (const [i, id] of ["a", "b", "c", "d", "e"].entries()) {
    await go(frame, id);
    frame = await h.decisionAfterWaits(i + 2);
    expect(observationOf(frame).history.at(-1)).toBe("goto -> no page change");
  }
  expect(h.pages.get(tabID)!.location.search).toBe("?id=e");
  expect(gates(h)).toHaveLength(0);
  expect(JSON.stringify(h.frames)).not.toContain("?id=");
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("goto addresses that differ only in their query have separate tries on a page that churns, and one address still runs out", async () => {
  const render = (n: number) => `<title>Example article</title><main><h1>Example article</h1><p>Not available.</p>
<p>Request a${n}f93c0${n}</p></main>`;
  const h = await harness({ html: render(0) });
  let n = 0;
  let frame = await firstDecision(h);
  const go = async (id: string) => {
    const target = `https://${host}/article/one?id=${id}`;
    h.sites[target] = render(++n);
    await h.answer(frame, { kind: "goto", url: target });
    frame = await h.decisionAfterWaits(n + 1);
    return observationOf(frame).history.at(-1)!;
  };
  for (const id of ["a", "b", "c", "d", "e"]) {
    expect(await go(id)).toBe("goto -> page changed");
    expect(h.pages.get(tabID)!.location.search).toBe(`?id=${id}`);
  }
  expect(await go("a")).toContain("After one more try this action is refused");
  expect(await go("a")).toContain("will not run again here");
  // An address not used yet still runs, and does not free the refused one.
  expect(await go("f")).toBe("goto -> page changed");
  expect(await go("a")).toContain(notRun);
  expect(h.pages.get(tabID)!.location.search).toBe("?id=f");
  expect(gates(h)).toHaveLength(0);
  expect(JSON.stringify(h.frames)).not.toContain("?id=");
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a cycle of goto addresses that changes nothing ends at the third use of one address", async () => {
  const run = await unchangedGotos();
  const { h, go } = run;
  let frame = run.frame;
  for (const [i, id] of ["a", "b", "a", "b"].entries()) {
    await go(frame, id);
    frame = await h.decisionAfterWaits(i + 2);
    const line = observationOf(frame).history.at(-1)!;
    if (i < 2) expect(line).toBe("goto -> no page change");
    else expect(line).toContain("Another unchanged repeat ends this attempt");
  }
  await go(frame, "a");
  await h.settle();
  expect(gates(h).map(gate => gate.payload["gate"])).toEqual(["budget_exhausted"]);
  expect(h.of("agent_decide_request_v2")).toHaveLength(5);
});

test("controls that share a label have their own tries on a page that churns", async () => {
  const render = (n: number) => `<h1>Example article</h1><p>Abstract text.</p><p>Today: ${words[n]}</p>
${`<button type="button">Details</button>`.repeat(3)}`;
  const h = await harness({ html: `<title>Example article</title><main>${render(0)}</main>` });
  const main = h.win.document.querySelector("main")!;
  let clicks = 0;
  main.addEventListener("click", () => { main.innerHTML = render(++clicks); });
  let frame = await firstDecision(h);
  for (const [i, index] of [0, 1, 2, 0, 1, 2].entries()) {
    await h.answer(frame, { kind: "click", control: observationOf(frame).controls[index]!.id });
    frame = await h.decisionAfterWaits(i + 2);
    expect(observationOf(frame).history.at(-1)).not.toContain(notRun);
  }
  expect(clicks).toBe(6);
  expect(gates(h)).toHaveLength(0);
  await h.answer(frame, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

for (const outcome of ["exhausted", "unavailable"] as const) {
  test(`decision ${outcome} reports both the admission reason and the terminal gate`, async () => {
    const h = await harness({ features: [...v2Features, admission] });
    const frame = await firstDecision(h);
    await h.reply(frame, "agent_decide_result_v2", { observation_revision: observationOf(frame).revision, outcome });
    await h.settle();
    const reason = outcome === "exhausted" ? "budget_exhausted" : "backend_unavailable";
    expect(admissions(h).at(-1)).toEqual({ ...epoch, reason });
    expect(gates(h).map(frame => frame.payload["gate"])).toEqual([reason]);
    expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  });
}

const refusedPlan = () => ({ assisted: "declared work evidence is missing",
  verdict: { kind: "article", adapter_id: adapter.id, adapter_version: adapter.version, evidence: [] } });

test("admission: an adapter plan the planner refused starts the v2 loop once its render window has passed", async () => {
  const h = await harness({ adapters: [adapter], plan: refusedPlan });
  await firstDecision(h);
  expect(h.of("provider_outcome")).toHaveLength(0);
});

for (const [features, reason] of [
  [[admission], "backend_feature_missing"],
  [[...v1Features, admission], "v2_feature_missing"],
] as const) test(`admission: settled adapter refusal reports ${reason} without a fallback`, async () => {
  const h = await harness({ features: [...features], adapters: [adapter], plan: refusedPlan });
  await h.classify();
  expect(admissions(h)).toEqual([{ ...epoch, reason: "adapter_selected" }, { ...epoch, reason }]);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.of("provider_outcome")).toHaveLength(1);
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

test("admission: a planner with no answer leaves the password prompt to the person", async () => {
  const h = await harness({ adapters: [adapter], plan: () => undefined,
    html: `<main><h1>Sign in</h1><form><input type="password"><button>Continue</button></form></main>` });
  await h.classify();
  await h.started();
  expect((await h.settle()).payload["outcome"]).toBe("cancelled");
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["credentials_required"]);
  expect(h.job()?.status).toBe("auth_pending");
  expect(h.of("agent_decide_request_v2")).toHaveLength(0);
  expect(h.downloads.started).toHaveLength(0);
});

test("admission: an adapter effect that refused starts the v2 loop", async () => {
  const h = await harness({ adapters: [downloadAdapter], plan: () => plan("article"), effect: { ok: false, why: "target missing" } });
  await h.classify();
  await h.started();
  await h.decision(1);
  expect(h.counts().effects).toBe(1);
  expect(h.downloads.started).toHaveLength(0);
});

test("admission: a same-address operator commit during plan revalidation cancels the stale effect", async () => {
  const h = await harness({ adapters: [downloadAdapter], effect: { ok: true, url: `https://${host}/file.pdf` },
    plan: () => {
      if (h.counts().plans === 2)
        void h.webNavigation.onCommitted.emit({ tabId: tabID, frameId: 0, url, transitionType: "typed" });
      return plan("article");
    },
  });
  await h.classify();
  await flush();
  expect(h.counts().plans).toBe(2);
  expect(h.counts().effects).toBe(0);
  expect(h.downloads.started).toHaveLength(0);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
});

test("admission: a click with no result may already have run, so the model cannot repeat it", async () => {
  const click: AdapterSpec = { ...adapter, download: { selector: "a", requireKind: "article", method: "click" } };
  const h = await harness({ adapters: [click], plan: () => ({ ...plan("article"), method: "click" }) });
  await h.classify();
  await flush();
  expect(h.counts().effects).toBe(1);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.drives().has(jobID)).toBe(false);
  expect(h.tabs.removed).not.toContain(tabID);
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
  // The daemon hears of the HTML only when the agent does not take the page.
  expect(h.of("error")).toHaveLength(0);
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
  await h.answer(first, { kind: "blocked", blocker: "not_found" });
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
