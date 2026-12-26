// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Supplement capture: after the daemon has taken a paper that papio downloaded
// from an article page, download the supplementary PDFs that page links, one at
// a time, into the job's components directory. On only while the daemon
// advertises supplements_v1, which follows `[acquisition] supplements`.
//
// The main file never waits on any of this. The links are read while the page
// is still open, the daemon decides whether and how many to take, and every
// failure here ends the capture without touching the job. State is memory-only:
// a worker that dies mid-capture loses the rest, and the daemon collects the
// landing directory when its grant lapses. URLs never leave the extension.

import type { AdapterSpec } from "./adapters/types";
import {
  MAX_SUPPLEMENT_LINKS,
  SUPPLEMENT_COMPONENTS_DIR,
  type SupplementCompletePayload,
  type SupplementGrantPayload,
  type SupplementRequestPayload,
} from "./protocol";

/** How long the paper's tab may stay open for an unfinished link read. */
const COLLECT_WAIT_MS = 2_000;
/** Waits before asking again while the daemon still validates the paper. */
const MAIN_PENDING_RETRY_MS = [5_000, 15_000, 30_000] as const;
/** One file's budget; a slower one ends the capture. */
const FILE_TIMEOUT_MS = 180_000;

/**
 * Read one adapter's supplement links from its article page.
 *
 * Injected with chrome.scripting.executeScript, so it must stay
 * self-contained: no import, helper, or closure. `doc` is null in the page and
 * a parsed fixture under test. Returns https links on the page's own origin,
 * in page order, each once, and nothing at all unless the page carries exactly
 * the expected work's DOI.
 */
export function collectSupplementLinks(
  doc: Document | null,
  spec: Pick<AdapterSpec, "supplement" | "workEvidence">,
  expectedDOI: string,
  limit: number,
): string[] {
  const page = doc ?? document;
  const { supplement: rule, workEvidence: evidence } = spec;
  if (rule === undefined || evidence?.kind !== "doi" || evidence.attribute === undefined) return [];
  const normalize = (value: string): string => value.trim().toLowerCase().replace(/^doi:\s*/, "");
  const pageDOI = normalize(page.querySelector(evidence.selector)?.getAttribute(evidence.attribute) ?? "");
  if (pageDOI === "" || pageDOI !== normalize(expectedDOI)) return [];
  const base = new URL(page.URL);
  if (base.protocol !== "https:") return [];
  const path = new RegExp(rule.pathPattern);
  const links: string[] = [];
  for (const anchor of Array.from(page.querySelectorAll(rule.selector))) {
    const href = anchor.getAttribute("href");
    if (href === null || href.trim() === "") continue;
    try {
      const url = new URL(href, base);
      if (url.origin !== base.origin || url.username !== "" || url.password !== "") continue;
      const match = path.exec(decodeURIComponent(url.pathname));
      if (match === null || (match[1] !== undefined && normalize(match[1]) !== pageDOI)) continue;
      url.hash = "";
      if (!links.includes(url.href)) links.push(url.href);
    } catch {
      continue; // not a URL this page could load
    }
    if (links.length >= limit) break;
  }
  return links;
}

interface DownloadRecord {
  id: number;
  url?: string | undefined;
  state?: string | undefined;
  filename?: string | undefined;
  fileSize?: number | undefined;
  mime?: string | undefined;
}

/** The part of BridgeDeps the capture uses. */
export interface SupplementDeps {
  tabs: { get(tabID: number): Promise<{ url?: string | undefined }> };
  scripting: {
    executeScript(injection: {
      target: { tabId: number };
      func: (...args: never[]) => unknown;
      args?: unknown[];
    }): Promise<{ result?: unknown }[]>;
  };
  downloads: {
    search(query: { id: number }): Promise<DownloadRecord[]>;
    download(options: { url: string; filename: string; conflictAction: "uniquify"; saveAs: false }): Promise<number>;
    removeFile(downloadID: number): Promise<void>;
    erase(query: { id: number }): Promise<number[]>;
  };
  setTimeout(fn: () => void, ms: number): void;
}

