// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
import { afterEach, expect, test } from "bun:test";
import { Window } from "happy-dom";
import { agentPage, type AgentPageObservation, type AgentPageRequest, type AgentPageResult, type ControlV2 } from "../src/agent-page";

// Every call goes through the function rebuilt from its own source text in a
// fresh scope, as chrome.scripting.executeScript injects it: a reference to a
// module-level helper fails every test.
const page = new Function(`return (${agentPage.toString()});`)() as typeof agentPage;

const pageURL = "https://publisher.example/doi/10.1234/abc?session=QSECRET1#frag";
const fixture = `<!doctype html><html><head><title>Article page</title></head><body>
<header><a id="home" href="/">Home</a></header>
<main>
  <h1>A study of <em>things</em></h1>
  <p>Abstract text. See https://data.example/set?QSECRET4#part and /local/path?ref=QSECRET5 for data.</p>
  <p>Repeated line</p><p>Repeated line</p>
  <a id="pdf" href="/doi/pdf/10.1234/abc?download=QSECRET2#page=3">Download PDF</a>
  <a id="blank" href="https://viewer.example/view/10.1234/abc?sig=QSECRET3" target="_blank">View PDF</a>
  <label for="format">Format</label><select id="format"><option>HTML</option><option>PDF</option><option>EPUB</option></select>
  <label><input type="checkbox" id="remember"> Remember me</label>
  <input id="search" aria-label="Search articles" value="VALUESECRET">
  <button hidden>Hidden attribute button</button>
  <div style="display:none"><button>Display none button</button></div>
  <button style="visibility:hidden">Invisible button</button>
  <div aria-hidden="true"><button>Aria hidden button</button></div>
  <button data-zero>Zero size button</button>
  <section><h2>Find your institution</h2><input id="institution" aria-label="Institution name"><div id="results" role="listbox"></div></section>
  <form id="query-form"><input id="query" aria-label="Query"></form>
  <shadow-host id="host"></shadow-host>
</main>
<div id="banner" role="dialog" aria-label="Cookie consent"><p id="banner-text">We use cookies to improve your experience.</p><button id="accept">Accept all cookies</button></div>
</body></html>`;

// happy-dom's element classes are shared by every Window in the process, and
// other test files leave their own layout stubs on HTMLElement.prototype. Each
// test installs its stubs as own properties of the classes it reads and puts
// back exactly what was there before.
const saved: [object, string, PropertyDescriptor | undefined][] = [];
const windows: Window[] = [];
function patch(target: object, key: string, value: unknown) {
  saved.push([target, key, Object.getOwnPropertyDescriptor(target, key)]);
  Object.defineProperty(target, key, { value, writable: true, configurable: true });
}
function setGlobal(key: string, value: unknown) {
  patch(globalThis, key, value);
}
afterEach(async () => {
  for (const [target, key, descriptor] of saved.splice(0).reverse()) {
    if (descriptor) Object.defineProperty(target, key, descriptor); else Reflect.deleteProperty(target, key);
  }
  for (const win of windows.splice(0)) { await win.happyDOM.abort(); win.close(); }
});

function setup(html = fixture, url = pageURL, shadowMode: "open" | "closed" = "open") {
  const win = new Window({ url });
  windows.push(win);
  win.document.write(html);
  setGlobal("document", win.document);
  setGlobal("papioAgentPage", undefined);
  setGlobal("chrome", undefined);
  // happy-dom has no layout: every element gets a box unless it says data-zero.
  const getClientRects = function (this: Element) {
    return (this.hasAttribute("data-zero") ? [] : [{ width: 10, height: 10 }]) as unknown as DOMRectList;
  };
  // The element last scrolled into view is what a point at its centre hits,
  // unless the cookie banner is present and the element is outside it.
  let scrolled: Element | null = null;
  const scrollIntoView = function (this: Element) { scrolled = this; };
  for (const prototype of [win.Element.prototype, win.HTMLElement.prototype]) {
    patch(prototype, "getClientRects", getClientRects);
    patch(prototype, "scrollIntoView", scrollIntoView);
  }
  win.document.elementFromPoint = (() => {
    const banner = win.document.getElementById("banner");
    if (banner && scrolled && !banner.contains(scrolled as never)) return win.document.getElementById("banner-text");
    const root = scrolled?.getRootNode() as ShadowRoot | undefined;
    return root && "host" in root ? root.host : scrolled;
  }) as never;
  const host = win.document.getElementById("host");
  if (host) {
    const root = host.attachShadow({ mode: shadowMode });
    root.innerHTML = '<button id="shadow-button">Shadow action</button>';
    if (shadowMode === "closed") setGlobal("chrome", { dom: { openOrClosedShadowRoot: (element: unknown) => element === host ? root : null } });
  }
  const institution = win.document.getElementById("institution");
  institution?.addEventListener("input", () => {
    const value = (institution as unknown as HTMLInputElement).value.toLowerCase();
    win.document.getElementById("results")!.innerHTML = value === "" ? "" : ["Example University", "Example College", "Other Institute"]
      .filter(name => name.toLowerCase().includes(value)).map(name => `<button role="option">${name}</button>`).join("");
  });
  for (const anchor of win.document.querySelectorAll("a")) anchor.addEventListener("click", event => event.preventDefault());
  return win;
}

