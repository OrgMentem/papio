// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";

import { routeResolverService } from "../src/resolver";
import { loadFixture, parseHTML } from "./harness";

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
