// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Acquire without the popup: two right-click items (a link, a selection) and
// one keyboard shortcut (the current page). This module decides which paper a
// gesture names and shows the receipt; Bridge.requestIdentifierAcquire sends
// it. No page content is read for a right-click. The shortcut reads the page's
// metadata once, with the same harvester as the popup.

import { extractPageDOI } from "./deliver";
import {
  identifierFromLink,
  identifierFromSelection,
  type PaperIdentifier,
} from "./identifier-extract";
import {
  collectPageMetadata,
  renderInPageAcknowledgement,
  type InPageAcknowledgementKind,
  type PageProbeResult,
} from "./page-inject";
import type { SuccessAckMode } from "./state";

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
];

/** What happened to one identifier the researcher asked papio to acquire. */
export type IdentifierAcquireOutcome =
  | "queued"
  | "already_queued"
  | "already_held"
  | "unavailable"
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
}

export interface MenuClick {
  menuItemId: string | number;
  linkUrl?: string | undefined;
  selectionText?: string | undefined;
}

const SUCCESS_KINDS: ReadonlySet<InPageAcknowledgementKind> = new Set([
  "queued",
  "already_queued",
  "already_held",
]);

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
    const doi = page === undefined ? undefined : extractPageDOI(page.probe);
    const identifier = doi === undefined
      ? identifierFromLink(tab.url)
      : { kind: "doi" as const, value: doi };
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
    await this.show(tab, outcome);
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
   * popup has no other place to say that it did not work. */
  private async show(
    tab: DirectAcquireTab | undefined,
    kind: InPageAcknowledgementKind,
  ): Promise<void> {
    if (tab?.id === undefined || tab.id < 0) return;
    if (SUCCESS_KINDS.has(kind) && (await this.deps.successAckMode()) !== "all") return;
    if (!(await this.stillShows(tab))) return;
    try {
      await this.deps.executeScript({
        target: { tabId: tab.id },
        func: renderInPageAcknowledgement,
        args: [kind, true],
      });
    } catch {
      // The page refuses injection. The job, if any, is in the inbox, and papio
      // asks for no broader permission to cover this.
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
      title: "Acquire selected DOI, arXiv ID or PMID with papio",
      contexts: ["selection"],
    });
  });
}