async function observe(maxBytes?: number): Promise<AgentPageObservation> {
  const result = await page(maxBytes === undefined ? { op: "observe" } : { op: "observe", maxBytes });
  if (!("revision" in result)) throw new Error(JSON.stringify(result));
  return result;
}
function find(observation: AgentPageObservation, label: string): ControlV2 {
  const control = observation.controls.find(entry => entry.label === label);
  if (!control) throw new Error(`no control ${label}: ${JSON.stringify(observation.controls)}`);
  return control;
}
const run = (request: AgentPageRequest): Promise<AgentPageResult> => Promise.resolve(page(request));

test("observe lists the visible page in document order, with banner buttons and no hidden control", async () => {
  setup();
  const observation = await observe();
  expect(observation.page).toEqual({ host: "publisher.example", path: "/doi/10.1234/abc", title: "Article page", content_type: "text/html" });
  expect(observation.revision).toMatch(/^[0-9a-f]{64}$/);
  expect(observation.gate).toBeUndefined();
  expect(observation.has_password).toBe(false);
  expect(observation.text).toEqual([
    "# A study of things",
    "Abstract text. See https://data.example/set and /local/path for data.",
    "Repeated line",
    "Format Remember me",
    "# Find your institution",
    "We use cookies to improve your experience.",
  ]);
  expect(observation.controls.map(control => `${control.role}:${control.label}`)).toEqual([
    "link:Home", "link:Download PDF", "link:View PDF", "select:Format", "checkbox:Remember me",
    "textbox:Search articles", "textbox:Institution name", "textbox:Query", "button:Shadow action", "button:Accept all cookies",
  ]);
  expect(find(observation, "Download PDF")).toEqual({ id: expect.stringMatching(/^c\d+$/), role: "link", label: "Download PDF", disabled: false, pdf: true, href: "publisher.example/doi/pdf/10.1234/abc" });
  expect(find(observation, "View PDF")).toMatchObject({ new_tab: true, pdf: true, href: "viewer.example/view/10.1234/abc" });
  expect(find(observation, "Format").options).toEqual(["HTML", "PDF", "EPUB"]);
  expect(find(observation, "Remember me").checked).toBe(false);
  expect(find(observation, "Search articles").filled).toBe(true);
  expect(find(observation, "Institution name").filled).toBe(false);
  for (const control of observation.controls) {
    expect(control.id).toMatch(/^[A-Za-z0-9_-]{1,64}$/);
    expect(["WAIT", "BLOCKED", "__proto__", "constructor", "prototype"]).not.toContain(control.id);
  }
  expect(new Set(observation.controls.map(control => control.id)).size).toBe(observation.controls.length);
});

test("observe carries no query string, fragment, form value or cookie", async () => {
  const win = setup();
  win.document.cookie = "sid=COOKIESECRET";
  const serialized = JSON.stringify(await observe());
  for (const secret of ["QSECRET1", "QSECRET2", "QSECRET3", "QSECRET4", "QSECRET5", "VALUESECRET", "COOKIESECRET", "session=", "#frag", "#page", "#part", "?"])
    expect(serialized).not.toContain(secret);
});

