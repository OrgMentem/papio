/** Compare only the stable, non-secret part of a provider download URL.
 * Chrome may normalize a signed query before onDeterminingFilename fires. */
function sameDownloadRoute(a: string, b: string): boolean {
  try {
    const left = new URL(a);
    const right = new URL(b);
    return left.origin === right.origin && left.pathname === right.pathname;
  } catch {
    return false;
  }
}

/** The origin-and-pathname key `sameDownloadRoute` compares, with the query and
 * fragment dropped. A provider delivery URL signs its query, so this is the only
 * part of it that may be written to extension storage. */
export function downloadRoute(url: string): string | undefined {
  try {
    const parsed = new URL(url);
    if (parsed.protocol !== "https:" && parsed.protocol !== "http:")
      return undefined;
    return `${parsed.origin}${parsed.pathname}`;
  } catch {
    return undefined;
  }
}

/** True when a persisted value is a route this worker generation may act on: a
 * bare origin and path. Anything carrying a query, a fragment, credentials or a
 * non-web scheme was not written by `downloadRoute`, so it is rejected rather
 * than used as a steering key or re-persisted. */
export function isDownloadRoute(value: string): boolean {
  return downloadRoute(value) === value;
}

interface ObservedDownload {
  url?: string | undefined;
  finalUrl?: string | undefined;
}

function matches(item: ObservedDownload, pending: string): boolean {
  return (typeof item.url === "string" && (item.url === pending || sameDownloadRoute(item.url, pending))) ||
    (typeof item.finalUrl === "string" && (item.finalUrl === pending || sameDownloadRoute(item.finalUrl, pending)));
}

/** Multiple URLs for one job are fine. Two distinct jobs have no unique owner. */
export function pendingJobFor(item: ObservedDownload, pending: ReadonlyMap<string, string>): string | undefined {
  let matched: string | undefined;
  for (const [url, jobID] of pending) {
    if (!matches(item, url)) continue;
    if (matched !== undefined && matched !== jobID) return undefined;
    matched = jobID;
  }
  return matched;
}

type Tracks = ReadonlyMap<string, { ids: ReadonlySet<number> }>;

/** downloads.download may resolve before Chrome asks for the filename. */
export function trackedJobFor(downloadID: number, tracks: Tracks): string | undefined {
  let matched: string | undefined;
  for (const [jobID, track] of tracks) {
    if (!track.ids.has(downloadID)) continue;
    if (matched !== undefined) return undefined;
    matched = jobID;
  }
  return matched;
}

/** Grabs use the first armed match, unlike job correlation. */
export function pendingGrabIDFor(
  item: ObservedDownload, pending: ReadonlyMap<string, { grabID: string }>,
): string | undefined {
  for (const [url, grab] of pending) {
    if (matches(item, url)) return grab.grabID;
  }
  return undefined;
}

export function trackedGrabFor(downloadID: number, tracks: Tracks): string | undefined {
  for (const [grabID, track] of tracks) {
    if (track.ids.has(downloadID)) return grabID;
  }
  return undefined;
}
