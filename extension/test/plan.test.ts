import { expect, test, vi } from "bun:test";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { Window } from "happy-dom";

import { adapters, type AdapterSpec, type PageVerdict } from "../src/adapters/types";
import { planExecution, planGeneric, type ExpectedWork, type PlanResult } from "../src/plan";
import { captureOrigin, parseHTML, verdictOf } from "./harness";

test("the title check skips a hidden banner but never borrows a later heading", () => {
  const spec: AdapterSpec = {
    id: "banner", version: "1", hosts: ["publisher.example"],
    classify: [{ kind: "article", all: ["#pdf"] }],
  };
  const title = "Empathy and Altruistic Motivation";
  const kind = (body: string, head = ""): string => verdictOf(planExecution(
    parseHTML(`<html><head>${head}</head><body>${body}<a id="pdf"></a></body></html>`), spec, { title }, {},
  )).kind;
  const banner = '<h1 class="visually-hidden">Publisher Platform</h1>';
  const own = `<h1>${title}</h1>`;
  const other = "<h1>Unrelated Sediment Transport</h1>";
  expect(kind(banner + own)).toBe("article");
  expect(kind(banner + other)).toBe("wrong_work");
  expect(kind(banner + other + own)).toBe("wrong_work");
  expect(kind(other + own)).toBe("wrong_work");
  // With no visible heading, the hidden one is still the page's evidence.
  expect(kind(banner)).toBe("wrong_work");
  // A declared title keeps the first heading, so a later one adds nothing.
  expect(kind(banner + own, '<meta name="citation_title" content="Unrelated Sediment Transport">')).toBe("wrong_work");
});

function fixtureHTML(provider: string, scenario: string): string {
  return readFileSync(join(import.meta.dir, "..", "fixtures", provider, `${scenario}.html`), "utf8");
}

/** Every verdict kind `planExecution` may project. Exhaustive by type: adding a
 * `PageKind` fails typecheck here until this table names it. */
const PLANNED_VERDICT_KINDS: Record<PageVerdict["kind"], true> = {
  article: true,
  login: true,
  terms: true,
  no_entitlement: true,
  wrong_work_check: true,
  unknown: true,
  wrong_work: true,
};

/** Every evidence label `planExecution`'s classifier can emit for this spec and
 * this requested work. The decisive label is built as `"rule:" + rule.kind +
 * " matched"` (plan.ts:435-436), so its parameterized form is derived from the
 * rule kinds the spec under test declares rather than matched loosely; the
 * remaining labels are literal (plan.ts:456, 462, 471), and the two
 * title-token labels become reachable only once a requested title is present
 * (plan.ts:437-439). `PageVerdict.evidence` reaches the daemon and the
 * operator's screen, so it holds static labels only and never page text: exact
 * membership in this closed set is that rule. An entry carrying a title, DOI,
 * or body string cannot equal a label — not even in the `rule:… matched`
 * shape, whose middle must be a rule kind this adapter declares. */
function plannedEvidenceVocabulary(spec: AdapterSpec, expected: ExpectedWork): string[] {
  const labels = ["no rule matched"];
  for (const rule of spec.classify) labels.push("rule:" + rule.kind + " matched");
  if (expected.title !== undefined && expected.title.length > 0) {
    labels.push("title-token-check passed", "title-token-check failed");
  }
  return labels;
}

test("planExecution preserves passive verdicts and fails closed on unbound effects for every fixture", () => {
  const root = join(import.meta.dir, "..", "fixtures");
  let swept = 0;
  let checkedEvidenceEntries = 0;
  // The sweep requests no particular work, so the title-token labels stay
  // unreachable and out of every fixture's expected vocabulary.
  const expected: ExpectedWork = {};
  for (const providerEntry of readdirSync(root, { withFileTypes: true })) {
    if (!providerEntry.isDirectory()) continue;
    const spec = adapters.find((candidate) => candidate.id === providerEntry.name);
    if (spec === undefined) continue;
    for (const fixtureEntry of readdirSync(join(root, providerEntry.name))) {
      if (!fixtureEntry.endsWith(".html")) continue;
      const scenario = fixtureEntry.slice(0, -5);
      const html = fixtureHTML(providerEntry.name, scenario);
      const doc = parseHTML(html, captureOrigin(html) ?? "https://fixture.local/");
      const planned = planExecution(doc, { ...spec, settleTimeoutMs: 0 }, expected, {});
      const verdict = verdictOf(planned);
      swept++;
      // One classifier, so there is no second verdict to agree with. The
      // projected verdict must still name a declared kind and stay bound to the
      // adapter that produced it — `rule.kind` reaches here from spec data, so
      // the vocabulary check is a runtime check, not just a type-level one.
      expect(Object.keys(PLANNED_VERDICT_KINDS)).toContain(verdict.kind);
      expect(verdict.adapter_id).toBe(spec.id);
      expect(verdict.adapter_version).toBe(spec.version);
      // Evidence is a closed vocabulary: the only parameterized label names a
      // rule kind this spec declares, and every other label is a fixed string.
      // Arbitrary text and page-derived text alike therefore fail exact
      // membership, which is what keeps page content out of the verdict.
      const evidenceVocabulary = plannedEvidenceVocabulary(spec, expected);
      expect(verdict.evidence.length).toBeGreaterThan(0);
      for (const entry of verdict.evidence) {
        expect(evidenceVocabulary).toContain(entry);
        checkedEvidenceEntries++;
      }
      if ("assisted" in planned) {
        // A fixture without requested-work evidence may classify as an article
        // or terms page, but its unbound effect must stay assisted rather than
        // being repaired into a plan.
        if (verdict.kind === "unknown") {
          // Book pages without the chapter control must not fall through
          // to the generic extractor, even if they advertise a PDF.
          expect(spec.classify.some(rule => rule.kind === "chapter" &&
            rule.route.bookPaths.some(prefix => doc.location.pathname.startsWith(prefix)))).toBe(true);
          expect(planned.assisted).toBe("no chapter PDF control on this book route");
        } else {
          expect(["article", "terms"]).toContain(verdict.kind);
        }
        expect(planned.assisted.length).toBeGreaterThan(0);
        continue;
      }
      if (verdict.kind === "article" && spec.download !== undefined) {
        expect(planned.method).toBe(spec.download.method);
        expect(planned.target_ref).not.toBeNull();
        expect(planned.required_consequence).toBe("download");
      }
    }
  }
  // An empty fixture tree would satisfy every assertion above vacuously.
  expect(swept).toBeGreaterThan(0);
  // Every projected verdict emits at least one label, so checking fewer entries
  // than fixtures would mean the evidence loop ran vacuously somewhere.
  expect(checkedEvidenceEntries).toBeGreaterThanOrEqual(swept);
  // Explicit timeout: the sweep walks all 66 committed fixtures through the
  // real planner and checks every evidence entry, measured at ~5.3s. That is
  // just over bun's 5s default, so the default made this fail intermittently
  // on nothing but corpus growth. Raise this bound as the corpus grows; never
  // thin the sweep to fit a timeout.
}, 30_000);

test("planExecution refuses an ambiguous action target instead of choosing the first match", () => {
  const spec: AdapterSpec = {
    id: "ambiguous",
    version: "1.0.0",
    hosts: ["example.test"],
    classify: [{ kind: "article", all: ["a.pdf"] }],
    download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
  };
  const doc = parseHTML(
    '<html><body><a class="pdf" href="https://example.test/one.pdf">one</a>' +
      '<a class="pdf" href="https://example.test/two.pdf">two</a></body></html>',
    "https://example.test/article",
  );
  expect(planExecution(doc, spec, {}, {})).toEqual({
    assisted: "declared action target is not unique",
    verdict: expect.objectContaining({ kind: "article" }),
  });
});

