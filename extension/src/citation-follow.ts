// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Hands one DOI from the popup to the inbox, where the user reviews a citation
// watch before anything is saved. The inbox URL cannot carry it: the worker
// authorizes the inbox by its exact URL. Session storage is browser-local and
// the note is read once.

const CITATION_FOLLOW_KEY = "papio_citation_follow_v1";
/** A note that no inbox picked up must not open a form much later. */
const CITATION_FOLLOW_TTL_MS = 60_000;

function followDOI(value: unknown): string | undefined {
  if (typeof value !== "object" || value === null) return undefined;
  const { doi, at } = value as { doi?: unknown; at?: unknown };
  if (typeof doi !== "string" || typeof at !== "number") return undefined;
  const age = Date.now() - at;
  if (age < 0 || age > CITATION_FOLLOW_TTL_MS) return undefined;
  return doi.startsWith("10.") && doi.length <= 512 ? doi : undefined;
}

export async function requestCitationFollow(doi: string): Promise<void> {
  await chrome.storage.session.set({ [CITATION_FOLLOW_KEY]: { doi, at: Date.now() } });
}

/** Reports each requested DOI once, including one that was stored before this
 * page loaded. */
export function watchCitationFollow(follow: (doi: string) => void): void {
  if (typeof chrome === "undefined") return;
  const session = chrome.storage?.session;
  if (session === undefined) return;
  const take = async (): Promise<void> => {
    const stored = (await session.get(CITATION_FOLLOW_KEY))[CITATION_FOLLOW_KEY];
    if (stored === undefined) return;
    await session.remove(CITATION_FOLLOW_KEY);
    const doi = followDOI(stored);
    if (doi !== undefined) follow(doi);
  };
  const run = (): void => {
    void take().catch(() => undefined);
  };
  chrome.storage.onChanged?.addListener((changes, area) => {
    if (area === "session" && changes[CITATION_FOLLOW_KEY]?.newValue !== undefined) run();
  });
  run();
}
