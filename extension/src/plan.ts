// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
//
// INJECTION CONSTRAINT: planExecution and planGeneric are serialized verbatim
// by chrome.scripting.executeScript({func}). Their bodies must not reference
// imports, module helpers, or closure state. Keep every helper nested below,
// and pass every policy/configuration value as an argument.

import type {
  AdapterSpec,
  ChapterRoute,
  DownloadRule,
  PageVerdict,
  WorkEvidenceContract,
} from "./adapters/types";

export interface ExpectedWork {
  title?: string;
  doi?: string;
  year?: number;
}

export interface ExpectedWorkEvidence {
  /** Normalized request identity retained even when page metadata is absent. */
  requested_doi: string | null;
  requested_title: string | null;
  /** Exact normalized identifier and packaged source that supplied it. */
  doi: { normalized: string; fingerprint: string; selector?: string; attribute?: string | null; pattern?: string | null } | null;
  /** Positive title evidence is retained as a local revalidation binding.
   * `attribute` is null when the identity came from the element's own text. */
  title: { fingerprint: string; selector?: string; attribute?: string | null; pattern?: string | null } | null;
}

export interface PlanTargetWorkBinding {
  kind: "doi" | "opaque";
  selector: string;
  fingerprint: string;
  attribute: string | null;
  normalized: string | null;
  pattern: string | null;
}

export interface PlanRouteIdentityBinding {
  selector: string;
  fingerprint: string;
  attribute: string;
  normalized: string;
  pattern: string | null;
  route_pattern: string;
}

export interface PlanEffectTarget {
  selector: string;
  shadow_selector: string | null;
  fingerprint: string | null;
  /** Exact packaged work binding for this page-side effect. */
  work_binding?: PlanTargetWorkBinding | null;
  /** Independent page metadata bound to the route identifier used by a
   * constructed URL. Present only for adapters that declare routeIdentity. */
  route_binding?: PlanRouteIdentityBinding;
  /** The access-checked anchor also depends on the live route, link data
   * and institutional attribution, none of which the DOM fingerprint binds. */
  article_pdf?: { id: string; file: string; attribution: number };
  /** Static packaged labels used to resolve a terms control inside selector. */
  text_any?: string[];
  control_selector?: string | null;
  control_fingerprint?: string | null;
  /** Follow-up/terms targets must be newly present after the preceding effect. */
  must_appear_after_effect?: boolean;
}

export interface PlanEffectGraph {
  primary_target: PlanEffectTarget | null;
  followup_target: PlanEffectTarget | null;
  terms_target: PlanEffectTarget | null;
  api: { endpoint: string; result_field: string; result_origin: string } | null;
  consequence: "none" | "download" | "navigation" | "modal";
  route: { origin: string; pathname: string } | null;
}

export interface PlanRevalidationLimits {
  target_cardinality: 1;
  max_selector_length: number;
  max_wait_ms: number;
}

export interface PlanPolicy {
  access_mode?: "assisted" | "delegated" | "conservative";
  terms_consent?: "accept" | "decline";
}

export interface PlanTargetReference {
  selector: string;
  shadow_selector: string | null;
  fingerprint: string;
}

export interface Plan {
  adapter_id: string;
  adapter_version: string;
  verdict: PageVerdict;
  /** Static rule label, never page-derived text. */
  decisive_rule: string | null;
  target_ref: PlanTargetReference | null;
  method: DownloadRule["method"] | null;
  /** A direct URL or declared API endpoint derivable before the action. */
  url: string | null;
  required_consequence: "none" | "download";
  access_mode: PlanPolicy["access_mode"];
  terms_consent: PlanPolicy["terms_consent"] | null;
  /** Complete local authority binding for every page-side effect. */
  expected_work: ExpectedWorkEvidence;
  effect_graph: PlanEffectGraph;
  route_origin: string | null;
  revalidation: PlanRevalidationLimits;
}

export interface AssistedPlan {
  assisted: string;
  /** The verdict this same evaluation pass classified, retained for reporting.
   * `assisted` stays the only authority discriminator, so a verdict carried on
   * an assisted result never authorizes an effect. Extension-local: it reaches
   * production only as a chrome.scripting.executeScript result and must never
   * enter an IPC result or a browser protocol frame. */
  verdict: PageVerdict;
}

/** An assisted reason before the verdict is attached. Every nested planner
 * helper returns this shape, because none of them can see the classification;
 * the verdict is attached once, at the plan boundary. Type-only on purpose:
 * types are erased, so this adds no module value the injected planner could
 * reference. */
type AssistedReason = { assisted: string };

export type PlanResult = Plan | AssistedPlan;

export interface GenericCandidate {
  strategy_id: "generic-citation-pdf/1" | "generic-article-pdf-link/1";
  strategy_version: "1";
  url: string;
}

export interface GenericPlan {
  /** E0 observations are static labels; page text and raw URLs stay local. */
  evidence: string[];
  candidates: GenericCandidate[];
}