const jamaHTML = fixtureHTML("jamanetwork", "institutional");
const jamaOrigin = captureOrigin(jamaHTML)!;
const jamaDOI = "10.1001/example.2026.1234";
const jamaSpec = adapters.find(spec => spec.id === "jamanetwork")!;

test("JAMA requires the exact requested DOI before it can click the institutional PDF", () => {
  const doc = parseHTML(jamaHTML, jamaOrigin);
  expect(planExecution(doc, jamaSpec, {}, {})).toHaveProperty("assisted");
  expect(planExecution(doc, jamaSpec, { doi: "10.1001/example.2026.12345" }, {})).toMatchObject({
    verdict: { kind: "wrong_work" }, required_consequence: "none", target_ref: null,
  });
  doc.head.append(doc.querySelector("meta[name='citation_doi']")!.cloneNode());
  expect(planExecution(doc, jamaSpec, { doi: jamaDOI }, {})).toMatchObject({
    assisted: "declared work evidence is ambiguous",
  });
});

for (const [reason, change] of [
  ["an abstract page", (s: string) => s.replace("/fullarticle/", "/abstract/")],
  ["a sibling article", (s: string) => s.replace("/1234567", "/12345678")],
  ["a sibling journal", (s: string) => s.replace("/example/", "/other/")],
  ["a different origin", (s: string) => s.replace("jamanetwork.com", "other.example")],
] as const) {
  test(`JAMA refuses an institutional PDF on ${reason}`, () => {
    const doc = parseHTML(jamaHTML, change(jamaOrigin));
    expect(planExecution(doc, jamaSpec, { doi: jamaDOI }, {})).toHaveProperty("assisted");
  });
}

for (const [reason, file] of [
  ["a sibling ID", "/journals/example/articlepdf/12345678/study.pdf"],
  ["a sibling journal", "/journals/other/articlepdf/1234567/study.pdf"],
  ["a viewer", "/journals/example/articlepdf/1234567/study.pdf/view"],
  ["an external host", "https://other.example/journals/example/articlepdf/1234567/study.pdf"],
  ["a different port", "https://jamanetwork.com:8443/journals/example/articlepdf/1234567/study.pdf"],
  ["an insecure URL", "http://jamanetwork.com/journals/example/articlepdf/1234567/study.pdf"],
  ["a URL with credentials", "https://name@jamanetwork.com/journals/example/articlepdf/1234567/study.pdf"],
] as const) {
  test(`JAMA refuses ${reason} even when the control and citation agree`, () => {
    const doc = parseHTML(jamaHTML, jamaOrigin);
    const link = doc.querySelector("a.article--full-text")!;
    link.setAttribute("href", file);
    link.setAttribute("data-article-url", file);
    doc.querySelector("meta[name='citation_pdf_url']")!.setAttribute("content", file);
    expect(planExecution(doc, jamaSpec, { doi: jamaDOI }, {})).toHaveProperty("assisted");
  });
}

test("planExecution matches textAny needles case-insensitively, as its readiness loop does", () => {
  const spec: AdapterSpec = {
    id: "text-case",
    version: "1",
    hosts: ["example.test"],
    classify: [
      { kind: "login", textAny: ["Sign In to Continue"] },
      { kind: "article", all: ["a.pdf"] },
    ],
    download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
  };
  const doc = parseHTML(
    '<html><body><p>Please SIGN IN TO CONTINUE.</p><a class="pdf" href="/paper.pdf">PDF</a></body></html>',
    "https://example.test/article",
  );
  expect(planExecution(doc, spec, {}, { access_mode: "delegated" }).verdict.kind).toBe("login");
});

test("planExecution treats a classify selector the DOM rejects as a non-match", () => {
  const spec: AdapterSpec = {
    id: "invalid-selector",
    version: "1",
    hosts: ["example.test"],
    classify: [
      // `all` needs every selector, so one the DOM rejects fails the rule.
      { kind: "no_entitlement", all: [".article", "a[href"] },
      // `any` needs one, so a rejected alternative is skipped, not fatal.
      { kind: "login", any: ["div[unterminated", ".login"] },
      { kind: "article", all: [".article"] },
    ],
  };
  const login = parseHTML(
    '<main class="article"></main><div class="login">Sign in</div>',
    "https://example.test/article",
  );
  expect(planExecution(login, spec, {}, {}).verdict.kind).toBe("login");
  const article = parseHTML('<main class="article"></main>', "https://example.test/article");
  expect(planExecution(article, spec, {}, {}).verdict.kind).toBe("article");
});

type LiveSettlement =
  | { state: "pending" }
  | { state: "resolved"; plan: PlanResult }
  | { state: "rejected"; error: unknown };

/** Start a live (document-less) plan against a happy-dom page under fake
 * timers, run its settle period, and report whether the promise settled. */
async function settleLivePlan(
  html: string,
  spec: AdapterSpec,
  expected: ExpectedWork,
  settleMs: number,
): Promise<LiveSettlement> {
  const win = new Window({ url: "https://example.test/article" });
  win.document.write(html);
  vi.useFakeTimers();
  const prior = {
    document: Reflect.get(globalThis, "document"),
    MutationObserver: Reflect.get(globalThis, "MutationObserver"),
  };
  Object.assign(globalThis, {
    document: win.document,
    MutationObserver: win.MutationObserver,
  });
  try {
    let settlement: LiveSettlement = { state: "pending" };
    void Promise.resolve(planExecution(null, spec, expected, { access_mode: "delegated" })).then(
      (plan) => {
        settlement = { state: "resolved", plan };
      },
      (error: unknown) => {
        settlement = { state: "rejected", error };
      },
    );
    vi.advanceTimersByTime(settleMs);
    for (let i = 0; i < 10; i += 1) await Promise.resolve();
    return settlement;
  } finally {
    Object.assign(globalThis, prior);
    vi.useRealTimers();
  }
}

test("planExecution live settling resolves when a deadline-deferred classify selector is invalid", async () => {
  // The readiness loop skips a deadline-deferred rule, so the deadline's own
  // classification is the first place its selector is evaluated.
  const settlement = await settleLivePlan(
    '<main class="article"></main>',
    {
      id: "settle-invalid-selector",
      version: "1",
      hosts: ["example.test"],
      settleTimeoutMs: 40,
      classify: [
        { kind: "login", all: ["section[deferred-unterminated"], deferUntilDeadline: true },
        { kind: "article", all: [".article"] },
      ],
    },
    {},
    60,
  );
  expect(settlement.state).toBe("resolved");
  if (settlement.state === "resolved") expect(settlement.plan.verdict.kind).toBe("article");
});

test("planExecution live settling rejects instead of hanging when the plan cannot be built", async () => {
  // The classifier never reads the requested work for a login rule, so this
  // throws only inside the deferred finish, after the settle flag is set.
  const unreadable: ExpectedWork = {
    get doi(): string {
      throw new Error("requested work unreadable");
    },
  };
  const settlement = await settleLivePlan(
    '<div class="login">Sign in</div>',
    {
      id: "settle-unbuildable",
      version: "1",
      hosts: ["example.test"],
      settleTimeoutMs: 40,
      classify: [{ kind: "login", all: [".login"] }],
    },
    unreadable,
    60,
  );
  expect(settlement.state).toBe("rejected");
  if (settlement.state === "rejected") expect(String(settlement.error)).toContain("requested work unreadable");
});

