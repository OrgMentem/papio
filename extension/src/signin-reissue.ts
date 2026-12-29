import type { TabInfo, WindowInfo } from "./browser-types";
import { isAuthenticationURL } from "./keepalive";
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
  /** An unconfirmed agent wait or a terminal error after the one reissue.
   * Keep the tab for the person without holding the institution's latch.
   * A new sign-in page confirms the wait again. */
  signin_unconfirmed?: true | undefined;
  /** The wait began at an IdP URL. A completed page off the IdP can
   * recover a missed commit, unlike a wait on a publisher form or a
   * daemon-held park that may still show the original provider page. */
  signin_idp_wait?: true | undefined;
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
