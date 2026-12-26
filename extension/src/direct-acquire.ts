// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Acquire without the popup: two right-click items (a link, a selection) and
// one keyboard shortcut (the current page). This module decides which paper a
// gesture names and shows the receipt; Bridge.requestIdentifierAcquire sends
// it. No page content is read for a right-click. The shortcut reads the page's
// metadata once, with the same harvester as the popup. A failure the page will
// not draw is kept for the popup and the inbox.

import { extractPageDOI } from "./deliver";
import {
  identifierFromLink,
  identifierFromPMCIDMeta,
  identifierFromSelection,
  type PaperIdentifier,
} from "./identifier-extract";
import {
  ACKNOWLEDGEMENT_FAILURES,
  collectPageMetadata,
  renderInPageAcknowledgement,
  type InPageAcknowledgementKind,
  type PageProbeResult,
} from "./page-inject";
import type { SuccessAckMode } from "./state";
import type { WorkReceipt } from "./work-entry";

export const LINK_MENU_ID = "papio-acquire-link";
export const SELECTION_MENU_ID = "papio-acquire-selection";
/** The key under `commands` in manifest.json. */
export const ACQUIRE_PAGE_COMMAND = "acquire-page";

/** The link item appears only on a link that can name a paper, so it adds
 * nothing to the menu of an ordinary link. The click still decides: a
 * supplement link matches here and is refused there. */
const PAPER_LINK_PATTERNS = [
  "*://*/*10.*",
  "*://arxiv.org/*",
  "*://*.arxiv.org/*",
  "*://pubmed.ncbi.nlm.nih.gov/*",
  "*://pmc.ncbi.nlm.nih.gov/*",
  "*://*.ncbi.nlm.nih.gov/pmc/*",
  "*://*.europepmc.org/*",
];

/** What happened to one identifier the researcher asked papio to acquire. */
export type IdentifierAcquireOutcome =
  | "queued"
  | "already_queued"
  | "already_held"
  | "unavailable"
  | "outdated"
  | "failed";

export interface IdentifierAcquireRequest {
  identifier: PaperIdentifier;
  /** The page the gesture happened on. Only its origin leaves the extension. */
  pageURL: string;
  title?: string;
  source: "context_menu" | "shortcut";
}

export interface DirectAcquireTab {
  id?: number | undefined;
  url?: string | undefined;
  title?: string | undefined;
}

export interface DirectAcquireDeps {
  acquire(request: IdentifierAcquireRequest): Promise<IdentifierAcquireOutcome>;
  getTab(tabID: number): Promise<DirectAcquireTab>;
  activeTab(): Promise<DirectAcquireTab | undefined>;
  executeScript(injection: {
    target: { tabId: number };
    func: (...args: never[]) => unknown;
    args?: unknown[];
  }): Promise<{ result?: unknown }[]>;
  successAckMode(): Promise<SuccessAckMode>;
  /** Keep a failure where papio's own UI shows it. */
  keepFailure(receipt: WorkReceipt): Promise<void>;
}

export interface MenuClick {
  menuItemId: string | number;
  linkUrl?: string | undefined;
  selectionText?: string | undefined;
}

export class DirectAcquire {
  constructor(private readonly deps: DirectAcquireDeps) {}

  async menuClicked(info: MenuClick, tab: DirectAcquireTab | undefined): Promise<void> {
    let identifier: PaperIdentifier | undefined;
    if (info.menuItemId === LINK_MENU_ID) {
      identifier = identifierFromLink(info.linkUrl ?? "");
    } else if (info.menuItemId === SELECTION_MENU_ID) {
      const selected = identifierFromSelection(info.selectionText ?? "");
      if (!selected.ok && selected.reason === "several") {
        return this.show(tab, "several_identifiers");
      }
      identifier = selected.ok ? selected.identifier : undefined;
    } else {
      return;
    }
    await this.submit(tab, identifier, "context_menu");
  }

  async commandPressed(command: string, pressedOn?: DirectAcquireTab): Promise<void> {
    if (command !== ACQUIRE_PAGE_COMMAND) return;
    const tab = pressedOn ?? (await this.deps.activeTab().catch(() => undefined));
    if (tab?.id === undefined || tab.url === undefined) return;
    const page = await this.readPage(tab.id);
    // The harvest is a round trip. If the tab moved on, its facts belong to a
    // page the researcher did not press the shortcut on.
    if (!(await this.stillShows(tab))) return;
    // An arXiv, PubMed or PubMed Central record address names the paper itself. Elsewhere the
    // article's metadata outranks its address. A DOI the page only links to or
    // prints is usually a cited paper, so neither is read.
    let identifier = identifierFromLink(tab.url);
    if (page !== undefined && (identifier === undefined || identifier.kind === "doi")) {
      const { anchorHrefs: _links, bodyText: _text, ...article } = page.probe;
      const doi = extractPageDOI(article);
      if (doi !== undefined) identifier = { kind: "doi", value: doi };
    }
    identifier ??= page === undefined ? undefined : identifierFromPMCIDMeta(page.probe.meta ?? []);
    const title = page?.title || tab.title;
    await this.submit(tab, identifier, "shortcut", title);
  }