test("planExecution keeps href and meta URL extraction equivalent to live download semantics", () => {
  const hrefSpec: AdapterSpec = {
    id: "href",
    version: "1.0.0",
    hosts: ["example.test"],
    classify: [{ kind: "article", all: ["a.pdf"] }],
    download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
  };
  const hrefPage = parseHTML(
    '<html><body><a class="pdf" href="/download/paper.pdf?x=1">PDF</a></body></html>',
    "https://example.test/article",
  );
  const hrefPlan = planExecution(hrefPage, hrefSpec, {}, {});
  expect("assisted" in hrefPlan ? null : hrefPlan.url).toBe("https://example.test/download/paper.pdf?x=1");

  const metaSpec: AdapterSpec = {
    id: "meta",
    version: "1.0.0",
    hosts: ["example.test"],
    classify: [{ kind: "article", all: ["meta[name='citation_pdf_url']"] }],
    download: {
      selector: "meta[name='citation_pdf_url']",
      requireKind: "article",
      workTarget: { kind: "opaque" },
      method: "meta",
      metaName: "citation_pdf_url",
    },
  };
  const metaPage = parseHTML(
    '<html><head><meta name="citation_pdf_url" content="/download/paper.pdf"></head><body></body></html>',
    "https://example.test/article",
  );
  const metaPlan = planExecution(metaPage, metaSpec, {}, {});
  expect("assisted" in metaPlan ? null : metaPlan.url).toBe("https://example.test/download/paper.pdf");

  const selfPage = parseHTML(
    '<html><body><a class="pdf" href="?">same page</a></body></html>',
    "https://example.test/article",
  );
  expect(planExecution(selfPage, hrefSpec, {}, {})).toEqual({
    assisted: "declared action URL is not a distinct HTTPS URL",
    verdict: expect.objectContaining({ kind: "article" }),
  });
});

test("planGeneric requires exact origin authority for page-derived candidates", () => {
  const targets = [
    "https://cdn.publisher.example/download/right.pdf",
    "https://publisher.example/download/right.pdf",
    "https://other.example/download/right.pdf",
  ];
  for (const target of targets) {
    const doc = parseHTML(
      `<head><meta name="citation_doi" content="10.1000/right"><meta name="citation_pdf_url" content="${target}"></head>`,
      "https://www.publisher.example/article",
    );
    expect(planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" }).candidates).toEqual([]);
  }
});

test("planExecution rejects a selected target whose explicit DOI is another work", () => {
  const spec: AdapterSpec = {
    id: "bound-target",
    version: "1",
    hosts: ["example.test"],
    classify: [{ kind: "article", all: ["meta[name='citation_doi']", "a.pdf[data-doi]"] }],
    download: {
      selector: "a.pdf[data-doi]",
      requireKind: "article",
      method: "href",
      workTarget: { kind: "doi", attribute: "data-doi" },
    },
    workEvidence: { kind: "doi", selector: "meta[name='citation_doi']", attribute: "content" },
  };
  const wrong = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right"></head>' +
      '<body><a class="pdf" data-doi="10.1000/wrong" href="/pdf/wrong.pdf">PDF</a></body>',
    "https://example.test/article",
  );
  expect(planExecution(wrong, spec, { doi: "10.1000/right" }, { access_mode: "delegated" })).toEqual({
    assisted: "declared action target does not match the requested work",
    verdict: expect.objectContaining({ kind: "article" }),
  });
  const valid = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right"></head>' +
      '<body><a class="pdf" data-doi="10.1000/right" href="/pdf/right.pdf">PDF</a></body>',
    "https://example.test/article",
  );
  const planned = planExecution(valid, spec, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect("assisted" in planned ? null : planned.url).toBe("https://example.test/pdf/right.pdf");
});

test("Europe PMC plans a direct URL only when the route and citation PMCID agree", () => {
  const html = fixtureHTML("europepmc", "success");
  const spec = adapters.find((candidate) => candidate.id === "europepmc") as AdapterSpec;
  const articleURL = "https://europepmc.org/article/PMC/8053968";
  const doi = "10.1073/pnas.2019053118";

  const valid = planExecution(
    parseHTML(html, articleURL),
    spec,
    { doi },
    { access_mode: "delegated" },
  );
  expect("assisted" in valid).toBe(false);
  if ("assisted" in valid) throw new Error(valid.assisted);
  expect(valid.verdict.kind).toBe("article");
  expect(valid.method).toBe("url");
  expect(valid.url).toBe(
    "https://europepmc.org/api/getPdf?pmcid=PMC8053968",
  );

  expect(
    planExecution(
      parseHTML(html, articleURL),
      spec,
      { doi: "10.1093/nar/gkab1061" },
      { access_mode: "delegated" },
    ),
  ).toMatchObject({
    verdict: { kind: "wrong_work" }, required_consequence: "none",
  });

  const absent = parseHTML(html, articleURL);
  absent.querySelector("meta[name='citation_pmcid']")?.remove();
  const absentPlan = planExecution(
    absent,
    spec,
    { doi },
    { access_mode: "delegated" },
  );
  expect("assisted" in absentPlan).toBe(false);
  if ("assisted" in absentPlan) throw new Error(absentPlan.assisted);
  expect(absentPlan.verdict.kind).toBe("unknown");
  expect(absentPlan.required_consequence).toBe("none");

  const noAffordance = parseHTML(html, articleURL);
  noAffordance.querySelector("#open_pdf")?.remove();
  const noAffordancePlan = planExecution(
    noAffordance,
    spec,
    { doi },
    { access_mode: "delegated" },
  );
  expect("assisted" in noAffordancePlan).toBe(false);
  if ("assisted" in noAffordancePlan)
    throw new Error(noAffordancePlan.assisted);
  expect(noAffordancePlan.verdict.kind).toBe("unknown");
  expect(noAffordancePlan.required_consequence).toBe("none");

  const duplicate = parseHTML(html, articleURL);
  duplicate.head.append(
    duplicate
      .querySelector("meta[name='citation_pmcid']")!
      .cloneNode(true),
  );
  expect(
    planExecution(
      duplicate,
      spec,
      { doi },
      { access_mode: "delegated" },
    ),
  ).toEqual({
    assisted: expect.any(String),
    verdict: expect.objectContaining({ kind: "article" }),
  });

  const mismatched = parseHTML(html, articleURL);
  mismatched
    .querySelector("meta[name='citation_pmcid']")
    ?.setAttribute("content", "PMC9999999");
  expect(
    planExecution(
      mismatched,
      spec,
      { doi },
      { access_mode: "delegated" },
    ),
  ).toEqual({
    assisted: expect.any(String),
    verdict: expect.objectContaining({ kind: "article" }),
  });

  for (const unrelatedRoute of [
    "https://europepmc.org/article/PMC/9999999",
    "https://europepmc.org/article/MED/33827920",
    "https://europepmc.org/articles/PMC8053968?pdf=render",
    "https://europepmc.org/article/PMC/8053968/supplementary",
  ]) {
    const refused = planExecution(
      parseHTML(html, unrelatedRoute),
      spec,
      { doi },
      { access_mode: "delegated" },
    );
    expect("assisted" in refused).toBe(true);
  }
});

test("planGeneric records E0 evidence but emits no E1 candidate for assisted access", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="doi:10.1000/ABC"></head><body></body>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/abc" }, { access_mode: "assisted" });
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:citation-doi=exact");
});

test("planGeneric requires an exact normalized DOI before emitting candidates", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right"></head><body><article><a href="/pdf/right.pdf">PDF</a></article></body>',
    "https://publisher.example/article",
  );
  expect(planGeneric(doc, { doi: "10.1000/wrong" }, { access_mode: "delegated" }).candidates).toEqual([]);
});