export function planGeneric(
  doc: Document,
  expected: ExpectedWork,
  policy: PlanPolicy,
): GenericPlan;
export function planGeneric(
  doc: null,
  expected: ExpectedWork,
  policy: PlanPolicy,
): Promise<GenericPlan>;
export function planGeneric(
  doc: Document | null,
  expected: ExpectedWork,
  policy: PlanPolicy,
): GenericPlan | Promise<GenericPlan> {
  const root: Document = doc ?? document;
  const pageHref = root.location?.href ?? "https://fixture.local/";
  const normalizeDOI = (raw: string): string => {
    let normalized = raw.trim().toLowerCase();
    for (let pass = 0; pass < 2; pass += 1) {
      normalized = normalized.replace(/^doi:\s*/i, "");
      normalized = normalized.replace(/^https?:\/\/(?:dx\.)?doi\.org\//i, "");
    }
    return normalized;
  };
  const evidence: string[] = [];
  const isPublicHost = (rawHost: string): boolean => {
    const host = rawHost.toLowerCase().replace(/^\[/, "").replace(/\]$/, "").replace(/\.$/, "");
    if (
      host === "localhost" ||
      host.endsWith(".localhost") ||
      host.endsWith(".local") ||
      host.endsWith(".internal") ||
      host.includes(":")
    ) {
      return false;
    }
    // URL normalizes the common alternate IPv4 spellings before this check.
    if (/^(?:\d{1,3}\.){3}\d{1,3}$/.test(host)) return false;
    return host.length > 0;
  };
  const safeURL = (raw: string): URL | null => {
    try {
      const parsed = new URL(raw.trim(), pageHref);
      if (parsed.protocol !== "https:" || parsed.username !== "" || parsed.password !== "") return null;
      if (!isPublicHost(parsed.hostname)) return null;
      return parsed;
    } catch {
      return null;
    }
  };
  // An http declared URL is never fetched as http: the daemon refuses the
  // scheme. Offer its https form instead, subject to the same userinfo,
  // public-host, same-origin, and self-reference gates as a native https URL.
  const declaredURL = (raw: string): URL | null => {
    const trimmed = raw.trim();
    if (!/^http:\/\//i.test(trimmed)) return safeURL(trimmed);
    try {
      const parsed = new URL(trimmed);
      parsed.protocol = "https:";
      return safeURL(parsed.href);
    } catch {
      return null;
    }
  };
  const page = (() => {
    try {
      const parsed = new URL(pageHref);
      return parsed.protocol === "https:" && parsed.username === "" && parsed.password === "" ? parsed : null;
    } catch {
      return null;
    }
  })();
  if (page === null) return { evidence, candidates: [] };
  // Generic candidates are page-derived and have no packaged provider route
  // contract. Exact origin is therefore the entire authority boundary:
  // sibling subdomains and registrable-domain matches are not authority.
  const sameAllowedOrigin = (candidate: URL): boolean => candidate.origin === page.origin;
  const valuesFor = (selector: string, attribute: string): string[] => {
    let nodes: Element[];
    try {
      nodes = Array.from(root.querySelectorAll(selector));
    } catch {
      return [];
    }
    return nodes
      .map((node) => node.getAttribute(attribute)?.trim() ?? "")
      .filter((value) => value.length > 0);
  };
  const citationDOIs = valuesFor('meta[name="citation_doi"]', "content");
  const citationTitles = valuesFor('meta[name="citation_title"]', "content");
  const citationYears = valuesFor('meta[name="citation_year"]', "content");
  evidence.push(citationTitles.length === 0 ? "e0:citation-title=missing" : "e0:citation-title=present");
  evidence.push(citationYears.length === 0 ? "e0:citation-year=missing" : "e0:citation-year=present");
  const expectedDOI = typeof expected.doi === "string" ? normalizeDOI(expected.doi) : "";
  const jsonRecords: { element: Element; urls: string[] }[] = [];
  const directDOIs = (record: Record<string, unknown>): string[] => {
    const result: string[] = [];
    for (const key of ["identifier", "doi"]) {
      const item = record[key];
      const values = Array.isArray(item) ? item : [item];
      for (const value of values) {
        if (typeof value === "string") result.push(value);
        else if (value !== null && typeof value === "object") {
          const nested = value as Record<string, unknown>;
          for (const nestedKey of ["value", "propertyID", "name"]) {
            if (typeof nested[nestedKey] === "string") result.push(nested[nestedKey] as string);
          }
        }
      }
    }
    return result;
  };
  const recordURLs = (value: unknown, isRoot: boolean): string[] => {
    if (value === null || typeof value !== "object") return [];
    if (Array.isArray(value)) return value.slice(0, 32).flatMap((item) => recordURLs(item, false));
    const record = value as Record<string, unknown>;
    if (!isRoot && directDOIs(record).length > 0) return [];
    const urls: string[] = [];
    for (const [key, item] of Object.entries(record)) {
      if (key === "contentUrl" || key === "associatedMedia") {
        if (typeof item === "string") urls.push(item);
        else urls.push(...recordURLs(item, false));
      } else if (item !== null && typeof item === "object") {
        urls.push(...recordURLs(item, false));
      }
    }
    return urls;
  };
  const visitJSON = (value: unknown, element: Element, depth: number): void => {
    if (depth > 6 || value === null || typeof value !== "object") return;
    if (Array.isArray(value)) {
      for (const item of value.slice(0, 32)) visitJSON(item, element, depth + 1);
      return;
    }
    const record = value as Record<string, unknown>;
    if (directDOIs(record).some((doi) => expectedDOI.length > 0 && normalizeDOI(doi) === expectedDOI)) {
      jsonRecords.push({ element, urls: recordURLs(record, true) });
    }
    for (const item of Object.values(record)) {
      if (item !== null && typeof item === "object") visitJSON(item, element, depth + 1);
    }
  };
  let jsonScripts: Element[] = [];
  try {
    jsonScripts = Array.from(root.querySelectorAll('script[type="application/ld+json"]'));
  } catch {
    jsonScripts = [];
  }
  for (const script of jsonScripts) {
    try {
      visitJSON(JSON.parse(script.textContent ?? ""), script, 0);
    } catch {
      evidence.push("e0:json-ld-invalid");
    }
  }
  const citationPDFURLs = valuesFor('meta[name="citation_pdf_url"]', "content");
  const alternatePDFURLs = valuesFor('link[rel~="alternate"][type="application/pdf"]', "href");
  const jsonURLs = jsonRecords.flatMap((record) => record.urls);
  evidence.push(jsonURLs.length === 0 ? "e0:jsonld-content-url=missing" : "e0:jsonld-content-url=present");
  evidence.push(alternatePDFURLs.length === 0 ? "e0:alternate-pdf=missing" : "e0:alternate-pdf=present");
  const hasCitationDOI = citationDOIs.some((value) => expectedDOI.length > 0 && normalizeDOI(value) === expectedDOI);
  const hasJSONDOI = jsonRecords.length > 0;
  // Some open-access chapter pages omit citation_doi. They name the work in
  // publication_doi and declare that anyone can read the full text. Accept that
  // identity only when every DOI tag agrees, and below only for a declared file
  // or link whose path is the publisher's PDF route for this exact DOI.
  const publicationDOIs = valuesFor('meta[name="publication_doi"]', "content");
  const openPublication =
    !hasJSONDOI && expectedDOI.length > 0 && citationDOIs.length === 0 && publicationDOIs.length > 0 &&
    [...publicationDOIs, ...valuesFor('meta[name="dc.Identifier"][scheme="doi"]', "content")]
      .every((value) => normalizeDOI(value) === expectedDOI) &&
    root.querySelector('meta[name="citation_fulltext_world_readable"]') !== null;
  if (!hasCitationDOI && !hasJSONDOI && !openPublication) {
    evidence.push("e0:citation-doi=missing");
    return { evidence, candidates: [] };
  }
  if (openPublication) {
    evidence.push("e0:citation-doi=missing", "e0:publication-doi=exact");
  } else {
    evidence.push("e0:citation-doi=present");
    // A matching tag does not bind a page-wide PDF to one of several works.
    if (citationDOIs.some((value) => normalizeDOI(value) !== expectedDOI)) {
      evidence.push("e0:citation-doi=mismatch");
      return { evidence, candidates: [] };
    }
    evidence.push("e0:citation-doi=exact");
  }

  // A page can repeat its preview in PDF metadata. The page's DOI identifies
  // the work, not the completeness of every linked file. Exclude exact URLs
  // whose controls explicitly name a different document, from both routes.
  const partialDocumentURLs = new Set<string>();
  for (const anchor of Array.from(root.querySelectorAll("a[href]"))) {
    const words = [anchor.textContent ?? "", ...["title", "aria-label", "id", "class"]
      .map((name) => anchor.getAttribute(name) ?? "")]
      .join(" ").replace(/([a-z])([A-Z])/g, "$1 $2");
    if (!/(?:^|[^a-z])(?:preview|sample|abstract|supplement(?:ary|al)?|full[\s_-]*issue|table[\s_-]*of[\s_-]*contents)(?:[^a-z]|$)/i.test(words)) continue;
    const parsed = declaredURL(anchor.getAttribute("href") ?? "");
    if (parsed !== null && sameAllowedOrigin(parsed)) partialDocumentURLs.add(parsed.href);
  }
  if (partialDocumentURLs.size > 0) evidence.push("e0:partial-pdf-link=excluded");

  const namesRequestedPDF = (pathname: string): boolean => {
    try {
      return decodeURIComponent(pathname).toLowerCase() === `/doi/pdf/${expectedDOI}`;
    } catch {
      return false;
    }
  };
  const declaredCandidates: string[] = [];
  const declaredURLs = [...citationPDFURLs, ...jsonURLs, ...alternatePDFURLs];
  const declaredSeen = new Set<string>();
  for (const raw of declaredURLs) {
    const parsed = declaredURL(raw);
    if (parsed === null || !sameAllowedOrigin(parsed) || parsed.href === page.href || partialDocumentURLs.has(parsed.href)) continue;
    if (openPublication && !namesRequestedPDF(parsed.pathname)) continue;
    if (declaredSeen.has(parsed.href)) continue;
    declaredSeen.add(parsed.href);
    declaredCandidates.push(parsed.href);
  }
  if (declaredCandidates.length === 1) {
    evidence.push("e0:citation-pdf=unique");
  } else if (declaredCandidates.length > 1) {
    evidence.push("e0:citation-pdf=ambiguous");
  } else {
    evidence.push("e0:citation-pdf=missing");
  }
  const candidates: GenericCandidate[] = [];
  if (declaredCandidates.length === 1) {
    candidates.push({
      strategy_id: "generic-citation-pdf/1",
      strategy_version: "1",
      url: declaredCandidates[0]!,
    });
  }

  const routeShape = (pathname: string): boolean => {
    const path = pathname.toLowerCase();
    return path.endsWith(".pdf") || /\/(?:pdf|download|full[-_]?text)(?:\/|$)/.test(path);
  };
  const articleAnchors: Element[] = [];
  const anchorSeen = new Set<Element>();
  try {
    for (const region of Array.from(root.querySelectorAll("article, [role='article'], main"))) {
      for (const anchor of Array.from(region.querySelectorAll("a[href]"))) {
        if (!anchorSeen.has(anchor)) {
          anchorSeen.add(anchor);
          articleAnchors.push(anchor);
        }
      }
    }
  } catch {
    // Invalid selectors are impossible here, but a hostile DOM must stay E0-only.
  }
  const articleURLs: string[] = [];
  const articleSeen = new Set<string>();
  for (const anchor of articleAnchors) {
    const parsed = safeURL(anchor.getAttribute("href") ?? "");
    if (parsed === null || parsed.href === page.href || !routeShape(parsed.pathname) || !sameAllowedOrigin(parsed)) continue;
    if (openPublication && !namesRequestedPDF(parsed.pathname)) continue;
    if (partialDocumentURLs.has(parsed.href)) continue;
    if (declaredSeen.has(parsed.href) || articleSeen.has(parsed.href)) continue;
    articleSeen.add(parsed.href);
    articleURLs.push(parsed.href);
  }
  if (articleURLs.length === 1) {
    evidence.push("e0:article-pdf-link=unique");
    candidates.push({
      strategy_id: "generic-article-pdf-link/1",
      strategy_version: "1",
      url: articleURLs[0]!,
    });
  } else if (articleURLs.length > 1) {
    evidence.push("e0:article-pdf-link=ambiguous");
  } else {
    evidence.push("e0:article-pdf-link=missing");
  }
  if (policy.access_mode !== "delegated") return { evidence, candidates: [] };
  return { evidence, candidates };
}

export function planExecution(
  doc: Document,
  spec: AdapterSpec,
  expected: ExpectedWork,
  policy: PlanPolicy,
): PlanResult;
export function planExecution(
  doc: null,
  spec: AdapterSpec,
  expected: ExpectedWork,
  policy: PlanPolicy,
): Promise<PlanResult>;
export function planExecution(
  doc: Document | null,
  spec: AdapterSpec,
  expected: ExpectedWork,
  policy: PlanPolicy,
): PlanResult | Promise<PlanResult> {
  // Do not move helpers outside this function. Chrome serializes only this
  // function, not the module imports or any lexical closure around it.
  const root: Document = doc ?? document;
  const boundedMs = doc === null ? Math.max(0, Math.min(spec.settleTimeoutMs ?? 0, 15000)) : 0;
  const pageHref = root.location?.href ?? "https://fixture.local/";

  // Use the same bounded text evidence for classification and render readiness.
  // A status heading must not borrow a matching phrase from the article body.
  const ruleText = (selector: string | undefined): string => {
    if (selector === undefined) return (root.body?.innerText ?? "").toLowerCase();
    try {
      const matches = root.querySelectorAll(selector);
      if (matches.length !== 1) return "";
      return ((matches[0] as HTMLElement).innerText ?? "").toLowerCase();
    } catch {
      return "";
    }
  };
  // A selector the DOM rejects matches nothing. The readiness loop below reads
  // the same rule selectors under the same rule, and the two must agree: a
  // SyntaxError here escapes the deferred finish timer and leaves the plan
  // promise pending forever.
  const selectorPresent = (selector: string): boolean => {
    try {
      return root.querySelector(selector) !== null;
    } catch {
      return false;
    }
  };

  // A chapter shares the article effect and settle budget. Keep the matched
  // route for the final comparison with the actual anchor, not PDF metadata.
  type Classification = { verdict: PageVerdict; decisiveRule: string | null; chapter?: ChapterRoute };
  const chapterKey = (pattern: string, path: string): string | undefined => {
    try {
      return new RegExp(pattern, "i").exec(decodeURIComponent(path))?.[1]?.toLowerCase();
    } catch {
      return undefined;
    }
  };
  const pagePath = root.location?.pathname ?? "";
  const articlePDF = spec.download?.articlePDF;
  // Read the path once for both readiness and classification.
  const chapterRule = spec.classify.find(rule => rule.kind === "chapter" &&
    rule.route.bookPaths.some(prefix => pagePath.startsWith(prefix)));
  const chapterID = chapterRule?.kind === "chapter" ? chapterKey(chapterRule.route.pagePattern, pagePath) : undefined;
  const matchesPage = (rule: AdapterSpec["classify"][number]): boolean => {
    if (rule.pathIncludes && !pagePath.includes(rule.pathIncludes)) return false;
    if (rule.kind === "chapter") return rule === chapterRule && !!chapterID;
    return rule.kind !== "article" || !chapterRule;
  };
  // Readiness and classification must choose the same first rule. A missing
  // article control cannot let a later wall shorten the article settle budget.
  const firstMatch = (allowDeferred: boolean) => spec.classify.find((rule) => {
    if (rule.deferUntilDeadline && !allowDeferred) return false;
    if (!matchesPage(rule)) return false;
    if (!rule.all?.length && !rule.any?.length && !rule.textAny?.length) return false;
    if (rule.all?.length && !rule.all.every(selectorPresent)) return false;
    if (rule.any?.length && !rule.any.some(selectorPresent)) return false;
    if (rule.kind === "article" && articlePDF && selectorPresent(articlePDF.deniedSelector)) return false;
    if (!rule.textAny?.length) return true;
    const bodyText = ruleText(rule.textSelector);
    return rule.textAny.some((needle) => bodyText.includes(needle.toLowerCase()));
  });
  const classify = (allowDeferred: boolean): Classification => {
    const evidence: string[] = [];
    const adapter_id = spec.id;
    const adapter_version = spec.version;

    const rule = firstMatch(allowDeferred);
    if (rule) {
      const decisiveRule = "rule:" + rule.kind + " matched";
      evidence.push(decisiveRule);
      const kind = rule.kind === "chapter" ? "article" : rule.kind;
      if (kind === "article") {
        const expectedTitle = expected.title;
        if (expectedTitle !== undefined && expectedTitle.length > 0) {
          const parts: string[] = [];
          const titleMeta = root.querySelector('meta[name="citation_title"]');
          const metaContent = titleMeta ? titleMeta.getAttribute("content") : null;
          // Without a declared title, a hidden site banner can be the first
          // heading. Skip only that banner: read one heading, because a later
          // one can name a related work.
          const headings = Array.from(root.querySelectorAll("h1"));
          const h1 = (metaContent
            ? undefined
            : headings.find((heading) => heading.closest(".visually-hidden, .sr-only, [hidden]") === null)) ??
            headings[0];
          if (h1 && h1.textContent) parts.push(h1.textContent);
          if (metaContent) parts.push(metaContent);
          if (root.title) parts.push(root.title);
          const haystack = normalizeTitle(parts.join(" "));
          const tokens = normalizeTitle(expectedTitle)
            .split(" ")
            .filter((token) => token.length > 3);
          let present = 0;
          for (const token of tokens) if (haystack.indexOf(token) !== -1) present++;
          const ratio = tokens.length === 0 ? 1 : present / tokens.length;
          if (ratio < 0.6 && haystack !== "") {
            evidence.push("title-token-check failed");
            return {
              verdict: { kind: "wrong_work", adapter_id, adapter_version, evidence },
              decisiveRule,
            };
          }
          evidence.push("title-token-check passed");
        }
      }
      return {
        verdict: { kind, adapter_id, adapter_version, evidence },
        decisiveRule,
        ...(rule.kind === "chapter" ? { chapter: rule.route } : {}),
      };
    }

    evidence.push("no rule matched");
    return {
      verdict: { kind: "unknown", adapter_id, adapter_version, evidence },
      decisiveRule: null,
    };
  };

  const normalizeDOI = (raw: string): string => {
    let normalized = raw.trim().toLowerCase();
    for (let pass = 0; pass < 2; pass += 1) {
      normalized = normalized.replace(/^doi:\s*/i, "");
      normalized = normalized.replace(/^https?:\/\/(?:dx\.)?doi\.org\//i, "");
    }
    return normalized;
  };
  // Reference managers and registries keep inline tags in a title
  // ("<i>Escherichia coli</i>"). They are typography too: left in, the tag
  // names fuse with the words and every correct page reads as another work.
  const normalizeTitle = (raw: string): string =>
    raw.toLowerCase().normalize("NFD")
      .replace(/<\/?(?:(?:jats|mml):[a-z-]+|i|b|u|em|strong|sub|sup|sc|scp|span|italic|bold|math|mi|mn|mo|mrow|msub|msup)(?:\s[^<>]*)?\/?>/g, "")
      .replace(/\p{M}/gu, "")
      .replace(/[\p{Pd}\u2212]+/gu, " ")
      .replace(/[^\p{L}\p{N}\s]/gu, "")
      .trim().replace(/\s+/g, " ");
  const workEvidenceFor = (
    contract: WorkEvidenceContract | undefined,
    requestedDOI: string | null,
    requestedTitle: string | null,
  ): {
    evidence: { normalized: string; fingerprint: string; selector: string; attribute: string | null; pattern: string | null } | null;
    title: { fingerprint: string; selector: string; attribute: string | null; pattern: string | null } | null;
  } | AssistedReason | { wrong_work: true } => {
    if (requestedDOI === null && requestedTitle === null) return { evidence: null, title: null };
    if (
      contract === undefined ||
      contract.selector.length === 0 ||
      contract.selector.length > 512 ||
      contract.attribute?.length === 0
    ) return { assisted: "declared work evidence is missing" };
    if (contract.kind !== "doi" && contract.kind !== "title") return { assisted: "declared work evidence kind is invalid" };
    if (
      (contract.kind === "doi" && requestedDOI === null) ||
      (contract.kind === "title" && requestedTitle === null)
    ) return { assisted: "declared work evidence does not bind the requested identity" };
    let matches: Element[];
    try {
      matches = Array.from(root.querySelectorAll(contract.selector));
    } catch {
      return { assisted: "declared work evidence selector is invalid" };
    }
    if (matches.length !== 1 || matches[0] === undefined) {
      return { assisted: matches.length === 0 ? "declared work evidence is missing" : "declared work evidence is ambiguous" };
    }
    const element = matches[0];
    // No declared attribute means the identity is the element's own text.
    const raw = (contract.attribute === undefined
      ? element.textContent
      : element.getAttribute(contract.attribute)
    )?.replace(/\s+/g, " ").trim() ?? "";
    if (raw === "") return { assisted: "declared work evidence is empty" };
    let extracted = raw;
    if (contract.pattern !== undefined) {
      if (contract.pattern.length === 0 || contract.pattern.length > 512) return { assisted: "declared work evidence pattern is invalid" };
      let match: RegExpMatchArray | null;
      try {
        match = raw.match(new RegExp(contract.pattern));
      } catch {
        return { assisted: "declared work evidence pattern is invalid" };
      }
      if (!match || typeof match[1] !== "string") return { assisted: "declared work evidence does not match" };
      extracted = match[1];
    }
    if (contract.kind === "doi") {
      const normalized = normalizeDOI(extracted);
      // Unusable metadata can be a selector failure; only a well-formed
      // different identifier proves that this is another work.
      if (!/^10\.[0-9]{4,9}\/\S{1,200}$/.test(normalized)) return { assisted: "declared work DOI evidence is invalid" };
      if (normalized !== requestedDOI) return { wrong_work: true };
      const source = { selector: contract.selector, attribute: contract.attribute ?? null, pattern: contract.pattern ?? null };
      return { evidence: { normalized, fingerprint: fingerprint(element), ...source }, title: null };
    }
    const normalizedTitle = normalizeTitle(extracted);
    if (normalizedTitle === "") return { assisted: "declared work title evidence is empty" };
    if (normalizedTitle !== requestedTitle) return { wrong_work: true };
    const source = { selector: contract.selector, attribute: contract.attribute ?? null, pattern: contract.pattern ?? null };
    return { evidence: null, title: { fingerprint: fingerprint(element), ...source } };
  };

  const fingerprint = (element: Element): string => {
    const names = ["id", "class", "href", "name", "content", "type", "role", "aria-label", "data-doi", "data-qa"];
    const values: string[] = [element.tagName.toLowerCase()];
    for (const name of names) values.push(name + "=" + (element.getAttribute(name) ?? ""));
    let cursor: Element | null = element;
    while (cursor !== null && cursor.parentElement !== null) {
      let index = 0;
      for (const sibling of Array.from(cursor.parentElement.children)) {
        if (sibling === cursor) break;
        index += 1;
      }
      values.push(`p${index}`);
      cursor = cursor.parentElement;
    }
    return values.join("|");
  };
  const targetFor = (rule: DownloadRule): PlanTargetReference | AssistedReason => {
    if (rule.selector.length === 0 || rule.selector.length > 512) {
      return { assisted: "declared action selector exceeds the revalidation limit" };
    }
    let matches: Element[];
    try {
      matches = Array.from(root.querySelectorAll(rule.selector));
    } catch {
      return { assisted: "declared action selector is invalid" };
    }
    if (matches.length !== 1) {
      return {
        assisted:
          matches.length === 0
            ? "declared action target is missing"
            : "declared action target is not unique",
      };
    }
    const element = matches[0];
    if (element === undefined) return { assisted: "declared action target is missing" };

    if (rule.method === "href" && element.tagName.toUpperCase() !== "A") {
      return { assisted: "href action target is not an anchor" };
    }
    if (rule.method === "post") {
      const form = element as HTMLFormElement;
      if (
        element.tagName.toUpperCase() !== "FORM" ||
        element.getAttribute("method")?.toLowerCase() !== "post" ||
        form.elements?.length !== 0 ||
        (element.getAttribute("enctype") ?? "application/x-www-form-urlencoded").toLowerCase() !== "application/x-www-form-urlencoded"
      ) return { assisted: "PDF POST requires an empty URL-encoded POST form" };
    }
    if (rule.method === "meta") {
      const declaredName = rule.metaName ?? "citation_pdf_url";
      const metaCtor = (root.defaultView as { HTMLMetaElement?: typeof HTMLMetaElement } | null)?.HTMLMetaElement;
      if (
        element.tagName.toUpperCase() !== "META" ||
        (metaCtor !== undefined && !(element instanceof metaCtor)) ||
        element.getAttribute("name") !== declaredName ||
        element.getAttribute("content")?.trim() === ""
      ) {
        return { assisted: "declared meta action target is not the exact HTML meta element" };
      }
    }
    let shadowFingerprint = "";
    if (rule.method === "click" && rule.shadowSelector !== undefined) {
      const shadow = (element as HTMLElement & { shadowRoot?: ShadowRoot | null }).shadowRoot;
      if (shadow === null || shadow === undefined) return { assisted: "declared shadow action target is missing" };
      let shadowMatches: Element[];
      try {
        shadowMatches = Array.from(shadow.querySelectorAll(rule.shadowSelector));
      } catch {
        return { assisted: "declared shadow action selector is invalid" };
      }
      if (shadowMatches.length !== 1) {
        return {
          assisted:
            shadowMatches.length === 0
              ? "declared shadow action target is missing"
              : "declared shadow action target is not unique",
        };
      }
      const shadowTarget = shadowMatches[0];
      if (shadowTarget === undefined) return { assisted: "declared shadow action target is missing" };
      shadowFingerprint = ">>" + fingerprint(shadowTarget);
    }
    return {
      selector: rule.selector,
      shadow_selector: rule.shadowSelector ?? null,
      fingerprint: fingerprint(element) + shadowFingerprint,
    };
  };
  const resolveURL = (rule: DownloadRule, target: Element): string | null => {
    if (rule.method === "post") {
      const raw = target.getAttribute("action")?.trim() ?? "";
      if (raw === "") return null;
      try {
        const url = new URL(raw, pageHref);
        return url.protocol === "https:" && url.origin === new URL(pageHref).origin &&
          url.username === "" && url.password === "" && /\.pdf$/i.test(url.pathname)
          ? url.href : null;
      } catch { return null; }
    }
    const raw = rule.method === "meta" ? target.getAttribute("content") : target.getAttribute("href");
    if (rule.method === "href" || rule.method === "meta") {
      const trimmed = raw?.trim() ?? "";
      if (trimmed.length === 0) return null;
      try {
        const u = new URL(trimmed, pageHref);
        if (u.protocol !== "https:" || u.username !== "" || u.password !== "") return null;
        const page = new URL(pageHref);
        const allowed = u.origin === page.origin ||
          (Array.isArray(rule.allowedDestinations) && rule.allowedDestinations.some((destination) => {
            if (destination.origin !== u.origin || destination.pathPrefix.length === 0) return false;
            // A path prefix is a directory boundary: `/pdf` admits `/pdf` and
            // `/pdf/x`, never the sibling `/pdf-preview/x`.
            const prefix = destination.pathPrefix;
            return u.pathname === prefix || u.pathname.startsWith(prefix.endsWith("/") ? prefix : prefix + "/");
          }));
        if (!allowed) return null;
        const isSelf = u.origin === page.origin && u.pathname === page.pathname && u.search === page.search;
        return isSelf ? null : u.href;
      } catch {
        return null;
      }
    }
    if (rule.method !== "url" && rule.method !== "api") return null;
    if (!rule.urlTemplate) return null;
    let built = rule.urlTemplate;
    if (rule.idPattern) {
      let match: RegExpMatchArray | null;
      try {
        match = pageHref.match(new RegExp(rule.idPattern));
      } catch {
        return null;
      }
      if (!match) return null;
      built = built.replace(/\{(\d+|id)\}/g, (_whole: string, key: string) => match[key === "id" ? 1 : Number(key)] ?? "");
    }
    try {
      const u = new URL(built, pageHref);
      return u.protocol === "https:" ? u.href : null;
    } catch {
      return null;
    }
  };
  // Every assisted return below is a bare reason. buildPlan attaches the
  // verdict once, at the single boundary where a result leaves this planner.
  const composePlan = (
    classified: Classification,
  ): Plan | AssistedReason => {
    // A passive unknown would run generic PDF extraction next. Book pages
    // publish previews and full volumes in those same metadata fields.
    if (chapterRule && classified.verdict.kind === "unknown") {
      return { assisted: "no chapter PDF control on this book route" };
    }
    // Never turn an incomplete or denied access check into a generic
    // metadata download. The citation can survive a publisher refusal.
    if (articlePDF && classified.verdict.kind === "unknown" &&
        (selectorPresent("meta[name='citation_pdf_url']") || selectorPresent(articlePDF.selector) ||
          selectorPresent(articlePDF.accessSelector) || selectorPresent(articlePDF.deniedSelector))) {
      return { assisted: "no confirmed access to the article PDF" };
    }
    const page = (() => {
      try {
        return new URL(pageHref);
      } catch {
        return null;
      }
    })();
    const requestedDOI =
      expected.doi === undefined || normalizeDOI(expected.doi) === "" ? null : normalizeDOI(expected.doi);
    const normalizedTitle = expected.title === undefined ? null : normalizeTitle(expected.title);
    if (expected.title !== undefined && normalizedTitle === "") {
      return { assisted: "requested work title is empty after normalization" };
    }
    const requestedTitle = normalizedTitle;
    if (classified.chapter && requestedDOI === null && requestedTitle === null) {
      return { assisted: "a chapter requires a requested identity" };
    }
    const expectedWork: ExpectedWorkEvidence = {
      requested_doi: requestedDOI,
      requested_title: requestedTitle,
      doi: null,
      title: null,
    };
    if (classified.verdict.kind === "terms" && requestedDOI === null && requestedTitle === null) {
      return { assisted: "terms effect has no requested work binding" };
    }
    const base: Plan = {
      adapter_id: spec.id,
      adapter_version: spec.version,
      verdict: classified.verdict,
      decisive_rule: classified.decisiveRule,
      target_ref: null,
      method: null,
      url: null,
      required_consequence: "none",
      access_mode: policy.access_mode,
      terms_consent: policy.terms_consent ?? null,
      expected_work: expectedWork,
      effect_graph: {
        primary_target: null,
        followup_target: null,
        terms_target: null,
        api: null,
        consequence: "none",
        route: page === null ? null : { origin: page.origin, pathname: page.pathname },
      },
      route_origin: page?.origin ?? null,
      revalidation: {
        target_cardinality: 1,
        max_selector_length: 512,
        max_wait_ms: boundedMs,
      },
    };
    if (
      (classified.verdict.kind === "article" ||
        classified.verdict.kind === "terms" ||
        (classified.verdict.kind === "no_entitlement" &&
          ((spec.workEvidence?.kind === "doi" && requestedDOI !== null) ||
            (spec.workEvidence?.kind === "title" &&
              requestedTitle !== null)))) &&
      (requestedDOI !== null || requestedTitle !== null)
    ) {
      // Oxford also has title-only captures. When the page names a DOI,
      // a shared title must never override a different chapter identifier.
      const contract = classified.chapter && requestedDOI && selectorPresent("meta[name='citation_doi']")
        ? { kind: "doi" as const, selector: "meta[name='citation_doi']", attribute: "content" }
        : spec.workEvidence;
      const evidence = workEvidenceFor(contract, requestedDOI, requestedTitle);
      if ("assisted" in evidence) return evidence;
      if ("wrong_work" in evidence) {
        // A different page identity is a passive terminal observation, not
        // broken selector coverage. The base has no target or effect.
        return {
          ...base,
          verdict: {
            ...classified.verdict,
            kind: "wrong_work",
            evidence: [...classified.verdict.evidence, "declared-work-check failed"],
          },
        };
      }
      expectedWork.doi = evidence.evidence;
      expectedWork.title = evidence.title;
    }

    const termsTarget = (requirePresent: boolean): PlanEffectTarget | null => {
      const terms = spec.termsAccept;
      if (terms === undefined || terms.modalSelector.length === 0 || terms.modalSelector.length > 512) return null;
      let modals: Element[];
      try {
        modals = Array.from(root.querySelectorAll(terms.modalSelector));
      } catch {
        return null;
      }
      if (modals.length === 0 && !requirePresent) {
        const controlSelector = terms.control ?? null;
        if ((controlSelector !== null && (controlSelector.length === 0 || controlSelector.length > 512)) ||
            (controlSelector === null && terms.textAny.length === 0)) return null;
        return {
          selector: terms.modalSelector,
          shadow_selector: null,
          fingerprint: null,
          work_binding: null,
          ...(controlSelector === null ? { text_any: [...terms.textAny] } : {}),
          control_selector: controlSelector,
          control_fingerprint: null,
          must_appear_after_effect: true,
        };
      }
      if (modals.length !== 1 || modals[0] === undefined) return null;
      const modal = modals[0];
      const actionable = (element: Element): boolean => {
        const tag = element.tagName.toLowerCase();
        return (
          tag === "button" ||
          tag === "a" ||
          (tag === "input" && element.getAttribute("type")?.toLowerCase() === "submit") ||
          element.getAttribute("role") === "button" ||
          tag.endsWith("-button")
        );
      };
      const label = (element: Element): string => {
        const tag = element.tagName.toLowerCase();
        const submit = tag === "input" && element.getAttribute("type")?.toLowerCase() === "submit";
        const value = submit ? element.getAttribute("value") ?? "" : "";
        const formContext =
          submit && value.trim() === ""
            ? ((element.closest("form") as HTMLElement | null)?.innerText ?? "")
            : "";
        return `${(element as HTMLElement).innerText ?? ""} ${element.getAttribute("aria-label") ?? ""} ${value} ${formContext}`
          .toLowerCase();
      };
      const controls: Element[] = [];
      const seen = new Set<Element>();
      const walk = (owner: ParentNode): void => {
        for (const element of Array.from(owner.querySelectorAll("*"))) {
          if (seen.has(element)) continue;
          seen.add(element);
          if (actionable(element)) controls.push(element);
          const shadow = (element as HTMLElement & { shadowRoot?: ShadowRoot | null }).shadowRoot;
          if (shadow !== null && shadow !== undefined) walk(shadow);
        }
      };
      const controlSelector = terms.control ?? null;
      if (controlSelector !== null) {
        if (controlSelector.length === 0 || controlSelector.length > 512) return null;
        let selected: Element[];
        try {
          selected = modal.matches(controlSelector)
            ? [modal]
            : Array.from(modal.querySelectorAll(controlSelector));
        } catch {
          return null;
        }
        if (selected.length !== 1 || selected[0] === undefined || !actionable(selected[0])) return null;
        controls.push(selected[0]);
      } else {
        walk(modal);
        const needles = terms.textAny.map((needle) => needle.toLowerCase());
        const matching = controls.filter((control) => needles.some((needle) => needle.length > 0 && label(control).includes(needle)));
        if (matching.length !== 1 || matching[0] === undefined) return null;
        controls.length = 0;
        controls.push(matching[0]);
      }
      const control = controls[0];
      if (control === undefined) return null;
      return {
        selector: terms.modalSelector,
        shadow_selector: null,
        fingerprint: fingerprint(modal),
        work_binding: null,
        ...(terms.control === undefined ? { text_any: [...terms.textAny] } : {}),
        control_selector: controlSelector,
        control_fingerprint: fingerprint(control),
      };
    };
    const workBindingFor = (
      rule: DownloadRule,
      element: Element,
      contract = rule.workTarget,
    ): PlanTargetWorkBinding | AssistedReason => {
      if (contract === undefined) {
        if (requestedDOI !== null || requestedTitle !== null) {
          return { assisted: "declared article effect has no requested-work target contract" };
        }
        return {
          kind: "opaque",
          selector: rule.selector,
          fingerprint: fingerprint(element),
          attribute: null,
          normalized: null,
          pattern: null,
        };
      }
      const bindingSelector = contract.selector?.trim() || rule.selector;
      if (bindingSelector.length === 0 || bindingSelector.length > 512) {
        return { assisted: "declared target identity selector exceeds the revalidation limit" };
      }
      let bindingElement: Element | null = element;
      if (bindingSelector !== rule.selector) {
        let matches: Element[];
        try {
          matches = Array.from(root.querySelectorAll(bindingSelector));
        } catch {
          return { assisted: "declared target identity selector is invalid" };
        }
        if (matches.length !== 1 || matches[0] === undefined) {
          return { assisted: "declared target identity evidence is missing or ambiguous" };
        }
        bindingElement = matches[0];
      }
      if (contract.kind !== "doi" && contract.kind !== "opaque") {
        return { assisted: "declared article effect has an invalid target contract" };
      }
      if (contract.kind === "opaque") {
        if (contract.attribute !== undefined || contract.pattern !== undefined) {
          return { assisted: "opaque target contract cannot carry DOI extraction fields" };
        }
        return {
          kind: "opaque",
          selector: bindingSelector,
          fingerprint: fingerprint(bindingElement),
          attribute: null,
          normalized: null,
          pattern: null,
        };
      }
      const attribute = contract.attribute?.trim() ?? "";
      if (attribute.length === 0 || requestedDOI === null) {
        return { assisted: "DOI target contract lacks a requested DOI or attribute" };
      }
      const raw = bindingElement.getAttribute(attribute)?.trim() ?? "";
      if (raw.length === 0) return { assisted: "declared target DOI evidence is missing" };
      let normalized = "";
      if (contract.pattern !== undefined) {
        if (contract.pattern.length === 0 || contract.pattern.length > 512) {
          return { assisted: "declared target DOI pattern exceeds the revalidation limit" };
        }
        let match: RegExpMatchArray | null;
        try {
          match = raw.match(new RegExp(contract.pattern));
        } catch {
          return { assisted: "declared target DOI pattern is invalid" };
        }
        if (!match || typeof match[1] !== "string") {
          return { assisted: "declared target DOI evidence does not match" };
        }
        normalized = normalizeDOI(match[1]);
      } else {
        normalized = normalizeDOI(raw);
      }
      if (normalized === "" || normalized !== requestedDOI) {
        return { assisted: "declared action target does not match the requested work" };
      }
      return {
        kind: "doi",
        selector: bindingSelector,
        fingerprint: fingerprint(bindingElement),
        attribute,
        normalized,
        pattern: contract.pattern ?? null,
      };
    };
    const routeBindingFor = (
      rule: DownloadRule,
    ): PlanRouteIdentityBinding | null | AssistedReason => {
      const contract = rule.routeIdentity;
      if (contract === undefined) return null;
      if (
        (rule.method !== "url" && rule.method !== "api") ||
        typeof rule.idPattern !== "string" ||
        rule.idPattern.length === 0 ||
        rule.idPattern.length > 512
      ) {
        return { assisted: "declared route identity lacks a bounded URL pattern" };
      }
      const selector = contract.selector.trim();
      const attribute = contract.attribute.trim();
      if (
        selector.length === 0 ||
        selector.length > 512 ||
        attribute.length === 0
      ) {
        return { assisted: "declared route identity source is invalid" };
      }
      let matches: Element[];
      try {
        matches = Array.from(root.querySelectorAll(selector));
      } catch {
        return { assisted: "declared route identity selector is invalid" };
      }
      if (matches.length !== 1 || matches[0] === undefined) {
        return {
          assisted:
            matches.length === 0
              ? "declared route identity evidence is missing"
              : "declared route identity evidence is ambiguous",
        };
      }
      const source = matches[0];
      const raw = source.getAttribute(attribute)?.trim() ?? "";
      if (raw === "")
        return { assisted: "declared route identity evidence is empty" };
      let extracted = raw;
      if (contract.pattern !== undefined) {
        if (contract.pattern.length === 0 || contract.pattern.length > 512) {
          return { assisted: "declared route identity pattern is invalid" };
        }
        let metadataMatch: RegExpMatchArray | null;
        try {
          metadataMatch = raw.match(new RegExp(contract.pattern));
        } catch {
          return { assisted: "declared route identity pattern is invalid" };
        }
        if (
          metadataMatch === null ||
          typeof metadataMatch[1] !== "string"
        ) {
          return {
            assisted: "declared route identity evidence does not match",
          };
        }
        extracted = metadataMatch[1];
      }
      let routeMatch: RegExpMatchArray | null;
      try {
        routeMatch = pageHref.match(new RegExp(rule.idPattern));
      } catch {
        return { assisted: "declared route identity URL pattern is invalid" };
      }
      if (
        routeMatch === null ||
        typeof routeMatch[1] !== "string" ||
        routeMatch[1] === "" ||
        extracted !== routeMatch[1]
      ) {
        return {
          assisted: "declared route identity does not match page metadata",
        };
      }
      return {
        selector,
        fingerprint: fingerprint(source),
        attribute,
        normalized: extracted,
        pattern: contract.pattern ?? null,
        route_pattern: rule.idPattern,
      };
    };
    const download = spec.download;
    if (classified.verdict.kind !== "article" || download === undefined || download.requireKind !== "article") {
      if (classified.verdict.kind === "terms" && base.effect_graph !== undefined) {
        const terms = termsTarget(true);
        if (terms === null) return { assisted: "declared terms accept target is missing, ambiguous, or unreadable" };
        base.effect_graph.terms_target = terms;
        base.effect_graph.consequence = "download";
      }
      return base;
    }
    const target = targetFor(download);
    if ("assisted" in target) return target;
    const element = (() => {
      try {
        return root.querySelector(download.selector);
      } catch {
        return null;
      }
    })();
    if (element === null) return { assisted: "declared action target disappeared" };
    let workTarget = download.workTarget;
    let articleBinding: PlanEffectTarget["article_pdf"];
    if (articlePDF && element.matches(articlePDF.selector)) {
      if (!expectedWork.doi) return { assisted: "the article PDF requires a requested DOI" };
      const access = root.querySelectorAll(articlePDF.accessSelector);
      const banner = access.length === 1 ? access[0] : undefined;
      const label = banner?.textContent?.trim().replace(/\s+/g, " ");
      const inactive = articlePDF.inactiveSelector;
      if (!banner || !label || banner.closest(inactive) || element.closest(inactive) ||
          element.getAttribute("data-ajax-url") !== articlePDF.checkURL) {
        return { assisted: "the article PDF control or access banner is unavailable" };
      }
      const selector = "meta[name='citation_pdf_url']";
      // workBindingFor checks the citation's cardinality before binding it.
      const citation = root.querySelector(selector)?.getAttribute("content")?.trim();
      const href = element.getAttribute("href")?.trim();
      const checked = element.getAttribute("data-article-url")?.trim();
      if (!citation || !href || !checked) {
        return { assisted: "the article PDF destination is missing" };
      }
      const article = new RegExp(articlePDF.pagePattern).exec(pagePath);
      const id = element.getAttribute("data-article-id");
      if (!page || page.protocol !== "https:" || page.username || page.password || !spec.hosts.includes(page.host) ||
          !article || !id || id !== article[2]) {
        return { assisted: "the PDF control does not identify this article" };
      }
      try {
        const file = new URL(href, root.baseURI);
        const route = new RegExp(articlePDF.pdfPattern).exec(file.pathname);
        if (file.origin !== page.origin || file.username || file.password ||
            !route || route[1] !== article[1] || route[2] !== article[2] ||
            new URL(checked, root.baseURI).href !== file.href || new URL(citation, root.baseURI).href !== file.href) {
          return { assisted: "the article and PDF destinations disagree" };
        }
        // Detect a banner replacement without putting the institution name
        // in the serialized plan. Match this in the page effect.
        let attribution = 0x811c9dc5;
        for (let i = 0; i < label.length; i++) attribution = Math.imul(attribution ^ label.charCodeAt(i), 0x01000193);
        articleBinding = { id, file: file.href, attribution };
      } catch {
        return { assisted: "the article PDF destination is invalid" };
      }
      // The primary fingerprint already binds the clicked href. Bind the
      // independent citation too, so a replacement before the click refuses.
      workTarget = { kind: "opaque", selector };
    }
    const workBinding = workBindingFor(download, element, workTarget);
    if ("assisted" in workBinding) return workBinding;
    const routeBinding = routeBindingFor(download);
    if (routeBinding !== null && "assisted" in routeBinding)
      return routeBinding;
    const url = resolveURL(download, element) ?? null;
    if (download.method !== "click" && url === null) {
      return { assisted: "declared action URL is not a distinct HTTPS URL" };
    }
    if (classified.chapter) {
      const route = classified.chapter;
      const file = url === null ? null : new URL(url);
      if (!chapterID || !file || file.origin !== page?.origin || download.method !== "href" ||
          chapterKey(route.pdfPattern, file.pathname) !== chapterID ||
          (route.key === "doi" && chapterID !== requestedDOI)) {
        return { assisted: "the PDF route does not name the requested chapter" };
      }
      const label = [element.textContent, element.getAttribute("aria-label"), element.getAttribute("title")].join(" ");
      if (element.closest("[disabled], [aria-disabled='true'], [hidden], [inert]") ||
          /\b(?:preview|sample|abstract|loan|rent|borrow|purchase|buy|supplement(?:al|ary)?|(?:full|whole|entire|download)\s+book)\b/i.test(label) ||
          /(?:^|[?&=])(?:preview|sample|abstract|loan|rent|borrow|fullbook)(?:=|&|$)/i.test(file.search)) {
        return { assisted: "the control does not offer a complete chapter" };
      }
    }
    const followupMatches =
      download.followupSelector === undefined
        ? []
        : (() => {
            try {
              return Array.from(root.querySelectorAll(download.followupSelector));
            } catch {
              return [];
            }
          })();
    if (followupMatches.length > 0) {
      return { assisted: "declared follow-up target already exists before the primary effect" };
    }
    const effectGraph = base.effect_graph!;
    effectGraph.primary_target = {
      selector: target.selector,
      shadow_selector: target.shadow_selector,
      fingerprint: target.fingerprint,
      work_binding: workBinding,
      ...(routeBinding === null ? {} : { route_binding: routeBinding }),
      ...(articleBinding === undefined ? {} : { article_pdf: articleBinding }),
    };
    effectGraph.followup_target =
      download.followupSelector === undefined
        ? null
        : {
            selector: download.followupSelector,
            shadow_selector: null,
            fingerprint: null,
            work_binding: null,
            must_appear_after_effect: true,
          };
    const terms = termsTarget(false);
    if (spec.termsAccept !== undefined && terms === null) {
      return { assisted: "declared terms accept target is missing, ambiguous, or unreadable" };
    }
    effectGraph.terms_target = terms;
    effectGraph.api =
      download.method === "api" && url !== null
        ? {
            endpoint: url,
            result_field: download.jsonField ?? "",
            result_origin: new URL(url).origin,
          }
        : null;
    effectGraph.consequence = download.method === "click" ? "modal" : "download";
    effectGraph.route =
      url === null
        ? effectGraph.route
        : (() => {
            const resolved = new URL(url);
            return { origin: resolved.origin, pathname: resolved.pathname };
          })();
    return {
      ...base,
      target_ref: target,
      method: download.method,
      url,
      required_consequence: "download",
    };
  };
  const buildPlan = (allowDeferred: boolean): PlanResult => {
    const classified = classify(allowDeferred);
    const composed = composePlan(classified);
    return "assisted" in composed
      ? { assisted: composed.assisted, verdict: classified.verdict }
      : composed;
  };
  if (boundedMs === 0 || root.documentElement === null) return buildPlan(true);

  const deferred = Promise.withResolvers<PlanResult>();
  let settled = false;
  let observer: MutationObserver | null = null;
  let timer: number | undefined;
  let readyTimer: number | undefined;
  const finish = (allowDeferred: boolean): void => {
    if (settled) return;
    settled = true;
    observer?.disconnect();
    clearTimeout(timer);
    clearTimeout(readyTimer);
    // `settled` is already true, so a throw out of this timer callback would
    // leave the promise pending forever for the injected caller. Reject it:
    // the caller already treats a rejected plan as a plan it could not make.
    try {
      deferred.resolve(buildPlan(allowDeferred));
    } catch (error) {
      deferred.reject(error);
    }
  };
  const settleWindowMs = Math.min(50, boundedMs);
  const readyEarly = (): boolean => {
    const kind = firstMatch(false)?.kind;
    return kind !== undefined && kind !== "article" && kind !== "chapter";
  };
  const scheduleWhenReady = (): void => {
    if (!readyEarly()) {
      if (readyTimer !== undefined) {
        clearTimeout(readyTimer);
        readyTimer = undefined;
      }
      return;
    }
    if (readyTimer === undefined) {
      readyTimer = setTimeout(
        () => {
          readyTimer = undefined;
          if (readyEarly()) finish(false);
        },
        settleWindowMs,
      ) as unknown as number;
    }
  };
  const Observer =
    root.defaultView?.MutationObserver ??
    (typeof MutationObserver === "undefined"
      ? undefined
      : MutationObserver);
  if (Observer !== undefined) {
    observer = new Observer(scheduleWhenReady);
    observer.observe(root.documentElement as Element, {
      childList: true,
      subtree: true,
      attributes: true,
    });
  }
  timer = setTimeout(
    () => finish(true),
    boundedMs,
  ) as unknown as number;
  scheduleWhenReady();
  return deferred.promise;
}
