import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import {
  ACQUIRE_PAGE_COMMAND,
  DirectAcquire,
  LINK_MENU_ID,
  registerAcquireMenus,
  SELECTION_MENU_ID,
  type DirectAcquireTab,
  type IdentifierAcquireOutcome,
  type IdentifierAcquireRequest,
} from "../src/direct-acquire";
import { collectPageMetadata, renderInPageAcknowledgement } from "../src/page-inject";
import type { SuccessAckMode } from "../src/state";

const PAGE = "https://scholar.example.org/results?q=private";

function harness(options: {
  outcome?: IdentifierAcquireOutcome;
  mode?: SuccessAckMode;
  probe?: unknown;
  /** The tab's address when papio looks again. */
  later?: string;
} = {}) {
  const sent: IdentifierAcquireRequest[] = [];
  const shown: unknown[][] = [];
  const tab: DirectAcquireTab = { id: 7, url: PAGE, title: "Results" };
  const direct = new DirectAcquire({
    acquire: async (request) => {
      sent.push(request);
      return options.outcome ?? "queued";
    },
    getTab: async () => ({ ...tab, url: options.later ?? tab.url }),
    activeTab: async () => tab,
    executeScript: async (injection) => {
      if (injection.func === (collectPageMetadata as unknown)) {
        if (options.probe === undefined) throw new Error("Cannot access contents of the page");
        return [{ result: options.probe }];
      }
      expect(injection.func).toBe(renderInPageAcknowledgement as never);
      shown.push(injection.args ?? []);
      return [{}];
    },
    successAckMode: async () => options.mode ?? "all",
  });
  return { direct, sent, shown, tab };
}

test("a link click acquires the DOI in the link and shows the receipt", async () => {
  const h = harness();
  await h.direct.menuClicked(
    { menuItemId: LINK_MENU_ID, linkUrl: "https://doi.org/10.1000/example.42" },
    h.tab,
  );
  expect(h.sent).toEqual([{
    identifier: { kind: "doi", value: "10.1000/example.42" },
    pageURL: PAGE,
    source: "context_menu",
  }]);
  expect(h.shown).toEqual([["queued", true]]);
});

test("a selection click acquires a labelled arXiv ID", async () => {
  const h = harness({ outcome: "already_queued" });
  await h.direct.menuClicked(
    { menuItemId: SELECTION_MENU_ID, selectionText: "arXiv:2401.00001" },
    h.tab,
  );
  expect(h.sent.map((request) => request.identifier)).toEqual([{ kind: "arxiv", value: "2401.00001" }]);
  expect(h.shown).toEqual([["already_queued", true]]);
});

test("a refused link or selection sends nothing and says why", async () => {
  for (const [info, kind] of [
    [{ menuItemId: LINK_MENU_ID, linkUrl: "https://publisher.example.org/doi/suppl/10.1000/example.42/suppl_file/s1.pdf" }, "no_identifier"],
    [{ menuItemId: SELECTION_MENU_ID, selectionText: "12345678" }, "no_identifier"],
    [{ menuItemId: SELECTION_MENU_ID, selectionText: "10.1000/a1 10.1000/b2" }, "several_identifiers"],
  ] as const) {
    // A refusal is not a success acknowledgement, so the preference keeps it.
    const h = harness({ mode: "off" });
    await h.direct.menuClicked(info, h.tab);
    expect(h.sent).toEqual([]);
    expect(h.shown).toEqual([[kind, true]]);
  }
});

test("the acknowledgement preference hides successes and never failures", async () => {
  for (const [outcome, shown] of [["queued", 0], ["already_held", 0], ["failed", 1], ["unavailable", 1]] as const) {
    const h = harness({ mode: "errors", outcome });
    await h.direct.menuClicked({ menuItemId: SELECTION_MENU_ID, selectionText: "PMID: 12345678" }, h.tab);
    expect(h.sent).toHaveLength(1);
    expect(h.shown).toHaveLength(shown);
  }
});

test("the receipt never lands on a page the tab moved to", async () => {
  const h = harness({ later: "https://elsewhere.example.org/" });
  await h.direct.menuClicked({ menuItemId: SELECTION_MENU_ID, selectionText: "10.1000/example.42" }, h.tab);
  expect(h.sent).toHaveLength(1);
  expect(h.shown).toEqual([]);
});

test("another extension item or command does nothing", async () => {
  const h = harness();
  await h.direct.menuClicked({ menuItemId: "other", selectionText: "10.1000/example.42" }, h.tab);
  await h.direct.commandPressed("other", h.tab);
  expect(h.sent).toEqual([]);
  expect(h.shown).toEqual([]);
});

test("the shortcut acquires the DOI the page declares, with its title", async () => {
  const h = harness({
    probe: {
      url: PAGE,
      probe: { meta: [{ name: "citation_doi", content: "10.1000/example.42" }], href: PAGE },
      title: "An Example Paper",
    },
  });
  await h.direct.commandPressed(ACQUIRE_PAGE_COMMAND);
  expect(h.sent).toEqual([{
    identifier: { kind: "doi", value: "10.1000/example.42" },
    pageURL: PAGE,
    title: "An Example Paper",
    source: "shortcut",
  }]);
  expect(h.shown).toEqual([["queued", true]]);
});

test("the shortcut reads the address when the page refuses injection", async () => {
  const h = harness();
  h.tab.url = "https://arxiv.org/pdf/2401.00001v2";
  await h.direct.commandPressed(ACQUIRE_PAGE_COMMAND, h.tab);
  expect(h.sent.map((request) => request.identifier)).toEqual([{ kind: "arxiv", value: "2401.00001v2" }]);
});

test("the shortcut sends no title-only request and drops a page that changed", async () => {
  const none = harness({ probe: { url: PAGE, probe: { meta: [], href: PAGE }, title: "Only a title" } });
  await none.direct.commandPressed(ACQUIRE_PAGE_COMMAND, none.tab);
  expect(none.sent).toEqual([]);
  expect(none.shown).toEqual([["no_identifier", true]]);

  const moved = harness({
    later: "https://elsewhere.example.org/",
    probe: { url: PAGE, probe: { meta: [{ name: "citation_doi", content: "10.1000/example.42" }], href: PAGE } },
  });
  await moved.direct.commandPressed(ACQUIRE_PAGE_COMMAND, moved.tab);
  expect(moved.sent).toEqual([]);
  expect(moved.shown).toEqual([]);
});

test("menus register once, and the manifest declares what they need", () => {
  const calls: unknown[] = [];
  registerAcquireMenus({
    removeAll: (done) => { calls.push("clear"); done(); },
    create: (item) => calls.push([item.id, item.contexts]),
  });
  expect(calls).toEqual([
    "clear",
    [LINK_MENU_ID, ["link"]],
    [SELECTION_MENU_ID, ["selection"]],
  ]);
  const manifest = JSON.parse(readFileSync(new URL("../manifest.json", import.meta.url), "utf8")) as {
    permissions: string[];
    commands: Record<string, unknown>;
  };
  expect(manifest.permissions).toContain("contextMenus");
  expect(Object.keys(manifest.commands)).toEqual([ACQUIRE_PAGE_COMMAND]);
});
