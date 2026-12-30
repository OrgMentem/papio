// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";
import type { AgentPageObservation } from "../src/agent-page";
import { SignInLifecycle, signInLandingBlocked } from "../src/signin-surface";

const resolver = { id: 12, url: "https://resolver.example.edu/article", status: "complete" as const };
const article: AgentPageObservation = {
  ok: true, page: { host: "resolver.example.edu", path: "/article", title: "Article", content_type: "text/html" },
  text: ["Article details"], controls: [], revision: "0".repeat(64), has_password: false,
  has_username: false, username_only_form: false,
};

test("a resolver result cannot prove a return while it asks for human action or redirects", () => {
  for (const gate of ["credentials_required", "challenge_required", "consent_required", "payment_required"] as const)
    expect(signInLandingBlocked(resolver, { ...article, gate })).toBe(true);
  expect(signInLandingBlocked(resolver, { ...article, has_password: true })).toBe(true);
  expect(signInLandingBlocked(resolver, { ...article, text: ["Please wait while we redirect you"] })).toBe(true);
  expect(signInLandingBlocked({ ...resolver, pendingUrl: "https://idp.example.edu/sso" }, article)).toBe(true);
  expect(signInLandingBlocked({ ...resolver, url: "https://resolver.example.edu/login" }, undefined)).toBe(true);
  expect(signInLandingBlocked(resolver, article)).toBe(false);
});

test("a refusal or sign-out at the article address is not evidence of access", () => {
  for (const line of ["Access Denied", "You have been signed out", "Your session has expired", "Invalid SAML response"]) {
    expect(signInLandingBlocked(resolver, { ...article, text: [line] })).toBe(true);
  }
  expect(signInLandingBlocked({ ...resolver, title: "Access denied - Library" }, undefined)).toBe(true);
  expect(signInLandingBlocked({ ...resolver, url: "https://resolver.example.edu/logout" }, undefined)).toBe(true);
  expect(signInLandingBlocked(resolver, { ...article, text: ["Sign out", "View full text"] })).toBe(false);
});

test("reconciliation cannot retire the provider tab while a form or a repeat return still owns it", async () => {
  let waiting = false;
  const surface = new SignInLifecycle({
    now: () => 1_700_000_000_000,
    tabs: { get: async () => { waiting = true; return resolver; } },
  }, {
    jobExists: () => true, waiting: () => waiting, reissueRoute: () => {}, wakeOffers: () => {},
  });
  await surface.surfaceOpened("job_resume", resolver.id);
  await surface.markYielded("job_resume");
  // The form appeared while the browser was looking up the tab.
  expect(await surface.holdsTab(resolver.id)).toBe(true);
  expect(await surface.holdsTab(resolver.id)).toBe(true);
  await surface.tabRemoved(resolver.id, false);
  waiting = false;
  expect(await surface.offerGate("job_resume")).toBe("closed");
});
