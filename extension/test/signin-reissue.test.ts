import { expect, test } from "bun:test";
import { Window } from "happy-dom";
import type { AgentPageObservation, ControlV2 } from "../src/agent-page";
import {
  checkSignInReissue, isSignInStepURL, isStaleRequestTab, signInPageEmbeds, signInPageFailed, signInPageNamesFailure, signInPagePrompts, signInPageRelays,
  signInPageReplaceable,
} from "../src/signin-reissue";

const fence = { opened_at: 1, last_navigation_at: 2, activity_at: 3 };
const lifecycle = { operatorPresent: async () => true, reissueFenceHolds: async () => true };

test("a transient tab read failure keeps the stale sign-in decision for recovery", async () => {
  const tabs = { get: async () => { throw new Error("unavailable"); } };
  expect(await checkSignInReissue(lifecycle, { tabs }, () => undefined, "job", 1, fence)).toBe("retry");
});

test("unknown window focus protects a selected sign-in form even with an unchanged fence", async () => {
  const tabs = { get: async () => ({ id: 1, active: true, windowId: 2, url: "https://login.microsoftonline.com/login" }) };
  const windows = { get: async () => { throw new Error("unavailable"); } };
  expect(await checkSignInReissue(lifecycle, { tabs, windows }, () => undefined, "job", 1, fence)).toBe("cancel");
  expect(await checkSignInReissue(lifecycle, { tabs, windows: { get: async () => ({ id: 2, focused: false }) } },
    () => undefined, "job", 1, fence)).toBe("unchanged");
});

const observed = (page: Partial<AgentPageObservation> = {}): AgentPageObservation => ({
  ok: true, page: { host: "", path: "/", title: "", content_type: "text/html" }, text: [], controls: [], revision: "",
  has_password: false, has_username: false, username_only_form: false, ...page,
});
const control = (role: ControlV2["role"], label: string): ControlV2 => ({ id: "c1", role, label, disabled: false });
const article = "https://publisher.example/doi/two-factor-authentication-for-authors";
const step = "https://publisher.example/login/step";
const idp = "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO?execution=e1s2";

test("a sign-in step is a whole path segment, not a word inside an article address", () => {
  expect(isSignInStepURL(step)).toBe(true);
  expect(isSignInStepURL("https://publisher.example/user/login.action")).toBe(true);
  expect(isSignInStepURL(article)).toBe(false);
  expect(isSignInStepURL("https://publisher.example/authors/professor")).toBe(false);
});

test("a second factor asks for the person; an article about second factors does not", () => {
  expect(signInPagePrompts(observed({ controls: [control("textbox", "One-time code")] }), "https://publisher.example/session")).toBe(true);
  const approval = observed({ text: ["We sent a push to your device. Approve the sign-in to continue."] });
  expect(signInPagePrompts(approval, step)).toBe(true);
  expect(signInPagePrompts(approval, idp)).toBe(true);
  expect(signInPagePrompts(approval, article)).toBe(false);
  expect(signInPagePrompts(observed({ text: ["A verification code study"], controls: [control("textbox", "Search")] }), article)).toBe(false);
});

test("a short redirect notice is a relay; a refusal, a chooser and a document are not", () => {
  expect(signInPageRelays(observed())).toBe(true);
  expect(signInPageRelays(observed({ text: ["You are being redirected."], controls: [control("button", "Continue")] }))).toBe(true);
  expect(signInPageRelays(observed({ text: ["Your organisation is not recognised"], controls: [control("link", "Help")] }))).toBe(false);
  expect(signInPageRelays(observed({ text: ["Please wait"], controls: [control("textbox", "Institution")] }))).toBe(false);
  expect(signInPageRelays(observed({ page: { host: "", path: "/", title: "", content_type: "application/pdf" } }))).toBe(false);
});

