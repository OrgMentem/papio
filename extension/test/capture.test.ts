// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Fixture capture tests: sanitizeFixture must strip scripts/queries/fragments/
// form values and mask token-shaped secrets deterministically. Capture transport
// must emit one compressed native payload and fail closed before any bridge send.

import { expect, test } from "bun:test";
import { gunzipSync } from "node:zlib";


import {
  captureFixture,
  MAX_CAPTURE_FRAME_BYTES,
  sanitizeFixture,
  residualLeak,
  type ChromeCaptureApi,
  type FixtureMeta,
  type PageCapture,
} from "../src/capture";
import type { PageCapturePayload } from "../src/protocol";

const TOKEN = "ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"; // 32 URL-safe chars → token-shaped

const META: FixtureMeta = {
  provider: "proquest",
  scenario: "success",
  originNoQuery: "https://www.proquest.com/docview/1",
  capturedISO: "2026-07-14T00:00:00.000Z",
};

test("script/style/textarea/SVG bodies are emptied but tags survive", () => {
  const out = sanitizeFixture(
    `<script>document.cookie</script><style>body{color:red}</style><textarea>typed secret</textarea>` +
      `<svg aria-label="icon"><style>.secret{}</style><path d="${TOKEN}"></path></svg>`,
    META,
  );
  expect(out).not.toContain("document.cookie");
  expect(out).not.toContain("color:red");
  expect(out).not.toContain("typed secret");
  expect(out).toContain("<script></script>");
  expect(out).toContain("<textarea></textarea>");
  expect(out).toContain(`<svg aria-label="icon"></svg>`);
});

test("query strings and fragments are stripped from url attributes", () => {
  const out = sanitizeFixture(
    `<a href="https://www.proquest.com/pdf/1?tk=SENTINELabc#frag">x</a>` +
      `<img src="/img/logo.png?v=3"><button data-href="?id=doi:10.1000/example&sid=provider">Lookup</button>`,
    META,
  );
  expect(out).toContain(`href="https://www.proquest.com/pdf/1"`);
  expect(out).toContain(`src="/img/logo.png"`);
  expect(out).toContain(`data-href=""`);
  expect(out).not.toContain("SENTINEL");
  expect(out).not.toContain("#frag");
  expect(out).not.toContain("v=3");
});

test("semantic URL paths survive while opaque path segments and queries are masked", () => {
  const out = sanitizeFixture(
    `<a href="/products/ejournals/pdf/10.1055/a-2821-8219.pdf?ticket=${TOKEN}">PDF</a>` +
      `<a href="/download/56ec3ea3-966b-4a98-9584-f8f51fe6f1d0/file.pdf">opaque</a>`,
    META,
  );
  expect(out).toContain(`href="/products/ejournals/pdf/10.1055/a-2821-8219.pdf"`);
  expect(out).toContain(`href="/download/TOKEN/file.pdf"`);
  expect(out).not.toContain("ticket=");
  expect(residualLeak(out)).toBeNull();
});

test("a percent-escaped grant in a URL path is masked as one token", () => {
  // Every run between the %XX escapes is shorter than 24 characters, so a
  // token alphabet without % and = let this grant through. Go's redact.URL
  // masks it with the same alphabet.
  const grant = "Zk3q8Wp2Xr7Lm%2BTn4Vb9Hs1%2FJd6Qc0Ye5%3D%3D";
  const link = `<a href="https://cdn.example/grant/${grant}/x.pdf">PDF</a>`;
  const out = sanitizeFixture(link, META);
  expect(out).toContain(`href="https://cdn.example/grant/TOKEN/x.pdf"`);
  expect(out).not.toContain("Zk3q8Wp2Xr7Lm");
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(link)).not.toBeNull();
});

test("provider URL metas remain queryless selector evidence while token metas are dropped", () => {
  const out = sanitizeFixture(
    `<meta name="citation_pdf_url" content="https://hal.science/hal-04206682/document?token=${TOKEN}">` +
      `<meta name="wkhealth_pdf_url" content="https://journals.lww.com/downloadpdf.aspx?an=${TOKEN}">` +
      `<meta name="csrf-token" content="${TOKEN}">`,
    META,
  );
  expect(out).toContain(
    `name="citation_pdf_url" content="https://hal.science/hal-04206682/document"`,
  );
  expect(out).toContain(
    `name="wkhealth_pdf_url" content="https://journals.lww.com/downloadpdf.aspx"`,
  );
  expect(out).not.toContain("csrf-token");
  expect(out).not.toContain("token=");
  expect(residualLeak(out)).toBeNull();
});

