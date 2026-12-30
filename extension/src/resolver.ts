// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

/** Result of inspecting an institutional resolver page. */
export type ResolverRoute =
  | { kind: "routed"; service: string }
  | { kind: "primo"; href: string }
  | { kind: "alma"; href: string }
  /** The requested work's record offers its full text only through a script
   * button. No address exists to check or follow. */
  | { kind: "work_control" }
  | { kind: "no_entitlement" }
  | { kind: "no_service" };

/**
 * Prefer explicit PDF and full-text services, preserving institutional order
 * within each tier. After one Alma hop, a returning resolver may still offer
 * a DOI-bound Primo PDF. Both routes require a second pass after the worker
 * reserves the hop and checks the destination grants.
 * Passing a Document keeps the function pure for fixtures; passing null uses the
 * live page and navigates the same tracked tab so job correlation survives.
 */
export async function routeResolverService(
  input: Document | null,
  renderWaitMs?: number,
  /** `confirmControl` only rechecks a `work_control` result. It neither waits nor navigates. */
  primo?: { source: string; doi: string; follow?: string; almaFollowed?: boolean; confirmControl?: true },
  alma?: { source: string; follow: string },
): Promise<ResolverRoute> {
  const page = input ?? document;
  const view = page.defaultView ?? window;
  const pageURL = new URL(page.location?.href ?? view.location.href);
  const notFullText = /\b(?:abstract only|indexing only|no full[- ]?text|no pdf|table of contents)\b/i;
  const bestService = (): HTMLAnchorElement | undefined => {
    let best: HTMLAnchorElement | undefined;
    let bestRank = -1;
    for (const anchor of page.querySelectorAll<HTMLAnchorElement>("a[href]")) {
      let target: URL;
      try {
        target = new URL(anchor.href, pageURL);
      } catch {
        continue;
      }
      if (target.protocol !== "https:" || target.origin !== pageURL.origin ||
          target.username || target.password ||
          !/\/view\/action\/uresolver\.do$/i.test(target.pathname) ||
          target.searchParams.get("operation") !== "resolveService" ||
          target.searchParams.getAll("operation").length !== 1) continue;

      // Labels rank already eligible links; they never authorize a URL.
      const label = `${anchor.getAttribute("aria-label") ?? ""} ${anchor.textContent ?? ""}`
        .replace(/\s+/g, " ");
      const rank = notFullText.test(label) ? 0
        : /\bpdf\b/i.test(label) ? 3
        : /\bfull[- ]?text\b/i.test(label) ? 2 : 1;
      if (rank === 3) return anchor;
      if (rank > bestRank) {
        best = anchor;
        bestRank = rank;
      }
    }
    return best;
  };

  const hasNoEntitlementMarker = (): boolean => {
    const normalizedText = (element: Element): string =>
      (element.textContent ?? "").replace(/\s+/g, " ").trim();
    return (
      Array.from(page.querySelectorAll("li")).some(
        (element) => normalizedText(element) === "No full text available",
      ) ||
      Array.from(
        page.querySelectorAll("[data-qa='full_display_links_online_links']"),
      ).some(
        (element) =>
          normalizedText(element) === "No links are available for this record",
      )
    );
  };

  /** One record, and it names the requested DOI. */
  const showsWork = (): boolean => {
    const ids = Array.from(page.querySelectorAll("[data-qa='brief_result_identifier'] nde-highlight > span"))
      .map((node) => node.textContent?.trim().toLowerCase())
      .filter((text) => text?.startsWith("doi:"));
    return ids.length === 1 && ids[0]?.slice(4).trim() === primo?.doi;
  };

  // Library add-ons replace Primo's own links with script buttons. Primo can
  // also rewrite its query after load, so the DOI, not the full address,
  // identifies the record here. Nothing on this path supplies a URL.
  const hasWorkControl = (): boolean => {
    if (!primo) return false;
    const source = new URL(primo.source);
    if (page.location.origin !== source.origin || page.location.pathname !== source.pathname || !showsWork()) return false;
    return Array.from(page.querySelectorAll<HTMLButtonElement>("nde-record-availability button")).some((button) => {
      if (button.disabled || button.closest("[hidden], [aria-hidden='true']") !== null) return false;
      const label = `${button.getAttribute("aria-label") ?? ""} ${button.textContent ?? ""}`.replace(/\s+/g, " ");
      return !notFullText.test(label) &&
        /\b(?:pdf|full[- ]?text|(?:read|view) (?:article|online)|article (?:link|page)|available online)\b/i.test(label);
    });
  };

  const primoLink = (): string | undefined => {
    if (!primo || pageURL.href !== primo.source || page.location.href !== primo.source || !showsWork()) return;

    const links = page.querySelectorAll<HTMLAnchorElement>(
      "nde-full-display-links div[data-qa='full_display_links_online_links'] > a.anchor-tag-style[href]",
    );
    for (const link of links) {
      // The icon can add text after the label. Never follow Read Online,
      // a report link or a nested link to the library's terms.
      if (link.firstChild?.textContent?.trim() !== "Get PDF") continue;
      try {
        const outer = new URL(link.href);
        let target = outer;
        if (outer.protocol !== "https:") continue;
        if (outer.origin === "https://go.openathens.net") {
          if (outer.username || outer.password || outer.hash ||
              !/^\/redirector\/[a-z0-9.-]+$/i.test(outer.pathname) ||
              outer.searchParams.size !== 1) continue;
          target = new URL(outer.searchParams.get("url") ?? "");
        }
        if (target.protocol === "https:" && target.origin === "https://doi.org" && !target.username && !target.password &&
            !target.href.includes("?") && !target.href.includes("#") &&
            decodeURIComponent(target.pathname.slice(1)).toLowerCase() === primo.doi)
          return outer.href;
      } catch {
        // A malformed link is not a delivery route.
      }
    }
  };

  if (primo?.confirmControl) return { kind: hasWorkControl() ? "work_control" : "no_service" };
  if (primo?.follow !== undefined) {
    if (primoLink() !== primo.follow) return { kind: "no_service" };
    if (input === null) view.location.assign(primo.follow);
    return { kind: "routed", service: "Get PDF" };
  }
  // A spent Alma link is not a candidate. It can render before Primo and
  // would otherwise end the poll before Get PDF appears.
  const candidate = () => primo?.almaFollowed ? primoLink() : bestService() ?? primoLink();
  let selected = candidate();
  const waitMs = renderWaitMs ?? (input === null ? 12_000 : 0);
  if (!selected && waitMs > 0) {
    // Primo NDE reports the tab as complete before Angular renders View Online.
    // Poll the small link set rather than racing that asynchronous service list;
    // polling also covers framework updates that do not emit useful mutations.
    type Route = HTMLAnchorElement | string | undefined;
    const { promise, resolve } = Promise.withResolvers<Route>();
    const finish = (route: Route): void => {
      view.clearInterval(interval);
      view.clearTimeout(timer);
      resolve(route);
    };
    const interval = view.setInterval(() => {
      const route = candidate();
      if (route) finish(route);
    }, Math.min(100, waitMs));
    const timer = view.setTimeout(() => finish(candidate()), waitMs);
    selected = await promise;
  }
  if (!selected) {
    // An empty link list does not refuse a work that its record still offers.
    if (hasWorkControl()) return { kind: "work_control" };
    return hasNoEntitlementMarker() ? { kind: "no_entitlement" } : { kind: "no_service" };
  }

  if (typeof selected === "string") return { kind: "primo", href: selected };
  const href = new URL(selected.href, pageURL).href;
  if (!alma) return { kind: "alma", href };
  if (page.location.href !== alma.source || href !== alma.follow) return { kind: "no_service" };
  const service = (selected.getAttribute("aria-label") ?? selected.textContent ?? "full text")
    .replace(/\s+/g, " ")
    .trim()
    .slice(0, 160);
  if (input === null) view.location.assign(href);
  return { kind: "routed", service };
}
