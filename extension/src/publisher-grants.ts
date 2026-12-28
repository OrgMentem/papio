// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { ALL_SITES_ORIGIN, migrateManagedState, publisherHost, STORAGE_KEY } from "./state";

// Only names of exact grants, never visited pages or missing hosts. This is
// evidence for the Restore label, not authority to access or request a site.
const HISTORY = "papio_publisher_grants_v1";

// Only the worker writes this bounded list. Do not retain URLs, paper
// identifiers or job counts after the session ends.
export const BLOCKED_PUBLISHERS = "papio_blocked_publishers_v1";
let pendingWrite = Promise.resolve();

async function readBlocked(): Promise<string[]> {
  const values: unknown = (await chrome.storage.local.get(BLOCKED_PUBLISHERS))[BLOCKED_PUBLISHERS];
  return Array.isArray(values)
    ? values.filter((host): host is string => typeof host === "string" && publisherHost(host) === host)
    : [];
}

export function rememberBlockedPublisher(value: string): Promise<void> {
  const host = publisherHost(value);
  if (!host) return Promise.resolve();
  pendingWrite = pendingWrite.then(async () => {
    const hosts = await readBlocked();
    if (!hosts.includes(host)) await chrome.storage.local.set({ [BLOCKED_PUBLISHERS]: [...hosts.slice(-255), host] });
  }).catch(() => {
    // A storage failure must not delay handoff recovery or replace unread history.
  });
  return pendingWrite;
}

export async function blockedPublishers(): Promise<string[]> {
  return readBlocked().catch(() => []);
}

export function missingPublishers(
  hosts: Iterable<string>, origins: readonly string[], libraries: readonly string[],
): string[] {
  const candidates = new Set<string>();
  for (const value of hosts) {
    const host = publisherHost(value);
    if (host) candidates.add(`https://${host}/*`);
  }
  return individualSites([...candidates], libraries).filter((origin) => !coveringPattern(origin, origins));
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

export async function observedPublisherHosts(): Promise<Set<string>> {
  const hosts = new Set<string>();
  try {
    const values: unknown = (await chrome.storage.local.get(HISTORY))[HISTORY];
    if (Array.isArray(values)) {
      for (const host of values) {
        if (typeof host === "string" && publisherHost(host) === host) hosts.add(host);
      }
    }
  } catch {
    // History is optional. Never substitute it for a failed permission read.
  }
  return hosts;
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
      chrome.permissions.getAll(), area.get(STORAGE_KEY), observedPublisherHosts(),
    ]);
    const store = migrateManagedState(state[STORAGE_KEY]);
    const libraries = (store.resolverOrigins ?? []).map((origin) => `${origin}/*`);
    await rememberPublisherSites(hosts, individualSites(permissions.origins ?? [], libraries));
  } catch {
    // Missing APIs or store access must not interrupt worker startup or a grant.
  }
}