test("planGeneric distinguishes repeated DOI metadata from conflicting works", () => {
  const doc = parseHTML(
    '<meta name="citation_doi" content="10.1000/right">' +
      '<meta name="citation_doi" content="doi:10.1000/RIGHT">' +
      '<meta name="citation_pdf_url" content="/download/document.pdf">',
    "https://publisher.example/article",
  );
  const plan = () => planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(plan().candidates[0]?.url).toBe("https://publisher.example/download/document.pdf");
  doc.querySelectorAll("meta")[1]!.setAttribute("content", "10.1000/other");
  const conflict = plan();
  expect(conflict.candidates).toEqual([]);
  expect(conflict.evidence).toContain("e0:citation-doi=mismatch");
});

test("planGeneric skips the download page itself when choosing the article file", () => {
  const doc = parseHTML(
    '<meta name="citation_doi" content="10.1000/right">' +
      '<main><a href="/download/right">Download</a><a href="/right.pdf">PDF</a></main>',
    "https://publisher.example/download/right",
  );
  const plan = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(plan.candidates.map((candidate) => candidate.url)).toEqual(["https://publisher.example/right.pdf"]);
});

test("planGeneric refuses two article PDF anchors instead of choosing the first", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right"></head><body><article>' +
      '<a href="/pdf/one.pdf">one</a><a href="/pdf/two.pdf">two</a></article></body>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "doi:10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:article-pdf-link=ambiguous");
});

test("planGeneric prioritizes one declared citation PDF before article links", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right">' +
      '<meta name="citation_pdf_url" content="/download/citation.pdf"></head>' +
      '<body><article><a href="/pdf/anchor.pdf">anchor</a></article></body>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates[0]).toEqual({
    strategy_id: "generic-citation-pdf/1",
    strategy_version: "1",
    url: "https://publisher.example/download/citation.pdf",
  });
});

test("planGeneric serves the https form of an http citation PDF, never http", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right">' +
      '<meta name="citation_pdf_url" content="http://publisher.example/download/citation.pdf"></head>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([{
    strategy_id: "generic-citation-pdf/1",
    strategy_version: "1",
    url: "https://publisher.example/download/citation.pdf",
  }]);
  expect(planned.evidence).toContain("e0:citation-pdf=unique");
  for (const candidate of planned.candidates) expect(candidate.url.startsWith("http://")).toBe(false);
});

test("planGeneric keeps the DOI gate on an upgraded http citation PDF", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/other">' +
      '<meta name="citation_pdf_url" content="http://publisher.example/download/citation.pdf"></head>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:citation-doi=missing");
});

test("planGeneric still refuses upgraded http URLs that are cross-origin or carry userinfo", () => {
  for (const target of [
    "http://cdn.publisher.example/download/citation.pdf",
    "http://user:pass@publisher.example/download/citation.pdf",
    "http://localhost/download/citation.pdf",
  ]) {
    const doc = parseHTML(
      `<head><meta name="citation_doi" content="10.1000/right">` +
        `<meta name="citation_pdf_url" content="${target}"></head>`,
      "https://publisher.example/article",
    );
    expect(planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" }).candidates).toEqual([]);
  }
});

test("planGeneric stays ambiguous when two http citation PDFs upgrade to two URLs", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right">' +
      '<meta name="citation_pdf_url" content="http://publisher.example/download/one.pdf">' +
      '<meta name="citation_pdf_url" content="http://publisher.example/download/two.pdf"></head>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:citation-pdf=ambiguous");
});

test.each(["Preview PDF", "Download sample PDF", "Abstract PDF", "Download full issue PDF", "Supplementary PDF"])(
  "planGeneric refuses a %s even when metadata names the same URL",
  (label) => {
    const doc = parseHTML(
      '<meta name="citation_doi" content="10.1000/right">' +
        '<meta name="citation_pdf_url" content="/download/document.pdf">' +
        `<main><a href="/download/document.pdf">${label}</a></main>`,
      "https://publisher.example/article",
    );
    const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
    expect(planned.candidates).toEqual([]);
    expect(planned.evidence).toContain("e0:partial-pdf-link=excluded");
  },
);

test("planGeneric keeps preview exclusions when it upgrades HTTP metadata", () => {
  const doc = parseHTML(
    '<meta name="citation_doi" content="10.1000/right">' +
      '<meta name="citation_pdf_url" content="http://publisher.example/document.pdf">' +
      '<main><a href="http://publisher.example/document.pdf">Preview PDF</a></main>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:partial-pdf-link=excluded");
});

test("planGeneric retains a full PDF beside an explicitly labelled preview", () => {
  const doc = parseHTML(
    '<meta name="citation_doi" content="10.1000/right">' +
      '<main><a href="/download/document.pdf?part=preview" aria-label="Preview PDF">PDF</a>' +
      '<a href="/download/document.pdf?part=full">Download PDF</a></main>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates.map((candidate) => candidate.url)).toEqual([
    "https://publisher.example/download/document.pdf?part=full",
  ]);
});

