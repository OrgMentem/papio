// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Reads the one paper a link or a text selection names, or declines. Used by
// the right-click menu (direct-acquire.ts), where nobody reviews the result
// before a job is created: a wrong identifier acquires a wrong paper, so every
// ambiguity here is a refusal.

import { DOI_PATTERN, doiFromURL } from "./deliver";

export type PaperIdentifier = { kind: "doi" | "arxiv" | "pmid" | "pmcid"; value: string };

export type SelectionIdentifier =
  | { ok: true; identifier: PaperIdentifier }
  | { ok: false; reason: "none" | "several" };

// The same shapes internal/work accepts (arxivNewRE, arxivOldRE, pmidRE,
// pmcidRE). An explicit version stays: acquisition is version-preserving.
const ARXIV_ID = String.raw`(?:\d{4}\.\d{4,5}|[a-z-]+(?:\.[A-Z]{2})?\/\d{7})(?:v\d+)?`;
const ARXIV_PATH_RE = new RegExp(String.raw`^\/(?:abs|pdf|html)\/(${ARXIV_ID})(?:\.pdf)?\/?$`);
// Bare digits are never an identifier: only a labelled value counts
// (dev/agents/identifiers.md). The lookaheads refuse a longer run instead of
// cutting it to a valid but different identifier.
const ARXIV_LABELED_RE = new RegExp(String.raw`\b[aA][rR][xX][iI][vV]\s*:\s*(${ARXIV_ID})(?![\w/]|\.\w)`, "g");
const PMID_LABELED_RE = /\bPMID\s*:\s*(\d{1,10})(?![\w/]|\.\w)/gi;
// A PMCID carries its own label, the "PMC" prefix. A bare number is never one.
const PMCID_RE = /(?<![\w./-])PMC0*([1-9]\d{0,9})(?![\w/]|\.\w)/gi;

/** A URL inside selected text, with or without a scheme. A schemeless one must
 * start its word, so a DOI suffix that looks like `host.tld/` stays DOI text. */
const URL_IN_TEXT_RE =
  /https?:\/\/[^\s<>"']+|(?<![^\s(<[{"'])(?:[a-z0-9-]+\.)+[a-z]{2,}\/[^\s<>"']+/gi;

/** A selection longer than this is prose, not an identifier. Declining also
 * avoids a cut-off run that is a valid but different DOI. */
const MAX_SELECTION_CHARS = 4_000;

/** Remove sentence punctuation. A closing bracket goes only when nothing in the
 * value opened it, because `10.1016/S0140-6736(05)12345-6` and
 * `10.1016/0022-2836(82)90123(4)` are complete DOIs. */
function trimSentenceEnd(raw: string): string {
  let value = raw;
  for (;;) {
    const last = value.at(-1);
    if (last === undefined) return value;
    if (/[.,;:!?\]}>'"”’»]/.test(last)) {
      value = value.slice(0, -1);
      continue;
    }
    if (last === ")" && value.split(")").length > value.split("(").length) {
      value = value.slice(0, -1);
      continue;
    }
    return value;
  }
}

function validPMID(value: string): boolean {
  return /^\d{1,10}$/.test(value) && /[1-9]/.test(value);
}

/** The article page of PubMed Central or Europe PMC, as page-scan.ts reads it:
 * a deeper path names a figure, a supplement or another file of the article. */
function pmcidFromURL(url: URL): string | undefined {
  const host = url.hostname.toLowerCase().replace(/^www\./, "");
  const path = url.pathname;
  const match =
    host === "pmc.ncbi.nlm.nih.gov"
      ? /^\/articles\/PMC([1-9]\d{0,9})\/?$/i.exec(path)
      : host === "ncbi.nlm.nih.gov"
        ? /^\/pmc\/articles\/PMC([1-9]\d{0,9})\/?$/i.exec(path)
        : host === "europepmc.org"
          ? (/^\/articles\/PMC([1-9]\d{0,9})\/?$/i.exec(path) ??
            /^\/article\/PMC\/(?:PMC)?([1-9]\d{0,9})\/?$/i.exec(path))
          : null;
  return match === null ? undefined : `PMC${match[1]}`;
}

/** The paper a link names. A supplement, a cited-by list or any other route
 * that is not the article declines in `doiFromURL`. */
