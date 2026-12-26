// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The two functions papio injects into the page the researcher is acting on:
// the metadata harvester and the three-second acknowledgement chip. The popup
// and the background worker both inject them. They live here, not in popup.ts,
// because a Firefox event page has a `document`, so importing popup.ts from
// the background would start the popup there.

import type { PageDOIProbe } from "./deliver";

/** What the injected harvester returns: raw candidates plus the page's own
 * title. No identifier decision is made in page scope. */
export interface PageProbeResult {
  url: string;
  probe: PageDOIProbe;
  title?: string;
}

/**
 * Runs INSIDE the page via scripting.executeScript — must stay fully
 * self-contained (no outer-scope references survive serialization).
 *
 * It therefore harvests *candidates* and decides nothing. Identifier
 * extraction lives in `extractPageDOI`/`doiFromURL` (`deliver.ts`), which the
 * popup applies to this probe once it is back in extension scope. That split
 * exists because URL-origin extraction needs a route registry that cannot be
 * serialized into a page, and keeping a second copy of it here is exactly how
 * the two implementations drifted: this function used to scan URLs with a text
 * regex, which absorbed query tokens into the DOI.
 */
export function collectPageMetadata(): PageProbeResult {
  const clean = (value: string | null | undefined): string => (value ?? "").trim();
  const metaTags = Array.from(document.querySelectorAll("meta[name]"));
  const meta = metaTags
    .map((element) => ({
      name: clean(element.getAttribute("name")),
      content: clean(element.getAttribute("content")),
    }))
    .filter((tag) => tag.name.length > 0 && tag.content.length > 0);
  const canonical = clean(document.querySelector('link[rel="canonical"]')?.getAttribute("href"));
  const ogURL = clean(document.querySelector('meta[property="og:url"]')?.getAttribute("content"));
  // Keep any link that could resolve to doi.org, including a relative href on a
  // doi.org page and an uppercased host. The extractor resolves against the
  // page's own URL and re-checks the host, so an over-broad keep here is only a
  // few extra strings, whereas an over-narrow one silently loses identifiers.
  const anchorHrefs = Array.from(document.querySelectorAll("a[href]"))
    .slice(0, 1000)
    .map((link) => clean(link.getAttribute("href")))
    .filter((href) => href.length > 0 && (href.toLowerCase().includes("doi.org") || /(^|\/)10\.\d{4,9}\//.test(href)));
  // A locator, not an extractor: the page's text can be 200 KB and crossing that
  // through the injection boundary on every popup open would be wasteful, so the
  // first DOI-shaped run is located here and the authoritative trimming and
  // validation still happen in `extractPageDOI`.
  //
  // The locator MUST agree with `sniffDOI` on which run comes first, or the
  // answer changes. Three details do that, each of which was a real regression
  // when it was missing: decode before matching (a page can print
  // `10.1000%2Fx`), require a word boundary (so `x10.1000/embedded` does not
  // beat a later genuine DOI), and never truncate a run — a run cut to a
  // length limit can itself be a *valid but different* DOI, so an implausibly
  // long one declines instead.
  const rawBody = (document.body?.innerText ?? "").slice(0, 200_000);
  let decodedBody = rawBody;
  try {
    decodedBody = decodeURIComponent(rawBody);
  } catch {
    // Keep raw text when the page contains malformed escapes.
  }
  const bodyRun = decodedBody.match(/\b10\.\d{4,9}\/[^\s"'<>?#]+/)?.[0] ?? "";
  const bodyText = bodyRun.length > 0 && bodyRun.length <= 512 ? bodyRun : "";
  const title = meta.find((tag) => tag.name.toLowerCase() === "citation_title")?.content
    ?? document.title.trim();
  return {
    url: location.href,
    probe: {
      meta,
      ...(canonical ? { canonical } : {}),
      ...(ogURL ? { ogURL } : {}),
      href: location.href,
      ...(anchorHrefs.length > 0 ? { anchorHrefs } : {}),
      ...(bodyText ? { bodyText } : {}),
    },
    ...(title ? { title } : {}),
  };
}

/** The closed set of acknowledgements the host page may show. ADR-0023
 * Decision 1: one short label for one action, and nothing else — no identifier,
 * title, URL, provider, job id, progress, or daemon prose. The popup shows its
 * own errors, so it sends only the first four. The rest answer a right-click or
 * the keyboard shortcut, which have no other surface (direct-acquire.ts). */
export type InPageAcknowledgementKind =
  | "queued"
  | "already_queued"
  | "pdf_started"
  | "pdf_received"
  | "already_held"
  | keyof typeof ACKNOWLEDGEMENT_FAILURES;

/** The failure labels. The injected function takes one as an argument, because
 * the same words are kept for papio's own UI when a page refuses injection. */
export const ACKNOWLEDGEMENT_FAILURES = {
  no_identifier: "No DOI, arXiv ID, PMID or PMCID found",
  several_identifiers: "Select one identifier at a time",
  unavailable: "papio is not connected",
  outdated: "Update papio to add this paper",
  failed: "papio could not add this paper",
} as const;

/**
 * Runs INSIDE the page via scripting.executeScript, so — like
 * collectPageMetadata above — it must stay fully self-contained: no
 * outer-scope reference, module import, or shared constant survives
 * serialization, which is why the copy table and the tone literals are
 * duplicated in the body rather than shared with the extension's tokens.
 *
 * ADR-0023 Decision 1's sixth surface. It exists because the popup closes on
 * click, so its own inline result can vanish before the researcher reads it.
 * The chip is noninteractive (`pointer-events: none`), installs no observer,
 * listener, content script, or persistence, and removes itself after three
 * seconds; navigation removes it naturally and an SPA keeps it for at most that
 * lifetime. The host is `aria-hidden` because the popup's stable announcer has
 * already reported the same action — a second announcement would be a duplicate,
 * not an aid. `announce` is for an action with no popup behind it: the chip is
 * then the only report, so it is a status region instead.
 */
export function renderInPageAcknowledgement(
  kind: InPageAcknowledgementKind,
  announce = false,
  failure?: string,
): void {
  const HOST_ID = "papio-extension-action-ack-v1";
  const DWELL_MS = 3_000;
  const ENTER_MS = 180;
  const EXIT_MS = 140;
  const COPY: Record<string, { label: string; glyph: string; tone: "success" | "info" | "continuing" | "error" }> = {
    queued: { label: "Added to papio", glyph: "✓", tone: "success" },
    already_queued: { label: "Already in papio", glyph: "•", tone: "info" },
    pdf_started: { label: "papio is handling this PDF", glyph: "→", tone: "continuing" },
    pdf_received: { label: "PDF received by papio", glyph: "✓", tone: "success" },
    already_held: { label: "You already have this paper", glyph: "•", tone: "info" },
  };
  const copy = failure === undefined
    ? COPY[kind]
    : { label: failure, glyph: "!", tone: "error" as const };
  if (copy === undefined) return;
  // Foreground / border / surface, mirroring the extension's own light and dark
  // token values exactly. Literals, not variables: the page has no access to the
  // extension's stylesheet.
  const TONES: Record<string, { light: [string, string, string]; dark: [string, string, string] }> = {
    success: { light: ["#245e45", "#78aa8f", "#edf7f1"], dark: ["#b3ddc2", "#568f6d", "#1d3329"] },
    info: { light: ["#12549b", "#8db9eb", "#eaf3ff"], dark: ["#a8d0ff", "#4f85bc", "#183956"] },
    continuing: { light: ["#426789", "#b8c5d1", "#eef3f6"], dark: ["#aecbe4", "#526579", "#263340"] },
    error: { light: ["#8f2f28", "#d94f3d", "#fff0ed"], dark: ["#ffb2a8", "#ef6a57", "#3a2223"] },
  };
  const prior = document.getElementById(HOST_ID);
  if (prior !== null) prior.remove();
  const host = document.createElement("div");
  host.id = HOST_ID;
  if (announce) host.setAttribute("role", "status");
  else host.setAttribute("aria-hidden", "true");
  host.style.cssText = [
    "position:fixed",
    "right:16px",
    "bottom:16px",
    "z-index:2147483647",
    "pointer-events:none",
    "margin:0",
    "padding:0",
    "border:0",
  ].join(";");
  // Open, not closed: isolation is what a shadow root is for here, and an open
  // root stays inspectable and testable without weakening that isolation.
  const root = host.attachShadow({ mode: "open" });
  const dark = window.matchMedia("(prefers-color-scheme: dark)").matches;
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  const [ink, border, surface] = dark ? TONES[copy.tone]!.dark : TONES[copy.tone]!.light;
  const chip = document.createElement("div");
  chip.style.cssText = [
    "align-items:center",
    `background:${surface}`,
    `border:1px solid ${border}`,
    "border-radius:8px",
    "box-shadow:0 8px 24px rgb(24 34 49 / 16%)",
    `color:${ink}`,
    "display:flex",
    "font:600 13px/1.4 ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif",
    "gap:12px",
    "max-width:min(320px, calc(100vw - 32px))",
    "padding:12px",
    "opacity:0",
    reduceMotion ? "transform:none" : "transform:translateY(8px)",
    reduceMotion ? "transition:opacity 0.01ms linear" : `transition:opacity ${ENTER_MS}ms cubic-bezier(0.25, 1, 0.5, 1), transform ${ENTER_MS}ms cubic-bezier(0.25, 1, 0.5, 1)`,
  ].join(";");
  const glyph = document.createElement("span");
  glyph.textContent = copy.glyph;
  glyph.style.cssText = "flex:none;font-size:14px;line-height:1";
  const label = document.createElement("span");
  label.textContent = copy.label;
  chip.append(glyph, label);
  root.append(chip);
  document.documentElement.append(host);
  requestAnimationFrame(() => {
    chip.style.opacity = "1";
    chip.style.transform = "none";
  });
  window.setTimeout(() => {
    chip.style.transition = reduceMotion
      ? "opacity 0.01ms linear"
      : `opacity ${EXIT_MS}ms cubic-bezier(0.5, 0, 0.75, 0), transform ${EXIT_MS}ms cubic-bezier(0.5, 0, 0.75, 0)`;
    chip.style.opacity = "0";
    if (!reduceMotion) chip.style.transform = "translateY(4px)";
    // Under reduced motion the JS delay collapses with the CSS transition, so
    // the host is never left invisible-but-present.
    window.setTimeout(() => host.remove(), reduceMotion ? 0 : EXIT_MS);
  }, DWELL_MS);
}
