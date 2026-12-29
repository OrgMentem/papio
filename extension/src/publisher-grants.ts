// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { ALL_SITES_ORIGIN, migrateManagedState, publisherHost, STORAGE_KEY, type StoreShape } from "./state";

// Only names of exact grants, never visited pages or missing hosts. This is
// evidence for the Restore label, not authority to access or request a site.
const HISTORY = "papio_publisher_grants_v1";

// Only the worker writes this bounded list. Do not retain URLs, paper
// identifiers or job counts after the session ends.
export const BLOCKED_PUBLISHERS = "papio_blocked_publishers_v1";
let pendingWrite = Promise.resolve();

async function readHosts(key: string): Promise<string[]> {
  const values: unknown = (await chrome.storage.local.get(key))[key];
  return Array.isArray(values)
    ? values.filter((host): host is string => typeof host === "string" && publisherHost(host) === host)
    : [];
}

export function rememberBlockedPublisher(value: string): Promise<void> {
  const host = publisherHost(value);
  if (!host) return Promise.resolve();
  pendingWrite = pendingWrite.then(async () => {
    const hosts = await readHosts(BLOCKED_PUBLISHERS);
    if (!hosts.includes(host)) await chrome.storage.local.set({ [BLOCKED_PUBLISHERS]: [...hosts.slice(-255), host] });
  }).catch(() => {
    // A storage failure must not delay handoff recovery or replace unread history.
  });
  return pendingWrite;
}

export async function blockedPublishers(): Promise<string[] | undefined> {
  return readHosts(BLOCKED_PUBLISHERS).catch(() => undefined);
}

// A grant clears the badge before the worker resumes each job. If access
// lapses in between, the job marker can be the only remaining live evidence.
// Recheck both sources against the same permissions as the historical review.
export function missingPublishers(
  store: StoreShape, origins: readonly string[], history: readonly string[], observed: ReadonlySet<string>,
): { blocked: string[]; missing: Set<string> } {
  const libraries = (store.resolverOrigins ?? []).map((origin) => `${origin}/*`);
  const required = chrome.runtime.getManifest().host_permissions ?? [];
  const blocked: string[] = [];
  const missing = new Set<string>();
  const consider = (host: string, live: boolean): void => {
    const origin = `https://${host}/*`;
    if (missing.has(origin) || publisherHost(host) !== host || libraries.includes(origin) ||
        coveringPattern(origin, required) || coveringPattern(origin, origins)) return;
    if (live) blocked.push(host);
    missing.add(origin);
  };
  for (const job of store.activeJobs) {
    if (job.blocked_provider_host) consider(job.blocked_provider_host, true);
  }
  for (const host of store.blockedProviderHosts ?? []) consider(host, true);
  for (const host of history) consider(host, false);
  for (const host of observed) consider(host, false);
  return { blocked, missing };
}

export function coveringPattern(origin: string, patterns: readonly string[], broaderOnly = false): string | undefined {
  let host: string;
  try {
    host = new URL(origin).host;
  } catch {
    return;
  }
  return patterns.find((pattern) => {
    if (broaderOnly && pattern === origin) return false;
    if (pattern === ALL_SITES_ORIGIN || pattern === "<all_urls>" || pattern === "*://*/*") return true;
    const m = /^(?:https|\*):\/\/(\*\.)?([^/*]+)\/\*$/.exec(pattern);
    if (!m) return false;
    return m[1] ? host === m[2] || host.endsWith(`.${m[2]}`) : host === m[2];
  });
}

export function coveredByManifest(origin: string): boolean {
  return coveringPattern(origin, chrome.runtime.getManifest().host_permissions ?? []) !== undefined;
}

/** Firefox can report manifest hosts as optional. Libraries are not publishers. */
export function individualSites(origins: readonly string[], libraries: readonly string[]): string[] {
  return origins.filter((origin) => {
    const host = /^https:\/\/([^/*]+)\/\*$/.exec(origin)?.[1];
    return host && publisherHost(host) === host && !libraries.includes(origin) && !coveredByManifest(origin);
  });
}

// Readers can omit Restore labels when history is unavailable. Writers
// must distinguish a failed read from an empty list to preserve prior grants.
export async function readPublisherGrants(): Promise<Set<string>> {
  return new Set(await readHosts(HISTORY));
}

export async function observedPublisherHosts(): Promise<Set<string>> {
  return readPublisherGrants().catch(() => new Set<string>());
}

export async function rememberPublisherSites(hosts: Set<string>, sites: readonly string[]): Promise<void> {
  const before = hosts.size;
  for (const site of sites) hosts.add(new URL(site).hostname);
  if (hosts.size !== before) await chrome.storage.local.set({ [HISTORY]: [...hosts] }).catch(() => {});
}

export async function observePublisherGrants(): Promise<void> {
  try {
    const area = chrome.storage.session ?? chrome.storage.local;
    const [permissions, state, hosts] = await Promise.all([
      chrome.permissions.getAll(), area.get(STORAGE_KEY), readPublisherGrants(),
    ]);
    const store = migrateManagedState(state[STORAGE_KEY]);
    const libraries = (store.resolverOrigins ?? []).map((origin) => `${origin}/*`);
    await rememberPublisherSites(hosts, individualSites(permissions.origins ?? [], libraries));
  } catch {
    // Missing APIs or store access must not interrupt worker startup or a grant.
  }
}