test("URLs written into page text or plain attributes lose their queries", () => {
  const out = sanitizeFixture(
    `<p>Your link: https://s.example/pay?token=abcd1234#frag</p>` +
      `<span title="Open https://s.example/doc?code=wxyz9876 now">copy</span>`,
    META,
  );
  expect(out).toContain(`<p>Your link: https://s.example/pay</p>`);
  expect(out).toContain(`title="Open https://s.example/doc now"`);
  expect(out).not.toContain("abcd1234");
  expect(out).not.toContain("wxyz9876");
  expect(residualLeak(out)).toBeNull();
  // The guard rejects a surviving short signed URL independently of the rewriter.
  expect(residualLeak(`<p>https://s.example/pay?token=abcd1234</p>`)).toContain("query string");
  expect(residualLeak(`<span title="https://s.example/doc?code=wxyz9876">x</span>`)).toContain("query string");
});

test("URL-bearing meta content loses its query whatever names the meta", () => {
  const out = sanitizeFixture(
    `<meta property="og:url" content="https://s.example/doc?code=abcd1234">` +
      `<meta property="og:image" content="/cover.png?sig=wxyz9876">` +
      `<meta http-equiv="refresh" content="0; url=/login?code=qrst5678">`,
    META,
  );
  expect(out).toContain(`property="og:url" content="https://s.example/doc"`);
  expect(out).toContain(`property="og:image" content="/cover.png"`);
  expect(out).toContain(`http-equiv="refresh" content="0; url=/login"`);
  expect(out).not.toContain("abcd1234");
  expect(out).not.toContain("wxyz9876");
  expect(out).not.toContain("qrst5678");
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(`<meta property="og:url" content="https://s.example/doc?code=abcd1234">`)).toContain(
    "query string",
  );
  expect(residualLeak(`<meta property="og:image" content="/cover.png?sig=wxyz9876">`)).toContain("query string");
  expect(residualLeak(`<meta http-equiv="refresh" content="0; url=/login?code=qrst5678">`)).toContain(
    "query string",
  );
});

test("a URL-named meta loses the query of a bare relative URL", () => {
  const out = sanitizeFixture(
    `<meta name="citation_pdf_url" content="download.pdf?token=abcd1234">` +
      `<meta property="og:image" content="cover.png#sig=wxyz9876">` +
      `<meta name="citation_title" content="Rates? Yes">`,
    META,
  );
  expect(out).toContain(`name="citation_pdf_url" content="download.pdf"`);
  expect(out).toContain(`property="og:image" content="cover.png"`);
  // A meta whose label names no URL keeps its text: "?" there is prose.
  expect(out).toContain(`name="citation_title" content="Rates? Yes"`);
  expect(out).not.toContain("abcd1234");
  expect(out).not.toContain("wxyz9876");
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(`<meta name="citation_pdf_url" content="download.pdf?token=abcd1234">`)).toContain(
    "query string",
  );
});

test("input values and value attributes are blanked", () => {
  const out = sanitizeFixture(
    `<input type="password" name="pw" value="hunter2" autocomplete="current-password">`,
    META,
  );
  expect(out).toContain(`value=""`);
  expect(out).not.toContain("hunter2");
  expect(out).not.toContain("autocomplete");
  expect(out).toContain(`name="pw"`); // structural attrs survive
});

test("short request ids and CSP nonces are blanked and guarded", () => {
  const out = sanitizeFixture(
    `<script src="/bundle.js" nonce="9ab35b571eb2fec3"></script>` +
      `<div data-request-id="9ab35b571eb2fec3-MNL" class="page">x</div>` +
      `<meta name="request-id" content="95054841648dcefe-SJC">`,
    META,
  );
  expect(out).toContain(`nonce=""`);
  expect(out).toContain(`data-request-id=""`);
  expect(out).not.toContain("9ab35b571eb2fec3");
  expect(out).not.toContain("95054841648dcefe");
  expect(residualLeak(out)).toBeNull();
  // The guard itself rejects a survivor independently of the rewriter.
  expect(residualLeak(`<div data-request-id="9ab35b571eb2fec3-MNL">x</div>`)).toContain(
    "per-request identifier",
  );
  expect(residualLeak(`<meta name="request-id" content="95054841648dcefe-SJC">`)).toContain(
    "per-request identifier",
  );
});

