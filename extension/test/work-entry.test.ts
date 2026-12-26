// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";

import { Window } from "happy-dom";

import {
  renderWorkEntry,
  watchWorkReceipts,
  wireOmnibox,
  wireWorkEntry,
  workAcquireCopy,
  WORK_RECEIPT_KEY,
  type WorkAcquireReply,
  type WorkReceipt,
} from "../src/work-entry";

const REFUSED: WorkAcquireReply = { ok: false, error: { code: "work_acquire", message: "papio cannot tell" } };
const QUEUED: WorkAcquireReply = { ok: true, job_id: "job_work_0001", outcome: "submitted", work: "arxiv:2301.08745" };

function page(name: "popup" | "inbox"): Document {
  const window = new Window();
  window.document.write(readFileSync(new URL(`../src/${name}.html`, import.meta.url), "utf8"));
  return window.document as unknown as Document;
}

const field = (doc: Document) => doc.getElementById("work-entry-input") as HTMLInputElement;
const result = (doc: Document) => doc.getElementById("work-entry-result") as HTMLElement;
const form = (doc: Document) => doc.getElementById("work-entry") as HTMLFormElement;
const submit = (doc: Document) =>
  form(doc).dispatchEvent(new doc.defaultView!.Event("submit", { cancelable: true }));
const settle = async () => { for (let i = 0; i < 8; i += 1) await Promise.resolve(); };

for (const name of ["popup", "inbox"] as const) {
  test(`the ${name} box appears only for a daemon that advertised the feature`, () => {
    const doc = page(name);
    expect(form(doc).hidden).toBe(true);
    renderWorkEntry(doc, undefined);
    expect(form(doc).hidden).toBe(true);
    renderWorkEntry(doc, ["page_acquire", "work_acquire_v1"]);
    expect(form(doc).hidden).toBe(false);
    renderWorkEntry(doc, ["page_acquire"]);
    expect(form(doc).hidden).toBe(true);
  });

  test(`the ${name} box sends the text as typed and names what papio understood`, async () => {
    const doc = page(name);
    const sent: string[] = [];
    let answer: (reply: WorkAcquireReply) => void = () => undefined;
    wireWorkEntry(doc, (input) => {
      sent.push(input);
      return new Promise((resolve) => { answer = resolve; });
    });
    submit(doc);
    expect(sent).toEqual([]);

    field(doc).value = " arXiv:2301.08745 ";
    submit(doc);
    submit(doc); // a second Enter while the first is in flight
    expect(sent).toEqual(["arXiv:2301.08745"]);
    answer(QUEUED);
    await settle();
    expect(result(doc).textContent).toBe("papio is getting arXiv 2301.08745");
    expect(result(doc).hidden).toBe(false);
    expect(field(doc).value).toBe("");

    field(doc).value = "1234567890";
    submit(doc);
    answer(REFUSED);
    await settle();
    expect(result(doc).textContent).toBe("papio cannot tell");
    expect(result(doc).dataset["tone"]).toBe("error");
    expect(field(doc).value).toBe("1234567890");
  });
}

test("the popup speaks the result through its one announcer", async () => {
  const doc = page("popup");
  wireWorkEntry(doc, async () => QUEUED);
  field(doc).value = "2301.08745";
  submit(doc);
  await settle();
  expect(doc.getElementById("popup-operation-status")?.textContent).toBe("papio is getting arXiv 2301.08745");
  expect(result(doc).hasAttribute("role")).toBe(false);
});

test("result copy separates a new, a queued and a held paper", () => {
  const reply = (outcome: "submitted" | "already_queued" | "already_validated", work?: string): WorkAcquireReply =>
    ({ ok: true, job_id: "job_work_0001", outcome, ...(work ? { work } : {}) });
  expect(workAcquireCopy(reply("already_queued", "pmid:15676839")).text).toBe("papio is already getting PMID 15676839");
  expect(workAcquireCopy(reply("already_validated", "doi:10.1000/a:b")).text).toBe("papio already has DOI 10.1000/a:b");
  expect(workAcquireCopy(reply("submitted")).text).toBe("papio is getting this paper");
});

