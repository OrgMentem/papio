// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { afterAll, expect, test } from "bun:test";
import { readFileSync } from "node:fs";

import { Window } from "happy-dom";

import { adapters, adapterSupportsHost } from "../src/adapters/types";
import type { Source } from "../src/options";
import { BLOCKED_PUBLISHERS, observePublisherGrants, observedPublisherHosts, rememberBlockedPublisher } from "../src/publisher-grants";
import { MANAGED_STATE_VERSION, PAGE_CAPTURE_CONSENT_KEY, STORAGE_KEY } from "../src/state";

const ALL_SITES_ORIGIN = "https://*/*";
let importSerial = 0;

// Test files share one process, and their order differs between machines. The
// publisher history in this fake storage must not reach another file's worker.
const originalChrome = Object.getOwnPropertyDescriptor(globalThis, "chrome");
afterAll(() => {
  if (originalChrome === undefined) Reflect.deleteProperty(globalThis, "chrome");
  else Object.defineProperty(globalThis, "chrome", originalChrome);
});

interface OptionsPage {
  document: Document;
  providerOrigins: string[];
  permissionRequests: string[][];
  permissionRemovals: string[][];
  containsCalls: string[][];
  grantedOrigins: Set<string>;
  notifyAdded(): void;
  notifyRemoved(): void;
  setBlockedHosts(hosts: string[]): void;
  storageValues: Record<string, unknown>;
  runtimeMessages: Array<{ type: string; request: Record<string, unknown> }>;
  storageGetKeys: string[];
  storageSetKeys: string[];
  storageRemovedKeys: string[];
}

interface OptionsPageOptions {
  /** The manifest's required host permissions. */
  manifestHosts?: readonly string[];
  origins?: readonly string[];
  removeTakesEffect?: boolean;
  /** Firefox removes exactly the patterns named and lets a manifest host go.
   * The default is Chrome's rule. */
  firefox?: boolean;
  /** `permissions.request` fails, as without a user gesture. */
  requestFails?: boolean;
  requestDenied?: boolean;
  permissionReadFails?: boolean;
  pageCaptureConsent?: boolean;
  storageSetFails?: Set<string>;
  storageGetFails?: Set<string>;
  resolverOrigins?: string[];
  /** Pre-existing chrome.storage.local contents. */
  storageSeed?: Record<string, unknown>;
}

async function settle(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 0));
}

function containsRequestedOrigins(origins: readonly string[], grantedOrigins: ReadonlySet<string>): boolean {
  for (const origin of origins) {
    if (!grantedOrigins.has(origin) && !grantedOrigins.has(ALL_SITES_ORIGIN)) return false;
  }
  return true;
}

function sourceRow(document: Document, listID: string, origin: string): HTMLLIElement | undefined {
  const list = document.getElementById(listID);
  if (!list) return undefined;
  return Array.from(list.querySelectorAll("li")).find(
    (item) => item.querySelector(".source-host")?.textContent === origin,
  );
}

