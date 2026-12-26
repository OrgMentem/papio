// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";

import { Window } from "happy-dom";

import { mountCouldNotGet } from "../src/could-not-get";

const ITEM = {
  job_id: "job_missing_01",
  title: "<img src=x> A Paper",
  identifier: "doi:10.1000/missing",
  settled_at: "2026-12-01T00:00:00Z",
  guidance: "No source has this paper.",
  next_steps: [
    { kind: "supply_pdf", text: "Give papio the PDF.", command: "papio jobs supply-pdf job_missing_01 <path-to-pdf>" },
    { kind: "document_delivery", text: "Retry the job.", command: "papio jobs retry job_missing_01" },
  ],
};

interface Page {
  document: Document;
  refresh: () => Promise<void>;
  requests: Array<{ type: string; request: Record<string, unknown> }>;
  pick: (file: File) => Promise<void>;
}

function page(reply: (type: string) => unknown): Page {
  const window = new Window();
  window.document.write(readFileSync(new URL("../src/history.html", import.meta.url), "utf8"));
  const requests: Page["requests"] = [];
  Object.assign(globalThis, {
    document: window.document,
    chrome: {
      runtime: {
        sendMessage: async (message: Page["requests"][number]) => {
          requests.push(message);
          return reply(message.type);
        },
      },
    },
  });
  const document = window.document as unknown as Document;
  return {
    document,
    refresh: mountCouldNotGet(),
    requests,
    pick: async (file) => {
      const input = document.getElementById("could-not-get-file") as HTMLInputElement;
      document.querySelector<HTMLButtonElement>("#could-not-get-list button")?.click();
      Object.defineProperty(input, "files", { value: [file], configurable: true });
      input.dispatchEvent(new window.Event("change") as unknown as Event);
      await Bun.sleep(5);
    },
  };
}

const pdf = (): File => new File(["%PDF-1.7\nbody"], "paper.pdf");
const status = (p: Page): string => p.document.getElementById("could-not-get-status")?.textContent ?? "";

test("each paper shows why it is missing and what can still recover it", async () => {
  const p = page(() => ({ ok: true, items: [ITEM], total: 30 }));
  await p.refresh();
  const panel = p.document.getElementById("could-not-get")!;
  expect(panel.hidden).toBe(false);
  expect(panel.querySelector(".could-not-get-title")?.textContent).toBe(ITEM.title);
  expect(panel.querySelector("img")).toBeNull();
  expect(panel.textContent).toContain("doi:10.1000/missing · since 2026-12-01");
  expect(panel.textContent).toContain("No source has this paper.");
  expect(panel.querySelector("code")?.textContent).toBe("papio jobs retry job_missing_01");
  // The picker replaces the supply-pdf command here.
  expect(panel.textContent).not.toContain("supply-pdf");
  expect(p.document.getElementById("could-not-get-more")?.textContent).toContain("newest 1 of 30");
});

test("Show more adds the next page of older papers", async () => {
  const many = Array.from({ length: 30 }, (_, i) => ({ ...ITEM, job_id: `job_missing_${i}` }));
  const p = page(() => ({ ok: true, items: [], total: 0 }));
  Object.assign((globalThis as unknown as { chrome: { runtime: object } }).chrome.runtime, {
    sendMessage: async (message: { request: { offset?: number } }) => {
      const offset = message.request.offset ?? 0;
      return { ok: true, items: many.slice(offset, offset + 25), total: many.length };
    },
  });
  await p.refresh();
  expect(p.document.querySelectorAll(".could-not-get-row")).toHaveLength(25);
  const button = p.document.getElementById("could-not-get-show-more") as HTMLButtonElement;
  button.click();
  await Bun.sleep(5);
  expect(p.document.querySelectorAll(".could-not-get-row")).toHaveLength(30);
  expect(button.hidden).toBe(true);
});

test("the list stays hidden when nothing is missing or the daemon has no list", async () => {
  for (const reply of [{ ok: true, items: [], total: 0 }, { ok: false, error: { code: "feature_unavailable", message: "old" } }]) {
    const p = page(() => reply);
    await p.refresh();
    expect(p.document.getElementById("could-not-get")?.hidden).toBe(true);
  }
});

test("a picked PDF goes to the same job and leaves the list once papio has it", async () => {
  let items = [ITEM];
  const p = page((type) => {
    if (type === "papio.unavailable.list") return { ok: true, items, total: items.length };
    items = [];
    return { ok: true, outcome: "accepted" };
  });
  await p.refresh();
  await p.pick(pdf());
  const supply = p.requests.find((request) => request.type === "papio.unavailable.supply");
  expect(supply?.request["job_id"]).toBe(ITEM.job_id);
  expect(String(supply?.request["url"])).toStartWith("blob:");
  expect(status(p)).toContain("papio has this paper now");
  expect(p.document.querySelectorAll(".could-not-get-row")).toHaveLength(0);
  expect(p.document.getElementById("could-not-get")?.hidden).toBe(false);
});

test("a file papio does not take says why, and the paper stays", async () => {
  for (const [reply, text] of [
    [{ ok: true, outcome: "rejected" }, "Choose a different file"],
    [{ ok: true, outcome: "refused", detail: "this paper is already ready" }, "already ready"],
    [{ ok: false, error: { code: "timeout", message: "The daemon did not respond in time" } }, "did not respond in time"],
  ] as const) {
    const p = page((type) => (type === "papio.unavailable.list" ? { ok: true, items: [ITEM], total: 1 } : reply));
    await p.refresh();
    await p.pick(pdf());
    expect(status(p)).toContain(text);
    const button = p.document.querySelector<HTMLButtonElement>("#could-not-get-list button");
    expect(button?.disabled).toBe(false);
  }
});

test("a file that is not a PDF never leaves the page", async () => {
  const p = page(() => ({ ok: true, items: [ITEM], total: 1 }));
  await p.refresh();
  await p.pick(new File(["<html>"], "paper.pdf"));
  expect(status(p)).toContain("not a PDF");
  expect(p.requests.some((request) => request.type === "papio.unavailable.supply")).toBe(false);
});