test("planGeneric pairs JSON-LD PDF URLs only with the record carrying the exact DOI", () => {
  const doc = parseHTML(
    '<script type="application/ld+json">' +
      JSON.stringify([
        { identifier: "10.1000/other", contentUrl: "https://publisher.example/wrong.pdf" },
        { identifier: "doi:10.1000/right", contentUrl: "/pdf/right.pdf" },
      ]) +
      "</script>",
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([{
    strategy_id: "generic-citation-pdf/1",
    strategy_version: "1",
    url: "https://publisher.example/pdf/right.pdf",
  }]);
});

test("planGeneric rejects private, local, IP-literal, and cross-tenant destinations", () => {
  const targets = [
    "https://localhost/paper.pdf",
    "https://127.0.0.1/paper.pdf",
    "https://[::1]/paper.pdf",
    "https://foreign.example/paper.pdf",
    "https://attacker.github.io/paper.pdf",
  ];
  for (const target of targets) {
    const host = target.includes("github.io") ? "https://victim.github.io/article" : "https://publisher.example/article";
    const doc = parseHTML(
      `<head><meta name="citation_doi" content="10.1000/right"><link rel="alternate" type="application/pdf" href="${target}"></head>`,
      host,
    );
    expect(planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" }).candidates).toEqual([]);
  }
});

test("planGeneric accepts a public same-origin JSON-LD record", () => {
  const doc = parseHTML(
    '<script type="application/ld+json">' +
      JSON.stringify({ identifier: "10.1000/right", associatedMedia: { contentUrl: "/download/right.pdf" } }) +
      "</script>",
    "https://publisher.example/article",
  );
  expect(planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" }).candidates[0]?.url)
    .toBe("https://publisher.example/download/right.pdf");
});

test("planGeneric deduplicates nested regions, repeated metadata, JSON-LD, and links", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right">' +
      '<meta name="citation_pdf_url" content="/pdf/right.pdf">' +
      '<meta name="citation_pdf_url" content="/pdf/right.pdf">' +
      '<link rel="alternate" type="application/pdf" href="/pdf/right.pdf"></head>' +
      '<main><article><a href="/pdf/right.pdf">PDF</a></article></main>' +
      '<script type="application/ld+json">' +
      JSON.stringify({ identifier: "10.1000/right", contentUrl: "/pdf/right.pdf" }) +
      "</script>",
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toHaveLength(1);
  expect(planned.candidates[0]?.strategy_id).toBe("generic-citation-pdf/1");
});

test("planGeneric keeps distinct article URLs ambiguous, including meaningful query differences", () => {
  const doc = parseHTML(
    '<head><meta name="citation_doi" content="10.1000/right"></head>' +
      '<main><article><a href="/download/paper.pdf?edition=1">one</a>' +
      '<a href="/download/paper.pdf?edition=2">two</a></article></main>',
    "https://publisher.example/article",
  );
  const planned = planGeneric(doc, { doi: "10.1000/right" }, { access_mode: "delegated" });
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:article-pdf-link=ambiguous");
});

// Synthetic page with the shape of an open-access chapter that has no
// citation_doi: publication_doi names the work, two controls share one PDF
// route, and a reader link and a related work's PDF sit in the same region.
const openChapter = (options: { publication?: string; identifier?: string; head?: string; links?: string } = {}) =>
  planGeneric(
    parseHTML(
      `<head><meta name="dc.Identifier" scheme="doi" content="${options.identifier ?? "10.1000/right_0001"}">` +
        `<meta name="publication_doi" content="${options.publication ?? "10.1000/right_0001"}">` +
        `${options.head ?? '<meta name="citation_fulltext_world_readable" content="">'}</head>` +
        `<body><main><article><a href="/doi/reader/10.1000/right_0001">PDF/EPUB</a>${options.links ??
          '<a href="/doi/pdf/10.1000/right_0001">Download PDF</a><a href="/doi/pdf/10.1000/right_0001">PDF download</a>'}` +
        '<a href="/doi/pdf/10.1000/other_0002">Related PDF</a></article></main></body>',
      "https://publisher.example/doi/10.1000/right_0001",
    ),
    { doi: "10.1000/RIGHT_0001" },
    { access_mode: "delegated" },
  );

test("planGeneric follows an open chapter's PDF route for the exact publication DOI", () => {
  const planned = openChapter();
  expect(planned.candidates).toEqual([{
    strategy_id: "generic-article-pdf-link/1",
    strategy_version: "1",
    url: "https://publisher.example/doi/pdf/10.1000/right_0001",
  }]);
  expect(planned.evidence).toContain("e0:publication-doi=exact");
});

test("planGeneric binds an open chapter's declared PDF to the exact publication DOI", () => {
  const readable = '<meta name="citation_fulltext_world_readable" content="">';
  const declared = (path: string) => [
    `${readable}<meta name="citation_pdf_url" content="${path}">`,
    `${readable}<link rel="alternate" type="application/pdf" href="${path}">`,
  ];
  for (const path of ["/doi/pdf/10.1000/other_0002", "/doi/pdf/10.1000/right_00010", "/download/other.pdf"]) {
    for (const head of declared(path)) {
      expect(openChapter({ head, links: "" }).candidates).toEqual([]);
      // Another work's file must not displace the requested work's own link.
      expect(openChapter({ head }).candidates.map((candidate) => candidate.url))
        .toEqual(["https://publisher.example/doi/pdf/10.1000/right_0001"]);
    }
  }
  for (const head of declared("/doi/pdf/10.1000/right_0001")) {
    expect(openChapter({ head, links: "" }).candidates).toEqual([{
      strategy_id: "generic-citation-pdf/1",
      strategy_version: "1",
      url: "https://publisher.example/doi/pdf/10.1000/right_0001",
    }]);
  }
});

test.each([
  ["another publication DOI", { publication: "10.1000/other_0002" }],
  ["DOI tags that disagree", { identifier: "10.1000/other_0002" }],
  ["a conflicting citation DOI", {
    head: '<meta name="citation_fulltext_world_readable" content=""><meta name="citation_doi" content="10.1000/other_0002">',
  }],
  ["no open full-text declaration", { head: "" }],
  ["only another work's PDF", { links: "" }],
  ["a PDF route for a longer DOI", { links: '<a href="/doi/pdf/10.1000/right_00010">Download PDF</a>' }],
  ["a preview of the requested work", { links: '<a href="/doi/pdf/10.1000/right_0001">Preview PDF</a>' }],
  ["two different files on the PDF route", {
    links: '<a href="/doi/pdf/10.1000/right_0001?part=1">Download PDF</a><a href="/doi/pdf/10.1000/right_0001?part=2">Download PDF</a>',
  }],
] as const)("planGeneric refuses an open chapter page with %s", (_reason, options) => {
  expect(openChapter(options).candidates).toEqual([]);
});

test("planGeneric does nothing when the page exposes no metadata", () => {
  const planned = planGeneric(
    parseHTML("<html><body><article><a href='/pdf/paper.pdf'>PDF</a></article></body></html>", "https://publisher.example/article"),
    { doi: "10.1000/right" },
    { access_mode: "delegated" },
  );
  expect(planned.candidates).toEqual([]);
  expect(planned.evidence).toContain("e0:citation-doi=missing");
});

test("planExecution body has no module-scope runtime dependencies", () => {
  const source = readFileSync(join(import.meta.dir, "..", "src", "plan.ts"), "utf8");
  const start = source.indexOf("export function planExecution");
  const bodyStart = source.indexOf("{", start);
  const body = source.slice(bodyStart);
  for (const external of ["adapters", "interpret", "resolveDownloadURL", "chrome", "globalThis", "window"]) {
    expect(body).not.toMatch(new RegExp(`\\b${external}\\b`));
  }
});

test("planExecution normalizes every DOI presentation while preserving slash runs", () => {
  const spec: AdapterSpec = {
    id: "doi-plan",
    version: "1",
    hosts: ["example.test"],
    classify: [{ kind: "article", all: ["a.pdf"] }],
    workEvidence: { kind: "doi", selector: "meta[name='citation_doi']", attribute: "content" },
  };
  const forms = [
    "10.1000//ABC",
    "doi:10.1000//ABC",
    " DOI: 10.1000//ABC ",
    "https://doi.org/10.1000//ABC",
    "HTTP://DX.DOI.ORG/10.1000//ABC",
  ];
  for (const citation of forms) {
    const doc = parseHTML(
      `<head><meta name="citation_doi" content="${citation}"></head><body><a class="pdf" href="/paper.pdf">PDF</a></body>`,
      "https://example.test/article",
    );
    const planned = planExecution(doc, spec, { doi: "doi:10.1000//abc" }, { access_mode: "delegated" });
    expect("assisted" in planned ? null : planned.expected_work?.doi?.normalized).toBe("10.1000//abc");
  }
});

test("planExecution requires the exact unique citation DOI meta and declared meta target", () => {
  const spec: AdapterSpec = {
    id: "meta-plan",
    version: "1",
    hosts: ["example.test"],
    workEvidence: { kind: "doi", selector: "meta[name='citation_doi']", attribute: "content" },
    classify: [{ kind: "article", all: ["meta"] }],
    download: {
      selector: "meta[name='citation_pdf_url']",
      requireKind: "article",
      workTarget: { kind: "opaque" },
      method: "meta",
      metaName: "citation_pdf_url",
    },
  };
  const cases = [
    '<meta name="citation_pdf_url" content="/paper.pdf"><meta name="citation_doi" content="10.1000/right">',
    '<meta name="citation_pdf_url" content="/paper.pdf"><meta name="citation_doi" content="10.1000/right"><meta name="citation_doi" content="10.1000/other">',
    '<meta name="citation_pdf_url" content="/paper.pdf"><div name="citation_doi" content="10.1000/right">',
    '<meta name="other_pdf_url" content="/paper.pdf"><meta name="citation_doi" content="10.1000/right">',
  ];
  expect("assisted" in planExecution(parseHTML(`<head>${cases[0]}</head>`, "https://example.test/article"), spec, { doi: "10.1000/right" }, { access_mode: "delegated" })).toBe(false);
  for (const html of cases.slice(1)) {
    expect(planExecution(parseHTML(`<head>${html}</head>`, "https://example.test/article"), spec, { doi: "10.1000/right" }, { access_mode: "delegated" })).toHaveProperty("assisted");
  }
});

test("declared page identity mismatches are passive wrong-work verdicts, not adapter drift", () => {
  for (const kind of ["article", "terms", "no_entitlement"] as const) {
    for (const identity of ["doi", "title"] as const) {
      const spec: AdapterSpec = {
        id: "identity-bound", version: "1", hosts: ["publisher.test"],
        classify: [{ kind, all: ["a.pdf"] }],
        workEvidence: { kind: identity, selector: "meta[name='identity']", attribute: "content" },
        download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
      };
      const expected = identity === "doi" ? { doi: "10.1000/right" } : { title: "Requested paper" };
      const value = identity === "doi" ? "https://doi.org/10.1000/other" : "Different paper";
      const planned = planExecution(parseHTML(
        `<meta name="identity" content="${value}"><h1>Requested paper</h1><a class="pdf" href="/paper.pdf">PDF</a>`,
        "https://publisher.test/article",
      ), spec, expected, { access_mode: "delegated", terms_consent: "accept" });
      expect(planned).toMatchObject({
        verdict: { kind: "wrong_work", evidence: [
          `rule:${kind} matched`,
          ...(kind === "article" && identity === "title" ? ["title-token-check passed"] : []),
          "declared-work-check failed",
        ] },
        target_ref: null, method: null, url: null, required_consequence: "none",
        effect_graph: { primary_target: null, followup_target: null, terms_target: null, api: null, consequence: "none" },
      });
      expect(planned.verdict.evidence).not.toContain(value);
    }
  }
});

test("declared title identity tolerates typography but still rejects a different work", () => {
  const spec: AdapterSpec = {
    id: "title-bound", version: "1", hosts: ["publisher.test"],
    classify: [{ kind: "article", all: ["h1"] }],
    workEvidence: { kind: "title", selector: "h1" },
  };
  const planFor = (requested: string, page: string) =>
    planExecution(
      parseHTML(`<h1>${page}</h1>`, "https://publisher.test/article"),
      spec,
      { title: requested },
      { access_mode: "delegated" },
    );
  const requested = "Overparenting is associated with perfectionism in parents of young adults.";
  const page = "Overparenting Is Associated With Perfectionism in Parents of Young Adults";
  const sameWork = planFor(requested, page);
  expect("assisted" in sameWork).toBe(false);
  expect(sameWork).toMatchObject({
    verdict: { kind: "article" },
    expected_work: {
      requested_title: "overparenting is associated with perfectionism in parents of young adults",
      title: expect.objectContaining({ selector: "h1" }),
    },
  });

  const typography = planFor("“Café’s” long–term effects.", '"Cafe\'s" long-term effects');
  expect(typography).toMatchObject({
    verdict: { kind: "article" },
    expected_work: {
      requested_title: "cafes long term effects",
      title: expect.objectContaining({ selector: "h1" }),
    },
  });

  expect(planFor(requested, "Overparenting Is Associated With Perfectionism in Parents of Young Children")).toMatchObject({
    verdict: { kind: "wrong_work" },
    required_consequence: "none",
  });
  expect(planFor(requested, "!!!")).toEqual({
    assisted: "declared work title evidence is empty",
    verdict: expect.objectContaining({ kind: "article" }),
  });
  expect(planFor("!!!", page)).toEqual({
    assisted: "requested work title is empty after normalization",
    verdict: expect.objectContaining({ kind: "article" }),
  });
});

test("missing, ambiguous, or malformed page identity stays assisted", () => {
  const spec: AdapterSpec = {
    id: "identity-bound", version: "1", hosts: ["publisher.test"],
    classify: [{ kind: "article", all: ["a.pdf"] }],
    workEvidence: { kind: "doi", selector: "meta[name='identity']", attribute: "content" },
  };
  for (const meta of ["", '<meta name="identity">', '<meta name="identity" content="doi:">',
    '<meta name="identity" content="Not a DOI">',
    '<meta name="identity" content="10.1000/right"><meta name="identity" content="10.1000/other">']) {
    const planned = planExecution(parseHTML(`${meta}<a class="pdf">PDF</a>`, "https://publisher.test/article"),
      spec, { doi: "10.1000/right" }, { access_mode: "delegated" });
    expect(planned).toHaveProperty("assisted");
    expect(planned.verdict.kind).toBe("article");
  }
});

test("no-entitlement verdicts are bound to the requested work", () => {
  const spec: AdapterSpec = {
    id: "no-entitlement-bound",
    version: "1",
    hosts: ["publisher.test"],
    workEvidence: {
      kind: "doi",
      selector: "meta[name='citation_doi']",
      attribute: "content",
    },
    classify: [{ kind: "no_entitlement", all: [".purchase"] }],
  };
  const purchase = '<body><a class="purchase">Purchase PDF</a></body>';
  const correct = planExecution(
    parseHTML(
      '<html><head><meta name="citation_doi" content="10.1000/right"></head>' +
        purchase +
        "</html>",
      "https://publisher.test/article",
    ),
    spec,
    { doi: "10.1000/right" },
    {},
  );
  expect("assisted" in correct ? null : correct.verdict.kind).toBe(
    "no_entitlement",
  );
  const wrongPage = parseHTML(
    '<html><head><meta name="citation_doi" content="10.1000/other"></head>' +
      purchase +
      "</html>",
    "https://publisher.test/article",
  );
  expect(
    planExecution(wrongPage, spec, { doi: "10.1000/right" }, {}),
  ).toMatchObject({ verdict: { kind: "wrong_work" }, required_consequence: "none" });
  // Older no-entitlement adapters such as Ex Libris Primo have no page
  // identity contract. This shared hardening must not turn their passive
  // terminal verdict into a coverage gap; only a declared contract can bind.
  const { workEvidence: _workEvidence, ...unbound } = spec;
  const compatible = planExecution(
    wrongPage,
    unbound,
    { doi: "10.1000/right" },
    {},
  );
  expect("assisted" in compatible ? null : compatible.verdict.kind).toBe(
    "no_entitlement",
  );
  // A declared contract on an identity axis the offer does not carry cannot
  // bind either. Existing title-backed adapters still settle a DOI-only offer;
  // once the offer carries a title, the same contract becomes enforceable.
  const titleOnly: AdapterSpec = {
    ...spec,
    workEvidence: {
      kind: "title",
      selector: "meta[name='citation_title']",
      attribute: "content",
    },
  };
  const doiOnly = planExecution(
    wrongPage,
    titleOnly,
    { doi: "10.1000/right" },
    {},
  );
  expect("assisted" in doiOnly ? null : doiOnly.verdict.kind).toBe(
    "no_entitlement",
  );
});

test("ACM work evidence uses the declared publication DOI and rejects absent, duplicate, or wrong evidence", () => {
  const spec = adapters.find((candidate) => candidate.id === "acm") as AdapterSpec;
  const html = fixtureHTML("acm", "success");
  const doc = parseHTML(html, captureOrigin(html) ?? "https://dl.acm.org/doi/10.1145/3544548.3581058");
  const expected = { doi: "10.1145/3544548.3581058" };
  const planned = planExecution(doc, spec, expected, { access_mode: "delegated" });
  expect("assisted" in planned ? null : planned.expected_work.doi?.normalized).toBe(expected.doi);
  expect("assisted" in planned ? null : planned.expected_work.doi?.selector).toBe(spec.workEvidence?.selector);
  expect("assisted" in planned ? null : planned.expected_work.doi?.attribute).toBe("content");
  // Keep the ACM article classifier matched while removing the DOI value:
  // deleting the element itself makes the page unknown (and therefore passive),
  // not a mis-bound article plan.
  const missing = parseHTML(
    html.replace(/<meta name="publication_doi"[^>]*>/, '<meta name="publication_doi">'),
    "https://dl.acm.org/doi/10.1145/3544548.3581058",
  );
  expect(planExecution(missing, spec, expected, { access_mode: "delegated" })).toHaveProperty("assisted");
  const duplicate = parseHTML(html.replace("</head>", '<meta name="publication_doi" content="10.1145/3544548.3581058"></head>'), "https://dl.acm.org/doi/10.1145/3544548.3581058");
  expect(planExecution(duplicate, spec, expected, { access_mode: "delegated" })).toHaveProperty("assisted");
  const wrong = parseHTML(
    html.replace(
      /<meta name="publication_doi" content="[^"]*">/,
      '<meta name="publication_doi" content="10.1145/wrong">',
    ),
    "https://dl.acm.org/doi/10.1145/3544548.3581058",
  );
  expect(planExecution(wrong, spec, expected, { access_mode: "delegated" })).toMatchObject({
    verdict: { kind: "wrong_work" }, required_consequence: "none",
  });
});

test("page-derived foreign destinations require a declared origin and path", () => {
  const base: AdapterSpec = {
    id: "destination",
    version: "1",
    hosts: ["publisher.test"],
    classify: [{ kind: "article", all: ["a.pdf"] }],
    download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
  };
  const doc = parseHTML('<a class="pdf" href="https://cdn.publisher.test/files/paper.pdf">PDF</a>', "https://publisher.test/article");
  expect(planExecution(doc, base, {}, { access_mode: "delegated" })).toEqual({
    assisted: "declared action URL is not a distinct HTTPS URL",
    verdict: expect.objectContaining({ kind: "article" }),
  });
  const declared = {
    ...base,
    download: {
      ...base.download!,
      allowedDestinations: [{ origin: "https://cdn.publisher.test", pathPrefix: "/files/" }],
    },
  };
  const planned = planExecution(doc, declared, {}, { access_mode: "delegated" });
  expect("assisted" in planned ? null : planned.url).toBe("https://cdn.publisher.test/files/paper.pdf");
  // A prefix without a trailing slash is still a path boundary: `/files`
  // authorizes `/files` and `/files/...`, never the sibling `/files-preview/...`.
  const unslashed = {
    ...base,
    download: { ...base.download!, allowedDestinations: [{ origin: "https://cdn.publisher.test", pathPrefix: "/files" }] },
  };
  const planUnslashed = (href: string) => planExecution(
    parseHTML(`<a class="pdf" href="${href}">PDF</a>`, "https://publisher.test/article"),
    unslashed, {}, { access_mode: "delegated" },
  );
  const inTree = planUnslashed("https://cdn.publisher.test/files/paper.pdf");
  expect("assisted" in inTree ? null : inTree.url).toBe("https://cdn.publisher.test/files/paper.pdf");
  const exact = planUnslashed("https://cdn.publisher.test/files");
  expect("assisted" in exact ? null : exact.url).toBe("https://cdn.publisher.test/files");
  expect(planUnslashed("https://cdn.publisher.test/files-preview/paper.pdf")).toHaveProperty("assisted");
  expect(planUnslashed("https://cdn.publisher.test/filesx/paper.pdf")).toHaveProperty("assisted");
  const metaSpec: AdapterSpec = {
    id: "meta-destination",
    version: "1",
    hosts: ["publisher.test"],
    classify: [{ kind: "article", all: ["meta[name='citation_pdf_url']"] }],
    download: {
      selector: "meta[name='citation_pdf_url']",
      requireKind: "article",
      method: "meta",
      metaName: "citation_pdf_url",
      workTarget: { kind: "opaque" },
    },
  };
  const metaDoc = parseHTML(
    '<meta name="citation_pdf_url" content="https://foreign.test/paper.pdf">',
    "https://publisher.test/article",
  );
  expect(planExecution(metaDoc, metaSpec, {}, { access_mode: "delegated" })).toHaveProperty("assisted");
});

test("planExecution binds terms text resolution to the packaged modal and unique control", () => {
  const spec: AdapterSpec = {
    id: "terms-plan",
    version: "1",
    hosts: ["example.test"],
    classify: [{ kind: "terms", all: ["div.terms[open]"] }],
    workEvidence: { kind: "doi", selector: "meta[name='publication_doi']", attribute: "content" },
    termsAccept: { modalSelector: "div.terms[open]", textAny: ["accept and download"] },
  };
  const doc = parseHTML(
    '<head><meta name="publication_doi" content="10.1000/terms"></head>' +
      '<div class="terms" open><button>Cancel</button><button>Accept and download</button></div>',
    "https://example.test/article",
  );
  const planned = planExecution(doc, spec, { doi: "10.1000/terms" }, { access_mode: "delegated" });
  expect("assisted" in planned ? null : planned.effect_graph.terms_target).toMatchObject({
    selector: "div.terms[open]",
    text_any: ["accept and download"],
  });
  expect("assisted" in planned ? null : planned.effect_graph.terms_target?.control_fingerprint).toEqual(expect.any(String));
  expect(planExecution(doc, spec, {}, { access_mode: "delegated" })).toEqual({
    assisted: "terms effect has no requested work binding",
    verdict: expect.objectContaining({ kind: "terms" }),
  });

  const ambiguous = parseHTML(
    '<div class="terms" open><button>Accept and download</button><button>Accept and download</button></div>',
    "https://example.test/article",
  );
  expect(planExecution(ambiguous, spec, { doi: "10.1000/terms" }, { access_mode: "delegated" })).toHaveProperty("assisted");
  const wrongWork = parseHTML(
    '<head><meta name="publication_doi" content="10.1000/other"></head>' +
      '<div class="terms" open><button>Accept and download</button></div>',
    "https://example.test/article",
  );
  expect(planExecution(wrongWork, spec, { doi: "10.1000/terms" }, { access_mode: "delegated" })).toMatchObject({
    verdict: { kind: "wrong_work" }, required_consequence: "none",
  });
});

test("planExecution carries a not-yet-present terms target in an article graph", () => {
  const spec: AdapterSpec = {
    id: "article-terms-plan",
    version: "1",
    hosts: ["example.test"],
    classify: [{ kind: "article", all: ["a.pdf"] }],
    download: { selector: "a.pdf", requireKind: "article", method: "click", workTarget: { kind: "opaque" } },
    termsAccept: { modalSelector: "div.terms[open]", textAny: ["accept and download"] },
  };
  const planned = planExecution(
    parseHTML('<a class="pdf" href="/paper.pdf">PDF</a>', "https://example.test/article"),
    spec,
    {},
    { access_mode: "delegated" },
  );
  expect("assisted" in planned ? null : planned.effect_graph.terms_target).toMatchObject({
    selector: "div.terms[open]",
    fingerprint: null,
    must_appear_after_effect: true,
    text_any: ["accept and download"],
  });
});

test("planExecution live settling waits for the exact article action target", async () => {
  const win = new Window({ url: "https://example.test/article" });
  win.document.write('<main class="article"></main>');
  const priorDocument = (globalThis as { document?: unknown }).document;
  const priorMutationObserver = (globalThis as { MutationObserver?: unknown }).MutationObserver;
  const priorSetTimeout = (globalThis as { setTimeout?: unknown }).setTimeout;
  const priorClearTimeout = (globalThis as { clearTimeout?: unknown }).clearTimeout;
  Object.assign(globalThis, {
    document: win.document,
    MutationObserver: win.MutationObserver,
    setTimeout: win.setTimeout.bind(win),
    clearTimeout: win.clearTimeout.bind(win),
  });
  try {
    const pending = planExecution(
      null,
      {
        id: "settle-target",
        version: "1",
        hosts: ["example.test"],
        settleTimeoutMs: 100,
        classify: [{ kind: "article", all: [".article"] }],
        download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
      },
      {},
      { access_mode: "delegated" },
    );
    win.setTimeout(() => {
      win.document.querySelector("main")?.insertAdjacentHTML("beforeend", '<a class="pdf" href="/paper.pdf">PDF</a>');
    }, 10);
    const planned = await pending;
    expect("assisted" in planned ? null : planned.url).toBe("https://example.test/paper.pdf");
  } finally {
    Object.assign(globalThis, {
      document: priorDocument,
      MutationObserver: priorMutationObserver,
      setTimeout: priorSetTimeout,
      clearTimeout: priorClearTimeout,
    });
  }
});
test("a lower-priority login marker cannot cut short article hydration", async () => {
  const doc = parseHTML('<main class="article"></main><aside class="login"></aside>', "https://example.test/article");
  const priorDocument = Object.getOwnPropertyDescriptor(globalThis, "document");
  vi.useFakeTimers();
  Object.assign(globalThis, { document: doc });
  try {
    const pending = planExecution(null, {
      id: "settle-article",
      version: "1",
      hosts: ["example.test"],
      settleTimeoutMs: 250,
      classify: [
        { kind: "article", all: [".article"] },
        { kind: "login", all: [".login"] },
      ],
      download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
    }, {}, { access_mode: "delegated" });
    vi.advanceTimersByTime(100);
    doc.querySelector("main")!.innerHTML = '<a class="pdf" href="/paper.pdf">PDF</a>';
    vi.advanceTimersByTime(150);
    const planned = await pending;
    expect("assisted" in planned ? null : planned.url).toBe("https://example.test/paper.pdf");
  } finally {
    if (priorDocument) Object.defineProperty(globalThis, "document", priorDocument);
    else Reflect.deleteProperty(globalThis, "document");
    vi.useRealTimers();
  }
});

test("planExecution live settling lets an ordered blocking rule win", async () => {
  const win = new Window({ url: "https://example.test/article" });
  win.document.write('<main class="article"><a class="pdf" href="/paper.pdf">PDF</a></main>');
  vi.useFakeTimers();
  const priorDocument = (globalThis as { document?: unknown }).document;
  const priorMutationObserver = (globalThis as { MutationObserver?: unknown }).MutationObserver;
  Object.assign(globalThis, {
    document: win.document,
    MutationObserver: win.MutationObserver,
  });
  try {
    const pending = planExecution(
      null,
      {
        id: "settle-order",
        version: "1",
        hosts: ["example.test"],
        settleTimeoutMs: 250,
        classify: [
          { kind: "login", all: [".login"] },
          { kind: "article", all: [".article"] },
        ],
        download: { selector: "a.pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
      },
      {},
      { access_mode: "delegated" },
    );
    setTimeout(() => {
      win.document.body.insertAdjacentHTML("afterbegin", '<div class="login">Sign in</div>');
    }, 50);
    vi.advanceTimersByTime(50);
    await Promise.resolve();
    vi.advanceTimersByTime(250);
    const planned = await pending;
    expect("assisted" in planned ? null : planned.verdict.kind).toBe("login");
  } finally {
    Object.assign(globalThis, {
      document: priorDocument,
      MutationObserver: priorMutationObserver,
    });
    vi.useRealTimers();
  }
});

// Every real job supplies a requested identity, so an adapter that declares an
// article rule without workEvidence can never execute in production, however
// green its fixture classification test is. ProQuest shipped in exactly that
// state — the resolver's highest-volume destination, silently degraded to a
// human click. This test states which shipped adapters bind an identity and
// which are assisted by design, so neither condition can change unnoticed.
test("adapters declaring an article rule bind the requested identity, or are pinned as assisted", () => {
  const requested: Record<string, ExpectedWork> = {
    proquest: { title: "Trust in Automation: Designing for Appropriate Reliance" },
    primo: { title: "Intrinsic motivation and self-determination in human behavior" },
    clinicalkey: {
      title:
        "Autonomy is equally important across East and West: Testing the cross-cultural universality of self-determination theory",
    },
  };
  // Assisted by design: no stable identity node in the committed capture. See
  // each spec's comment; binding these needs a fresh capture.
  const assistedByDesign: Record<string, true> = { primo: true };

  for (const [id, expected] of Object.entries(requested)) {
    const spec = adapters.find((candidate) => candidate.id === id);
    if (spec === undefined) throw new Error(`${id} spec missing from registry`);
    const html = fixtureHTML(id, "success");
    const doc = parseHTML(html, captureOrigin(html) ?? "https://fixture.local/");
    const planned = planExecution(doc, { ...spec, settleTimeoutMs: 0 }, expected, {});
    if (assistedByDesign[id]) {
      expect(planned).toHaveProperty("assisted");
      continue;
    }
    expect("assisted" in planned ? planned.assisted : null).toBeNull();
    if ("assisted" in planned) throw new Error("unreachable");
    expect(planned.verdict.kind).toBe("article");
    expect(planned.method).not.toBeNull();
    expect(planned.url).not.toBeNull();
    expect(planned.expected_work.title).not.toBeNull();
  }
});

test("ClinicalKey binds the article title without toolbar text or section headings", () => {
  const html = fixtureHTML("clinicalkey", "success-current");
  const doc = parseHTML(html, captureOrigin(html) ?? "https://www.clinicalkey.com.au/");
  const spec = adapters.find((candidate) => candidate.id === "clinicalkey") as AdapterSpec;
  const expected = {
    doi: "10.1016/j.jaac.2013.03.016",
    title: "Factors Associated With Desistence and Persistence of Childhood Gender Dysphoria: A Quantitative Follow-Up Study",
  };
  const planned = planExecution(doc, { ...spec, settleTimeoutMs: 0 }, expected, { access_mode: "delegated" });
  expect("assisted" in planned).toBe(false);
  if ("assisted" in planned) throw new Error(planned.assisted);
  expect(planned.url).toBe(
    "https://www.clinicalkey.com.au/service/content/pdf/watermarked/1-s2.0-S0890856713001871.pdf",
  );
  expect(planned.expected_work.title).not.toBeNull();

  // A near-identical requested title passes the coarse title check, not the binding.
  const wrongWork = planExecution(
    doc,
    { ...spec, settleTimeoutMs: 0 },
    { ...expected, title: `${expected.title}: A Replication` },
    { access_mode: "delegated" },
  );
  expect(wrongWork).toMatchObject({ verdict: { kind: "wrong_work" }, required_consequence: "none" });
});

// Reference managers store rich-text titles ("<i>Escherichia coli</i>") and the
// daemon passes them on as written. The page prints the same title without
// tags, so the tags must not decide which paper it is.
test("inline markup in a requested title is not a different work", () => {
  const spec = adapters.find((candidate) => candidate.id === "oup")!;
  const html = (title: string): string =>
    `<html><head><meta name="citation_title" content="${title}"></head>` +
    '<body><a class="article-pdfLink" href="/article-pdf/1/1.pdf">PDF</a></body></html>';
  const kind = (page: string, title: string): string =>
    verdictOf(planExecution(
      parseHTML(html(page), "https://academic.oup.com/example/article/1/1/1/1"),
      spec, { title }, { access_mode: "delegated" },
    )).kind;
  expect(kind("Escherichia coli growth in H2O", "<i>Escherichia coli</i> growth in H<sub>2</sub>O")).toBe("article");
  expect(kind("Escherichia coli growth", '<span style="font-variant:small-caps;">Escherichia</span> coli growth')).toBe("article");
  expect(kind("&lt;i&gt;Escherichia coli&lt;/i&gt; growth", "Escherichia coli growth")).toBe("article");
  expect(kind("Escherichia coli growth", "<jats:italic>Escherichia</jats:italic> <italic>coli</italic> growth")).toBe("article");
  expect(kind("Growth of x cells", "Growth of <mml:math><mml:mi>x</mml:mi></mml:math> cells")).toBe("article");
  // Only tags go: comparison signs and every word still count.
  expect(kind("Effects where p &lt; 0.05 and n &gt; 3", "Effects where p < 0.05 and n > 3")).toBe("article");
  expect(kind("Escherichia coli growth", "<i>Escherichia coli</i> decline")).toBe("wrong_work");
});
