// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

/** Result of inspecting an institutional resolver page. */
export type ResolverRoute =
  | { kind: "routed"; service: string }
  | { kind: "primo"; href: string }
  | { kind: "alma"; href: string }
  | { kind: "no_entitlement" }
  | { kind: "no_service" };

/**
 * Follow the first electronic service selected by the institution's resolver.
 *
 * Alma/Primo orders these links according to the institution's Online Services
 * configuration; this reproduces its direct-linking choice when the institution
 * has disabled automatic direct linking. Same-origin Alma resolveService
 * takes priority. Both routes require a second pass after the worker
 * reserves the hop and checks the destination grants.
 * Passing a Document keeps the function pure for fixtures; passing null uses the
 * live page and navigates the same tracked tab so job correlation survives.
 */
export async function routeResolverService(
  input: Document | null,
  renderWaitMs?: number,
  primo?: { source: string; doi: string; follow?: string },
  alma?: { source: string; follow: string },
): Promise<ResolverRoute> {
  const page = input ?? document;
  const view = page.defaultView ?? window;
  const pageURL = new URL(page.location?.href ?? view.location.href);
  const firstService = (): HTMLAnchorElement | undefined =>
    Array.from(page.querySelectorAll<HTMLAnchorElement>("a[href]")).find((anchor) => {
      try {
        const target = new URL(anchor.href, pageURL);
        return (
          target.protocol === "https:" &&
          target.origin === pageURL.origin &&
          /\/view\/action\/uresolver\.do$/i.test(target.pathname) &&
          target.searchParams.get("operation") === "resolveService"
        );
      } catch {
        return false;
      }
    });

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

  const primoLink = (): string | undefined => {
    if (!primo || pageURL.href !== primo.source || page.location.href !== primo.source) return;
    const ids = Array.from(page.querySelectorAll("[data-qa='brief_result_identifier'] nde-highlight > span"))
      .map((node) => node.textContent?.trim().toLowerCase())
      .filter((text) => text?.startsWith("doi:"));
    if (ids.length !== 1 || ids[0]?.slice(4).trim() !== primo.doi) return;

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

  if (primo?.follow !== undefined) {
    if (primoLink() !== primo.follow) return { kind: "no_service" };
    if (input === null) view.location.assign(primo.follow);
    return { kind: "routed", service: "Get PDF" };
  }
  const candidate = () => firstService() ?? primoLink();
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