export function identifierFromLink(href: string): PaperIdentifier | undefined {
  let url: URL;
  try {
    url = new URL(href);
  } catch {
    return undefined;
  }
  if (url.protocol !== "https:" && url.protocol !== "http:") return undefined;
  const doi = doiFromURL(url.href);
  if (doi !== undefined) return { kind: "doi", value: doi };
  const host = url.hostname.toLowerCase();
  if (host === "arxiv.org" || host.endsWith(".arxiv.org")) {
    const id = ARXIV_PATH_RE.exec(url.pathname)?.[1];
    return id === undefined ? undefined : { kind: "arxiv", value: id };
  }
  if (host === "pubmed.ncbi.nlm.nih.gov") {
    const id = /^\/(\d+)\/?$/.exec(url.pathname)?.[1];
    return id !== undefined && validPMID(id) ? { kind: "pmid", value: id } : undefined;
  }
  const pmcid = pmcidFromURL(url);
  return pmcid === undefined ? undefined : { kind: "pmcid", value: pmcid };
}

/** The article's own PMCID in its metadata. The tag name states the scheme, so
 * the number may stand without its prefix. */
export function identifierFromPMCIDMeta(
  meta: readonly { name: string; content: string }[],
): PaperIdentifier | undefined {
  const content = meta.find((tag) => tag.name.toLowerCase() === "citation_pmcid")?.content.trim();
  const digits = content === undefined ? undefined : /^(?:PMC)?([1-9]\d{0,9})$/i.exec(content)?.[1];
  return digits === undefined ? undefined : { kind: "pmcid", value: `PMC${digits}` };
}

/** The one paper a text selection names. URLs in the text are read as URLs, so
 * a supplement address is refused rather than scanned for the DOI inside it.
 * One identifier of each kind reads as one citation (a DOI wins, then an arXiv
 * ID, a PMID and a PMCID); two of the same kind are two papers, and this gesture takes one. */
export function identifierFromSelection(text: string): SelectionIdentifier {
  if (text.length > MAX_SELECTION_CHARS) return { ok: false, reason: "none" };
  const found = new Map<string, PaperIdentifier>();
  const add = (identifier: PaperIdentifier | undefined): void => {
    if (identifier === undefined) return;
    const key = `${identifier.kind}:${identifier.value.toLowerCase()}`;
    if (!found.has(key)) found.set(key, identifier);
  };

  let rest = text.replace(URL_IN_TEXT_RE, (match) => {
    const url = trimSentenceEnd(match);
    add(identifierFromLink(/^https?:\/\//i.test(url) ? url : `https://${url}`));
    return " ";
  });
  try {
    rest = decodeURIComponent(rest);
  } catch {
    // Keep the raw text when it contains a malformed escape.
  }
  for (const match of rest.matchAll(new RegExp(DOI_PATTERN.source, "g"))) {
    // The shared pattern stops at `< = & ? #` and quotes, which a DOI may hold:
    // when the word goes on, the match is a valid-looking DOI that names
    // something else. A trailing hyphen or slash is a line break inside the
    // DOI, and an ellipsis marks one that was cut for display.
    const word = /^\S*/.exec(rest.slice(match.index))![0];
    const candidate = trimSentenceEnd(match[0]);
    if (trimSentenceEnd(word) !== candidate || /[-/…]$/.test(candidate) || /\.\.\.|…/.test(word)) continue;
    // The resolver form applies the same strict gate a DOI link gets.
    const doi = doiFromURL(`https://doi.org/${encodeURIComponent(candidate)}`);
    if (doi !== undefined) add({ kind: "doi", value: doi });
  }
  for (const match of rest.matchAll(ARXIV_LABELED_RE)) add({ kind: "arxiv", value: match[1]! });
  for (const match of rest.matchAll(PMID_LABELED_RE)) {
    if (validPMID(match[1]!)) add({ kind: "pmid", value: match[1]! });
  }

  for (const match of rest.matchAll(PMCID_RE)) add({ kind: "pmcid", value: `PMC${match[1]}` });

  let best: PaperIdentifier | undefined;
  for (const kind of ["doi", "arxiv", "pmid", "pmcid"] as const) {
    const ofKind = [...found.values()].filter((identifier) => identifier.kind === kind);
    if (ofKind.length > 1) return { ok: false, reason: "several" };
    best ??= ofKind[0];
  }
  return best === undefined ? { ok: false, reason: "none" } : { ok: true, identifier: best };
}