test("a covered link names the banner control; after the banner goes the click works", async () => {
  const win = setup();
  const link = win.document.getElementById("pdf")!;
  const events: string[] = [];
  for (const type of ["pointerdown", "mousedown", "pointerup", "mouseup", "click"]) link.addEventListener(type, () => events.push(type));
  win.document.getElementById("accept")!.addEventListener("click", () => win.document.getElementById("banner")!.remove());
  const first = await observe();
  const covered = await run({ op: "click", id: find(first, "Download PDF").id, revision: first.revision });
  expect(covered).toEqual({ ok: false, reason: "covered", by: 'div role=dialog "Cookie consent" with button "Accept all cookies"' });
  expect(events).toEqual([]);
  expect(await run({ op: "click", id: find(first, "Accept all cookies").id, revision: first.revision })).toEqual({ ok: true, effect: "clicked" });
  expect(win.document.getElementById("banner")).toBeNull();
  // The banner's removal changed the page: the old revision is stale.
  expect(await run({ op: "click", id: find(first, "Download PDF").id, revision: first.revision })).toEqual({ ok: false, reason: "stale" });
  const second = await observe();
  expect(second.revision).not.toBe(first.revision);
  expect(find(second, "Download PDF").id).toBe(find(first, "Download PDF").id);
  expect(await run({ op: "click", id: find(second, "Download PDF").id, revision: second.revision })).toEqual({ ok: true, effect: "clicked" });
  expect(events).toEqual(["pointerdown", "mousedown", "pointerup", "mouseup", "click"]);
});

test("typing into an institution search fires per-character input events and the options appear", async () => {
  const win = setup();
  const field = win.document.getElementById("institution") as unknown as HTMLInputElement;
  const events: string[] = [];
  for (const type of ["keydown", "keypress", "input", "keyup", "change"]) field.addEventListener(type, event => {
    const input = event as unknown as InputEvent;
    events.push(type === "input" ? `input:${input.inputType}:${input.data ?? ""}:${field.value}` : type);
  });
  const first = await observe();
  expect(first.controls.some(control => control.role === "option")).toBe(false);
  expect(await run({ op: "type", id: find(first, "Institution name").id, revision: first.revision, text: "Ex" })).toEqual({ ok: true });
  expect(field.value).toBe("Ex");
  expect(events).toEqual([
    "input:deleteContentBackward::",
    "keydown", "keypress", "input:insertText:E:E", "keyup",
    "keydown", "keypress", "input:insertText:x:Ex", "keyup",
    "change",
  ]);
  const second = await observe();
  expect(second.controls.filter(control => control.role === "option").map(control => control.label)).toEqual(["Example University", "Example College"]);
  expect(find(second, "Institution name").filled).toBe(true);
});

test("type with submit presses Enter and submits the form unless Enter is prevented", async () => {
  const win = setup();
  const form = win.document.getElementById("query-form")!;
  const field = win.document.getElementById("query")!;
  let submits = 0;
  form.addEventListener("submit", event => { event.preventDefault(); submits++; });
  let observation = await observe();
  expect(await run({ op: "type", id: find(observation, "Query").id, revision: observation.revision, text: "10.1234/abc", submit: true })).toEqual({ ok: true });
  expect(submits).toBe(1);
  field.addEventListener("keydown", event => { if ((event as unknown as KeyboardEvent).key === "Enter") event.preventDefault(); });
  observation = await observe();
  expect(await run({ op: "type", id: find(observation, "Query").id, revision: observation.revision, text: "other", submit: true })).toEqual({ ok: true });
  expect(submits).toBe(1);
});

test("select chooses an observed option by index and refuses others", async () => {
  const win = setup();
  const select = win.document.getElementById("format") as unknown as HTMLSelectElement;
  let changes = 0;
  select.addEventListener("change", () => changes++);
  const observation = await observe();
  const id = find(observation, "Format").id;
  expect(await run({ op: "select", id, revision: observation.revision, option: 3 })).toEqual({ ok: false, reason: "option_range" });
  // An option beyond the observed (trimmed) list is out of range even when the page has it.
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", `<select id="long" aria-label="Long">${Array.from({ length: 25 }, (_, n) => `<option>Item ${n}</option>`).join("")}</select>`);
  const long = await observe();
  expect(find(long, "Long").options).toHaveLength(20);
  expect(await run({ op: "select", id: find(long, "Long").id, revision: long.revision, option: 22 })).toEqual({ ok: false, reason: "option_range" });
  expect((win.document.getElementById("long") as unknown as HTMLSelectElement).selectedIndex).toBe(0);
  expect(await run({ op: "select", id: find(long, "Home").id, revision: long.revision, option: 0 })).toEqual({ ok: false, reason: "not_select" });
  expect(await run({ op: "select", id, revision: long.revision, option: 1 })).toEqual({ ok: true, chosen: "PDF" });
  expect(select.selectedIndex).toBe(1);
  expect(changes).toBe(1);
});

