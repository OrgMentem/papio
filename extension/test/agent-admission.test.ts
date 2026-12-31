// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Papers that took a browser drive and then left it with no decision, or
// after one, without a page that refused them.
import { afterEach, expect, test } from "bun:test";
import type { BridgeDeps } from "../src/background";
import { agentPageReadiness } from "../src/agent-dom";
import { planExecution, planGeneric, type GenericCandidate } from "../src/plan";
import { agentPage } from "../src/agent-page";
import {
  adapter, cleanup, controlID, epoch, firstDecision, flush, gates, harness, host, jobID, observationOf, tabID, until, url, type Harness,
  type HarnessOptions,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

const pdf = `https://${host}/article/one.pdf`;
const candidate: GenericCandidate = { strategy_id: "generic-citation-pdf/1", strategy_version: "1", url: pdf } as GenericCandidate;
const depsOf = (h: Harness) => Reflect.get(h.bridge, "deps") as BridgeDeps;
const outcomes = (h: Harness) => h.of("provider_outcome").map(frame => frame.payload["outcome"]);

/** The page reports this ready state; undefined means it never answers. */
function readyState(h: Harness, state: "loading" | "interactive"): void {
  const scripting = depsOf(h).scripting;
  const run = scripting.executeScript.bind(scripting);
  scripting.executeScript = async injection => injection.func === agentPageReadiness
    ? [{ result: { readyState: state, textLength: 100 } }] : run(injection);
}

/** Pass the loop's one-second waits until `done`. */
async function waits(h: Harness, done: () => boolean): Promise<void> {
  for (let turn = 0; turn < 150 && !done(); turn++) {
    await until(() => done() || h.timers.some(timer => timer.ms === 1000));
    if (!done()) await h.tick();
  }
  expect(done()).toBe(true);
}

// --- a page whose load event never comes ------------------------------------

for (const state of ["interactive", "loading"] as const)
  test(`a page that never finishes its load ${state === "interactive" ? "is read once its document is parsed" : "stops the attempt while its document is unparsed"}`, async () => {
    const target = "https://publisher.example/article/full";
    const h = await harness({ autoNavigate: false, sites: { [target]: "<title>Full text</title><main><p>Body.</p><button type=\"button\">Accept</button></main>" } });
    const first = await firstDecision(h);
    readyState(h, state);
    await h.answer(first, { kind: "goto", url: target });
    await until(() => h.tabs.navigations.length === 1);
    await h.arrive(tabID, target);
    h.tabs.patch(tabID, { status: "loading" });
    if (state === "loading") {
      await waits(h, () => gates(h).length > 0);
      expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["navigation_failed"]);
      return;
    }
    await waits(h, () => h.of("agent_decide_request_v2").length === 2);
    const second = await h.decision(2);
    expect(observationOf(second).page).toMatchObject({ host: "publisher.example", path: "/article/full" });
    expect(observationOf(second).history).toEqual(["goto -> navigated to publisher.example/article/full"]);
    // The accepted document costs no second load wait before the action.
    const before = h.now();
    await h.answer(second, { kind: "click", control: controlID(second, "Accept") });
    await until(() => h.pageCalls.some(call => call.op === "click"));
    expect(h.now()).toBe(before);
    expect(gates(h)).toHaveLength(0);
  });

test("a navigation that never answers returns the model to the page it left", async () => {
  const h = await harness({ autoNavigate: false });
  const first = await firstDecision(h);
  readyState(h, "interactive");
  await h.answer(first, { kind: "goto", url: "https://publisher.example/slow" });
  await until(() => h.tabs.navigations.length === 1);
  h.tabs.patch(tabID, { url: `https://${host}/article/one?session=QSECRET#frag`, status: "loading", pendingUrl: "https://publisher.example/slow" });
  await waits(h, () => h.of("agent_decide_request_v2").length === 2);
  const second = await h.decision(2);
  expect(observationOf(second).page.host).toBe(host);
  expect(observationOf(second).history).toEqual(["goto -> the page did not load"]);
  expect(gates(h)).toHaveLength(0);
});

