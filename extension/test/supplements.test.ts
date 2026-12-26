// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
import { readFileSync } from "node:fs";

import { expect, test } from "bun:test";

import { adapters } from "../src/adapters/types";
import type { SupplementCompletePayload, SupplementRequestPayload } from "../src/protocol";
import { collectSupplementLinks, SupplementCapture, type SupplementDeps } from "../src/supplements";
import { fixturePath, loadFixture, parseHTML } from "./harness";

const spec = (id: string) => adapters.find((adapter) => adapter.id === id)!;

const PAGES = {
  acs: {
    url: "https://pubs.acs.org/examplej/article/1/1/1/1000001/Synthetic-Example",
    doi: "10.1021/synthetic.0c00001",
    links: [
      "https://pubs.acs.org/examplej/article-supplement/1000001/pdf/sy0c00001_si_001/",
      "https://pubs.acs.org/examplej/article-supplement/1000001/pdf/sy0c00001_si_002/",
    ],
  },
  science: {
    url: "https://www.science.org/doi/10.1126/science.synthetic1",
    doi: "10.1126/science.synthetic1",
    links: [
      "https://www.science.org/doi/suppl/10.1126/science.synthetic1/suppl_file/science.synthetic1_sm.pdf",
      "https://www.science.org/doi/suppl/10.1126%2Fscience.synthetic1/suppl_file/science.synthetic1_checklist.pdf?download=true",
    ],
  },
};

