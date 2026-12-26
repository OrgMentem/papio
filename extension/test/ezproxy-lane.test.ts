// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// A handoff through an institution's EZproxy (`ezproxy_prefix`). The offer's
// own host is the proxy, so the proxy's login form is on a declared provider
// host, and every publisher page it serves sits on a rewritten subdomain.
import { afterEach, expect, test } from "bun:test";
import { INSTITUTIONAL_AUTHENTICATION_CLAIM_FEATURE } from "../src/protocol";
import { ezproxyOrigin, isAuthenticationURL, isEZproxyLoginURL, isNonLandingURL, isSignInPathURL } from "../src/keepalive";
import { adapters } from "../src/adapters/types";
import { executePlannedPageEffect } from "../src/background";
import type { SignInLifecycle } from "../src/signin-surface";
import { cleanup, flush, harness, jobID, observationOf, tabID, until, usernameFirstHTML, v2Features } from "./agent-loop-v2-harness";

afterEach(cleanup);

const resolver = "https://resolver.example.edu";
const loginHTML = `<title>Library login</title><main><h1>Library login</h1><form method="post" action="/login">
<input name="user" aria-label="User"><input type="password" name="pass" aria-label="Password"><button>Log in</button></form></main>`;
// OCLC, "Default web pages", needhost.htm, with a synthetic destination.
const refusalHTML = `<title>EZproxy</title><main><p>To allow https://doi.org to be used in a starting point URL,
your EZproxy administrator must first authorize the hostname of this URL in the config.txt file.</p>
<pre>Host doi.org</pre><a href="/menu">Menu</a></main>`;
const articleHTML = `<title>Example article</title><main><h1>Example article</h1><button type="button">Download PDF</button></main>`;