function patternContains(outer: string, inner: string): boolean {
  if (outer === "https://*/*" || outer === inner) return true;
  const wildcard = /^https:\/\/\*\.([^/]+)\/\*$/.exec(outer)?.[1];
  const host = /^https:\/\/(?:\*\.)?([^/*]+)\/\*$/.exec(inner)?.[1];
  return wildcard !== undefined && host !== undefined && (host === wildcard || host.endsWith(`.${wildcard}`));
}

async function optionsDocument(options: OptionsPageOptions = {}): Promise<OptionsPage> {
  const window = new Window();
  window.document.write(readFileSync(new URL("../src/options.html", import.meta.url), "utf8"));
  const permissionRequests: string[][] = [];
  const permissionRemovals: string[][] = [];
  const storageValues: Record<string, unknown> = {
    ...(options.pageCaptureConsent === undefined ? {} : { [PAGE_CAPTURE_CONSENT_KEY]: options.pageCaptureConsent }),
    ...(options.resolverOrigins === undefined ? {} : { papio_state_v1: { activeJobs: [], resolverOrigins: options.resolverOrigins, version: 5 } }),
    ...(options.storageSeed ?? {}),
  };
  const containsCalls: string[][] = [];
  const grantedOrigins = new Set(options.origins ?? []);
  const removeTakesEffect = options.removeTakesEffect ?? true;
  let notifyAdded: () => void;
  let notifyRemoved: () => void;
  let storageChanged: (changes: Record<string, chrome.storage.StorageChange>, area: string) => void;
  const runtimeMessages: Array<{ type: string; request: Record<string, unknown> }> = [];
  const storageGetKeys: string[] = [];
  const storageSetKeys: string[] = [];
  const storageRemovedKeys: string[] = [];

  Object.assign(globalThis, {
    window,
    document: window.document,
    Event: window.Event,
    HTMLElement: window.HTMLElement,
    HTMLButtonElement: window.HTMLButtonElement,
    HTMLInputElement: window.HTMLInputElement,
    HTMLSelectElement: window.HTMLSelectElement,
    HTMLLIElement: window.HTMLLIElement,
    HTMLUListElement: window.HTMLUListElement,
    chrome: {
      permissions: {
        contains: async ({ origins }: { origins: string[] }) => {
          containsCalls.push([...origins]);
          return containsRequestedOrigins(origins, grantedOrigins);
        },
        onAdded: { addListener: (callback: () => void) => { notifyAdded = callback; } },
        onRemoved: { addListener: (callback: () => void) => { notifyRemoved = callback; } },
        getAll: async () => {
          if (options.permissionReadFails) throw new Error("permissions unavailable");
          return { origins: [...grantedOrigins] };
        },
        request: async ({ origins }: { origins: string[] }) => {
          permissionRequests.push([...origins]);
          if (options.requestFails) throw new Error("This function must be called during a user gesture");
          if (options.requestDenied) return false;
          for (const origin of origins) grantedOrigins.add(origin);
          return true;
        },
        remove: async ({ origins }: { origins: string[] }) => {
          permissionRemovals.push([...origins]);
          if (!options.firefox && origins.some((named) => (options.manifestHosts ?? []).some((held) => patternContains(held, named))))
            throw new Error("You cannot remove required permissions.");
          if (removeTakesEffect) {
            // Chrome removes every granted pattern that a named one contains.
            for (const named of origins)
              for (const held of [...grantedOrigins])
                if (options.firefox ? held === named : patternContains(named, held)) grantedOrigins.delete(held);
          }
          return true;
        },
      },
      runtime: {
        getManifest: () => ({ version: "0.0.0", host_permissions: options.manifestHosts ?? [] }),
        sendMessage: async (message: { type: string; request?: Record<string, unknown> }) => {
          runtimeMessages.push({ type: message.type, request: message.request ?? {} });
          return {};
        },
      },
      storage: {
        onChanged: { addListener: (callback: typeof storageChanged) => { storageChanged = callback; } },
        session: {
          get: async (key?: unknown) => {
            if (options.storageGetFails?.has("__any__") || options.storageGetFails?.has("papio_state_v1")) throw new Error("storage unavailable");
            const k = typeof key === "string" ? key : Array.isArray(key) ? (key[0] as string) : key ? Object.keys(key as Record<string, unknown>)[0] : undefined;
            if (k && k in storageValues) return { [k]: (storageValues as Record<string, unknown>)[k] };
            if (k === undefined) return { ...storageValues };
            return {};
          },
        },
        local: {
          get: async (key: string | string[] | Record<string, unknown> | null | undefined) => {
            const keys = Array.isArray(key) ? key : typeof key === "string" ? [key] : key ? Object.keys(key as Record<string, unknown>) : [];
            for (const entry of keys) storageGetKeys.push(entry);
            if (options.storageGetFails && keys.some((k) => options.storageGetFails!.has(k))) throw new Error("storage unavailable");
            if (options.storageGetFails?.has("__any__")) throw new Error("storage unavailable");
            return Object.fromEntries(
              keys.filter((entry) => entry in storageValues).map((entry) => [entry, storageValues[entry]]),
            );
          },
          set: async (items: Record<string, unknown>) => {
            for (const entry of Object.keys(items)) storageSetKeys.push(entry);
            if (options.storageSetFails && Object.keys(items).some((k) => options.storageSetFails!.has(k))) throw new Error("quota exceeded");
            Object.assign(storageValues, items);
          },
          remove: async (key: string | string[]) => {
            const keys = Array.isArray(key) ? key : [key];
            for (const entry of keys) {
              storageRemovedKeys.push(entry);
              delete storageValues[entry];
            }
          },
        },
      },
    },
  });
  importSerial += 1;
  // Each case owns both permission state and the document the page captures at import time.
  const { ALL_SITES_ORIGIN: pageAllSitesOrigin, PROVIDER_SOURCES } = await import(
    `../src/options.ts?options-test=${importSerial}`
  );
  expect(pageAllSitesOrigin).toBe(ALL_SITES_ORIGIN);
  await settle();
  return {
    document: window.document as unknown as Document,
    providerOrigins: PROVIDER_SOURCES.map((source: Source) => source.origin),
    storageValues,
    permissionRequests,
    permissionRemovals,
    containsCalls,
    grantedOrigins,
    notifyAdded: () => notifyAdded(),
    notifyRemoved: () => notifyRemoved(),
    setBlockedHosts(hosts) {
      const oldValue = storageValues[STORAGE_KEY];
      const newValue = { version: MANAGED_STATE_VERSION, activeJobs: [], blockedProviderHosts: hosts };
      storageValues[STORAGE_KEY] = newValue;
      storageChanged({ [STORAGE_KEY]: { oldValue, newValue } }, "session");
    },
    runtimeMessages,
    storageGetKeys,
    storageSetKeys,
    storageRemovedKeys,
  };
}

test("renders an ungranted switch for every registered adapter host", async () => {
  const page = await optionsDocument();

  for (const adapter of adapters) {
    for (const host of adapter.hosts) {
      const origin = `https://*.${host.toLowerCase()}/*`;
      const row = sourceRow(page.document, "sources", origin);
      expect(row).toBeDefined();
      const toggle = row?.querySelector("button[role='switch']");
      expect(toggle).toBeDefined();
      expect(toggle?.getAttribute("aria-checked")).toBe("false");
    }
  }
});

function enterHost(page: OptionsPage, value: string): HTMLButtonElement {
  const input = page.document.querySelector<HTMLInputElement>("#publisher-host")!;
  input.value = value;
  input.dispatchEvent(new Event("input"));
  return page.document.querySelector<HTMLButtonElement>("#allow-site")!;
}

function siteAction(page: OptionsPage, host: string): HTMLButtonElement | null {
  return page.document.querySelector(`#publisher-sites button[data-origin="https://${host}/*"]`);
}

test("sets up a single unlisted publisher before a job and revokes it after reopening settings", async () => {
  const page = await optionsDocument();
  const origin = "https://papers.press.example/*";
  const allow = enterHost(page, " Papers.PRESS.example ");
  expect(page.permissionRequests).toEqual([]);
  expect(page.document.querySelector("#publisher-scope")?.textContent).toContain(origin);
  allow.click();
  // Chrome loses the gesture even after a single await.
  expect(page.permissionRequests).toEqual([[origin]]);
  await settle();
  expect(page.document.querySelector("#publisher-sites")?.textContent).toContain("Allowed");
  expect(enterHost(page, "papers.press.example").disabled).toBe(true);
  const reopened = await optionsDocument({ origins: [...page.grantedOrigins] });
  siteAction(reopened, "papers.press.example")!.click();
  await settle();
  expect(reopened.permissionRemovals).toEqual([[origin]]);
  expect(siteAction(reopened, "papers.press.example")?.textContent).toBe("Restore");
  expect(reopened.permissionRequests).toEqual([]);
  expect(reopened.grantedOrigins.has(origin)).toBe(false);
});

test("worker observation remembers exact publisher names only and keeps them after loss", async () => {
  const page = await optionsDocument({
    resolverOrigins: ["https://library.example"],
    manifestHosts: ["https://*.required.example/*"],
  });
  for (const origin of [
    "https://papers.example/*", "https://library.example/*", "https://sub.required.example/*",
    "https://*.press.example/*", ALL_SITES_ORIGIN, "https://papers.example/article?id=1", "http://other.example/*",
  ]) page.grantedOrigins.add(origin);
  await observePublisherGrants();
  page.grantedOrigins.clear();
  await observePublisherGrants();
  expect([...await observedPublisherHosts()]).toEqual(["papers.example"]);
  expect(page.permissionRequests).toEqual([]);
});

test("restores only the missing exact publisher after settings reopen, without a waiting job", async () => {
  const host = "www.sciencedirect.com";
  const site = `https://${host}/*`;
  const first = await optionsDocument({
    origins: [site, "https://library.example/*", "https://required.example/*", "https://*.press.example/*"],
    resolverOrigins: ["https://library.example"],
    manifestHosts: ["https://required.example/*"],
  });
  const page = await optionsDocument({ storageSeed: first.storageValues });
  expect(page.document.querySelectorAll("#publisher-sites li")).toHaveLength(1);
  expect(page.document.getElementById("publisher-sites")?.textContent).toContain("Previously allowed");
  const restore = siteAction(page, host)!;
  expect(restore.textContent).toBe("Restore");
  expect(page.permissionRequests).toEqual([]);
  restore.click();
  expect(page.permissionRequests).toEqual([[site]]);
  await settle();
  expect(siteAction(page, host)?.textContent).toBe("Revoke");
  expect(page.runtimeMessages).toEqual([]);
});

test("a prior exact grant never overrides current wildcard access or a failed permission check", async () => {
  const host = "papers.press.example";
  const first = await optionsDocument({ origins: [`https://${host}/*`] });
  const covered = await optionsDocument({ storageSeed: first.storageValues, origins: ["https://*.press.example/*"] });
  covered.setBlockedHosts([host]);
  await settle();
  expect(siteAction(covered, host)).toBeNull();
  expect(covered.document.getElementById("publisher-sites")?.textContent).toContain("Allowed by");
  covered.grantedOrigins.clear();
  covered.notifyRemoved();
  await settle();
  expect(siteAction(covered, host)?.textContent).toBe("Restore");
  const unknown = await optionsDocument({ storageSeed: first.storageValues, permissionReadFails: true });
  expect(siteAction(unknown, host)).toBeNull();
  expect(unknown.permissionRequests).toEqual([]);
});

test("pasting a publisher link previews just its host and discards private URL details before requesting access", async () => {
  const page = await optionsDocument();
  const input = page.document.querySelector<HTMLInputElement>("#publisher-host")!;
  const submit = enterHost(page, "previous.example");
  const paste = (text: string) => {
    const event = new Event("paste", { cancelable: true });
    Object.assign(event, { clipboardData: { getData: () => text } });
    input.dispatchEvent(event);
    expect(event.defaultPrevented).toBe(true);
  };
  for (const authority of ["user@press.example", "press.example:443", "*.example", "press.example\\@other.example", "press.example\nhttps://other.example"]) {
    paste(`https://${authority}/article`);
    expect(input.value).toBe("");
    expect(submit.disabled).toBe(true);
  }
  paste("https://Journals.Press.example/article?token=private#section");
  expect(input.value).toBe("journals.press.example");
  expect(page.document.getElementById("publisher-scope")?.textContent).toContain("https://journals.press.example/*");
  expect(page.permissionRequests).toEqual([]);
  submit.click();
  expect(page.permissionRequests).toEqual([["https://journals.press.example/*"]]);
  await settle();
});

test("never expands a typed site into a wildcard, URL, port, credential or delivery grant", async () => {
  const page = await optionsDocument();
  for (const value of ["*", "*.example.org", "https://*/*", "http://example.org", "example.org:443", "user@example.org", "example.org/path", "example.org?x", "example..org", "127.0.0.1", "localhost"]) {
    expect(enterHost(page, value).disabled).toBe(true);
    page.document.querySelector("#publisher-form")!.dispatchEvent(new Event("submit", { cancelable: true }));
  }
  expect(page.permissionRequests).toEqual([]);
  enterHost(page, "www.sciencedirect.com").click();
  expect(page.permissionRequests).toEqual([["https://www.sciencedirect.com/*"]]);
  await settle();
});

