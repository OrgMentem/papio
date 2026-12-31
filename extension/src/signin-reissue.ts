import type { AgentPageObservation } from "./agent-page";
import { detectAuthFailure, isServiceProviderFault } from "./authfail";
import type { TabInfo, WindowInfo } from "./browser-types";
import { isAuthenticationURL, isEbookCentralSignInRefusalURL, isSignInPathURL } from "./keepalive";
import type { SignInLifecycle, SignInReissueFence } from "./signin-surface";
import { findByJob, patchJob, type ActiveJob, type StoreShape } from "./state";

/** "One unresolved sign-in per institution", persisted on the job. */
export interface SignInRouteState {
  /** Set when papio opens a requires-auth route or observes a repeat
   * sign-in redirect, even on an initially open route. Cleared when the
   * tab settles on a page that is not a sign-in page. */
  signin_route_at?: number | undefined;
  /** The last top-frame commit in the waiting tab after its wait began:
   * the sign-in made progress. */
  signin_progress_at?: number | undefined;
  /** This wait already re-issued its route once from a dead
   * identity-provider page. */
  signin_dead_reissued?: true | undefined;
  /** This sign-in occurrence already removed its dead identity-provider
   * host's cookies, by the dead-page re-issue or the stale-request re-drive:
   * at most one removal per occurrence across both. */
  signin_cookies_cleared?: true | undefined;
  /** An unconfirmed agent wait, a terminal error after the one reissue, or a
   * page off the identity provider that has named a failure for a minute.
   * Keep the tab for the person without holding the institution's latch.
   * A new sign-in page confirms the wait again. */
  signin_unconfirmed?: true | undefined;
  /** The wait stands on an error page and gave its institution back. The
   * daemon hears it once per connection (reportSignInEnded). */
  signin_route_ended?: true | undefined;
  /** The wait began on a service provider's error page, before any sign-in
   * page: the daemon was told of no wall, and a landing is no return. */
  signin_unannounced?: true | undefined;
  /** The wait began at an IdP URL. A completed page off the IdP can
   * recover a missed commit, unlike a wait on a publisher form or a
   * daemon-held park that may still show the original provider page. */
  signin_idp_wait?: true | undefined;
  /** A credential prompt off the identity provider was seen during this wait.
   * A readable page without one can then recover a missed return. */
  signin_form_wait?: true | undefined;
  /** A second wait on the same offer can be a relay cycling through
   * different tickets. Require a quiet landing before another return. */
  signin_repeat?: true | undefined;
  /** The waiting tab committed a page off the identity provider and its
   * settle check has not decided yet. The check's timer dies with the worker;
   * recoverSignInWaits starts it again while this stands. */
  signin_settle_owed?: true | undefined;
  /** A stale re-issue was decided and the route has not navigated yet: the
   * surface as it looked then. Kept until the navigation, or until the
   * surface no longer matches. */
  signin_reissue?: SignInReissueFence | undefined;
}

/** Whole path segments that name a sign-in step. LOGIN_ROUTE (keepalive.ts)
 * also matches inside article words such as "author", so it cannot hold a wait
 * on a page that shows no prompt. */
const SIGN_IN_STEP = /^(?:log[-_]?in|sign[-_]?in|signon|sso|auth|authenticate|authentication|authorize|mfa|2fa|otp|passcode)(?:\.[a-z]{1,8})?$/i;
const CODE_PROMPT = /\b(?:one[- ]time (?:pass(?:code|word)|code|pin)|(?:verification|authentication|authenticator|two[- ]factor|multi[- ]factor|2fa|mfa|sms|login|sign[- ]in) (?:code|token)|passcode|otp|totp)\b/i;
const APPROVAL_PROMPT = /\b(?:approve (?:the |this |your )?(?:sign|log)[- ]?in|(?:push|notification) (?:was |has been )?sent|sent (?:you )?a (?:push|notification)|check your (?:phone|mobile device|authenticator)|open your (?:\w+ )?authenticator|duo push|(?:tap|insert|use) your (?:security key|passkey))\b/i;
const RELAY = /\b(?:redirecting|(?:be|being) redirected|please wait|(?:signing|logging) (?:you )?in|(?:completing|continuing) (?:your )?(?:sign|log)[- ]?in|browser does not support javascript)\b/i;
const FAILURE = /\b(?:stale request|request (?:has )?expired|authentication failed|too many redirects|invalid (?:saml )?(?:response|assertion))\b/i;
/** Help and conditions name a problem without saying that one happened: "If you
 * have trouble, select Continue", "Trouble signing in?". */