for (const proxy of ["ezproxy.example.edu", "login.ezproxy.example.edu"]) {
  const start = `https://${proxy}/login?url=https://doi.org/10.1234/article`;
  const article = `https://www-publisher-com.${proxy}/article/one`;
  const open = (html: string, denied: string[] = []) => harness({
    providerHosts: [proxy, "resolver.example.edu"], resolverOrigins: [resolver], denied,
    features: [...v2Features, INSTITUTIONAL_AUTHENTICATION_CLAIM_FEATURE],
    job: { requires_auth: true, institution_origin: resolver, ezproxy_origin: ezproxyOrigin(start, [proxy]) },
    sites: { [start]: html, [`https://${proxy}/error`]: html, [`https://${proxy}/login`]: loginHTML, [article]: articleHTML },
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
    expect(await signIn.holdsTab(tabID)).toBe(true);
    expect(h.of("auth_returned")).toHaveLength(0);
    expect(h.of("provider_outcome")).toHaveLength(0);

    await h.arrive(tabID, article);
    await until(() => h.job()?.status === "awaiting_download");
    expect(h.of("auth_returned")).toHaveLength(1);
    expect(h.backend.store.authEvidenceByOrigin?.[resolver]).toBeDefined();
  });

  test(`${proxy}: a username-first login followed by a refused destination never reports a return`, async () => {
    const h = await open(usernameFirstHTML);
    await h.arrive(tabID, start);
    await until(() => h.job()?.status === "auth_pending");
    const bare = `https://${proxy}/login`;
    h.sites[bare] = refusalHTML;
    await h.arrive(tabID, bare);
    await until(() => h.of("provider_outcome").length === 1);
    expect(h.of("provider_outcome")[0]?.payload["outcome"]).toBe("no_entitlement");
    expect(h.of("auth_returned")).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  });

  test(`${proxy}: a refusal at the login address is read, not waited on, and proves no session`, async () => {
    const h = await open(refusalHTML);
    const signIn = Reflect.get(h.bridge, "signIn") as SignInLifecycle;
    await signIn.surfaceOpened(jobID, tabID);
    await h.arrive(tabID, start);
    await until(() => h.of("provider_outcome").length > 0);
    expect(h.of("provider_outcome")[0]?.payload).toEqual({
      outcome: "no_entitlement", detail: "EZproxy refused the destination.",
    });
    expect(h.of("agent_decide_request_v2")).toHaveLength(0);
    expect(h.of("auth_pending")).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  });

  test(`${proxy}: an unknown publisher under the proxy reaches the agent on the actual host`, async () => {
    const h = await open(loginHTML);
    await h.arrive(tabID, article);
    await h.started();
    expect(observationOf(await h.decision(1)).page.host).toBe(new URL(article).hostname);
  });

  for (const [kind, html] of [
    ["error", "<main>Sign-in failed. Please try again.</main>"],
    ["second factor", "<main><button>Approve on your phone</button></main>"],
  ] as const) {
    test(`${proxy}: a proxy ${kind} after the IdP keeps the wait through load and settle`, async () => {
      const h = await open(html);
      await h.arrive(tabID, "https://idp.example.edu/sso");
      await until(() => h.job()?.status === "auth_pending" && !h.drives().has(jobID));
      for (const url of [start, `https://${proxy}/error`]) {
        await h.arrive(tabID, url);
        // The login.* host already identifies a wall. Only ambiguous
        // pages schedule a settle check.
        if (!isNonLandingURL(url, `https://${proxy}`)) await h.fire(3_000);
        expect(h.job()?.status).toBe("auth_pending");
        expect(h.of("auth_returned")).toHaveLength(0);
        expect(h.of("provider_outcome")).toHaveLength(0);
        expect(h.drives().has(jobID)).toBe(false);
      }
      expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});

      await h.arrive(tabID, article);
      await until(() => h.of("auth_returned").length === 1);
      expect(h.job()?.status).toBe("awaiting_download");
    });
  }

  for (const afterIdP of [false, true]) {
    test(`${proxy}: granting access without reloading detects a refusal ${afterIdP ? "after the IdP" : "on entry"}`, async () => {
      const denied = [proxy];
      const h = await open(refusalHTML, denied);
      if (afterIdP) {
        await h.arrive(tabID, "https://idp.example.edu/sso");
        await until(() => h.job()?.status === "auth_pending");
      }
      h.setBeforePage(() => { throw new Error("Cannot access contents of the page"); });
      await h.arrive(tabID, start);
      await until(() => h.job()?.blocked_provider_host === proxy);
      expect(h.of("provider_outcome")).toHaveLength(0);

      denied.pop();
      h.setBeforePage(() => {});
      await h.bridge.onPermissionsChanged();
      expect(h.of("provider_outcome").map(frame => frame.payload["outcome"])).toEqual(["no_entitlement"]);
      expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
      expect(h.of("auth_returned")).toHaveLength(0);
      expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
    });
  }

  test(`${proxy}: granting access without reloading recognizes a sign-in form`, async () => {
    const denied = [proxy];
    const h = await open(loginHTML, denied);
    h.setBeforePage(() => { throw new Error("Cannot access contents of the page"); });
    await h.arrive(tabID, start);
    await until(() => h.job()?.blocked_provider_host === proxy);
    denied.pop();
    h.setBeforePage(() => {});
    await h.bridge.onPermissionsChanged();
    expect(h.job()?.status).toBe("auth_pending");
    expect(h.of("auth_pending")).toHaveLength(1);
    expect(h.of("provider_outcome")).toHaveLength(0);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});
  });

  test(`${proxy}: an unreadable return from the IdP keeps the wait through load and settle`, async () => {
    const h = await open(loginHTML, [proxy]);
    await h.arrive(tabID, "https://idp.example.edu/sso");
    await until(() => h.job()?.status === "auth_pending" && !h.drives().has(jobID));
    h.setBeforePage(() => { throw new Error("Cannot access contents of the page"); });
    await h.arrive(tabID, `https://${proxy}/login`);
    await h.fire(3_000);
    expect(h.job()?.status).toBe("auth_pending");
    expect(h.of("auth_returned")).toHaveLength(0);
    expect(h.drives().has(jobID)).toBe(false);
    expect(h.backend.store.authEvidenceByOrigin ?? {}).toEqual({});

    h.setBeforePage(() => {});
    await h.arrive(tabID, article);
    await until(() => h.of("auth_returned").length === 1);
    expect(h.job()?.status).toBe("awaiting_download");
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
    expect(isAuthenticationURL(url, new URL(url).origin)).toBe(false);
    expect(isSignInPathURL(url, new URL(url).origin)).toBe(true);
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
  const origin = "https://login.proxy.example.edu";
  const rewritten = "https://www-publisher-com.login.proxy.example.edu/article/one";
  expect(isNonLandingURL(rewritten, origin)).toBe(false);
  expect(isNonLandingURL(rewritten)).toBe(true);
  expect(isNonLandingURL(rewritten, "https://other.example.edu")).toBe(true);
  for (const wall of [
    "https://login.proxy.example.edu/menu",
    "https://my-library.login.example.edu/start",
    "https://www-publisher-com.login.proxy.example.edu/idp/profile/SAML2/Redirect/SSO",
    "https://tenant-com.okta.com/app",
    "https://login-publisher-com.login.proxy.example.edu/",
    "https://tenant-okta-com.login.proxy.example.edu/",
  ]) expect(isAuthenticationURL(wall, origin)).toBe(true);
});