test("a batch survives cancellation and restart without retaining papers or asking for covered sites", async () => {
  const first = await optionsDocument({ origins: ["https://lost.example/*"] });
  await Promise.all(["lost.example", "new.example", "skip.example", "covered.press.example", "new.example",
    "*.example", "https://bad.example/private"].map(rememberBlockedPublisher));
  expect(first.storageValues[BLOCKED_PUBLISHERS]).toEqual(["lost.example", "new.example", "skip.example", "covered.press.example"]);
  const page = await optionsDocument({ storageSeed: first.storageValues, origins: ["https://*.press.example/*"] });
  const doc = page.document;
  const submit = doc.querySelector<HTMLButtonElement>("#allow-selected")!;
  expect(doc.getElementById("missing-count")?.textContent).toBe("Missing access to 3 sites");
  expect(siteAction(page, "lost.example")?.textContent).toBe("Restore");
  expect(siteAction(page, "new.example")?.textContent).toBe("Allow");
  expect(submit.disabled).toBe(true);
  for (const name of ["lost.example", "new.example"]) doc.querySelector<HTMLInputElement>(`[aria-label="Select ${name}"]`)!.click();
  expect(page.permissionRequests).toEqual([]);
  submit.click();
  expect(page.permissionRequests).toEqual([["https://lost.example/*", "https://new.example/*"]]);
  await settle();
  expect(doc.querySelectorAll("#publisher-sites input")).toHaveLength(1);
  expect(doc.querySelector("#publisher-sites input")?.getAttribute("aria-label")).toBe("Select skip.example");
  expect(submit.disabled).toBe(true);
});

test("a refresh preserves a focused selection but drops sites now covered by a broader grant", async () => {
  const page = await optionsDocument({
    storageSeed: { [BLOCKED_PUBLISHERS]: ["a.press.example", "keep.example"] },
  });
  const doc = page.document;
  for (const box of doc.querySelectorAll<HTMLInputElement>("#publisher-sites input")) {
    box.click();
    box.focus();
  }
  page.grantedOrigins.add("https://*.press.example/*");
  page.notifyAdded();
  await settle();
  expect(doc.activeElement?.getAttribute("aria-label")).toBe("Select keep.example");
  doc.querySelector<HTMLButtonElement>("#allow-selected")!.click();
  expect(page.permissionRequests).toEqual([["https://keep.example/*"]]);
  await settle();
  expect(doc.getElementById("publisher-review")?.hidden).toBe(true);
});

