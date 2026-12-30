// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { afterEach, expect, test } from "bun:test";
import type { Window } from "happy-dom";

import { adapters } from "../src/adapters/types";
import type { BridgeDeps } from "../src/background";
import { routeResolverService } from "../src/resolver";
import { cleanup, doi as agentDOI, harness, jobID, observationOf, tabID } from "./agent-loop-v2-harness";
import { loadFixture, parseHTML } from "./harness";

afterEach(cleanup);

const doi = "10.1007/978-1-4899-2271-7";
const direct = `https://doi.org/${doi}`;
const gateway = "https://go.openathens.net/redirector/example.edu?url=";
const redirected = gateway + encodeURIComponent(direct);

test("Primo Get PDF rechecks the captured record and exact link at navigation", async () => {
  const doc = loadFixture("primo", "success")!;
  const link = doc.querySelector<HTMLAnchorElement>("a[href*='/discovery/sourceRecord']")!;
  const request = { source: doc.location.href, doi };
  // The August capture has the same container as the later DOI and
  // OpenAthens records. Restore the live query that sanitization removes.
  expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "no_service" });
  link.insertAdjacentHTML("beforebegin", `<a class="anchor-tag-style" href="${direct}">Read Online</a>`);
  const pending = routeResolverService(doc, 200, request);
  link.href = redirected;
  expect(await pending).toEqual({ kind: "primo", href: redirected });
  expect(await routeResolverService(doc, 0, { ...request, follow: redirected })).toMatchObject({ kind: "routed" });
  link.href = direct;
  expect(await routeResolverService(doc, 0, { ...request, follow: redirected })).toEqual({ kind: "no_service" });
  expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "primo", href: direct });
  expect(await routeResolverService(doc, 0, { ...request, source: "https://other.example/" })).toEqual({ kind: "no_service" });
  link.remove();
  expect(await routeResolverService(doc, 0, { ...request, follow: direct })).toEqual({ kind: "no_service" });
});

test("Primo refuses ambiguous records and foreign or altered DOI routes", async () => {
  const doc = loadFixture("primo", "success")!;
  const link = doc.querySelector<HTMLAnchorElement>("a[href*='/discovery/sourceRecord']")!;
  const request = { source: doc.location.href, doi };
  for (const href of [
    direct + "other", direct + "/extra", direct + "?x", direct + "#x",
    direct.replace("https:", "http:"), direct.replace("doi.org", "user@doi.org"),
    gateway + encodeURIComponent("https://other.example/"), redirected + "&url=x",
    gateway + encodeURIComponent(encodeURIComponent(direct)), redirected.replace("go.", "login."),
    redirected.replace("https%3A", "http%3A"), redirected.replace("go.", "user@go."),
  ]) {
    link.href = href;
    expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "no_service" });
    expect(await routeResolverService(doc, 0, { ...request, follow: href })).toEqual({ kind: "no_service" });
  }
  link.href = direct;
  const node = Array.from(doc.querySelectorAll("[data-qa='brief_result_identifier'] nde-highlight > span"))
    .find((span) => span.textContent?.startsWith("DOI:"))!;
  const duplicate = node.cloneNode(true);
  node.after(duplicate);
  expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "no_service" });
  node.remove();
  duplicate.textContent = "DOI: 10.1000/different";
  expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "no_service" });
  duplicate.textContent = "";
  expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "no_service" });
});

function serviceLink(name: string, id: string): string {
  return `<a aria-label="${name} - (Opens in a new tab)" href="/view/action/uresolver.do?operation=resolveService&amp;package_service_id=${id}&amp;institutionId=2101">${name}</a>`;
}

test("resolver routing follows the institution-ranked first electronic service", async () => {
  const doc = parseHTML(
    `<a href="/discovery/blankIll">Get It from another library</a>` +
      serviceLink("JSTOR scholarly archive", "first") +
      serviceLink("ProQuest Central", "second"),
  );

  const follow = doc.querySelector<HTMLAnchorElement>("a[aria-label]")!.href;
  const source = doc.location.href;
  expect(await routeResolverService(doc)).toEqual({ kind: "alma", href: follow });
  expect(await routeResolverService(doc, 0, undefined, { source: source + "other", follow })).toEqual({ kind: "no_service" });
  await expect(routeResolverService(doc, 0, undefined, { source, follow })).resolves.toEqual({
    kind: "routed",
    service: "JSTOR scholarly archive - (Opens in a new tab)",
  });
  doc.querySelector("a[aria-label]")!.remove();
  expect(await routeResolverService(doc, 0, undefined, { source, follow })).toEqual({ kind: "no_service" });
});