test("email addresses are masked in text, attributes, and mailto links", () => {
  const out = sanitizeFixture(
    `<a href="mailto:masayoshi.mase.mh@hitachi.com">Contact</a>` +
      `<meta name="citation_author_email" content="owen@stanford.edu">` +
      `<span>reach bbseiler@stanford.edu for reprints</span>`,
    META,
  );
  expect(out).not.toContain("hitachi.com");
  expect(out).not.toContain("stanford.edu");
  expect(out).not.toContain("@");
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(`<span>owen@stanford.edu</span>`)).toContain("email address");
});

test("URL credentials are removed from every URL and refused anywhere", () => {
  const out = sanitizeFixture(
    `<a href="https://alice:pw@publisher.example/file.pdf">a</a>` +
      `<img src="//bob:pw2@cdn.example/x.png">` +
      `<div data-link="ftp://carol:s3cret@files.example/doc">t</div>` +
      `<p>mirror at https://dave:pw4@host/y</p>`, // betterleaks:allow -- synthetic negative-test input, never sent
    META,
  );
  for (const secret of ["alice", "bob:", "pw2", "carol", "s3cret", "dave", "pw4"]) expect(out).not.toContain(secret);
  expect(out).toContain(`href="https://publisher.example/file.pdf"`);
  expect(out).toContain(`src="//cdn.example/x.png"`);
  expect(out).toContain(`data-link="ftp://files.example/doc"`);
  expect(out).toContain("mirror at https://host/y");
  expect(residualLeak(out)).toBeNull();
  // The guard refuses credentials that the rewriter never saw. Single-label
  // hosts: `user:pw@host.tld` would already be refused as an email address.
  expect(residualLeak(`<a href="https://alice:pw@publisher/f">a</a>`)).toContain("credentials"); // betterleaks:allow -- synthetic negative-test input, never sent
  expect(residualLeak(`<img src="//bob:pw2@cdn/x.png">`)).toContain("credentials");
  expect(residualLeak(`<p>mirror at https://dave:pw4@host/y</p>`)).toContain("credentials"); // betterleaks:allow -- synthetic negative-test input, never sent
});

test("a long unbroken run is sanitized and guarded in linear time", () => {
  // An unbounded email pattern backtracked quadratically: one 300 KB
  // alphanumeric run cost ~57 s. The bound is generous; linear takes ~20 ms.
  for (const run of ["x".repeat(300_000), `a@${"b".repeat(300_000)}`]) {
    const started = performance.now();
    const out = sanitizeFixture(`<p>${run}</p>`, META);
    expect(residualLeak(out)).toBeNull();
    expect(residualLeak(`<p>${run}</p>`)).toContain("token-shaped");
    expect(performance.now() - started).toBeLessThan(2_000);
  }
});

test("provider-specific URL attributes lose queries like href/src do", () => {
  const out = sanitizeFixture(
    `<div data-fullTexturl="/content/journals/10.1146/x.html?itemId=/content/journals/10.1146/x&mimeType=html">a</div>` +
      `<comp institution-log-in-url="https://www.cambridge.org/core/shibboleth?app=core&ref=/core/product" register-url="/core/register?ref=/core/product">b</comp>`,
    META,
  );
  expect(out).toContain(`data-fullTexturl="/content/journals/10.1146/x.html"`);
  expect(out).toContain(`institution-log-in-url="https://www.cambridge.org/core/shibboleth"`);
  expect(out).toContain(`register-url="/core/register"`);
  expect(out).not.toContain("itemId=");
  expect(out).not.toContain("ref=");
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(`<div data-fullTexturl="/x.html?itemId=1">a</div>`)).toContain(
    "query string",
  );
});

test("stable selector prefixes survive while per-record id suffixes are masked", () => {
  const out = sanitizeFixture(
    `<a id="downloadPDFLink_MSTAR_216440925" href="/pdf/1">PDF</a>` +
      `<div id="fulltext_translation2_MSTAR_216440925">x</div>`,
    META,
  );
  expect(out).toContain(`id="downloadPDFLink_MSTAR_TOKEN"`);
  expect(out).toContain(`id="fulltext_TOKEN_MSTAR_TOKEN"`);
  expect(out).not.toContain("216440925");
  expect(residualLeak(out)).toBeNull();
});

test("inline styles are blanked because they are not selector evidence", () => {
  const out = sanitizeFixture(
    `<html style="--viewer-container-height: 1070px"><div style="background:url(${TOKEN})">x</div></html>`,
    META,
  );
  expect(out).toContain(`<html style="">`);
  expect(out).toContain(`<div style="">x</div>`);
  expect(out).not.toContain("--viewer-container-height");
  expect(out).not.toContain(TOKEN);
});

