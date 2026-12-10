// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The extension lane (dev/plans/agent-actions-v2/spec.md, section 7): the
// sign-in wait starts only on a real sign-in page and ends at the first commit
// off it, the pages people got stuck on go to the v2 loop, and a dead end
// frees the drive slot for the next paper in the same pass.
import { afterEach, expect, test } from "bun:test";
import { findByJob } from "../src/state";
import type { BrowserMessage } from "../src/protocol";
import { cleanup, controlID, epoch, firstDecision, flush, harness, host, jobID, observationOf, tabID, until, type Harness } from "./agent-loop-v2-harness";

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

for (const [label, target] of [["an article page", article], ["a refusal page whose path spells login", refusal], ["a second identity-provider hop", "https://login.openathens.net/auth/example.edu/ABC123"]] as const)
  test(`lane: a commit from the identity provider to ${label} ${label.startsWith("a second") ? "keeps" : "ends"} the sign-in wait before any load event`, async () => {
    const h = await harness({ sites: { [refusal]: refusalHTML } });
    await atSignIn(h);
    await commit(h, target);
    if (label.startsWith("a second")) {
      expect(h.job()?.status).toBe("auth_pending");
      expect(h.of("auth_returned")).toHaveLength(0);
      expect(h.drives().has(jobID)).toBe(false);
      return;
    }
    await until(() => h.job()?.status === "awaiting_download");
    expect(h.of("auth_returned")).toHaveLength(1);
    // The drive slot came back at the commit.
    expect(h.drives().has(jobID)).toBe(true);
    if (target !== refusal) return;
    // The refusal loads: the article agent reads it, nothing re-enters the
    // wait, and nothing reports the paper entitled.
    await h.arrive(tabID, refusal);
    await h.started();
    const first = await h.decision(1);
    expect(observationOf(first).page.host).toBe("other-publisher.example");
    expect(h.of("auth_pending")).toHaveLength(1);
    expect(entitled(h)).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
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
  // Leaving it ends the wait like leaving an identity provider.
  await commit(h, article);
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

// --- sign-in in a child tab --------------------------------------------------

test("lane: a sign-in page in a child tab the agent opened is waited on in that tab, and leaving it ends the wait", async () => {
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
  await h.webNavigation.onCommitted.emit({ tabId: child, frameId: 0, url: "https://viewer.example/doc/1", transitionType: "form_submit", transitionQualifiers: [] });
  await until(() => h.of("auth_returned").length === 1);
  expect(h.job()?.status).toBe("awaiting_download");
  await until(() => h.drives().has(jobID));
});