test("Alma prefers full text over a generic redirect and rechecks the winning service", async () => {
  const doc = parseHTML(serviceLink("Abstract only", "abstract") + serviceLink("Publisher", "generic") +
    serviceLink("Full text", "full") + serviceLink("Full-text online", "other"));
  const source = doc.location.href;
  const follow = doc.querySelector<HTMLAnchorElement>('a[aria-label^="Full text"]')!.href;
  expect(await routeResolverService(doc)).toEqual({ kind: "alma", href: follow });
  doc.body.insertAdjacentHTML("beforeend", serviceLink("Download PDF", "pdf"));
  expect(await routeResolverService(doc, 0, undefined, { source, follow })).toEqual({ kind: "no_service" });
  expect(await routeResolverService(doc)).toEqual({ kind: "alma", href: doc.querySelector<HTMLAnchorElement>('a[aria-label^="Download"]')!.href });
});

test("a spent Alma redirect cannot hide a DOI-bound Primo PDF", async () => {
  const doc = parseHTML(serviceLink("Publisher", "generic") +
    `<div data-qa="brief_result_identifier"><nde-highlight><span>DOI: ${doi}</span></nde-highlight></div>
     <nde-full-display-links><div data-qa="full_display_links_online_links"><a class="anchor-tag-style" href="${direct}">Get PDF</a></div></nde-full-display-links>`);
  const request = { source: doc.location.href, doi, almaFollowed: true };
  expect(await routeResolverService(doc, 0, request)).toEqual({ kind: "primo", href: direct });
  expect(await routeResolverService(doc, 0, { ...request, doi: "10.1000/other", follow: direct })).toEqual({ kind: "no_service" });
});

test("a spent Alma link leaves the render window open for a late Primo PDF", async () => {
  const doc = parseHTML(serviceLink("Publisher", "spent"));
  const request = { source: doc.location.href, doi, almaFollowed: true };
  const pending = routeResolverService(doc, 200, request);
  doc.body.insertAdjacentHTML("beforeend",
    `<div data-qa="brief_result_identifier"><nde-highlight><span>DOI: ${doi}</span></nde-highlight></div>
     <nde-full-display-links><div data-qa="full_display_links_online_links"><a class="anchor-tag-style" href="${direct}">Get PDF</a></div></nde-full-display-links>`);
  expect(await pending).toEqual({ kind: "primo", href: direct });
});

const recordURL = "https://resolver.example.edu/nde/openurl?request=private";
/** A Primo record whose library add-on draws buttons in place of links. */
function buttonRecord(work: string, buttons = `<button aria-label="Read Article"><span>Read Article</span></button>`): string {
  return `<div data-qa="brief_result_identifier"><nde-highlight><span><b>ISSN: </b>1234-5678</span></nde-highlight>
      <nde-highlight><span><b>DOI: </b>${work}</span></nde-highlight></div>
    <nde-record-availability><button>Check for available services</button>${buttons}<button>View Issue Contents</button></nde-record-availability>
    <nde-full-display-links><div data-qa="full_display_links_online_links"><ul><li>
      <a class="anchor-tag-style" href="/discovery/blankIll">Get It from another library</a></li></ul></div></nde-full-display-links>`;
}

test("a script-only full-text button counts only on the requested work's record", async () => {
  const request = { source: recordURL, doi };
  const scan = (html: string, address = recordURL) => routeResolverService(parseHTML(html, address), 0, request);
  expect(await scan(buttonRecord(doi))).toEqual({ kind: "work_control" });
  // Primo can rewrite the query of the record it already shows.
  expect(await scan(buttonRecord(doi), "https://resolver.example.edu/nde/openurl?record=1")).toEqual({ kind: "work_control" });
  for (const [html, address] of [
    [buttonRecord("10.1000/different")],
    [buttonRecord(doi) + buttonRecord("10.1000/different")],
    [buttonRecord(doi), "https://other.example/nde/openurl"],
    [buttonRecord(doi), "https://resolver.example.edu/nde/search"],
    [buttonRecord(doi, "")],
    [buttonRecord(doi, `<button disabled>Read Article</button><div hidden><button>Get PDF</button></div>`)],
    [buttonRecord(doi, `<button>No full text</button>`)],
  ] as [string, string?][]) expect(await scan(html, address)).toEqual({ kind: "no_service" });
  expect(await routeResolverService(parseHTML(buttonRecord(doi), recordURL), 0)).toEqual({ kind: "no_service" });
});

test("a checked link wins over a script-only button, and the button over an empty link list", async () => {
  const request = { source: recordURL, doi };
  const doc = parseHTML(buttonRecord(doi), recordURL);
  const pending = routeResolverService(doc, 200, request);
  doc.querySelector("[data-qa='full_display_links_online_links']")!
    .insertAdjacentHTML("beforeend", `<a class="anchor-tag-style" href="${direct}">Get PDF</a>`);
  expect(await pending).toEqual({ kind: "primo", href: direct });
  const empty = parseHTML(buttonRecord(doi) + "<li>No full text available</li>", recordURL);
  expect(await routeResolverService(empty, 0, request)).toEqual({ kind: "work_control" });
});