test("residual guard ignores framework tag and attribute names", () => {
  const clean = sanitizeFixture(
    `<mfe-content-details-pharos-button data-sveltekit-preload-data="off" id="mfeSupportChatMountPoint" class="value-propositions__icon">ok</mfe-content-details-pharos-button>`,
    META,
  );
  expect(residualLeak(clean)).toBeNull();

});
test("semantic provider test hooks remain usable as selector evidence", () => {
  const out = sanitizeFixture(
    `<button data-auto="card-call-to-action-download-button">Download</button>`,
    META,
  );
  expect(out).toContain(`data-auto="card-call-to-action-download-button"`);
  expect(residualLeak(out)).toBeNull();
});


test("opaque selector identifiers are masked instead of becoming adapter dependencies", () => {
  const out = sanitizeFixture(`<div id="56ec3ea3-966b-4a98-9584-f8f51fe6f1d0">x</div>`, META);
  expect(out).toContain(`id="TOKEN"`);
  expect(out).not.toContain("56ec3ea3");
  expect(residualLeak(out)).toBeNull();
});

test("token-shaped runs are masked in BOTH attributes and text", () => {
  const out = sanitizeFixture(`<span data-token="${TOKEN}">${TOKEN}</span>`, META);
  expect(out).toContain(`data-token="TOKEN"`);
  expect(out).toContain(`<span data-token="TOKEN">TOKEN</span>`);
  expect(out).not.toContain(TOKEN);
});

test("comments are emptied without merging adjacent markup", () => {
  const out = sanitizeFixture(
    `before<!--<a href="/account?token=${TOKEN}">private</a>-->` +
      `<mfe-content-details-pharos-button>ok</mfe-content-details-pharos-button><!--eslint-enable-->after`,
    META,
  );
  expect(out).toContain(
    `before<!----><mfe-content-details-pharos-button>ok</mfe-content-details-pharos-button><!---->after`,
  );
  expect(out).not.toContain("private");
  expect(residualLeak(out)).toBeNull();
});

test("meta tags carrying a token-shaped content are dropped", () => {
  const out = sanitizeFixture(`<meta name="csrf-token" content="${TOKEN}"><title>ok</title>`, META);
  expect(out).not.toContain("csrf-token");
  expect(out).not.toContain(TOKEN);
  expect(out).toContain("<title>ok</title>");
});
// Fixtures are committed to a PUBLIC repo. The sanitizer keeps public
// bibliographic metadata (DOIs, titles, dates, publication and PDF URLs,
// author names) and must fail closed on everything else: residualLeak is the
// guard that refuses a capture, so each rule is checked against it too.

const LD = (json: string): string => `<script type="application/ld+json">${json}</script>`;
const HEADER =
  `<!-- papio-fixture provider="proquest" scenario="success" origin="https://www.proquest.com/docview/1" captured="2026-07-14T00:00:00.000Z" -->\n`;

test("every measured citation_doi loss survives verbatim", () => {
  // The 8 pages of the 2026-09 fidelity study whose citation_doi the old
  // token-content drop removed: separator-joined suffixes of 24+ characters.
  for (const doi of [
    "10.1590/1806-9061-2017-0499",
    "10.30906/0869-2092-2018-81-5s-68-69",
    "10.18041/1900-0642/criteriolibre.2012v10n16.1167",
    "10.31652/2415-7872-2022-71-18-22",
    "10.20324/nelumbo/v62/2020/153742",
    "10.55813/gaea/ccri/v6/nE1/693",
    "10.24160/1993-6982-2019-6-58-63",
    "10.21062/ujep/x.2016/a/1213-2489/MT/16/5/1033",
  ]) {
    const out = sanitizeFixture(`<meta name="citation_doi" content="${doi}"><title>ok</title>`, META);
    expect(out).toContain(`name="citation_doi" content="${doi}"`);
    expect(residualLeak(out)).toBeNull();
  }
});

test("a DOI whose suffix is token-shaped gets no exemption", () => {
  const doi = `10.1234/${TOKEN}`;
  const meta = sanitizeFixture(`<meta name="citation_doi" content="${doi}">`, META);
  expect(meta).not.toContain(TOKEN);
  expect(residualLeak(meta)).toBeNull();
  const jsonld = sanitizeFixture(LD(JSON.stringify({ "@type": "ScholarlyArticle", identifier: doi })), META);
  expect(jsonld).not.toContain(TOKEN);
  expect(residualLeak(jsonld)).toBeNull();
  // The guard refuses the unsanitized forms on its own.
  expect(residualLeak(`${HEADER}<meta name="citation_doi" content="${doi}">`)).toContain("token-shaped");
  expect(residualLeak(`${HEADER}${LD(JSON.stringify({ identifier: doi }))}`)).not.toBeNull();
});