/** The Bridge state and behaviour the capture depends on. */
export interface SupplementContext {
  /** The daemon advertised the feature on this connection. */
  enabled(): boolean;
  /** The packaged, unsuspended adapter for a page host. */
  adapterFor(host: string): AdapterSpec | undefined;
  send(
    type: "supplement_request" | "supplement_complete",
    payload: SupplementRequestPayload | SupplementCompletePayload,
    jobID: string,
  ): boolean;
}

interface Capture {
  links: string[];
  request?: SupplementRequestPayload;
  collected: Promise<void>;
  retries: number;
  phase: "collecting" | "requested" | "downloading";
}

type Terminal = "complete" | "interrupted" | "timeout";

export class SupplementCapture {
  private readonly captures = new Map<string, Capture>();
  /** Every download this worker started here, for as long as it lives: a late
   * event for one must never be read as some job's paper. */
  private readonly owned = new Map<number, string>();
  /** Downloads whose downloads.download() has not returned an id, by exact URL. */
  private readonly starting = new Map<string, string>();
  private readonly waiting = new Map<number, (state: Terminal) => void>();

  constructor(
    private readonly deps: SupplementDeps,
    private readonly ctx: SupplementContext,
  ) {}

  /** The paper's download finished: read the page's links before the daemon's
   * answer closes the tab. Never awaited by the main-file path. */
  collect(jobID: string, tabID: number, expectedDOI: string | undefined): void {
    if (!this.ctx.enabled() || tabID < 0 || expectedDOI === undefined) return;
    // A read the daemon never answered (it refused that file) is replaced.
    if ((this.captures.get(jobID)?.phase ?? "collecting") !== "collecting") return;
    const capture: Capture = { links: [], collected: Promise.resolve(), retries: 0, phase: "collecting" };
    capture.collected = this.read(capture, tabID, expectedDOI).catch(() => {
      // A closed tab or a page papio may not read has no supplements to offer.
    });
    this.captures.set(jobID, capture);
  }

  private async read(capture: Capture, tabID: number, expectedDOI: string): Promise<void> {
    const tab = await this.deps.tabs.get(tabID);
    if (tab.url === undefined) return;
    const spec = this.ctx.adapterFor(new URL(tab.url).hostname);
    if (spec?.supplement === undefined) return;
    const results = await this.deps.scripting.executeScript({
      target: { tabId: tabID },
      func: collectSupplementLinks,
      args: [null, { supplement: spec.supplement, workEvidence: spec.workEvidence }, expectedDOI, MAX_SUPPLEMENT_LINKS],
    });
    const links = results[0]?.result;
    if (!Array.isArray(links)) return;
    capture.links = links.filter((link): link is string => typeof link === "string").slice(0, MAX_SUPPLEMENT_LINKS);
    if (capture.links.length > 0)
      capture.request = { adapter_id: spec.id, adapter_version: spec.version, count: capture.links.length };
  }

  /** The daemon answered the paper's download, so its tab is about to close.
   * Resolves once the links are read, or after a short bound, and asks. */
  async mainAcknowledged(jobID: string): Promise<void> {
    const capture = this.captures.get(jobID);
    if (capture === undefined || capture.phase !== "collecting") return;
    capture.phase = "requested";
    await Promise.race([
      capture.collected,
      new Promise<void>((resolve) => void this.deps.setTimeout(resolve, COLLECT_WAIT_MS)),
    ]);
    this.ask(jobID, capture);
  }

  private ask(jobID: string, capture: Capture): void {
    if (this.captures.get(jobID) !== capture) return;
    if (capture.request === undefined || !this.ctx.enabled() ||
        !this.ctx.send("supplement_request", capture.request, jobID))
      this.captures.delete(jobID);
  }