test("a terminal failure is named by the page and leaves nothing to do", () => {
  const tab = { url: idp, title: "Login Service" };
  expect(signInPageFailed(observed({ text: ["Authentication failed"] }), tab)).toBe(true);
  expect(signInPageFailed(observed({ text: ["Something went wrong"] }), { ...tab, title: "Login Service - Error" })).toBe(true);
  const errorTab = { ...tab, title: "Login Service - Error" };
  expect(signInPageFailed(observed({ text: ["Sorry, there was a problem logging you in. Contact the help desk."] }), errorTab)).toBe(true);
  expect(signInPageFailed(observed({ text: ["Please wait while we are logging you in."] }), errorTab)).toBe(false);
  expect(signInPageFailed(observed({ text: ["Authentication failed"], controls: [control("button", "Try again")] }), tab)).toBe(false);
  expect(signInPageFailed(observed({ text: ["Authentication failed"], has_password: true }), tab)).toBe(false);
  expect(signInPageFailed(observed(), { ...tab, title: "Login Service - Error" })).toBe(false);
  expect(signInPageFailed(observed({ text: ["Choose a method"] }), tab)).toBe(false);
});

test("reported trouble on an error page outweighs its progress wording", () => {
  const error = { url: idp, title: "Login Service - Error" };
  for (const line of [
    "An error occurred while logging you in.",
    "An error has occurred. Please wait and try again.",
    "A problem occurred while signing you in. If the problem persists, contact the help desk.",
    "We are having trouble logging you in.",
    "We ran into some trouble. Please wait a few minutes.",
    "Something went wrong while completing your sign-in.",
    "We could not complete your request. Please wait and try again.",
  ]) {
    expect(signInPageFailed(observed({ text: [line] }), error), line).toBe(true);
    expect(signInPageReplaceable(observed({ text: [line] }), error), line).toBe(true);
  }
  expect(signInPageFailed(observed({ text: ["Please wait", "An error occurred"] }), error)).toBe(true);
});

test("a relay, an approval, a credential and a challenge still hold on an error page", () => {
  const error = { url: idp, title: "Login Service - Error" };
  for (const line of [
    "You are being redirected. If you have trouble, select Continue.",
    "Please wait while we are logging you in. Trouble signing in? Contact the help desk.",
    "Redirecting. Having problems signing in, contact the help desk.",
    "Please wait. Do not refresh this page, to avoid errors.",
    "Please wait. Should an error occur, contact the help desk.",
  ]) expect(signInPageFailed(observed({ text: [line] }), error), line).toBe(false);
  const text = ["An error occurred while logging you in."];
  for (const page of [
    observed({ text: [...text, "Approve the sign-in to continue."] }),
    observed({ text, has_password: true }),
    observed({ text, controls: [control("textbox", "One-time code")] }),
    observed({ text, controls: [control("button", "Continue")] }),
    observed({ text, gate: "challenge_required" }),
  ]) expect(signInPageReplaceable(page, error)).toBe(false);
  // Without a recognized error page, the wording alone is no proof.
  expect(signInPageFailed(observed({ text }), { ...error, title: "Login Service" })).toBe(false);
});

test("a fresh route replaces an unread page only on the stale-request title, and never a challenge or a prompt", () => {
  const stale = { url: idp, title: "Login Service - Stale Request" };
  const error = { url: idp, title: "Login Service - Error" };
  expect(signInPageReplaceable(undefined, stale)).toBe(true);
  expect(signInPageReplaceable(observed({ text: ["Stale Request"] }), stale)).toBe(true);
  expect(signInPageReplaceable(observed({ gate: "challenge_required" }), stale)).toBe(false);
  expect(signInPageReplaceable(observed({ has_password: true }), stale)).toBe(false);
  expect(signInPageReplaceable(undefined, error)).toBe(false);
  expect(signInPageReplaceable(observed({ text: ["Something went wrong"] }), error)).toBe(true);
  expect(signInPageReplaceable(observed({ text: ["Something went wrong"], gate: "challenge_required" }), error)).toBe(false);
  expect(signInPageReplaceable(observed({ text: ["Something went wrong"] }), { ...error, pendingUrl: idp })).toBe(false);
});