test("JSON-LD keeps allowlisted bibliographic fields and author names only", () => {
  const body = JSON.stringify({
    "@context": "https://schema.org",
    "@type": "ScholarlyArticle",
    identifier: { "@type": "PropertyValue", propertyID: "DOI", value: "10.1590/1806-9061-2017-0499" },
    headline: "A study of fixtures",
    datePublished: "2017-01-01",
    url: "https://example.org/article/10.1590/1806-9061-2017-0499",
    encoding: { "@type": "MediaObject", contentUrl: "https://example.org/article/file.pdf" },
    isPartOf: { "@type": "Periodical", name: "Journal of Fixtures" },
    description: "free text is not on the allowlist",
    author: [
      {
        "@type": "Person",
        name: "Ada Example",
        email: "ada@example.org",
        telephone: "+1-555-0100",
        birthDate: "1990-01-01",
        address: { streetAddress: "1 Main St" },
        url: "https://ada.example/me",
        sameAs: "https://orcid.org/0000-0002-1825-0097",
        affiliation: { "@type": "Organization", name: "Fixture University", url: "https://uni.example/" },
      },
    ],
    publisher: { "@type": "Organization", name: "Example Press" },
  });
  const out = sanitizeFixture(`${LD(body)}<p>text</p>`, META);
  for (const kept of [
    "10.1590/1806-9061-2017-0499",
    "A study of fixtures",
    "2017-01-01",
    "https://example.org/article/file.pdf",
    "Journal of Fixtures",
    "Ada Example",
    "Fixture University",
    "Example Press",
  ])
    expect(out).toContain(kept);
  for (const dropped of [
    "free text",
    "ada@example.org",
    "+1-555-0100",
    "1990-01-01",
    "1 Main St",
    "ada.example",
    "orcid.org",
    "uni.example",
  ])
    expect(out).not.toContain(dropped);
  expect(residualLeak(out)).toBeNull();
});

test("JSON-LD person scope covers untyped authors and schema.org type IRIs", () => {
  const body = JSON.stringify({
    "@graph": [
      { "@type": "https://schema.org/Person", name: "Ada", sameAs: "https://profiles.example/ada" },
      { "@type": ["schema:Person"], name: "Bo", url: "https://profiles.example/bo" },
      { "@type": "ScholarlyArticle", author: { name: "Cy", birthDate: "1991-02-03", sameAs: "https://profiles.example/cy" } },
    ],
  });
  const out = sanitizeFixture(LD(body), META);
  expect(out).toContain("Ada");
  expect(out).toContain("Cy");
  expect(out).not.toContain("profiles.example");
  expect(out).not.toContain("1991-02-03");
  expect(residualLeak(out)).toBeNull();
  // The guard refuses person data that was never scrubbed.
  expect(residualLeak(`${HEADER}${LD(body)}`)).not.toBeNull();
});

test("JSON-LD drops token-shaped property names", () => {
  const key = "AbCdEf0123456789/GhIjKl0123456789"; // betterleaks:allow -- synthetic negative-test input, never sent
  const body = JSON.stringify({ "@type": "ScholarlyArticle", [key]: "x", name: "t" });
  const out = sanitizeFixture(LD(body), META);
  expect(out).not.toContain(key);
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(`${HEADER}${LD(body)}`)).not.toBeNull();
});

test("JSON-LD URLs lose credentials and tokens split across path segments", () => {
  const split = "https://pub.example/AbCdEf0123456789/GhIjKl0123456789/file.pdf";
  const creds = "https://alice:shortsecret@publisher/file.pdf"; // betterleaks:allow -- synthetic negative-test input, never sent
  const semantic = "https://www.kci.go.kr/kciportal/journal/articleDetail/view.pdf";
  const body = JSON.stringify({ "@type": "ScholarlyArticle", contentUrl: split, url: creds, sameAs: semantic });
  const out = sanitizeFixture(LD(body), META);
  expect(out).not.toContain("AbCdEf0123456789");
  expect(out).not.toContain("GhIjKl0123456789");
  expect(out).toContain("https://pub.example/TOKEN/TOKEN/file.pdf");
  expect(out).not.toContain("alice");
  expect(out).not.toContain("shortsecret");
  expect(out).toContain("https://publisher/file.pdf");
  // A long route made of words stays usable as evidence.
  expect(out).toContain(semantic);
  expect(residualLeak(out)).toBeNull();
  for (const url of [split, creds]) {
    expect(residualLeak(`${HEADER}${LD(JSON.stringify({ url }))}`)).not.toBeNull();
  }
});