test("a link that opens another browsing context is not clicked; link returns the full address", async () => {
  const win = setup();
  const blank = win.document.getElementById("blank")!;
  const events: string[] = [];
  for (const type of ["pointerdown", "mousedown", "click"]) blank.addEventListener(type, () => events.push(type));
  const observation = await observe();
  expect(await run({ op: "click", id: find(observation, "View PDF").id, revision: observation.revision }))
    .toEqual({ ok: true, effect: "new_tab", url: "https://viewer.example/view/10.1234/abc?sig=QSECRET3" });
  expect(events).toEqual([]);
  expect(await run({ op: "link", id: find(observation, "Download PDF").id, revision: observation.revision }))
    .toEqual({ ok: true, url: "https://publisher.example/doi/pdf/10.1234/abc?download=QSECRET2#page=3", new_tab: false });
  expect(await run({ op: "link", id: find(observation, "View PDF").id, revision: observation.revision }))
    .toEqual({ ok: true, url: "https://viewer.example/view/10.1234/abc?sig=QSECRET3", new_tab: true });
  expect(await run({ op: "link", id: find(observation, "Accept all cookies").id, revision: observation.revision })).toEqual({ ok: false, reason: "not_link" });
});

test("a password field sets has_password and the gate, never its value, and is never typed into", async () => {
  const win = setup();
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", '<form><input type="password" id="pw" value="PWSECRET" aria-label="Your password"></form><input id="flip" aria-label="Flip field">');
  const observation = await observe();
  expect(observation.gate).toBe("credentials_required");
  expect(observation.has_password).toBe(true);
  const serialized = JSON.stringify(observation);
  expect(serialized).not.toContain("PWSECRET");
  expect(serialized).not.toContain("Your password");
  // Controls stay listed, but no click runs while the page shows a human gate.
  expect(await run({ op: "click", id: find(observation, "Accept all cookies").id, revision: observation.revision })).toEqual({ ok: false, reason: "gate" });
  // A field that turned into a password field is refused before any revision check.
  const flip = win.document.getElementById("flip") as unknown as HTMLInputElement;
  let events = 0;
  for (const type of ["keydown", "input", "change"]) flip.addEventListener(type, () => events++);
  flip.setAttribute("type", "password");
  expect(await run({ op: "type", id: find(observation, "Flip field").id, revision: observation.revision, text: "x" })).toEqual({ ok: false, reason: "password" });
  expect(flip.value).toBe("");
  expect(events).toBe(0);
  // A card field is a payment gate and is never listed either.
  win.document.getElementById("pw")!.remove();
  flip.remove();
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", '<input name="cc-number" aria-label="Card number" value="4111CARD">');
  const card = await observe();
  expect(card.gate).toBe("payment_required");
  expect(card.has_password).toBe(false);
  expect(JSON.stringify(card)).not.toContain("Card number");
  expect(JSON.stringify(card)).not.toContain("4111CARD");
});