function omnibox(reply: WorkAcquireReply) {
  const steps: string[] = [];
  const receipts: WorkReceipt[] = [];
  let entered: (text: string) => void = () => undefined;
  wireOmnibox(
    {
      setDefaultSuggestion: ({ description }) => { expect(description).not.toMatch(/[<>&]/u); },
      onInputEntered: { addListener: (listener) => { entered = listener; } },
    },
    {
      acquire: async (input) => { steps.push(`acquire ${input}`); return reply; },
      remember: async (receipt) => { steps.push("remember"); receipts.push(receipt); },
      openInbox: async () => { steps.push("inbox"); },
      now: () => 1000,
    },
  );
  return { steps, receipts, enter: async (text: string) => { entered(text); await settle(); } };
}

test("the address-bar keyword submits, then opens the inbox with the result", async () => {
  const bar = omnibox(QUEUED);
  await bar.enter(" 10.1371/journal.pone.0187342 ");
  expect(bar.steps).toEqual(["acquire 10.1371/journal.pone.0187342", "remember", "inbox"]);
  expect(bar.receipts).toEqual([{ at: 1000, input: "10.1371/journal.pone.0187342", reply: QUEUED }]);
});

test("a bare keyword only opens the inbox", async () => {
  const bar = omnibox(QUEUED);
  await bar.enter("  ");
  expect(bar.steps).toEqual(["inbox"]);
});

function sessionStorage(initial?: WorkReceipt) {
  let held: unknown = initial;
  let changed: (changes: Record<string, { newValue?: unknown }>, area: string) => void = () => undefined;
  return {
    held: () => held,
    push: (receipt: WorkReceipt) => { held = receipt; changed({ [WORK_RECEIPT_KEY]: { newValue: receipt } }, "session"); },
    session: {
      get: async () => (held === undefined ? {} : { [WORK_RECEIPT_KEY]: held }),
      remove: async () => { held = undefined; },
    },
    onChanged: { addListener: (listener: typeof changed) => { changed = listener; } },
  };
}

test("an opening inbox shows the address-bar result once", async () => {
  const doc = page("inbox");
  const storage = sessionStorage({ at: 1000, input: "15676839", reply: QUEUED });
  watchWorkReceipts(doc, storage, () => 2000);
  await settle();
  expect(result(doc).textContent).toBe("papio is getting arXiv 2301.08745");
  expect(storage.held()).toBeUndefined();
});

test("an open inbox shows a refusal, even from a daemon without the feature", async () => {
  const doc = page("inbox");
  const storage = sessionStorage();
  watchWorkReceipts(doc, storage, () => 2000);
  await settle();
  storage.push({ at: 1000, input: "1234567890", reply: REFUSED });
  renderWorkEntry(doc, []); // the refresh that follows focus
  // The refusal is readable without offering a box that cannot work.
  expect(form(doc).hidden).toBe(true);
  expect(result(doc).hidden).toBe(false);
  expect(result(doc).textContent).toBe("papio cannot tell");
  expect(field(doc).value).toBe("1234567890");
});

test("a stale address-bar result is dropped", async () => {
  const doc = page("inbox");
  const storage = sessionStorage({ at: 1000, input: "15676839", reply: QUEUED });
  watchWorkReceipts(doc, storage, () => 1000 + 6 * 60_000);
  await settle();
  expect(result(doc).hidden).toBe(true);
  expect(storage.held()).toBeUndefined();
});

test("a kept failure is shown however old, and clears its tab's badge", async () => {
  const doc = page("popup");
  const storage = sessionStorage({ at: 1000, input: "doi:10.1000/example", reply: REFUSED, tabId: 7 });
  const seen: number[] = [];
  watchWorkReceipts(doc, storage, () => 1000 + 60 * 60_000, (tabId) => seen.push(tabId));
  await settle();
  expect(result(doc).textContent).toBe("papio cannot tell");
  expect(seen).toEqual([7]);
});

test("the manifest declares the keyword without a new permission", () => {
  const manifest = JSON.parse(readFileSync(new URL("../manifest.json", import.meta.url), "utf8"));
  expect(manifest.omnibox).toEqual({ keyword: "papio" });
  expect(manifest.permissions).not.toContain("omnibox");
});