test("relative JSON-LD and DOI-meta URLs lose their query and fragment", () => {
  // A relative link carries a session credential in its query exactly as an
  // absolute one does; read as text it used to keep it, and residualLeak
  // repeated the same scrub and accepted it.
  const relative = "download.pdf?sid=AbC91x";
  const fragment = "../files/view#access=Zq81kP";
  const body = JSON.stringify({ "@type": "ScholarlyArticle", contentUrl: relative, url: fragment, name: "Why?", headline: "C#7" });
  const out = sanitizeFixture(LD(body), META);
  expect(out).not.toContain("AbC91x");
  expect(out).not.toContain("Zq81kP");
  expect(out).toContain('"contentUrl":"download.pdf"');
  expect(out).toContain('"url":"../files/view"');
  // Punctuation in ordinary text is not a query or fragment.
  expect(out).toContain('"name":"Why?"');
  expect(out).toContain('"headline":"C#7"');
  expect(residualLeak(out)).toBeNull();
  expect(residualLeak(`${HEADER}${LD(JSON.stringify({ contentUrl: relative }))}`)).not.toBeNull();
  const meta = sanitizeFixture(`<meta name="dc.identifier" content="resolve.php?doi=10.1234/abc&amp;sid=AbC91x">`, META);
  expect(meta).not.toContain("AbC91x");
  expect(residualLeak(meta)).toBeNull();
});

test("JSON-LD text can never close its script element", () => {
  const payload = '{"@type":"ScholarlyArticle","name":"\\u003c/script\\u003e\\u003cscript\\u003ealert(1)\\u003c/script\\u003e & \\u2028"}';
  const out = sanitizeFixture(LD(payload), META);
  expect(out).not.toContain("<script>alert");
  expect(out.match(/<\/script>/g)).toHaveLength(1);
  expect(out).toContain("\\u003c/script\\u003e");
  expect(out).toContain("\\u0026");
  expect(out).toContain("\\u2028");
  expect(residualLeak(out)).toBeNull();
  // An unescaped `<` or `>` inside a retained body is refused by the guard.
  expect(residualLeak(`${HEADER}${LD('{"name":"a>b"}')}`)).not.toBeNull();
  expect(residualLeak(`${HEADER}<script type="application/ld+json">{"name":"</script><script>x</script>`)).not.toBeNull();
});

test("JSON-LD secrets are masked and empty, invalid, huge, or deep blocks stay empty", () => {
  const secret = `sk-live-${TOKEN}`;
  const out = sanitizeFixture(LD(JSON.stringify({ "@type": "ScholarlyArticle", headline: secret, name: "t" })), META);
  expect(out).not.toContain(TOKEN);
  expect(out).toContain('"name":"t"');
  expect(residualLeak(out)).toBeNull();
  // A block with no usable JSON stays empty: an empty or invalid raw block
  // already reports `e0:json-ld-invalid`, so the sanitizer never invents it.
  const huge = JSON.stringify({ "@type": "ScholarlyArticle", name: "word ".repeat(60_000) });
  const deep = `${"[".repeat(100_000)}${"]".repeat(100_000)}`;
  for (const body of ["", "{oops", huge, deep, `${"[".repeat(17)}${"]".repeat(17)}`]) {
    const emptied = sanitizeFixture(LD(body), META);
    expect(emptied).toContain(`<script type="application/ld+json"></script>`);
    expect(residualLeak(emptied)).toBeNull();
  }
  // Depth 16 is still inside the bound.
  const nested = sanitizeFixture(LD(`${"[".repeat(16)}${"]".repeat(16)}`), META);
  expect(nested).toContain(`<script type="application/ld+json">[[`);
  // The guard refuses an oversized body it did not produce.
  expect(residualLeak(`${HEADER}${LD(huge)}`)).not.toBeNull();
});

test("class/id selectors and explicit provider test hooks stay verbatim", () => {
  const out = sanitizeFixture(
    `<a class="download-link" id="main" data-test="pdf-link">Download</a>`,
    META,
  );
  expect(out).toContain(`class="download-link"`);
  expect(out).toContain(`id="main"`);
  expect(out).toContain(`data-test="pdf-link"`);
});

test("the papio-fixture header is the first line and exactly formatted", () => {
  const out = sanitizeFixture(`<p>hi</p>`, META);
  const firstLine = out.slice(0, out.indexOf("\n"));
  expect(firstLine).toBe(
    `<!-- papio-fixture provider="proquest" scenario="success" origin="https://www.proquest.com/docview/1" captured="2026-07-14T00:00:00.000Z" -->`,
  );
});

