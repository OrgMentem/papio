// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { adapters } from "../src/adapters/types";
import { executePlannedPageEffect } from "../src/background";
import { planExecution, type ExpectedWork, type PlanResult } from "../src/plan";
import { captureOrigin, fixturePath, parseHTML } from "./harness";

const cases = [
  {
    id: "springer", doi: "10.1007/978-3-319-57379-3_20",
    pdf: "/content/pdf/10.1007/978-3-319-57379-3_20.pdf",
    sibling: "/content/pdf/10.1007/978-3-319-57379-3_21.pdf",
    book: "/content/pdf/10.1007/978-3-319-57379-3.pdf",
    cover: "/book/10.1007/978-3-319-57379-3",
  },
  {
    id: "cambridge", doi: "10.1017/cbo9780306406157.004",
    pdf: "/core/services/aop-cambridge-core/content/view/CF1409A2E72C6F98850A93B92811BE13/9780306406157c3_p34-51_CBO.pdf/streams-and-flood-plains.pdf",
    sibling: "/core/services/aop-cambridge-core/content/view/727DE735EB4762602FBE81033365C90B/9780306406157c4_p52-59_CBO.pdf/ponds.pdf",
    book: "/core/services/aop-cambridge-core/content/view/CF1409A2E72C6F98850A93B92811BE13/9780306406157.pdf/fresh-water.pdf",
    cover: "/core/books/fresh-water/CF1409A2E72C6F98850A93B92811BE13",
  },
  {
    id: "taylorfrancis", doi: "10.4324/9780306406157-5",
    pdf: "/pdf/chapters/edit/10.4324/9780306406157-5/streams-flood-plains",
    sibling: "/pdf/chapters/edit/10.4324/9780306406157-6/ponds",
    book: "/pdf/books/edit/10.4324/9780306406157/fresh-water",
    cover: "/books/edit/10.4324/9780306406157/fresh-water",
  },
  {
    id: "oup", doi: "10.1093/oxfordhb/9780306406157.013.5",
    pdf: "/edited-volume/12345/chapter/987654321/chapter-ag-pdf/12345678/TOKEN.ag.pdf",
    sibling: "/edited-volume/12345/chapter/987654322/chapter-ag-pdf/12345678/TOKEN.ag.pdf",
    book: "/edited-volume/12345/book-pdf/12345678/TOKEN.pdf",
    cover: "/edited-volume/12345",
  },
];

function fixture(id: string, scenario = "chapter", path?: string): Document {
  const html = readFileSync(fixturePath(id, scenario), "utf8");
  const origin = captureOrigin(html)!;
  return parseHTML(html, path === undefined ? origin : new URL(path, origin).href);
}

function noDownload(result: PlanResult): void {
  if ("assisted" in result) return;
  expect(result.required_consequence).toBe("none");
  expect(result.url).toBeNull();
}

for (const { id, doi, pdf, sibling, book, cover } of cases) {
  const spec = adapters.find(item => item.id === id)!;
  const expected: ExpectedWork = id === "oup" ? { doi, title: "Example chapter on brainwave recordings" } : { doi };
  const plan = (doc: Document) => planExecution(doc, spec, expected, { access_mode: "delegated" });

  test(`${id}: the chapter reaches the browser effect, which refuses a late sibling substitution`, async () => {
    const doc = fixture(id);
    const result = plan(doc);
    if ("assisted" in result) throw new Error(result.assisted);
    expect(result.decisive_rule).toBe("rule:chapter matched");
    expect(result.required_consequence).toBe("download");
    const expectedURL = new URL(pdf, doc.location.href).href;
    expect(result.url).toBe(expectedURL);
    const before = { document: globalThis.document, location: globalThis.location };
    Object.assign(globalThis, { document: doc, location: doc.location });
    try {
      expect(await executePlannedPageEffect(result, spec.download!)).toEqual({ ok: true, url: expectedURL });
      doc.querySelector(result.target_ref!.selector)!.setAttribute("href", sibling);
      expect(await executePlannedPageEffect(result, spec.download!)).toMatchObject({ ok: false });
    } finally {
      Object.assign(globalThis, before);
    }
  });

  test(`${id}: no chapter download from a book, a sibling, a preview or metadata alone`, () => {
    const doc = fixture(id);
    const link = doc.querySelector(spec.download!.selector)!;
    const label = link.textContent;
    for (const href of [sibling, book, `https://elsewhere.example${pdf}`, pdf + "?preview=true"]) {
      link.setAttribute("href", href);
      noDownload(plan(doc));
    }
    link.setAttribute("href", pdf);
    link.setAttribute("aria-disabled", "true");
    noDownload(plan(doc));
    link.removeAttribute("aria-disabled");
    for (const text of ["Preview chapter PDF", "Download chapter PDF (loan)", "Download full book PDF"]) {
      link.textContent = text;
      noDownload(plan(doc));
    }
    link.textContent = label;
    link.after(link.cloneNode(true));
    noDownload(plan(doc));
    doc.querySelectorAll("a").forEach(a => a.remove());
    expect(plan(doc)).toHaveProperty("assisted");
    // A book page can contain the chapter link in its contents. Never send
    // an unknown verdict through the generic citation_pdf_url fallback.
    expect(plan(fixture(id, "chapter", cover))).toHaveProperty("assisted");
  });

  test(`${id}: a conflicting page DOI wins over even the exact title`, () => {
    const doc = fixture(id);
    let meta = doc.querySelector("meta[name=citation_doi]");
    if (!meta) {
      meta = doc.createElement("meta");
      meta.setAttribute("name", "citation_doi");
      doc.head.append(meta);
    }
    meta.setAttribute("content", "10.9999/unrelated");
    const result = plan(doc);
    expect(result.verdict.kind).toBe("wrong_work");
    noDownload(result);
  });
}

test("the Taylor & Francis eBooks preview is not an entitled monograph chapter", () => {
  const doc = fixture("taylorfrancis", "drift");
  const spec = adapters.find(item => item.id === "taylorfrancis")!;
  const plan = () => planExecution(doc, spec, { doi: "10.1201/b12345-5" }, {});
  expect(plan()).toHaveProperty("assisted");
  doc.querySelector("a")!.textContent = "Download chapter PDF";
  expect(plan()).toMatchObject({ url: "https://www.taylorfrancis.com/pdf/chapters/mono/10.1201/b12345-5/streams-flood-plains" });
});
