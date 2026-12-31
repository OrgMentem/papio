// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Detection of identity-provider failure pages on tracked handoff tabs.
// Pure URL + title heuristics only: no content-script injection and no page
// text ever leaves the browser, so the detector behaves identically on
// Chrome and Firefox and needs no extra permissions.

export type AuthFailureOutcome = "stale_sso" | "auth_error";

/** EZproxy's configuration refusal, not a password retry or a generic
 * publisher error. Only called on the issued proxy's own login document. */
export function ezproxyRefused(text: readonly string[]): boolean {
  return /(?:administrator must first authorize the hostname|(?:host|database) (?:is )?not configured (?:for|in) ezproxy|not (?:authorized|permitted) to access (?:this|the requested) (?:database|resource))/i.test(text.join(" "));
}

const STALE_MARKERS = ["stale", "expired", "assertion"];
const ERROR_MARKERS = ["error", "unauthorized", "denied"];

/** The whole title is one exception class of the Shibboleth service provider
 * (`shibsp`, `opensaml` with its nested namespaces, `xmltooling`). The words
 * around a class name in an article's title keep it from matching. */
const SERVICE_PROVIDER_EXCEPTION = /^(?:shibsp|opensaml(?:::[a-z]\w*)*|xmltooling)::[A-Z]\w*Exception$/;

/** The one title of every OpenAthens error page. Its sign-in pages have others. */
const OPENATHENS_ERROR = "Error | OpenAthens";

/** An error page that its title alone proves, and that offers nothing to do:
 * that of a publisher's Shibboleth service provider, on the publisher's own
 * host, or that of OpenAthens. papio often cannot read either. Measured
 * 2026-12-31, both on addresses that worked a run earlier:
 * `shibsp::ConfigurationException` after a sign-in the identity provider had
 * accepted, and an OpenAthens error as the first page of a route. Neither says
 * anything about the identity provider's session. */
export function isSignInFault(url: string, title: string | undefined): boolean {
  const shown = title?.trim();
  if (shown === undefined || !url.startsWith("https://")) return false;
  return SERVICE_PROVIDER_EXCEPTION.test(shown) ||
    (shown === OPENATHENS_ERROR && url.startsWith("https://login.openathens.net/"));
}

/** True for hosts that are identity-provider / WAYF infrastructure rather
 * than content providers. Deliberately conservative: a publisher page that
 * merely contains the word "error" must never classify. */
function isIdPHost(host: string, path: string): boolean {
  if (host === "login.openathens.net" || host.endsWith(".openathens.net")) return true;
  if (path.includes("/shibboleth.sso/")) return true;
  if (path.includes("/idp/profile/")) return true;
  return false;
}

/** The query without the addresses it carries. A sign-in or organisation
 * chooser URL names the page the person returns to (`return=`, `target=`,
 * `RelayState=`), and the words in that address describe the paper: a
 * "measurement-error-models" slug is not an error on this page. */
function ownQuery(url: URL): string {
  return [...url.searchParams]
    .map(([name, value]) => (/^(?:https?(?::|%3a)|\/|%2f)/i.test(value) ? name : `${name}=${value}`))
    .join("&");
}

/**
 * Classify a completed handoff-tab navigation as an SSO failure.
 * Returns undefined for anything that is not clearly the failure page of an
 * IdP or of a publisher's service provider.
 */
export function detectAuthFailure(url: string, title: string | undefined): AuthFailureOutcome | undefined {
  let parsed: URL;
  try {
    parsed = new URL(url);
  } catch {
    return undefined;
  }
  // Before the marker scan: words in the address must not make it stale.
  if (isSignInFault(url, title)) return "auth_error";
  const host = parsed.hostname.toLowerCase();
  const path = parsed.pathname.toLowerCase();
  // Elsevier's institutional OAuth handoff can end on this opaque session
  // resume route after the organization choice. The route is also the live
  // continuation endpoint, so URL shape alone is not a failure signal. The
  // terminal page's exact title is the stable distinction measured on
  // 2026-08-20, 2026-08-24, and 2026-08-26. Keep this outside the broad IdP
  // marker scan: id.elsevier.com also serves working authorization pages.
  if (
    host === "id.elsevier.com" &&
    /^\/as\/[^/]+\/resume\/as\/authorization\.ping$/i.test(path) &&
    title?.trim().toLowerCase() === "sorry"
  ) {
    return "auth_error";
  }
  if (!isIdPHost(host, path)) return undefined;
  const haystack = (path + " " + ownQuery(parsed) + " " + (title ?? "")).toLowerCase();
  if (STALE_MARKERS.some((marker) => haystack.includes(marker))) return "stale_sso";
  if (ERROR_MARKERS.some((marker) => haystack.includes(marker))) return "auth_error";
  return undefined;
}