  /** Runs off the inbound chain: the caller must not await it. */
  async onGrant(jobID: string, grant: SupplementGrantPayload): Promise<void> {
    const capture = this.captures.get(jobID);
    if (capture === undefined || capture.phase !== "requested") return;
    if (grant.outcome === "main_pending") {
      const delay = MAIN_PENDING_RETRY_MS[capture.retries++];
      if (delay === undefined) this.captures.delete(jobID);
      else this.deps.setTimeout(() => this.ask(jobID, capture), delay);
      return;
    }
    if (grant.outcome !== "granted") {
      this.captures.delete(jobID);
      return;
    }
    capture.phase = "downloading";
    try {
      const links = capture.links.slice(0, grant.max_count);
      let remaining = grant.max_bytes;
      for (const [index, url] of links.entries()) {
        const { stop, ...result } = await this.fetch(jobID, url, index + 1, remaining);
        remaining -= result.size_bytes ?? 0;
        const final = stop || remaining <= 0 || index === links.length - 1;
        if (!this.ctx.send("supplement_complete", { ...result, final }, jobID) || final) return;
      }
    } finally {
      this.captures.delete(jobID);
    }
  }

  private async fetch(
    jobID: string,
    url: string,
    ordinal: number,
    maxBytes: number,
  ): Promise<Omit<SupplementCompletePayload, "final"> & { stop: boolean }> {
    const filename = `papio/${jobID}/${SUPPLEMENT_COMPONENTS_DIR}/supplement-${String(ordinal).padStart(2, "0")}.pdf`;
    let id: number;
    this.starting.set(url, filename);
    try {
      id = await this.deps.downloads.download({ url, filename, conflictAction: "uniquify", saveAs: false });
      this.owned.set(id, filename);
    } catch {
      return { status: "failed", stop: false };
    } finally {
      this.starting.delete(url);
    }
    try {
      const state = await this.ended(id);
      if (state === "timeout") return { status: "failed", stop: true };
      const [item] = await this.deps.downloads.search({ id });
      const name = (item?.filename ?? "").split(/[\\/]/).pop() ?? "";
      const size = item?.fileSize ?? 0;
      const mime = item?.mime?.split(";", 1)[0]?.trim().toLowerCase();
      // Some hosts label a PDF as plain bytes; the daemon checks the content.
      const plausible = mime === "application/pdf" || mime === "application/octet-stream";
      if (state === "complete" && name !== "" && size > 0 && size <= maxBytes && plausible)
        return { status: "saved", download_id: id, filename: name, size_bytes: size, stop: false };
    } catch {
      // An unreadable download record is a failed file.
    }
    await this.discard(id);
    return { status: "failed", stop: false };
  }

  /** Resolves when the download ends. It may have ended before its id was
   * known, so the record is read once after the waiter is in place. */
  private ended(id: number): Promise<Terminal> {
    return new Promise<Terminal>((resolve) => {
      this.waiting.set(id, resolve);
      this.deps.setTimeout(() => resolve("timeout"), FILE_TIMEOUT_MS);
      void this.deps.downloads.search({ id }).then(([item]) => {
        if (item?.state === "complete" || item?.state === "interrupted") resolve(item.state);
      }, () => {});
    }).finally(() => this.waiting.delete(id));
  }

  private async discard(id: number): Promise<void> {
    await this.deps.downloads.removeFile(id).catch(() => {});
    await this.deps.downloads.erase({ id }).catch(() => []);
  }

  /** The steered path of a download started here; undefined for any other. */
  filenameFor(item: Pick<DownloadRecord, "id" | "url">): string | undefined {
    return this.owned.get(item.id) ?? this.starting.get(item.url ?? "");
  }

  /** Consumes the terminal event of a download started here. */
  onChanged(delta: { id: number; state?: { current?: string | undefined } | undefined }): boolean {
    const state = delta.state?.current;
    if (state === "complete" || state === "interrupted") this.waiting.get(delta.id)?.(state);
    return this.owned.has(delta.id);
  }
}