test("a username-first sign-in form is reported; institution search, site search and newsletter email fields are not", async () => {
  const body = (inner: string) => `<!doctype html><html><head><title>Sign in</title></head><body><main>${inner}</main></body></html>`;
  const cases: [string, string, boolean, boolean][] = [
    ["autocomplete username", '<form action="/auth/next"><label>Account <input autocomplete="username" name="acct"></label><button>Next</button></form>', true, true],
    ["email field named email", '<form><input type="email" name="email" aria-label="Email"><button type="submit">Continue</button></form><form id="other"><input id="query" aria-label="Query"></form>', true, false],
    ["institution search box", '<form><input id="institution" aria-label="Institution name"><button>Find</button></form>', false, false],
    ["site search box", '<form role="search"><input type="email" name="email" aria-label="Search"><button>Go</button></form>', false, false],
    ["newsletter email form", '<form class="newsletter-signup"><p>Get table of contents alerts</p><input type="email" name="email" aria-label="Email"><button>Subscribe</button></form>', false, false],
  ];
  for (const [label, inner, hasUsername, onlyForm] of cases) {
    setup(body(inner), "https://login.example.edu/auth/login");
    const observation = await observe();
    expect([label, observation.has_username]).toEqual([label, hasUsername]);
    expect([label, observation.username_only_form]).toEqual([label, onlyForm]);
    expect(observation.has_password).toBe(false);
  }
});
test("a challenge frame sets the gate and contributes no control and no text", async () => {
  const win = setup();
  const main = win.document.querySelector("main")!;
  main.insertAdjacentHTML("beforeend", '<iframe src="https://www.google.com/recaptcha/api2/anchor?k=RECAPSECRET" title="reCAPTCHA"></iframe>');
  expect((await observe()).gate).toBe("challenge_required");
  main.querySelector("iframe")!.remove();
  expect((await observe()).gate).toBeUndefined();
  main.insertAdjacentHTML("beforeend", `
    <div class="cf-turnstile" data-sitekey="0x4AAAA"><p>Checking CHALLENGETEXT</p><button>Verify you are human</button>
      <iframe src="https://challenges.cloudflare.com/turnstile/if?sitekey=CHALSECRET" title="Widget containing a Cloudflare security challenge"></iframe></div>`);
  const observation = await observe();
  expect(observation.gate).toBe("challenge_required");
  const serialized = JSON.stringify(observation);
  for (const secret of ["Verify you are human", "CHALLENGETEXT", "CHALSECRET", "RECAPSECRET", "cloudflare", "recaptcha"]) expect(serialized).not.toContain(secret);
});

