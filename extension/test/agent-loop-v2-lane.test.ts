// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The extension lane (dev/plans/agent-actions-v2/spec.md, section 7): the
// sign-in wait starts only on a real sign-in page and ends once the tab has
// settled on a page that is not one, the pages people got stuck on go to the
// v2 loop, and a dead end frees the drive slot for the next paper in the same
// pass.
import { afterEach, expect, test } from "bun:test";
import { findByJob } from "../src/state";
import { INSTITUTIONAL_AUTHENTICATION_CLAIM_FEATURE, type BrowserMessage } from "../src/protocol";
import {
  cleanup, controlID, epoch, firstDecision, flush, harness, host, jobID, observationOf, tabID, until, v2Features, type Harness,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

const idp = "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO?execution=e1s1";
const article = `https://${host}/article/one`;
const refusal = "https://other-publisher.example/user/login?error=organisation_not_recognised";
const refusalHTML = "<title>Access denied</title><main><h1>Your organisation is not recognised</h1><p>Try another way to sign in.</p><a href=\"/help\">Help</a></main>";
const chooser = `https://${host}/action/showLogin?redirectUri=%2Farticle%2Fone`;
const chooserHTML = "<title>Find your institution</title><main><h1>Access through your institution</h1><input type=\"search\" aria-label=\"Institution name\"><button type=\"button\">Continue</button></main>";
const passwordPage = `https://${host}/user/login`;
const passwordHTML = "<title>Sign in</title><main><h1>Sign in</h1><input aria-label=\"Email\"><input type=\"password\" aria-label=\"Password\"><button type=\"button\">Sign in</button></main>";

/** The job's tab reaches the identity provider: the wait starts and the drive
 * slot goes to other work. */
async function atSignIn(h: Harness) {
  await h.arrive(tabID, idp);
  await until(() => h.job()?.status === "auth_pending");
  expect(h.of("auth_pending")).toHaveLength(1);
  expect(h.drives().has(jobID)).toBe(false);
}
/** A top-frame commit with no load event after it. */
async function commit(h: Harness, url: string, qualifiers: string[] = ["server_redirect"]) {
  await h.webNavigation.onCommitted.emit({ tabId: tabID, frameId: 0, url, transitionType: "link", transitionQualifiers: qualifiers });
  h.tabs.patch(tabID, { url, status: "loading" });
  await flush();
}
const entitled = (h: Harness) => h.of("claim_observation").filter(frame => frame.payload["event_kind"] === "entitled_landing");
/** The settle bound after a commit (SIGN_IN_SETTLE_MS). */
const SETTLE_MS = 3_000;
/** Records every settle check the worker runs, so a test can await one that
 * ends with nothing to show (no frame, no state change). */
function settleChecks(h: Harness): Promise<void>[] {
  const runs: Promise<void>[] = [];
  const settle = Reflect.get(h.bridge, "settleSignInPage") as (tab: number, marker?: object) => Promise<void>;
  Reflect.set(h.bridge, "settleSignInPage", (tab: number, marker?: object) => {
    const run = settle.call(h.bridge, tab, marker);
    runs.push(run);
    return run;
  });
  return runs;
}

test("lane: a commit off the identity provider ends the sign-in wait only once the page settles, before any load event", async () => {
  const h = await harness();
  await atSignIn(h);
  await commit(h, article);
  // A commit alone may be a relay hop: the wait holds.
  expect(h.job()?.status).toBe("auth_pending");
  expect(h.of("auth_returned")).toHaveLength(0);
  // Nothing else committed within the bound, and the page asks for nothing.
  await h.fire(SETTLE_MS);
  await until(() => h.job()?.status === "awaiting_download");
  expect(h.of("auth_returned")).toHaveLength(1);
  expect(h.drives().has(jobID)).toBe(true);
});

test("lane: a redirect relay between two identity-provider pages keeps the sign-in wait", async () => {
  // The identity provider's page here shows no credential field (a SAML
  // auto-post), so only the relay rule keeps the wait.
  const h = await harness({ sites: { [idp]: "<title>Continue</title><main><form action=\"/sso\"><button>Continue</button></form></main>" } });
  const settles = settleChecks(h);
  await atSignIn(h);
  await commit(h, "https://relay.example.org/sso/continue?token=RELAY", ["client_redirect"]);
  await commit(h, "https://login.openathens.net/auth/example.edu/ABC123", ["client_redirect"]);
  await h.fire(SETTLE_MS);
  expect(settles).toHaveLength(1);
  await Promise.all(settles);
  expect(h.job()?.status).toBe("auth_pending");
  expect(h.of("auth_returned")).toHaveLength(0);
  expect(h.drives().has(jobID)).toBe(false);
});

test("lane: a publisher credential form after the identity provider keeps the sign-in wait", async () => {
  const form = "https://other-publisher.example/session/continue";
  const h = await harness({ sites: { [form]: passwordHTML } });
  const settles = settleChecks(h);
  await atSignIn(h);
  await h.arrive(tabID, form);
  await h.fire(SETTLE_MS);
  expect(settles).toHaveLength(1);
  await Promise.all(settles);
  expect(h.job()?.status).toBe("auth_pending");
  expect(h.of("auth_returned")).toHaveLength(0);
});

for (const [label, target] of [["a refusal page whose path spells login", refusal], ["a second identity-provider hop", "https://login.openathens.net/auth/example.edu/ABC123"]] as const)
  test(`lane: the identity provider returning to ${label} ${label.startsWith("a second") ? "keeps" : "ends"} the sign-in wait as soon as it loads`, async () => {
    const h = await harness({ sites: { [refusal]: refusalHTML } });
    await atSignIn(h);
    await h.arrive(tabID, target);
    if (label.startsWith("a second")) {
      await flush();
      expect(h.job()?.status).toBe("auth_pending");
      expect(h.of("auth_returned")).toHaveLength(0);
      expect(h.drives().has(jobID)).toBe(false);
      return;
    }
    // No timer ran: the load completed with no credential field.
    await until(() => h.of("auth_returned").length === 1);
    // The article agent reads the refusal, nothing re-enters the wait, and
    // nothing reports the paper entitled.
    await h.started();
    const first = await h.decision(1);
    expect(observationOf(first).page.host).toBe("other-publisher.example");
    expect(h.of("auth_pending")).toHaveLength(1);
    expect(entitled(h)).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  });

test("lane: a username-first sign-in page on a login-like path is a sign-in wait", async () => {
  const page = `https://${host}/auth/login`;
  const h = await harness({ sites: { [page]: "<title>Sign in</title><main><form action=\"/auth/next\"><label>Account <input autocomplete=\"username\" name=\"acct\"></label><button>Next</button></form></main>" } });
  await h.arrive(tabID, page);
  await until(() => h.job()?.status === "auth_pending");
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
});

test("lane: a publisher page whose path spells login but shows no credential field goes to the article agent, not to a wait", async () => {
  const h = await harness({ sites: { [chooser]: chooserHTML } });
  await h.arrive(tabID, chooser);
  await h.started();
  const first = await h.decision(1);
  expect(observationOf(first).controls.map(control => control.label)).toContain("Institution name");
  expect(h.of("auth_pending")).toHaveLength(0);
  expect(h.job()?.status).toBe("accepted");
});

test("lane: a publisher page whose path spells login and shows a password field is a sign-in wait", async () => {
  const h = await harness({ sites: { [passwordPage]: passwordHTML } });
  await h.arrive(tabID, passwordPage);
  await until(() => h.job()?.status === "auth_pending");
  expect(h.of("auth_pending")).toHaveLength(1);
  expect(h.drives().has(jobID)).toBe(false);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  // Leaving it for a page that settles ends the wait like leaving an
  // identity provider.
  await h.arrive(tabID, article);
  await until(() => h.job()?.status === "awaiting_download");
});

// --- a dead end frees the lane -----------------------------------------------

const queuedJob = "job_lane_queued";
const queuedURL = "https://queued.example/paper";
/** The owner drives a v2 attempt; a paper that needs no sign-in waits in the
 * drive queue behind it. */
async function ownerAndQueued(h: Harness): Promise<BrowserMessage> {
  const first = await firstDecision(h);
  await h.inbound("job_offer", { openurl: queuedURL, provider_hosts: ["queued.example"], access_mode: "delegated",
    expires_at: "2030-01-01T00:00:00Z", requires_auth: false }, true, queuedJob);
  await until(() => findByJob(h.backend.store, queuedJob) !== undefined);
  expect(findByJob(h.backend.store, queuedJob)?.tab_id).toBe(-1);
  expect(h.tabs.created).toHaveLength(0);
  return first;
}
const queuedOpened = (h: Harness) => (findByJob(h.backend.store, queuedJob)?.tab_id ?? -1) >= 0;
const ownerOutcomes = (h: Harness) => h.of("provider_outcome").filter(frame => frame.job_id === jobID).map(frame => frame.payload["outcome"]);

for (const ending of ["tab closed", "cancelled", "blocked no_access", "budget exhausted"] as const)
  test(`lane: an owner whose attempt ends (${ending}) frees the drive slot, and the queued paper opens without a timer`, async () => {
    const h = await harness({ providerHosts: [host] });
    const first = await ownerAndQueued(h);
    if (ending === "tab closed") await h.tabs.remove(tabID);
    else if (ending === "cancelled") await h.inbound("cancel", {});
    else if (ending === "blocked no_access") {
      await h.answer(first, { kind: "blocked", blocker: "no_access" });
      await h.settle();
    } else {
      await h.reply(first, "agent_decide_result_v2", { observation_revision: observationOf(first).revision, outcome: "exhausted" });
      await h.settle();
    }
    await until(() => queuedOpened(h));
    expect(h.tabs.created.map(tab => tab.url)).toEqual([queuedURL]);
    // Exactly one message releases the owner's claim (claims handoff, 5.2).
    expect(ownerOutcomes(h)).toEqual(ending === "tab closed" ? ["cancelled"] : ending === "cancelled" ? []
      : ending === "blocked no_access" ? ["no_entitlement"] : ["ui_changed"]);
  });

test("lane: repeatedly choosing a denied goto spends the refusal budget and frees the drive once", async () => {
  const h = await harness({ providerHosts: [host], denied: ["closed.example"] });
  const route = { kind: "goto", url: "https://closed.example/reader?ticket=PRIVATE" } as const;
  let frame = await ownerAndQueued(h);
  for (let i = 0; i < 3; i++) {
    await h.answer(frame, route);
    frame = await h.decision(i + 2);
    expect(observationOf(frame).history.at(-1)).toContain(i === 0 ? "no access" : "not run");
  }
  await h.answer(frame, route);
  await h.settle();
  await until(() => queuedOpened(h));
  expect(h.tabs.navigations.some(nav => nav.tabID === tabID)).toBe(false);
  expect(h.of("agent_gate_v2").map(frame => frame.payload["gate"])).toEqual(["budget_exhausted"]);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(1);
  expect(ownerOutcomes(h)).toEqual(["ui_changed"]);
  expect(JSON.stringify(h.frames)).not.toContain("PRIVATE");
});

// --- sign-in in a child tab --------------------------------------------------

test("lane: a sign-in page in a child tab the agent opened is waited on there, and the page the child settles on becomes the job's landing", async () => {
  const viewer = "https://viewer.example/session/login";
  const h = await harness({
    html: `<title>Example article</title><main><a href="${viewer}" target="_blank">Viewer</a></main>`,
    sites: { [viewer]: passwordHTML },
  });
  const surfaced: number[] = [];
  const surface = Reflect.get(h.bridge, "surfaceWorkTab") as (tab: number) => Promise<void>;
  Reflect.set(h.bridge, "surfaceWorkTab", (tab: number) => { surfaced.push(tab); return surface.call(h.bridge, tab); });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "open", control: controlID(first, "Viewer") });
  const result = await h.settle();
  expect(result.payload).toMatchObject({ ...epoch, outcome: "cancelled" });
  const child = h.tabs.list().find(tab => tab.url === viewer)!.id!;
  await until(() => h.job()?.status === "auth_pending");
  // The job keeps its own surface; the child tab is the one brought forward.
  expect(h.job()?.tab_id).toBe(tabID);
  expect(surfaced).toEqual([child]);
  expect(h.drives().has(jobID)).toBe(false);
  await h.tabs.completeNavigation(tabID);
  expect(h.job()?.status).toBe("auth_pending");
  expect(h.of("auth_returned")).toHaveLength(0);
  // The publisher returns before the next permit arrives. The spent tuple
  // cannot run again, but that is not evidence of adapter drift.
  const landing = "https://viewer.example/doc/1";
  h.sites[landing] = `<main><h1>Example article</h1><a href="/doc/1.pdf?download=true">Download PDF</a></main>`;
  await h.arrive(child, landing);
  await until(() => h.of("auth_returned").length === 1);
  expect(h.job()).toMatchObject({ tab_id: child, claim_tab_id: tabID });
  expect(h.of("provider_outcome")).toHaveLength(0);
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(1);
  const after = h.frames.length;
  const successor = { ...epoch, ordinal: 1 };
  await h.inbound("job_offer", { openurl: landing, provider_hosts: ["viewer.example"], access_mode: "delegated",
    expires_at: "2030-01-01T00:00:00Z", requires_auth: false, drive_attempt_id: epoch.drive_attempt_id,
    drive_ordinal: successor.ordinal, drive_strategy: epoch.strategy, drive_revision: epoch.revision });
  const start = await h.request("provider_drive_epoch_start_request", after);
  expect(start.payload).toMatchObject(successor);
  await h.reply(start, "provider_drive_epoch_start_result", { ...successor, outcome: "started" });
  const second = await h.decision(2);
  expect(observationOf(second).page.host).toBe("viewer.example");
  await h.answer(second, { kind: "click", control: controlID(second, "Download PDF") });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started[0]?.url).toBe("https://viewer.example/doc/1.pdf?download=true");
  expect(h.of("provider_outcome")).toHaveLength(0);
  expect(h.tabs.created).toHaveLength(1);
});