const HYPOTHETICAL = /[^.!?]*\?|\b(?:if|in case|in the event|should (?:you|an?|any|the|this)|(?:may|might) (?!have\b))\b[^.!?]*|(?<=^\s*|[.!?]\s*)having\b[^.!?]*/gi;
const TROUBLE = /(?<!\b(?:no|not|any|without|avoid|prevent|report|for) (?:an? |any )?)\b(?:errors?|problems?|troubles?|difficult(?:y|ies)|(?:an|some|technical) issues?)\b(?! (?:may|might|can|could) (?!have\b))|\bwent wrong\b|\b(?:unable to|could not|couldn[’']t|cannot|can[’']t|failed to) (?:be )?(?:complete|process|log|sign|verify|authenticate)/i;

/** A path that names a sign-in step on any host. */
export function isSignInStepURL(rawURL: string): boolean {
  try {
    return !isEbookCentralSignInRefusalURL(rawURL) &&
      new URL(rawURL).pathname.split("/").some((segment) => SIGN_IN_STEP.test(segment));
  } catch {
    return false;
  }
}

/** The identity provider's terminal "stale request" page. Its address is also
 * the working login form's, so only the title tells them apart, and a tab
 * already on its way elsewhere is not that page any more. */
export function isStaleRequestTab(tab: TabInfo): boolean {
  return typeof tab.url === "string" && !tab.pendingUrl &&
    detectAuthFailure(tab.url, tab.title) === "stale_sso" && /\bstale\s+request\b/i.test(tab.title ?? "");
}

/** The error page of a publisher's service provider, still on screen. */
export function isServiceProviderFaultTab(tab: TabInfo): boolean {
  return typeof tab.url === "string" && !tab.pendingUrl && isServiceProviderFault(tab.url, tab.title);
}

/** A terminal page that its title proves, so papio need not read it. */
export function isTerminalSignInTab(tab: TabInfo): boolean {
  return isStaleRequestTab(tab) || isServiceProviderFaultTab(tab);
}

/** The page asks the person for a sign-in step: a password; a username in a
 * sign-in form; a one-time code; on a sign-in address, a second factor that
 * is approved on another device. */
export function signInPagePrompts(page: AgentPageObservation, rawURL: string, proxyOrigin?: string): boolean {
  if (page.has_password || page.username_only_form) return true;
  const step = isAuthenticationURL(rawURL, proxyOrigin) || isSignInStepURL(rawURL);
  if (page.has_username && (step || isSignInPathURL(rawURL, proxyOrigin))) return true;
  const fields = page.controls.filter((control) => !control.disabled && control.role === "textbox");
  if (fields.some((field) => CODE_PROMPT.test(field.label))) return true;
  return step && page.text.some((line) => APPROVAL_PROMPT.test(line) || (fields.length > 0 && CODE_PROMPT.test(line)));
}

/** A challenge that stands in the way of a sign-in step. A challenge on any
 * other page belongs to the provider challenge path. */
export function signInPageChallenged(page: AgentPageObservation, rawURL: string): boolean {
  return page.gate === "challenge_required" && isSignInStepURL(rawURL);
}

/** A page that only passes the browser on: blank, or a short redirect notice
 * with at most its own continue button. */
export function signInPageRelays(page: AgentPageObservation): boolean {
  if (page.gate || !/html/i.test(page.page.content_type)) return false;
  const controls = page.controls.filter((control) => !control.disabled && control.role !== "link");
  if (controls.length > 1 || controls.some((control) => control.role !== "button")) return false;
  const text = page.text.join(" ");
  if (text === "") return page.controls.length === controls.length;
  // “There was a problem logging you in” describes a failure, not progress.
  return text.length <= 600 && RELAY.test(text) &&
    !/\b(?:problem|error|difficulty) (?:while )?(?:logging|signing) (?:you )?in\b/i.test(text);
}

/** A page that names a terminal sign-in failure and leaves the person nothing
 * to do. A silent page can be a relay or a second factor, so it is no proof.
 * On a recognized error page, reported trouble outweighs progress wording:
 * "An error occurred while logging you in" is not a relay. */
export function signInPageFailed(page: AgentPageObservation, tab: TabInfo, proxyOrigin?: string): boolean {
  if (tab.url === undefined || page.gate || page.controls.some((control) => !control.disabled && control.role !== "link") ||
      signInPagePrompts(page, tab.url, proxyOrigin)) return false;
  return FAILURE.test(tab.title ?? "") || page.text.some((line) => FAILURE.test(line)) ||
    (detectAuthFailure(tab.url, tab.title) !== undefined && page.text.length > 0 &&
      (!signInPageRelays(page) || page.text.some((line) => TROUBLE.test(line.replace(HYPOTHETICAL, " ")))));
}

