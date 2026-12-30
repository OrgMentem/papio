// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Declarative adapter tests: the production planner `planExecution` (rule
// precedence, every PageKind, the ≥60% wrong-work title-token check,
// static-only evidence), the skip-when-missing fixture harness, and the
// background verdict mapping (permission gate, unknown debounce,
// single-download latch, hello versions).

import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { residualLeak } from "../src/capture";

import {
  adapters,
  providerViewerPDFURL,
  type AdapterSpec,
  type DownloadRule,
  type PageVerdict,
} from "../src/adapters/types";
import { planExecution, type Plan, type PlanResult } from "../src/plan";
import { parseBrowserMessage, type BrowserMessage } from "../src/protocol";
import { emptyStore, type StateBackend, type StoreShape, type TermsConsent } from "../src/state";
import {
  Bridge,
  MIN_DAEMON_VERSION,
  assessDrivenPage,
  executePlannedPageEffect,
  resolveDownloadURL,
  type BridgeDeps,
  type DownloadDeltaLike,
  type DownloadItemLike,
  type NativePort,
} from "../src/background";
import {
  captureOrigin,
  classifyFixture,
  fixtureExists,
  fixturePath,
  loadFixture,
  parseHTML,
  verdictOf,
} from "./harness";
import { ChromeTabsFake, FakeWebNavigation } from "./fake-tabs";
import { Window } from "happy-dom";

