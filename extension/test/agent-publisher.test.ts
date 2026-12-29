// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
import { afterEach, expect, test } from "bun:test";
import { jobDownloadFilename } from "../src/state";
import {
  cleanup, controlID, doi, epoch, firstDecision, gates, harness, host, jobID, observationOf, until,
} from "./agent-loop-v2-harness";

afterEach(cleanup);

const file = `/doi/pdf/${doi}?download=true&ticket=PRIVATE`;
const formats = `<header><a href="/login">Sign in</a></header><main><h1>Example article</h1>
<a href="#formats" aria-haspopup="true" aria-expanded="false">PDF/EPUB</a>
<ul id="formats" role="menu" style="display:none">
<li><a role="menuitem" href="/doi/epdf/${doi}">View PDF</a></li>
<li><a role="menuitem" id="paper" target="_blank" href="${file}#page=2">Download PDF</a></li>
<li><a href="/book.epub?download=true">Download EPUB</a></li>
<li><a href="/supplement/one.pdf?download=true">Download PDF</a></li></ul>
<a hidden href="/unrelated.pdf?download=true">Download PDF</a>
<section><h2>Supporting information</h2><a download href="/data.pdf">Download PDF</a></section>
<section class="related-articles"><button>PDF/EPUB</button><ul hidden><li><a href="/other.pdf?download=true">Download PDF</a></li></ul></section>
<a href="/doi/pdf/10.1234/another?download=true">Download PDF</a>
<a href="/media?doi=10.1234%2Fanother&download=true">Download PDF</a></main>`;

test("publisher: a collapsed format menu offers the main file, with a fresh address and one owned receipt", async () => {
  const h = await harness({ html: formats });
  let clicks = 0;
  h.win.document.addEventListener("click", event => { clicks++; event.preventDefault(); });
  const first = await firstDecision(h);
  expect(observationOf(first).controls.map(c => c.label)).toEqual(["Sign in", "PDF/EPUB", "Download PDF"]);
  const pdf = observationOf(first).controls.find(c => c.pdf)!;
  expect(pdf).toMatchObject({ role: "link", label: "Download PDF", href: `${host}/doi/pdf/${doi}` });
  expect(pdf.new_tab).toBeUndefined();
  const fresh = file.replace("PRIVATE", "RENEWED");
  h.win.document.getElementById("paper")!.setAttribute("href", fresh);
  await h.answer(first, { kind: "click", control: pdf.id });
  const second = await h.decision(2);
  expect(h.downloads.started).toHaveLength(0);
  expect(observationOf(second).history.at(-1)).toContain("page changed before the action");
  await h.answer(second, { kind: "click", control: controlID(second, "Download PDF") });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started).toEqual([{ url: `https://${host}${fresh}`, filename: jobDownloadFilename(jobID), conflictAction: "uniquify", saveAs: false }]);
  expect(clicks).toBe(0);
  expect(h.tabs.created).toHaveLength(0);
  h.downloads.items.set(901, { id: 901, filename: `/tmp/papio/${jobID}/paper.pdf`, fileSize: 4096, mime: "application/pdf", state: "complete" });
  const completing = h.downloads.onChanged.emit({ id: 901, state: { current: "complete" } });
  expect((await h.settle()).payload["outcome"]).toBe("success");
  await completing;
  expect(h.of("download_complete").map(frame => frame.payload["producer"])).toEqual([{ effect_kind: "generic_drive", ...epoch }]);
  expect(JSON.stringify(h.frames)).not.toMatch(/PRIVATE|RENEWED|download=true/);
});

test("publisher: an adjacent file belongs to the visible format switch, not a different article", async () => {
  const h = await harness({ html: `<main><button>PDF/EPUB</button><a hidden href="${file}">Download PDF</a></main>` });
  const first = await firstDecision(h);
  expect(observationOf(first).controls.find(control => control.pdf)?.href).toBe(`${host}/doi/pdf/${doi}`);
  h.win.document.head.insertAdjacentHTML("beforeend", '<meta name="citation_doi" content="10.1234/another">');
  await h.answer(first, { kind: "open", control: controlID(first, "Download PDF") });
  const second = await h.decision(2);
  expect(observationOf(second).controls).toEqual([]);
  expect(h.downloads.started).toHaveLength(0);
});

test("publisher: a script builds the menu on click; its viewer reveals an embedded PDF", async () => {
  const viewer = `https://${host}/reader?ticket=VIEWERSECRET`;
  const h = await harness({ html: `<main><h1>Example article</h1><button aria-haspopup="menu">PDF/EPUB</button></main>`,
    sites: { [viewer]: `<main><object data="/article.pdf?ticket=FILESECRET#page=2" type="application/pdf"></object></main>` } });
  const button = h.win.document.querySelector("button")!;
  button.addEventListener("click", () => {
    button.setAttribute("aria-expanded", "true");
    button.insertAdjacentHTML("afterend", `<div role="menu"><a href="${viewer}">View PDF</a></div>`);
  });
  const first = await firstDecision(h);
  await h.answer(first, { kind: "click", control: controlID(first, "PDF/EPUB") });
  await h.tick();
  const second = await h.decision(2);
  expect(observationOf(second).history.at(-1)).toContain("page changed");
  await h.answer(second, { kind: "open", control: controlID(second, "View PDF") });
  const third = await h.decision(3);
  expect(observationOf(third).controls).toMatchObject([{ role: "link", label: "Download embedded PDF", pdf: true }]);
  await h.answer(third, { kind: "save_pdf", control: controlID(third, "Download embedded PDF") });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started[0]?.url).toBe(`https://${host}/article.pdf?ticket=FILESECRET`);
  expect(JSON.stringify(h.frames)).not.toMatch(/VIEWERSECRET|FILESECRET/);
});