test("lane: closing the child tab while it shows the sign-in page ends the wait and forgets the paper", async () => {
  const viewer = "https://viewer.example/session/login";
  const h = await harness({
    html: `<title>Example article</title><main><a href="${viewer}" target="_blank">Viewer</a></main>`,
    sites: { [viewer]: passwordHTML },
  });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "open", control: controlID(first, "Viewer") });
  await h.settle();
  const child = h.tabs.list().find(tab => tab.url === viewer)!.id!;
  await until(() => h.job()?.status === "auth_pending");
  await h.tabs.remove(child);
  await until(() => h.job() === undefined);
  expect(h.of("auth_returned")).toHaveLength(0);
  // A sign-in the person closed is not a cancellation (ADR-0028 section 6);
  // a claim-bound surface reports owner_closed instead (background tests).
  expect(h.of("provider_outcome").filter(frame => frame.job_id === jobID)).toHaveLength(0);
});

// --- an occupied effect lane is a wait, not a failure ---------------------

/** The daemon's answer while another paper's permit holds the one effect lane. */
async function laneOccupied(h: Harness, after = 0): Promise<void> {
  const frame = await h.request("provider_drive_epoch_start_request", after);
  await h.reply(frame, "provider_drive_epoch_start_result", { ...epoch, outcome: "stale", detail: "effect lane is occupied" });
}
const LANE_RETRY_MS = 5_000;
const latch = (h: Harness) => (h.job() as { agent_fallback_attempt?: string } | undefined)?.agent_fallback_attempt;

