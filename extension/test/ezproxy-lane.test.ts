// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// A handoff through an institution's EZproxy (`ezproxy_prefix`). The offer's
// own host is the proxy, so the proxy's login form is on a declared provider
// host, and every publisher page it serves sits on a rewritten subdomain.
import { afterEach, expect, test } from "bun:test";
import { INSTITUTIONAL_AUTHENTICATION_CLAIM_FEATURE } from "../src/protocol";
import { isAuthenticationURL, isEZproxyLoginURL, isNonLandingURL, isSignInPathURL } from "../src/keepalive";
import type { SignInLifecycle } from "../src/signin-surface";
import { cleanup, flush, harness, jobID, observationOf, tabID, until, v2Features } from "./agent-loop-v2-harness";

afterEach(cleanup);

const resolver = "https://resolver.example.edu";
const loginHTML = `<title>Library login</title><main><h1>Library login</h1><form method="post" action="/login">
<input name="user" aria-label="User"><input type="password" name="pass" aria-label="Password"><button>Log in</button></form></main>`;
const refusalHTML = `<title>Library</title><main><h1>This link is not set up</h1><p>The administrator must first authorize the hostname.</p><a href="/menu">Menu</a></main>`;
const articleHTML = `<title>Example article</title><main><h1>Example article</h1><button type="button">Download PDF</button></main>`;

for (const proxy of ["ezproxy.example.edu", "login.ezproxy.example.edu"]) {
  const start = `https://${proxy}/login?url=https://doi.org/10.1234/article`;
  const article = `https://www-publisher-com.${proxy}/article/one`;
  const open = (html: string, denied: string[] = []) => harness({
    providerHosts: [proxy, "resolver.example.edu"], resolverOrigins: [resolver], denied,
    features: [...v2Features, INSTITUTIONAL_AUTHENTICATION_CLAIM_FEATURE],
    job: { requires_auth: true, institution_origin: resolver },
    sites: { [start]: html, [`https://${proxy}/login`]: loginHTML, [article]: articleHTML },
  });

  test(`${proxy}: the proxy's login form is a sign-in wait that ends on the article`, async () => {
    const h = await open(loginHTML);
    const signIn = Reflect.get(h.bridge, "signIn") as SignInLifecycle;
    await signIn.surfaceOpened(jobID, tabID);
    await h.arrive(tabID, start);
    await until(() => h.job()?.status === "auth_pending");
    await until(() => !h.drives().has(jobID));
    await flush();
    // Nothing may retire the tab while the person signs in there.
    expect(await signIn.holdsTab(tabID)).toBe(true);
    expect(h.of("auth_pending")).toHaveLength(1);
    expect(h.drives().has(jobID)).toBe(false);
    expect(h.of("provider_outcome")).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});

    // A rejected password posts back to the bare login path: still waiting.
    await h.arrive(tabID, `https://${proxy}/login`);
    await flush();
    expect(h.job()?.status).toBe("auth_pending");
    expect(h.of("auth_returned")).toHaveLength(0);
    expect(h.of("provider_outcome")).toHaveLength(0);

    await h.arrive(tabID, article);
    await until(() => h.job()?.status === "awaiting_download");
    expect(h.of("auth_returned")).toHaveLength(1);
    expect(h.backend.store.authEvidenceByOrigin?.[resolver]).toBeDefined();
  });

  test(`${proxy}: a refusal at the login address is read, not waited on, and proves no session`, async () => {
    const h = await open(refusalHTML);
    const signIn = Reflect.get(h.bridge, "signIn") as SignInLifecycle;
    await signIn.surfaceOpened(jobID, tabID);
    await h.arrive(tabID, start);
    await h.started();
    expect(observationOf(await h.decision(1)).page.host).toBe(proxy);
    expect(await signIn.holdsTab(tabID)).toBe(false);
    expect(h.of("auth_pending")).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  });

  test(`${proxy}: a login page papio may not read proves no session`, async () => {
    const h = await open(loginHTML, [proxy]);
    h.setBeforePage(() => { throw new Error("Cannot access contents of the page"); });
    await h.arrive(tabID, start);
    await flush();
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  });
}

test("only the starting-point shape is an EZproxy login address", () => {
  for (const url of [
    "https://ezproxy.example.edu/login?url=https://doi.org/10.1000/x",
    "https://ezproxy.example.edu:2443/login?qurl=https%3A%2F%2Fdoi.org%2F10.1000%2Fx",
    "https://login.proxy.example.edu/login?url=http://doi.org/10.1000/x",
  ]) {
    expect(isEZproxyLoginURL(url)).toBe(true);
    expect(isAuthenticationURL(url)).toBe(false);
    expect(isSignInPathURL(url)).toBe(true);
  }
  for (const url of [
    "https://ezproxy.example.edu/login",
    "https://ezproxy.example.edu/login?url=/account",
    "https://ezproxy.example.edu/login?next=1&url=https://doi.org/10.1000/x",
    "https://ezproxy.example.edu/user/login?url=https://doi.org/10.1000/x",
    "http://ezproxy.example.edu/login?url=https://doi.org/10.1000/x",
    "https://user@ezproxy.example.edu/login?url=https://doi.org/10.1000/x",
  ]) expect(isEZproxyLoginURL(url)).toBe(false);
});

test("a publisher host rewritten under a proxy named login is a landing; identity providers stay walls", () => {
  expect(isNonLandingURL("https://www-publisher-com.login.proxy.example.edu/article/one")).toBe(false);
  for (const wall of [
    "https://login.proxy.example.edu/menu",
    "https://my-library.login.example.edu/start",
    "https://www-publisher-com.login.proxy.example.edu/idp/profile/SAML2/Redirect/SSO",
    "https://tenant-com.okta.com/app",
  ]) expect(isAuthenticationURL(wall)).toBe(true);
});