test("residual guard accepts the validated provenance header with a semantic long origin", () => {
  const out = sanitizeFixture(`<p>paywall</p>`, {
    ...META,
    provider: "nature",
    scenario: "no-entitlement",
    originNoQuery: "https://www.nature.com/articles/nature14539",
  });
  expect(residualLeak(out)).toBeNull();
});

test("residual guard still rejects token-shaped values in non-provenance comments", () => {
  const out =
    `<!-- papio-fixture provider="nature" scenario="success" origin="https://www.nature.com/articles/TOKEN" captured="2026-07-14T00:00:00.000Z" -->\n` +
    `<!-- ${TOKEN} -->`;
  expect(residualLeak(out)).toContain("token-shaped value");
});

test("sanitization is deterministic", () => {
  const html = `<a href="https://x/y?z=1"><input value="${TOKEN}">text ${TOKEN}</a>`;
  expect(sanitizeFixture(html, META)).toBe(sanitizeFixture(html, META));
});

test("a sentinel secret hidden in a query string never survives", () => {
  const secret = "SENTINEL_" + TOKEN;
  const out = sanitizeFixture(`<a href="https://sso.example/cb?ticket=${secret}">go</a>`, META);
  expect(out).not.toContain("SENTINEL");
  expect(out).not.toContain(secret);
});

// --- popup wiring against a fake chrome ------------------------------------

const CLEAN_PAGE: PageCapture = {
  html: `<html><head><title>ProQuest</title></head><body><h1 class="doc-title" id="t">Trust</h1><a class="dl" href="https://www.proquest.com/pdf/1?tk=x">PDF</a><script>var s="secret";</script><input name="q" value="typed"></body></html>`,
  origin: "https://www.proquest.com",
  path: "/docview/1",
};

function fakeChrome(page: PageCapture | undefined, tabId: number | null = 7) {
  const sent: PageCapturePayload[] = [];
  const api: ChromeCaptureApi = {
    tabs: { query: async () => [{ id: tabId ?? undefined }] },
    scripting: { executeScript: async () => [{ result: page }] },
    sendPageCapture: async (payload) => {
      sent.push(payload);
      return true;
    },
  };
  return { api, sent };
}

function gunzipBase64(body: string): string {
  const compressed = Uint8Array.from(atob(body), (character) => character.charCodeAt(0));
  return new TextDecoder().decode(gunzipSync(compressed));
}

function incompressibleText(groups: number): string {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
  const chunks: string[] = [];
  let state = 0x12345678;
  for (let group = 0; group < groups; group += 1) {
    let chunk = "";
    for (let index = 0; index < 16; index += 1) {
      state ^= state << 13;
      state ^= state >>> 17;
      state ^= state << 5;
      chunk += alphabet[(state >>> 0) % alphabet.length]!;
    }
    chunks.push(chunk);
  }
  return chunks.join(" ");
}

const FIXED_NOW = (): Date => new Date("2026-07-14T00:00:00.000Z");

test("capture emits one sanitized gzip page_capture payload without using downloads", async () => {
  const { api, sent } = fakeChrome(CLEAN_PAGE);
  const result = await captureFixture(api, "proquest", "success", FIXED_NOW);
  const expected = sanitizeFixture(CLEAN_PAGE.html, {
    provider: "proquest",
    scenario: "success",
    originNoQuery: "https://www.proquest.com/docview/1",
    capturedISO: "2026-07-14T00:00:00.000Z",
  });

  expect(result).toEqual({ ok: true, bytes: new TextEncoder().encode(expected).byteLength });
  expect(sent).toHaveLength(1);
  const payload = sent[0];
  expect(payload).toMatchObject({
    host: "www.proquest.com",
    scenario: "success",
    adapter_id: "proquest",
    encoding: "gzip+base64",
    bytes: new TextEncoder().encode(expected).byteLength,
  });
  expect(gunzipBase64(payload?.body ?? "")).toBe(expected);
  expect(gunzipBase64(payload?.body ?? "")).not.toContain("?tk=");
  expect("downloads" in api).toBe(false);
});

test("capture masks a token-shaped provider path before emitting", async () => {
  const dynamicPath: PageCapture = {
    html: `<div class="record-details">x</div>`,
    origin: "https://www.jstor.org",
    path: `/stable/${TOKEN}`,
  };
  const { api, sent } = fakeChrome(dynamicPath);
  const result = await captureFixture(api, "jstor", "drift", FIXED_NOW);

  expect(result.ok).toBe(true);
  expect(sent).toHaveLength(1);
  const sanitized = gunzipBase64(sent[0]?.body ?? "");
  expect(sanitized).not.toContain(TOKEN);
  expect(sanitized).toContain(`origin="https://www.jstor.org/stable/TOKEN"`);
  expect(residualLeak(sanitized)).toBeNull();
});