test("a partial grant leaves only the missing site selected for retry", async () => {
  const page = await optionsDocument({
    storageSeed: { [BLOCKED_PUBLISHERS]: ["first.example", "second.example"] },
  });
  const doc = page.document;
  for (const box of doc.querySelectorAll<HTMLInputElement>("#publisher-sites input")) box.click();
  const request = chrome.permissions.request;
  chrome.permissions.request = (async () => {
    page.grantedOrigins.add("https://first.example/*");
    return true;
  }) as typeof request;
  const submit = doc.querySelector<HTMLButtonElement>("#allow-selected")!;
  submit.click();
  await settle();
  expect(doc.getElementById("publisher-message")?.textContent).toContain("still missing for https://second.example/*");
  chrome.permissions.request = request;
  submit.click();
  expect(page.permissionRequests).toEqual([["https://second.example/*"]]);
  await settle();
});

test("a stale blocker never turns a library or manifest grant into a publisher revoke", async () => {
  const page = await optionsDocument({
    origins: ["https://library.example/*", "https://required.example/*"],
    manifestHosts: ["https://required.example/*"],
    storageSeed: { [STORAGE_KEY]: {
      version: MANAGED_STATE_VERSION, activeJobs: [], resolverOrigins: ["https://library.example"],
      blockedProviderHosts: ["library.example", "required.example"],
    } },
  });
  expect(page.document.querySelector("#publisher-sites button")).toBeNull();
  expect(page.document.getElementById("publisher-review")?.hidden).toBe(true);
});

test("failed blocker history reads leave stored names intact and report an incomplete review", async () => {
  const page = await optionsDocument({
    storageSeed: { [BLOCKED_PUBLISHERS]: ["old.example"] },
    storageGetFails: new Set([BLOCKED_PUBLISHERS]),
  });
  await rememberBlockedPublisher("next.example");
  expect(page.storageValues[BLOCKED_PUBLISHERS]).toEqual(["old.example"]);
  expect(page.document.getElementById("publisher-message")?.textContent).toContain("Could not load all site history");
});

test("a failed grant history read cannot replace evidence of an earlier grant", async () => {
  const first = await optionsDocument({ origins: ["https://lost.example/*"] });
  const unavailable = new Set(["papio_publisher_grants_v1"]);
  const page = await optionsDocument({
    storageSeed: { ...first.storageValues, [BLOCKED_PUBLISHERS]: ["lost.example"] },
    origins: ["https://new.example/*"], storageGetFails: unavailable,
  });
  await observePublisherGrants();
  expect(page.document.getElementById("publisher-sites")?.textContent).toContain("Grant history unavailable");
  unavailable.clear();
  page.notifyAdded();
  await settle();
  expect(siteAction(page, "lost.example")?.textContent).toBe("Restore");
});

test("one host groups live papers and keeps the selection after a refusal", async () => {
  const host = "waiting.example";
  const activeJobs = ["First paper", "Second paper"].map((title, i) => ({
    job_id: `job-${i}`, tab_id: i + 1, status: "accepted", offered_at: 1, expires_at: 2,
    provider_hosts: [host], blocked_provider_host: host, expected: { title },
  }));
  const page = await optionsDocument({ requestDenied: true, storageSeed: {
    [STORAGE_KEY]: { version: MANAGED_STATE_VERSION, activeJobs, blockedProviderHosts: [host] },
    [BLOCKED_PUBLISHERS]: [host],
  } });
  expect(page.document.getElementById("publisher-sites")?.textContent).toContain("2 papers: First paper; Second paper");
  page.document.querySelector<HTMLInputElement>("#publisher-sites input")!.click();
  page.document.querySelector<HTMLButtonElement>("#allow-selected")!.click();
  await settle();
  expect(page.permissionRequests).toEqual([["https://waiting.example/*"]]);
  expect(page.document.querySelector<HTMLInputElement>("#publisher-sites input")?.checked).toBe(true);
  expect(page.document.getElementById("publisher-message")?.textContent).toContain("still missing");
});

test("lists every stored blocker once and follows worker and browser changes without another prompt", async () => {
  const host = "waiting.example";
  const origin = `https://${host}/*`;
  const page = await optionsDocument({ storageSeed: {
    [STORAGE_KEY]: { version: MANAGED_STATE_VERSION, activeJobs: [], blockedProviderHosts: [host, host, "*.example", "a.example", "b.example", "c.example", "d.example"] },
  } });
  expect(page.document.querySelectorAll("#publisher-sites li")).toHaveLength(5);
  expect(siteAction(page, host)?.textContent).toBe("Allow");
  siteAction(page, host)!.click();
  expect(page.permissionRequests).toEqual([[origin]]);
  await settle();
  expect(siteAction(page, host)?.textContent).toBe("Revoke");
  page.setBlockedHosts(["next.example"]);
  await settle();
  expect(siteAction(page, "next.example")?.textContent).toBe("Allow");
  page.grantedOrigins.delete(origin);
  page.notifyRemoved();
  await settle();
  expect(siteAction(page, host)?.textContent).toBe("Restore");
  page.grantedOrigins.add("https://next.example/*");
  page.notifyAdded();
  await settle();
  expect(siteAction(page, "next.example")?.textContent).toBe("Revoke");
  expect(page.permissionRequests).toEqual([[origin]]);
  expect(page.runtimeMessages).toEqual([]);
});

for (const requestFails of [false, true])
  test(`a ${requestFails ? "rejected" : "declined"} site request keeps the blocker actionable`, async () => {
    const page = await optionsDocument({ requestFails, requestDenied: true });
    page.setBlockedHosts(["waiting.example"]);
    await settle();
    siteAction(page, "waiting.example")!.click();
    await settle();
    expect(page.document.querySelector("#publisher-message")?.textContent).toContain("did not allow https://waiting.example/*");
    expect(siteAction(page, "waiting.example")?.disabled).toBe(false);
    expect(siteAction(page, "waiting.example")?.textContent).toBe("Allow");
    expect(page.grantedOrigins.size).toBe(0);
  });