test("lane: a start answered 'effect lane is occupied' frees the drive slot, settles nothing, and starts the same tuple on the next pass", async () => {
  const h = await harness();
  await h.classify();
  await laneOccupied(h);
  await until(() => !h.drives().has(jobID));
  expect(latch(h)).toBeUndefined();
  expect(h.of("agent_gate_v2")).toHaveLength(0);
  expect(h.of("provider_drive_epoch_result_request")).toHaveLength(0);
  expect(h.of("provider_outcome")).toHaveLength(0);
  expect(h.job()).toMatchObject({ status: "accepted", tab_id: tabID });

  // The next pass takes the drive slot again and asks for the same tuple.
  const before = h.frames.length;
  await h.fire(LANE_RETRY_MS);
  await until(() => h.drives().has(jobID));
  await h.fire(2_500);
  const again = await h.request("provider_drive_epoch_start_request", before);
  expect(again.payload).toMatchObject(epoch);
  await h.reply(again, "provider_drive_epoch_start_result", { ...epoch, outcome: "started" });
  const first = await h.decision(1);
  expect(observationOf(first).page.host).toBe(host);
});

test("lane: a lane that never frees ends the attempt as failed once the attempt deadline passes", async () => {
  const h = await harness();
  await h.classify();
  await laneOccupied(h);
  await until(() => !h.drives().has(jobID));
  h.advance(10 * 60_000);
  const before = h.frames.length;
  await h.fire(LANE_RETRY_MS);
  await h.fire(2_500);
  await laneOccupied(h, before);
  await until(() => h.of("provider_outcome").length === 1);
  expect(h.of("provider_outcome")[0]!.payload["outcome"]).toBe("ui_changed");
});

