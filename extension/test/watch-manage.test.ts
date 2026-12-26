// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The Manage watches view, against the real inbox page and a fake daemon that
// keeps the daemon's own rules for recovery and deletion.

import { afterEach, expect, test } from "bun:test";
import { readFileSync } from "node:fs";

import { Window } from "happy-dom";
import type { WatchListItem, WatchManageRequestPayload } from "../src/protocol";
import { isWatchManageCommand } from "../src/protocol";
import { cadenceText } from "../src/watch-manage";

interface RuntimeRequest {
  type: string;
  request: Record<string, unknown>;
}

type Command = Omit<WatchManageRequestPayload, "request_id">;

function watchItem(overrides: Partial<WatchListItem> = {}): WatchListItem {
  return {
    id: 1,
    label: "Reliance",
    kind: "discovery",
    mode: "alert",
    query: "appropriate reliance",
    collection: "Reading",
    oa_only: false,
    cadence_hours: 24,
    per_run_cap: 10,
    enabled: true,
    recovered: false,
    running: false,
    consecutive_failures: 0,
    pending_hits: 0,
    next_run_at: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

const windows: Window[] = [];
afterEach(async () => {
  for (const window of windows.splice(0)) await window.happyDOM.close();
});

async function settle(): Promise<void> {
  for (let turn = 0; turn < 60; turn += 1) await Promise.resolve();
}

let importSerial = 0;

async function inbox(options: {
  watches?: WatchListItem[];
  withHit?: boolean;
  features?: string[];
  follow?: { doi: string; at: number };
  manage?: (command: Command, watches: WatchListItem[]) => unknown;
  pageSize?: number;
  /** The handshake that names the features ends only when the snapshot does. */
  coldStart?: boolean;
}) {
  const window = new Window();
  windows.push(window);
  window.document.write(readFileSync(new URL("../src/inbox.html", import.meta.url), "utf8"));
  const watches = options.watches ?? [];
  const requests: RuntimeRequest[] = [];
  const session: Record<string, unknown> = options.follow === undefined ? {} : { papio_citation_follow_v1: options.follow };
  const storageListeners: ((changes: Record<string, unknown>, area: string) => void)[] = [];
  const pageSize = options.pageSize ?? 20;
  let handshakeDone = options.coldStart !== true;
  const items = options.withHit ? [{
    id: "hit:1:10.1000/test", kind: "watch_hit", rank: 1, title: "A new hit", facts: [], links: [],
    ops: ["acquire", "dismiss"], watches: [{ id: 1, label: "Reliance" }],
    first_seen_at: "2026-01-01T00:00:00Z", work: { title: "A new hit", doi: "10.1000/test" },
  }] : [];
  const counts = {
    pending_total: items.length, watch_hits: items.length, actions: 0, retractions: 0,
    jobs_working: 0, jobs_needs_review: 0, failure_groups_7d: 0,
  };
  const reply = ({ type, request }: RuntimeRequest): unknown => {
    switch (type) {
      case "papio.triage.snapshot":
        return { ok: true, snapshot: { schema: 1, generated_at: "2026-01-01T00:00:00Z", counts, items, has_more: false, unsupported_items_count: 0 } };
      case "papio.triage.counts":
        return { ok: true, counts, generated_at: "2026-01-01T00:00:00Z" };
      case "papio.watches.list": {
        const rest = watches.filter((watch) => watch.id > ((request["after_id"] as number | undefined) ?? 0));
        return {
          ok: true,
          list: {
            generated_at: "2026-01-01T00:00:00Z", total: watches.length,
            watches: rest.slice(0, pageSize).map((watch) => ({ ...watch })), has_more: rest.length > pageSize,
          },
        };
      }
      case "papio.watches.manage":
        expect(isWatchManageCommand(request)).toBe(true);
        return options.manage?.(request as unknown as Command, watches) ?? { ok: true, outcome: "applied" };
      default:
        return { ok: false, error: { code: "unexpected", message: "Unexpected message" } };
    }
  };
  Object.assign(globalThis, {
    window,
    document: window.document,
    Event: window.Event,
    KeyboardEvent: window.KeyboardEvent,
    Element: window.Element,
    HTMLElement: window.HTMLElement,
    HTMLButtonElement: window.HTMLButtonElement,
    HTMLInputElement: window.HTMLInputElement,
    HTMLTimeElement: window.HTMLTimeElement,
    HTMLSelectElement: window.HTMLSelectElement,
    chrome: {
      runtime: {
        sendMessage: async (message: RuntimeRequest) => {
          requests.push(message);
          if (message.type === "papio.triage.snapshot" && !handshakeDone) {
            for (let turn = 0; turn < 20; turn += 1) await Promise.resolve();
            handshakeDone = true;
          }
          return reply(message);
        },
      },
      downloads: {},
      storage: {
        local: { get: async () => ({}), set: async () => undefined },
        session: {
          get: async (key: string) =>
            key === "papio_state_v1"
              ? { papio_state_v1: { activeJobs: [], daemonFeatures: handshakeDone ? options.features ?? ["watch_manage_v1"] : [] } }
              : key in session ? { [key]: session[key] } : {},
          set: async () => undefined,
          remove: async (key: string) => { delete session[key]; },
        },
        onChanged: { addListener: (listener: (typeof storageListeners)[number]) => storageListeners.push(listener) },
      },
    },
  });
  importSerial += 1;
  await import(`../src/inbox.ts?watch-test=${importSerial}`);
  await settle();
  const document = window.document as unknown as Document;
  const byText = (text: string): HTMLButtonElement => {
    const found = Array.from(document.querySelectorAll<HTMLButtonElement>("#watch-panel button")).find((button) => button.textContent === text);
    if (found === undefined) throw new Error(`no button "${text}"`);
    return found;
  };
  return {
    document,
    watches,
    session,
    commands: () => requests.filter((message) => message.type === "papio.watches.manage").map((message) => message.request),
    lists: () => requests.filter((message) => message.type === "papio.watches.list").length,
    text: (selector: string) => document.querySelector(selector)?.textContent ?? "",
    button: byText,
    click: async (text: string) => {
      byText(text).click();
      await settle();
    },
    returnToInbox: async () => {
      window.dispatchEvent(new window.Event("focus"));
      await settle();
    },
    refresh: async () => {
      document.getElementById("refresh-inbox")!.click();
      await settle();
    },
    type: (name: string, value: string) => {
      const control = document.querySelector<HTMLInputElement>(`.watch-form [name="${name}"]`)!;
      control.value = value;
      control.dispatchEvent(new window.Event("input", { bubbles: true }) as unknown as Event);
    },
    pick: (mode: "alert" | "acquire") => {
      for (const radio of Array.from(document.querySelectorAll<HTMLInputElement>('.watch-form [name="mode"]'))) radio.checked = radio.value === mode;
      document.querySelector(".watch-form")!.dispatchEvent(new window.Event("change", { bubbles: true }) as unknown as Event);
    },
    submit: async () => {
      document.querySelector(".watch-form")!.dispatchEvent(new window.Event("submit", { bubbles: true, cancelable: true }) as unknown as Event);
      await settle();
    },
    follow: async (doi: string) => {
      session["papio_citation_follow_v1"] = { doi, at: Date.now() };
      for (const listener of storageListeners) listener({ papio_citation_follow_v1: { newValue: {} } }, "session");
      await settle();
    },
  };
}

test("an older daemon shows no watch controls and keeps the old empty text", async () => {
  const page = await inbox({ features: ["triage_snapshot_v1"] });
  expect(page.document.getElementById("watch-toolbar")!.hidden).toBe(true);
  expect(page.document.getElementById("watch-manage")!.hidden).toBe(true);
  expect(page.text("#watch-list")).toBe("Your watch list is clear.");
  expect(page.lists()).toBe(0);
  await page.follow("10.1000/example");
  expect(page.document.getElementById("watch-manage")!.hidden).toBe(true);
});

test("a page that opens before the daemon handshake still gets the watch controls", async () => {
  const page = await inbox({ coldStart: true });
  await settle();
  expect(page.document.getElementById("watch-toolbar")!.hidden).toBe(false);
});

test("the empty hits panel separates no watches, no new hits and a watch that is off", async () => {
  expect((await inbox({})).text("#watch-list")).toContain("You have no watches.");
  expect((await inbox({ watches: [watchItem()] })).text("#watch-list")).toBe("No new hits. Your watch is on schedule.");
  const off = watchItem({ id: 2, enabled: false, consecutive_failures: 5 });
  const mixed = await inbox({ watches: [watchItem(), off] });
  expect(mixed.text("#watch-list")).toContain("1 of your 2 watches is off");
  expect(mixed.text("#watch-summary")).toBe("1 of 2 watches off");
});

test("the acquire consequence is visible before a watch is saved", async () => {
  const page = await inbox({});
  await page.click("Manage watches");
  await page.click("New watch");
  // The mode that downloads nothing is preselected.
  expect(page.text(".watch-consequence")).toContain("papio downloads nothing until you choose Acquire");
  page.type("seed", " appropriate reliance ");
  page.type("cap", "4");
  page.type("collection", "Reading");
  page.pick("acquire");
  const consequence = page.text(".watch-consequence");
  expect(consequence).toContain("up to 4 new papers without asking you");
  expect(consequence).toContain("“Reading”");
  expect(consequence).toContain("even if automatic import is off");
  expect(page.commands()).toEqual([]);
  await page.submit();
  expect(page.commands()).toEqual([
    { op: "create", create: { mode: "acquire", query: "appropriate reliance", collection: "Reading", cadence_hours: 24, per_run_cap: 4 } },
  ]);
  expect(page.document.querySelector(".watch-form")).toBeNull();
});

test("a form that the daemon would refuse never leaves the page", async () => {
  const page = await inbox({});
  await page.click("Manage watches");
  await page.click("New watch");
  const attempt = async (fields: Record<string, string>): Promise<string> => {
    for (const [name, value] of Object.entries(fields)) page.type(name, value);
    await page.submit();
    return page.text(".watch-error");
  };
  expect(await attempt({})).toContain("Enter the words");
  expect(await attempt({ seed: "x", cap: "51" })).toContain("1 to 50");
  expect(await attempt({ cap: "5", cadence: "0" })).toContain("how often");
  expect(await attempt({ cadence: "4000" })).toContain("how often");
  expect(await attempt({ cadence: "1", "year-from": "2026", "year-to": "2020" })).toContain("after the last year");
  expect(await attempt({ "year-from": "", "year-to": "", "seed-kind": "cites" })).toContain("Enter a DOI");
  expect(page.commands()).toEqual([]);
});

test("an edit sends only what changed and keeps query and mode fixed", async () => {
  const page = await inbox({ watches: [watchItem({ pending_hits: 3, year_from: 2020 })] });
  await page.click("Manage watches");
  await page.click("Edit");
  expect(page.document.querySelector('.watch-form [name="mode"]')).toBeNull();
  expect(page.document.querySelector('.watch-form [name="seed"]')).toBeNull();
  await page.submit();
  expect(page.text(".watch-error")).toBe("Nothing changed.");
  page.type("cadence", "7");
  page.type("year-from", "");
  await page.submit();
  expect(page.commands()).toEqual([{ op: "edit", watch_id: 1, edit: { cadence_hours: 168, year_from: 0 } }]);
});

test("a tag edit leaves shortened fields and follow targets intact", async () => {
  const page = await inbox({ watches: [watchItem({
    label_shortened: true, collection_shortened: true, tags: ["earlier"], source: "openalex", author_id: "A12345",
  })] });
  await page.click("Manage watches");
  expect(page.text(".watch-row")).toContain("A12345");
  await page.click("Edit");
  page.type("tags", "new, tag\nnext");
  await page.submit();
  expect(page.commands()).toEqual([{ op: "edit", watch_id: 1, edit: { tags: ["new, tag", "next"] } }]);
});

test("a watch that is off can resume only after a run that worked", async () => {
  const page = await inbox({
    watches: [watchItem({ enabled: false, consecutive_failures: 5, last_error: "<b>feed</b> is down", next_run_at: undefined as never })],
    manage: (command, watches) => {
      if (command.op === "run") Object.assign(watches[0]!, { recovered: true, consecutive_failures: 0, last_error: undefined });
      if (command.op === "resume") Object.assign(watches[0]!, { enabled: true, recovered: false, next_run_at: "2026-01-02T00:00:00Z" });
      return { ok: true, outcome: command.op === "run" ? "started" : "applied" };
    },
  });
  await page.click("Manage watches");
  expect(page.text(".watch-row")).toContain("Off after 5 failed runs in a row");
  // Daemon text is text, never markup.
  expect(page.text(".watch-row .watch-error")).toBe("Last error: <b>feed</b> is down");
  expect(page.document.querySelector(".watch-row b")).toBeNull();
  expect(page.button("Resume").disabled).toBe(true);
  await page.click("Run now");
  expect(page.button("Resume").disabled).toBe(false);
  expect(page.text(".watch-row")).toContain("Run finished.");
  await page.click("Resume");
  expect(page.text(".watch-state")).toContain("Next run");
  expect(page.commands()).toEqual([{ op: "run", watch_id: 1 }, { op: "resume", watch_id: 1 }]);
});

test("removal deletes unreviewed hits only after a confirmation that names them", async () => {
  const page = await inbox({
    // The hits arrive after the page read the list.
    watches: [watchItem()],
    manage: (command, watches) => {
      if (!command.digest_revision) {
        watches[0]!.pending_hits = 2;
        watches[0]!.digest_revision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
        return { ok: true, outcome: "digest_pending", detail: "This watch still has hits that you have not reviewed." };
      }
      watches.splice(0, 1);
      return { ok: true, outcome: "applied" };
    },
  });
  await page.click("Manage watches");
  await page.click("Remove");
  expect(page.commands()).toEqual([]);
  await page.click("Remove watch");
  expect(page.commands()).toEqual([{ op: "remove", watch_id: 1 }]);
  expect(page.text(".watch-row")).toContain("delete 2 hits that you have not reviewed?");
  await page.click("Keep watch");
  expect(page.commands()).toHaveLength(1);
  await page.click("Remove");
  await page.click("Remove watch and hits");
  expect(page.commands()[1]).toEqual({ op: "remove", watch_id: 1, digest_revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" });
  expect(page.document.querySelector(".watch-row")).toBeNull();
});

test("a lost reply is not sent again and points at the list", async () => {
  const page = await inbox({ manage: () => ({ ok: false, error: { code: "connection_lost", message: "The connection closed." } }) });
  await page.click("Manage watches");
  await page.click("New watch");
  page.type("seed", "reliance");
  const before = page.lists();
  await page.submit();
  expect(page.commands()).toHaveLength(1);
  expect(page.text(".watch-form .watch-error")).toContain("Check the list before you try again");
  expect(page.lists()).toBeGreaterThan(before);
});

test("an inbox refresh keeps the form the user is filling in", async () => {
  const page = await inbox({ watches: [watchItem()] });
  await page.click("Manage watches");
  await page.click("New watch");
  page.type("seed", "half typed");
  await page.refresh();
  expect(page.document.querySelector<HTMLInputElement>('.watch-form [name="seed"]')!.value).toBe("half typed");
});

test("hidden hits do not block refresh or expose bulk actions while editing a watch", async () => {
  const page = await inbox({ withHit: true, watches: [watchItem()] });
  page.document.getElementById("watch-tab")!.click();
  page.document.querySelector<HTMLInputElement>("#watch-list .item-check input")!.click();
  const bar = page.document.getElementById("bulk-bar")!;
  expect(bar.hidden).toBe(false);
  await page.click("Manage watches");
  expect(bar.hidden).toBe(true);
  await page.click("Edit");
  page.type("tags", "draft");
  const before = page.lists();
  await page.returnToInbox();
  expect(page.lists()).toBeGreaterThan(before);
  expect(page.document.querySelector<HTMLTextAreaElement>('.watch-form [name="tags"]')!.value).toBe("draft");
  await page.click("Cancel");
  await page.click("Back to watch hits");
  expect(bar.hidden).toBe(false);
});

test("the list follows every page", async () => {
  const page = await inbox({ watches: [1, 2, 3, 4, 5].map((id) => watchItem({ id, label: `Watch ${id}` })), pageSize: 2 });
  await page.click("Manage watches");
  expect(page.document.querySelectorAll(".watch-row")).toHaveLength(5);
});

test("a citation follow opens a filled-in form and saves nothing by itself", async () => {
  const page = await inbox({ follow: { doi: "10.1000/example", at: Date.now() } });
  expect(page.document.getElementById("watch-panel")!.hidden).toBe(false);
  expect(page.document.querySelector<HTMLInputElement>('.watch-form [name="seed"]')!.value).toBe("10.1000/example");
  expect(page.document.querySelector<HTMLSelectElement>('.watch-form [name="seed-kind"]')!.value).toBe("cites");
  expect(page.session).toEqual({});
  expect(page.commands()).toEqual([]);
  // A second request must not replace the form that is open.
  await page.follow("10.1000/other");
  expect(page.document.querySelector<HTMLInputElement>('.watch-form [name="seed"]')!.value).toBe("10.1000/example");
  await page.submit();
  expect(page.commands()).toEqual([{ op: "create", create: { mode: "alert", cites: "10.1000/example", cadence_hours: 24, per_run_cap: 10 } }]);
});

test("an old or malformed citation note is dropped", async () => {
  for (const follow of [{ doi: "10.1000/example", at: Date.now() - 120_000 }, { doi: "javascript:alert(1)", at: Date.now() }]) {
    const page = await inbox({ follow });
    expect(page.document.querySelector(".watch-form")).toBeNull();
    expect(page.session).toEqual({});
  }
});

test("cadence reads as days when it is whole days", () => {
  expect([1, 6, 24, 36, 168].map(cadenceText)).toEqual(["every hour", "every 6 hours", "every day", "every 36 hours", "every 7 days"]);
});