test("removing an overlapping single-site grant explains the wider access that remains", async () => {
  const wildcard = "https://*.press.example/*";
  const site = "https://papers.press.example/*";
  const page = await optionsDocument({ origins: [site, wildcard] });
  siteAction(page, "papers.press.example")!.click();
  await settle();
  expect(page.permissionRemovals).toEqual([[site]]);
  expect([...page.grantedOrigins]).toEqual([wildcard]);
  expect(page.document.querySelector("#publisher-message")?.textContent).toContain(wildcard);
});

test("a browser refusal to revoke keeps the active site visible", async () => {
  const page = await optionsDocument({ origins: ["https://press.example/*"], removeTakesEffect: false });
  siteAction(page, "press.example")!.click();
  await settle();
  expect(siteAction(page, "press.example")?.textContent).toBe("Revoke");
  expect(page.document.querySelector("#publisher-message")?.textContent).toContain("still active");
});

test("a failed browser permission check does not present unknown access as denied", async () => {
  const page = await optionsDocument({ permissionReadFails: true });
  expect(page.document.querySelector("#publisher-message")?.textContent).toContain("Could not check site access");
  expect(enterHost(page, "press.example").disabled).toBe(true);
  expect(page.permissionRequests).toEqual([]);
});

for (const grant of ["https://*.press.example/*", ALL_SITES_ORIGIN])
  test(`shows coverage by ${grant} without offering to revoke the wider permission`, async () => {
    const page = await optionsDocument({ origins: [grant] });
    page.setBlockedHosts(["papers.press.example"]);
    await settle();
    expect(page.document.querySelector("#publisher-sites")?.textContent).toContain(`Allowed by ${grant}`);
    expect(siteAction(page, "papers.press.example")).toBeNull();
    expect(enterHost(page, "papers.press.example").disabled).toBe(true);
    expect(page.document.querySelector("#publisher-scope")?.textContent).toContain(grant);
    expect(page.permissionRequests).toEqual([]);
    expect(page.permissionRemovals).toEqual([]);
  });

test("a provider switch shows its domain and delivery scope before the prompt", async () => {
  const page = await optionsDocument();
  const row = sourceRow(page.document, "sources", SCIENCEDIRECT)!;
  const name = row.querySelector("button")!.getAttribute("aria-label");
  for (const pattern of [SCIENCEDIRECT, SCIENCEDIRECT_DELIVERY]) {
    expect(row.textContent).toContain(pattern);
    expect(name).toContain(pattern);
  }
});

test("derives unique origins and retains every PsycNet host", async () => {
  const page = await optionsDocument();

  expect(new Set(page.providerOrigins).size).toBe(page.providerOrigins.length);
  expect(page.providerOrigins).toContain("https://*.psycnet.apa.org/*");
  expect(page.providerOrigins).toContain("https://*.doi.apa.org/*");
});

const SCIENCEDIRECT = "https://*.sciencedirect.com/*";
const SCIENCEDIRECT_DELIVERY = "https://*.sciencedirectassets.com/*";
/** Every provider origin, each followed by its delivery-host origins. */
const withDelivery = (origins: readonly string[]): string[] =>
  origins.flatMap((origin) => origin === SCIENCEDIRECT ? [origin, SCIENCEDIRECT_DELIVERY] : [origin]);

test("granting ScienceDirect also grants its PDF delivery host from the same row", async () => {
  const page = await optionsDocument();
  // One row for the provider; the delivery host is never a row of its own.
  expect(page.providerOrigins).not.toContain(SCIENCEDIRECT_DELIVERY);
  // The delivery host never selects the provider's adapter.
  const sciencedirect = adapters.find((adapter) => adapter.id === "sciencedirect")!;
  expect(adapterSupportsHost("pdf.sciencedirectassets.com", sciencedirect)).toBe(false);
  expect([...page.document.querySelectorAll("#sources .source-label")]
    .filter((label) => label.textContent === "ScienceDirect (Elsevier)")).toHaveLength(1);
  (sourceRow(page.document, "sources", SCIENCEDIRECT)?.querySelector("button[role='switch']") as HTMLButtonElement).click();
  await settle();
  expect(page.permissionRequests).toEqual([[SCIENCEDIRECT, SCIENCEDIRECT_DELIVERY]]);
  expect(sourceRow(page.document, "sources", SCIENCEDIRECT)?.querySelector("button[role='switch']")?.getAttribute("aria-checked")).toBe("true");

  (sourceRow(page.document, "sources", SCIENCEDIRECT)?.querySelector("button[role='switch']") as HTMLButtonElement).click();
  await settle();
  expect(page.permissionRemovals).toEqual([[SCIENCEDIRECT, SCIENCEDIRECT_DELIVERY]]);
  expect(page.grantedOrigins.has(SCIENCEDIRECT_DELIVERY)).toBe(false);
});

test("a ScienceDirect grant from before its delivery host reads as off and completes on click", async () => {
  const page = await optionsDocument({ origins: [SCIENCEDIRECT] });
  expect(sourceRow(page.document, "sources", SCIENCEDIRECT)?.textContent).toContain(`Already allowed: ${SCIENCEDIRECT}`);
  const toggle = sourceRow(page.document, "sources", SCIENCEDIRECT)?.querySelector("button[role='switch']") as HTMLButtonElement;
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  toggle.click();
  await settle();
  expect(page.permissionRequests).toEqual([[SCIENCEDIRECT, SCIENCEDIRECT_DELIVERY]]);
});

test("grant all requests every provider origin with the delivery hosts", async () => {
  const page = await optionsDocument();
  (page.document.getElementById("grant-all") as HTMLButtonElement).click();
  await settle();
  expect(page.permissionRequests).toEqual([withDelivery(page.providerOrigins)]);
});

