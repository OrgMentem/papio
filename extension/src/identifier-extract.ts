// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Reads the one paper a link or a text selection names, or declines. Used by
// the right-click menu (direct-acquire.ts), where nobody reviews the result
// before a job is created: a wrong identifier acquires a wrong paper, so every
// ambiguity here is a refusal.

import { DOI_PATTERN, doiFromURL } from "./deliver";

export type PaperIdentifier = { kind: "doi" | "arxiv" | "pmid"; value: string };

export type SelectionIdentifier =
  | { ok: true; identifier: PaperIdentifier }
  | { ok: false; reason: "none" | "several" };

// The same shapes internal/work/identifiers.go accepts (arxivNewRE, arxivOldRE,
// pmidRE). An explicit version stays: acquisition is version-preserving.
const ARXIV_ID = String.raw`(?:\d{4}\.\d{4,5}|[a-z-]+(?:\.[A-Z]{2})?\/\d{7})(?:v\d+)?`;
const ARXIV_PATH_RE = new RegExp(String.raw`^\/(?:abs|pdf)\/(${ARXIV_ID})(?:\.pdf)?\/?$`);
// Bare digits are never an identifier: only a labelled value counts
// (dev/agents/identifiers.md). The lookaheads refuse a longer run instead of
// cutting it to a valid but different identifier.
const ARXIV_LABELED_RE = new RegExp(String.raw`\b[aA][rR][xX][iI][vV]\s*:\s*(${ARXIV_ID})(?![\w/]|\.\w)`, "g");
const PMID_LABELED_RE = /\bPMID\s*:\s*(\d{1,10})(?![\w/]|\.\w)/gi;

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
  return undefined;
}

/** The one paper a text selection names. URLs in the text are read as URLs, so
 * a supplement address is refused rather than scanned for the DOI inside it.
 * One DOI, one arXiv ID and one PMID together read as one citation (the DOI
 * wins); two of the same kind are two papers, and this gesture takes one. */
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
    // `<` ends the shared pattern but is legal in an old Wiley SICI DOI, and a
    // trailing hyphen or slash is a line break inside the DOI. Both leave a
    // valid-looking prefix that names something else.
    if (rest[match.index + match[0].length] === "<") continue;
    const candidate = trimSentenceEnd(match[0]);
    if (/[-/]$/.test(candidate)) continue;
    // The resolver form applies the same strict gate a DOI link gets.
    const doi = doiFromURL(`https://doi.org/${encodeURIComponent(candidate)}`);
    if (doi !== undefined) add({ kind: "doi", value: doi });
  }
  for (const match of rest.matchAll(ARXIV_LABELED_RE)) add({ kind: "arxiv", value: match[1]! });
  for (const match of rest.matchAll(PMID_LABELED_RE)) {
    if (validPMID(match[1]!)) add({ kind: "pmid", value: match[1]! });
  }

  let best: PaperIdentifier | undefined;
  for (const kind of ["doi", "arxiv", "pmid"] as const) {
    const ofKind = [...found.values()].filter((identifier) => identifier.kind === kind);
    if (ofKind.length > 1) return { ok: false, reason: "several" };
    best ??= ofKind[0];
  }
  return best === undefined ? { ok: false, reason: "none" } : { ok: true, identifier: best };
}