  private async submit(
    tab: DirectAcquireTab | undefined,
    identifier: PaperIdentifier | undefined,
    source: IdentifierAcquireRequest["source"],
    title?: string,
  ): Promise<void> {
    // Never a title-only request: without an identifier nothing is sent.
    if (identifier === undefined) return this.show(tab, "no_identifier");
    const outcome = await this.deps
      .acquire({
        identifier,
        pageURL: tab?.url ?? "",
        ...(title ? { title } : {}),
        source,
      })
      .catch(() => "failed" as const);
    await this.show(tab, outcome, identifier);
  }

  private async readPage(tabID: number): Promise<PageProbeResult | undefined> {
    try {
      const [injected] = await this.deps.executeScript({
        target: { tabId: tabID },
        func: collectPageMetadata,
      });
      const result = injected?.result as PageProbeResult | null | undefined;
      return Array.isArray(result?.probe?.meta) ? (result ?? undefined) : undefined;
    } catch {
      // A PDF viewer or a privileged page refuses injection. The tab's address
      // can still name the paper.
      return undefined;
    }
  }

  private async stillShows(tab: DirectAcquireTab): Promise<boolean> {
    if (tab.id === undefined) return false;
    const now = await this.deps.getTab(tab.id).catch(() => undefined);
    return now !== undefined && now.url === tab.url;
  }

  /** The receipt. The preference hides successes only: a gesture outside the
   * popup has no other place to say that it did not work. A queued or held
   * paper is in the inbox whether or not the page draws the message; a failure
   * leaves nothing there, so it is kept when the page does not. */
  private async show(
    tab: DirectAcquireTab | undefined,
    kind: InPageAcknowledgementKind,
    identifier?: PaperIdentifier,
  ): Promise<void> {
    const failure = (ACKNOWLEDGEMENT_FAILURES as Partial<Record<InPageAcknowledgementKind, string>>)[kind];
    if (failure === undefined && (await this.deps.successAckMode()) !== "all") return;
    if (await this.draw(tab, failure === undefined ? [kind, true] : [kind, true, failure])) return;
    if (failure === undefined) return;
    const input = identifier === undefined ? "" : `${identifier.kind}:${identifier.value}`;
    await this.deps
      .keepFailure({
        at: Date.now(),
        input,
        reply: {
          ok: false,
          error: { code: kind, message: input === "" ? failure : `${failure} (${input})` },
        },
        ...(tab?.id !== undefined && tab.id >= 0 ? { tabId: tab.id } : {}),
      })
      .catch((error) => console.warn("papio: could not keep an acquire failure", error));
  }

  private async draw(tab: DirectAcquireTab | undefined, args: unknown[]): Promise<boolean> {
    if (tab?.id === undefined || tab.id < 0 || !(await this.stillShows(tab))) return false;
    try {
      await this.deps.executeScript({
        target: { tabId: tab.id },
        func: renderInPageAcknowledgement,
        args,
      });
      return true;
    } catch {
      // A PDF viewer or a privileged page refuses injection. papio asks for no
      // broader permission to cover this.
      return false;
    }
  }
}

/** The menu calls registration needs. Chrome and Firefox both keep the items
 * of a background that sleeps, so they are created on install and update only;
 * clearing first keeps an update from failing on a duplicate id. */
export interface MenuRegistry {
  removeAll(callback: () => void): void;
  create(item: {
    id: string;
    title: string;
    contexts: ["link"] | ["selection"];
    targetUrlPatterns?: string[];
  }): unknown;
}

export function registerAcquireMenus(menus: MenuRegistry): void {
  menus.removeAll(() => {
    menus.create({
      id: LINK_MENU_ID,
      title: "Acquire with papio",
      contexts: ["link"],
      targetUrlPatterns: PAPER_LINK_PATTERNS,
    });
    menus.create({
      id: SELECTION_MENU_ID,
      title: "Acquire selected DOI, arXiv ID, PMID or PMCID with papio",
      contexts: ["selection"],
    });
  });
}