test("shows all-sites access as its own controllable permission", async () => {
  const page = await optionsDocument();
  const row = sourceRow(page.document, "all-sites-access", ALL_SITES_ORIGIN);
  expect(row).toBeDefined();
  expect(row?.textContent).toContain("covers every site");
  const toggle = row?.querySelector("button[role='switch']") as HTMLButtonElement | null | undefined;
  expect(toggle).not.toBeNull();
  expect(toggle?.getAttribute("aria-checked")).toBe("false");

  toggle?.click();
  await settle();
  expect(page.permissionRequests).toEqual([[ALL_SITES_ORIGIN]]);
  expect(page.grantedOrigins.has(ALL_SITES_ORIGIN)).toBe(true);
  const grantedRow = sourceRow(page.document, "all-sites-access", ALL_SITES_ORIGIN);
  expect(grantedRow?.querySelector("button[role='switch']")?.getAttribute("aria-checked")).toBe("true");

  (grantedRow?.querySelector("button[role='switch']") as HTMLButtonElement | null)?.click();
  await settle();
  expect(page.permissionRemovals).toEqual([[ALL_SITES_ORIGIN]]);
  expect(page.grantedOrigins.has(ALL_SITES_ORIGIN)).toBe(false);
  const revokedRow = sourceRow(page.document, "all-sites-access", ALL_SITES_ORIGIN);
  expect(revokedRow?.querySelector("button[role='switch']")?.getAttribute("aria-checked")).toBe("false");
});

test("renders sources covered only by all-sites access without a revocable switch", async () => {
  const page = await optionsDocument({ origins: [ALL_SITES_ORIGIN] });
  const origin = "https://*.journals.sagepub.com/*";
  const row = sourceRow(page.document, "sources", origin);

  expect(row).toBeDefined();
  expect(row?.textContent).toContain("Covered by all-sites access");
  expect(row?.querySelector("button[role='switch']")).toBeNull();
  expect(page.containsCalls).toEqual([]);
});

test("revoke all removes the broad grant with the provider origins", async () => {
  const page = await optionsDocument({ origins: [ALL_SITES_ORIGIN] });

  (page.document.getElementById("revoke-all") as HTMLButtonElement).click();
  await settle();
  // A provider's delivery host is revoked with it; each origin appears once.
  expect(page.permissionRemovals).toEqual([[...withDelivery(page.providerOrigins), ALL_SITES_ORIGIN]]);
  expect(page.grantedOrigins.has(ALL_SITES_ORIGIN)).toBe(false);
  const row = sourceRow(page.document, "sources", "https://*.journals.sagepub.com/*");
  expect(row?.querySelector("button[role='switch']")?.getAttribute("aria-checked")).toBe("false");
  expect((page.document.getElementById("provider-permission-message") as HTMLElement).hidden).toBe(true);
});

test("explains when a bulk revoke cannot remove all-sites access", async () => {
  const page = await optionsDocument({
    origins: [ALL_SITES_ORIGIN],
    removeTakesEffect: false,
  });

  (page.document.getElementById("revoke-all") as HTMLButtonElement).click();
  await settle();
  expect(page.permissionRemovals[0]).toContain(ALL_SITES_ORIGIN);
  const message = page.document.getElementById("provider-permission-message") as HTMLElement;
  expect(message.hidden).toBe(false);
  expect(message.textContent).toContain("All-sites access is still active");
});

test("re-reads an individual grant after a remove reports success without changing state", async () => {
  const origin = "https://*.journals.sagepub.com/*";
  const page = await optionsDocument({
    origins: [origin],
    removeTakesEffect: false,
  });
  const row = sourceRow(page.document, "sources", origin);
  const toggle = row?.querySelector("button[role='switch']") as HTMLButtonElement | null | undefined;
  expect(toggle?.getAttribute("aria-checked")).toBe("true");

  toggle?.click();
  await settle();
  expect(page.permissionRemovals).toEqual([[origin]]);
  expect(page.grantedOrigins.has(origin)).toBe(true);
  const refreshedRow = sourceRow(page.document, "sources", origin);
  expect(refreshedRow?.querySelector("button[role='switch']")?.getAttribute("aria-checked")).toBe("true");
});

test("keeps version diagnostics collapsed in settings", async () => {
  const page = await optionsDocument();
  const diagnostics = page.document.querySelector("details.diagnostics");

  expect(diagnostics).not.toBeNull();
  expect(diagnostics?.hasAttribute("open")).toBe(false);
  expect(diagnostics?.contains(page.document.getElementById("daemon-footer"))).toBe(true);
});

test("keep-warm defaults to work demand and preserves the previous opt-out", async () => {
  const defaultPage = await optionsDocument();
  const defaultMode = defaultPage.document.getElementById("keepalive-mode") as HTMLSelectElement;
  const defaultInterval = defaultPage.document.getElementById("keepalive-interval") as HTMLInputElement;
  expect(defaultMode.value).toBe("demand");
  expect(defaultInterval.disabled).toBe(false);

  const optedOut = await optionsDocument({ storageSeed: { "keepalive.enabled": false } });
  const optedOutMode = optedOut.document.getElementById("keepalive-mode") as HTMLSelectElement;
  const optedOutInterval = optedOut.document.getElementById("keepalive-interval") as HTMLInputElement;
  expect(optedOutMode.value).toBe("off");
  expect(optedOutInterval.disabled).toBe(true);
});

test("selecting always mode replaces the previous boolean preference", async () => {
  const page = await optionsDocument({ storageSeed: { "keepalive.enabled": true } });
  const mode = page.document.getElementById("keepalive-mode") as HTMLSelectElement;
  const interval = page.document.getElementById("keepalive-interval") as HTMLInputElement;

  mode.value = "always";
  mode.dispatchEvent(new Event("change"));
  await settle();

  expect(page.storageValues["keepalive.mode"]).toBe("always");
  expect(page.storageValues["keepalive.enabled"]).toBeUndefined();
  expect(page.storageRemovedKeys).toContain("keepalive.enabled");
  expect(mode.value).toBe("always");
  expect(mode.disabled).toBe(false);
  expect(interval.disabled).toBe(false);
});