/** A page off the identity provider that says the sign-in failed and shows the
 * person nothing to do: no gate, no control but links, no words of a second
 * factor, no progress notice. Trouble named only as a possibility is no proof.
 * A frame or a field without a readable label can still be a sign-in step, so
 * the caller also asks the page (signInPageEmbeds). */
export function signInPageNamesFailure(page: AgentPageObservation, tab: TabInfo, proxyOrigin?: string): boolean {
  if (tab.url === undefined || tab.pendingUrl || page.gate || page.controls.some((control) => !control.disabled && control.role !== "link") ||
      signInPagePrompts(page, tab.url, proxyOrigin) || signInPageRelays(page) ||
      page.text.some((line) => APPROVAL_PROMPT.test(line) || CODE_PROMPT.test(line))) return false;
  return signInPageFailed(page, tab, proxyOrigin) ||
    page.text.some((line) => TROUBLE.test(line.replace(HYPOTHETICAL, " ")));
}

/** Runs in the page: whether it shows a frame or a form field. The agent's
 * observation drops the frames it cannot read, and a second factor often
 * stands in one. Self-contained, as an injected function must be. */
export function signInPageEmbeds(): boolean {
  const roots: (Document | ShadowRoot)[] = [document];
  for (const root of roots) {
    for (const element of Array.from(root.querySelectorAll("*"))) {
      if (element.shadowRoot) roots.push(element.shadowRoot);
      if (!/^(?:i?frame|fencedframe|object|embed|input|textarea|select)$/.test(element.localName) ||
          (element as HTMLInputElement).type === "hidden") continue;
      const box = element.getBoundingClientRect();
      if (box.width > 1 && box.height > 1) return true;
    }
  }
  return false;
}

/** Whether the page the tab shows now is a dead end that a fresh route may
 * replace. A terminal title is proof by itself, unless the page shows a prompt
 * or a challenge. Any other failure has to be read on the page. */
export function signInPageReplaceable(page: AgentPageObservation | undefined, tab: TabInfo, proxyOrigin?: string): boolean {
  if (tab.url === undefined || tab.pendingUrl) return false;
  if (!isTerminalSignInTab(tab)) return page !== undefined && signInPageFailed(page, tab, proxyOrigin);
  return page === undefined || (page.gate !== "challenge_required" && !signInPagePrompts(page, tab.url, proxyOrigin));
}

export function clearSignInReissue(store: StoreShape, jobID: string, fence: SignInReissueFence): StoreShape {
  const held = (findByJob(store, jobID) as SignInRouteState | undefined)?.signin_reissue;
  if (held?.opened_at !== fence.opened_at || held.last_navigation_at !== fence.last_navigation_at ||
      held.activity_at !== fence.activity_at) return store;
  const cleared: SignInRouteState = { signin_reissue: undefined };
  return patchJob(store, jobID, cleared as Partial<ActiveJob>);
}

type Windows = { get(windowID: number): Promise<WindowInfo> };

/** Unknown focus counts as visible: typing in an already selected tab produces
 * no activation or navigation for the lifecycle fence to detect. */
async function inFront(tab: TabInfo, windows: Windows | undefined): Promise<boolean> {
  if (tab.active !== true) return false;
  if (windows === undefined || tab.windowId === undefined) return true;
  try {
    const win = await windows.get(tab.windowId);
    return win.state !== "minimized" && win.focused !== false;
  } catch {
    return true;
  }
}

/** Only a changed surface cancels a decision. Absence and transient tab read
 * failures leave it for recovery. The caller checks authority after the fence. */
export async function checkSignInReissue(
  lifecycle: Pick<SignInLifecycle, "operatorPresent" | "reissueFenceHolds">,
  browser: { tabs: { get(tabID: number): Promise<TabInfo> }; windows?: Windows },
  proxyOrigin: () => string | undefined,
  jobID: string,
  tabID: number,
  fence: SignInReissueFence,
): Promise<"retry" | "cancel" | "unchanged"> {
  if (!(await lifecycle.operatorPresent())) return "retry";
  let tab: TabInfo;
  try {
    tab = await browser.tabs.get(tabID);
  } catch {
    return "retry";
  }
  if (typeof tab.url !== "string" || !isAuthenticationURL(tab.url, proxyOrigin()) ||
      await inFront(tab, browser.windows) || !(await lifecycle.reissueFenceHolds(jobID, tabID, fence))) return "cancel";
  return "unchanged";
}