test("publisher: an embedded PDF.js file resolves against its viewer without disclosing the query", async () => {
  const h = await harness({ html: `<main>
    <iframe src="/reader/viewer.html?file=files%2Fpaper.pdf%3Fticket%3DPRIVATE"></iframe>
    <iframe src="/reader/viewer.html?file=/supplement.pdf"></iframe>
    <iframe src="/reader/viewer.html?file=https://other.example/paper.pdf"></iframe>
    <iframe src="/reader/viewer.html?file=/one.pdf&amp;file=/two.pdf"></iframe>
    <iframe src="/reader/viewer.html?file=/doi/10.1234/another.pdf"></iframe>
    <embed type="application/x-pdf; charset=binary" src="/stream">
  </main>` });
  const first = await firstDecision(h);
  const controls = observationOf(first).controls;
  expect(controls.map(c => c.href)).toEqual([`${host}/reader/files/paper.pdf`, `${host}/stream`]);
  await h.answer(first, { kind: "save_pdf", control: controls[0]!.id });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started[0]?.url).toBe(`https://${host}/reader/files/paper.pdf?ticket=PRIVATE`);
  expect(JSON.stringify(h.frames)).not.toContain("PRIVATE");
});

test("publisher: keep an explicit PDF viewer as a navigation when its file is on another origin", async () => {
  const viewer = `https://${host}/reader/viewer.html?file=https://other.example/paper.pdf`;
  const h = await harness({ html: `<main><iframe title="PDF viewer" src="${viewer}"></iframe></main>`,
    sites: { [viewer]: "<main><button>Formats</button></main>" } });
  const first = await firstDecision(h);
  expect(observationOf(first).controls[0]?.pdf).toBeUndefined();
  await h.answer(first, { kind: "open", control: controlID(first, "Open PDF viewer") });
  const second = await h.decision(2);
  expect(observationOf(second).controls.map(c => c.label)).toEqual(["Formats"]);
  expect(h.downloads.started).toHaveLength(0);
  expect(JSON.stringify(h.frames)).not.toContain("other.example");
});

test("publisher: a denied frame host, a hidden frame and a related PDF cannot start a download", async () => {
  const h = await harness({ denied: ["files.example"], html: `<main><iframe src="https://files.example/current.pdf"></iframe>
    <embed hidden type="application/pdf" src="/hidden.pdf"><section aria-label="Related"><iframe src="/other.pdf"></iframe></section></main>` });
  const first = await firstDecision(h);
  expect(observationOf(first).controls.map(control => control.href)).toEqual(["files.example/current.pdf"]);
  await h.answer(first, { kind: "open", control: controlID(first, "Download embedded PDF") });
  expect(observationOf(await h.decision(2)).history.at(-1)).toContain("no access to files.example");
  expect(h.downloads.started).toHaveLength(0);
  expect(h.tabs.navigations).toHaveLength(0);
});

test("publisher: a failed click, false done and false sign-in do not lose the file or repeat the click", async () => {
  const h = await harness({ html: `<header><a href="/login">Sign in</a></header><main><button>Download</button>
    <a href="${file}">Download PDF</a></main>` });
  let clicks = 0;
  h.win.document.querySelector("button")!.addEventListener("click", () => clicks++);
  const first = await firstDecision(h);
  await h.answer(first, { kind: "blocked", blocker: "sign_in" });
  const second = await h.decision(2);
  expect(observationOf(second).history.at(-1)).toContain("no credential form");
  const button = controlID(second, "Download");
  await h.answer(second, { kind: "click", control: button });
  await h.tick();
  await h.paused();
  h.advance(45_000);
  const third = await h.decisionAfterWaits(3);
  await h.answer(third, { kind: "click", control: button });
  const fourth = await h.decision(4);
  expect(clicks).toBe(1);
  expect(observationOf(fourth).history.at(-1)).toContain("already tried");
  await h.answer(fourth, { kind: "done" });
  await h.paused();
  h.advance(45_000);
  const fifth = await h.decisionAfterWaits(5);
  expect(observationOf(fifth).history.at(-1)).toContain("no download started");
  await h.answer(fifth, { kind: "open", control: controlID(fifth, "Download PDF") });
  await until(() => h.downloads.started.length === 1);
  expect(h.downloads.started[0]?.url).toBe(`https://${host}${file}`);
  expect(gates(h)).toHaveLength(0);
});

test("publisher: the same file behind different actions is not requested twice after a failed transfer", async () => {
  const h = await harness({ html: formats });
  const first = await firstDecision(h);
  const pdf = controlID(first, "Download PDF");
  await h.answer(first, { kind: "click", control: pdf });
  await until(() => h.downloads.started.length === 1);
  await h.downloads.onChanged.emit({ id: 901, state: { current: "interrupted" } });
  const second = await h.decisionAfterWaits(2);
  await h.answer(second, { kind: "save_pdf", control: pdf });
  expect(observationOf(await h.decision(3)).history.at(-1)).toContain("already tried this file");
  expect(h.downloads.started).toHaveLength(1);
});