test("a failed interval save restores the stored value and reports the error", async () => {
  const page = await optionsDocument({
    storageSeed: { "keepalive.interval": 9 },
    storageSetFails: new Set(["keepalive.interval"]),
  });
  const interval = page.document.getElementById("keepalive-interval") as HTMLInputElement;
  interval.value = "12";
  interval.dispatchEvent(new Event("change"));
  await settle();
  expect(interval.value).toBe("9");
  expect(interval.disabled).toBe(false);
  expect((page.document.getElementById("keepalive-mode") as HTMLSelectElement).disabled).toBe(false);
  expect(page.document.getElementById("keepalive-message")?.textContent).toContain("could not save");
});

test("off mode disables the unused refresh interval", async () => {
  const page = await optionsDocument();
  const mode = page.document.getElementById("keepalive-mode") as HTMLSelectElement;
  const interval = page.document.getElementById("keepalive-interval") as HTMLInputElement;

  mode.value = "off";
  mode.dispatchEvent(new Event("change"));
  await settle();

  expect(page.storageValues["keepalive.mode"]).toBe("off");
  expect(interval.disabled).toBe(true);
});
test("persists the Firefox page-capture consent checkbox", async () => {
  const page = await optionsDocument();
  const checkbox = page.document.getElementById("page-capture-consent") as HTMLInputElement;
  expect(checkbox.checked).toBe(false);
  expect(checkbox.disabled).toBe(false);

  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  expect(page.storageValues[PAGE_CAPTURE_CONSENT_KEY]).toBe(true);

  const restored = await optionsDocument({ pageCaptureConsent: true });
  const restoredCheckbox = restored.document.getElementById("page-capture-consent") as HTMLInputElement;
  expect(restoredCheckbox.checked).toBe(true);
});

test("persists feedback and interruption settings", async () => {
  const page = await optionsDocument();
  const toolbar = page.document.getElementById("toolbar-count-mode") as HTMLSelectElement;
  const catchUp = page.document.getElementById("catch-up-enabled") as HTMLInputElement;
  const success = page.document.getElementById("success-ack-mode") as HTMLSelectElement;

  expect(toolbar.value).toBe("required");
  expect(catchUp.checked).toBe(true);
  expect(success.value).toBe("all");

  toolbar.value = "all";
  toolbar.dispatchEvent(new Event("change"));
  catchUp.checked = false;
  catchUp.dispatchEvent(new Event("change"));
  success.value = "errors";
  success.dispatchEvent(new Event("change"));
  await settle();

  expect(page.storageValues["papio_toolbar_count_mode_v1"]).toBe("all");
  expect(page.storageValues["papio_catch_up_enabled_v1"]).toBe(false);
  expect(page.storageValues["papio_success_ack_mode_v1"]).toBe("errors");
});

test("feedback settings revert and show an error when storage.set rejects", async () => {
  const rejections: unknown[] = [];
  const onRejection = (e: unknown) => rejections.push(e);
  process.on("unhandledRejection", onRejection);
  const page = await optionsDocument({ storageSetFails: new Set(["papio_toolbar_count_mode_v1"]) });
  const toolbar = page.document.getElementById("toolbar-count-mode") as HTMLSelectElement;
  const msg = page.document.getElementById("feedback-settings-message") as HTMLElement;
  expect(toolbar.value).toBe("required");
  toolbar.value = "all";
  toolbar.dispatchEvent(new Event("change"));
  await settle();
  expect(rejections).toHaveLength(0);
  expect(toolbar.value).toBe("required");
  expect(toolbar.disabled).toBe(false);
  expect(msg.hidden).toBe(false);
  expect(msg.textContent).toContain("could not save");
  process.off("unhandledRejection", onRejection);
});

test("catch-up toggle reverts and shows an error when storage.set rejects", async () => {
  const rejections: unknown[] = [];
  const onRejection = (e: unknown) => rejections.push(e);
  process.on("unhandledRejection", onRejection);
  const page = await optionsDocument({ storageSetFails: new Set(["papio_catch_up_enabled_v1"]) });
  const catchUp = page.document.getElementById("catch-up-enabled") as HTMLInputElement;
  const msg = page.document.getElementById("feedback-settings-message") as HTMLElement;
  expect(catchUp.checked).toBe(true);
  catchUp.checked = false;
  catchUp.dispatchEvent(new Event("change"));
  await settle();
  expect(rejections).toHaveLength(0);
  expect(catchUp.checked).toBe(true);
  expect(catchUp.disabled).toBe(false);
  expect(msg.hidden).toBe(false);
  expect(msg.textContent).toContain("could not save");
  process.off("unhandledRejection", onRejection);
});

test("success-ack select reverts and shows an error when storage.set rejects", async () => {
  const rejections: unknown[] = [];
  const onRejection = (e: unknown) => rejections.push(e);
  process.on("unhandledRejection", onRejection);
  const page = await optionsDocument({ storageSetFails: new Set(["papio_success_ack_mode_v1"]) });
  const success = page.document.getElementById("success-ack-mode") as HTMLSelectElement;
  const msg = page.document.getElementById("feedback-settings-message") as HTMLElement;
  expect(success.value).toBe("all");
  success.value = "errors";
  success.dispatchEvent(new Event("change"));
  await settle();
  expect(rejections).toHaveLength(0);
  expect(success.value).toBe("all");
  expect(success.disabled).toBe(false);
  expect(msg.hidden).toBe(false);
  expect(msg.textContent).toContain("could not save");
  process.off("unhandledRejection", onRejection);
});

test("handoff surface reverts and shows an error when storage.set rejects", async () => {
  const rejections: unknown[] = [];
  const onRejection = (e: unknown) => rejections.push(e);
  process.on("unhandledRejection", onRejection);
  const page = await optionsDocument({ storageSetFails: new Set(["papio_handoff_surface_v1"]) });
  const tabGroup = page.document.getElementById("handoff-tab-group") as HTMLButtonElement;
  const work = page.document.getElementById("handoff-work-window") as HTMLButtonElement;
  const msg = page.document.getElementById("handoff-surface-message") as HTMLElement;
  // Initial render: work-window is active
  expect(work.getAttribute("aria-pressed")).toBe("true");
  tabGroup.click();
  await settle();
  expect(rejections).toHaveLength(0);
  expect(tabGroup.getAttribute("aria-pressed")).toBe("false");
  expect(work.getAttribute("aria-pressed")).toBe("true");
  expect(tabGroup.disabled).toBe(false);
  expect(msg.hidden).toBe(false);
  expect(msg.textContent).toContain("could not save");
  process.off("unhandledRejection", onRejection);
});