for (const scenario of ["released", "auth_pending", "moved", "new_drive", "revoked"] as const) {
  test(`a record with only a script button goes to the article agent once: ${scenario}`, async () => {
    const denied: string[] = [];
    const h = await harness({
      adapters: [adapters.find((spec) => spec.id === "primo")!], resolverOrigins: ["https://resolver.example.edu"], denied,
      ...(scenario === "auth_pending" ? { job: { status: "auth_pending" as const } } : {}),
    });
    const doc = parseHTML(buttonRecord(agentDOI), recordURL);
    h.pages.set(tabID, doc.defaultView as unknown as Window);
    h.tabs.seed({ id: tabID, url: recordURL, status: "complete" });
    const { scripting } = Reflect.get(h.bridge, "deps") as BridgeDeps;
    const inject = scripting.executeScript;
    let scans = 0;
    scripting.executeScript = async (injection) => {
      if (injection.func !== routeResolverService) return inject(injection);
      scans++;
      const result = await routeResolverService(doc, 0, injection.args![2] as { source: string; doi: string });
      expect(result).toEqual({ kind: "work_control" });
      if (scenario === "moved") h.tabs.seed({ id: tabID, url: "https://resolver.example.edu/nde/search", status: "complete" });
      if (scenario === "new_drive") h.drives().set(jobID, { tabID, token: {} });
      if (scenario === "revoked") denied.push("resolver.example.edu");
      return [{ result }];
    };
    const route = () => Reflect.get(h.bridge, "maybeRouteResolver").call(h.bridge, h.job(), recordURL) as Promise<boolean>;
    const loops = Reflect.get(h.bridge, "agentLoops") as Map<string, unknown>;
    expect(await route()).toBe(scenario === "released");
    expect(loops.has(jobID)).toBe(scenario === "released");
    if (scenario !== "released") return;
    // A late route retry must not inspect or move the agent's page.
    expect(await route()).toBe(true);
    expect(scans).toBe(1);
    await h.started();
    expect(observationOf(await h.decision(1)).controls.map((control) => control.label)).toContain("Read Article");
  });
}

test("resolver routing rejects request links and cross-origin lookalikes", async () => {
  const doc = parseHTML(
    `<a href="/discovery/blankIll">Get It from another library</a>` +
      `<a href="https://attacker.example/view/action/uresolver.do?operation=resolveService">Full text</a>`,
  );

  await expect(routeResolverService(doc)).resolves.toEqual({ kind: "no_service" });
});

test("resolver routing recognizes Alma's exact no-full-text marker", async () => {
  const doc = parseHTML(`<li>\n  No   full text available \n</li>`);

  await expect(routeResolverService(doc)).resolves.toEqual({ kind: "no_entitlement" });
});

test("resolver routing recognizes Primo's exact no-links marker", async () => {
  const doc = parseHTML(
    `<section data-qa="full_display_links_online_links">\nNo links are available for this record\n</section>`,
  );

  await expect(routeResolverService(doc)).resolves.toEqual({ kind: "no_entitlement" });
});

test("resolver routing treats near-match marker text and wrong elements as inconclusive", async () => {
  const nearMatch = parseHTML(`<li>No full text available for this record</li>`);
  const wrongElement = parseHTML(`<p>No links are available for this record</p>`);

  await expect(routeResolverService(nearMatch)).resolves.toEqual({ kind: "no_service" });
  await expect(routeResolverService(wrongElement)).resolves.toEqual({ kind: "no_service" });
});

test("resolver routing leaves empty and still-loading pages inconclusive", async () => {
  const empty = parseHTML("");
  const loading = parseHTML(`<main>Loading full text availability</main>`);

  await expect(routeResolverService(empty)).resolves.toEqual({ kind: "no_service" });
  await expect(routeResolverService(loading, 20)).resolves.toEqual({ kind: "no_service" });
});

test("resolver routing prioritizes a valid service over a no-entitlement marker", async () => {
  const doc = parseHTML(
    `<li>No full text available</li>` + serviceLink("JSTOR scholarly archive", "first"),
  );

  await expect(routeResolverService(doc)).resolves.toMatchObject({ kind: "alma" });
});

test("resolver routing waits for Primo NDE's asynchronously rendered service list", async () => {
  const doc = parseHTML(`<main>Loading full text availability</main>`);
  const result = routeResolverService(doc, 200);
  doc.defaultView?.setTimeout(() => {
    doc.body.insertAdjacentHTML("beforeend", serviceLink("JSTOR scholarly archive", "late"));
  }, 10);

  await expect(result).resolves.toMatchObject({ kind: "alma" });
});