test("capture fails closed on a missing active tab without sending", async () => {
  const { api, sent } = fakeChrome(CLEAN_PAGE, null);
  const result = await captureFixture(api, "ebsco", "no-entitlement", FIXED_NOW);
  expect(result.ok).toBe(false);
  expect(sent).toHaveLength(0);
});

test("capture fails closed when gzip compression is unavailable", async () => {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "CompressionStream");
  const warn = console.warn;
  console.warn = () => undefined;
  Object.defineProperty(globalThis, "CompressionStream", { configurable: true, value: undefined });
  try {
    const { api, sent } = fakeChrome(CLEAN_PAGE);
    const result = await captureFixture(api, "proquest", "success", FIXED_NOW);
    expect(result).toEqual({ ok: false, error: "gzip compression is unavailable" });
    expect(sent).toHaveLength(0);
  } finally {
    console.warn = warn;
    if (descriptor !== undefined) {
      Object.defineProperty(globalThis, "CompressionStream", descriptor);
    } else {
      Reflect.deleteProperty(globalThis, "CompressionStream");
    }
  }
});

test("capture rejects an encoded-frame oversize document without sending", async () => {
  const huge: PageCapture = {
    html: `<html><body>${incompressibleText(32_768)}</body></html>`,
    origin: "https://www.springer.com",
    path: "/article/1",
  };
  const { api, sent } = fakeChrome(huge);
  const result = await captureFixture(api, "springer", "no-entitlement", FIXED_NOW);

  expect(result.ok).toBe(false);
  if (!result.ok) expect(result.error).toContain(`${MAX_CAPTURE_FRAME_BYTES}-byte native frame cap`);
  expect(sent).toHaveLength(0);
});

// Elsevier's refusal page (fixtures/sciencedirect/blocked.html) prints the
// capturing browser's IP address in its support details, so every raw capture
// of it carried the operator's address. Addresses here are documentation ranges.
test("IPv4 and IPv6 addresses are masked in text and attribute values", () => {
  const out = sanitizeFixture(
    `<main class="error-card"><h1>There was a problem providing the content you requested</h1><ul>` +
      `<li><strong>Reference number: </strong>0000000000000000</li>` +
      `<li><strong>IP Address: </strong>203.0.113.42</li>` +
      `<li><strong>IP Address: </strong>2001:db8:85a3::8a2e:370:7334</li>` +
      `<li>Full form 2001:0db8:0000:0000:0000:ff00:0042:8329 and loopback ::1.</li></ul>` +
      `<a data-client="198.51.100.7" href="https://192.0.2.1/support">support</a></main>`,
    META,
  );
  for (const address of ["203.0.113.42", "2001:db8:85a3::8a2e:370:7334", "2001:0db8:0000:0000:0000:ff00:0042:8329", "::1", "198.51.100.7", "192.0.2.1"])
    expect(out).not.toContain(address);
  expect(out).toContain("<strong>IP Address: </strong>TOKEN</li>");
  expect(out).toContain('data-client="TOKEN"');
  expect(out).toContain("There was a problem providing the content you requested");
  expect(residualLeak(out)).toBeNull();
});

test("DOIs, versions, dates, and clock times are not mistaken for IP addresses", () => {
  const page =
    `<meta name="citation_doi" content="10.1016/j.chb.2016.04.041">` +
    `<p>doi:10.1016/j.chb.2016.04.041 and 10.1000.10.1000/x</p>` +
    `<p>Chrome/153.0.0.0 Safari/537.36; Version 4.2.1.0; v1.2.3.4; 1.2.3.4.5</p>` +
    `<p>Published 2026.09.23 at 13:29:37 UTC; see section 3.1.2.1-a; li::before</p>`;
  const out = sanitizeFixture(page, META);
  expect(out.slice(out.indexOf("\n") + 1)).toBe(page);
  expect(residualLeak(out)).toBeNull();
});

test("residualLeak refuses a capture that still carries an IP address", () => {
  const header = sanitizeFixture("", META);
  expect(residualLeak(`${header}<p>IP Address: 203.0.113.42</p>`)).toBe("an IP address survived sanitization");
  expect(residualLeak(`${header}<p data-ip="2001:db8::1"></p>`)).toBe("an IP address survived sanitization");
});