const proxy = "login.proxy.example.edu";
const doi = "10.1186/s41235-024-00583-5";
const route = `https://${proxy}/login?auth=SSO&QURL=${encodeURIComponent(`https://doi.org/${doi}`)}`;
const springer = await Bun.file(new URL("../fixtures/springer/success.html", import.meta.url)).text();
const publisher = `link-springer-com.${proxy}`;

async function publisherHandoff(host: string, offer = route, denied: string[] = []) {
  const url = `https://${host}/article/${doi}`;
  const h = await harness({
    providerHosts: [proxy], adapters, denied, effect: executePlannedPageEffect,
    job: { requires_auth: true, expected: { doi } },
    sites: { [url]: springer },
  });
  await Reflect.get(h.bridge, "upsertJobWithOffer").call(h.bridge, h.job(), offer);
  await h.arrive(tabID, url);
  await flush();
  return h;
}

test("the packaged adapter downloads the captured Springer article through the proxy", async () => {
  const h = await publisherHandoff(publisher);
  expect(h.job()?.adapter_id).toBe("springer");
  expect(h.downloads.started[0]?.url).toBe(`https://${publisher}/content/pdf/${doi}.pdf`);
});

test("a rewritten Springer page the adapter cannot classify reaches the agent after the render window", async () => {
  const url = `https://${publisher}/article/${doi}`;
  const h = await harness({
    providerHosts: [proxy], adapters,
    job: { requires_auth: true, expected: { doi }, unknown_count: 0 },
    sites: { [url]: articleHTML },
  });
  await Reflect.get(h.bridge, "upsertJobWithOffer").call(h.bridge, h.job(), route);
  await h.arrive(tabID, url);
  await until(() => h.job()?.unknown_count === 1);
  expect(h.job()?.adapter_id).toBe("springer");
  expect(h.of("provider_drive_epoch_start_request")).toHaveLength(0);
  h.advance(5_000);
  await h.fire(2_500);
  await h.started();
  expect(observationOf(await h.decision(1)).page.host).toBe(publisher);
});

test("a proxy adapter needs permission for the actual rewritten host", async () => {
  const h = await publisherHandoff(publisher, route, [publisher]);
  expect(h.job()?.adapter_id).toBe("springer");
  expect(h.counts().plans).toBe(0);
  expect(h.downloads.started).toHaveLength(0);
});

for (const [host, offer] of [
  [`fake-link-springer-com.${proxy}`, route],
  [`${publisher}.invalid`, route],
  [`link-springer-com.extra.${proxy}`, route],
  [`${publisher}:8843`, route],
  [publisher, `https://${proxy}/login?url=https://doi.org.invalid/10.1234/x`],
  [publisher, `https://${proxy}/openurl`],
  [publisher, "https://other.example.edu/login?url=https://doi.org/10.1234/x"],
] as const) {
  test(`no borrowed adapter for ${host} from ${offer}`, async () => {
    const h = await publisherHandoff(host, offer);
    expect(h.job()?.adapter_id).toBeUndefined();
    expect(h.counts().plans).toBe(0);
    expect(h.downloads.started).toHaveLength(0);
  });
}