// A representative ProQuest-shaped spec. Rules are ordered; first match wins.
const PROVIDER_WORK_EVIDENCE = {
  kind: "title" as const,
  selector: "meta[name='citation_title']",
  attribute: "content",
};
const SPEC: AdapterSpec = {
  id: "proquest",
  version: "0.3.1",
  hosts: ["www.proquest.com"],
  classify: [
    { kind: "login", any: ["#login-form", 'input[name="password"]'] },
    { kind: "terms", textAny: ["terms of use", "accept the terms"] },
    { kind: "no_entitlement", textAny: ["not available through your", "no full text available"] },
    { kind: "wrong_work_check", all: ["[data-mismatch]"] },
    { kind: "article", all: ["a.download-pdf"] },
  ],
  workEvidence: PROVIDER_WORK_EVIDENCE,
  download: { selector: "a.download-pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
};

const EXPECTED_TITLE = "Trust in Automation: Designing for Appropriate Reliance";

function fixtureScenarioForRule(kind: AdapterSpec["classify"][number]["kind"]): string {
  switch (kind) {
    case "article":
      return "success";
    case "chapter":
      return "chapter";
    case "login":
      return "login-return";
    case "terms":
      return "terms";
    case "no_entitlement":
      return "no-entitlement";
    case "wrong_work_check":
      return "wrong-work";
    case "unknown":
      throw new Error("unknown is the classifier fallback, not a fixture-backed rule");
  }
}

function expectFixtureBackedRules(
  specs: readonly AdapterSpec[],
  exists: (provider: string, scenario: string) => boolean = fixtureExists,
): void {
  for (const spec of specs) {
    const scenarios = new Set(spec.classify.map((rule) => fixtureScenarioForRule(rule.kind)));
    for (const scenario of scenarios) expect(exists(spec.id, scenario)).toBe(true);
  }
}

// --- Contract 1/2: planExecution ---------------------------------------------

test("every registered adapter is fixture-backed, versioned, and host-scoped", () => {
  for (const spec of adapters) {
    expect(spec.id).toMatch(/^[a-z][a-z0-9_-]*$/);
    expect(spec.version).toMatch(/^\d+\.\d+\.\d+$/);
    expect(spec.hosts.length).toBeGreaterThan(0);
    expect(spec.classify.length).toBeGreaterThan(0);
    // Rules need captured evidence for their own verdict: `article` owes
    // `success` and `no_entitlement` owes `no-entitlement`. Ex Libris Primo
    // has no success capture because that terminal result never downloads here.
    expectFixtureBackedRules([spec]);
    if (spec.download) expect(spec.download.requireKind).toBe("article");
    if (spec.supplement) expect(fixtureExists(spec.id, "supplements")).toBe(true);
  }
  expect(adapters.map((a) => a.id)).toContain("proquest");
});

test("fixture backing rejects an adapter with no fixture directory", () => {
  const spec: AdapterSpec = {
    id: "fixtureless",
    version: "0.1.0",
    hosts: ["fixtureless.example"],
    classify: [{ kind: "article", all: ["main"] }],
  };
  expect(() => expectFixtureBackedRules([spec])).toThrow();
});

test("fixture backing rejects a rule without its matching fixture", () => {
  const spec: AdapterSpec = {
    id: "partially-fixtured",
    version: "0.1.0",
    hosts: ["partially-fixtured.example"],
    classify: [
      { kind: "article", all: ["main"] },
      { kind: "no_entitlement", all: ["aside"] },
    ],
  };
  expect(() => expectFixtureBackedRules([spec], (_provider, scenario) => scenario === "success")).toThrow();
});

test("only ScienceDirect opts out of the minimized work window", () => {
  // This guard is an inventory, not a ban. A revealed window costs the operator
  // a reload and a visible surface, so every exception must carry measured live
  // evidence in its spec comment. ScienceDirect earns it: the same entitled
  // article at the same settle window renders 32 KB with a disabled View PDF
  // control in the minimized window and 262 KB with an enabled /pdfft href in a
  // visible tab. Adding an id here without that measurement is the failure this
  // test exists to make loud.
  const visible = adapters.filter((spec) => spec.requiresVisible === true).map((spec) => spec.id);
  expect(visible).toEqual(["sciencedirect"]);
  for (const spec of adapters) {
    if (spec.id === "sciencedirect") continue;
    expect(spec.requiresVisible).toBeUndefined();
  }
});

test("planExecution waits for late-upgraded custom elements when settleTimeoutMs is set", async () => {
  // JSTOR's tracked tab fires `complete` post-SSO before its `mfe-*` custom
  // elements upgrade. The live (doc === null) path must observe the DOM until
  // the download button appears, not classify once and give up.
  const jstor = adapters.find((a) => a.id === "jstor");
  expect(jstor?.settleTimeoutMs).toBeGreaterThan(0);

  const win = new Window({ url: "https://www.jstor.org/stable/259290" });
  win.document.write("<html><body><main>Loading full text</main></body></html>");
  const prev = {
    document: globalThis.document,
    MutationObserver: globalThis.MutationObserver,
    setTimeout: globalThis.setTimeout,
    clearTimeout: globalThis.clearTimeout,
  };
  Object.assign(globalThis, {
    document: win.document,
    MutationObserver: win.MutationObserver,
    setTimeout: win.setTimeout.bind(win),
    clearTimeout: win.clearTimeout.bind(win),
  });
  try {
    // Article readiness stays provisional through the full budget, matching
    // the injected planner. Shorten only this test's clock.
    const liveJSTOR: AdapterSpec = {
      ...(jstor as AdapterSpec),
      settleTimeoutMs: 200,
    };
    const pending = planExecution(null, liveJSTOR, {}, {});
    win.document.body.insertAdjacentHTML(
      "beforeend",
      "<mfe-download-pharos-button data-qa=\"download-pdf\" data-doi=\"10.2307/259290\" data-sc=\"but click:pdf download\" variant=\"primary\"></mfe-download-pharos-button>",
    );
    expect(verdictOf(await pending).kind).toBe("article");
  } finally {
    Object.assign(globalThis, prev);
  }
});

test("a rule with no conditions never matches (no blanket fallback)", () => {
  const spec: AdapterSpec = {
    id: "x",
    version: "0",
    hosts: ["h"],
    classify: [{ kind: "article" }], // empty conditions
  };
  const doc = parseHTML("<html><body><a class='download-pdf'>x</a></body></html>");
  expect(classifyFixture(doc, spec).kind).toBe("unknown");
});

test("first matching rule wins: login precedes article on an ambiguous page", () => {
  const doc = parseHTML(
    `<html><body><form id="login-form"><input name="password"></form>` +
      `<a class="download-pdf">PDF</a></body></html>`,
  );
  const v = classifyFixture(doc, SPEC, { title: EXPECTED_TITLE });
  expect(v.kind).toBe("login");
  expect(v.evidence).toEqual(["rule:login matched"]);
});

test("each PageKind is reachable from its own fixture", () => {
  const cases: { html: string; kind: PageVerdict["kind"] }[] = [
    { html: `<form id="login-form"></form>`, kind: "login" },
    { html: `<p>You must accept the terms of use to continue.</p>`, kind: "terms" },
    { html: `<p>No full text available for this item.</p>`, kind: "no_entitlement" },
    { html: `<div data-mismatch="1">different work</div>`, kind: "wrong_work_check" },
    { html: `<h1>${EXPECTED_TITLE}</h1><a class="download-pdf">PDF</a>`, kind: "article" },
    { html: `<p>an unrecognised page state</p>`, kind: "unknown" },
  ];
  for (const c of cases) {
    const doc = parseHTML(`<html><body>${c.html}</body></html>`);
    expect(classifyFixture(doc, SPEC, { title: EXPECTED_TITLE }).kind).toBe(c.kind);
  }
});

test("any[] matches on at least one selector; all[] needs every selector", () => {
  const anySpec: AdapterSpec = {
    id: "a",
    version: "0",
    hosts: ["h"],
    classify: [{ kind: "login", any: ["#a", "#b"] }],
  };
  expect(classifyFixture(parseHTML(`<html><body><i id="b"></i></body></html>`), anySpec).kind).toBe("login");
  expect(classifyFixture(parseHTML(`<html><body><i id="c"></i></body></html>`), anySpec).kind).toBe("unknown");

  const allSpec: AdapterSpec = {
    id: "a",
    version: "0",
    hosts: ["h"],
    classify: [{ kind: "login", all: ["#a", "#b"] }],
  };
  expect(classifyFixture(parseHTML(`<html><body><i id="a"></i></body></html>`), allSpec).kind).toBe("unknown");
  expect(
    classifyFixture(parseHTML(`<html><body><i id="a"></i><i id="b"></i></body></html>`), allSpec).kind,
  ).toBe("login");
});

test("wrong-work: matching title tokens keep article; mismatch downgrades to wrong_work", () => {
  // Title signal present in h1 -> ≥60% tokens -> article.
  const good = parseHTML(
    `<html><head><title>Trust in Automation: Designing for Appropriate Reliance</title></head>` +
      `<body><h1>Trust in Automation</h1><a class="download-pdf">PDF</a></body></html>`,
  );
  const gv = classifyFixture(good, SPEC, { title: EXPECTED_TITLE });
  expect(gv.kind).toBe("article");
  expect(gv.evidence).toContain("title-token-check passed");

  // A completely different work on an otherwise article-shaped page.
  const bad = parseHTML(
    `<html><head><title>Groupthink and the Bay of Pigs</title></head>` +
      `<body><h1>Collective Rationalization in Small Groups</h1>` +
      `<a class="download-pdf">PDF</a></body></html>`,
  );
  const bv = classifyFixture(bad, SPEC, { title: EXPECTED_TITLE });
  expect(bv.kind).toBe("wrong_work");
  expect(bv.evidence).toContain("title-token-check failed");
});

test("wrong-work check uses citation_title meta as a title source", () => {
  const doc = parseHTML(
    `<html><head><meta name="citation_title" content="Trust in Automation: Designing for Appropriate Reliance"></head>` +
      `<body><h1>Untitled viewer</h1><a class="download-pdf">PDF</a></body></html>`,
  );
  expect(classifyFixture(doc, SPEC, { title: EXPECTED_TITLE }).kind).toBe("article");
});

test("no expected title present: article is accepted without a token check", () => {
  const doc = parseHTML(`<html><body><h1>Anything</h1><a class="download-pdf">PDF</a></body></html>`);
  const v = classifyFixture(doc, SPEC);
  expect(v.kind).toBe("article");
  expect(v.evidence).toEqual(["rule:article matched"]);
});

test("evidence carries only static rule labels — never page text", () => {
  const secret = "SECRETXYZ_page_body_marker_do_not_leak";
  const doc = parseHTML(
    `<html><head><title>${secret}</title></head><body><h1>${secret}</h1>` +
      `<p>${secret} more prose ${secret}</p><a class="download-pdf">${secret}</a></body></html>`,
  );
  const v = classifyFixture(doc, SPEC, { title: "something entirely different" });
  const allowed = /^(rule:[a-z_]+ matched|title-token-check (passed|failed)|no rule matched)$/;
  for (const e of v.evidence) expect(e).toMatch(allowed);
  expect(JSON.stringify(v.evidence).includes(secret)).toBe(false);
  expect(JSON.stringify(v.evidence).toLowerCase().includes("secretxyz")).toBe(false);
});

// --- Contract 2: fixture harness skip-when-missing ----------------------------

test("harness reports a missing fixture as absent and loads it as null", () => {
  expect(fixtureExists("proquest", "__does_not_exist__")).toBe(false);
  expect(loadFixture("proquest", "__does_not_exist__")).toBeNull();
});

// Real capture lands later; this must SKIP (not fail) while absent.
const liveArticle = loadFixture("proquest", "article");
test.skipIf(liveArticle === null)("captured proquest article fixture classifies as article", () => {
  expect(classifyFixture(liveArticle as Document, SPEC, { title: EXPECTED_TITLE }).kind).toBe("article");
});

// JSTOR renders the same primary Download control on the stable/ viewer AND
// the article record page, but wires them differently: the viewer downloads
// on click, the record page calls window.open(...acceptTC=1), which Chrome's
// popup blocker eats for a gesture-less adapter click (field report
// 2026-08-03). The adapter therefore derives the direct endpoint from the tab
// URL, consent-gated because acceptTC=1 accepts JSTOR's terms.
const jstorSpec = adapters.find((a) => a.id === "jstor")!;
const jstorCases = [
  { scenario: "success", id: "20183234", title: "The Strength Model of Self-Control" },
  {
    scenario: "record", id: "45277272",
    title: "Development of Motivational Variables and Self-Esteem During the School Career: A Meta-Analysis of Longitudinal Studies",
  },
] as const;

function jstorPage(scenario: string, href?: string): Document {
  const html = readFileSync(fixturePath("jstor", scenario), "utf8");
  const doc = parseHTML("", captureOrigin(html)!);
  const win = doc.defaultView as unknown as Window;
  // Set the harness window offline BEFORE writing the captured document.
  Object.assign(win.happyDOM.settings, {
    enableJavaScriptEvaluation: false,
    disableJavaScriptFileLoading: true,
    disableCSSFileLoading: true,
    disableIframePageLoading: true,
  });
  // preload as=fetch bypasses those flags in Happy DOM; intercept it too.
  win.happyDOM.settings.fetch.interceptor = {
    beforeAsyncRequest: async ({ window }) => new window.Response("", { status: 200 }),
    beforeSyncRequest: () => { throw new Error("JSTOR fixtures must stay offline"); },
  };
  doc.write(html);
  if (href !== undefined) win.happyDOM.setURL(href);
  return doc;
}

async function executeJstorPlan(doc: Document, plan: Plan) {
  const previous = { document: globalThis.document, location: globalThis.location };
  Object.assign(globalThis, { document: doc, location: new URL(doc.URL) });
  try {
    // Exercise the same null-dropping serialization as page injection.
    const serialized = JSON.parse(JSON.stringify(plan, (_key, value) => value === null ? undefined : value));
    return await executePlannedPageEffect(serialized, jstorSpec.download!);
  } finally {
    Object.assign(globalThis, previous);
  }
}

for (const { scenario, id, title } of jstorCases) {
  test(`JSTOR ${scenario} capture produces an executable plan for its expected title`, async () => {
    const doc = jstorPage(scenario);
    const plan = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated", terms_consent: "accept" });
    if ("assisted" in plan) throw new Error(plan.assisted);
    expect(plan.verdict.kind).toBe("article");
    expect(plan.method).toBe("url");
    expect(plan.required_consequence).toBe("download");
    expect(plan.expected_work.doi).toBeNull();
    expect(plan.expected_work.title).toMatchObject({ selector: "meta[property='og:title']", attribute: "content" });
    expect(plan.effect_graph?.primary_target?.work_binding?.kind).toBe("opaque");
    expect(plan.effect_graph?.primary_target?.route_binding).toMatchObject({
      selector: jstorSpec.download!.selector, attribute: "data-doi", normalized: id,
    });
    expect(plan.url).toBe(`https://www.jstor.org/stable/pdf/${id}.pdf?acceptTC=1`);
    expect(await executeJstorPlan(doc, plan)).toEqual({ ok: true, url: `https://www.jstor.org/stable/pdf/${id}.pdf?acceptTC=1` });
  });

  test(`JSTOR ${scenario} remains an article when an account-offer panel appears beside its primary download`, () => {
    const doc = jstorPage(scenario);
    doc.body.insertAdjacentHTML(
      "beforeend",
      '<aside><div class="turnaway-access-option-content__title">Log in through your school or library</div></aside>',
    );
    expect(doc.querySelector(jstorSpec.download!.selector)).not.toBeNull();
    expect(doc.querySelector(".turnaway-access-option-content__title")).not.toBeNull();
    const result = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated", terms_consent: "accept" });
    expect(result.verdict.kind).toBe("article");
  });

  test(`JSTOR ${scenario} refuses an exact-title mismatch even when the token check passes`, () => {
    const doc = jstorPage(scenario);
    doc.querySelector("meta[property='og:title']")!.setAttribute("content", `${title}: A Different Article | JSTOR`);
    const result = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated" });
    if ("assisted" in result) throw new Error(result.assisted);
    expect(result.verdict.evidence).toContain("title-token-check passed");
    expect(result.verdict.kind).toBe("wrong_work");
    expect(result.required_consequence).toBe("none");
    expect(result.url).toBeNull();
  });

  test(`JSTOR ${scenario} refuses missing, ambiguous, or unpackaged title evidence`, () => {
    for (const change of ["missing", "empty", "duplicate", "no-suffix", "nonterminal-suffix"] as const) {
      const doc = jstorPage(scenario);
      const meta = doc.querySelector("meta[property='og:title']")!;
      if (change === "missing") meta.remove();
      if (change === "empty") meta.setAttribute("content", "");
      if (change === "duplicate") meta.after(meta.cloneNode(true));
      if (change === "no-suffix") meta.setAttribute("content", title);
      if (change === "nonterminal-suffix") meta.setAttribute("content", `${title} | JSTOR extra`);
      const result = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated" });
      expect("assisted" in result).toBe(true);
      expect(result).not.toHaveProperty("url");
    }
    // A DOI-only request cannot borrow an unrequested page title.
    expect(planExecution(jstorPage(scenario), jstorSpec, { doi: "10.1234/example" }, {}))
      .toMatchObject({ assisted: "declared work evidence does not bind the requested identity" });
  });

  test(`JSTOR ${scenario} refuses ambiguous primary controls and mismatched stable IDs`, () => {
    for (const change of ["duplicate", "different-id", "empty-id", "invalid-id"] as const) {
      const doc = jstorPage(scenario);
      const primary = doc.querySelector(jstorSpec.download!.selector)!;
      if (change === "duplicate") primary.after(primary.cloneNode(true));
      if (change === "different-id") primary.setAttribute("data-doi", "99999999");
      if (change === "empty-id") primary.setAttribute("data-doi", "");
      if (change === "invalid-id") primary.setAttribute("data-doi", `${id}extra`);
      const result = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated" });
      expect("assisted" in result).toBe(true);
      expect(result).not.toHaveProperty("url");
    }
  });

  test(`JSTOR ${scenario} accepts bounded stable and PDF routes and refuses unsafe routes`, () => {
    for (const path of [`/stable/${id}`, `/stable/pdf/${id}`, `/stable/pdf/${id}.pdf`]) {
      for (const suffix of ["", "?seq=1", "#page_scan_tab_contents"]) {
        const doc = jstorPage(scenario, `https://www.jstor.org${path}${suffix}`);
        const result = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated" });
        if ("assisted" in result) throw new Error(result.assisted);
        expect(result.url).toBe(`https://www.jstor.org/stable/pdf/${id}.pdf?acceptTC=1`);
      }
    }
    for (const href of [
      `https://www.jstor.org/stable/${id}extra`,
      `https://www.jstor.org/stable/${id}/related`,
      `https://www.jstor.org/stable/pdf/${id}.pdf/related`,
      `https://www.jstor.org/stable/pdf/${id}.pdfextra`,
      `https://www.jstor.org/stable/pdf/${id}.html`,
      `https://www.jstor.org/stable/99999999`,
      `https://www.jstor.org/stable/10.1234/${id}`,
      `http://www.jstor.org/stable/${id}`,
      `https://www.jstor.org.evil.example/stable/${id}`,
      `https://user@www.jstor.org/stable/${id}`,
      `https://www.jstor.org/search?q=/stable/${id}`,
    ]) {
      const result = planExecution(jstorPage(scenario, href), jstorSpec, { title }, { access_mode: "delegated" });
      expect("assisted" in result).toBe(true);
      expect(result).not.toHaveProperty("url");
    }
  });

  test(`JSTOR ${scenario} revalidates title, control identity, and page route before execution`, async () => {
    for (const change of ["title", "data-id", "route"] as const) {
      const doc = jstorPage(scenario);
      const result = planExecution(doc, jstorSpec, { title }, { access_mode: "delegated", terms_consent: "accept" });
      if ("assisted" in result) throw new Error(result.assisted);
      if (change === "title") doc.querySelector("meta[property='og:title']")!.setAttribute("content", "Different Work | JSTOR");
      if (change === "data-id") doc.querySelector(jstorSpec.download!.selector)!.setAttribute("data-doi", "99999999");
      if (change === "route") (doc.defaultView as unknown as Window).happyDOM.setURL("https://www.jstor.org/stable/99999999");
      expect(await executeJstorPlan(doc, result)).toMatchObject({ ok: false });
    }
  });

  for (const consent of ["accept", undefined, "manual"] as const) {
    test(`JSTOR ${scenario} production plan ${consent === "accept" ? "downloads with consent" : `stays assisted with ${consent ?? "no"} consent`}`, async () => {
      const doc = jstorPage(scenario);
      const h = makeMapHarness([jstorSpec]);
      const fallback = h.scripting.executeScript.bind(h.scripting);
      let effectCalls = 0;
      let clicks = 0;
      doc.addEventListener("click", () => { clicks++; });
      h.scripting.executeScript = async injection => {
        if (injection.func === planExecution) {
          const args = injection.args! as Parameters<typeof planExecution>;
          return [{ result: planExecution(doc, args[1], args[2], args[3]) }];
        }
        if (injection.func === executePlannedPageEffect) {
          effectCalls++;
          return [{ result: await executeJstorPlan(doc, injection.args![0] as Plan) }];
        }
        return fallback(injection);
      };
      h.settings.consent = consent;
      await h.bridge.start();
      const jobID = `job_jstor_${scenario}_${consent ?? "unset"}`;
      await h.port.inbound(offer(jobID, { title }, ["www.jstor.org"]));
      await landOnProvider(h, jobID, "www.jstor.org", doc.URL);
      const job = h.backend.store.activeJobs.find(j => j.job_id === jobID)!;
      expect(jstorSpec.download!.requiresTermsConsent).toBe(true);
      expect(clicks).toBe(0);
      if (consent === "accept") {
        expect(effectCalls).toBe(1);
        expect(h.downloads.started).toHaveLength(1);
        expect(h.downloads.started[0]?.url).toBe(`https://www.jstor.org/stable/pdf/${id}.pdf?acceptTC=1`);
        expect(job.download_initiated).toBe(true);
      } else {
        expect(effectCalls).toBe(0);
        expect(h.downloads.started).toHaveLength(0);
        expect(job.download_initiated).not.toBe(true);
        expect(job.needs_terms_consent).toBe(consent === undefined ? true : undefined);
        expect(h.frames().some(f => f.type === "provider_outcome" && f.payload["outcome"] === "terms_acceptance_required")).toBe(true);
      }
    });
  }
}

test("JSTOR captured login return remains a login without the primary download", () => {
  const doc = jstorPage("login-return");
  expect(doc.querySelector(jstorSpec.download!.selector)).toBeNull();
  expect(doc.querySelector(".turnaway-access-option-content__title")).not.toBeNull();
  expect(classifyFixture(doc, jstorSpec).kind).toBe("login");
});

// Informit is an Atypon platform. Its entitled record exposes reader and PDF
// anchors but no citation PDF meta; the adapter clicks the captured PDF control
// so the browser, rather than a fetch of /doi/pdf, owns the download.
const informitArticle = loadFixture("informit", "success");
test.skipIf(informitArticle === null)(
  "captured Informit article classifies on its Atypon PDF controls",
  () => {
    expect(fixtureExists("informit", "success")).toBe(true);
    const article = informitArticle as Document;
    const spec = adapters.find((a) => a.id === "informit") as AdapterSpec;
    const verdict = classifyFixture(article, spec);
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("informit");
    expect(article.querySelector("[data-doi='10.3316/informit.TOKEN']")).not.toBeNull();
    expect(
      article.querySelector("a[aria-label='View PDF'].main-link[href^='/doi/reader/']"),
    ).not.toBeNull();
    expect(article.querySelector("meta[name='citation_pdf_url']")).toBeNull();
    expect(article.querySelector("meta[name='citation_title']")).toBeNull();

    const rule = spec.download as DownloadRule;
    expect(rule.method).toBe("click");
    expect(rule.selector).toBe("a.pdf-button[href^='/doi/pdf/']");
    const control = article.querySelector(rule.selector);
    expect(control).not.toBeNull();
    expect(control?.getAttribute("href")).toBe("/doi/pdf/10.3316/informit.TOKEN");
  },
);

const informitTerms = loadFixture("informit", "terms");
test.skipIf(informitTerms === null)(
  "captured Informit SAML consent interstitial classifies as terms",
  () => {
    expect(fixtureExists("informit", "terms")).toBe(true);
    const terms = informitTerms as Document;
    const spec = adapters.find((a) => a.id === "informit") as AdapterSpec;
    const verdict = classifyFixture(terms, spec);
    expect(verdict.kind).toBe("terms");
    expect(verdict.adapter_id).toBe("informit");
    expect(terms.querySelector("form.saml__consent__form")).not.toBeNull();
    expect(
      terms.querySelector("form.saml__consent__form input.saml__consent__yes[type='submit']"),
    ).not.toBeNull();
    expect(spec.termsAccept?.modalSelector).toBe("form.saml__consent__form");
    expect(spec.termsAccept?.control).toBe("input.saml__consent__yes");
    expect(spec.termsAccept?.textAny).toEqual([
      "i have read and agree to the terms and conditions",
    ]);
  },
);

test.skipIf(informitArticle === null)(
  "captured Informit article does not classify as terms",
  () => {
    const spec = adapters.find((a) => a.id === "informit") as AdapterSpec;
    expect(classifyFixture(informitArticle as Document, spec).kind).not.toBe("terms");
  },
);

// Wiley Online Library: captured 2026-07-17 from a Example University-authenticated article
// (fixtures/wiley/success.html). The article page carries the Highwire
// citation_pdf_url meta the adapter downloads through.
const wileyArticle = loadFixture("wiley", "success");
test.skipIf(wileyArticle === null)(
  "captured wiley article fixture classifies as article via the citation metas",
  () => {
    const spec = adapters.find((a) => a.id === "wiley") as AdapterSpec;
    const verdict = classifyFixture(wileyArticle as Document, spec);
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("wiley");
  },
);

test("wiley stays unknown on a page lacking the citation_pdf_url/title metas", () => {
  const spec = adapters.find((a) => a.id === "wiley") as AdapterSpec;
  const page = parseHTML("<!doctype html><html><head><title>Journal home</title></head><body><h1>Psychology &amp; Marketing</h1></body></html>");
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

test("wiley download builds the /doi/pdfdirect endpoint from the DOI in the page URL", () => {
  const spec = adapters.find((a) => a.id === "wiley") as AdapterSpec;
  const rule = spec.download as DownloadRule;
  expect(rule.method).toBe("url");
  // Mirrors resolveDownloadURL's substitution against location.href.
  const build = (href: string): string | null => {
    const m = href.match(new RegExp(rule.idPattern as string));
    if (!m) return null;
    return (rule.urlTemplate as string).replace(
      /\{(\d+|id)\}/g,
      (_, k: string) => m[k === "id" ? 1 : Number(k)] ?? "",
    );
  };
  const want = "https://onlinelibrary.wiley.com/doi/pdfdirect/10.1002/mar.21498?download=true";
  expect(build("https://onlinelibrary.wiley.com/doi/10.1002/mar.21498")).toBe(want);
  expect(build("https://onlinelibrary.wiley.com/doi/full/10.1002/mar.21498")).toBe(want);
  expect(build("https://onlinelibrary.wiley.com/doi/epdf/10.1002/mar.21498")).toBe(want);
  // A different DOI (slashed suffix) still resolves.
  expect(build("https://onlinelibrary.wiley.com/doi/abs/10.1111/jcpp.13440")).toBe(
    "https://onlinelibrary.wiley.com/doi/pdfdirect/10.1111/jcpp.13440?download=true",
  );
});

// ACS captured an entitled Silverchair article on 2026-09-23. Its primary
// contentPdf control has a direct-looking PDF path; clicking Open PDF opened a
// viewer window without a download event. The href effect avoids that handler.
const acsArticle = loadFixture("acs", "success");
const acsDOI = "10.1021/acs.jcim.6c00481";
const acsPDFPath = "/jcisd8/article-pdf/66/11/6299/65522619/ci6c00481.pdf";
const acsURL = "https://pubs.acs.org/jcisd8/article/66/11/6299/5185032/NMR-Challenge-for-LLMs-Evaluating-Chemical";
const acsSpec = adapters.find((a) => a.id === "acs")!;

test.skipIf(acsArticle === null)("captured ACS subscribed article classifies as article", () => {
  expect(classifyFixture(acsArticle as Document, acsSpec, { doi: acsDOI }).kind).toBe("article");
  expect(acsSpec.classify.map((rule) => rule.kind)).toEqual(["article"]);
  const withoutBadge = (acsArticle as Document).cloneNode(true) as Document;
  withoutBadge.querySelector(".article-top-widget .article-access-icons i.icon-availability_unlocked")?.remove();
  expect(classifyFixture(withoutBadge, acsSpec).kind).toBe("unknown");
  const withoutControl = (acsArticle as Document).cloneNode(true) as Document;
  withoutControl.querySelector(".article-pdf-button-wrapper > a.article-pdf-button")?.remove();
  expect(classifyFixture(withoutControl, acsSpec).kind).toBe("unknown");
});

test.skipIf(acsArticle === null)("ACS plans and executes the primary article PDF href", async () => {
  const page = parseHTML(readFileSync(fixturePath("acs", "success"), "utf8"), acsURL);
  const rule = acsSpec.download as DownloadRule;
  const control = page.querySelector(rule.selector);
  expect(page.querySelectorAll(rule.selector)).toHaveLength(1);
  expect(control?.getAttribute("href")).toBe(acsPDFPath);
  expect(control?.getAttribute("data-doi")).toBe(acsDOI);
  expect(control?.getAttribute("target")).toBe("_blank");
  const result = planExecution(page, acsSpec, { doi: acsDOI }, { access_mode: "delegated" });
  if ("assisted" in result) throw new Error(result.assisted);
  expect(result.verdict.kind).toBe("article");
  expect(result.method).toBe("href");
  expect(result.required_consequence).toBe("download");
  expect(result.url).toBe(`https://pubs.acs.org${acsPDFPath}`);
  expect(result.target_ref?.selector).toBe(rule.selector);
  const previous = { document: globalThis.document, location: globalThis.location };
  Object.assign(globalThis, { document: page, location: new URL(acsURL) });
  try {
    expect(await executePlannedPageEffect(result, rule)).toEqual({
      ok: true,
      url: `https://pubs.acs.org${acsPDFPath}`,
    });
  } finally {
    Object.assign(globalThis, previous);
  }
});

test.skipIf(acsArticle === null)("ACS refuses a different requested DOI before download", () => {
  const page = parseHTML(readFileSync(fixturePath("acs", "success"), "utf8"), acsURL);
  const result = planExecution(page, acsSpec, { doi: "10.1021/acs.jcim.6c00482" }, { access_mode: "delegated" });
  expect(result.verdict.kind).toBe("wrong_work");
  if ("assisted" in result) throw new Error(result.assisted);
  expect(result.required_consequence).toBe("none");
  expect(result.url).toBeNull();
});

// Cochrane Library: captured 2026-08-24 from an authenticated review page
// (fixtures/cochrane/success.html). Every PDF affordance on the page — and
// citation_pdf_url — names /pdf/full, an HTML viewer wrapper, so the adapter
// builds the nested file the wrapper's iframe names instead.
const cochraneArticle = loadFixture("cochrane", "success");
test.skipIf(cochraneArticle === null)(
  "captured Cochrane review classifies through its full-review PDF affordance",
  () => {
    const spec = adapters.find((a) => a.id === "cochrane") as AdapterSpec;
    const verdict = classifyFixture(cochraneArticle as Document, spec);
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("cochrane");
  },
);

// The viewer wrapper is a real page a handoff can land on: 1.7 KB, one iframe,
// no citation metadata. Nothing there confirms the requested paper, so papio
// must stay assisted rather than treat the landing as an entitled article.
const cochraneViewer = loadFixture("cochrane", "drift");
test.skipIf(cochraneViewer === null)(
  "captured Cochrane PDF viewer wrapper stays assisted",
  () => {
    const spec = adapters.find((a) => a.id === "cochrane") as AdapterSpec;
    expect(classifyFixture(cochraneViewer as Document, spec).kind).toBe(
      "unknown",
    );
  },
);

test("cochrane stays unknown when only the abstract PDF link is offered", () => {
  const spec = adapters.find((a) => a.id === "cochrane") as AdapterSpec;
  const page = parseHTML(
    "<!doctype html><html><head>" +
      "<meta name='citation_doi' content='10.1002/14651858.CD013850.pub2'>" +
      "<meta name='citation_pdf_url' content='https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/full'>" +
      "</head><body><a class='download media pdf-link-abstract pdf-link' href='/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/abstract/en'>PDF</a></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

test("cochrane download builds the nested review file from the page URL", () => {
  const spec = adapters.find((a) => a.id === "cochrane") as AdapterSpec;
  const rule = spec.download as DownloadRule;
  expect(rule.method).toBe("url");
  const build = (href: string): string | null => {
    const m = href.match(new RegExp(rule.idPattern as string));
    if (!m) return null;
    return (rule.urlTemplate as string).replace(
      /\{(\d+|id)\}/g,
      (_, k: string) => m[k === "id" ? 1 : Number(k)] ?? "",
    );
  };
  const base = "https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2";
  const want = `${base}/pdf/CDSR/CD013850/CD013850.pdf`;
  expect(build(`${base}/full`)).toBe(want);
  expect(build(`${base}/abstract`)).toBe(want);
  expect(build(`${base}/pdf/full`)).toBe(want);
  expect(build(`${base}/pdf/full/en`)).toBe(want);
  // The live institutional hop landed on /full/fr, so a language segment on
  // any review route must still resolve to the same nested file.
  expect(build(`${base}/full/fr`)).toBe(want);
  expect(build(`${base}/full/es`)).toBe(want);
  expect(build(`${base}/full/zh_hant`)).toBe(want);
  expect(build(`${base}/abstract/en`)).toBe(want);
  // A first-publication review carries no .pubN suffix.
  expect(
    build("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD000146/full"),
  ).toBe(
    "https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD000146/pdf/CDSR/CD000146/CD000146.pdf",
  );
  // The abstract is a different document, and no other Wiley-hosted DOI
  // family shares this route.
  expect(build(`${base}/pdf/abstract/en`)).toBeNull();
  expect(
    build("https://www.cochranelibrary.com/cdsr/doi/10.1002/mar.21498/full"),
  ).toBeNull();
  expect(build(`${base}/pdf/CDSR/CD013850/CD013850.pdf`)).toBeNull();
});

// SAGE's View Options section signals entitled PDF access; its reader link is
// deliberately not treated as a file endpoint.
const sageArticle = loadFixture("sage", "success");
test.skipIf(sageArticle === null)(
  "captured sage article classifies via PDF/EPUB marker and derives its direct PDF URL",
  async () => {
    const spec = adapters.find((a) => a.id === "sage") as AdapterSpec;
    const verdict = classifyFixture(sageArticle as Document, spec);
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("sage");

    const rule = spec.download as DownloadRule;
    expect(rule.method).toBe("url");
    const href = "https://journals.sagepub.com/doi/full/10.1177/0018720814547570";
    const prev = { document: globalThis.document, location: globalThis.location };
    Object.assign(globalThis, { document: sageArticle, location: { href } });
    try {
      expect(
        await resolveDownloadURL(rule.selector, rule.idPattern ?? null, rule.urlTemplate ?? null, null),
      ).toBe("https://journals.sagepub.com/doi/pdf/10.1177/0018720814547570?download=true");
    } finally {
      Object.assign(globalThis, prev);
    }
  },
);

// An adapter declares ONE work-evidence contract, so a plan carries evidence
// for the DOI or the title and null for the other. The effect executor used to
// demand that EVERY requested identity re-validate, and its validator answers
// false for absent evidence — so a DOI-binding adapter driving a job that also
// carried a title refused its own download, silently, forever. Titles are the
// normal case (the resolver fills them in), and SAGE is DOI-binding, which is
// how job_012f55be2bbfe0abd0ce456e36 reached fifteen `entitled_landing`
// observations and an operator-solved CAPTCHA without one download attempt.
test.skipIf(!fixtureExists("sage", "success"))(
  "a DOI-binding adapter still downloads for a job that also carries a title",
  async () => {
    const href =
      "https://journals.sagepub.com/doi/10.1177/0018720814547570";
    const doc = parseHTML(
      readFileSync(fixturePath("sage", "success"), "utf8"),
      href,
    );
    const spec = adapters.find((a) => a.id === "sage") as AdapterSpec;
    const plan = planExecution(
      doc,
      spec,
      { doi: "10.1177/0018720814547570", title: "Trust in Automation" },
      { access_mode: "delegated" },
    ) as Plan;
    expect("assisted" in plan).toBe(false);
    expect(plan.verdict.kind).toBe("article");
    // The adapter binds the DOI only; the title is requested but unbound.
    expect(plan.expected_work.doi).not.toBeNull();
    expect(plan.expected_work.title).toBeNull();
    expect(plan.expected_work.requested_title).not.toBeNull();

    const prev = { document: globalThis.document, location: globalThis.location };
    Object.assign(globalThis, {
      document: doc,
      location: { href, origin: "https://journals.sagepub.com" },
    });
    try {
      expect(
        await executePlannedPageEffect(plan, spec.download as DownloadRule),
      ).toEqual({
        ok: true,
        url: "https://journals.sagepub.com/doi/pdf/10.1177/0018720814547570?download=true",
      });
    } finally {
      Object.assign(globalThis, prev);
    }
  },
);

// A text-mode work-evidence contract must survive the round trip into the
// effect executor. `workEvidenceFor` (plan.ts) emits `attribute: null` when the
// adapter reads the element's own text, and `executePlannedPageEffect`'s
// re-validation demanded a non-empty attribute string — so ProQuest, whose
// docview carries no citation meta tag and prints its title in
// `h1#documentTitle`, produced a bound plan that then refused itself with "the
// page's title evidence does not re-validate". Bound in the page, refused in
// the worker: the same class of defect as the SAGE case above, one layer later.
test.skipIf(!fixtureExists("proquest", "success"))(
  "a text-mode evidence contract re-validates in the effect executor",
  async () => {
    const href = "https://www.proquest.com/docview/1234567890";
    const doc = parseHTML(readFileSync(fixturePath("proquest", "success"), "utf8"), href);
    const spec = adapters.find((a) => a.id === "proquest") as AdapterSpec;
    const plan = planExecution(
      doc,
      spec,
      { title: "Trust in Automation: Designing for Appropriate Reliance" },
      { access_mode: "delegated" },
    ) as Plan;
    expect("assisted" in plan).toBe(false);
    expect(plan.verdict.kind).toBe("article");
    // Text mode: bound title, and no attribute recorded for it.
    expect(plan.expected_work.title).not.toBeNull();
    expect(plan.expected_work.title?.attribute ?? null).toBeNull();
    expect(plan.expected_work.doi).toBeNull();

    const prev = { document: globalThis.document, location: globalThis.location };
    Object.assign(globalThis, {
      document: doc,
      location: { href, origin: "https://www.proquest.com" },
    });
    try {
      const outcome = await executePlannedPageEffect(plan, spec.download as DownloadRule);
      expect(outcome).toEqual({
        ok: true,
        url: "https://media.proquest.com/media/hms/OBJ/wbSmS",
      });
    } finally {
      Object.assign(globalThis, prev);
    }
  },
);

// The effect executor re-reads the page title with its own copy of plan.ts's
// normalization, so a title it bound through inline tags must re-validate.
test("a page title with escaped inline tags re-validates in the effect executor", async () => {
  const href = "https://academic.oup.com/example/article/1/1/1/1";
  const doc = parseHTML(
    '<html><head><meta name="citation_title" content="&lt;i&gt;Escherichia coli&lt;/i&gt; growth"></head>' +
      '<body><a class="article-pdfLink" href="/article-pdf/1/1.pdf">PDF</a></body></html>',
    href,
  );
  const spec = adapters.find((a) => a.id === "oup") as AdapterSpec;
  const plan = planExecution(doc, spec, { title: "Escherichia coli growth" }, { access_mode: "delegated" }) as Plan;
  expect(plan.verdict.kind).toBe("article");
  const prev = { document: globalThis.document, location: globalThis.location };
  Object.assign(globalThis, { document: doc, location: { href, origin: "https://academic.oup.com" } });
  try {
    expect(await executePlannedPageEffect(plan, spec.download as DownloadRule))
      .toEqual({ ok: true, url: "https://academic.oup.com/article-pdf/1/1.pdf" });
  } finally {
    Object.assign(globalThis, prev);
  }
});

// THE defect behind "papio sees the article and never downloads it".
//
// `planExecution` runs in the page, its result is serialized back to the
// worker, and the worker serializes it into the effect injection.
// chrome.scripting's serialization DROPS null-valued properties, so a field the
// planner set to `null` reaches the executor ABSENT. Measured live 2026-08-22:
// the planner emits `{selector, shadow_selector: null, fingerprint,
// work_binding}` and the executor received `[fingerprint,selector,
// work_binding]`. Its authority checks compared against `null` exactly, so
// SAGE — whose target has no shadow selector, hence always null, hence always
// absent — was refused every single time.
//
// Nothing in-process could catch it: the harness and every other test build
// plan objects directly, where the nulls are still there. So this test models
// the boundary itself, the only way the defect is visible.
test.skipIf(!fixtureExists("sage", "success"))(
  "a plan that crossed a serialization boundary that dropped its nulls still downloads",
  async () => {
    const href = "https://journals.sagepub.com/doi/10.1177/0018720814547570";
    const doc = parseHTML(
      readFileSync(fixturePath("sage", "success"), "utf8"),
      href,
    );
    const spec = adapters.find((a) => a.id === "sage") as AdapterSpec;
    const planned = planExecution(
      doc,
      spec,
      { doi: "10.1177/0018720814547570", title: "Trust in Automation" },
      { access_mode: "delegated" },
    ) as Plan;
    expect(planned.effect_graph.primary_target?.shadow_selector).toBeNull();

    // Exactly what chrome.scripting does to it, twice over.
    const acrossTheBoundary = JSON.parse(
      JSON.stringify(planned, (_key, value) =>
        value === null ? undefined : value,
      ),
    ) as Plan;
    expect(
      "shadow_selector" in
        (acrossTheBoundary.effect_graph.primary_target ?? {}),
    ).toBe(false);

    const prev = { document: globalThis.document, location: globalThis.location };
    Object.assign(globalThis, {
      document: doc,
      location: { href, origin: "https://journals.sagepub.com" },
    });
    try {
      expect(
        await executePlannedPageEffect(
          acrossTheBoundary,
          spec.download as DownloadRule,
        ),
      ).toEqual({
        ok: true,
        url: "https://journals.sagepub.com/doi/pdf/10.1177/0018720814547570?download=true",
      });
    } finally {
      Object.assign(globalThis, prev);
    }
  },
);


test("packaged journal viewers resolve only their declared direct PDF endpoints", () => {
  expect(
    providerViewerPDFURL("https://journals.sagepub.com/doi/epdf/10.1177/0146167207301014"),
  ).toBe("https://journals.sagepub.com/doi/pdf/10.1177/0146167207301014?download=true");
  expect(
    providerViewerPDFURL("https://journals.sagepub.com/doi/epub/10.1177/14757257231222647"),
  ).toBe("https://journals.sagepub.com/doi/pdf/10.1177/14757257231222647?download=true");
  expect(
    providerViewerPDFURL("https://www.tandfonline.com/doi/epdf/10.1080/10705511.2018.1431046?needAccess=true"),
  ).toBe("https://www.tandfonline.com/doi/pdf/10.1080/10705511.2018.1431046?download=true");
  expect(
    providerViewerPDFURL("https://onlinelibrary.wiley.com/doi/epdf/10.1111/jcpp.13440"),
  ).toBe("https://onlinelibrary.wiley.com/doi/pdfdirect/10.1111/jcpp.13440?download=true");
  expect(
    providerViewerPDFURL("https://onlinelibrary.wiley.com/doi/pdfdirect/10.1111/rego.12568"),
  ).toBe("https://onlinelibrary.wiley.com/doi/pdfdirect/10.1111/rego.12568?download=true");
  expect(
    providerViewerPDFURL(
      "https://onlinelibrary.wiley.com/doi/pdfdirect/?next=/doi/10.1111/other",
    ),
  ).toBeUndefined();
  expect(
    providerViewerPDFURL(
      "https://onlinelibrary.wiley.com/doi/pdfdirect/#/doi/10.1111/other",
    ),
  ).toBeUndefined();
  // Cochrane's viewer prefix cannot name the route on its own, because the DOI
  // sits between it and /pdf/full — so the route pattern carries the boundary,
  // and the article page under the same prefix must not resolve as a viewer.
  expect(
    providerViewerPDFURL("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/full"),
  ).toBe("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/CDSR/CD013850/CD013850.pdf");
  expect(
    providerViewerPDFURL("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/full/en"),
  ).toBe("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/CDSR/CD013850/CD013850.pdf");
  expect(
    providerViewerPDFURL("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/full"),
  ).toBeUndefined();
  expect(
    providerViewerPDFURL("https://www.cochranelibrary.com/cdsr/doi/10.1002/14651858.CD013850.pub2/pdf/abstract/en"),
  ).toBeUndefined();
  expect(
    providerViewerPDFURL("https://journals.sagepub.com/doi/full/10.1177/0146167207301014"),
  ).toBeUndefined();
  expect(
    providerViewerPDFURL("https://attacker.example/doi/epdf/10.1177/0146167207301014"),
  ).toBeUndefined();
});
test("SAGE maps its captured reader link but refuses a mismatched article route", () => {
  const doc = parseHTML(readFileSync(fixturePath("sage", "success"), "utf8"),
    "https://journals.sagepub.com/doi/full/10.1177/0146167207301014");
  const reader = doc.querySelector<HTMLAnchorElement>("section.format--pdf_epub a")!;
  expect(providerViewerPDFURL(reader.href + "?source=article")).toBe(
    "https://journals.sagepub.com/doi/pdf/10.1177/0018720814547570?download=true",
  );
  expect(providerViewerPDFURL(reader.href + "/supplement")).toBeUndefined();
  const spec = adapters.find((a) => a.id === "sage")!;
  const result = planExecution(doc, spec, { doi: "10.1177/0018720814547570" }, { access_mode: "delegated" });
  expect(result).toMatchObject({ assisted: "declared route identity does not match page metadata" });
});

test("SAGE empty PDF landing resolves by route without claiming article evidence", () => {
  const url = "https://journals.sagepub.com/doi/pdf/10.1177/0146167207301014";
  const doc = parseHTML(readFileSync(fixturePath("sage", "drift"), "utf8"), url);
  expect(classifyFixture(doc, adapters.find((a) => a.id === "sage")!).kind).toBe("unknown");
  expect(providerViewerPDFURL(doc.URL + "?source=resolver")).toBe(url + "?download=true");
  expect(providerViewerPDFURL(url + "/supplement")).toBeUndefined();
  expect(providerViewerPDFURL(url.replace("10.1177", "10.1080"))).toBeUndefined();
});

test("SAGE offers sign-in, not a PDF or an institutional refusal, on the Get Access page", () => {
  const spec = adapters.find((a) => a.id === "sage")!;
  const doc = loadFixture("sage", "login-return")!;
  const plan = planExecution(doc, spec, { doi: "10.1177/0000000000000001" }, { access_mode: "delegated" });
  expect(plan).toMatchObject({
    verdict: { kind: "login" }, method: null, url: null, target_ref: null, required_consequence: "none",
  });
  expect(spec.federatedLogin).toBeUndefined();
  const link = doc.querySelector(".btn--institution-login")!;
  link.setAttribute("href", "/action/ssostart?source=article");
  expect(classifyFixture(doc, spec).kind).toBe("login");
  link.setAttribute("href", "/action/ssostart-other");
  expect(classifyFixture(doc, spec).kind).toBe("unknown");
});

test("SAGE requires an article denial and an enabled institutional control", () => {
  const spec = adapters.find((a) => a.id === "sage")!;
  for (const selector of ["meta[name='publication_doi']", ".meta-panel", ".denial-block__cta", ".btn--institution-login"]) {
    const doc = loadFixture("sage", "login-return")!;
    doc.querySelector(selector)!.remove();
    expect(classifyFixture(doc, spec).kind).toBe("unknown");
  }
  const denied = loadFixture("sage", "login-return")!;
  denied.body.insertAdjacentHTML("beforeend", '<section class="format--pdf_epub"></section>');
  expect(classifyFixture(denied, spec).kind).toBe("login");
  denied.querySelector(".btn--institution-login")!.setAttribute("aria-disabled", "true");
  expect(classifyFixture(denied, spec).kind).toBe("unknown");
});

test("sage stays unknown when its PDF/EPUB marker is absent", () => {
  const spec = adapters.find((a) => a.id === "sage") as AdapterSpec;
  const page = parseHTML(
    "<!doctype html><html><head><meta name='publication_doi' content='10.1177/0018720814547570'></head><body><a class='btn btn--pdf' href='/doi/reader/10.1177/0018720814547570'>View PDF/EPUB</a></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const europePMCArticle = loadFixture("europepmc", "success");
const europePMCDrift = loadFixture("europepmc", "drift");
test.skipIf(europePMCArticle === null || europePMCDrift === null)(
  "captured Europe PMC article classifies and the PDF shell stays unknown",
  () => {
    const spec = adapters.find((candidate) => candidate.id === "europepmc") as AdapterSpec;
    const article = europePMCArticle as Document;
    const verdict = classifyFixture(article, spec, {
      doi: "10.1073/pnas.2019053118",
    });
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("europepmc");
    expect(classifyFixture(europePMCDrift as Document, spec).kind).toBe(
      "unknown",
    );
  },
);

test.skipIf(!fixtureExists("europepmc", "success"))(
  "Europe PMC revalidates the requested DOI, route PMCID, and metadata before the URL effect",
  async () => {
    const href = "https://europepmc.org/article/PMC/8053968";
    const doc = parseHTML(
      readFileSync(fixturePath("europepmc", "success"), "utf8"),
      href,
    );
    const spec = adapters.find((candidate) => candidate.id === "europepmc") as AdapterSpec;
    const plan = planExecution(
      doc,
      spec,
      { doi: "10.1073/pnas.2019053118" },
      { access_mode: "delegated" },
    ) as Plan;
    expect("assisted" in plan).toBe(false);

    const prev = {
      document: globalThis.document,
      location: globalThis.location,
    };
    Object.assign(globalThis, {
      document: doc,
      location: { href, origin: "https://europepmc.org" },
    });
    try {
      expect(
        await executePlannedPageEffect(
          plan,
          spec.download as DownloadRule,
        ),
      ).toEqual({
        ok: true,
        url: "https://europepmc.org/api/getPdf?pmcid=PMC8053968",
      });

      Object.assign(globalThis, {
        location: {
          href: "https://europepmc.org/article/PMC/9999999",
          origin: "https://europepmc.org",
        },
      });
      expect(
        await executePlannedPageEffect(
          plan,
          spec.download as DownloadRule,
        ),
      ).toMatchObject({ ok: false });

      Object.assign(globalThis, {
        location: { href, origin: "https://europepmc.org" },
      });
      doc
        .querySelector("meta[name='citation_pmcid']")
        ?.setAttribute("content", "PMC9999999");
      expect(
        await executePlannedPageEffect(
          plan,
          spec.download as DownloadRule,
        ),
      ).toMatchObject({ ok: false });
    } finally {
      Object.assign(globalThis, prev);
    }
  },
);

const halArticle = loadFixture("hal", "success");
test.skipIf(halArticle === null)(
  "captured HAL record classifies as article through citation_pdf_url",
  () => {
    const spec = adapters.find((a) => a.id === "hal") as AdapterSpec;
    const verdict = classifyFixture(halArticle as Document, spec, { title: "Deep learning" });
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("hal");
    expect(spec.download?.method).toBe("meta");
  },
);

test("HAL records without a deposited document stay unknown", () => {
  const spec = adapters.find((a) => a.id === "hal") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='citation_title' content='Metadata-only record'>" +
      "<meta name='citation_doi' content='10.1000/no-file'></head></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const exLibrisPrimoNoEntitlement = loadFixture("exlibris-primo", "no-entitlement");
test.skipIf(exLibrisPrimoNoEntitlement === null)(
  "captured Ex Libris Alma resolver with no full text classifies as no entitlement",
  () => {
    const spec = adapters.find((a) => a.id === "exlibris-primo") as AdapterSpec;
    const verdict = classifyFixture(exLibrisPrimoNoEntitlement as Document, spec);
    expect(verdict.kind).toBe("no_entitlement");
    expect(verdict.adapter_id).toBe("exlibris-primo");
  },
);

test("Alma resolver boilerplate terms footer without the no-full-text marker stays unknown", () => {
  const spec = adapters.find((a) => a.id === "exlibris-primo") as AdapterSpec;
  const page = parseHTML(
    "<html><body><form name='uResolverViewItForm'><div id='repDataLong'></div>" +
      "<c id='showAllLine'>0 - 0 of 0</c><h1>Additional services</h1>" +
      "<a>By continuing, you agree to our access Terms and Policies</a></form></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const natureArticle = loadFixture("nature", "success");
test.skipIf(natureArticle === null)(
  "captured Nature OA article classifies on access metadata and its PDF control",
  () => {
    const spec = adapters.find((a) => a.id === "nature") as AdapterSpec;
    const verdict = classifyFixture(natureArticle as Document, spec);
    expect(verdict.kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const naturePaywall = loadFixture("nature", "no-entitlement");
test.skipIf(naturePaywall === null)(
  "captured Nature subscription preview is not mistaken for an article",
  () => {
    const spec = adapters.find((a) => a.id === "nature") as AdapterSpec;
    const verdict = classifyFixture(naturePaywall as Document, spec);
    expect(verdict.kind).toBe("no_entitlement");
    // The requested DOI binds the denial to this work, so it is reported as
    // no entitlement rather than drift.
    expect(classifyFixture(naturePaywall as Document, spec, { doi: "10.1038/nature14539" }).kind)
      .toBe("no_entitlement");
  },
);

// Nature renders the same download-pdf anchor three times: the sticky context
// bar, the in-article box and the sidebar. Adapter 0.1.0 selected all three,
// so every plan refused as "declared action target is not unique" (measured
// live 2026-09-23 on a PMID-only job). The news capture (success-news.html,
// captured as drift by 0.1.0 through the institutional route) is an entitled
// Nature news item: it has no citation_doi or citation_title, only
// dc.identifier, and its PDF control sits in the entitlement boxes.
const natureCases = [
  { scenario: "success", doi: "10.1038/s41467-025-67227-0" },
  { scenario: "success-news", doi: "10.1038/d41586-025-02495-w" },
] as const;
for (const { scenario, doi } of natureCases) {
  test(`captured Nature ${scenario} plans exactly one article PDF href for its DOI`, () => {
    const spec = adapters.find((a) => a.id === "nature") as AdapterSpec;
    const html = readFileSync(fixturePath("nature", scenario), "utf8");
    const origin = captureOrigin(html);
    if (origin === null) throw new Error(`nature ${scenario} capture has no origin`);
    expect(residualLeak(html)).toBeNull();
    const page = parseHTML(html, origin);
    const result = planExecution(page, spec, { doi }, { access_mode: "delegated" });
    if ("assisted" in result) throw new Error(result.assisted);
    expect(result.verdict.kind).toBe("article");
    expect(result.method).toBe("href");
    expect(result.url).toBe(`https://www.nature.com/articles/${doi.slice("10.1038/".length)}.pdf`);

    const other = planExecution(page, spec, { doi: "10.1038/s41591-024-03456-y" }, { access_mode: "delegated" });
    expect(other.verdict.kind).toBe("wrong_work");
    if ("assisted" in other) throw new Error(other.assisted);
    expect(other.url).toBeNull();

    const withoutAccess = page.cloneNode(true) as Document;
    withoutAccess.querySelector("meta[name='access']")?.setAttribute("content", "No");
    expect(classifyFixture(withoutAccess, spec).kind).not.toBe("article");
  });
}

const thiemeArticle = loadFixture("thieme", "success");
test.skipIf(thiemeArticle === null)(
  "captured Thieme full-text page classifies through rendered body and PDF anchor",
  () => {
    const spec = adapters.find((a) => a.id === "thieme") as AdapterSpec;
    const verdict = classifyFixture(thiemeArticle as Document, spec);
    expect(verdict.kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const thiemeAbstract = loadFixture("thieme", "drift");
test.skipIf(thiemeAbstract === null)(
  "captured Thieme abstract route stays assisted despite universal PDF metadata",
  () => {
    const spec = adapters.find((a) => a.id === "thieme") as AdapterSpec;
    expect(classifyFixture(thiemeAbstract as Document, spec).kind).toBe("unknown");
  },
);

const cambridgeArticle = loadFixture("cambridge", "success");
test.skipIf(cambridgeArticle === null)(
  "captured Cambridge journal article classifies through its action-bar PDF controls",
  () => {
    const spec = adapters.find((a) => a.id === "cambridge") as AdapterSpec;
    expect(classifyFixture(cambridgeArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

test("Cambridge selects Download when Save PDF also offers View", async () => {
  const spec = adapters.find((a) => a.id === "cambridge")!;
  const doc = parseHTML(readFileSync(fixturePath("cambridge", "success"), "utf8"),
    "https://www.cambridge.org/core/journals/global-sustainability/article/wellbeing-cost-of-carbon/TOKEN");
  const plan = planExecution(doc, spec, { doi: "10.1017/sus.2025.10042" }, { access_mode: "delegated" });
  if ("assisted" in plan) throw new Error(plan.assisted);
  const url = "https://www.cambridge.org/core/services/aop-cambridge-core/content/view/TOKEN/S2059479825100422a.pdf/wellbeing-cost-of-carbon.pdf";
  expect(plan.url).toBe(url);
  const prev = { document: globalThis.document, location: globalThis.location };
  Object.assign(globalThis, { document: doc, location: doc.location });
  try {
    expect(await executePlannedPageEffect(plan, spec.download!)).toEqual({ ok: true, url });
  } finally {
    Object.assign(globalThis, prev);
  }
});

const cambridgePaywall = loadFixture("cambridge", "no-entitlement");
test.skipIf(cambridgePaywall === null)(
  "captured Cambridge purchase wall wins despite citation_pdf_url metadata",
  () => {
    const spec = adapters.find((a) => a.id === "cambridge") as AdapterSpec;
    expect(classifyFixture(cambridgePaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

test("Cambridge book-shaped pages stay outside the journal adapter", () => {
  const spec = adapters.find((a) => a.id === "cambridge") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='citation_inbook_title' content='A book'>" +
      "</head><body><button data-test-id='buttonSavePDFOptions'></button>" +
      "<a href='/core/services/aop-cambridge-core/content/view/ID/book.pdf'>PDF</a></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

// Classification alone hid these routes: each capture classified as an article
// or a denial, but no plan for a real job (DOI and title) could bind it.
const publisherPlan = (provider: string, scenario: string, expected: { doi: string; title?: string }) => {
  const html = readFileSync(fixturePath(provider, scenario), "utf8");
  const doc = parseHTML(html, captureOrigin(html)!);
  const spec = adapters.find((a) => a.id === provider)!;
  return { doc, spec, plan: planExecution(doc, spec, expected, { access_mode: "delegated" }) };
};
for (const { provider, doi, title, method, url } of [
  {
    provider: "jamanetwork",
    doi: "10.1001/archgenpsychiatry.2010.116",
    title: "Pilot Study of Psilocybin Treatment for Anxiety in Patients With Advanced-Stage Cancer",
    method: "click",
    url: null,
  },
  {
    provider: "psycnet",
    doi: "10.1037/emo0001339",
    title: "Does empathy promote helping by activating altruistic motivation or concern about social evaluation? A direct replication of Fultz et al. (1986).",
    method: "href",
    url: "https://psycnet.apa.org/fulltext/2025-01080-001.pdf",
  },
  {
    provider: "emerald",
    doi: "10.1108/QEA-07-2024-0055",
    title: "Enhancing technological sustainability in academia: leveraging ChatGPT for teaching, learning and evaluation",
    method: "href",
    url: "https://www.emerald.com/insight/content/doi/10.1108/QEA-07-2024-0055/full/pdf",
  },
]) {
  test(`${provider} full-text capture executes its own PDF and refuses another work`, async () => {
    const { doc, spec, plan } = publisherPlan(provider, "success", { doi, title });
    if ("assisted" in plan) throw new Error(plan.assisted);
    expect(plan.verdict.kind).toBe("article");
    expect(plan.method as string | null).toBe(method);
    expect(plan.url?.split("?")[0]?.toLowerCase() ?? null).toBe(url?.toLowerCase() ?? null);

    let clicks = 0;
    doc.querySelector(spec.download!.selector)!.addEventListener("click", (event) => {
      event.preventDefault();
      clicks += 1;
    });
    const previous = { document: globalThis.document, location: globalThis.location, HTMLElement: globalThis.HTMLElement };
    Object.assign(globalThis, { document: doc, location: new URL(doc.URL), HTMLElement: doc.defaultView!.HTMLElement });
    try {
      const serialized = JSON.parse(JSON.stringify(plan, (_key, value) => value === null ? undefined : value));
      expect(await executePlannedPageEffect(serialized, spec.download!)).toMatchObject({ ok: true });
    } finally {
      Object.assign(globalThis, previous);
    }
    expect(clicks).toBe(method === "click" ? 1 : 0);

    const other = planExecution(doc, spec, { doi: `${doi}9` }, { access_mode: "delegated" });
    expect(other).toMatchObject({ verdict: { kind: "wrong_work" }, target_ref: null });
  });
}

for (const { provider, doi } of [
  { provider: "tandfonline", doi: "10.1080/0144929X.2019.1578828" },
  { provider: "emerald", doi: "10.1108/02640470410570802" },
  { provider: "psycnet", doi: "10.1037/fsh0000811" },
]) {
  test(`${provider} denial capture binds to the requested DOI only`, () => {
    const { doc, spec, plan } = publisherPlan(provider, "no-entitlement", { doi });
    expect(plan).toMatchObject({ verdict: { kind: "no_entitlement" }, target_ref: null });
    expect("assisted" in plan).toBe(false);
    expect(planExecution(doc, spec, { doi: `${doi}9` }, {}).verdict.kind).toBe("wrong_work");
  });
}

test("PsycNet refuses a citation that names a second DOI", () => {
  const { doc, spec } = publisherPlan("psycnet", "success", { doi: "10.1037/emo0001339" });
  doc.querySelector(".articleCitationText")!.append(" Correction: https://doi.org/10.1037/emo0009999");
  expect(planExecution(doc, spec, { doi: "10.1037/emo0009999" }, {})).toMatchObject({
    assisted: "declared work evidence does not match",
  });
});

test("ACM eReader and Wiley PDF wrapper landings resolve to the measured file endpoint", () => {
  const reader = loadFixture("acm", "success")!.querySelector("a.btn--eReader")!.getAttribute("href")!;
  expect(providerViewerPDFURL(`https://dl.acm.org${reader}`)).toBe(
    "https://dl.acm.org/doi/pdf/10.1145/3544548.3581058?download=true",
  );
  expect(providerViewerPDFURL(`https://dl.acm.org${reader}/supplement`)).toBeUndefined();
  expect(providerViewerPDFURL("https://dl.acm.org/doi/10.1145/3544548.3581058")).toBeUndefined();
  const wrapper = loadFixture("wiley", "success")!
    .querySelector("meta[name='citation_pdf_url']")!.getAttribute("content")!;
  expect(providerViewerPDFURL(wrapper)).toBe(
    "https://onlinelibrary.wiley.com/doi/pdfdirect/10.1002/mar.21498?download=true",
  );
  expect(providerViewerPDFURL("https://onlinelibrary.wiley.com/doi/10.1002/mar.21498")).toBeUndefined();
});

const emeraldArticle = loadFixture("emerald", "success");
test.skipIf(emeraldArticle === null)(
  "captured Emerald OA page classifies through its real PDF anchor",
  () => {
    const spec = adapters.find((a) => a.id === "emerald") as AdapterSpec;
    expect(classifyFixture(emeraldArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const emeraldPaywall = loadFixture("emerald", "no-entitlement");
test.skipIf(emeraldPaywall === null)(
  "captured Emerald No License turnaway classifies as no entitlement",
  () => {
    const spec = adapters.find((a) => a.id === "emerald") as AdapterSpec;
    expect(classifyFixture(emeraldPaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

const emeraldCurrent = loadFixture("emerald", "institutional");
test.skipIf(emeraldCurrent === null)(
  "captured Emerald current-platform page classifies through its migrated PDF anchor",
  () => {
    const spec = adapters.find((a) => a.id === "emerald") as AdapterSpec;
    const page = emeraldCurrent as Document;
    // The legacy Insight anchor is absent here: this page is only reachable
    // through the rule added for the migrated platform.
    expect(page.querySelector("a.intent_pdf_link")).toBeNull();
    expect(classifyFixture(page, spec).kind).toBe("article");
    // One download rule serves both platforms, so its union selector has to
    // resolve on each captured shape.
    expect(page.querySelector(spec.download?.selector as string)).not.toBeNull();
    expect(
      (emeraldArticle as Document).querySelector(spec.download?.selector as string),
    ).not.toBeNull();
  },
);

const tandfArticle = loadFixture("tandfonline", "success");
test.skipIf(tandfArticle === null)(
  "captured Taylor and Francis OA journal page classifies through its direct PDF control",
  () => {
    const spec = adapters.find((a) => a.id === "tandfonline") as AdapterSpec;
    expect(classifyFixture(tandfArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

test("Taylor and Francis maps the captured EPUB viewer to the same article PDF", () => {
  const link = tandfArticle!.querySelector("a.show-epub")!.getAttribute("href")!;
  const viewer = new URL(link, "https://www.tandfonline.com");
  expect(providerViewerPDFURL(viewer.href)).toBe(
    "https://www.tandfonline.com/doi/pdf/10.1080/08989621.2025.2575211?download=true",
  );
  expect(providerViewerPDFURL(viewer.href + "/supplement")).toBeUndefined();
});

test("Taylor and Francis preserves the direct PDF query and refuses a sibling DOI", () => {
  const spec = adapters.find((a) => a.id === "tandfonline")!;
  const doi = "10.1080/10400419.2003.9651404";
  const doc = parseHTML(readFileSync(fixturePath("tandfonline", "institutional"), "utf8"),
    `https://www.tandfonline.com/doi/abs/${doi}`);
  const link = doc.querySelector<HTMLAnchorElement>(spec.download!.selector)!;
  link.search = "?download=true";
  const plan = () => planExecution(doc, spec, { doi }, { access_mode: "delegated" });
  expect(plan()).toMatchObject({ url: `https://www.tandfonline.com/doi/pdf/${doi}?download=true` });
  link.href = "/doi/pdf/10.1080/08989621.2025.2575211";
  expect(plan()).toMatchObject({ assisted: "declared action target does not match the requested work" });
});

const tandfPaywall = loadFixture("tandfonline", "no-entitlement");
test.skipIf(tandfPaywall === null)(
  "captured Taylor and Francis Access Denial page classifies as no entitlement",
  () => {
    const spec = adapters.find((a) => a.id === "tandfonline") as AdapterSpec;
    expect(classifyFixture(tandfPaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

const tandfInstitutional = loadFixture("tandfonline", "institutional");
test.skipIf(tandfInstitutional === null)(
  "captured Taylor and Francis institutional page classifies on the full-access badge",
  () => {
    const spec = adapters.find((a) => a.id === "tandfonline") as AdapterSpec;
    const page = tandfInstitutional as Document;
    // This is the state papio exists to drive, and it is NOT open access: the
    // OA badge the rule used to require is absent while the entitled badge and
    // a working PDF control are both rendered.
    expect(page.querySelector(".accessLogo .access-icon.oa")).toBeNull();
    expect(page.querySelector(".accessLogo .access-icon.full")).not.toBeNull();
    expect(classifyFixture(page, spec).kind).toBe("article");
  },
);

test("Taylor and Francis still needs a rendered access badge, not just a PDF link", () => {
  const spec = adapters.find((a) => a.id === "tandfonline") as AdapterSpec;
  const page = parseHTML(
    "<html><body><div class='downloadPDFLink'>" +
      "<a class='show-pdf' href='https://www.tandfonline.com/doi/pdf/10.1080/x'>Download PDF</a>" +
      "</div></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const sciencedirectArticle = loadFixture("sciencedirect", "success");
test.skipIf(sciencedirectArticle === null)(
  "captured ScienceDirect article uses its primary PDF control despite the cookie overlay",
  () => {
    const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
    const page = sciencedirectArticle as Document;
    // The live page that exposed the production failure has no
    // citation_pdf_url and keeps OneTrust visible. Its article-specific access
    // bar link, not a related-paper PDF link, is the positive entitlement
    // signal and download source.
    expect(page.querySelector("meta[name='citation_pdf_url']")).toBeNull();
    expect(page.querySelector("#onetrust-banner-sdk")).not.toBeNull();
    expect(page.querySelector(spec.download?.selector as string)).not.toBeNull();
    expect(classifyFixture(page, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("click");
  },
);

// Mandatory reduced capture: retain its observed provenance and neutralized
// identity. It demonstrates a login layout, not entitlement or PDF acquisition.
for (const state of ["paired", "missing-purchase", "body-link-decoy", "purchase-disabled", "purchase-disabled-attribute", "remote-disabled", "remote-disabled-attribute", "missing-doi", "mixed-layout", "query", "article-wins"] as const) {
  test(`ScienceDirect captured accessbar login: ${state}`, () => {
    const spec = adapters.find((adapter) => adapter.id === "sciencedirect")!;
    const html = readFileSync(fixturePath("sciencedirect", "login-accessbar"), "utf8");
    if (state === "paired") expect(residualLeak(html)).toBeNull();
    const origin = captureOrigin(html);
    if (origin === null) throw new Error("ScienceDirect capture has no origin");
    const doc = parseHTML(html, origin);
    const purchase = doc.querySelector(".accessbar > ul > li.PurchasePDF > a")!;
    const remote = doc.querySelector(".accessbar > ul > li.RemoteAccess > a")!;
    expect(doc.querySelectorAll("a.RemoteAccessButton")).toHaveLength(2);
    expect(doc.querySelector(".access-options")).toBeNull();
    if (state === "missing-purchase") purchase.remove();
    if (state === "body-link-decoy") {
      remote.remove();
      expect(doc.querySelectorAll("a.RemoteAccessButton")).toHaveLength(1);
    }
    if (state === "purchase-disabled") purchase.setAttribute("aria-disabled", "true");
    if (state === "purchase-disabled-attribute") purchase.setAttribute("disabled", "");
    if (state === "remote-disabled") remote.setAttribute("aria-disabled", "true");
    if (state === "remote-disabled-attribute") remote.setAttribute("disabled", "");
    if (state === "missing-doi") doc.querySelector("meta[name='citation_doi']")!.remove();
    if (state === "mixed-layout") {
      const otherLayout = doc.createElement("div");
      otherLayout.className = "access-options";
      otherLayout.appendChild(remote);
      doc.body.appendChild(otherLayout);
    }
    if (state === "query") purchase.setAttribute("href", purchase.getAttribute("href")! + "?test=1");
    if (state === "article-wins") {
      // Regression mutation from the already captured entitled layout. This
      // coexistence case is synthetic and does not alter the observed fixture.
      const entitled = loadFixture("sciencedirect", "open-access");
      if (entitled === null) throw new Error("missing entitled ScienceDirect fixture");
      const ownPDF = entitled.querySelector(".accessbar .ViewPDF")!.cloneNode(true) as Element;
      ownPDF.querySelector("a")!.setAttribute("href", "/science/article/pii/S0000000000000000/pdf");
      doc.querySelector(".accessbar > ul")!.appendChild(ownPDF);
    }
    const plan = planExecution(doc, spec, { doi: "10.1016/example" }, { access_mode: "delegated" });
    expect("assisted" in plan).toBe(false);
    if ("assisted" in plan) throw new Error(plan.assisted);
    expect(plan.verdict.kind).toBe(state === "article-wins" ? "article" : state === "paired" || state === "query" ? "login" : "unknown");
    expect(plan.method).toBe(state === "article-wins" ? "click" : null);
    if (state !== "article-wins") {
      expect(plan.target_ref).toBeNull();
      expect(plan.effect_graph.primary_target).toBeNull();
      expect(plan.required_consequence).toBe("none");
    }
    expect(spec.federatedLogin).toBeUndefined();
    expect(spec.accountIdParam).toBeUndefined();
  });
}

const sciencedirectPaywall = loadFixture("sciencedirect", "no-entitlement");

test.skipIf(sciencedirectPaywall === null)(
  "the older ScienceDirect purchase wall still offers institutional sign-in",
  () => {
    const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
    const page = sciencedirectPaywall as Document;
    // The older fixture was labelled no-entitlement, but carries the same
    // institutional-access prompt as the 2026-09-19 landing.
    // Purchase availability alone cannot prove the institution lacks access.
    expect(page.querySelector("meta[name='citation_pdf_url']")).toBeNull();
    // Read the rule's own selector rather than a copy: a hardcoded duplicate
    // here kept asserting `[href$='/purchase']` after the spec moved to `*=`,
    // so the test would have gone on passing against a selector the adapter no
    // longer used.
    const wall = spec.classify.find((rule) => rule.kind === "login");
    const purchase = (wall?.all ?? []).find((s) => s.includes("/purchase"));
    expect(purchase).toBeDefined();
    expect(page.querySelector(purchase as string)).not.toBeNull();
    expect(classifyFixture(page, spec).kind).toBe("login");
  },
);

test("ScienceDirect institutional access stays sign-in pending without downloading", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  const page = loadFixture("sciencedirect", "login-return") as Document;
  const plan = planExecution(
    page,
    spec,
    { doi: "10.1016/j.chb.2016.04.041" },
    { access_mode: "delegated" },
  ) as Plan;
  expect("assisted" in plan).toBe(false);
  expect(plan.verdict.kind).toBe("login");
  expect(plan.target_ref).toBeNull();
  expect(plan.method).toBeNull();

  // A decorative sign-in link or a purchase option alone does not prove
  // either an authentication wall or institutional non-entitlement.
  for (const control of [...page.querySelectorAll(".RemoteAccessButton")])
    control.remove();
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

test("an entitled ScienceDirect page still wins over the purchase-wall rule", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='citation_title' content='A paper'>" +
      "<meta name='citation_doi' content='10.1016/example'></head>" +
      "<body><div class='accessbar'><ul>" +
      "<li class='ViewPDF'><a class='accessbar-utility-link' href='/science/article/pii/S1/pdfft'>View PDF</a></li>" +
      "</ul></div>" +
      "<div class='access-options'><a class='accessbar-utility-link' aria-label='Purchase PDF' href='/getaccess/pii/S1/purchase'>Purchase PDF</a>" +
      "<a class='RemoteAccessButton' aria-disabled='false' href='https://auth.elsevier.com/ShibAuth/institutionLogin'>Institutional access</a></div></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("article");
});

test("ScienceDirect purchase-like links outside an identified article fail closed", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  for (const page of [
    parseHTML(
      "<html><head><meta name='citation_doi' content='10.1016/example'></head>" +
        "<body><a class='accessbar-utility-link' aria-label='Purchase PDF' href='/getaccess/pii/S1/purchase'>Purchase PDF</a></body></html>",
    ),
    parseHTML(
      "<html><body><div class='access-options'>" +
        "<a class='accessbar-utility-link' aria-label='Purchase PDF' href='/getaccess/pii/S1/purchase'>Purchase PDF</a>" +
        "</div></body></html>",
    ),
  ]) {
    expect(classifyFixture(page, spec).kind).toBe("unknown");
  }
});

const sciencedirectOpenAccess = loadFixture("sciencedirect", "open-access");
test.skipIf(sciencedirectOpenAccess === null)(
  "captured open-access ScienceDirect article routes on its own /pdf control",
  () => {
    const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
    const page = sciencedirectOpenAccess as Document;
    // Measured live 2026-08-26. This entitled page carries NO `/pdfft` for its
    // own paper: the enabled access-bar control is `/pdfft`-free and ends in
    // `/pdf`. The rule used to require `/pdfft`, so this classified `unknown`
    // and every open-access ScienceDirect paper stayed hand-assisted.
    const own = "S1877042814012683";
    expect(page.querySelector(`a[href='/science/article/pii/${own}/pdfft']`)).toBeNull();
    const control = page.querySelector(spec.download?.selector as string);
    expect(control?.getAttribute("href")).toBe(`/science/article/pii/${own}/pdf`);
    expect(control?.getAttribute("aria-disabled")).toBe("false");
    expect(classifyFixture(page, spec).kind).toBe("article");
  },
);

test.skipIf(sciencedirectOpenAccess === null)(
  "recommended-article PDF links are never the ScienceDirect download target",
  () => {
    const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
    const page = sciencedirectOpenAccess as Document;
    // The only `/pdfft` hrefs on this page belong to three RECOMMENDED sibling
    // articles. Accepting a bare `/pdf` path is safe solely because the
    // selector stays scoped to `.accessbar .ViewPDF >`; widening it would file
    // a different paper under this citation, the worst outcome papio has.
    const siblings = [...page.querySelectorAll("a[href*='/pdfft']")];
    expect(siblings.length).toBeGreaterThan(0);
    for (const sibling of siblings) {
      expect(sibling.getAttribute("href")).not.toContain("S1877042814012683");
      expect(sibling.matches(spec.download?.selector as string)).toBe(false);
    }
  },
);

const sciencedirectSubscription = loadFixture("sciencedirect", "subscription");
test.skipIf(sciencedirectSubscription === null)(
  "an entitled ScienceDirect page with no access bar still classifies",
  () => {
    const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
    const page = sciencedirectSubscription as Document;
    // Captured 2026-08-24 from an entitled subscription article
    // (pii/S0747563216303168). This layout has NO `.accessbar` container and no
    // `.ViewPDF` anywhere: the enabled control sits in the article's own
    // content-actions region. Every other ScienceDirect fixture is the
    // access-bar layout, so an access-bar-only rule read this page — 261 KB,
    // fully rendered, control enabled — as a changed provider.
    expect(page.querySelectorAll(".accessbar .ViewPDF")).toHaveLength(0);
    const control = page.querySelector(spec.download?.selector as string);
    expect(control?.getAttribute("aria-disabled")).toBe("false");
    expect(control?.getAttribute("href")).toContain("S0747563216303168");
    expect(classifyFixture(page, spec).kind).toBe("article");
  },
);

test.skipIf(sciencedirectSubscription === null)(
  "no-access-bar layout still refuses every recommended sibling",
  () => {
    const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
    const page = sciencedirectSubscription as Document;
    // This page carries many sibling `/pdfft` hrefs. The content-actions scope
    // is what keeps them unreachable, exactly as `.accessbar .ViewPDF >` does
    // for the other layout; widening either would file the wrong paper.
    const siblings = [...page.querySelectorAll("a[href*='/pdf']")].filter(
      (a) => !(a.getAttribute("href") ?? "").includes("S0747563216303168"),
    );
    expect(siblings.length).toBeGreaterThan(0);
    for (const sibling of siblings) {
      expect(sibling.matches(spec.download?.selector as string)).toBe(false);
    }
  },
);

test("each ScienceDirect article scope admits at most one control per page", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  const rule = spec.classify.find((r) => r.kind === "article");
  // Two layouts means two selectors, and the guarantee that makes `*='/pdf'`
  // safe is per-scope singularity. Assert it on every fixture rather than
  // trusting that a future third layout keeps the property.
  for (const name of ["success", "open-access", "subscription", "no-entitlement"]) {
    const page = loadFixture("sciencedirect", name);
    if (page === null) continue;
    for (const selector of rule?.any ?? []) {
      expect(page.querySelectorAll(selector).length).toBeLessThanOrEqual(1);
    }
  }
});

test("a sibling sharing the control's own class is still out of scope", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  // Today's recommended-article anchors are `anchor anchor-primary`, so the
  // class alone happens to be sufficient and dropping the container scope
  // breaks no fixture. That makes the scope defensive but unpinned, which is
  // how a later widening would pass review: if ScienceDirect ever reuses
  // `accessbar-utility-link` on a related item, an unscoped rule downloads a
  // different paper under this citation. Pin the container, not the class.
  const own = "S0747563216303168";
  const other = "S0000000000000001";
  const page = parseHTML(
    "<html><head><meta name='citation_title' content='A paper'>" +
      "<meta name='citation_doi' content='10.1016/example'></head><body>" +
      "<div class='content-details-actions'><div class='content-actions'>" +
      `<a class='accessbar-utility-link' aria-disabled='false' href='/science/article/pii/${own}/pdfft'>View PDF</a>` +
      "</div></div>" +
      "<div class='RelatedContentPanelItem'><div class='buttons'>" +
      `<a class='accessbar-utility-link' aria-disabled='false' href='/science/article/pii/${other}/pdfft'>View PDF</a>` +
      "</div></div></body></html>",
  );
  const hits = [...page.querySelectorAll(spec.download?.selector as string)];
  expect(hits).toHaveLength(1);
  expect(hits[0]?.getAttribute("href")).toContain(own);
  expect(classifyFixture(page, spec).kind).toBe("article");
});

// Measured live 2026-08-30 in a scratch Chrome against the SAME open-access
// article the fixture above was captured from (S1877042814012683), fully
// painted, no institutional session. The access-bar control's real href is
//   /science/article/pii/S1877042814012683/pdf?md5=<32 hex>&pid=<pii>-main.pdf
// `sanitizeFixture` strips that query, so the fixture's href ends in `/pdf`
// and every fixture-backed test above passes while the live page misses:
// `[href$='/pdf']` cannot survive a query string, and this article's own route
// is `/pdf`, never `/pdfft`. That divergence is why 20 of the operator's
// `ui_changed` outcomes came from a page that had rendered perfectly.
const sdLiveOwnHref =
  "/science/article/pii/S1877042814012683/pdf" +
  "?md5=796ece6edaffa7ef8192ecc309b50f9d&pid=1-s2.0-S1877042814012683-main.pdf";
const sdLiveSiblingHref =
  "/science/article/pii/S1877042814011513/pdfft" +
  "?md5=6e6fef30257b3cab8e07b1c9ee1f431b&pid=1-s2.0-S1877042814011513-main.pdf";
const sciencedirectLivePage = (): Document =>
  parseHTML(
    "<html><head><meta name='citation_title' content='A paper'>" +
      "<meta name='citation_doi' content='10.1016/j.sbspro.2014.01.1251'></head>" +
      "<body><div class='accessbar-sticky'><div><div class='accessbar'><ul>" +
      `<li class='ViewPDF'><a class='link-button accessbar-utility-component accessbar-utility-link' target='_blank' aria-label='View PDF. Opens in a new window.' aria-disabled='false' href='${sdLiveOwnHref}'>View PDF</a></li>` +
      "</ul></div></div></div>" +
      "<div class='RelatedContentPanelItem u-display-block'><div class='buttons'>" +
      `<a class='anchor anchor-primary' href='${sdLiveSiblingHref}'>View PDF</a>` +
      "</div></div></body></html>",
  );

test("a live ScienceDirect access-bar href carrying its query still classifies", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  expect(classifyFixture(sciencedirectLivePage(), spec).kind).toBe("article");
});

test("the ScienceDirect download control resolves through the query string", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  const control = sciencedirectLivePage().querySelector(
    spec.download?.selector as string,
  );
  // The control, not a recommended sibling: an href-shape fix that widened the
  // scope would file a different paper under this citation.
  expect(control?.getAttribute("href")).toBe(sdLiveOwnHref);
});

test("a recommended sibling's queried /pdfft href is still never the target", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  const page = sciencedirectLivePage();
  const sibling = page.querySelector(`a[href='${sdLiveSiblingHref}']`);
  expect(sibling).not.toBeNull();
  expect(sibling?.matches(spec.download?.selector as string)).toBe(false);
});

test("an unpainted ScienceDirect access bar refuses to classify as article", () => {
  const spec = adapters.find((a) => a.id === "sciencedirect") as AdapterSpec;
  // The hidden-window signature: the control exists but carries no href and is
  // disabled. This must stay `unknown` however tolerant the href match becomes,
  // or `requiresVisible` would stop meaning anything.
  const page = parseHTML(
    "<html><head><meta name='citation_title' content='A paper'>" +
      "<meta name='citation_doi' content='10.1016/example'></head>" +
      "<body><div class='accessbar'><ul><li class='ViewPDF'>" +
      "<a class='accessbar-utility-link' aria-label='View PDF. Opens in a new window.' aria-disabled='true'>View PDF</a>" +
      "</li></ul></div></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

test("Taylor and Francis book metadata is outside the journal adapter host scope", () => {
  const spec = adapters.find((a) => a.id === "tandfonline") as AdapterSpec;
  expect(spec.hosts).not.toContain("taylorfrancis.com");
});

const psycnetArticle = loadFixture("psycnet", "success");
test.skipIf(psycnetArticle === null)(
  "captured PsycNet full-text page classifies through its rendered PDF control",
  () => {
    const spec = adapters.find((a) => a.id === "psycnet") as AdapterSpec;
    expect(classifyFixture(psycnetArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const psycnetPaywall = loadFixture("psycnet", "no-entitlement");
test.skipIf(psycnetPaywall === null)(
  "captured PsycNet record with Get Access classifies as no entitlement",
  () => {
    const spec = adapters.find((a) => a.id === "psycnet") as AdapterSpec;
    expect(classifyFixture(psycnetPaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

for (const [scenario, title] of [
  ["success", "Variable Importance Without Impossible Data"],
  ["marker-only", "Motivational Interviewing"],
] as const) {
  test(`Annual Reviews ${scenario} capture plans its PDF control for the requested work`, () => {
    const spec = adapters.find((a) => a.id === "annualreviews") as AdapterSpec;
    const page = loadFixture("annualreviews", scenario)!;
    const result = planExecution(page, spec, { title }, {});
    expect("assisted" in result).toBe(false);
    if ("assisted" in result) throw new Error(result.assisted);
    expect(result.method).toBe("post");
    expect(result.url).toContain(".pdf");
  });
}

test("Annual Reviews clicks a serialized plan once and refuses changed work evidence", async () => {
  const href = "https://www.annualreviews.org/content/journals/10.1146/annurev.clinpsy.1.102803.143833";
  const page = parseHTML(readFileSync(fixturePath("annualreviews", "marker-only"), "utf8"), href);
  // Keep the original serialization regression for click adapters even after
  // Annual Reviews moves to its empty POST endpoint.
  const packaged = adapters.find((a) => a.id === "annualreviews") as AdapterSpec;
  const spec: AdapterSpec = { ...packaged, download: {
    ...packaged.download!, method: "click",
    selector: "form.ft-download-content__form--pdf a[aria-label='Download PDF']",
  } };
  const planned = planExecution(
    page,
    spec,
    { doi: "10.1146/annurev.clinpsy.1.102803.143833", title: "Motivational Interviewing" },
    { access_mode: "delegated" },
  );
  if ("assisted" in planned) throw new Error(planned.assisted);
  const serialized = JSON.parse(
    JSON.stringify(planned, (_key, value) => value === null ? undefined : value),
  ) as Plan;
  let clicks = 0;
  page.querySelector(planned.target_ref!.selector)!.addEventListener("click", (event) => {
    event.preventDefault();
    clicks += 1;
  });
  const previous = {
    document: globalThis.document,
    location: globalThis.location,
    HTMLElement: globalThis.HTMLElement,
  };
  Object.assign(globalThis, {
    document: page,
    location: new URL(href),
    HTMLElement: page.defaultView!.HTMLElement,
  });
  try {
    expect(await executePlannedPageEffect(serialized, spec.download as DownloadRule)).toEqual({ ok: true });
    expect(clicks).toBe(1);
    page.querySelector("meta[name='citation_title']")!.setAttribute("content", "A different paper");
    expect(await executePlannedPageEffect(serialized, spec.download as DownloadRule)).toMatchObject({ ok: false });
    expect(clicks).toBe(1);
  } finally {
    Object.assign(globalThis, previous);
  }
});

test("Annual Reviews refuses a different requested work despite a valid PDF control", () => {
  const spec = adapters.find((a) => a.id === "annualreviews") as AdapterSpec;
  const page = loadFixture("annualreviews", "marker-only")!;
  const result = planExecution(page, spec, { title: "An unrelated review of statistical methods" }, {});
  expect("assisted" in result || result.required_consequence === "none").toBe(true);
});

test("Annual Reviews PDF controls without the OA marker stay assisted", () => {
  const spec = adapters.find((a) => a.id === "annualreviews") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='citation_title' content='Closed review'></head>" +
      "<body><div id='html_fulltext'></div>" +
      "<form class='ft-download-content__form--pdf'><a aria-label='Download PDF'></a></form></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const oupArticle = loadFixture("oup", "success");
test("Oxford's entitled chapter plans its rendered chapter PDF after sign-in", () => {
  const spec = adapters.find(a => a.id === "oup")!;
  const html = readFileSync(fixturePath("oup", "chapter"), "utf8");
  const page = parseHTML(html, captureOrigin(html)!);
  const expected = { title: "Example chapter on brainwave recordings" };
  const plan = planExecution(page, spec, expected, {});
  expect("assisted" in plan).toBe(false);
  if ("assisted" in plan) throw new Error(plan.assisted);
  expect(plan.verdict.kind).toBe("article");
  expect(plan.url).toBe("https://academic.oup.com/edited-volume/12345/chapter/987654321/chapter-ag-pdf/12345678/TOKEN.ag.pdf");

  // Metadata alone cannot establish access, and unrelated PDF actions cannot
  // broaden the adapter beyond the captured chapter and journal endpoints.
  page.querySelector("a")!.setAttribute("href", "/edited-volume/12345/preview.pdf");
  expect(classifyFixture(page, spec, expected).kind).toBe("unknown");
  page.querySelector("a")!.remove();
  expect(classifyFixture(page, spec, expected).kind).toBe("unknown");

  const wrong = planExecution(parseHTML(html, captureOrigin(html)!), spec,
    { title: "A different chapter about ocean currents" }, {});
  expect(wrong.verdict.kind).toBe("wrong_work");
});
test("Oxford's captured chapter wall requires sign-in despite PDF metadata", () => {
  const spec = adapters.find(a => a.id === "oup")!;
  const page = loadFixture("oup", "login-return")!;
  const result = planExecution(page, spec, { title: "ERP Components: The Ups and Downs of Brainwave Recordings" }, {});
  expect("assisted" in result).toBe(false);
  if ("assisted" in result) throw new Error(result.assisted);
  expect(result.verdict.kind).toBe("login");
  expect(result.required_consequence).toBe("none");
  expect(result.url).toBeNull();
  // A header sign-in link by itself must not wall an entitled journal page.
  const article = loadFixture("oup", "success")!;
  article.body.appendChild(page.querySelector("a")!.cloneNode(true));
  expect(classifyFixture(article, spec).kind).toBe("article");
});
test.skipIf(oupArticle === null)(
  "captured Oxford Academic OA article classifies through its PDF action",
  () => {
    const spec = adapters.find((a) => a.id === "oup") as AdapterSpec;
    expect(classifyFixture(oupArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const oupPaywall = loadFixture("oup", "no-entitlement");
test.skipIf(oupPaywall === null)(
  "captured Oxford Academic abstract paywall classifies as no entitlement",
  () => {
    const spec = adapters.find((a) => a.id === "oup") as AdapterSpec;
    expect(classifyFixture(oupPaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

const mitPressArticle = loadFixture("mitpress", "success");
test.skipIf(mitPressArticle === null)(
  "captured MIT Press OA article classifies through its PDF action",
  () => {
    const spec = adapters.find((a) => a.id === "mitpress") as AdapterSpec;
    expect(classifyFixture(mitPressArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const mitPressPaywall = loadFixture("mitpress", "no-entitlement");
test.skipIf(mitPressPaywall === null)(
  "captured MIT Press purchase wall classifies as no entitlement",
  () => {
    const spec = adapters.find((a) => a.id === "mitpress") as AdapterSpec;
    expect(classifyFixture(mitPressPaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

const bmjArticle = loadFixture("bmj", "success");
test.skipIf(bmjArticle === null)(
  "captured BMJ Open article classifies through its explicit OA PDF action",
  () => {
    const spec = adapters.find((a) => a.id === "bmj") as AdapterSpec;
    expect(classifyFixture(bmjArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

test("BMJ PDF metadata without explicit open access stays assisted", () => {
  const spec = adapters.find((a) => a.id === "bmj") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='citation_doi' content='10.1136/closed'>" +
      "<meta name='citation_pdf_url' content='https://bmj.com/content/closed.full.pdf'></head>" +
      "<body><a class='article-pdf-download' href='/content/closed.full.pdf'>PDF</a></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const psychiatryArticle = loadFixture("psychiatryonline", "success");
test.skipIf(psychiatryArticle === null)(
  "captured PsychiatryOnline full-access article classifies through its PDF action",
  () => {
    const spec = adapters.find((a) => a.id === "psychiatryonline") as AdapterSpec;
    expect(classifyFixture(psychiatryArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("href");
  },
);

const psychiatryPaywall = loadFixture("psychiatryonline", "no-entitlement");
test.skipIf(psychiatryPaywall === null)(
  "captured PsychiatryOnline no-access article overrides its PDF-shaped link",
  () => {
    const spec = adapters.find((a) => a.id === "psychiatryonline") as AdapterSpec;
    expect(classifyFixture(psychiatryPaywall as Document, spec).kind).toBe("no_entitlement");
  },
);

// Science: captured 2026-09-23 through the provider's own institutional
// sign-in entry (/action/ssostart), which returned to the entitled article.
// The institution's resolver sends Science titles to the journal archive
// (/loi/science, drift.html) instead, which must never classify.
function sciencePage(scenario: "success" | "drift"): Document {
  const html = readFileSync(fixturePath("science", scenario), "utf8");
  expect(residualLeak(html)).toBeNull();
  const origin = captureOrigin(html);
  if (origin === null) throw new Error(`science ${scenario} capture has no origin`);
  return parseHTML(html, origin);
}
const scienceDOI = "10.1126/science.adz4433";

test("captured Science full-access article plans its own DOI's PDF href", () => {
  const spec = adapters.find((a) => a.id === "science") as AdapterSpec;
  const result = planExecution(sciencePage("success"), spec, { doi: scienceDOI }, { access_mode: "delegated" });
  if ("assisted" in result) throw new Error(result.assisted);
  expect(result.verdict.kind).toBe("article");
  expect(result.method).toBe("href");
  expect(result.url).toBe(`https://www.science.org/doi/pdf/${scienceDOI}`);
});

test("Science refuses a different DOI, a denied page and the journal archive", () => {
  const spec = adapters.find((a) => a.id === "science") as AdapterSpec;
  const other = planExecution(sciencePage("success"), spec, { doi: "10.1126/science.aeg8766" }, { access_mode: "delegated" });
  expect(other.verdict.kind).toBe("wrong_work");
  if ("assisted" in other) throw new Error(other.assisted);
  expect(other.url).toBeNull();

  // Atypon can render the PDF anchor without access; the access state decides.
  const denied = sciencePage("success");
  denied.querySelector("[data-article-access='full']")?.setAttribute("data-article-access", "no");
  expect(classifyFixture(denied, spec, { doi: scienceDOI }).kind).toBe("unknown");

  // A PDF anchor for another DOI never becomes this work's download.
  const foreign = sciencePage("success");
  foreign.querySelector("a#downloadPdfUrl")?.setAttribute("href", "/doi/pdf/10.1126/science.aeg8766");
  expect("assisted" in planExecution(foreign, spec, { doi: scienceDOI }, { access_mode: "delegated" })).toBe(true);

  expect(classifyFixture(sciencePage("drift"), spec, { doi: scienceDOI }).kind).toBe("unknown");
});

const jamaArticle = loadFixture("jamanetwork", "success");
test.skipIf(jamaArticle === null)(
  "captured free JAMA article classifies through its access-checked PDF control",
  () => {
    const spec = adapters.find((a) => a.id === "jamanetwork") as AdapterSpec;
    expect(classifyFixture(jamaArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("click");
  },
);

test("JAMA clicks only the institutional full-text PDF and revalidates the citation", async () => {
  const { doc, spec, plan } = publisherPlan("jamanetwork", "institutional", {
    doi: "10.1001/example.2026.1234", title: "Example Study of Reading Habits",
  });
  if ("assisted" in plan) throw new Error(plan.assisted);
  expect(plan).toMatchObject({ verdict: { kind: "article" }, method: "click", required_consequence: "download" });
  const clicked: Element[] = [];
  doc.addEventListener("click", event => {
    event.preventDefault();
    clicked.push(event.target as Element);
  });
  const previous = { document: globalThis.document, location: globalThis.location, HTMLElement: globalThis.HTMLElement };
  Object.assign(globalThis, { document: doc, location: new URL(doc.URL), HTMLElement: doc.defaultView!.HTMLElement });
  try {
    const serialized = JSON.parse(JSON.stringify(plan, (_key, value) => value === null ? undefined : value));
    expect(await executePlannedPageEffect(serialized, spec.download!)).toMatchObject({ ok: true });
    expect(clicked).toHaveLength(1);
    expect(clicked[0]).toBe(doc.querySelector("a.article--full-text.js-pdfaccess")!);
    const banner = doc.querySelector(".auth--inst")!;
    const label = banner.textContent;
    banner.textContent = "Access Provided by Another Library";
    expect(await executePlannedPageEffect(serialized, spec.download!)).toMatchObject({ ok: false });
    banner.textContent = label;
    doc.querySelector("meta[name='citation_pdf_url']")!.setAttribute("content", "/other.pdf");
    expect(await executePlannedPageEffect(serialized, spec.download!)).toMatchObject({ ok: false });
    expect(clicked).toHaveLength(1);
  } finally {
    Object.assign(globalThis, previous);
  }
});

for (const [reason, mutate] of [
  ["no banner", (doc) => doc.querySelector(".auth--inst")!.remove()],
  ["an empty banner", (doc) => doc.querySelector(".auth--inst")!.replaceChildren()],
  ["a second banner", (doc) => doc.querySelector("header")!.append(doc.querySelector(".auth--inst")!.cloneNode(true))],
  ["a different article route", (doc) => doc.defaultView!.history.replaceState(null, "", "/journals/example/fullarticle/1234568")],
  ["a changed base origin", (doc) => doc.head.insertAdjacentHTML("beforeend", '<base href="https://other.example/">')],
  ["a different access check", (_doc, link) => link.setAttribute("data-ajax-url", "/Content/Other")],
  ["a body-only banner", (doc) => doc.body.append(doc.querySelector(".auth--inst")!)],
  ["a hidden banner", (doc) => doc.querySelector("header")!.setAttribute("hidden", "")],
  ["no full text", (doc) => doc.querySelector(".article-full-text")!.remove()],
  ["access denied", (doc) => doc.querySelector(".article-full-text")!.setAttribute("data-userhasaccess", "False")],
  ["conflicting access", (doc) => doc.body.insertAdjacentHTML("beforeend", '<div data-userhasaccess="False"></div>')],
  ["only the navigation PDF", (_doc, link) => link.remove()],
  ["a banner alone", (doc, link) => {
    link.remove();
    doc.querySelector("meta[name='citation_pdf_url']")!.remove();
  }],
  ["both toolbar and full-text controls", (doc) => doc.body.insertAdjacentHTML("beforeend",
    '<div class="toolbar-pdf-wrap"><a id="pdf-link" class="pdfaccess" data-article-url="/other.pdf" ' +
    'data-ajax-url="/Content/CheckPdfAccess">PDF</a></div>')],
  ["a disabled link", (_doc, link) => link.setAttribute("aria-disabled", "true")],
  ["a hidden link", (_doc, link) => link.setAttribute("hidden", "")],
  ["a second control", (doc, link) => doc.body.append(link.cloneNode(true))],
  ["a different control ID", (_doc, link) => link.setAttribute("data-article-id", "12345678")],
  ["an absent href", (_doc, link) => link.removeAttribute("href")],
  ["a script-only href", (_doc, link) => link.setAttribute("href", "javascript:void(0)")],
  ["a mismatched href", (_doc, link) => link.setAttribute("href", "/journals/example/articlepdf/1234567/other.pdf")],
  ["an absent access URL", (_doc, link) => link.removeAttribute("data-article-url")],
  ["a mismatched access URL", (_doc, link) => link.setAttribute("data-article-url", link.getAttribute("href") + "?other")],
  ["no citation PDF", (doc) => doc.querySelector("meta[name='citation_pdf_url']")!.remove()],
  ["a second citation PDF", (doc) => doc.head.append(doc.querySelector("meta[name='citation_pdf_url']")!.cloneNode())],
  ["a mismatched citation PDF", (doc) => doc.querySelector("meta[name='citation_pdf_url']")!.setAttribute("content", "/other.pdf")],
] satisfies [string, (doc: Document, link: Element) => void][]) {
  test(`JAMA refuses the institutional layout with ${reason} before planning or clicking`, async () => {
    const expected = { doi: "10.1001/example.2026.1234" };
    const { doc, spec, plan } = publisherPlan("jamanetwork", "institutional", expected);
    if ("assisted" in plan) throw new Error(plan.assisted);
    const serialized = JSON.parse(JSON.stringify(plan, (_key, value) => value === null ? undefined : value));
    mutate(doc, doc.querySelector("a.article--full-text")!);
    expect(planExecution(doc, spec, expected, { access_mode: "delegated" })).toHaveProperty("assisted");
    let clicks = 0;
    doc.addEventListener("click", event => {
      event.preventDefault();
      clicks++;
    });
    const previous = { document: globalThis.document, location: globalThis.location, HTMLElement: globalThis.HTMLElement };
    Object.assign(globalThis, { document: doc, location: new URL(doc.URL), HTMLElement: doc.defaultView!.HTMLElement });
    try {
      expect(await executePlannedPageEffect(serialized, spec.download!)).toMatchObject({ ok: false });
      expect(clicks).toBe(0);
    } finally {
      Object.assign(globalThis, previous);
    }
  });
}

test("legacy JAMA PDF controls without a Free or Open Access marker stay assisted", () => {
  const spec = adapters.find((a) => a.id === "jamanetwork") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='citation_doi' content='10.1001/closed'></head>" +
      "<body><div class='article-full-text' data-userhasaccess='True'></div>" +
      "<div class='toolbar-pdf-wrap'><a id='pdf-link' class='pdfaccess' data-article-url='/article.pdf' " +
      "data-ajax-url='/Content/CheckPdfAccess'>PDF</a></div></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

const lwwArticle = loadFixture("lww", "success");
test.skipIf(lwwArticle === null)(
  "captured LWW full-text article classifies through its wkhealth PDF metadata",
  () => {
    const spec = adapters.find((a) => a.id === "lww") as AdapterSpec;
    expect(classifyFixture(lwwArticle as Document, spec).kind).toBe("article");
    expect(spec.download?.method).toBe("meta");
  },
);

test("LWW PDF metadata without a rendered full-text body stays assisted", () => {
  const spec = adapters.find((a) => a.id === "lww") as AdapterSpec;
  const page = parseHTML(
    "<html><head><meta name='wkhealth_doi' content='10.1097/closed'>" +
      "<meta name='wkhealth_pdf_url' content='https://journals.lww.com/downloadpdf.aspx'></head>" +
      "<body><article id='ej-article-view'><section>Abstract only</section></article></body></html>",
  );
  expect(classifyFixture(page, spec).kind).toBe("unknown");
});

// ProQuest "Find your institution" wall (fixtures/proquest/login-return.html,
// captured live via CDP): Example University routes heavily through ProQuest, and without a
// ProQuest session it blocks the article behind an institution-selection form.
// The login rule (ordered before article) must catch it so papio surfaces a
// sign-in step instead of staying assisted.
const pqLogin = loadFixture("proquest", "login-return");
test.skipIf(pqLogin === null)(
  "proquest institution wall classifies as login, not unknown/article",
  () => {
    const spec = adapters.find((a) => a.id === "proquest") as AdapterSpec;
    expect(classifyFixture(pqLogin as Document, spec).kind).toBe("login");
  },
);

const pqSuccess = loadFixture("proquest", "success");
test.skipIf(pqSuccess === null)(
  "proquest entitled docview still classifies as article after the login rule",
  () => {
    const spec = adapters.find((a) => a.id === "proquest") as AdapterSpec;
    expect(classifyFixture(pqSuccess as Document, spec).kind).toBe("article");
  },
);

// --- Contract 4: background verdict mapping -----------------------------------

class FakeEmitter<A extends unknown[]> {
  private readonly cbs: ((...a: A) => unknown)[] = [];
  addListener(cb: (...a: A) => void): void {
    this.cbs.push(cb);
  }
  async emit(...a: A): Promise<void> {
    await Promise.all(this.cbs.map((cb) => cb(...a)));
  }
  /** The listeners' own return values, for an event whose reply matters. */
  dispatch(...a: A): unknown[] {
    return this.cbs.map((cb) => cb(...a));
  }
}

class FakePort implements NativePort {
  readonly posted: object[] = [];
  readonly onMessage = new FakeEmitter<[unknown]>();
  readonly onDisconnect = new FakeEmitter<[]>();
  autoReply?: (msg: object) => void;
  postMessage(msg: object): void {
    this.posted.push(msg);
    this.autoReply?.(msg);
  }
  disconnect(): void {
    void this.onDisconnect.emit();
  }
  async inbound(msg: unknown): Promise<void> {
    await this.onMessage.emit(msg);
  }
}

class FakeBackend implements StateBackend {
  store: StoreShape = emptyStore();
  async load(): Promise<StoreShape> {
    return this.store;
  }
  async save(store: StoreShape): Promise<void> {
    this.store = store;
  }
}


class FakeDownloads {
  readonly onCreated = new FakeEmitter<[DownloadItemLike]>();
  readonly onChanged = new FakeEmitter<[DownloadDeltaLike]>();
  readonly onDeterminingFilename = new FakeEmitter<
    [DownloadItemLike, (s?: { filename: string; conflictAction: "uniquify" }) => void]
  >();
  readonly items = new Map<number, DownloadItemLike>();
  /** Chrome asks for the filename before download() returns the ID. */
  determineBeforeReturn = false;
  emitOnCreated = false;
  crossOriginRedirect: string | undefined = undefined;
  readonly started: {
    url: string;
    filename: string;
    conflictAction: "uniquify";
    saveAs: false;
  }[] = [];
  async download(options: {
    url: string;
    filename: string;
    conflictAction: "uniquify";
    saveAs: false;
  }): Promise<number> {
    this.started.push(options);
    const id = 700 + this.started.length;
    if (this.emitOnCreated) {
      // Chrome dispatches onCreated at creation (pre-redirect, so the URL still
      // matches the pending offer) and does NOT wait for the async handler
      // before asking for a filename — so do not await here. This makes the
      // test exercise the synchronous ID binding, not the post-await one.
      // Chrome names byExtensionId only later, on the filename question.
      void this.onCreated.emit({
        id,
        url: options.url,
        filename: "/Users/test/Downloads/out.pdf",
        fileSize: 12345,
        state: "in_progress",
      });
    }
    this.items.set(id, {
      id,
      byExtensionId: "papio-extension-id",
      url: this.crossOriginRedirect ?? options.url.replace("TOKEN=ephemeral", "TOKEN=normalized"),
      finalUrl: this.crossOriginRedirect ?? "https://media.proquest.com/redirected/out.pdf",
      filename: "/Users/test/Downloads/out.pdf",
      fileSize: 12345,
      state: "in_progress",
    });
    // Chrome returns the ID whether or not the filename has been settled.
    if (this.determineBeforeReturn) void this.determine(id);
    return id;
  }
  async removeFile(_downloadID: number): Promise<void> {}
  async erase(query: { id: number }): Promise<number[]> {
    return [query.id];
  }
  async determine(id: number): Promise<void> {
    const item = this.items.get(id);
    if (!item) throw new Error(`unknown fake download ${id}`);
    let relative = (item.filename ?? "").split(/[\\/]/).pop() ?? "";
    // A listener that returns true keeps the name open until it calls suggest.
    const answered = Promise.withResolvers<void>();
    const replies = this.onDeterminingFilename.dispatch(item, (s) => {
      if (s !== undefined) relative = s.filename;
      answered.resolve();
    });
    if (replies.includes(true)) await answered.promise;
    this.items.set(id, { ...this.items.get(id)!, filename: `/Users/test/Downloads/${relative}` });
  }
  /** The browser commits the terminal state to its record before onChanged. */
  async complete(id: number): Promise<void> {
    const item = this.items.get(id);
    if (!item) throw new Error(`unknown fake download ${id}`);
    this.items.set(id, { ...item, state: "complete" });
    await this.onChanged.emit({ id, state: { current: "complete" } });
  }
  async search(query: { id: number }): Promise<DownloadItemLike[]> {
    const item = this.items.get(query.id);
    return item ? [item] : [];
  }
}

// Fake chrome.scripting: planner injections execute the real self-contained
// planner against a happy-dom document, with the old verdict overrides mapped
// onto its returned Plan. Click and API helpers remain recorded exactly as
// Chrome would invoke them.
class FakeScripting {
  verdict: PageVerdict | undefined;
  readonly verdictQueue: PageVerdict[] = [];
  private hrefOverride: string | undefined;
  private plannerOrigin = "https://fixture.local";
  /** Optional page URL for specs whose declared rule needs a particular path. */
  documentURL: string | undefined;
  get href(): string {
    return this.hrefOverride ?? `${this.plannerOrigin}/media/signed?TOKEN=ephemeral`;
  }
  set href(value: string) {
    this.hrefOverride = value;
  }
  readonly extracted: { tabId: number; selector: string }[] = [];
  readonly clicked: {
    tabId: number;
    selector: string;
    shadowSelector?: string;
    followupSelector?: string;
  }[] = [];
  readonly rawClickArgs: unknown[][] = [];
  readonly termsAccepts: { tabId: number; modalSelector: string; textAny: unknown; control: unknown }[] = [];
  readonly plannedTabs: number[] = [];
  constructedURL: string | null = "https://provider.example.edu/pdf/default.pdf";
  readonly constructedArgs: { tabId: number; selector: string; idPattern: unknown; urlTemplate: unknown; jsonField: unknown }[] = [];
  private syntheticPageURL(spec: AdapterSpec): string {
    const supplied = this.documentURL?.trim();
    if (supplied !== undefined && supplied.length > 0) {
      try {
        const parsed = new URL(supplied);
        if (parsed.protocol === "https:" && parsed.hostname !== "") return parsed.href;
      } catch {
        // Fall through to the deterministic host-derived fixture.
      }
    }
    const declaredHost = spec.hosts[0]?.trim();
    if (declaredHost !== undefined && declaredHost.length > 0) {
      try {
        const parsed = new URL(declaredHost.includes("://") ? declaredHost : `https://${declaredHost}`);
        if (parsed.protocol === "https:" && parsed.hostname !== "") return `${parsed.origin}/fixture`;
      } catch {
        // The planner's invalid-page fallback remains deterministic.
      }
    }
    return "https://fixture.local/fixture";
  }


  private plannerResult(inj: { target: { tabId: number }; args?: unknown[] }): PlanResult {
    const args = inj.args ?? [];
    const spec = args[1] as AdapterSpec;
    const expected = (args[2] ?? {}) as { title?: string; doi?: string; year?: number };
    const policy = (args[3] ?? {}) as { access_mode?: "assisted" | "delegated" | "conservative"; terms_consent?: "accept" | "decline" };
    const override = this.verdictQueue.shift() ?? this.verdict;
    const pageURL = this.syntheticPageURL(spec);
    this.plannerOrigin = new URL(pageURL).origin;
    const win = new Window({ url: pageURL });
    const terms = override?.kind === "terms" ? spec.termsAccept : undefined;
    const planningSpec =
      terms !== undefined
        ? { ...spec, classify: [{ kind: "terms" as const, all: [terms.modalSelector] }] }
        : spec.classify.length === 0 && spec.download?.selector !== undefined
          ? { ...spec, classify: [{ kind: "article" as const, all: [spec.download.selector] }] }
          : spec;
    if (terms !== undefined) {
      const modalFirst = terms.modalSelector.split(/[.#\[]/u)[0]?.trim() ?? "div";
      const modalTag = /^[a-z][a-z0-9-]*/iu.exec(modalFirst)?.[0] ?? "div";
      const modal = win.document.createElement(modalTag);
      const modalID = /#([A-Za-z0-9_-]+)/u.exec(terms.modalSelector)?.[1];
      const modalClass = /\.([A-Za-z0-9_-]+)/u.exec(terms.modalSelector)?.[1];
      if (modalID !== undefined) modal.id = modalID;
      if (modalClass !== undefined) modal.className = modalClass;
      if (/\[open\]/u.test(terms.modalSelector)) modal.setAttribute("open", "");
      const controlSelector = terms.control ?? "button";
      const controlFirst = controlSelector.split(/[.#\[]/u)[0]?.trim() ?? "button";
      const controlTag = /^[a-z][a-z0-9-]*/iu.exec(controlFirst)?.[0] ?? "button";
      const control = win.document.createElement(controlTag);
      const controlID = /#([A-Za-z0-9_-]+)/u.exec(controlSelector)?.[1];
      const controlClass = /\.([A-Za-z0-9_-]+)/u.exec(controlSelector)?.[1];
      if (controlID !== undefined) control.id = controlID;
      if (controlClass !== undefined) control.className = controlClass;
      if (controlTag.toLowerCase() === "input") {
        control.setAttribute("type", "submit");
        control.setAttribute("value", terms.textAny[0] ?? "Accept");
      } else {
        control.textContent = terms.textAny[0] ?? "Accept";
      }
      modal.appendChild(control);
      win.document.body.appendChild(modal);
    }
    if (spec.workEvidence !== undefined) {
      const value = spec.workEvidence.kind === "doi"
        ? expected.doi ?? ""
        : expected.title ?? "";
      const name = /meta\[name=['"]([^'"]+)['"]\]/u.exec(spec.workEvidence.selector)?.[1];
      if (spec.workEvidence.attribute !== undefined) {
        const evidence = win.document.createElement("meta");
        if (name !== undefined) evidence.setAttribute("name", name);
        evidence.setAttribute(spec.workEvidence.attribute, value);
        win.document.head.appendChild(evidence);
      } else {
        // Text-mode contract: the identity is the element's own text, so the
        // synthetic page must build the declared element rather than a meta tag.
        const tag = /^[a-z][a-z0-9-]*/i.exec(spec.workEvidence.selector)?.[0] ?? "div";
        const evidence = win.document.createElement(tag);
        const id = /#([A-Za-z0-9_-]+)/.exec(spec.workEvidence.selector)?.[1];
        const className = /\.([A-Za-z0-9_-]+)/.exec(spec.workEvidence.selector)?.[1];
        if (id !== undefined) evidence.id = id;
        if (className !== undefined) evidence.className = className;
        evidence.textContent = value;
        win.document.body.appendChild(evidence);
      }
    }
    const selector = spec.download?.selector;
    if (selector !== undefined && terms === undefined) {
      const first = selector.split(",")[0]?.trim() ?? "div";
      const tag = /^[a-z][a-z0-9-]*/i.exec(first)?.[0] ?? "div";
      const element = win.document.createElement(tag);
      const id = /#([A-Za-z0-9_-]+)/.exec(first)?.[1];
      const className = /\.([A-Za-z0-9_-]+)/.exec(first)?.[1];
      if (id !== undefined) element.id = id;
      if (className !== undefined) element.className = className;
      if (spec.download?.method === "meta") {
        element.setAttribute("name", spec.download.metaName ?? "citation_pdf_url");
        element.setAttribute("content", this.href);
      } else if (tag.toLowerCase() === "a") {
        element.setAttribute("href", spec.download?.method === "url" ? "https://www.jstor.org/stable/4093878" : this.href);
      }
      if (spec.download?.shadowSelector !== undefined) {
        const host = element as unknown as {
          attachShadow?: (init: { mode: "open" }) => { appendChild: (child: typeof element) => unknown };
        };
        const shadow = host.attachShadow?.({ mode: "open" });
        if (shadow !== undefined) {
          const shadowSelector = spec.download.shadowSelector;
          const shadowTag = /^[a-z][a-z0-9-]*/i.exec(shadowSelector)?.[0] ?? "div";
          const shadowElement = win.document.createElement(shadowTag);
          const shadowID = /#([A-Za-z0-9_-]+)/.exec(shadowSelector)?.[1];
          if (shadowID !== undefined) shadowElement.id = shadowID;
          shadow.appendChild(shadowElement);
        }
      }
      (tag.toLowerCase() === "meta" ? win.document.head : win.document.body).appendChild(element);
    }
    const actual = planExecution(win.document as unknown as Document, planningSpec, expected, policy);
    if (override === undefined) return actual;
    // A requested identity with no declared page evidence must remain
    // assisted. Do not turn the fake's verdict override into an authority
    // binding that the real planner would have rejected.
    if (
      "assisted" in actual &&
      (override.kind === "article" || override.kind === "terms") &&
      (expected.title !== undefined || expected.doi !== undefined)
    ) return actual;
    const base: Plan = "assisted" in actual
      ? {
          adapter_id: spec.id,
          adapter_version: spec.version,
          verdict: override,
          decisive_rule: override.kind === "unknown" ? null : `rule:${override.kind} matched`,
          target_ref: null,
          method: null,
          url: null,
          required_consequence: "none",
          access_mode: policy.access_mode,
          terms_consent: policy.terms_consent ?? null,
          expected_work: {
            requested_doi: expected.doi?.trim().toLowerCase() ?? null,
            requested_title: expected.title?.trim().toLowerCase().replace(/\s+/g, " ") ?? null,
            doi: null,
            title: null,
          },
          effect_graph: {
            primary_target: null,
            followup_target: null,
            terms_target:
              override.kind === "terms" && spec.termsAccept !== undefined
                ? {
                    selector: spec.termsAccept.modalSelector,
                    shadow_selector: null,
                    fingerprint: "synthetic-modal",
                    text_any: [...spec.termsAccept.textAny],
                    control_selector: spec.termsAccept.control ?? null,
                    control_fingerprint: "synthetic-control",
                  }
                : null,
            api: null,
            consequence: "none",
            route: null,
          },
          route_origin: null,
          revalidation: {
            target_cardinality: 1,
            max_selector_length: 512,
            max_wait_ms: planningSpec.settleTimeoutMs ?? 0,
          },
        }
      : actual;
    const download = spec.download;
    const article = override.kind === "article" && download !== undefined;
    const target_ref = article
      ? (base.target_ref ?? {
          selector: download.selector,
          shadow_selector: download.shadowSelector ?? null,
          fingerprint: "synthetic",
        })
      : null;
    const method = article ? download.method : null;
    const url =
      article && (download.method === "href" || download.method === "meta")
        ? this.href
        : article
          ? base.url
          : null;
    return {
      ...base,
      adapter_id: override.adapter_id ?? spec.id,
      adapter_version: override.adapter_version ?? spec.version,
      verdict: override,
      decisive_rule: override.kind === "unknown" ? null : `rule:${override.kind} matched`,
      target_ref,
      method,
      url,
      required_consequence: article ? "download" : "none",
    };
  }
  async executeScript(inj: {
    target: { tabId: number };
    func: (...args: never[]) => unknown;
    args?: unknown[];
  }): Promise<{ result?: unknown }[]> {
    if (inj.func === assessDrivenPage) return [{ result: { kind: "normal" } }];
    if (inj.func === planExecution) {
      const planned = this.plannerResult(inj);
      if (
        typeof planned === "object" &&
        planned !== null &&
        !("assisted" in planned) &&
        planned.target_ref !== null &&
        !this.extracted.some((entry) => entry.tabId === inj.target.tabId)
      ) {
        this.extracted.push({ tabId: inj.target.tabId, selector: planned.target_ref.selector });
      }
      this.plannedTabs.push(inj.target.tabId);
      return [{ result: planned }];
    }
    const args = inj.args ?? [];
    if (inj.func === executePlannedPageEffect) {
      const plan = (args[0] ?? {}) as Plan;
      const rule = (args[1] ?? {}) as Partial<DownloadRule>;
      const termsTarget = plan.effect_graph?.terms_target;
      const target = plan.target_ref ?? plan.effect_graph?.primary_target ?? termsTarget;
      if (rule.method === "click" && target !== null && target !== undefined) {
        const followup = typeof rule.followupSelector === "string" ? rule.followupSelector : null;
        this.rawClickArgs.push([
          target.selector,
          target.shadow_selector,
          null,
          rule.postClickTimeoutMs ?? null,
          followup,
        ]);
        if (target === termsTarget) {
          this.termsAccepts.push({
            tabId: inj.target.tabId,
            modalSelector: target.selector,
            textAny: termsTarget?.text_any,
            control: termsTarget?.control_selector,
          });
          return [{ result: { ok: true } }];
        }
        this.clicked.push({
          tabId: inj.target.tabId,
          selector: target.selector,
          ...(typeof target.shadow_selector === "string" ? { shadowSelector: target.shadow_selector } : {}),
          ...(followup !== null ? { followupSelector: followup } : {}),
        });
        return [{ result: { ok: true } }];
      }
      if (rule.method === "api") {
        const api = plan.effect_graph?.api;
        this.constructedArgs.push({
          tabId: inj.target.tabId,
          selector: target?.selector ?? "",
          idPattern: null,
          urlTemplate: api?.endpoint ?? null,
          jsonField: api?.result_field ?? null,
        });
        return [{ result: { ok: this.constructedURL !== null, url: this.constructedURL ?? undefined } }];
      }
      return [{ result: { ok: plan.url !== null, url: plan.url ?? undefined } }];
    }
    if (args.length === 1) {
      this.extracted.push({ tabId: inj.target.tabId, selector: String(args[0]) });
      return [{ result: this.href }];
    }
    if (args.length === 5) {
      this.rawClickArgs.push([...args]);
      this.clicked.push({
        tabId: inj.target.tabId,
        selector: String(args[0]),
        ...(typeof args[1] === "string" ? { shadowSelector: args[1] } : {}),
        ...(typeof args[4] === "string" ? { followupSelector: args[4] } : {}),
      });
      return [{ result: true }];
    }
    if (args.length === 4) {
      this.constructedArgs.push({ tabId: inj.target.tabId, selector: String(args[0]), idPattern: args[1], urlTemplate: args[2], jsonField: args[3] });
      return [{ result: this.constructedURL }];
    }
    return [{ result: undefined }];
  }
}

class FakePermissions {
  granted = true;
  readonly checks: string[][] = [];
  async contains(perm: { origins: string[] }): Promise<boolean> {
    this.checks.push(perm.origins);
    return this.granted;
  }
}

const PROVIDER = "www.proquest.com";
const OPENURL = "https://resolver.example.edu/openurl?ctx=abc";
const EXPIRES = "2027-01-01T00:00:00Z";

interface MapHarness {
  bridge: Bridge;
  port: FakePort;
  backend: FakeBackend;
  scripting: FakeScripting;
  tabs: ChromeTabsFake;
  downloads: FakeDownloads;
  permissions: FakePermissions;
  settings: { consent: TermsConsent };
  clock: { now: number };
  timers: { fn: () => void | Promise<void>; ms: number }[];
  alarms: { created: { name: string }[]; fire(name: string): void };
  frames(): BrowserMessage[];
}

function makeMapHarness(specs: AdapterSpec[] = [SPEC]): MapHarness {
  const port = new FakePort();
  const backend = new FakeBackend();
  const scripting = new FakeScripting();
  const permissions = new FakePermissions();
  const tabs = new ChromeTabsFake();
  const downloads = new FakeDownloads();
  const clock = { now: 1_700_000_000_000 };
  const webNavigation = new FakeWebNavigation();
  const timers: { fn: () => void | Promise<void>; ms: number }[] = [];
  const termsPermits = new Map<string, { permitID: string; occurrenceID: string; settled: boolean }>();
  port.autoReply = (raw) => {
    const frame = raw as { type?: string; job_id?: string; payload?: Record<string, unknown> };
    const payload = frame.payload ?? {};
    if (frame.type === "terms_effect_start_request" && typeof frame.job_id === "string") {
      const key = `${frame.job_id}\u0000${String(payload["adapter_id"])}\u0000${String(payload["adapter_version"])}\u0000${String(payload["authority_digest"])}`;
      let permit = termsPermits.get(key);
      const outcome = permit === undefined || !permit.settled ? "started" : "duplicate";
      if (permit === undefined) {
        permit = {
          permitID: `permit_${frame.job_id}`,
          occurrenceID: `terms_${frame.job_id}`,
          settled: false,
        };
        termsPermits.set(key, permit);
      }
      const responsePermit = permit;
      queueMicrotask(() => {
        void port.inbound({
          protocol: "papio-browser/1",
          type: "terms_effect_start_result",
          msg_id: crypto.randomUUID().replaceAll("-", ""),
          job_id: frame.job_id,
          seq: 2,
          payload: {
            request_id: payload["request_id"],
            outcome,
            ...(outcome === "started"
              ? { permit_id: responsePermit.permitID, terms_occurrence_id: responsePermit.occurrenceID }
              : { detail: "already authorized" }),
          },
        });
      });
    }
    if (frame.type === "terms_effect_result_request" && typeof frame.job_id === "string") {
      const permit = [...termsPermits.values()].find((candidate) =>
        candidate.permitID === payload["permit_id"] &&
        candidate.occurrenceID === payload["terms_occurrence_id"],
      );
      const outcome = permit?.settled === true ? "duplicate" : permit === undefined ? "stale" : "applied";
      if (permit !== undefined) permit.settled = true;
      queueMicrotask(() => {
        void port.inbound({
          protocol: "papio-browser/1",
          type: "terms_effect_result",
          msg_id: crypto.randomUUID().replaceAll("-", ""),
          job_id: frame.job_id,
          seq: 3,
          payload: {
            request_id: payload["request_id"],
            permit_id: payload["permit_id"],
            terms_occurrence_id: payload["terms_occurrence_id"],
            outcome,
            ...(outcome === "stale" ? { detail: "unknown permit" } : {}),
          },
        });
      });
    }
  };
  const settings = { consent: undefined as TermsConsent };
  const alarmListeners: ((a: { name: string }) => void)[] = [];
  const alarms = {
    created: [] as { name: string; info: { periodInMinutes: number } }[],
    create: (name: string, info: { periodInMinutes: number }) => {
      alarms.created.push({ name, info });
    },
    onAlarm: { addListener: (cb: (a: { name: string }) => void) => alarmListeners.push(cb) },
    fire: (name: string) => {
      for (const cb of alarmListeners) cb({ name });
    },
  };
  const deps: BridgeDeps = {
    runtimeID: "papio-extension-id",
    connectNative: () => port,
    manifestVersion: "0.1.0",
    randomUUID: () => crypto.randomUUID(),
    now: () => clock.now,
    setTimeout: (fn, ms) => {
      timers.push({ fn, ms });
    },
    backend,
    tabs,
    downloads,
    webNavigation,
    adapterSpecs: specs,
    scripting,
    permissions,
    settings: {
      getTermsConsent: async () => settings.consent,
      setTermsConsent: async (v) => {
        settings.consent = v;
      },
      getHandoffSurface: async () => "work-window",
      getInPageToast: async () => false,
    },
    action: {
      setBadgeText: async () => {},
      setBadgeBackgroundColor: async () => {},
    },
    alarms,
  };
  return {
    bridge: new Bridge(deps),
    port,
    backend,
    tabs,
    scripting,
    downloads,
    permissions,
    clock,
    timers,
    settings,
    alarms,
    frames: () => port.posted.map(parseBrowserMessage),
  };
}

function offer(
  jobID: string,
  expected?: { title?: string; doi?: string },
  providerHosts: string[] = [PROVIDER],
  loginEntityID?: string,
  proquestAccountID?: string,
): unknown {
  return {
    protocol: "papio-browser/1",
    type: "job_offer",
    msg_id: "offer_00000001",
    job_id: jobID,
    seq: 0,
    payload: {
      openurl: OPENURL,
      provider_hosts: providerHosts,
      access_mode: "delegated",
      expires_at: EXPIRES,
      ...(expected !== undefined ? { expected } : {}),
      ...(loginEntityID !== undefined ? { login_entity_id: loginEntityID } : {}),
      ...(proquestAccountID !== undefined ? { proquest_account_id: proquestAccountID } : {}),
    },
  };
}

async function enableTermsPermit(h: MapHarness): Promise<void> {
  await h.port.inbound({
    protocol: "papio-browser/1",
    type: "hello_ack",
    msg_id: "hello_terms_permit",
    seq: 1,
    payload: { features: ["effect_permit_v1"] },
  });
}

async function landOnProvider(
  h: MapHarness,
  jobID: string,
  host: string = PROVIDER,
  url: string = `https://${host}/pqdweb`,
): Promise<number> {
  const tabID = h.backend.store.activeJobs.find((j) => j.job_id === jobID)?.tab_id ?? -1;
  await h.tabs.completeNavigation(tabID, url);
  return tabID;
}

test("Annual Reviews sends one job-bound POST download through the production plan and executor", async () => {
  const spec = adapters.find(a => a.id === "annualreviews")!;
  const href = "https://www.annualreviews.org/content/journals/10.1146/annurev.clinpsy.1.102803.143833";
  const doc = parseHTML(readFileSync(fixturePath("annualreviews", "marker-only"), "utf8"), href);
  const expected = { title: "Motivational Interviewing", doi: "10.1146/annurev.clinpsy.1.102803.143833" };
  const h = makeMapHarness([spec]);
  const execute = h.scripting.executeScript.bind(h.scripting);
  h.scripting.executeScript = async injection => {
    if (injection.func === planExecution) {
      return [{ result: planExecution(doc, spec, expected, { access_mode: "delegated" }) }];
    }
    if (injection.func === executePlannedPageEffect) {
      const previous = { document: globalThis.document, location: globalThis.location, HTMLElement: globalThis.HTMLElement };
      Object.assign(globalThis, { document: doc, location: new URL(href), HTMLElement: doc.defaultView!.HTMLElement });
      try {
        return [{ result: await executePlannedPageEffect(injection.args![0] as Plan, spec.download!) }];
      } finally { Object.assign(globalThis, previous); }
    }
    return execute(injection);
  };
  h.downloads.emitOnCreated = true;
  h.downloads.determineBeforeReturn = true;
  await h.bridge.start();
  await h.port.inbound(offer("job_post_0001", expected, ["annualreviews.org"]));
  await landOnProvider(h, "job_post_0001", "www.annualreviews.org", href);
  expect(h.downloads.started).toHaveLength(1);
  expect(h.downloads.started[0]).toMatchObject({
    url: "https://www.annualreviews.org/deliver/fulltext/cp/1/1/annurev.clinpsy.1.102803.143833.pdf",
    method: "POST", body: "", saveAs: false,
    filename: "papio/job_post_0001/paper.pdf",
    headers: [{ name: "Content-Type", value: "application/x-www-form-urlencoded" }],
  });
  await landOnProvider(h, "job_post_0001", "www.annualreviews.org", href);
  expect(h.downloads.started).toHaveLength(1);
  expect(h.downloads.items.get(701)?.filename).toBe("/Users/test/Downloads/papio/job_post_0001/out.pdf");
  await h.downloads.complete(701);
  expect(h.frames().find(frame => frame.type === "download_complete")?.job_id).toBe("job_post_0001");
});

test("auth return classifies the provider landing even without a complete event", async () => {
  // JSTOR-class providers end SSO with a soft-nav landing that carries no
  // `status: "complete"`, so the complete-gated classify never fires. The
  // auth-return transition must classify the page itself.
  const h = makeMapHarness([SPEC]);
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_authreturn_0001"));
  const tabID = h.backend.store.activeJobs.find((j) => j.job_id === "job_authreturn_0001")?.tab_id ?? -1;
  expect(tabID).toBeGreaterThanOrEqual(0);

  const idpURL = "https://idp.example.edu/sso?SAMLRequest=x";
  await h.tabs.userNavigate(tabID, idpURL);
  expect(h.backend.store.activeJobs[0]?.status).toBe("auth_pending");

  const provURL = `https://${PROVIDER}/pqdweb?doc=1`;
  await h.tabs.userNavigate(tabID, provURL);
  // No load event follows: the landing settles once no further commit
  // arrives within the settle bound.
  const settle = h.timers.find((timer) => timer.ms === 3_000);
  expect(settle).toBeDefined();
  h.clock.now += 3_000;
  await settle!.fn();

  expect(h.frames().some((f) => f.type === "auth_returned")).toBe(true);
  expect(h.scripting.plannedTabs).toContain(tabID);
  expect(h.downloads.started.length).toBe(1);
});

test("a transiently unknown provider page is reclassified until it renders", async () => {
  // The first classify sees an un-upgraded page (unknown); a bounded retry must
  // re-run the classifier so the eventually-rendered article still downloads.
  const h = makeMapHarness([SPEC]);
  h.scripting.verdictQueue.push(
    { kind: "unknown", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] },
    { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] },
  );
  await h.bridge.start();
  await h.port.inbound(offer("job_retry_0001"));
  const tabID = await landOnProvider(h, "job_retry_0001");

  // Unknown first: no download yet, but a retry is scheduled.
  expect(h.downloads.started.length).toBe(0);
  expect(h.timers.length).toBeGreaterThan(0);

  // The governor also owns a 3-minute drive timeout; execute only the 2.5s
  // classifier retry here or the harness would time the job out before the
  // late-rendering page gets its second assessment.
  const retryTimers = h.timers.filter((timer) => timer.ms === 2_500);
  h.timers.splice(0, h.timers.length, ...h.timers.filter((timer) => timer.ms !== 2_500));
  for (const timer of retryTimers) await timer.fn();
  expect(h.scripting.plannedTabs.length).toBeGreaterThanOrEqual(2);
  expect(h.downloads.started.length).toBe(1);
  expect(h.tabs.snapshot(tabID)?.url).toContain(PROVIDER);
});

test("a provider PDF opened in a new viewer tab is adopted for the opener job", async () => {
  // JSTOR-class providers "download" by opening the PDF in a new tab. That tab
  // is untracked; it must be adopted for the handoff tab that spawned it.
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  await h.port.inbound(offer("job_viewer_0001"));
  const trackedTab = h.backend.store.activeJobs.find(j => j.job_id === 'job_viewer_0001')?.tab_id ?? -1;
  expect(trackedTab).toBeGreaterThanOrEqual(0);
  const viewerTab = 999;
  const pdfUrl = `https://${PROVIDER}/doc/259290.pdf?refreqid=x`;
  h.tabs.seed({ id: viewerTab, url: pdfUrl, openerTabId: trackedTab });
  await h.tabs.completeNavigation(viewerTab, pdfUrl);

  // The PDF is downloaded for the opener job and the viewer remains open.
  expect(h.downloads.started.map(d => d.url)).toContain(pdfUrl);
  expect(h.downloads.started.some(d => d.filename.includes('job_viewer_0001'))).toBe(true);
  expect(h.tabs.snapshot(viewerTab)).toBeDefined();
});

test("a stray non-opener PDF tab is not adopted", async () => {
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  await h.port.inbound(offer("job_viewer_0002"));
  const strayTab = 998;
  const pdfUrl = `https://${PROVIDER}/doc/other.pdf`;
  // openerTabId points at an unrelated tab; no download_initiated job matches.
  h.tabs.seed({ id: strayTab, url: pdfUrl, openerTabId: 12345 });
  await h.tabs.completeNavigation(strayTab, pdfUrl);
  expect(h.downloads.started.length).toBe(0);
  expect(h.tabs.snapshot(strayTab)).toBeDefined();
});

const TERMS_SPEC: AdapterSpec = {
  id: "termsprov",
  version: "1.0.0",
  hosts: [PROVIDER],
  classify: [{ kind: "terms", all: ["div.terms[open]"] }],
  workEvidence: PROVIDER_WORK_EVIDENCE,
  termsAccept: { modalSelector: "div.terms[open]", textAny: ["accept and download"] },
};
const termsVerdict = { kind: "terms" as const, adapter_id: "termsprov", adapter_version: "1.0.0", evidence: [] };


test("terms verdict auto-accepts only when the user has consented", async () => {
  const h = makeMapHarness([TERMS_SPEC]);
  h.settings.consent = "accept";
  h.scripting.verdict = termsVerdict;
  await h.bridge.start();
  await enableTermsPermit(h);
  await h.port.inbound(offer("job_terms_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_terms_0001");

  expect(h.scripting.termsAccepts.length).toBe(1);
  expect(h.scripting.termsAccepts[0]?.modalSelector).toBe("div.terms[open]");
  // Auto-accept emits no provider_outcome; the ensuing download is the record.
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);
});
test("terms modal without declared work evidence stays assisted and never clicks", async () => {
  const { workEvidence: _workEvidence, ...unbound } = TERMS_SPEC;
  const h = makeMapHarness([unbound]);
  h.settings.consent = "accept";
  h.scripting.verdict = { ...termsVerdict, adapter_id: unbound.id };
  await h.bridge.start();
  await h.port.inbound(offer("job_terms_unbound_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_terms_unbound_0001");
  expect(h.scripting.termsAccepts).toHaveLength(0);
});

test("terms verdict stays a human step and flags consent when undecided", async () => {

  const h = makeMapHarness([TERMS_SPEC]);
  h.scripting.verdict = termsVerdict; // consent stays undefined
  await h.bridge.start();
  await h.port.inbound(offer("job_terms_0002", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_terms_0002");

  expect(h.scripting.termsAccepts.length).toBe(0);
  expect(h.frames().some((f) => f.type === "provider_outcome" && f.payload.outcome === "terms_acceptance_required")).toBe(true);
  expect(h.backend.store.activeJobs.find((j) => j.job_id === "job_terms_0002")?.needs_terms_consent).toBe(true);
});

test("granting consent clears the prompt flag and re-attempts the pending terms gate", async () => {
  const h = makeMapHarness([TERMS_SPEC]);
  h.scripting.verdict = termsVerdict;
  await h.bridge.start();
  await enableTermsPermit(h);
  await h.port.inbound(offer("job_terms_0003", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_terms_0003");
  expect(h.backend.store.activeJobs[0]?.needs_terms_consent).toBe(true);

  await h.bridge.requestTermsConsent("accept");
  expect(h.settings.consent).toBe("accept");
  expect(h.backend.store.activeJobs[0]?.needs_terms_consent).toBe(false);
  expect(h.scripting.termsAccepts.length).toBeGreaterThanOrEqual(1);
});

test("declining consent records manual and never auto-accepts", async () => {
  const h = makeMapHarness([TERMS_SPEC]);
  h.scripting.verdict = termsVerdict;
  await h.bridge.start();
  await h.port.inbound(offer("job_terms_0004", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_terms_0004");
  await h.bridge.requestTermsConsent("manual");
  expect(h.settings.consent).toBe("manual");
  expect(h.scripting.termsAccepts.length).toBe(0);
});

test("startup re-drives a pending terms gate when consent was granted while asleep", async () => {
  // The consent grant's one-shot re-drive can miss a job if the worker was
  // asleep when the popup message arrived. On the next connect, startup must
  // re-drive any still-flagged gate now that consent is "accept".
  const h = makeMapHarness([TERMS_SPEC]);
  h.scripting.verdict = termsVerdict; // consent undefined -> flags the gate
  await h.bridge.start();
  await enableTermsPermit(h);
  await h.port.inbound(offer("job_terms_wake_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_terms_wake_0001");
  expect(h.backend.store.activeJobs[0]?.needs_terms_consent).toBe(true);
  expect(h.scripting.termsAccepts.length).toBe(0);

  // Consent recorded directly (popup wrote it) while the one-shot re-drive
  // never ran for this job — it stays flagged with its tab still open.
  h.settings.consent = "accept";
  const waking = h.bridge.start(); // worker wakes
  await enableTermsPermit(h);
  await waking;

  expect(h.backend.store.activeJobs[0]?.needs_terms_consent).toBe(false);
  expect(h.scripting.termsAccepts.length).toBeGreaterThanOrEqual(1);
});

const TERMS_DL_SPEC: AdapterSpec = {
  id: "termsdl",
  version: "1.0.0",
  hosts: [PROVIDER],
  classify: [],
  workEvidence: PROVIDER_WORK_EVIDENCE,
  download: { selector: "button.dl", requireKind: "article", method: "click", workTarget: { kind: "opaque" } },
  termsAccept: { modalSelector: "div.terms[open]", textAny: ["accept and download"] },
};

test("a latched download-click keeps re-classifying until a late terms modal is accepted", async () => {
  // Terms-gated providers (JSTOR) upgrade the terms modal AFTER the download
  // click latches download_initiated. The classify retry must keep watching so
  // the late modal is caught and accepted — without ever re-clicking / starting
  // a second download.
  const h = makeMapHarness([TERMS_DL_SPEC]);
  h.settings.consent = "accept";
  const article = { kind: "article" as const, adapter_id: "termsdl", adapter_version: "1.0.0", evidence: [] };
  const terms = { kind: "terms" as const, adapter_id: "termsdl", adapter_version: "1.0.0", evidence: [] };
  // 1st classify: article -> click (latches). Its revalidation consumes the
  // second article. The retry sees terms and acceptTerms revalidates terms once
  // more immediately before clicking the declared accept control.
  h.scripting.verdictQueue.push(article, article, terms, terms);
  await h.bridge.start();
  await enableTermsPermit(h);
  await h.port.inbound(offer("job_termsdl_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_termsdl_0001");

  expect(h.scripting.clicked.length).toBe(1); // download clicked once (latched)
  expect(h.backend.store.activeJobs[0]?.download_initiated).toBe(true);
  expect(h.scripting.termsAccepts.length).toBe(0); // modal not upgraded yet
  expect(h.timers.length).toBeGreaterThan(0); // retry scheduled despite the latch

  // Drain only classifier retries. The governor's 3-minute drive timeout is a
  // separate lifecycle and must not win this synthetic race.
  for (let i = 0; i < 8 && h.scripting.termsAccepts.length === 0; i++) {
    const retryTimers = h.timers.filter((timer) => timer.ms === 2_500);
    h.timers.splice(0, h.timers.length, ...h.timers.filter((timer) => timer.ms !== 2_500));
    if (retryTimers.length === 0) break;
    for (const timer of retryTimers) await timer.fn();
  }
  expect(h.scripting.termsAccepts.length).toBeGreaterThanOrEqual(1);
  expect(h.scripting.clicked.length).toBe(1); // retry never re-clicked the download
});


test("startup reconciliation re-queues a job whose pre-download tab vanished", async () => {
  // A tab closed while the worker slept never fired onTabRemoved, so the job
  // still points at a dead tab. Reconcile must recover it, not strand it.
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  await h.port.inbound(offer("job_recon_0001"));
  const tabID = await landOnProvider(h, "job_recon_0001");
  expect(tabID).toBeGreaterThanOrEqual(0);

  h.tabs.forget(tabID); // vanished while worker was asleep
  await h.bridge.start(); // worker wakes

  // Recovered: no longer pointed at the dead tab. Auth evidence from the prior
  // landing lets the same start() reopen it immediately; otherwise it is queued
  // and the forced-release timer reopens it. Either way it lands on a live tab.
  const job = h.backend.store.activeJobs.find((j) => j.job_id === "job_recon_0001");
  expect(job).toBeDefined();
  expect(job?.tab_id).not.toBe(tabID);
  for (const t of h.timers.splice(0)) await t.fn();
  const reopened = h.backend.store.activeJobs.find((j) => j.job_id === "job_recon_0001");
  expect(reopened?.tab_id).toBeGreaterThanOrEqual(0);
  expect(h.tabs.snapshot(reopened?.tab_id ?? -1)).toBeDefined();
});

test("startup reconciliation parks a past-auth job whose tab vanished", async () => {
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  await h.port.inbound(offer("job_recon_0002"));
  const tabID = await landOnProvider(h, "job_recon_0002");
  // Drive through auth to awaiting_download.
  const idp = "https://idp.example.edu/sso?SAMLRequest=x";
  await h.tabs.userNavigate(tabID, idp);
  const prov = `https://${PROVIDER}/doc?x=1`;
  await h.tabs.userNavigate(tabID, prov);
  await h.tabs.completeNavigation(tabID, prov);
  expect(h.backend.store.activeJobs.find((j) => j.job_id === "job_recon_0002")?.status).toBe("awaiting_download");

  await h.tabs.userClose(tabID);
  await h.bridge.start();
  // Parked: download may have landed in the adoption dir for the daemon to scan.
  expect(h.backend.store.activeJobs.some((j) => j.job_id === "job_recon_0002")).toBe(false);
});

test("startup reconciliation leaves a job with a live tab untouched", async () => {
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  await h.port.inbound(offer("job_recon_0003"));
  const tabID = await landOnProvider(h, "job_recon_0003");
  await h.bridge.start();
  const job = h.backend.store.activeJobs.find((j) => j.job_id === "job_recon_0003");
  expect(job?.tab_id).toBe(tabID);
  expect(job?.status).toBe("accepted");
});

test("repeated authentication failures cap re-driving and report human_auth_required", async () => {
  // A warm session that cannot clear the IdP (expired SSO) would otherwise be
  // re-offered and re-driven forever, thrashing the provider. After
  // MAX_AUTH_ATTEMPTS drives that reach auth without a download, the extension
  // must stop opening broker tabs and report the human step instead.
  const h = makeMapHarness([SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  const idp = "https://idp.example.edu/sso?SAMLRequest=x";

  // Three drives that each reach authentication but never download.
  for (let i = 0; i < 3; i++) {
    await h.port.inbound(offer("job_authstall_0001"));
    const tabID = h.backend.store.activeJobs.find((j) => j.job_id === "job_authstall_0001")?.tab_id ?? -1;
    expect(tabID).toBeGreaterThanOrEqual(0);
    await h.tabs.userNavigate(tabID, idp);
    expect(h.backend.store.activeJobs.find((j) => j.job_id === "job_authstall_0001")?.status).toBe("auth_pending");
    await h.tabs.userClose(tabID); // tab dies before the session ever authenticates
  }
  expect(h.backend.store.authAttempts?.["job_authstall_0001"]).toBe(3);

  const tabsBefore = h.tabs.nextId;
  const outcomesBefore = h.frames().filter((f) => f.type === "provider_outcome").length;

  // Fourth offer is capped: no broker tab opens and one human_auth_required
  // outcome is reported. The job is not re-tracked (no re-drive this session).
  await h.port.inbound(offer("job_authstall_0001"));
  expect(h.tabs.nextId).toBe(tabsBefore); // tabs.create never called
  expect(h.backend.store.activeJobs.some((j) => j.job_id === "job_authstall_0001")).toBe(false);
  const outcomes = h.frames().filter((f) => f.type === "provider_outcome");
  expect(outcomes.length).toBe(outcomesBefore + 1);
  expect(outcomes.at(-1)?.payload["outcome"]).toBe("human_auth_required");

  // A further capped offer this worker lifetime stays quiet (no re-report, no tab).
  await h.port.inbound(offer("job_authstall_0001"));
  expect(h.frames().filter((f) => f.type === "provider_outcome").length).toBe(outcomesBefore + 1);
  expect(h.tabs.nextId).toBe(tabsBefore);
});

test("a completed download clears the auth-failure budget", async () => {
  // An earlier expired-session streak must not cap a job whose session later
  // works: a real download proves auth succeeded and resets the counter.
  const h = makeMapHarness([SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  const idp = "https://idp.example.edu/sso?SAMLRequest=x";

  for (let i = 0; i < 2; i++) {
    await h.port.inbound(offer("job_authreset_0001"));
    const t = h.backend.store.activeJobs.find((j) => j.job_id === "job_authreset_0001")?.tab_id ?? -1;
    await h.tabs.userNavigate(t, idp);
    await h.tabs.userClose(t);
  }
  expect(h.backend.store.authAttempts?.["job_authreset_0001"]).toBe(2);

  // Third drive authenticates and downloads the article.
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.port.inbound(offer("job_authreset_0001"));
  const tabID = h.backend.store.activeJobs.find((j) => j.job_id === "job_authreset_0001")?.tab_id ?? -1;
  await h.tabs.userNavigate(tabID, idp);
  const prov = `https://${PROVIDER}/doc?x=1`;
  await h.tabs.userNavigate(tabID, prov);
  await h.tabs.completeNavigation(tabID, prov);
  expect(h.downloads.started.length).toBe(1);
  await h.downloads.complete(701);

  expect(h.backend.store.authAttempts?.["job_authreset_0001"]).toBeUndefined();
});

test("startup registers the periodic keepalive alarm", async () => {
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  expect(h.alarms.created.some((a) => a.name === "papio-keepalive")).toBe(true);
});

test("the keepalive alarm reconnects a worker whose native port had dropped", async () => {
  // MV3 dormancy / daemon restart kills the port; the setTimeout backoff dies
  // with a sleeping worker, so the alarm wake must re-establish the connection.
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  const hellosBefore = h.frames().filter((f) => f.type === "hello").length;

  h.port.disconnect(); // port death; onDisconnect nulls the port + queues a backoff timer (unfired)
  await Promise.resolve();
  h.alarms.fire("papio-keepalive");
  await Promise.resolve();
  await Promise.resolve();

  const hellosAfter = h.frames().filter((f) => f.type === "hello").length;
  expect(hellosAfter).toBe(hellosBefore + 1);
});

test("the keepalive alarm is a no-op while the port is healthy", async () => {
  const h = makeMapHarness([SPEC]);
  await h.bridge.start();
  const hellosBefore = h.frames().filter((f) => f.type === "hello").length;
  h.alarms.fire("papio-keepalive");
  await Promise.resolve();
  await Promise.resolve();
  expect(h.frames().filter((f) => f.type === "hello").length).toBe(hellosBefore);
});

test("hello reports adapter_versions from the registered specs", async () => {
  const jstor: AdapterSpec = { id: "jstor", version: "1.2.0", hosts: ["www.jstor.org"], classify: [] };
  const h = makeMapHarness([SPEC, jstor]);
  await h.bridge.start();
  const hello = h.frames().find((f) => f.type === "hello");
  expect(hello?.payload["adapter_versions"]).toEqual({ proquest: "0.3.1", jstor: "1.2.0" });
});

test("empty registry reports an empty adapter_versions map", async () => {
  const h = makeMapHarness([]);
  await h.bridge.start();
  const hello = h.frames().find((f) => f.type === "hello");
  expect(hello?.payload["adapter_versions"]).toEqual({});
});

test("article verdict starts one browser-managed job-scoped download, no signed URL frame", async () => {
  const h = makeMapHarness();
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_article_0001", { title: EXPECTED_TITLE }));
  const tabID = await landOnProvider(h, "job_article_0001");

  expect(h.scripting.extracted).toEqual([{ tabId: tabID, selector: "a.download-pdf" }]);
  expect(h.downloads.started).toEqual([
    {
      url: h.scripting.href,
      filename: "papio/job_article_0001/paper.pdf",
      conflictAction: "uniquify",
      saveAs: false,
    },
  ]);
  expect(h.backend.store.activeJobs[0]?.download_initiated).toBe(true);
  // Signed URL remains extension-memory-only: no frame contains it.
  expect(h.frames().some((f) => JSON.stringify(f).includes("TOKEN=ephemeral"))).toBe(false);
  expect(h.frames().some((f) => f.type === "download_started")).toBe(false);
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);

  // A re-classification (another page load) must NOT initiate a second download.
  await landOnProvider(h, "job_article_0001");
  expect(h.downloads.started.length).toBe(1);
  // Live Chrome returned the download ID before asking for a filename.
  await h.downloads.determine(701);
  expect(h.downloads.items.get(701)?.filename).toBe(
    "/Users/test/Downloads/papio/job_article_0001/out.pdf",
  );
  // Completion is correlated by chrome.downloads.download's returned ID even
  // if onCreated raced before the Promise resolved.
  await h.downloads.complete(701);
  const complete = h.frames().find((f) => f.type === "download_complete");
  expect(complete?.job_id).toBe("job_article_0001");
  expect(complete?.payload["filename"]).toBe("out.pdf");
  expect(complete?.payload["size_bytes"]).toBe(12345);
});

test("a complete event over an in-progress record reports nothing and frees the queue at the drive deadline", async () => {
  const h = makeMapHarness();
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_stale_0001", { title: EXPECTED_TITLE }));
  const tabID = await landOnProvider(h, "job_stale_0001");
  await h.downloads.determine(701);
  await h.port.inbound(offer("job_stale_0002", { title: EXPECTED_TITLE }));
  const job = (id: string) => h.backend.store.activeJobs.find((j) => j.job_id === id);
  const fileFrames = () => h.frames().filter((f) => f.type === "download_started" || f.type === "download_complete");
  expect(job("job_stale_0002")?.tab_id).toBe(-1);

  // The record never catches up and no metadata event follows.
  await h.downloads.onChanged.emit({ id: 701, state: { current: "complete" } });
  expect(fileFrames()).toEqual([]);
  expect(job("job_stale_0001")?.download_initiated).toBe(true);
  expect(job("job_stale_0002")?.tab_id).toBe(-1);

  h.clock.now += 3 * 60_000;
  for (const timer of h.timers.filter((t) => t.ms === 3 * 60_000)) await timer.fn();
  expect(job("job_stale_0002")?.tab_id).toBeGreaterThanOrEqual(0);
  expect(job("job_stale_0001")).toMatchObject({ tab_id: tabID, download_initiated: true });
  expect(fileFrames()).toEqual([]);
  expect(h.downloads.started).toHaveLength(1);

  // The exact ID still belongs to its own job, and reports once.
  await h.downloads.complete(701);
  await h.downloads.complete(701);
  expect(fileFrames().map((f) => [f.type, f.job_id, f.payload["download_id"]])).toEqual([
    ["download_started", "job_stale_0001", 701],
    ["download_complete", "job_stale_0001", 701],
  ]);
});

test("declared shadow click reclassifies an in-page terms gate", async () => {
  const clickSpec: AdapterSpec = {
    id: "jstor",
    version: "0.1.0",
    hosts: [PROVIDER],
    classify: [{ kind: "article", all: ["mfe-download"] }],
    download: {
      selector: "mfe-download",
      requireKind: "article",
      workTarget: { kind: "opaque" },
      method: "click",
      shadowSelector: "#button-element",
      postClickWaitFor: ".terms[open]",
      postClickTimeoutMs: 3000,
    },
  };
  const h = makeMapHarness([clickSpec]);
  h.scripting.verdictQueue.push(
    { kind: "article", adapter_id: "jstor", adapter_version: "0.1.0", evidence: [] },
    { kind: "article", adapter_id: "jstor", adapter_version: "0.1.0", evidence: [] },
    { kind: "terms", adapter_id: "jstor", adapter_version: "0.1.0", evidence: [] },
  );
  await h.bridge.start();
  await h.port.inbound(offer("job_jstor_terms_0001"));
  const tabID = await landOnProvider(h, "job_jstor_terms_0001");

  expect(h.scripting.clicked).toEqual([
    { tabId: tabID, selector: "mfe-download", shadowSelector: "#button-element" },
  ]);
  expect(h.backend.store.activeJobs[0]?.download_initiated).toBe(true);

  const outcome = h.frames().find((f) => f.type === "provider_outcome");
  expect(outcome?.payload["outcome"]).toBe("terms_acceptance_required");
  expect(outcome?.payload["adapter_version"]).toBe("0.1.0");
  expect(h.scripting.plannedTabs.length).toBe(3);
  expect(h.downloads.started).toHaveLength(0);
});
test("declared provider modal follow-up stays inside the one click helper", async () => {
  const clickSpec: AdapterSpec = {
    id: "ebsco",
    version: "0.1.0",
    hosts: [PROVIDER],
    classify: [{ kind: "article", all: ["meta[name='citation_title']"] }],
    download: {
      selector: "[data-auto='download']",
      requireKind: "article",
      method: "click",
      workTarget: { kind: "opaque" },
      followupSelector: "[data-auto='confirm-download']",
      postClickTimeoutMs: 3000,
    },
  };
  const h = makeMapHarness([clickSpec]);
  h.scripting.verdict = {
    kind: "article",
    adapter_id: "ebsco",
    adapter_version: "0.1.0",
    evidence: [],
  };
  await h.bridge.start();
  await h.port.inbound(offer("job_ebsco_click_0001"));
  const tabID = await landOnProvider(h, "job_ebsco_click_0001");

  expect(h.scripting.clicked).toEqual([
    {
      tabId: tabID,
      selector: "[data-auto='download']",
      followupSelector: "[data-auto='confirm-download']",
    },
  ]);
  expect(h.scripting.rawClickArgs).toEqual([
    [
      "[data-auto='download']",
      null,
      null,
      3000,
      "[data-auto='confirm-download']",
    ],
  ]);
  expect(h.backend.store.activeJobs[0]?.download_initiated).toBe(true);
  expect(h.downloads.started).toHaveLength(0);
});
test("click downloads correlate by adapter when concurrent handoffs share provider hosts", async () => {
  const jstor: AdapterSpec = {
    id: "jstor",
    version: "0.1.0",
    hosts: ["www.jstor.org"],
    classify: [{ kind: "article", all: [".download"] }],
    download: { selector: ".download", requireKind: "article", method: "click", workTarget: { kind: "opaque" } },
  };
  const ebsco: AdapterSpec = {
    id: "ebsco",
    version: "0.1.0",
    hosts: ["research.ebsco.com"],
    classify: [{ kind: "article", all: [".download"] }],
    download: { selector: ".download", requireKind: "article", method: "click", workTarget: { kind: "opaque" } },
  };
  const providerHosts = ["www.jstor.org", "research.ebsco.com"];
  const h = makeMapHarness([jstor, ebsco]);
  h.scripting.verdictQueue.push(
    { kind: "article", adapter_id: "jstor", adapter_version: "0.1.0", evidence: [] },
    { kind: "article", adapter_id: "ebsco", adapter_version: "0.1.0", evidence: [] },
  );
  await h.bridge.start();
  // Evidence is per-origin now: both offers carry OPENURL, so one release-grade
  // observation of that resolver authorizes both queued handoffs.
  await h.bridge.recordFreshSessionEvidence({
    origin: new URL(OPENURL).origin,
    observedAt: h.clock.now,
    generation: 1,
    source: "live_tab",
  });
  await h.port.inbound(offer("job_jstor_concurrent_0001", undefined, providerHosts));
  const firstTab = await landOnProvider(h, "job_jstor_concurrent_0001", "www.jstor.org");

  // The second same-provider handoff is accepted but remains queued behind
  // the first drive. Its effect must not be attempted against the first tab.
  await h.port.inbound(offer("job_ebsco_concurrent_0001", undefined, providerHosts));
  expect(h.backend.store.activeJobs.find((job) => job.job_id === "job_ebsco_concurrent_0001")).toMatchObject({
    tab_id: -1,
    status: "accepted",
  });
  expect(h.tabs.list()).toHaveLength(1);

  const firstItem: DownloadItemLike = {
    id: 900,
    url: "blob:https://www.jstor.org/download",
    referrer: "https://www.jstor.org/c/record",
    filename: "/Users/test/Downloads/JSTOR-FullText.pdf",
    state: "in_progress",
  };
  let firstSuggested: { filename: string; conflictAction: "uniquify" } | undefined;
  await h.downloads.onDeterminingFilename.emit(firstItem, (value) => {
    firstSuggested = value;
  });
  expect(firstSuggested).toEqual({
    filename: "papio/job_jstor_concurrent_0001/JSTOR-FullText.pdf",
    conflictAction: "uniquify",
  });
  expect(h.backend.store.activeJobs.find((job) => job.job_id === "job_jstor_concurrent_0001")?.adapter_id).toBe(
    "jstor",
  );

  // Settle the first effect; only then may the queued handoff acquire a tab.
  await h.bridge.requestCancel("job_jstor_concurrent_0001");
  const secondTab = await landOnProvider(h, "job_ebsco_concurrent_0001", "research.ebsco.com");

  const item: DownloadItemLike = {
    id: 901,
    url: "blob:https://research.ebsco.com/download",
    referrer: "https://research.ebsco.com/c/record",
    filename: "/Users/test/Downloads/EBSCO-FullText.pdf",
    state: "in_progress",
  };
  let suggested: { filename: string; conflictAction: "uniquify" } | undefined;
  await h.downloads.onDeterminingFilename.emit(item, (value) => {
    suggested = value;
  });

  expect(secondTab).not.toBe(firstTab);
  expect(suggested).toEqual({
    filename: "papio/job_ebsco_concurrent_0001/EBSCO-FullText.pdf",
    conflictAction: "uniquify",
  });
  expect(h.backend.store.activeJobs.find((job) => job.job_id === "job_jstor_concurrent_0001")).toBeUndefined();
  expect(h.backend.store.activeJobs.find((job) => job.job_id === "job_ebsco_concurrent_0001")?.adapter_id).toBe(
    "ebsco",
  );
});



test("filename steering also handles determination before the download ID returns", async () => {
  const h = makeMapHarness();
  h.downloads.determineBeforeReturn = true;
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_early_name_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_early_name_0001");
  expect(h.downloads.items.get(701)?.filename).toBe(
    "/Users/test/Downloads/papio/job_early_name_0001/out.pdf",
  );
});

/** One adapter job whose downloads.download call has started and not returned. */
async function pendingAPIStart(jobID: string) {
  const h = makeMapHarness();
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  const api = Promise.withResolvers<number>();
  const called = Promise.withResolvers<string>();
  h.downloads.download = (options) => {
    called.resolve(options.url);
    return api.promise;
  };
  await h.bridge.start();
  await h.port.inbound(offer(jobID, { title: EXPECTED_TITLE }));
  const landed = landOnProvider(h, jobID);
  const url = await called.promise;
  const ask = (id: number, byExtensionId?: string) => {
    const names: (string | undefined)[] = [];
    const answered = Promise.withResolvers<void>();
    const held = h.downloads.onDeterminingFilename.dispatch(
      { id, url, filename: "out.pdf", state: "in_progress", ...(byExtensionId === undefined ? {} : { byExtensionId }) },
      (s) => {
        names.push(s?.filename);
        answered.resolve();
      },
    ).includes(true);
    return { held, names, answered: answered.promise };
  };
  return { h, api, landed, ask };
}

test("while an API download starts, only papio's own downloads are held and only the returned ID is steered", async () => {
  const { api, landed, ask } = await pendingAPIStart("job_held_name_0001");
  // The same address, downloaded by the user or by another extension.
  for (const other of [ask(810), ask(811, "other-extension")]) {
    expect(other.held).toBe(false);
    expect(other.names).toEqual([]);
  }
  const unrelated = ask(812, "papio-extension-id");
  const own = ask(813, "papio-extension-id");
  expect([unrelated.held, own.held]).toEqual([true, true]);
  api.resolve(813);
  await Promise.all([landed, unrelated.answered, own.answered]);
  expect(unrelated.names).toEqual([undefined]);
  expect(own.names).toEqual(["papio/job_held_name_0001/out.pdf"]);
});

test("a rejected API start releases the held filename unchanged", async () => {
  const { api, landed, ask } = await pendingAPIStart("job_held_fail_0001");
  const own = ask(820, "papio-extension-id");
  api.reject(new Error("download blocked"));
  await Promise.all([landed, own.answered]);
  expect(own.names).toEqual([undefined]);
});

test("a held filename is released once when the API ID never comes in time", async () => {
  const { h, api, landed, ask } = await pendingAPIStart("job_held_late_0001");
  const from = h.timers.length;
  const own = ask(830, "papio-extension-id");
  const bound = h.timers.slice(from);
  expect(bound).toHaveLength(1);
  await bound[0]!.fn();
  await own.answered;
  expect(own.names).toEqual([undefined]);
  api.resolve(830);
  await landed;
  expect(own.names).toEqual([undefined]);
});

test("a held filename does not wait for another job's API start", async () => {
  const { h, api, landed, ask } = await pendingAPIStart("job_held_pair_0001");
  h.downloads.download = () => new Promise<number>(() => {});
  void Reflect.get(h.bridge, "startTrackedDownload").call(h.bridge, "job_held_pair_0002", {},
    { url: "https://unrelated.example/slow.pdf" });
  const own = ask(840, "papio-extension-id");
  api.resolve(840);
  await Promise.all([landed, own.answered]);
  expect(own.names).toEqual(["papio/job_held_pair_0001/out.pdf"]);
});

test("classification is gated on an optional-host-permission grant", async () => {
  const h = makeMapHarness();
  h.permissions.granted = false;
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_nogrant_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_nogrant_0001");
  expect(h.scripting.plannedTabs.length).toBe(0);
  expect(h.downloads.started.length).toBe(0);
  expect(h.permissions.checks).toContainEqual([`https://${PROVIDER}/*`]);
});

test("no registered adapter for the host stays assisted (no injection)", async () => {
  const h = makeMapHarness([]);
  h.scripting.verdict = { kind: "article", adapter_id: "x", adapter_version: "0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_noadapter_0001"));
  await landOnProvider(h, "job_noadapter_0001");
  expect(h.scripting.plannedTabs.length).toBe(0);
});

test("terms/no_entitlement/wrong_work map to their provider outcomes", async () => {
  const cases: { kind: PageVerdict["kind"]; outcome: string }[] = [
    { kind: "terms", outcome: "terms_acceptance_required" },
    { kind: "no_entitlement", outcome: "no_entitlement" },
    { kind: "wrong_work", outcome: "wrong_work" },
    { kind: "wrong_work_check", outcome: "wrong_work" },
  ];
  for (const c of cases) {
    const h = makeMapHarness();
    h.scripting.verdict = { kind: c.kind, adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
    await h.bridge.start();
    const jobID = `job_${c.kind}_0001`;
    await h.port.inbound(offer(jobID));
    await landOnProvider(h, jobID);
    const outcome = h.frames().find((f) => f.type === "provider_outcome");
    expect(outcome?.payload["outcome"]).toBe(c.outcome);
    expect(outcome?.payload["adapter_version"]).toBe("0.3.1");
    expect(h.downloads.started.length).toBe(0);
  }
});

test("login verdict stays auth_pending — no outcome frame, no click", async () => {
  const h = makeMapHarness();
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_login_0001"));
  await landOnProvider(h, "job_login_0001");
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);
  expect(h.downloads.started.length).toBe(0);
});

// Federated login-routing: on a login wall, when the adapter declares a
// federatedLogin route and the offer carried the institution entityID, papio
// navigates the handoff tab straight to the IdP (auto-selecting the institution)
// — credential entry still stays with the human.
const FED_LOGIN_SPEC: AdapterSpec = {
  id: "proquest",
  version: "1.0.0",
  hosts: [PROVIDER],
  classify: [{ kind: "login", all: ["#login-form"] }],
  download: { selector: "a.download-pdf", requireKind: "article", method: "href", workTarget: { kind: "opaque" } },
  termsAccept: { modalSelector: "div.terms[open]", textAny: ["accept and download"] },
  federatedLogin: "https://sp.example/Shibboleth.sso/DS?entityID={entityID}&target=https://sp.example/home",
};

// Account-id unlock (ProQuest): on a login wall, appending ?accountid=<id> to
// the current URL unlocks institutional access with no sign-in. Preferred over
// the federated route when the offer carries an account id.
const ACCT_SPEC: AdapterSpec = {
  id: "proquest",
  version: "1.0.0",
  hosts: [PROVIDER],
  classify: [{ kind: "login", all: ["#login-form"] }],
  accountIdParam: "accountid",
  federatedLogin: "https://sp.example/Shibboleth.sso/DS?entityID={entityID}&target=https://sp.example/home",
};

test("login verdict appends the account id to the current URL, preferring it over federated login", async () => {
  const h = makeMapHarness([ACCT_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_acct_0001", undefined, [PROVIDER], "https://idp.example.edu/entity", "12345"));
  const tabID = await landOnProvider(h, "job_acct_0001", PROVIDER, `https://${PROVIDER}/openurl/handler/x`);
  const nav = h.tabs.navigations.map((navigation) => navigation.url);
  expect(nav).toContain(`https://${PROVIDER}/openurl/handler/x?accountid=12345`);
  // Account id preferred: no federated (DS) navigation.
  expect(nav.some((u) => u?.includes("Shibboleth.sso/DS"))).toBe(false);
});

test("account id unlock does not fire without an offer account id (falls back to federated)", async () => {
  const h = makeMapHarness([ACCT_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_acct_noacct_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_acct_noacct_0001", PROVIDER, `https://${PROVIDER}/openurl/handler/x`);
  const nav = h.tabs.navigations.map((navigation) => navigation.url);
  expect(nav.some((u) => u?.includes("accountid="))).toBe(false);
  expect(nav.some((u) => u?.includes("Shibboleth.sso/DS"))).toBe(true);
});

test("login verdict routes the handoff tab to the federated login with the offer entityID", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fedlogin_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_fedlogin_0001");
  expect(h.tabs.navigations).toContainEqual({
    tabID,
    url: "https://sp.example/Shibboleth.sso/DS?entityID=https%3A%2F%2Fidp.example.edu%2Fentity&target=https://sp.example/home",
  });
  // Still a human sign-in step: no outcome, no download.
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);
  expect(h.downloads.started.length).toBe(0);
});

test("login verdict does not route without an offer entityID", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fedlogin_noent_0001"));
  await landOnProvider(h, "job_fedlogin_noent_0001");
  expect(h.tabs.navigations.some((navigation) => navigation.url !== undefined)).toBe(false);
});

test("login verdict does not re-route while the human is signing in (latched)", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fedlogin_latch_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  await landOnProvider(h, "job_fedlogin_latch_0001");
  await landOnProvider(h, "job_fedlogin_latch_0001");
  const routes = h.tabs.navigations;
  expect(routes.length).toBe(1);
});
test("duplicate loading callbacks for papio's own federated route are not operator evidence", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fedlogin_route_race_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_fedlogin_route_race_0001");
  const route = "https://sp.example/Shibboleth.sso/DS?entityID=https%3A%2F%2Fidp.example.edu%2Fentity&target=https://sp.example/home";
  await h.tabs.update(tabID, { url: route });
  await h.tabs.update(tabID, { url: route });
  await h.tabs.userNavigate(tabID, `https://${PROVIDER}/pqdweb?doc=route-race`);
  expect(h.tabs.navigations.filter((navigation) => navigation.url === OPENURL)).toHaveLength(0);
});


test("federated login return re-drives the openurl once, warm, to reach the article", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fedredrive_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_fedredrive_0001");
  // Simulate the federated round-trip: tab goes to the IdP, then returns.
  await h.tabs.completeNavigation(tabID, "https://sp.example/Shibboleth.sso/DS?entityID=https%3A%2F%2Fidp.example.edu%2Fentity&target=https://sp.example/home");
  const idp = "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO";
  await h.tabs.userNavigate(tabID, idp);
  expect(h.backend.store.activeJobs[0]?.status).toBe("auth_pending");
  const prov = `https://${PROVIDER}/pqdweb?doc=1`;
  await h.tabs.userNavigate(tabID, prov);
  await h.tabs.completeNavigation(tabID, prov);
  // On the auth return, papio re-drives the original openurl exactly once.
  const openurlDrives = h.tabs.navigations.filter((navigation) => navigation.url === OPENURL);
  expect(openurlDrives.length).toBe(1);
  expect(openurlDrives[0]?.tabID).toBe(tabID);
});
test("soft federated SPA return re-drives only after a non-login classification", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fed_soft_article_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_fed_soft_article_0001");
  await h.tabs.userNavigate(tabID, "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO");
  expect(h.backend.store.activeJobs[0]?.status).toBe("auth_pending");
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.tabs.userNavigate(tabID, `https://${PROVIDER}/pqdweb?doc=soft-article`);
  expect(h.tabs.navigations.filter((navigation) => navigation.url === OPENURL)).toHaveLength(1);
});

test("soft federated SPA return showing login does not re-drive", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fed_soft_login_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_fed_soft_login_0001");
  await h.tabs.userNavigate(tabID, "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO");
  await h.tabs.userNavigate(tabID, `https://${PROVIDER}/pqdweb?doc=soft-login`);

  expect(h.tabs.navigations.filter((navigation) => navigation.url === OPENURL)).toHaveLength(0);
});
test("federated auth evidence does not apply article, terms, or terminal verdicts", async () => {
  const kinds: PageVerdict["kind"][] = ["article", "terms", "no_entitlement", "wrong_work_check"];
  for (const [index, kind] of kinds.entries()) {
    const h = makeMapHarness([FED_LOGIN_SPEC]);
    h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
    await h.bridge.start();
    const jobID = `job_fed_evidence_only_${index}`;
    await h.port.inbound(offer(jobID, undefined, [PROVIDER], "https://idp.example.edu/entity"));
    const tabID = await landOnProvider(h, jobID);
    await h.tabs.userNavigate(tabID, "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO");
    h.scripting.verdict = { kind, adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
    await h.tabs.userNavigate(tabID, `https://${PROVIDER}/pqdweb?doc=evidence-only`);
    expect(h.tabs.navigations.filter((navigation) => navigation.url === OPENURL)).toHaveLength(1);
    expect(h.downloads.started).toHaveLength(0);
    expect(h.scripting.clicked).toHaveLength(0);
    expect(h.scripting.termsAccepts).toHaveLength(0);
    expect(h.frames().some((frame) => frame.type === "provider_outcome")).toBe(false);
  }
});
test("unknown federated soft return retries evidence after the DOM upgrades", async () => {
  const h = makeMapHarness([FED_LOGIN_SPEC]);
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_fed_evidence_retry_0001", undefined, [PROVIDER], "https://idp.example.edu/entity"));
  const tabID = await landOnProvider(h, "job_fed_evidence_retry_0001");
  await h.tabs.userNavigate(tabID, "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO");
  h.scripting.verdict = { kind: "unknown", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await h.tabs.userNavigate(tabID, `https://${PROVIDER}/pqdweb?doc=evidence-retry`);
  const evidenceTimer = h.timers.find((timer) => timer.ms === 2500);
  expect(evidenceTimer).toBeDefined();
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "1.0.0", evidence: [] };
  await evidenceTimer?.fn();
  expect(h.tabs.navigations.filter((navigation) => navigation.url === OPENURL)).toHaveLength(1);
  expect(h.downloads.started).toHaveLength(0);
});



test("unknown escalates to ui_changed only on the second observation ≥5s later", async () => {
  const h = makeMapHarness();
  h.scripting.verdict = { kind: "unknown", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound({
    protocol: "papio-browser/1", type: "hello_ack", msg_id: "hello_unknown_0001", seq: 1,
    payload: { daemon_version: MIN_DAEMON_VERSION, role: "holder" },
  });
  await h.port.inbound(offer("job_unknown_0001"));

  // First unknown: no outcome, streak recorded.
  await landOnProvider(h, "job_unknown_0001");
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);
  expect(h.backend.store.activeJobs[0]?.unknown_count).toBe(1);

  // Second unknown, ≥5s later: ui_changed emitted once.
  h.clock.now += 5000;
  await landOnProvider(h, "job_unknown_0001");
  const outcomes = h.frames().filter((f) => f.type === "provider_outcome");
  expect(outcomes.length).toBe(1);
  expect(outcomes[0]?.payload["outcome"]).toBe("ui_changed");
});

test("two unknowns <5s apart do not escalate", async () => {
  const h = makeMapHarness();
  h.scripting.verdict = { kind: "unknown", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_unknown_0002"));
  await landOnProvider(h, "job_unknown_0002");
  h.clock.now += 4000;
  await landOnProvider(h, "job_unknown_0002");
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);
});

test("a decisive verdict between two unknowns resets the streak", async () => {
  const h = makeMapHarness();
  await h.bridge.start();
  await h.port.inbound(offer("job_reset_0001"));

  h.scripting.verdict = { kind: "unknown", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await landOnProvider(h, "job_reset_0001");
  expect(h.backend.store.activeJobs[0]?.unknown_count).toBe(1);

  // A login page (decisive) breaks the streak.
  h.scripting.verdict = { kind: "login", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  h.clock.now += 6000;
  await landOnProvider(h, "job_reset_0001");
  expect(h.backend.store.activeJobs[0]?.unknown_count).toBe(0);

  // Next unknown starts a fresh streak (count 1), so no ui_changed yet.
  h.scripting.verdict = { kind: "unknown", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  h.clock.now += 6000;
  await landOnProvider(h, "job_reset_0001");
  expect(h.frames().some((f) => f.type === "provider_outcome")).toBe(false);
  expect(h.backend.store.activeJobs[0]?.unknown_count).toBe(1);
});

const URL_SPEC: AdapterSpec = {
  id: "urlprov",
  version: "1.0.0",
  hosts: [PROVIDER],
  classify: [],
  download: {
    selector: "button.dl",
    requireKind: "article",
    method: "url",
    workTarget: { kind: "opaque" },
    idPattern: "/stable/([^?#]+)",
    urlTemplate: "https://provider.example.edu/pdf/{id}.pdf",
    requiresTermsConsent: true,
  },
};
const URL_SPEC_FIXTURE_URL = `https://${PROVIDER}/stable/4093878`;

test("url-method adapter fetches the direct endpoint autonomously with terms consent", async () => {
  // JSTOR-class: the entitled PDF is at a constructible URL. With consent,
  // fetch it via the downloads API — no click, no gesture.
  const h = makeMapHarness([URL_SPEC]);
  h.scripting.documentURL = URL_SPEC_FIXTURE_URL;
  h.settings.consent = "accept";
  h.scripting.constructedURL = "https://provider.example.edu/pdf/4093878.pdf";
  h.scripting.verdict = { kind: "article", adapter_id: "urlprov", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_url_0001"));
  await landOnProvider(h, "job_url_0001", PROVIDER, URL_SPEC_FIXTURE_URL);

  expect(h.scripting.clicked.length).toBe(0); // no gesture click
  expect(h.downloads.started.length).toBe(1);
  expect(h.downloads.started[0]?.url).toBe("https://provider.example.edu/pdf/4093878.pdf");
  expect(h.backend.store.activeJobs[0]?.download_initiated).toBe(true);
});

test("url-method adapter stays assisted (prompts, no fetch) without terms consent", async () => {
  const h = makeMapHarness([URL_SPEC]);
  h.scripting.documentURL = URL_SPEC_FIXTURE_URL;
  // consent undefined -> gate stays human
  h.scripting.verdict = { kind: "article", adapter_id: "urlprov", adapter_version: "1.0.0", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_url_0002"));
  await landOnProvider(h, "job_url_0002", PROVIDER, URL_SPEC_FIXTURE_URL);

  expect(h.downloads.started.length).toBe(0); // no autonomous fetch
  expect(h.backend.store.activeJobs[0]?.needs_terms_consent).toBe(true);
  expect(h.backend.store.activeJobs[0]?.download_initiated).not.toBe(true);
  const prompts = h.frames().filter((f) => f.type === "provider_outcome" && f.payload["outcome"] === "terms_acceptance_required");
  expect(prompts.length).toBeGreaterThanOrEqual(1);
});

test("resolveDownloadURL (url): builds the endpoint from a multi-group template + gate", async () => {
  const win = new Window({ url: "https://www.jstor.org/stable/4093878?seq=1" });
  win.document.body.innerHTML = "<button class='dl'></button>";
  const prev = { document: globalThis.document, location: globalThis.location };
  Object.assign(globalThis, { document: win.document, location: { href: "https://www.jstor.org/stable/4093878?seq=1" } });
  try {
    expect(await resolveDownloadURL("button.dl", "/stable/([^?#]+)", "https://www.jstor.org/stable/pdf/{id}.pdf", null)).toBe(
      "https://www.jstor.org/stable/pdf/4093878.pdf",
    );
    // entitlement gate: control absent -> null (never fetch a non-downloadable page)
    win.document.body.innerHTML = "";
    expect(await resolveDownloadURL("button.dl", null, "https://x/y.pdf", null)).toBeNull();
  } finally {
    Object.assign(globalThis, prev);
  }
});

test("resolveDownloadURL (api): fetches the aggregator JSON and extracts the PDF URL", async () => {
  // EBSCO's exact two-step: viewer URL -> aggregator API (JSON {url}) -> content URL.
  const win = new Window({ url: "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details" });
  win.document.body.innerHTML = "<div id='v'></div>";
  let fetched = "";
  const prev = { document: globalThis.document, location: globalThis.location, fetch: globalThis.fetch };
  Object.assign(globalThis, {
    document: win.document,
    location: { href: "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details" },
    fetch: async (u: string) => {
      fetched = u;
      return { ok: true, json: async () => ({ url: "https://content.ebscohost.com/cds/retrieve?content=TOKEN" }) } as Response;
    },
  });
  try {
    const url = await resolveDownloadURL(
      "#v",
      "/c/([^/]+)/viewer/pdf/([^/?#]+)",
      "https://research.ebsco.com/api/researcher-edge-aggregator/v1/records/{2}/fulltext/pdf?sourceRecordId={2}&opid={1}&intent=view",
      "url",
    );
    expect(fetched).toBe(
      "https://research.ebsco.com/api/researcher-edge-aggregator/v1/records/mhqkskujrf/fulltext/pdf?sourceRecordId=mhqkskujrf&opid=6to2aa&intent=view",
    );
    expect(url).toBe("https://content.ebscohost.com/cds/retrieve?content=TOKEN");
  } finally {
    Object.assign(globalThis, prev);
  }
});

test("resolveDownloadURL (api): aggregator fetch carries an abort signal", async () => {
  const win = new Window({ url: "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details" });
  win.document.body.innerHTML = "<div id='v'></div>";
  const seen: unknown[] = [];
  const prev = { document: globalThis.document, location: globalThis.location, fetch: globalThis.fetch };
  Object.assign(globalThis, {
    document: win.document,
    location: { href: "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details" },
    fetch: async (...args: unknown[]) => {
      seen.push(args[1]);
      return { ok: true, json: async () => ({ url: "https://content.ebscohost.com/cds/retrieve?content=TOKEN" }) } as Response;
    },
  });
  try {
    const url = await resolveDownloadURL(
      "#v",
      "/c/([^/]+)/viewer/pdf/([^/?#]+)",
      "https://research.ebsco.com/api/researcher-edge-aggregator/v1/records/{2}/fulltext/pdf?sourceRecordId={2}&opid={1}&intent=view",
      "url",
    );
    expect(url).toBe("https://content.ebscohost.com/cds/retrieve?content=TOKEN");
    expect(seen).toHaveLength(1);
    expect((seen[0] as { signal?: unknown } | undefined)?.signal).toBeInstanceOf(AbortSignal);
  } finally {
    Object.assign(globalThis, prev);
  }
});

test("resolveDownloadURL (api): a hanging aggregator fetch resolves null once the bound fires", async () => {
  const win = new Window({ url: "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details" });
  win.document.body.innerHTML = "<div id='v'></div>";
  const timers: Array<() => void> = [];
  const prev = {
    document: globalThis.document,
    location: globalThis.location,
    fetch: globalThis.fetch,
    setTimeout: globalThis.setTimeout,
    clearTimeout: globalThis.clearTimeout,
  };
  Object.assign(globalThis, {
    document: win.document,
    location: { href: "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details" },
    // A provider endpoint that accepts the connection and then hangs: it
    // never resolves until the abort signal fires.
    fetch: (...args: unknown[]) => {
      const { promise, reject } = Promise.withResolvers<never>();
      const signal = (args[1] as { signal?: AbortSignal } | undefined)?.signal;
      signal?.addEventListener("abort", () => reject(new DOMException("The operation was aborted.", "AbortError")), { once: true });
      return promise;
    },
    setTimeout: ((fn: () => void) => {
      timers.push(fn);
      return timers.length;
    }) as typeof setTimeout,
    clearTimeout: (() => {}) as typeof clearTimeout,
  });
  try {
    const pending = resolveDownloadURL(
      "#v",
      "/c/([^/]+)/viewer/pdf/([^/?#]+)",
      "https://research.ebsco.com/api/researcher-edge-aggregator/v1/records/{2}/fulltext/pdf?sourceRecordId={2}&opid={1}&intent=view",
      "url",
    );
    for (let i = 0; i < 200 && timers.length === 0; i += 1) await Promise.resolve();
    // No bound armed means no abort signal was threaded: the old code would
    // hang here instead of resolving null.
    expect(timers.length).toBeGreaterThan(0);
    for (const timer of timers) timer();
    expect(await pending).toBeNull();
  } finally {
    Object.assign(globalThis, prev);
  }
});

test("cross-origin api download is relocated into papio/<job>/ via the ID bound at onCreated", async () => {
  const h = makeMapHarness();
  // Chrome fires onCreated (pre-redirect) before asking for the filename.
  h.downloads.emitOnCreated = true;
  // The provider's entitled download redirects to a different origin, so the
  // determine-time URL no longer matches the pending offer (the EBSCO case:
  // research.ebsco.com -> content.ebscohost.com).
  h.downloads.crossOriginRedirect = "https://content.ebscohost.com/cds/retrieve?content=signed";
  // The filename is determined before downloads.download resolves, so the
  // initiation code has not tracked the returned ID yet — only onCreated has.
  h.downloads.determineBeforeReturn = true;
  h.scripting.verdict = { kind: "article", adapter_id: "proquest", adapter_version: "0.3.1", evidence: [] };
  await h.bridge.start();
  await h.port.inbound(offer("job_xorigin_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(h, "job_xorigin_0001");
  // Despite the cross-origin determine URL (no pending-URL match) and the ID
  // not yet tracked by the initiation code, the file lands under papio/<job>/
  // because onCreated bound the download ID to the job synchronously.
  expect(h.downloads.items.get(701)?.filename).toBe(
    "/Users/test/Downloads/papio/job_xorigin_0001/out.pdf",
  );
});

test("delegated api-method download with no armed grab binds at onCreated and relocates", async () => {
  const ebscoSpec = adapters.find((a) => a.id === "ebsco") as AdapterSpec;
  const h = makeMapHarness([ebscoSpec]);
  h.scripting.verdict = {
    kind: "article",
    adapter_id: "ebsco",
    adapter_version: ebscoSpec.version,
    evidence: [],
  };
  h.scripting.documentURL =
    "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details";
  h.scripting.constructedURL = "https://content.ebscohost.com/cds/retrieve?content=TOKEN";
  h.downloads.emitOnCreated = true;
  h.downloads.crossOriginRedirect =
    "https://content.ebscohost.com/cds/retrieve?content=signed";
  h.downloads.determineBeforeReturn = true;
  await h.bridge.start();
  await h.port.inbound(offer("job_api_nograb_0001", { title: EXPECTED_TITLE }));
  await landOnProvider(
    h,
    "job_api_nograb_0001",
    "research.ebsco.com",
    "https://research.ebsco.com/c/6to2aa/viewer/pdf/mhqkskujrf?route=details",
  );
  expect(h.downloads.items.get(701)?.filename).toBe(
    "/Users/test/Downloads/papio/job_api_nograb_0001/out.pdf",
  );
});

// Primo NDE renders Ex Libris's own "Get PDF" delivery anchor on entitled and
// Open Access full-display records; the language-independent key is the
// /discovery/sourceRecord href, and the live anchor carries the delivery
// query that sanitizeFixture strips from the stored capture.
const primoRecord = loadFixture("primo", "success");
test.skipIf(primoRecord === null)(
  "captured Primo record classifies on its Get PDF delivery anchor",
  () => {
    const record = primoRecord as Document;
    const spec = adapters.find((a) => a.id === "primo") as AdapterSpec;
    const verdict = classifyFixture(record, spec);
    expect(verdict.kind).toBe("article");
    const rule = spec.download as DownloadRule;
    expect(rule.method).toBe("href");
    const anchor = record.querySelector(rule.selector);
    expect(anchor?.getAttribute("aria-label") ?? "").toContain("Get PDF");
    expect(anchor?.getAttribute("href") ?? "").toContain("/discovery/sourceRecord");
  },
);
test.skipIf(primoRecord === null)(
  "a Primo page without the delivery anchor stays assisted",
  () => {
    const record = primoRecord as Document;
    const spec = adapters.find((a) => a.id === "primo") as AdapterSpec;
    const stripped = record.cloneNode(true) as Document;
    for (const el of Array.from(stripped.querySelectorAll("a.anchor-tag-style[href*='/discovery/sourceRecord']"))) {
      el.remove();
    }
    expect(classifyFixture(stripped, spec).kind).not.toBe("article");
  },
);

// ClinicalKey's SPA renders a stable watermarked-PDF download anchor on
// entitled full-text articles; method href rides the site's own endpoint
// with session cookies.
const clinicalKeyArticle = loadFixture("clinicalkey", "success");
test.skipIf(clinicalKeyArticle === null)(
  "captured ClinicalKey article classifies on its watermarked PDF anchor",
  () => {
    const article = clinicalKeyArticle as Document;
    const spec = adapters.find((a) => a.id === "clinicalkey") as AdapterSpec;
    expect(classifyFixture(article, spec).kind).toBe("article");
    const rule = spec.download as DownloadRule;
    expect(rule.method).toBe("href");
    const anchor = article.querySelector(rule.selector);
    expect(anchor?.getAttribute("href") ?? "").toMatch(
      /\/service\/content\/pdf\/watermarked\/.+\.pdf$/,
    );
  },
);
test.skipIf(clinicalKeyArticle === null)(
  "a ClinicalKey page without the download anchor stays assisted",
  () => {
    const article = clinicalKeyArticle as Document;
    const spec = adapters.find((a) => a.id === "clinicalkey") as AdapterSpec;
    const stripped = article.cloneNode(true) as Document;
    for (const el of Array.from(stripped.querySelectorAll("a[data-testid='pdf-download-link']"))) el.remove();
    expect(classifyFixture(stripped, spec).kind).not.toBe("article");
  },
);


const mdpiArticle = loadFixture("mdpi", "success");
test.skipIf(mdpiArticle === null)(
  "captured MDPI article classifies on its PDF metadata and download anchor",
  () => {
    const article = mdpiArticle as Document;
    const spec = adapters.find((a) => a.id === "mdpi") as AdapterSpec;
    const verdict = classifyFixture(article, spec);
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("mdpi");
    const rule = spec.download as DownloadRule;
    expect(rule.method).toBe("href");
    expect(article.querySelector(rule.selector)?.getAttribute("href")).toBe(
      "/2227-7102/12/6/369/pdf",
    );
  },
);

test.skipIf(mdpiArticle === null)(
  "an MDPI metadata shell without the provider download anchor stays assisted",
  () => {
    const article = (mdpiArticle as Document).cloneNode(true) as Document;
    const spec = adapters.find((a) => a.id === "mdpi") as AdapterSpec;
    for (const anchor of Array.from(article.querySelectorAll("a.UD_ArticlePDF"))) anchor.remove();
    expect(classifyFixture(article, spec).kind).toBe("unknown");
  },
);

const hogrefeArticle = loadFixture("hogrefe", "success");
test.skipIf(hogrefeArticle === null)(
  "captured Hogrefe article classifies on its direct PDF anchor",
  () => {
    const article = hogrefeArticle as Document;
    const spec = adapters.find((a) => a.id === "hogrefe") as AdapterSpec;
    const verdict = classifyFixture(article, spec);
    expect(verdict.kind).toBe("article");
    expect(verdict.adapter_id).toBe("hogrefe");
    const rule = spec.download as DownloadRule;
    expect(rule.method).toBe("href");
    expect(article.querySelector(rule.selector)?.getAttribute("href")).toBe(
      "/doi/pdf/10.1024/2673-8627/a000074?download=true",
    );
  },
);

test.skipIf(hogrefeArticle === null)(
  "a Hogrefe page without the direct PDF anchor stays assisted",
  () => {
    const article = (hogrefeArticle as Document).cloneNode(true) as Document;
    const spec = adapters.find((a) => a.id === "hogrefe") as AdapterSpec;
    for (const anchor of Array.from(article.querySelectorAll("a[href^='/doi/pdf/']"))) anchor.remove();
    expect(classifyFixture(article, spec).kind).toBe("unknown");
  },
);
// The Primo discovery record page is the resolver papio drives to itself. A
// record the library does not hold carries no marker naming that fact: the
// availability control and its "Get it for me from other libraries" label also
// appear on a held record. The source link is the only difference, and it can
// paint later, so the negative rule participates only at the settle deadline.
const primoSpec = (): AdapterSpec =>
  adapters.find((a) => a.id === "primo") as AdapterSpec;

test.skipIf(!fixtureExists("primo", "no-entitlement"))(
  "a captured Primo record with no source link is named unentitled, not drift",
  () => {
    const page = loadFixture("primo", "no-entitlement") as Document;
    expect(
      page.querySelectorAll(
        "nde-record-availability .available-at-button",
      ),
    ).toHaveLength(1);
    const verdict = classifyFixture(page, primoSpec());
    expect(verdict.kind).toBe("no_entitlement");
    expect(verdict.adapter_id).toBe("primo");
  },
);

test.skipIf(!fixtureExists("primo", "success"))(
  "a held Primo record still classifies as an article",
  () => {
    const page = loadFixture("primo", "success") as Document;
    expect(
      page.querySelectorAll(
        "nde-record-availability .available-at-button",
      ),
    ).toHaveLength(1);
    expect(classifyFixture(page, primoSpec()).kind).toBe("article");
  },
);

test("a Primo shell that never rendered its record availability stays unknown", () => {
  const shell = parseHTML(
    "<html><body><div id='searchBar'></div></body></html>",
  );
  expect(classifyFixture(shell, primoSpec()).kind).toBe("unknown");
});

test("the Primo budget is the resolver-hop ceiling, not the default", () => {
  expect(primoSpec().settleTimeoutMs).toBe(15000);
});

async function withLiveAdapterPage<T>(
  html: string,
  run: (
    win: Window,
    pageSetTimeout: typeof globalThis.setTimeout,
  ) => Promise<T>,
): Promise<T> {
  const win = new Window({
    url: "https://primo.exlibrisgroup.com/nde/fulldisplay",
  });
  win.document.write(html);
  win.document.close();
  const prev = {
    document: globalThis.document,
    MutationObserver: globalThis.MutationObserver,
    setTimeout: globalThis.setTimeout,
    clearTimeout: globalThis.clearTimeout,
  };
  Object.assign(globalThis, {
    document: win.document,
    MutationObserver: win.MutationObserver,
    setTimeout: win.setTimeout.bind(win),
    clearTimeout: win.clearTimeout.bind(win),
  });
  try {
    return await run(
      win,
      win.setTimeout.bind(win) as typeof globalThis.setTimeout,
    );
  } finally {
    Object.assign(globalThis, prev);
    win.close();
  }
}

const liveClassifierKind = async (
  spec: AdapterSpec,
  html: string,
  mutate?: (
    win: Window,
    pageSetTimeout: typeof globalThis.setTimeout,
  ) => Promise<void>,
): Promise<string> =>
  withLiveAdapterPage(html, async (win, pageSetTimeout) => {
    const pending = planExecution(null, spec, {}, { access_mode: "delegated" });
    await mutate?.(win, pageSetTimeout);
    const settled = await pending;
    if ("assisted" in settled)
      throw new Error("live classifier unexpectedly returned an assisted plan");
    return settled.verdict.kind;
  });

test("another ready rule cannot wake a deadline-only rule early", async () => {
  const spec: AdapterSpec = {
    id: "proquest",
    version: "0.0.0",
    hosts: ["www.proquest.com"],
    settleTimeoutMs: 300,
    classify: [
      {
        kind: "no_entitlement",
        all: [".availability"],
        deferUntilDeadline: true,
      },
      { kind: "login", all: [".login"] },
    ],
  };
  const html =
    "<html><body><i class='availability'></i><i class='login'></i></body></html>";
  expect(await liveClassifierKind(spec, html)).toBe("login");
});

test("a late-hydrating non-article rule settles inside the 50 ms window", async () => {
  // The settle window is what stops a ready non-article rule from waiting out
  // the whole budget, and what lets a rule that hydrates just afterwards still
  // take the page. Three planners must be told apart here, and every one of
  // them is told apart by its VERDICT, never by a wall-clock margin. The page
  // starts with a `wrong_work_check` marker, which is non-deferred and so opens
  // the window on the planner's very first look; the higher-priority `login`
  // marker lands 15 ms later, inside the window; and a deferred
  // `no_entitlement` rule is matchable from the start but may only be consulted
  // at the deadline.
  //   - The planner this test pins classifies at the END of the window and
  //     answers "login": the login marker is there by then, and deferred rules
  //     are still excluded.
  //   - A planner with no window (`settleWindowMs = 0`) classifies before the
  //     login marker exists and answers "wrong_work_check".
  //   - A planner that only ever settles at the deadline classifies with
  //     deferred rules allowed and answers "no_entitlement".
  // The 15 ms interval needs no margin argument: these are timers in one event
  // loop, and an event loop runs due timers in due order however late it is
  // running, so the zero-width settle (due at +0 ms), the login insertion (due
  // at +15 ms) and the real settle (due at +50 ms) cannot be reordered by load.
  //
  // Nothing here waits on a MutationObserver callback: the window is opened by
  // markup that is already in the page. That is deliberate. When this case
  // hydrated its FIRST marker on a timer and relied on the observer to notice,
  // it failed about one run in six - happy-dom under `bun test` drops a
  // mutation callback outright every few dozen runs, and with no callback the
  // planner cannot settle early, answers "no_entitlement" at the 2000 ms
  // deadline, and fails an assertion that production code satisfies.
  const spec: AdapterSpec = {
    id: "proquest",
    version: "0.0.0",
    hosts: ["www.proquest.com"],
    settleTimeoutMs: 2000,
    classify: [
      {
        kind: "no_entitlement",
        all: [".availability"],
        deferUntilDeadline: true,
      },
      { kind: "login", all: [".login"] },
      { kind: "wrong_work_check", all: ["[data-mismatch]"] },
    ],
  };
  const html =
    "<html><body><i class='availability'></i><i data-mismatch></i></body></html>";
  const startedAt = Date.now();
  const kind = await liveClassifierKind(
    spec,
    html,
    async (win, pageSetTimeout) => {
      const hydrated = Promise.withResolvers<void>();
      pageSetTimeout(hydrated.resolve, 15);
      await hydrated.promise;
      win.document.body.insertAdjacentHTML("beforeend", "<i class='login'></i>");
    },
  );
  expect(kind).toBe("login");
  // The opposite regression, caught twice over: a planner that waited out the
  // whole 2000 ms budget would already have answered "no_entitlement" above.
  expect(Date.now() - startedAt).toBeLessThan(1000);
});

test("the live planner uses the source link's state at the deadline", async () => {
  // These intervals carry the assertion. `scheduleWhenReady` in
  // extension/src/plan.ts settles a ready non-article rule one settle window
  // (`Math.min(50, boundedMs)`, so 50 ms here) after it appears, but treats a
  // ready article rule as provisional and re-reads the DOM at the deadline,
  // because a provider page can show a source link and then take it away.
  // Only these offsets separate the two policies, so re-check each property
  // against plan.ts before retiming them:
  //   1. The marker is in the page before the earliest instant any planner
  //      could settle on it. It is there from the first byte, and the earliest
  //      settle is 50 ms - one settle window - after the planner starts.
  //   2. The marker is still in the page at that instant, because its removal
  //      is due at 150 ms, three settle windows later. Both are timers in one
  //      event loop, and an event loop runs due timers in due order however
  //      late it is running, so the removal can never overtake the settle: a
  //      planner that treated the article marker as final always reads the
  //      marker as present and answers "article".
  //   3. The marker is gone long before the 1000 ms deadline - at 150 ms,
  //      leaving 850 ms of slack - so the planner this test pins reads its
  //      absence and answers "no_entitlement".
  // The marker starts in the page, and is removed on a timer rather than in
  // response to one, so neither verdict depends on a mutation record being
  // delivered. That matters: happy-dom under `bun test` drops a
  // MutationObserver callback outright every few dozen runs, and a case built
  // on observed hydration silently degrades to a deadline-only answer when it
  // does.
  const spec: AdapterSpec = { ...primoSpec(), settleTimeoutMs: 1000 };
  const html =
    "<html><body><nde-record-availability>" +
    "<button class='available-at-button'>Get it for me</button>" +
    "</nde-record-availability>" +
    "<a class='anchor-tag-style' href='/discovery/sourceRecord/alma991'></a>" +
    "</body></html>";
  const transientSource = async (
    win: Window,
    pageSetTimeout: typeof globalThis.setTimeout,
  ): Promise<void> => {
    const removed = Promise.withResolvers<void>();
    pageSetTimeout(removed.resolve, 150);
    await removed.promise;
    win.document.querySelector(".anchor-tag-style")?.remove();
  };
  expect(await liveClassifierKind(spec, html, transientSource)).toBe(
    "no_entitlement",
  );
});

test("the live planner accepts a source link that remains through the deadline", async () => {
  // The companion of the transient-marker case above: a marker that persists
  // must be answered "article". The verdict alone cannot show that the planner
  // waited, because a marker that never disappears reads the same one settle
  // window after it appears as it does at the deadline. So this case also
  // measures WHEN the answer arrived, at the plan promise itself rather than
  // around the mutation script, which would confuse the planner's own timing
  // with the script's.
  //
  // A planner that treated article readiness as final would answer one 50 ms
  // settle window after the 60 ms insertion, at about 110 ms. The 800 ms floor
  // sits 200 ms under the 1000 ms deadline to absorb timer coarseness, and it
  // is a lower bound, so load can only make it hold more firmly. Load can also
  // delay an early-settling planner's answer past the floor, so this floor
  // documents the hold rather than guaranteeing the kill; the transient-marker
  // case above is what kills that mutant by verdict, in due-timer order.
  //
  // Unlike that case, this one does paint the marker late, so it also covers a
  // provider that hydrates its source link after load. That costs nothing in
  // reliability: if the mutation record is never delivered - happy-dom under
  // `bun test` drops one every few dozen runs - the planner simply answers at
  // the deadline, with the marker in the page, which is the same verdict and
  // still past the floor.
  const spec: AdapterSpec = { ...primoSpec(), settleTimeoutMs: 1000 };
  const html =
    "<html><body><nde-record-availability>" +
    "<button class='available-at-button'>Get it for me</button>" +
    "</nde-record-availability></body></html>";
  const sourceSelector = "a.anchor-tag-style[href*='/discovery/sourceRecord']";
  const held = await withLiveAdapterPage(
    html,
    async (win, pageSetTimeout) => {
      const startedAt = Date.now();
      let resolvedAfterMs = -1;
      const pending = planExecution(
        null,
        spec,
        {},
        { access_mode: "delegated" },
      ).then((plan) => {
        resolvedAfterMs = Date.now() - startedAt;
        return plan;
      });
      const inserted = Promise.withResolvers<void>();
      pageSetTimeout(inserted.resolve, 60);
      await inserted.promise;
      win.document.body.insertAdjacentHTML(
        "beforeend",
        "<a class='anchor-tag-style' href='/discovery/sourceRecord/alma991'></a>",
      );
      expect(win.document.querySelector(sourceSelector)).not.toBeNull();
      const settled = await pending;
      if ("assisted" in settled)
        throw new Error("live classifier unexpectedly returned an assisted plan");
      // Nothing removes the marker, so it is still in the page at the deadline
      // the planner read: that is the state the verdict below must reflect.
      expect(win.document.querySelector(sourceSelector)).not.toBeNull();
      return { kind: settled.verdict.kind, resolvedAfterMs };
    },
  );
  expect(held.kind).toBe("article");
  expect(held.resolvedAfterMs).toBeGreaterThanOrEqual(800);
});

test("a page whose only matching rule is deadline-only is answered at the deadline", async () => {
  // The scheduler half of the deferred-rule gate. "another ready rule cannot
  // wake a deadline-only rule early" above pins the CLASSIFIER half: a
  // deferred rule must not decide an early settle. This case pins the
  // SCHEDULER half - `selectorsReady` in extension/src/plan.ts must not count
  // a deferred rule as readiness at all - and it is the only page shape where
  // that is observable, because here the deferred rule is the only rule that
  // matches anything.
  //
  // A planner that let the deferred rule signal readiness settles one 50 ms
  // settle window after the page is seen and classifies with deferred rules
  // still excluded, so it answers "unknown" at ~50 ms. The planner this test
  // pins cannot settle at all before the 300 ms deadline, and at the deadline
  // the deferred rule is finally allowed to match, so it answers
  // "no_entitlement". Both the verdict and the elapsed floor are asserted:
  // the verdict is the discriminator that holds under any machine load, and
  // the 250 ms floor - 50 ms under the deadline for timer coarseness, and a
  // lower bound, so load only reinforces it - records that the answer is the
  // deadline's, not an early settle's.
  const spec: AdapterSpec = {
    id: "proquest",
    version: "0.0.0",
    hosts: ["www.proquest.com"],
    settleTimeoutMs: 300,
    classify: [
      {
        kind: "no_entitlement",
        all: [".availability"],
        deferUntilDeadline: true,
      },
      { kind: "login", all: [".login"] },
    ],
  };
  const html = "<html><body><i class='availability'></i></body></html>";
  const startedAt = Date.now();
  const kind = await liveClassifierKind(spec, html);
  expect(kind).toBe("no_entitlement");
  expect(Date.now() - startedAt).toBeGreaterThanOrEqual(250);
});

test("the planner classifies every settled Primo state on the synchronous path", () => {
  const spec = primoSpec();
  const cases: { html: string; kind: PageVerdict["kind"] }[] = [
    { html: "<html><body><div id='searchBar'></div></body></html>", kind: "unknown" },
    {
      html:
        "<html><body><nde-record-availability>" +
        "<button class='available-at-button'>x</button>" +
        "</nde-record-availability></body></html>",
      kind: "no_entitlement",
    },
    {
      html:
        "<html><body><nde-record-availability>" +
        "<button class='available-at-button'>x</button>" +
        "</nde-record-availability>" +
        "<a class='anchor-tag-style' href='/discovery/sourceRecord/a1'></a>" +
        "</body></html>",
      kind: "article",
    },
  ];
  for (const c of cases) {
    const page = parseHTML(c.html);
    const injected = planExecution(
      page,
      spec,
      {},
      { access_mode: "delegated" },
    ) as PlanResult;
    if ("assisted" in injected)
      throw new Error("settled Primo fixture unexpectedly returned an assisted plan");
    expect((injected as Plan).verdict.kind).toBe(c.kind);
  }
});