for (const [id, page] of Object.entries(PAGES)) {
  test(`${id}: only this work's same-origin supplement PDFs are collected`, () => {
    // At its real address, so its absolute links test the origin rule.
    const doc = parseHTML(readFileSync(fixturePath(id, "supplements"), "utf8"), page.url);
    expect(collectSupplementLinks(doc, spec(id), page.doi.toUpperCase(), 50)).toEqual(page.links);
    expect(collectSupplementLinks(doc, spec(id), page.doi, 1)).toEqual(page.links.slice(0, 1));
    expect(collectSupplementLinks(doc, spec(id), "10.1000/another", 50)).toEqual([]);
  });

  test(`${id}: the captured article page yields supplements and never the paper`, () => {
    const doc = loadFixture(id, "success")!;
    const { selector, attribute } = spec(id).workEvidence!;
    const doi = doc.querySelector(selector)!.getAttribute(attribute!)!;
    const links = collectSupplementLinks(doc, spec(id), doi, 50);
    expect(links.length).toBeGreaterThan(0);
    for (const link of links) {
      expect(new URL(link).origin).toBe(new URL(doc.URL).origin);
      expect(link).toMatch(id === "acs" ? /\/article-supplement\/\d+\/pdf\// : /\/suppl_file\//);
    }
  });
}

test("an adapter without a rule, or without DOI evidence, collects nothing", () => {
  const doc = loadFixture("acs", "supplements")!;
  const { supplement, workEvidence } = spec("acs");
  expect(collectSupplementLinks(doc, { workEvidence: workEvidence! }, PAGES.acs.doi, 50)).toEqual([]);
  expect(collectSupplementLinks(doc, { supplement: supplement! }, PAGES.acs.doi, 50)).toEqual([]);
});

test("a page without its DOI, or served over http, collects nothing", () => {
  const html = `<a class="supplementary-material-link" href="/x/article-supplement/1/pdf/s1/">S1</a>`;
  const meta = `<meta name="citation_doi" content="10.1021/x">`;
  expect(collectSupplementLinks(parseHTML(html, "https://pubs.acs.org/x"), spec("acs"), "", 50)).toEqual([]);
  expect(collectSupplementLinks(parseHTML(meta + html, "http://pubs.acs.org/x"), spec("acs"), "10.1021/x", 50)).toEqual([]);
  expect(collectSupplementLinks(parseHTML(meta + html, "https://pubs.acs.org/x"), spec("acs"), "10.1021/x", 50)).toHaveLength(1);
});

async function settle(): Promise<void> {
  for (let i = 0; i < 50; i++) await Promise.resolve();
}

function capture(links: string[] = ["https://pubs.acs.org/s1", "https://pubs.acs.org/s2"]) {
  const timers: { fn: () => void; ms: number }[] = [];
  const items = new Map<number, Awaited<ReturnType<SupplementDeps["downloads"]["search"]>>[number]>();
  const started: string[] = [];
  const removed: number[] = [];
  const sent: [string, SupplementRequestPayload | SupplementCompletePayload][] = [];
  const state = { enabled: true, read: async () => [{ result: links as unknown }], refuse: false };
  const deps: SupplementDeps = {
    tabs: { get: async () => ({ url: "https://pubs.acs.org/x" }) },
    scripting: { executeScript: () => state.read() },
    downloads: {
      search: async ({ id }) => (items.has(id) ? [items.get(id)!] : []),
      download: async ({ url }) => {
        started.push(url);
        if (state.refuse) throw new Error("refused");
        return started.length;
      },
      removeFile: async (id) => void removed.push(id),
      erase: async ({ id }) => [id],
    },
    setTimeout: (fn, ms) => void timers.push({ fn, ms }),
  };
  const run = new SupplementCapture(deps, {
    enabled: () => state.enabled,
    adapterFor: () => spec("acs"),
    send: (type, payload) => {
      sent.push([type, payload]);
      return true;
    },
  });
  const finish = async (id: number, over: object = {}, current = "complete") => {
    items.set(id, { id, state: current, mime: "application/pdf", fileSize: 10, filename: `C:\\d\\supplement-0${id}.pdf`, ...over });
    run.onChanged({ id, state: { current } });
    await settle();
  };
  const granted = { outcome: "granted", max_count: 10, max_bytes: 100 } as const;
  const begin = async (grant: Parameters<SupplementCapture["onGrant"]>[1] = granted) => {
    run.collect("job_1", 7, "10.1021/x");
    await run.mainAcknowledged("job_1");
    void run.onGrant("job_1", grant);
    await settle();
  };
  return { run, state, timers, items, started, removed, sent, finish, begin, granted };
}

test("a wrong type, an oversized file and an interrupted one fail alone", async () => {
  const c = capture(["https://pubs.acs.org/a", "https://pubs.acs.org/b", "https://pubs.acs.org/c", "https://pubs.acs.org/d"]);
  await c.begin();
  await c.finish(1, { mime: "text/html" });
  await c.finish(2, { fileSize: 101 });
  await c.finish(3, {}, "interrupted");
  await c.finish(4);
  expect(c.removed).toEqual([1, 2, 3]);
  expect(c.sent.slice(1).map(([, payload]) => payload)).toEqual([
    { status: "failed", final: false },
    { status: "failed", final: false },
    { status: "failed", final: false },
    { status: "saved", download_id: 4, filename: "supplement-04.pdf", size_bytes: 10, final: true },
  ]);
});

test("the grant's count and byte limits end the capture", async () => {
  const byCount = capture();
  await byCount.begin({ outcome: "granted", max_count: 1, max_bytes: 100 });
  await byCount.finish(1);
  expect(byCount.started).toHaveLength(1);
  expect(byCount.sent.at(-1)![1]).toMatchObject({ status: "saved", final: true });
  const byBytes = capture();
  await byBytes.begin();
  await byBytes.finish(1, { fileSize: 100 });
  expect(byBytes.started).toHaveLength(1);
  expect(byBytes.sent.at(-1)![1]).toMatchObject({ status: "saved", final: true });
});

test("a download that never ends stops the capture and stays claimed", async () => {
  const c = capture();
  await c.begin();
  c.timers.find((timer) => timer.ms === 180_000)!.fn();
  await settle();
  expect(c.sent.at(-1)![1]).toEqual({ status: "failed", final: true });
  expect(c.started).toHaveLength(1);
  // Its late completion must still never be read as a paper.
  expect(c.run.onChanged({ id: 1, state: { current: "complete" } })).toBe(true);
  expect(c.run.onChanged({ id: 2, state: { current: "complete" } })).toBe(false);
});

test("a refused start is reported and the next file still runs", async () => {
  const c = capture();
  c.state.refuse = true;
  await c.begin();
  expect(c.sent.slice(1).map(([, payload]) => payload)).toEqual([
    { status: "failed", final: false },
    { status: "failed", final: true },
  ]);
});

test("a download that ended before its id was known is not waited for", async () => {
  const c = capture(["https://pubs.acs.org/s1"]);
  c.items.set(1, { id: 1, state: "complete", mime: "application/pdf", fileSize: 10, filename: "/d/supplement-01.pdf" });
  await c.begin();
  expect(c.sent.at(-1)![1]).toMatchObject({ status: "saved", final: true });
});

test("a pending paper is asked about again, a bounded number of times", async () => {
  const c = capture();
  const pending = { outcome: "main_pending", max_count: 0, max_bytes: 0 } as const;
  await c.begin(pending);
  for (const ms of [5_000, 15_000, 30_000]) {
    c.timers.find((timer) => timer.ms === ms)!.fn();
    await c.run.onGrant("job_1", pending);
  }
  expect(c.sent.filter(([type]) => type === "supplement_request")).toHaveLength(4);
  await c.run.onGrant("job_1", c.granted);
  expect(c.started).toEqual([]);
});

test("a refusal, an unsolicited grant, no links, an unreadable page and a closed gate start nothing", async () => {
  const refused = capture();
  await refused.begin({ outcome: "refused", max_count: 0, max_bytes: 0 });
  const unsolicited = capture();
  await unsolicited.run.onGrant("job_1", unsolicited.granted);
  const empty = capture([]);
  await empty.begin();
  const unreadable = capture();
  unreadable.state.read = async () => { throw new Error("Cannot access contents of the page"); };
  await unreadable.begin();
  const off = capture();
  off.state.enabled = false;
  await off.begin();
  for (const c of [refused, unsolicited, empty, unreadable, off]) expect(c.started).toEqual([]);
  for (const c of [unsolicited, empty, unreadable, off]) expect(c.sent).toEqual([]);
});

test("a page that never answers holds the tab for two seconds at most", async () => {
  const c = capture();
  c.state.read = () => new Promise(() => {});
  c.run.collect("job_1", 7, "10.1021/x");
  let released = false;
  void c.run.mainAcknowledged("job_1").then(() => (released = true));
  await settle();
  expect(released).toBe(false);
  c.timers.find((timer) => timer.ms === 2_000)!.fn();
  await settle();
  expect(released).toBe(true);
  expect(c.sent).toEqual([]);
});