test("lane: a start answered stale for a superseded tuple keeps today's handling", async () => {
  const h = await harness();
  await h.classify();
  const frame = await h.request("provider_drive_epoch_start_request");
  await h.reply(frame, "provider_drive_epoch_start_result", { ...epoch, outcome: "stale", detail: "drive epoch is stale" });
  await until(() => h.of("provider_outcome").length === 1);
  expect(h.timers.some(timer => timer.ms === LANE_RETRY_MS)).toBe(false);
});

// --- a sign-in wait with no sign-in form holds nothing (live run 2026-12-11) ---

test("lane: a sign-in wait whose page shows no sign-in form holds no institution, and the institution's queued paper opens", async () => {
  const resolver = "https://resolver.example.edu";
  const h = await harness({
    html: `<title>Viewer</title><header><button type="button">MyAccount</button></header><main><p>Loading...</p></main>`,
    providerHosts: [host, "resolver.example.edu"], features: [...v2Features, INSTITUTIONAL_AUTHENTICATION_CLAIM_FEATURE],
    resolverOrigins: [resolver], job: { requires_auth: true, institution_origin: resolver },
  });
  // The paper's sign-in passed without input: the institution's session is live.
  await h.update(store => ({ ...store, authEvidenceByOrigin: { [resolver]: h.now() } }));
  const first = await firstDecision(h);
  // The institution's next paper waits for the one drive slot.
  await h.inbound("job_offer", { openurl: `${resolver}/openurl?id=2`, provider_hosts: ["resolver.example.edu"], access_mode: "delegated",
    expires_at: "2030-01-01T00:00:00Z", requires_auth: true }, true, queuedJob);
  await until(() => findByJob(h.backend.store, queuedJob) !== undefined);
  expect(findByJob(h.backend.store, queuedJob)?.tab_id).toBe(-1);
  // The model reports a sign-in on the loading viewer; the page does not change.
  await h.answer(first, { kind: "blocked", blocker: "sign_in" });
  await h.paused();
  h.advance(30_000);
  await h.tick();
  await h.settle();
  await until(() => queuedOpened(h));
  expect(h.tabs.created.map(tab => tab.url)).toEqual([`${resolver}/openurl?id=2`]);
  expect(h.job()).toMatchObject({ status: "auth_pending", signin_unconfirmed: true });
  expect(h.backend.store.signInWallsByOrigin ?? {}).toEqual({});
});