test("configured resolvers renders unavailable state when storage load rejects", async () => {
  const rejections: unknown[] = [];
  const onRejection = (e: unknown) => rejections.push(e);
  process.on("unhandledRejection", onRejection);
  const page = await optionsDocument({
    resolverOrigins: ["https://resolver.example"],
    storageGetFails: new Set(["__any__"]),
  });
  await settle();
  expect(rejections).toHaveLength(0);
  const section = page.document.getElementById("configured-resolvers-section") as HTMLElement;
  const list = page.document.getElementById("configured-resolvers") as HTMLUListElement;
  const msg = page.document.getElementById("configured-resolvers-message") as HTMLElement;
  expect(section.hidden).toBe(false);
  expect(list.textContent).toContain("unavailable");
  const li = list.querySelector("li");
  expect(li).toBeDefined();
  expect(li instanceof HTMLLIElement).toBe(true);
  expect(msg.hidden).toBe(false);
  expect(msg.textContent).toContain("could not load");
  process.off("unhandledRejection", onRejection);
});

test("the in-page toast row stays hidden until all-sites access exists", async () => {
  // The preference does nothing without the grant, so offering it first would
  // be a control that silently fails.
  const page = await optionsDocument({ origins: [adapters[0]!.hosts[0]!].map((h) => `https://${h}/*`) });
  const row = page.document.getElementById("in-page-toast-row");
  expect(row).not.toBeNull();
  expect(row?.hasAttribute("hidden")).toBe(true);
});

test("all-sites access reveals the in-page toast enabled by default", async () => {
  const page = await optionsDocument({ origins: [ALL_SITES_ORIGIN] });
  const row = page.document.getElementById("in-page-toast-row");
  const input = page.document.getElementById("in-page-toast");
  expect(row?.hasAttribute("hidden")).toBe(false);
  expect((input as HTMLInputElement | null)?.checked).toBe(true);
});

test("a stored opt-out selects the extension-window route", async () => {
  const page = await optionsDocument({
    origins: [ALL_SITES_ORIGIN],
    storageSeed: { papio_in_page_toast_v1: false },
  });
  expect((page.document.getElementById("in-page-toast") as HTMLInputElement | null)?.checked).toBe(false);
});

test("revoking all-sites access clears the stored opt-in", async () => {
  // The discriminating case. Hiding the row alone would leave `true` in
  // storage, so re-granting all-sites months later would silently restore an
  // injected surface the researcher never re-chose.
  const page = await optionsDocument({ storageSeed: { papio_in_page_toast_v1: true } });
  await settle();
  expect(page.document.getElementById("in-page-toast-row")?.hasAttribute("hidden")).toBe(true);
  expect(page.storageValues["papio_in_page_toast_v1"]).toBe(false);
});

const requiredHosts = (): string[] =>
  JSON.parse(readFileSync(new URL("../manifest.json", import.meta.url), "utf8")).host_permissions;

for (const firefox of [false, true])
  test(`revoke all includes an unlisted site and keeps resolver access on ${firefox ? "Firefox" : "Chrome"}`, async () => {
    const kept = [...requiredHosts(), "https://library.example/*"];
    const page = await optionsDocument({
      firefox, manifestHosts: requiredHosts(), resolverOrigins: ["https://library.example"],
      origins: [...kept, "https://unlisted.example/*"],
    });
    expect(page.document.querySelectorAll("#publisher-sites li")).toHaveLength(1);
    page.document.querySelector<HTMLButtonElement>("#revoke-all")!.click();
    await settle();
    expect([...page.grantedOrigins].sort()).toEqual([...kept].sort());
    expect(page.permissionRequests).toEqual([]);
  });

for (const allSites of [false, true])
  test(`revoke all in Chrome keeps the required hosts and the library, all-sites ${allSites ? "on" : "off"}`, async () => {
    const required = requiredHosts();
    const kept = [
      ...required,
      "https://resolver.library.example.edu/*",
      "https://university.primo.exlibrisgroup.com/*",
    ];
    const page = await optionsDocument({
      manifestHosts: required,
      resolverOrigins: ["https://resolver.library.example.edu", "https://university.primo.exlibrisgroup.com"],
      origins: [...kept, "https://*.jstor.org/*", ...(allSites ? [ALL_SITES_ORIGIN] : [])],
    });

    (page.document.getElementById("revoke-all") as HTMLButtonElement).click();
    await settle();
    expect([...page.grantedOrigins].sort()).toEqual([...kept].sort());
    expect((page.document.getElementById("provider-permission-message") as HTMLElement).hidden).toBe(true);
  });

test("revoke all says when Chrome does not give library access back", async () => {
  const required = requiredHosts();
  const page = await optionsDocument({
    manifestHosts: required,
    origins: [...required, ALL_SITES_ORIGIN],
    requestFails: true,
  });

  (page.document.getElementById("revoke-all") as HTMLButtonElement).click();
  await settle();
  const message = page.document.getElementById("provider-permission-message") as HTMLElement;
  expect(message.hidden).toBe(false);
  expect(message.textContent).toContain("Library access also ended");
});

for (const control of ["the row's switch", "revoke all"] as const)
  test(`in Firefox ${control} also revokes the single-host grant the popup made, not a library's`, async () => {
    const libraries = ["https://onesearch.library.example.edu/*", "https://university.primo.exlibrisgroup.com/*"];
    const page = await optionsDocument({
      firefox: true,
      manifestHosts: requiredHosts(),
      resolverOrigins: libraries.map((pattern) => pattern.slice(0, -2)),
      origins: ["https://www.jstor.org/*", ...libraries, ...(control === "revoke all" ? [] : ["https://*.jstor.org/*"])],
    });
    const button = control === "revoke all"
      ? page.document.getElementById("revoke-all")
      : sourceRow(page.document, "sources", "https://*.jstor.org/*")?.querySelector("button[role='switch']");
    (button as HTMLButtonElement).click();
    await settle();
    expect([...page.grantedOrigins].sort()).toEqual([...libraries].sort());
    expect(page.permissionRequests).toEqual([]);
  });