test("a pending navigation with no readiness reply needs the original live revision to continue", async () => {
  const h = await harness({ autoNavigate: false });
  const first = await firstDecision(h);
  const target = "https://publisher.example/slow?token=PRIVATE";
  await h.answer(first, { kind: "goto", url: target });
  await until(() => h.tabs.navigations.length === 1);
  h.tabs.patch(tabID, { url, status: "loading", pendingUrl: target });
  const second = await h.decisionAfterWaits(2);
  expect(observationOf(second).revision).toBe(observationOf(first).revision);
  expect(observationOf(second).history).toEqual(["goto -> the page did not load"]);
  await h.answer(second, { kind: "goto", url: target });
  const third = await h.decision(3);
  expect(observationOf(third).history.at(-1)).toContain("not run");
  expect(h.tabs.navigations).toHaveLength(1);
  expect(JSON.stringify(h.frames)).not.toContain("PRIVATE");
  await h.answer(third, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

for (const changed of [false, true]) test(`a stale read after a rejected goto ${changed ? "cannot revive a tab the person took" : "can rebind the original page"}`, async () => {
  const h = await harness();
  const first = await firstDecision(h);
  const scripting = depsOf(h).scripting;
  const run = scripting.executeScript.bind(scripting);
  let stale = false;
  h.tabs.update = async () => {
    stale = true;
    throw new Error("Navigation failed");
  };
  scripting.executeScript = async injection => {
    if (stale && injection.func === agentPage) {
      stale = false;
      if (changed) await h.arrive(tabID, "https://elsewhere.example/", { transitionType: "typed" });
      return [{ result: { ok: false, reason: "stale" } }];
    }
    return run(injection);
  };
  await h.answer(first, { kind: "goto", url: "https://publisher.example/try" });
  if (changed) {
    await h.settle();
    expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["authority_lost"]);
    expect(h.of("agent_decide_request_v2")).toHaveLength(1);
  } else {
    const second = await h.decision(2);
    expect(observationOf(second).revision).toBe(observationOf(first).revision);
    expect(observationOf(second).history).toEqual(["goto -> the page did not load"]);
    await h.answer(second, { kind: "blocked", blocker: "not_found" });
    await h.settle();
  }
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
});

test("a new tab lost before the first read cannot reopen the same link on the unchanged article", async () => {
  const target = "https://publisher.example/reader?token=PRIVATE";
  const h = await harness({ html: `<main><a href="${target}" target="_blank">Reader</a></main>` });
  const first = await firstDecision(h);
  const create = h.tabs.create.bind(h.tabs);
  h.tabs.create = async props => {
    const child = await create(props);
    h.tabs.forget(child.id!);
    return child;
  };
  await h.answer(first, { kind: "open", control: controlID(first, "Reader") });
  const second = await h.decision(2);
  expect(observationOf(second).history.at(-1)).toContain("the new tab closed");
  await h.answer(second, { kind: "click", control: controlID(second, "Reader") });
  const third = await h.decision(3);
  expect(observationOf(third).history.at(-1)).toContain("not run");
  expect(h.tabs.created).toHaveLength(1);
  // The refused click did not dispatch a page action. A download with
  // this origin as its referrer still belongs to the person.
  await h.downloads.onCreated.emit({ id: 950, url: "https://files.example/unrelated.pdf",
    referrer: `https://${host}/`, startTime: new Date(h.now()).toISOString(), state: "in_progress" });
  expect(h.job()?.generic_drive_epoch?.in_flight_download_id).toBeUndefined();
  expect(JSON.stringify(h.frames)).not.toContain("PRIVATE");
  await h.answer(third, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("losing the page reply after a download click cannot dispatch the click twice", async () => {
  const h = await harness();
  const first = await firstDecision(h);
  const scripting = depsOf(h).scripting;
  const run = scripting.executeScript.bind(scripting);
  scripting.executeScript = async injection => {
    const result = await run(injection);
    return injection.func === agentPage && h.pageCalls.at(-1)?.op === "click" ? [] : result;
  };
  const action = { kind: "click", control: controlID(first, "Download PDF") } as const;
  await h.answer(first, action);
  await h.answer(await h.decision(2), action);
  const third = await h.decision(3);
  expect(h.pageCalls.filter(call => call.op === "click")).toHaveLength(1);
  expect(observationOf(third).history.at(-1)).toContain("already tried");
  await h.answer(third, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a stuck load that the person navigated away from still ends the attempt", async () => {
  const h = await harness({ autoNavigate: false });
  const first = await firstDecision(h);
  readyState(h, "interactive");
  await h.arrive(tabID, "https://elsewhere.example/", { transitionType: "typed" });
  h.tabs.patch(tabID, { status: "loading" });
  await h.answer(first, { kind: "click", control: controlID(first, "Download PDF") });
  await waits(h, () => gates(h).length > 0);
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["authority_lost"]);
  expect(h.pageCalls.some(call => call.op === "click")).toBe(false);
});

// --- a deterministic download that broke ------------------------------------

/** The deterministic candidate holds its started permit and its download. */
async function candidateDownload(options: HarnessOptions = {}): Promise<Harness> {
  const h = await harness({ genericCandidates: [candidate], ...options });
  const classified = h.classify();
  await h.started();
  await classified;
  await until(() => h.downloads.started.length === 1);
  await flush();
  return h;
}

test("an interrupted candidate download hands its permit to the agent, which settles it once", async () => {
  const h = await candidateDownload();
  const after = h.frames.length;
  await h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" }, error: { current: "NETWORK_FAILED" } });
  await h.started(after);
  const first = await h.decision(1);
  expect(h.drives().has(jobID)).toBe(true);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
  // The same permit, not a second one.
  expect(h.of("provider_drive_epoch_start_request").map(frame => frame.payload["ordinal"])).toEqual([0, 0]);
  expect(h.downloads.started).toHaveLength(1);
  await h.answer(first, { kind: "blocked", blocker: "not_found" });
  expect((await h.settle()).payload).toMatchObject({ ...epoch, outcome: "unknown" });
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
});

for (const [name, options, error] of [
  ["the person cancelled it", {}, "USER_CANCELED"],
  ["the daemon has no agent actions v2", { features: ["agent_fallback_v1", "provider_drive_epoch_v1", "effect_permit_v1"] }, "NETWORK_FAILED"],
] as const)
  test(`an interrupted candidate download settles as cancelled when ${name}, and no late retry reports drift`, async () => {
    const h = await candidateDownload(options as HarnessOptions);
    const ended = h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" }, error: { current: error } });
    expect((await h.settle()).payload["outcome"]).toBe("cancelled");
    await ended;
    expect(h.drives().has(jobID)).toBe(false);
    // The classify retry that was pending when the download broke.
    await h.classify();
    await flush();
    expect(outcomes(h)).toEqual([]);
    expect(h.of("agent_decide_request_v2")).toHaveLength(0);
  });

for (const ending of ["is interrupted", "is refused by the browser"] as const)
  test(`a PDF address whose download ${ending} goes to the agent`, async () => {
    const h = await harness();
    h.tabs.patch(tabID, { url: pdf });
    h.downloads.failDownload = ending === "is refused by the browser";
    await h.tabs.onUpdated.emit(tabID, { status: "complete" }, h.tabs.snapshot(tabID)!);
    expect(h.downloads.started).toHaveLength(1);
    if (ending === "is interrupted")
      await h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" }, error: { current: "SERVER_FORBIDDEN" } });
    await h.started();
    await h.decision(1);
    expect(h.drives().has(jobID)).toBe(true);
  });

test("a PDF address whose download the browser refuses frees the drive without the agent", async () => {
  const h = await harness({ features: ["provider_drive_epoch_v1", "effect_permit_v1"] });
  h.tabs.patch(tabID, { url: pdf });
  h.downloads.failDownload = true;
  await h.tabs.onUpdated.emit(tabID, { status: "complete" }, h.tabs.snapshot(tabID)!);
  await flush();
  expect(h.drives().has(jobID)).toBe(false);
  expect(outcomes(h)).toEqual([]);
});

// --- classification without a drive -----------------------------------------

test("a page read after its drive was released takes a drive again instead of reporting drift", async () => {
  const h = await harness();
  h.drives().clear();
  await h.classify();
  await flush();
  expect(outcomes(h)).toEqual([]);
  expect(h.drives().has(jobID)).toBe(true);
  await h.fire(2_500);
  await h.started();
  await h.decision(1);
});

test("a page read while another paper drives waits for its turn instead of reporting drift", async () => {
  const h = await harness();
  h.drives().clear();
  h.drives().set("job_other", { tabID: 5, token: {} });
  await h.classify();
  await flush();
  expect(outcomes(h)).toEqual([]);
  expect([...h.drives().keys()]).toEqual(["job_other"]);
  expect((Reflect.get(h.bridge, "queuedDriveJobIDs") as Set<string>).has(jobID)).toBe(true);
  expect(h.of("agent_decide_request_v2")).toHaveLength(0);
});

test("an unregistered page whose security check has passed goes to the agent", async () => {
  const h = await harness({ job: { challenge_blocked: true, challenge_host: host, challenge_kind: "cloudflare" } });
  const scripting = depsOf(h).scripting;
  const run = scripting.executeScript.bind(scripting);
  scripting.executeScript = async injection => injection.func.name === "assessDrivenPage"
    ? [{ result: { kind: "normal" } }] : run(injection);
  h.drives().clear();
  await h.classify();
  await flush();
  expect(h.job()?.challenge_blocked).toBeUndefined();
  if (h.of("provider_drive_epoch_start_request").length === 0) await h.fire(2_500);
  await h.started();
  await h.decision(1);
  expect(gates(h)).toHaveLength(0);
  expect(outcomes(h)).toEqual([]);
});

test("a finished PDF that waits for the daemon is not reported as a lost attempt", async () => {
  const h = await harness({ job: { agent_fallback_attempt: `${jobID}\u0000${epoch.drive_attempt_id}\u00000\u0000generic\u00001`, generic_terminal: true } as never });
  Reflect.get(h.bridge, "completedDownloadTabs").set(jobID, tabID);
  await h.classify();
  await flush();
  expect(gates(h)).toHaveLength(0);
  expect(outcomes(h)).toEqual([]);
});

// --- an adapter that ends without an effect ---------------------------------

for (const answer of ["empty", "exception"] as const)
  test(`a settled adapter page gets a model decision when planning fails (${answer})`, async () => {
    const h = await harness({ adapters: [adapter], plan: () => {
      if (answer === "exception") throw new Error("Cannot plan");
      return undefined;
    } });
    const first = await firstDecision(h);
    expect(observationOf(first).controls.some(c => c.label === "Download PDF")).toBe(true);
    expect(outcomes(h)).toEqual([]);
    await h.answer(first, { kind: "blocked", blocker: "not_found" });
    await h.settle();
  });

for (const pass of ["adapter", "generic", "generic revalidation"] as const)
  test(`a stalled ${pass} read gives the page to the agent and its late answer cannot download`, async () => {
    const h = await harness(pass === "adapter" ? { adapters: [adapter] } : { genericCandidates: [candidate] });
    const scripting = depsOf(h).scripting;
    const run = scripting.executeScript.bind(scripting);
    const entered = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    let reads = 0;
    scripting.executeScript = async injection => {
      if (injection.func === (pass === "adapter" ? planExecution : planGeneric) &&
          ++reads === (pass === "generic revalidation" ? 2 : 1)) {
        entered.resolve();
        await release.promise;
      }
      return run(injection);
    };
    const classification = h.classify();
    await entered.promise;
    await h.expire(20_000);
    await classification;
    await h.started();
    const first = await h.decision(1);
    release.resolve();
    await flush();
    expect(h.downloads.started).toHaveLength(0);
    expect(outcomes(h)).toEqual([]);
    expect(h.of("provider_drive_epoch_start_request")).toHaveLength(1);
    await h.answer(first, { kind: "blocked", blocker: "not_found" });
    await h.settle();
    expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  });

test("a late missing plan cannot spend a successor offer", async () => {
  const h = await harness({ adapters: [adapter] });
  const scripting = depsOf(h).scripting;
  const run = scripting.executeScript.bind(scripting);
  scripting.executeScript = async injection => {
    if (injection.func !== planExecution) return run(injection);
    await h.update(store => ({ ...store, activeJobs: store.activeJobs.map(job => ({
      ...job, generic_drive_epoch: { ...job.generic_drive_epoch!, ordinal: 1 },
    })) }));
    return [];
  };
  await h.classify();
  await flush();
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  expect(h.drives().has(jobID)).toBe(true);
  expect(outcomes(h)).toEqual([]);
});

const loginPlan = { verdict: { kind: "login" }, method: null, target_ref: null, url: null };

for (const plan of [loginPlan, { verdict: { kind: "login" }, assisted: "declared work evidence is missing" }])
  test(`a publisher sign-in page with ${"assisted" in plan ? "no work evidence" : "no automatic route"} goes to the agent`, async () => {
    const h = await harness({ adapters: [adapter], plan: () => plan });
    await h.classify();
    await h.started();
    const first = await h.decision(1);
    expect(outcomes(h)).toEqual([]);
    await h.answer(first, { kind: "blocked", blocker: "no_access" });
    await h.settle();
    expect(outcomes(h)).toEqual(["no_entitlement"]);
  });

for (const change of ["password", "operator navigation", "assisted mode"] as const)
  test(`a configured login route stops for ${change} after classification`, async () => {
    const h = await harness({
      adapters: [{ ...adapter, accountIdParam: "accountid", federatedLogin: "https://sp.example/sso?entityID={entityID}" }],
      plan: () => loginPlan, autoNavigate: false,
      ...(change === "password" ? { html: `<main><form><input type="password"><button>Sign in</button></form></main>` } : {}),
    });
    Reflect.get(h.bridge, "proquestAccountIDs").set(jobID, "12345");
    Reflect.get(h.bridge, "loginEntityIDs").set(jobID, "https://idp.example.edu/entity");
    if (change === "assisted mode") {
      h.setBeforePage(async request => {
        if (request.op === "observe")
          await h.update(store => ({ ...store, activeJobs: store.activeJobs.map(job => ({ ...job, access_mode: "assisted" })) }));
      });
    } else if (change === "operator navigation") {
      const get = h.tabs.get.bind(h.tabs);
      h.tabs.get = async id => {
        const tab = await get(id);
        if (h.counts().plans > 0) {
          h.tabs.get = get;
          h.tabs.patch(id, { url: "https://elsewhere.example/" });
          await h.webNavigation.onCommitted.emit({ tabId: id, frameId: 0, url: "https://elsewhere.example/", transitionType: "typed" });
        }
        return tab;
      };
    }
    await h.classify();
    await flush();
    expect(h.tabs.navigations).toEqual([]);
    expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
    if (change === "password") expect(h.job()?.status).toBe("auth_pending");
    else if (change === "assisted mode") expect(h.job()?.access_mode).toBe("assisted");
    else expect(h.tabs.snapshot(tabID)?.url).toBe("https://elsewhere.example/");
  });

test("a configured account route that already ran leaves a publisher chooser for the model", async () => {
  const h = await harness({ adapters: [{ ...adapter, accountIdParam: "accountid" }], plan: () => loginPlan });
  Reflect.get(h.bridge, "proquestAccountIDs").set(jobID, "12345");
  Reflect.get(h.bridge, "accountIdAppended").add(jobID);
  const first = await firstDecision(h);
  expect(h.tabs.navigations).toEqual([]);
  expect(outcomes(h)).toEqual([]);
  await h.answer(first, { kind: "blocked", blocker: "not_found" });
  await h.settle();
});

test("a publisher sign-in page that asks for a password still waits for the person", async () => {
  const h = await harness({ adapters: [adapter], plan: () => loginPlan,
    html: "<title>Sign in</title><main><input aria-label=\"Email\"><input type=\"password\" aria-label=\"Password\"><button type=\"button\">Sign in</button></main>" });
  await h.classify();
  await h.started();
  await until(() => h.job()?.status === "auth_pending");
  expect(h.of("agent_decide_request_v2")).toHaveLength(0);
  expect(gates(h).map(frame => frame.payload["gate"])).toEqual(["credentials_required"]);
  expect(h.drives().has(jobID)).toBe(false);
});

test("a publisher sign-in page frees the drive when the agent is not available", async () => {
  const h = await harness({ adapters: [adapter], plan: () => loginPlan, features: ["provider_drive_epoch_v1", "effect_permit_v1"] });
  await h.classify();
  await flush();
  expect(h.drives().has(jobID)).toBe(false);
  expect(outcomes(h)).toEqual([]);
});