test("a stale-request title does not count once the tab is on its way elsewhere", () => {
  const tab = { url: idp, title: "Login Service - Stale Request" };
  expect(isStaleRequestTab(tab)).toBe(true);
  expect(isStaleRequestTab({ ...tab, pendingUrl: idp })).toBe(false);
  expect(isStaleRequestTab({ ...tab, title: "Password expired" })).toBe(false);
});

test("a service provider's exception title proves the page dead unread, but never stale", () => {
  const tab = { url: "https://connect.publisher.example.test/ShibAuth/deliverInstCredentials", title: "shibsp::ConfigurationException" };
  expect(isStaleRequestTab(tab)).toBe(false);
  expect(signInPageReplaceable(undefined, tab)).toBe(true);
  expect(signInPageReplaceable(observed({ text: ["The system encountered an error."] }), tab)).toBe(true);
  expect(signInPageReplaceable(observed({ has_password: true }), tab)).toBe(false);
  expect(signInPageReplaceable(observed({ gate: "challenge_required" }), tab)).toBe(false);
  expect(signInPageReplaceable(undefined, { ...tab, pendingUrl: idp })).toBe(false);
  expect(signInPageReplaceable(undefined, { ...tab, title: "Handling shibsp::ConfigurationException in practice" })).toBe(false);
});

test("off the identity provider, only a page that names its failure and offers nothing to do is a dead end", () => {
  const tab = { url: "https://proxy.example.test/session", title: "Example" };
  const text = ["An error occurred. Your session could not start."];
  expect(signInPageNamesFailure(observed({ text, controls: [control("link", "Help")] }), tab)).toBe(true);
  expect(signInPageNamesFailure(observed({ text }), { ...tab, pendingUrl: idp })).toBe(false);
  for (const page of [
    observed({ text: ["Two-step login required"] }),
    observed({ text: ["If an error occurs, contact the help desk."] }),
    observed({ text, has_password: true }),
    observed({ text, username_only_form: true }),
    observed({ text, gate: "credentials_required" }),
    observed({ text, gate: "challenge_required" }),
    observed({ text, controls: [control("textbox", "Enter the 6-digit code")] }),
    observed({ text, controls: [control("button", "Send me a push"), control("button", "Call me")] }),
    observed({ text: [...text, "Enter the verification code we sent you."] }),
    observed({ text: [...text, "Approve the sign-in request on your phone."] }),
    observed({ text: ["You are being redirected. Please wait."] }),
    observed(),
  ]) expect(signInPageNamesFailure(page, tab)).toBe(false);
});

test("a visible frame or field is reported, also inside an open shadow root; hidden ones are not", () => {
  const globals = globalThis as { document?: unknown };
  const before = globals.document;
  const embeds = (html: string, size = 100, shadow = false): boolean => {
    const { document } = new Window();
    let root: { innerHTML: string } = document.body;
    if (shadow) {
      const host = document.createElement("div");
      document.body.appendChild(host);
      root = host.attachShadow({ mode: "open" });
    }
    root.innerHTML = html;
    const all = (from: { querySelectorAll(selector: string): Iterable<unknown> }) => [...from.querySelectorAll("*")];
    for (const element of [...all(document), ...(shadow ? all(root as unknown as Parameters<typeof all>[0]) : [])])
      (element as { getBoundingClientRect: unknown }).getBoundingClientRect = () => ({ width: size, height: size });
    globals.document = document;
    return signInPageEmbeds();
  };
  try {
    expect(embeds("<p>An error occurred.</p><a href='#'>Help</a>")).toBe(false);
    expect(embeds("<iframe></iframe>")).toBe(true);
    expect(embeds("<iframe></iframe>", 1)).toBe(false);
    expect(embeds("<input name='code'>")).toBe(true);
    expect(embeds("<input type='hidden' name='state'>")).toBe(false);
    expect(embeds("<iframe></iframe>", 100, true)).toBe(true);
  } finally {
    globals.document = before;
  }
});