test("disabled, read-only and non-text targets are refused without dispatch", async () => {
  const win = setup();
  win.document.getElementById("banner")!.remove();
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", `
    <button id="off" disabled>Disabled button</button><a id="offlink" href="/x" aria-disabled="true">Disabled link</a>
    <input id="fixed" readonly aria-label="Fixed field"><input id="offfield" disabled aria-label="Off field">
    <select aria-label="Partly"><option>One</option><option disabled>Two</option></select>`);
  let events = 0;
  for (const id of ["off", "offlink", "fixed"]) for (const type of ["pointerdown", "click", "keydown", "input"]) win.document.getElementById(id)!.addEventListener(type, () => events++);
  const observation = await observe();
  const revision = observation.revision;
  expect(find(observation, "Disabled button").disabled).toBe(true);
  expect(await run({ op: "click", id: find(observation, "Disabled button").id, revision })).toEqual({ ok: false, reason: "disabled" });
  expect(await run({ op: "link", id: find(observation, "Disabled link").id, revision })).toEqual({ ok: false, reason: "disabled" });
  expect(await run({ op: "type", id: find(observation, "Fixed field").id, revision, text: "x" })).toEqual({ ok: false, reason: "disabled" });
  expect(await run({ op: "type", id: find(observation, "Off field").id, revision, text: "x" })).toEqual({ ok: false, reason: "disabled" });
  expect((win.document.getElementById("offfield") as unknown as HTMLInputElement).value).toBe("");
  expect(await run({ op: "type", id: find(observation, "Download PDF").id, revision, text: "x" })).toEqual({ ok: false, reason: "not_text" });
  expect(await run({ op: "select", id: find(observation, "Partly").id, revision, option: 1 })).toEqual({ ok: false, reason: "disabled" });
  expect(events).toBe(0);
});

test("dialog gates keep the v1 meaning, except a bare institution sign-in chooser", async () => {
  const win = setup();
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", '<div role="dialog" id="chooser"><h2>Sign in via your institution</h2><input aria-label="Organisation"></div>');
  const chooser = await observe();
  expect(chooser.gate).toBeUndefined();
  expect(find(chooser, "Organisation").role).toBe("textbox");
  win.document.getElementById("chooser")!.remove();
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", '<dialog open><p>You must accept the terms of use.</p><button>I agree</button></dialog>');
  expect((await observe()).gate).toBe("consent_required");
});

test("open and closed shadow roots are observed in place and their buttons are clickable", async () => {
  for (const mode of ["open", "closed"] as const) {
    const win = setup(fixture, pageURL, mode);
    const root = mode === "open" ? win.document.getElementById("host")!.shadowRoot! : undefined;
    const observation = await observe();
    const control = find(observation, "Shadow action");
    expect(control.role).toBe("button");
    if (root) {
      let clicks = 0;
      root.getElementById("shadow-button")!.addEventListener("click", () => clicks++);
      win.document.getElementById("banner")!.remove();
      const fresh = await observe();
      expect(await run({ op: "click", id: find(fresh, "Shadow action").id, revision: fresh.revision })).toEqual({ ok: true, effect: "clicked" });
      expect(clicks).toBe(1);
    }
  }
});

test("revision is stable on an unchanged page and changes with options, checked state and path", async () => {
  const win = setup();
  const first = await observe();
  expect((await observe()).revision).toBe(first.revision);
  win.document.getElementById("format")!.insertAdjacentHTML("beforeend", "<option>XML</option>");
  const options = await observe();
  expect(options.revision).not.toBe(first.revision);
  (win.document.getElementById("remember") as unknown as HTMLInputElement).checked = true;
  const checked = await observe();
  expect(checked.revision).not.toBe(options.revision);
  expect(find(checked, "Remember me").checked).toBe(true);
  win.history.pushState({}, "", "/doi/10.1234/other");
  const moved = await observe();
  expect(moved.page.path).toBe("/doi/10.1234/other");
  expect(moved.revision).not.toBe(checked.revision);
});

test("a stale revision on click, type, select and link does nothing", async () => {
  const win = setup();
  const link = win.document.getElementById("pdf")!;
  let clicks = 0;
  link.addEventListener("click", () => clicks++);
  const select = win.document.getElementById("format") as unknown as HTMLSelectElement;
  const field = win.document.getElementById("institution") as unknown as HTMLInputElement;
  const observation = await observe();
  // A revision that was never observed is stale on an unchanged page.
  expect(await run({ op: "click", id: find(observation, "Accept all cookies").id, revision: "0".repeat(64) })).toEqual({ ok: false, reason: "stale" });
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", "<button>New button</button>");
  const revision = observation.revision;
  expect(await run({ op: "click", id: find(observation, "Accept all cookies").id, revision })).toEqual({ ok: false, reason: "stale" });
  expect(await run({ op: "type", id: find(observation, "Institution name").id, revision, text: "Example" })).toEqual({ ok: false, reason: "stale" });
  expect(await run({ op: "select", id: find(observation, "Format").id, revision, option: 2 })).toEqual({ ok: false, reason: "stale" });
  expect(await run({ op: "link", id: find(observation, "Download PDF").id, revision })).toEqual({ ok: false, reason: "stale" });
  expect(clicks).toBe(0);
  expect(field.value).toBe("");
  expect(select.selectedIndex).toBe(0);
  expect(win.document.getElementById("banner")).not.toBeNull();
});

test("malformed requests return invalid and never throw", async () => {
  setup();
  expect(await run(null as unknown as AgentPageRequest)).toEqual({ ok: false, reason: "invalid" });
  expect(await run({ op: "nothing" } as unknown as AgentPageRequest)).toEqual({ ok: false, reason: "invalid" });
  expect(await run({ op: "observe", maxBytes: 0 })).toEqual({ ok: false, reason: "invalid" });
  expect(await run({ op: "click", id: "WAIT!", revision: "0".repeat(64) })).toEqual({ ok: false, reason: "invalid" });
  expect(await run({ op: "select", id: "c1", revision: "0".repeat(64), option: -1 })).toEqual({ ok: false, reason: "invalid" });
});

function budgetPage() {
  const parts: string[] = ["<main>"];
  for (let paragraph = 0; paragraph < 150; paragraph++) parts.push(`<p>Paragraph ${paragraph} of the body text, long enough to count.</p>`);
  for (let control = 0; control < 300; control++) {
    if (control % 15 === 0) {
      const options = Array.from({ length: 40 }, (_, option) => `<option>Choice ${control}-${option} with a longer label</option>`).join("");
      parts.push(`<select aria-label="Select ${control}">${options}</select>`);
    } else parts.push(`<button>Button number ${control}</button>`);
  }
  parts.push("</main>");
  return parts.join("");
}
const encodedSize = (observation: AgentPageObservation) =>
  new TextEncoder().encode(JSON.stringify({ page: observation.page, text: observation.text, controls: observation.controls })).length;

test("budget trims options, then controls, then text, deterministically", async () => {
  setup(budgetPage(), "https://publisher.example/list");
  const full = await observe();
  expect(full.controls).toHaveLength(120);
  expect(full.text).toHaveLength(120);
  expect(Math.max(...full.controls.map(control => control.options?.length ?? 0))).toBe(20);
  expect(await observe()).toEqual(full);

  const optionsOnly = await observe(encodedSize(full) - 400);
  expect(encodedSize(optionsOnly)).toBeLessThanOrEqual(encodedSize(full) - 400);
  expect(optionsOnly.controls).toHaveLength(120);
  expect(optionsOnly.text).toEqual(full.text);
  const lengths = optionsOnly.controls.flatMap(control => control.options ? [control.options.length] : []);
  expect(Math.max(...lengths) - Math.min(...lengths)).toBeLessThanOrEqual(1);
  expect(lengths.reduce((a, b) => a + b, 0)).toBeLessThan(full.controls.reduce((sum, control) => sum + (control.options?.length ?? 0), 0));
  expect(optionsOnly.revision).not.toBe(full.revision);

  for (const maxBytes of [9000, 2500]) {
    const trimmed = await observe(maxBytes);
    expect(encodedSize(trimmed)).toBeLessThanOrEqual(maxBytes);
    expect(trimmed.controls.length).toBeLessThan(120);
    expect(trimmed.controls.every(control => control.options === undefined || control.options.length === 0)).toBe(true);
    expect(trimmed.controls.map(control => control.id)).toEqual(full.controls.slice(0, trimmed.controls.length).map(control => control.id));
    if (trimmed.text.length < full.text.length) expect(trimmed.controls).toEqual([]);
    expect(trimmed.text).toEqual(full.text.slice(0, trimmed.text.length));
    expect(await observe(maxBytes)).toEqual(trimmed);
  }
  expect((await observe(2500)).text.length).toBeLessThan(full.text.length);

  // A second document with the same content gives the same projection.
  setup(budgetPage(), "https://publisher.example/list");
  const again = await observe(9000);
  const first = await (async () => { setup(budgetPage(), "https://publisher.example/list"); return observe(9000); })();
  expect({ page: again.page, text: again.text, controls: again.controls }).toEqual({ page: first.page, text: first.text, controls: first.controls });
});

function pdfBody(size: number) {
  const body = new Uint8Array(size);
  body.set(new TextEncoder().encode("%PDF-1.7\n"));
  for (let index = 9; index < size; index++) body[index] = index % 251;
  return body;
}
type FetchCall = { url: string; init: RequestInit | undefined };
function mockFetch(responses: (() => Response | Promise<Response>)[]) {
  const calls: FetchCall[] = [];
  setGlobal("fetch", async (url: string, init?: RequestInit) => {
    calls.push({ url: String(url), init });
    const next = responses.shift();
    if (!next) throw new Error("unexpected fetch");
    return next();
  });
  return calls;
}

test("pdf_begin keeps a PDF in 1 MiB chunks that concatenate to the body", async () => {
  setup();
  const body = pdfBody(2.5 * (1 << 20));
  const calls = mockFetch([() => new Response(body, { headers: { "content-type": "application/pdf" } })]);
  expect(await run({ op: "pdf_begin" })).toEqual({ ok: true, is_pdf: true, status: 200, content_type: "application/pdf", bytes: body.length, chunks: 3 });
  expect(calls).toEqual([{ url: pageURL, init: { credentials: "include", cache: "force-cache" } }]);
  const parts: Buffer[] = [];
  for (let index = 0; index < 3; index++) {
    const chunk = await run({ op: "pdf_chunk", index });
    if (!("base64" in chunk)) throw new Error(JSON.stringify(chunk));
    parts.push(Buffer.from(chunk.base64, "base64"));
  }
  expect(parts.map(part => part.length)).toEqual([1 << 20, 1 << 20, 0.5 * (1 << 20)]);
  expect(Buffer.concat(parts).equals(Buffer.from(body))).toBe(true);
  expect(await run({ op: "pdf_chunk", index: 3 })).toEqual({ ok: false, reason: "invalid" });
  expect(await run({ op: "pdf_end" })).toEqual({ ok: true });
  expect(await run({ op: "pdf_chunk", index: 0 })).toEqual({ ok: false, reason: "no_pdf" });
});

test("pdf_begin on an HTML body keeps nothing; a failed first fetch is retried once with the default cache", async () => {
  setup();
  const html = () => new Response("<html><body>Sign in</body></html>", { headers: { "content-type": "text/html; charset=utf-8" } });
  const htmlCalls = mockFetch([html, html]);
  expect(await run({ op: "pdf_begin" })).toEqual({ ok: true, is_pdf: false, status: 200, content_type: "text/html; charset=utf-8", bytes: 33, chunks: 0 });
  expect(htmlCalls.map(call => call.init?.cache)).toEqual(["force-cache", "default"]);
  expect(await run({ op: "pdf_chunk", index: 0 })).toEqual({ ok: false, reason: "no_pdf" });

  const body = pdfBody(1000);
  const calls = mockFetch([() => { throw new TypeError("Failed to fetch"); }, () => new Response(body)]);
  expect(await run({ op: "pdf_begin" })).toMatchObject({ ok: true, is_pdf: true, bytes: 1000, chunks: 1 });
  expect(calls.map(call => call.init)).toEqual([{ credentials: "include", cache: "force-cache" }, { credentials: "include", cache: "default" }]);

  mockFetch([() => { throw new TypeError("Failed to fetch"); }, () => { throw new TypeError("Failed to fetch"); }]);
  expect(await run({ op: "pdf_begin" })).toEqual({ ok: false, reason: "fetch_failed" });
  expect(await run({ op: "pdf_chunk", index: 0 })).toEqual({ ok: false, reason: "no_pdf" });
});

test("pdf_begin refuses a body above 100 MiB", async () => {
  setup();
  const mebibyte = pdfBody(1 << 20);
  let sent = 0;
  const stream = () => new Response(new ReadableStream<Uint8Array>({
    pull(controller) { if (sent++ < 101) controller.enqueue(mebibyte); else controller.close(); },
  }));
  const calls = mockFetch([stream]);
  expect(await run({ op: "pdf_begin" })).toEqual({ ok: false, reason: "too_large" });
  expect(calls).toHaveLength(1);
  expect(sent).toBeLessThan(103);
  mockFetch([() => new Response("x", { headers: { "content-length": String(101 * (1 << 20)) } })]);
  expect(await run({ op: "pdf_begin" })).toEqual({ ok: false, reason: "too_large" });
  expect(await run({ op: "pdf_chunk", index: 0 })).toEqual({ ok: false, reason: "no_pdf" });
});

test("pdf_begin with an observed link fetches the link's full address and checks the revision", async () => {
  const win = setup();
  const observation = await observe();
  const id = find(observation, "Download PDF").id;
  const calls = mockFetch([() => new Response(pdfBody(100))]);
  expect(await run({ op: "pdf_begin", id, revision: observation.revision })).toMatchObject({ ok: true, is_pdf: true, chunks: 1 });
  expect(calls[0]!.url).toBe("https://publisher.example/doi/pdf/10.1234/abc?download=QSECRET2#page=3");
  win.document.querySelector("main")!.insertAdjacentHTML("beforeend", "<button>Changed</button>");
  expect(await run({ op: "pdf_begin", id, revision: observation.revision })).toEqual({ ok: false, reason: "stale" });
  expect(calls).toHaveLength(1);
});

test("scroll moves the document one viewport", async () => {
  const win = setup();
  const moves: number[] = [];
  win.scrollBy = ((x: number, y: number) => { moves.push(y); }) as never;
  expect(await run({ op: "scroll", direction: "down" })).toEqual({ ok: true });
  expect(await run({ op: "scroll", direction: "up" })).toEqual({ ok: true });
  expect(moves).toEqual([win.innerHeight, -win.innerHeight]);
});
