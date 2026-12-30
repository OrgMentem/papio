// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Durable-ish tab/job correlation for the MV3 bridge. The service worker may be
// stopped at any time, so the small amount of state that must survive a restart
// lives in chrome.storage (session preferred, local fallback). Everything here
// is pure over an injected StateBackend so it is unit-testable without chrome.
//
// Privacy invariant: no identity-provider URL, host, title, query, or fragment
// is persisted. Legacy URL-bearing state is migrated to the URL-free managed
// shape below; handoff URLs remain worker-local compatibility data only.

import type { DeliverySessionEvidence } from "./protocol";
import { migrateNativeDownloadRecovery, type NativeDownloadRecovery } from "./native-download";

export type JobStatus =
  "offered" | "queued" | "accepted" | "auth_pending" | "awaiting_download";

/** Exact page identity frozen at the operator's Send-PDF time. Survives SW
 * restart inside `pendingDelivery` so the viewer's later Download click cannot
 * be borrowed by a later page in the same tab_id. */
export interface PageIdentity {
  tab_id: number;
  document_id?: string;
  nav_seq: number;
  source_url: string;
}

/** Browser-managed delivery correlation. The source URL is worker-local and
 * intentionally omitted by the managed-state migration/serializer. */
export type PendingDeliveryStatus =
  "sending" | "waiting_manual" | "downloaded" | "failed" | "adopted";
export interface PendingDelivery {
  job_id: string;
  /** Present only while this worker is alive; never written to managed state. */
  url?: string;
  initiated_at: number;
  status?: PendingDeliveryStatus;
  error?: string;
  /** Host of the page that requested the delivery, frozen at request time.
   * The download outlives the navigation that started it, so the provenance
   * host cannot be re-read from the tab once the bytes land. */
  page_host?: string;
  /** Session evidence available at the moment the delivery was requested,
   * frozen alongside page_host. */
  session_evidence?: DeliverySessionEvidence;
  /** Exact page binding for a `waiting_manual` continuation, or display-only
   * association for a `failed` notice. Only waiting_manual arms delivery;
   * a failed notice never supplies download authority. */
  page_identity?: PageIdentity;
}

/** Durable, informed user choice for auto-accepting publisher terms &
 * conditions. `undefined` = never asked; `"accept"` = consented to papio
 * agreeing to publisher T&C on their behalf; `"manual"` = will accept manually. */
export type TermsConsent = "accept" | "manual" | undefined;
export const TERMS_CONSENT_KEY = "papio_terms_consent_v1";
/** Durable one-time consent for transmitting sanitized failure page captures
 * from Firefox < 140 to the local papio daemon. Absent/false means off. */
export const PAGE_CAPTURE_CONSENT_KEY = "papio_page_capture_consent_v1";
/** Browser-local feedback settings shared by the options page, popup, inbox,
 * and service-worker broker. These dedicated keys intentionally stay outside
 * papio_state_v1 and the managed StoreShape. */
export type ToolbarCountMode = "required" | "all" | "off";
export type SuccessAckMode = "all" | "errors" | "off";
export const TOOLBAR_COUNT_MODE_KEY = "papio_toolbar_count_mode_v1";
export const CATCH_UP_ENABLED_KEY = "papio_catch_up_enabled_v1";
export const SUCCESS_ACK_MODE_KEY = "papio_success_ack_mode_v1";
/** The all-sites host pattern, declared in `optional_host_permissions` and
 * offered as its own control on the options page. It lives here, not in
 * `options.ts`, because the background now reads the same grant: importing the
 * options module into the service worker would pull the whole settings UI into
 * that bundle. */
export const ALL_SITES_ORIGIN = "https://*/*";

/** Prefer the in-page loss toast when the researcher has already granted
 * all-sites access. An explicit false selects the extension-window route.
 *
 * The host grant still answers whether papio may reach the page. This setting
 * lets the researcher choose the less integrated window route instead. A
 * missing value means in-page because the toast is bounded, reads no page
 * content, and always falls back to papio's own window when injection is not
 * safe. Revoking all-sites access writes false, so a later re-grant never
 * restores page injection after that explicit boundary. */
export const IN_PAGE_TOAST_KEY = "papio_in_page_toast_v1";

/** Read the in-page-toast preference. Storage failure remains fail-closed. */
export async function getInPageToastEnabled(
  storage: Pick<chrome.storage.StorageArea, "get"> = chrome.storage.local,
): Promise<boolean> {
  try {
    const values = await storage.get(IN_PAGE_TOAST_KEY);
    return values[IN_PAGE_TOAST_KEY] !== false;
  } catch {
    return false;
  }
}

/** Read the success-acknowledgement preference without ever treating malformed
 * storage as an enabled mode. The options UI and inbox both use `all` as the
 * first-install default. */
export async function getSuccessAckMode(
  storage: Pick<chrome.storage.StorageArea, "get"> = chrome.storage.local,
): Promise<SuccessAckMode> {
  try {
    const values = await storage.get(SUCCESS_ACK_MODE_KEY);
    const value = values[SUCCESS_ACK_MODE_KEY];
    return value === "errors" || value === "off" ? value : "all";
  } catch {
    return "all";
  }
}

/** Durable user choice for the dedicated background work window. `false`
 * disables routing and restores legacy in-window tabs; absent means enabled.
 * Retained for backward compatibility; new installs use HANDOFF_SURFACE_KEY. */
export const WORK_WINDOW_KEY = "papio_work_window_v1";

/** Where papio opens handoff tabs.
 * - `in-window`: in the user's current window (legacy visible tabs).
 * - `work-window`: one dedicated minimized background window.
 * - `tab-group`: a collapsed "papio" tab group in the user's current window.
 * Absent = derive from WORK_WINDOW_KEY (true/absent -> work-window, false ->
 * in-window) so existing installs keep their behavior. */
export type HandoffSurface = "in-window" | "work-window" | "tab-group";
export const HANDOFF_SURFACE_KEY = "papio_handoff_surface_v1";

/** Durable ledger of broker tabs papio created (chrome.storage.local):
 * stringified tab id -> opened-at ms. The session store is wiped by an
 * extension reload; this ledger is what lets the next life recognize —
 * and offer to close — tabs it can no longer track. */
export const MANAGED_TAB_LEDGER_KEY = "papio_managed_tabs_v1";

/** Native-daemon compatibility as last reported by the bridge. `undefined`
 * remains valid for state persisted by earlier extension versions.
 * `session_elsewhere` is not a connectivity failure: the daemon is reachable
 * and another browser holds its offer/handoff flow, so this browser is
 * negotiated for nothing until `papio browser use` moves it here. */
export type DaemonConnectionStatus =
  "connected" | "disconnected" | "session_elsewhere" | "daemon_outdated" | "extension_outdated";

/** Durable drive epoch for one daemon-selected provider candidate. The URL is
 * intentionally absent: only the daemon's opaque attempt and public route
 * revision survive a worker restart. */
export interface ProviderDriveEpoch {
  drive_attempt_id: string;
  ordinal: number;
  strategy: "direct" | "generic";
  route_revision?: string;
  revision?: string;
  strategy_id?: string;
  in_flight_download_id?: number;
  attempt_count: number;
}

/** Deterministic browser filename used while a provider download is being
 * created. It is the only restart-time correlation available before
 * chrome.downloads.download returns its ID; no URL is persisted or searched. */
export function jobDownloadFilename(jobID: string): string {
  return `papio/${jobID}/paper.pdf`;
}
/** Minimal daemon-minted direct-route envelope retained for MV3 restart
 * correlation. It deliberately excludes the resolved URL and query. */
export interface DirectEnvelopeCorrelation {
  allowed_origin: string;
  path_family: string;
  expected_identifier: string;
}

/** URL-free terms effect correlation. No URL, path, or page text is persisted;
 * only opaque daemon-minted IDs and the deterministic authority digest survive
 * restart. */
export interface TermsEffectCorrelation {
  job_id: string;
  permit_id: string;
  terms_occurrence_id: string;
  authority_digest: string;
  dispatched: boolean;
  acknowledged: boolean;
  /** Exact result awaiting (or having received) daemon acknowledgement. */
  result_outcome?: "accepted" | "not_dispatched";
}

export interface ActiveJob {
  job_id: string;
  tab_id: number;
  offered_at: number;
  expires_at: number;
  status: JobStatus;
  /** Provider hosts from the job offer; needed to recognise return-to-provider
   * navigations locally. Not sensitive — these are the resolver's declared
   * destinations, never an IdP address. */
  provider_hosts: string[];
  /** Configured institution resolver for this offer. A normalized bare HTTPS
   * origin only; never a provider landing, IdP address, path, or permission
   * pattern. Persisted so an auth-pending job keeps its institution binding
   * across an MV3 worker restart that clears the offer URL map. */
  institution_origin?: string;
  /** Bare origin from the daemon's EZproxy route. Never infer it from a tab. */
  ezproxy_origin?: string | undefined;
  /** Access policy retained from the offer for local authority checks.
   * Only the exact `"delegated"` value authorizes autonomous effects.
   * Legacy jobs without this field remain parked until explicit operator
   * engagement. */
  access_mode?: "assisted" | "delegated";
  /** Epoch ms when the tab first left every provider host (auth started). */
  auth_started_ms?: number;
  /** Epoch ms when papio itself routed this job through the adapter's
   * federated-login entry. Unlike auth_started_ms, generic navigation cannot
   * set this marker. Session storage preserves it across worker restarts.
   * Explicit undefined clears a failed route before serialization. */
  federated_login_routed_ms?: number | undefined;
  /** Durable bound and fair-order timestamp for the keepalive landing-recheck
   * recovery net. Session storage preserves both across worker restarts. */
  landing_recheck_count?: number;
  landing_rechecked_ms?: number;
  /** One Primo record hop per offer, including after a worker restart. */
  primo_followed?: boolean;
  /** One Alma service hop per offer, independent of the Primo record hop. */
  alma_followed?: boolean;
  /** Expected work identity from the job offer, supplied as the expected work
   * passed to `planExecution`. Resolver-declared hints only — never an IdP
   * value. */
  expected?: { title?: string; doi?: string };
  /** True when the resolver says this offer needs a warm institutional session.
   * Queued handoffs retain it so a fallback never mints a sign-in request early. */
  requires_auth?: boolean;
  /** Durable direct tuple terminal marker; it carries no URL and suppresses
   * duplicate/late requests for the same daemon-minted attempt. */
  direct_terminal?: boolean;
  /** Durable daemon-minted direct-route attempt correlation. Full URLs and
   * page-derived evidence are never persisted. */
  drive_epoch?: ProviderDriveEpoch;
  /** Direct route envelope needed to classify the browser download after a
   * worker restart. The tuple and download id remain in drive_epoch. */
  direct_envelope?: DirectEnvelopeCorrelation;
  /** Durable generic strategy tuple and daemon-selected candidate identity;
   * candidate URLs remain worker-local and are never persisted or sent over
   * native messaging. */
  generic_drive_epoch?: ProviderDriveEpoch;
  /** Native observation recovery evidence only; never resumes actions or IDs. */
  native_download?: NativeDownloadRecovery;
  /** Generic epoch bookkeeping is opaque correlation only. Candidate URLs and
   * page-derived evidence remain worker-local. */
  generic_evaluated?: boolean;
  generic_positive_attempts?: number;
  generic_attempted_strategies?: string[];
  generic_terminal?: boolean;
  /** A daemon busy/stale start is deferred without consuming this identity;
   * an exact same-tuple re-offer clears the defer and retries the same
   * candidate. */
  generic_deferred?: boolean;
  /** Cold auth offers wait for explicit inbox/popup engagement before opening
   * a managed tab. */
  engagement_required?: boolean;
  /** Legacy: an opaque digest coordinating one institution's cold engagement
   * under the retired `federatedLoginOwners` mechanism. No longer written;
   * always stripped on migration (see `migratedJob`). */
  institution_claim_key?: string;
  /** This job was accepted under handoff_link_v1, so no reusable URL exists
   * after engagement. Persisted because feature negotiation can be transiently
   * absent while a drive timeout fires. */
  fresh_handoff?: boolean;
  /** Sticky signal (Slice 3) that this job's institution was ever
   * identified — via a job offer's login_entity_id or a live institutional
   * candidate (materializationCorrelation) — so a cold engagement that has
   * lost the worker-local record of which (a service-worker restart drops
   * both) still knows the daemon has enough to arbitrate a claim. No
   * entity/candidate value is ever stored here, only this boolean; once
   * set it is never cleared — a re-offer that omits the signal must not
   * un-set an identity already established. */
  claim_identity_known?: boolean;
  /** One-download-initiation-per-job latch. Once an adapter has clicked the
   * declared download target, it can never click again for this job. The
   * source-controlled adapter id allows concurrent provider downloads to be
   * correlated without persisting a page URL, referrer, or live host. */
  download_initiated?: boolean;
  /** Viewer-download notice: only a fresh explicit Send PDF may bind a download. */
  manual_delivery_required?: boolean;
  /** Keep this job's viewer open for Send PDF, without restoring drive authority. */
  manual_viewer_tab_id?: number;
  adapter_id?: string;
  /** Consecutive `unknown` classification streak, and the epoch-ms of the
   * streak's first observation, for the 2×(≥5s apart) ui_changed debounce. */
  unknown_count?: number;
  last_unknown_ms?: number;
  /** Set when the adapter hit a terms-and-conditions gate while the user has
   * not yet recorded a consent choice, so the popup can surface the one-time
   * informed-consent prompt. Cleared once consent is decided. */
  needs_terms_consent?: boolean;
  /** Exact provider host where a tracked handoff could not be read because
   * the browser lacks effective access. It contains no path, query, or IdP
   * data and lets the report debounce survive an MV3 worker restart. */
  blocked_provider_host?: string;
  /** True when the live broker tab is stopped on a provider security check or
   * redirect-loop dead end. The tab remains open for the operator. */
  challenge_blocked?: boolean;
  /** Registrable provider host where the challenge was observed. Never an IdP
   * host or a URL; retained only with the active job. */
  challenge_host?: string;
  challenge_kind?: "cloudflare" | "redirect_loop";
  challenge_blocked_at?: number;
  /** A re-offered handoff held behind a parked provider has not yet been
   * accepted. It is acknowledged only when that provider is resumed. */
  handoffAckPending?: boolean;
  /** Set when the 3-minute handoff-drive timeout parks this job with its tab
   * intentionally preserved (the tab was sitting on a recognized
   * authentication page, so closing it would destroy a half-completed
   * SSO/2FA form). The governor slot is released at the same moment
   * (parkHandoffForManual), which otherwise leaves `auth_pending` +
   * `tab_id >= 0` indistinguishable from a job still actively driven and
   * mid-timeout. A service-worker restart cannot tell the two apart by
   * inference alone (that ambiguity is exactly what let a restart
   * re-consume this job's already-freed slot and re-arm a fresh timeout
   * indefinitely), so the startup restore scan in background.ts checks
   * this bit instead. Cleared the moment the job is driven again
   * (registerHandoffDrive) or the operator finishes authenticating in this
   * same tab without a fresh drive (the auth_pending -> awaiting_download
   * transition in the tab-update handler) — never left stale, or the job
   * would be skipped by every future restore forever. */
  parked_with_tab?: boolean;
  /** The job's surface that holds its institution claim binding, when the
   * job now drives a different tab: a sign-in that ended in a child tab the
   * article agent opened makes that child the landing, and claim reports keep
   * using this surface's binding. */
  claim_tab_id?: number;
  /** Legacy: set when this handoff's classify verdict was "login" and a
   * sibling tab already owned that institution's federated-login sign-in
   * (the pre-Slice-3 `federatedLoginOwners` mechanism, retired). No longer
   * written; retained only so a blob persisted before the cutover migrates
   * cleanly (`migratedState` always strips it on load). */
  waiting_for_session?: boolean;
  /** Legacy companion to `waiting_for_session`, above. No longer written. */
  waiting_for_session_key?: string | undefined;
  /** Legacy display hint for the retired waiting-for-session overlay. No
   * longer written; retained only for migration. */
  waiting_deadline?: number | undefined;
}
/** A short, browser-session lease over one provider's queued handoffs. The
 * owner token stays only in the service worker; session storage retains this
 * non-secret recovery record so a restarted worker observes the same park. */
export interface ProviderDrainLease {
  providerKey: string;
  expiresAt: number;
  parkedReason?: "challenge";
}

/** URL-free browser-tab materialization correlation. All identifiers are
 * daemon-minted opaque values; route URL material never crosses this boundary. */
export type MaterializationPhase =
  | "offered"
  | "claiming"
  | "claimed"
  | "bound"
  | "route_issued"
  | "navigating"
  | "navigated"
  | "failed";

export interface MaterializationCorrelation {
  job_id: string;
  candidate_id: string;
  materialization_kind: "browser_tab";
  candidate_expires_at: string;
  claim_id?: string;
  binding_id?: string;
  browser_holder_generation?: number;
  lease_until?: string;
  phase: MaterializationPhase;
  tab_id: number;
  route_issuance_ordinal?: number;
  /** Explicit crash/reconnect replay marker for an already-issued route. */
  route_replay_ordinal?: number;
  /** Stable idempotency key for one logical institutional navigation. */
  institutional_request_id?: string;
  /** Claim effect ordinal supplied to the first acquire for this request. */
  expected_effect_ordinal?: number;
  /** Daemon-committed effect ordinal returned with route authorization. */
  effect_ordinal?: number;
  /** Number of lost claim/bind responses in this bounded offer attempt. */
  retry_attempts?: number;
  /** Browser-local wake deadline for the next detached response-loss retry. */
  retry_after?: number;
}

/** A receipt survives cancellation of the job and its scaffold. No route URL
 * or authority to navigate belongs in this outbox. */
export type UnusedInstitutionalRoute = Required<Pick<MaterializationCorrelation,
  "claim_id" | "binding_id" | "tab_id" | "route_issuance_ordinal" | "effect_ordinal" | "institutional_request_id"
>>;

export type MaterializationEvent =
  | { type: "offer"; correlation: MaterializationCorrelation }
  | { type: "claiming" }
  | {
      type: "claimed";
      claim_id: string;
      binding_id: string;
      browser_holder_generation: number;
      lease_until: string;
    }
  | { type: "scaffolded"; tab_id: number }
  | { type: "reconcile_tab"; tab_id: number }
  | { type: "scaffold_lost" }
  | { type: "bound" }
  | {
      type: "route_prepared";
      institutional_request_id: string;
      expected_effect_ordinal: number;
      track_unused?: true;
    }
  | {
      type: "route_issued";
      route_issuance_ordinal: number;
      effect_ordinal: number;
      institutional_request_id: string;
    }
  | { type: "navigating" }
  | { type: "navigated" }
  | { type: "return_unused"; route: UnusedInstitutionalRoute }
  | { type: "unused"; route: UnusedInstitutionalRoute }
  | { type: "retry_route"; tab_id?: number }
  | { type: "retry_claim"; attempt: number; retry_after?: number }
  | { type: "retry_bind"; attempt: number; retry_after?: number }
  | { type: "retry_route_response"; attempt: number; retry_after?: number }
  | { type: "retry_navigated"; attempt: number; retry_after?: number }
  | { type: "failed" }
  /** The tab a navigated binding drove is gone. See reduceMaterialization. */
  | { type: "surface_lost"; tab_id: number; lost_at: string }
  | { type: "clear" };

export const MATERIALIZATION_ID_PATTERN = /^[A-Za-z0-9_-]{8,128}$/u;

const RFC3339 =
  /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/u;

function validMaterializationID(value: unknown): value is string {
  return typeof value === "string" && MATERIALIZATION_ID_PATTERN.test(value);
}

function validRFC3339(value: unknown): value is string {
  return (
    typeof value === "string" &&
    RFC3339.test(value) &&
    Number.isFinite(Date.parse(value))
  );
}

function validMaterializationCorrelation(
  value: unknown,
): value is MaterializationCorrelation {
  if (
    !isRecord(value) ||
    typeof value.job_id !== "string" ||
    !validMaterializationID(value.candidate_id) ||
    value.materialization_kind !== "browser_tab" ||
    !validRFC3339(value.candidate_expires_at) ||
    !MATERIALIZATION_PHASES.includes(value.phase as MaterializationPhase) ||
    !isFiniteNumber(value.tab_id) ||
    !Number.isSafeInteger(value.tab_id) ||
    value.tab_id < -1
  )
    return false;
  if (value.claim_id !== undefined && !validMaterializationID(value.claim_id))
    return false;
  if (
    value.binding_id !== undefined &&
    !validMaterializationID(value.binding_id)
  )
    return false;
  if (
    value.browser_holder_generation !== undefined &&
    (!isFiniteNumber(value.browser_holder_generation) ||
      !Number.isSafeInteger(value.browser_holder_generation) ||
      value.browser_holder_generation < 1)
  )
    return false;
  if (value.lease_until !== undefined && !validRFC3339(value.lease_until))
    return false;
  if (
    value.route_issuance_ordinal !== undefined &&
    (!isFiniteNumber(value.route_issuance_ordinal) ||
      !Number.isSafeInteger(value.route_issuance_ordinal) ||
      value.route_issuance_ordinal < 1)
  )
    return false;
  if (
    value.route_replay_ordinal !== undefined &&
    (!isFiniteNumber(value.route_replay_ordinal) ||
      !Number.isSafeInteger(value.route_replay_ordinal) ||
      value.route_replay_ordinal < 1)
  )
    return false;
  if (
    value.institutional_request_id !== undefined &&
    !validMaterializationID(value.institutional_request_id)
  )
    return false;
  if (
    value.expected_effect_ordinal !== undefined &&
    (!isFiniteNumber(value.expected_effect_ordinal) ||
      !Number.isSafeInteger(value.expected_effect_ordinal) ||
      value.expected_effect_ordinal < 0)
  )
    return false;
  if (
    value.effect_ordinal !== undefined &&
    (!isFiniteNumber(value.effect_ordinal) ||
      !Number.isSafeInteger(value.effect_ordinal) ||
      value.effect_ordinal < 1)
  )
    return false;
  if (
    value.retry_attempts !== undefined &&
    (!isFiniteNumber(value.retry_attempts) ||
      !Number.isSafeInteger(value.retry_attempts) ||
      value.retry_attempts < 0)
  )
    return false;
  if (
    value.retry_after !== undefined &&
    (!isFiniteNumber(value.retry_after) || value.retry_after < 0)
  )
    return false;
  return true;
}

const MATERIALIZATION_PHASES: readonly MaterializationPhase[] = [
  "offered",
  "claiming",
  "claimed",
  "bound",
  "route_issued",
  "navigating",
  "navigated",
  "failed",
];

const MATERIALIZATION_TRANSITIONS: Readonly<
  Record<MaterializationEvent["type"], readonly MaterializationPhase[]>
> = {
  offer: [],
  claiming: ["offered", "failed"],
  claimed: ["claiming"],
  scaffolded: ["claimed"],
  reconcile_tab: [
    "offered",
    "claiming",
    "claimed",
    "bound",
    "route_issued",
    "navigating",
    "navigated",
    "failed",
  ],
  scaffold_lost: ["bound", "route_issued", "navigating"],
  bound: ["claimed"],
  route_prepared: ["bound"],
  route_issued: ["bound"],
  navigating: ["route_issued"],
  navigated: ["navigating", "navigated"],
  return_unused: ["route_issued", "navigating"],
  unused: ["bound", "route_issued"],
  retry_route: ["route_issued", "navigating", "failed"],
  retry_claim: ["offered", "claiming", "failed"],
  retry_bind: ["claimed", "bound"],
  retry_route_response: ["bound"],
  retry_navigated: ["navigating"],
  failed: [
    "offered",
    "claiming",
    "claimed",
    "bound",
    "route_issued",
    "navigating",
  ],
  surface_lost: ["navigated"],
  clear: MATERIALIZATION_PHASES,
};

/** Focused reducer for one URL-free materialization correlation. Invalid or
 * out-of-order events are no-ops, making duplicate and stale callbacks safe. */
export function reduceMaterialization(
  store: StoreShape,
  jobID: string,
  event: MaterializationEvent,
): StoreShape {
  const current = store.materializations?.[jobID];
  if (event.type === "offer") {
    const incoming = event.correlation;
    if (incoming.job_id !== jobID || !validMaterializationCorrelation(incoming))
      return store;
    if (current !== undefined) {
      if (current.candidate_id === incoming.candidate_id) {
        const currentExpiry = Date.parse(current.candidate_expires_at);
        const incomingExpiry = Date.parse(incoming.candidate_expires_at);
        if (!Number.isFinite(incomingExpiry) || incomingExpiry <= currentExpiry)
          return store;
        const refreshed: MaterializationCorrelation = {
          ...current,
          candidate_expires_at: incoming.candidate_expires_at,
        };
        // A pre-claim re-offer is a fresh daemon lease and may claim again,
        // even when the prior attempt was still marked claiming.
        if (
          current.binding_id === undefined &&
          (current.phase === "failed" || current.phase === "claiming")
        ) {
          refreshed.phase = "offered";
          refreshed.tab_id = -1;
          delete refreshed.retry_attempts;
          delete refreshed.retry_after;
        }
        return {
          ...store,
          materializations: {
            ...(store.materializations ?? {}),
            [jobID]: refreshed,
          },
        };
      }
      return {
        ...store,
        materializations: {
          ...(store.materializations ?? {}),
          [jobID]: { ...incoming },
        },
      };
    }
    return {
      ...store,
      materializations: {
        ...(store.materializations ?? {}),
        [jobID]: { ...incoming },
      },
    };
  }
  if (
    current === undefined ||
    !MATERIALIZATION_TRANSITIONS[event.type].includes(current.phase)
  )
    return store;
  if (event.type === "clear") {
    const materializations = { ...(store.materializations ?? {}) };
    delete materializations[jobID];
    const activeJobs = store.activeJobs.map((job) =>
      job.job_id === jobID && job.tab_id === current.tab_id
        ? { ...job, tab_id: -1 }
        : job,
    );
    if (Object.keys(materializations).length === 0) {
      const next = { ...store, activeJobs };
      delete next.materializations;
      return next;
    }
    return { ...store, activeJobs, materializations };
  }
  if (event.type === "surface_lost") {
    // A navigated binding is spent once its tab is gone: the daemon abandons
    // or settles its claim, and papio never navigates one attempt twice. Kept
    // as it was, the correlation read every later offer of the same candidate
    // as a lease refresh and handed the dead tab id back to the job. Measured
    // live 2026-09-24: eight papers whose sign-in tabs timed out showed Focus
    // with no tab, and neither the paced drive nor `papio actions open` could
    // produce a surface. What survives is the candidate identity, so the
    // operator's Open still asks the daemon's claim arbitration. The expiry
    // becomes the loss time: the offer this correlation answered is used up,
    // so only a fresh daemon offer (always a later expiry) claims again, and a
    // reconnect or wake cannot build a surface the daemon did not offer.
    if (current.tab_id !== event.tab_id || !validRFC3339(event.lost_at)) return store;
    const lostAt = Date.parse(event.lost_at);
    const retired: MaterializationCorrelation = {
      job_id: current.job_id,
      candidate_id: current.candidate_id,
      materialization_kind: current.materialization_kind,
      candidate_expires_at:
        lostAt < Date.parse(current.candidate_expires_at)
          ? event.lost_at
          : current.candidate_expires_at,
      phase: "failed",
      tab_id: -1,
    };
    return {
      ...store,
      materializations: { ...(store.materializations ?? {}), [jobID]: retired },
      activeJobs: store.activeJobs.map((job) =>
        job.job_id === jobID && job.tab_id === current.tab_id
          ? { ...job, tab_id: -1 }
          : job,
      ),
    };
  }
  let next: MaterializationCorrelation = { ...current };
  switch (event.type) {
    case "claiming":
      next.phase = "claiming";
      break;
    case "claimed":
      if (
        !validMaterializationID(event.claim_id) ||
        !validMaterializationID(event.binding_id) ||
        !Number.isInteger(event.browser_holder_generation) ||
        event.browser_holder_generation < 1 ||
        !validRFC3339(event.lease_until)
      )
        return store;
      next = {
        ...next,
        claim_id: event.claim_id,
        binding_id: event.binding_id,
        browser_holder_generation: event.browser_holder_generation,
        lease_until: event.lease_until,
        phase: "claimed",
      };
      delete next.institutional_request_id;
      delete next.expected_effect_ordinal;
      delete next.effect_ordinal;
      delete next.retry_after;
      delete next.retry_attempts;
      break;
    case "scaffolded":
      if (!Number.isInteger(event.tab_id) || event.tab_id < 0) return store;
      next.tab_id = event.tab_id;
      break;
    case "reconcile_tab":
      // An issued permit names its original tab, even if a duplicate
      // scaffold for the binding appears on the next handshake.
      if (current.phase === "route_issued" || store.unusedInstitutionalRoutes?.[jobID] ||
          !Number.isInteger(event.tab_id) || event.tab_id < 0) return store;
      next.tab_id = event.tab_id;
      break;
    case "scaffold_lost":
      next.tab_id = -1;
      next.phase = "claimed";
      delete next.route_replay_ordinal;
      break;
    case "bound":
      next.phase = "bound";
      delete next.retry_after;
      delete next.retry_attempts;
      break;
    case "route_prepared": {
      if (
        store.unusedInstitutionalRoutes?.[jobID] ||
        !validMaterializationID(event.institutional_request_id) ||
        !Number.isSafeInteger(event.expected_effect_ordinal) ||
        event.expected_effect_ordinal < 0
      )
        return store;
      next.institutional_request_id = event.institutional_request_id;
      next.expected_effect_ordinal = event.expected_effect_ordinal;
      // Write ahead of the native call. If the worker dies here, only an
      // exact unused result can confirm that the daemon spent these ordinals.
      if (event.track_unused) {
        const routeOrdinal = (current.route_issuance_ordinal ?? 0) + 1;
        const effectOrdinal = event.expected_effect_ordinal + 1;
        if (!current.claim_id || !current.binding_id || current.tab_id < 0 ||
            current.route_replay_ordinal !== undefined ||
            event.expected_effect_ordinal !== (current.effect_ordinal ?? 0) ||
            !Number.isSafeInteger(routeOrdinal) || !Number.isSafeInteger(effectOrdinal)) return store;
        store = {
          ...store,
          unusedInstitutionalRoutes: {
            ...store.unusedInstitutionalRoutes,
            [jobID]: {
              claim_id: current.claim_id, binding_id: current.binding_id, tab_id: current.tab_id,
              institutional_request_id: event.institutional_request_id,
              route_issuance_ordinal: routeOrdinal, effect_ordinal: effectOrdinal,
            },
          },
        };
      }
      break;
    }
    case "route_issued": {
      if (
        !Number.isInteger(event.route_issuance_ordinal) ||
        event.route_issuance_ordinal < 1 ||
        !Number.isInteger(event.effect_ordinal) ||
        event.effect_ordinal < 1 ||
        !validMaterializationID(event.institutional_request_id) ||
        next.institutional_request_id !== event.institutional_request_id ||
        next.expected_effect_ordinal === undefined ||
        event.effect_ordinal !== next.expected_effect_ordinal + 1
      )
        return store;
      const replaying =
        next.route_replay_ordinal === event.route_issuance_ordinal;
      if (
        next.route_issuance_ordinal !== undefined &&
        (event.route_issuance_ordinal < next.route_issuance_ordinal ||
          (event.route_issuance_ordinal === next.route_issuance_ordinal &&
            !replaying))
      )
        return store;
      next.route_issuance_ordinal = event.route_issuance_ordinal;
      next.effect_ordinal = event.effect_ordinal;
      delete next.route_replay_ordinal;
      next.phase = "route_issued";
      break;
    }
    case "return_unused":
    case "unused": {
      const route = event.route;
      if (current.claim_id !== route.claim_id || current.binding_id !== route.binding_id ||
          current.tab_id !== route.tab_id || current.institutional_request_id !== route.institutional_request_id) return store;
      if (current.phase === "bound") {
        if (store.unusedInstitutionalRoutes?.[jobID] !== route || current.route_replay_ordinal !== undefined ||
            current.expected_effect_ordinal !== (current.effect_ordinal ?? 0) ||
            route.effect_ordinal !== (current.effect_ordinal ?? 0) + 1 ||
            route.route_issuance_ordinal !== (current.route_issuance_ordinal ?? 0) + 1) return store;
        next.route_issuance_ordinal = route.route_issuance_ordinal;
        next.effect_ordinal = route.effect_ordinal;
      } else if (current.route_issuance_ordinal !== route.route_issuance_ordinal ||
                 current.effect_ordinal !== route.effect_ordinal) return store;
      // A final fence can fail during the navigating save. Recovery must
      // never mistake that write for a dispatched navigation.
      next.phase = event.type === "return_unused" ? "route_issued" : "bound";
      if (event.type === "unused") {
        // The daemon consumed both ordinals. Only the request key retires.
        delete next.institutional_request_id;
        delete next.expected_effect_ordinal;
        delete next.route_replay_ordinal;
        delete next.retry_attempts;
        delete next.retry_after;
      }
      break;
    }
    case "navigating":
      next.phase = "navigating";
      break;
    case "navigated":
      next.phase = "navigated";
      break;
    case "retry_route":
      if (event.tab_id !== undefined) {
        if (!Number.isInteger(event.tab_id) || event.tab_id < 0) return store;
        next.tab_id = event.tab_id;
      }
      if (
        (current.phase === "route_issued" || current.phase === "navigating") &&
        next.route_issuance_ordinal !== undefined
      ) {
        next.route_replay_ordinal = next.route_issuance_ordinal;
      }
      next.phase =
        next.binding_id === undefined
          ? "failed"
          : next.tab_id < 0
            ? "claimed"
            : "bound";
      break;
    case "retry_claim":
      if (!Number.isSafeInteger(event.attempt) || event.attempt < 0)
        return store;
      next.phase = "offered";
      next.tab_id = -1;
      delete next.claim_id;
      delete next.binding_id;
      delete next.browser_holder_generation;
      delete next.lease_until;
      delete next.route_issuance_ordinal;
      delete next.route_replay_ordinal;
      delete next.institutional_request_id;
      delete next.expected_effect_ordinal;
      delete next.effect_ordinal;
      next.retry_attempts = event.attempt;
      if (event.retry_after === undefined) delete next.retry_after;
      else next.retry_after = event.retry_after;
      break;
    case "retry_bind":
      if (!Number.isSafeInteger(event.attempt) || event.attempt < 0)
        return store;
      if (current.phase === "claimed") next.phase = "claimed";
      next.retry_attempts = event.attempt;
      if (event.retry_after === undefined) delete next.retry_after;
      else next.retry_after = event.retry_after;
      break;
    case "retry_route_response":
      if (!Number.isSafeInteger(event.attempt) || event.attempt < 0)
        return store;
      next.phase = "bound";
      next.retry_attempts = event.attempt;
      if (event.retry_after === undefined) delete next.retry_after;
      else next.retry_after = event.retry_after;
      break;
    case "retry_navigated":
      if (!Number.isSafeInteger(event.attempt) || event.attempt < 0)
        return store;
      next.phase = "navigating";
      next.retry_attempts = event.attempt;
      if (event.retry_after === undefined) delete next.retry_after;
      else next.retry_after = event.retry_after;
      break;
    case "failed":
      next.phase = "failed";
      break;
    default:
      return store;
  }
  const tabSync =
    event.type === "scaffolded" ||
    event.type === "reconcile_tab" ||
    event.type === "scaffold_lost" ||
    event.type === "retry_route" ||
    event.type === "retry_claim";
  // The issued route, not the offer or scaffold, clears a legacy queue
  // park. Do this before tabs.update: completion can beat its acknowledgement.
  // Reconciled navigation can repair the same stale queue flag after sleep.
  const navigationAuthorized =
    (event.type === "navigating" || event.type === "navigated") &&
    next.tab_id >= 0 &&
    next.route_issuance_ordinal !== undefined &&
    next.effect_ordinal !== undefined &&
    next.institutional_request_id !== undefined;
  const tabID = next.tab_id;
  return {
    ...store,
    materializations: { ...(store.materializations ?? {}), [jobID]: next },
    activeJobs: store.activeJobs.map((job) => {
      if (job.job_id !== jobID) return job;
      const boundJob = tabSync ? { ...job, tab_id: tabID } : job;
      // Retire the sign-in reservation in the same save as its receipt.
      if (event.type === "return_unused") return { ...boundJob, signin_route_at: undefined };
      if (navigationAuthorized && job.status === "queued")
        return { ...boundJob, status: "accepted", engagement_required: false };
      // `auth_pending` is the record that THIS surface met a sign-in wall, and
      // the next institutional landing reads as the return from it. Papio's own
      // route navigation starts the surface over, so a wall recorded before it
      // is not this journey's: a paper whose sign-in tab closed keeps
      // `auth_pending`, and its rebuilt tab's first resolver landing, before
      // the sign-in page, was reported as a return (measured live 2026-09-24).
      // Only `navigating` clears it: a reconcile re-applies `navigated` to a
      // surface that may still be on its wall.
      if (navigationAuthorized && event.type === "navigating" && job.status === "auth_pending") {
        const { auth_started_ms: _priorWall, ...restarted } = boundJob;
        return { ...restarted, status: "accepted" };
      }
      return boundJob;
    }),
  };
}

export interface StoreShape {
  activeJobs: ActiveJob[];
  /** The one operator-initiated PDF delivery currently awaiting daemon
   * adoption. URL is worker-local and is not durable. */
  pendingDelivery?: PendingDelivery;
  /** Most recent auth return, retained as a display hint. */
  lastAuthReturnedAt?: number;
  /** Release-grade evidence by configured resolver origin. */
  authEvidenceByOrigin?: Record<string, number>;
  /** Configured resolver origin -> when a job of that institution last met a
   * sign-in page. While set, keep-alive evidence for the origin does not
   * waive the operator-presence gate; a tracked entitled landing clears it,
   * and it lapses SIGN_IN_WALL_TTL_MS after it was set. */
  signInWallsByOrigin?: Record<string, number>;
  /** Per-job authentication attempt counts. */
  authAttempts?: Record<string, number>;
  /** Per-provider drain leases keyed by canonical provider host. */
  providerDrainLeases?: Record<string, ProviderDrainLease>;
  /** Session-scoped work window and tab-group ids. */
  workWindowID?: number;
  handoffGroupID?: number;
  /** Native-daemon connection and capability data from hello_ack. */
  connectionStatus?: DaemonConnectionStatus;
  daemonVersion?: string | null;
  daemonUpdateHint?: boolean;
  daemonFeatures?: string[];
  /** Configured resolver origins, normalized to origins during migration. */
  resolverOrigins?: string[];
  /** Provider hosts currently blocked by browser access. */
  blockedProviderHosts?: string[];
  /** Provider-host security-check cooldowns. */
  challengeCooldowns?: Record<string, number>;
  /** URL-free daemon claim/binding ledger for explicit browser-tab
   * materialization. Response URLs are intentionally absent. */
  materializations?: Record<string, MaterializationCorrelation>;
  /** Exact undispatched requests by job, including jobs since cancelled. */
  unusedInstitutionalRoutes?: Record<string, UnusedInstitutionalRoute>;
  /** URL-free terms effect correlations. No URL, path, or provider text is
   * persisted; only opaque daemon-minted IDs and the deterministic authority
   * digest survive restart. */
  termsEffects?: Record<string, TermsEffectCorrelation>;
  /** Tab id -> job id for a tab an armed handoff tab opened, so the signed
   * viewer arming survives a suspended worker or event page. Only jobs still
   * active are kept; a closed tab's entry is removed. */
  viewerChildTabs?: Record<string, string>;
}

/** Async key/value seam. The real implementation wraps chrome.storage; tests
 * inject an in-memory fake. */
export interface StateBackend {
  load(): Promise<StoreShape>;
  save(store: StoreShape): Promise<void>;
}

export function emptyStore(): StoreShape {
  return {
    activeJobs: [],
    connectionStatus: "disconnected",
    daemonVersion: null,
    daemonUpdateHint: false,
    daemonFeatures: [],
  };
}

export function findByJob(
  store: StoreShape,
  jobID: string,
): ActiveJob | undefined {
  return store.activeJobs.find((j) => j.job_id === jobID);
}

export function findByTab(
  store: StoreShape,
  tabID: number,
): ActiveJob | undefined {
  return store.activeJobs.find((j) => j.tab_id === tabID);
}

/** Insert or replace a job by `job_id`. */
export function upsertJob(store: StoreShape, job: ActiveJob): StoreShape {
  const activeJobs = store.activeJobs.filter((j) => j.job_id !== job.job_id);
  activeJobs.push(job);
  return { ...store, activeJobs };
}

export function removeJob(store: StoreShape, jobID: string): StoreShape {
  return {
    ...store,
    activeJobs: store.activeJobs.filter((j) => j.job_id !== jobID),
  };
}

/** Return a new store with the named job patched. No-op if the job is gone. */
export function patchJob(
  store: StoreShape,
  jobID: string,
  patch: Partial<Omit<ActiveJob, "job_id">>,
): StoreShape {
  return {
    ...store,
    activeJobs: store.activeJobs.map((j) =>
      j.job_id === jobID ? { ...j, ...patch } : j,
    ),
  };
}
/** Atomically reserve the one download initiation allowed for a job.
 * Callers apply this transform synchronously inside their state transaction;
 * a competing classification therefore observes the monotone latch instead
 * of racing on an older snapshot. */
export function claimJobDownloadInitiated(
  store: StoreShape,
  jobID: string,
): { store: StoreShape; claimed: boolean } {
  const job = findByJob(store, jobID);
  if (job === undefined || job.download_initiated === true)
    return { store, claimed: false };
  return {
    store: patchJob(store, jobID, { download_initiated: true }),
    claimed: true,
  };
}

export function startPendingDelivery(
  store: StoreShape,
  delivery: PendingDelivery,
): StoreShape {
  return {
    ...store,
    pendingDelivery: { ...delivery, status: delivery.status ?? "sending" },
  };
}

/** Patch only the currently tracked delivery; a late download event from an
 * older job must not overwrite a newer operator action. */
export function updatePendingDelivery(
  store: StoreShape,
  jobID: string,
  patch: Partial<Omit<PendingDelivery, "job_id">>,
): StoreShape {
  const current = store.pendingDelivery;
  if (current === undefined || current.job_id !== jobID) return store;
  return { ...store, pendingDelivery: { ...current, ...patch } };
}

export function clearPendingDelivery(
  store: StoreShape,
  jobID?: string,
): StoreShape {
  if (
    store.pendingDelivery === undefined ||
    (jobID !== undefined && store.pendingDelivery.job_id !== jobID)
  )
    return store;
  const next = { ...store };
  delete next.pendingDelivery;
  return next;
}

/** Version of the durable managed-state shape. The storage key predates this
 * field, so version 1 means the unversioned `papio_state_v1` blob. Version 3
 * added the URL-free explicit materialization correlation ledger; version 4
 * adds the URL-free operator-selected manual-delivery target; version 5 adds
 * the URL-free terms effect correlation ledger; version 6 drops that pin and
 * binds the one restart-surviving `waiting_manual` continuation to its exact
 * page identity; version 7 (Slice 3 of dev/adr/0028-surface-lifecycle-ownership.md) drops the
 * `federatedLoginOwners` cross-job claim map and its per-job
 * `waiting_for_session`/`waiting_for_session_key`/`waiting_deadline`
 * markers; version 8 adds a configured bare institution origin to active
 * jobs, without retaining the worker-local offer URL; version 9 adds a closed
 * native-download recovery receipt that never restores dispatch authority. */
export const MANAGED_STATE_VERSION = 9;
export const STORAGE_KEY = "papio_state_v1";
type UnknownRecord = Record<string, unknown>;

function isRecord(value: unknown): value is UnknownRecord {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}
function safeHost(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const host = value.trim().toLowerCase();
  if (host.length === 0 || host.length > 253) return undefined;
  const labels = host.split(".");
  if (
    labels.some(
      (label) =>
        label.length === 0 ||
        label.length > 63 ||
        !/^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/.test(label),
    )
  )
    return undefined;
  return host;
}

/** A single DNS name, never a match pattern, URL, or numeric address. URL
 * parsing alone accepts "*" as a hostname and rewrites some numeric names. */
export function publisherHost(value: string): string | undefined {
  const host = safeHost(value);
  if (!host || !/\.[a-z][a-z0-9-]*$/.test(host)) return undefined;
  try {
    return new URL(`https://${host}/`).hostname === host ? host : undefined;
  } catch {
    return undefined;
  }
}

/** True when a string is an address rather than a name. Shared with the wire
 * boundary in `background.ts`: a field the daemon persists must not be weaker
 * than the same field on disk. Detects a scheme or a protocol-relative prefix,
 * so a bare `host/path` string is NOT url-like by this test. */
export function isURLLike(value: string): boolean {
  const trimmed = value.trim();
  return (
    /^(?:https?|ftp|chrome|moz-extension|file|papio):/i.test(trimmed) ||
    /^(?:[a-z][a-z\d+.-]*:)?\/\//i.test(trimmed)
  );
}

function safeOrigin(value: unknown): string | undefined {
  if (typeof value !== "string" || value.trim() === "") return undefined;
  try {
    const parsed = new URL(value);
    if (
      (parsed.protocol !== "https:" && parsed.protocol !== "http:") ||
      parsed.pathname !== "/" ||
      parsed.search !== "" ||
      parsed.hash !== ""
    )
      return undefined;
    return parsed.origin;
  } catch {
    return undefined;
  }
}

function forbiddenPersistedKey(key: string): boolean {
  const normalized = key.replace(/[-_]/g, "").toLowerCase();
  const globalTermsAuthority =
    normalized !== "needstermsconsent" &&
    normalized.includes("terms") &&
    (normalized.includes("consent") ||
      normalized.includes("accept") ||
      normalized.includes("authority"));
  return (
    normalized.includes("url") ||
    globalTermsAuthority ||
    normalized.includes("claim") ||
    normalized.includes("authkey") ||
    normalized.includes("authhash") ||
    normalized.includes("authdigest") ||
    normalized.includes("institutionhash")
  );
}

const TERMS_EFFECT_ID = /^[A-Za-z0-9_-]{8,128}$/u;
const AUTHORITY_DIGEST_RE = /^[0-9a-f]{64}$/u;

function validTermsEffectCorrelation(
  value: unknown,
): value is TermsEffectCorrelation {
  if (
    !isRecord(value) ||
    typeof value.job_id !== "string" ||
    !TERMS_EFFECT_ID.test(value.job_id) ||
    typeof value.permit_id !== "string" ||
    !TERMS_EFFECT_ID.test(value.permit_id) ||
    typeof value.terms_occurrence_id !== "string" ||
    !TERMS_EFFECT_ID.test(value.terms_occurrence_id) ||
    typeof value.authority_digest !== "string" ||
    !AUTHORITY_DIGEST_RE.test(value.authority_digest) ||
    typeof value.dispatched !== "boolean" ||
    typeof value.acknowledged !== "boolean" ||
    (value.result_outcome !== undefined &&
      value.result_outcome !== "accepted" &&
      value.result_outcome !== "not_dispatched")
  )
    return false;
  return true;
}

function migratedTermsEffects(
  value: unknown,
): Record<string, TermsEffectCorrelation> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, TermsEffectCorrelation> = {};
  for (const [jobID, candidate] of Object.entries(value)) {
    if (
      !validTermsEffectCorrelation(candidate) ||
      (candidate as TermsEffectCorrelation).job_id !== jobID
    )
      continue;
    const correlation: TermsEffectCorrelation = {
      job_id: candidate.job_id,
      permit_id: candidate.permit_id,
      terms_occurrence_id: candidate.terms_occurrence_id,
      authority_digest: candidate.authority_digest,
      dispatched: candidate.dispatched,
      acknowledged: candidate.acknowledged,
    };
    if (candidate.result_outcome !== undefined)
      correlation.result_outcome = candidate.result_outcome;
    out[jobID] = correlation;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}
/** Copy legacy data while dropping URL-bearing and authority-bearing leaves.
 * This is deliberately recursive: old worker versions added fields over time,
 * and an unknown nested URL must never become durable merely because its parent
 * was known. */
function scrubValue(value: unknown, key = ""): unknown {
  if (forbiddenPersistedKey(key)) return undefined;
  if (typeof value === "string") return isURLLike(value) ? undefined : value;
  if (Array.isArray(value)) {
    return value
      .map((item) => scrubValue(item))
      .filter((item) => item !== undefined);
  }
  if (!isRecord(value)) return value;
  const out: UnknownRecord = {};
  for (const [childKey, childValue] of Object.entries(value)) {
    const scrubbed = scrubValue(childValue, childKey);
    if (scrubbed !== undefined) out[childKey] = scrubbed;
  }
  return out;
}

function scrubRecord(value: unknown): UnknownRecord | undefined {
  const scrubbed = scrubValue(value);
  return isRecord(scrubbed) ? scrubbed : undefined;
}
const JOB_STATUSES: readonly JobStatus[] = [
  "offered",
  "queued",
  "accepted",
  "auth_pending",
  "awaiting_download",
];
const DELIVERY_STATUSES: readonly PendingDeliveryStatus[] = [
  "sending",
  "waiting_manual",
  "downloaded",
  "failed",
  "adopted",
];

function validActiveJob(value: unknown): value is ActiveJob {
  if (
    !isRecord(value) ||
    typeof value.job_id !== "string" ||
    typeof value.tab_id !== "number" ||
    !Number.isInteger(value.tab_id) ||
    !isFiniteNumber(value.offered_at) ||
    !isFiniteNumber(value.expires_at) ||
    typeof value.status !== "string" ||
    !JOB_STATUSES.includes(value.status as JobStatus) ||
    !Array.isArray(value.provider_hosts)
  )
    return false;
  const providerHosts: unknown[] = value.provider_hosts;
  return providerHosts.every((host) => safeHost(host) !== undefined);
}
function migratedDriveEpoch(value: unknown): ProviderDriveEpoch | undefined {
  if (
    !isRecord(value) ||
    typeof value.drive_attempt_id !== "string" ||
    isURLLike(value.drive_attempt_id)
  ) {
    return undefined;
  }
  const ordinal = value.ordinal;
  const strategy = value.strategy;
  const attemptCount = value.attempt_count;
  if (
    !isFiniteNumber(ordinal) ||
    !Number.isInteger(ordinal) ||
    (strategy !== "direct" && strategy !== "generic") ||
    !isFiniteNumber(attemptCount) ||
    !Number.isInteger(attemptCount)
  )
    return undefined;
  const epoch: ProviderDriveEpoch = {
    drive_attempt_id: value.drive_attempt_id,
    ordinal,
    strategy,
    attempt_count: attemptCount,
  };
  if (
    typeof value.route_revision === "string" &&
    !isURLLike(value.route_revision)
  ) {
    epoch.route_revision = value.route_revision;
  }
  if (typeof value.revision === "string" && !isURLLike(value.revision))
    epoch.revision = value.revision;
  if (typeof value.strategy_id === "string" && !isURLLike(value.strategy_id))
    epoch.strategy_id = value.strategy_id;
  const inFlightDownloadID = value.in_flight_download_id;
  if (
    isFiniteNumber(inFlightDownloadID) &&
    Number.isInteger(inFlightDownloadID)
  ) {
    epoch.in_flight_download_id = inFlightDownloadID;
  }
  return epoch;
}
function migratedJob(value: ActiveJob): ActiveJob {
  const scrubbed = scrubRecord(value) ?? {};
  const migrated: ActiveJob = {
    ...scrubbed,
    job_id: value.job_id,
    tab_id: value.tab_id,
    offered_at: value.offered_at,
    expires_at: value.expires_at,
    status: value.status,
    provider_hosts: value.provider_hosts
      .map(safeHost)
      .filter((host): host is string => host !== undefined),
  };
  const raw = value as unknown as UnknownRecord;
  delete migrated.institution_claim_key;
  delete migrated.waiting_for_session_key;
  delete migrated.direct_envelope;
  // Retired helper-save latch; an old persisted job may still carry it.
  delete (migrated as unknown as UnknownRecord).native_viewer_save;
  delete migrated.native_download;
  const nativeDownload = migrateNativeDownloadRecovery(raw.native_download);
  if (nativeDownload !== undefined) migrated.native_download = nativeDownload;
  const proxy = safeOrigin(raw.ezproxy_origin);
  delete migrated.ezproxy_origin;
  if (proxy?.startsWith("https://") && migrated.provider_hosts.includes(new URL(proxy).hostname))
    migrated.ezproxy_origin = proxy;
  const institutionOrigin = safeOrigin(raw.institution_origin);
  delete (migrated as unknown as UnknownRecord).institution_origin;
  if (
    institutionOrigin !== undefined &&
    institutionOrigin.startsWith("https://")
  ) {
    migrated.institution_origin = institutionOrigin;
  }
  // The pin the picker replaced. A blob persisted before the cutover still
  // carries it through the spread above, and it must not survive as untyped
  // ambient delivery authority. Only the pin justified a non-handoff
  // `awaiting_download` tab; without it that tab_id is unscoped residue that
  // can claim a later unrelated download via `findByTab` / `correlate`.
  // Handoff-driven jobs keep their tab_id (governor, parked_with_tab,
  // daemon-issued drive epochs) — that correlation is daemon-scoped, not
  // pin-scoped.
  const wasPinned = raw.manual_delivery_target === true;
  delete (migrated as unknown as UnknownRecord).manual_delivery_target;
  if (wasPinned) {
    // Strip the residue only the pin justified: a tab opened for a manual
    // viewer download, with no daemon drive behind it. Otherwise the tab_id
    // survived exactly to catch the viewer's Download click as `findByTab`
    // ambient authority — with the pin gone there's no visible state to
    // explain that claim, and a later unrelated PDF in the same tab would be
    // mis-attributed.
    const hasDaemonDrive =
      raw.drive_epoch !== undefined ||
      raw.generic_drive_epoch !== undefined ||
      raw.parked_with_tab === true ||
      raw.handoffAckPending === true ||
      raw.engagement_required === true ||
      raw.direct_terminal === true ||
      raw.generic_terminal === true;
    if (!hasDaemonDrive) {
      // Return to a pickable state: clear the inert awaiting_download park
      // so the candidate picker can see this job again. Leave tab_id alone
      // for `accepted` or other transient statuses — only the pin parked
      // this job in awaiting_download.
      if (migrated.status === "awaiting_download") {
        migrated.status = "accepted";
      }
      (migrated as unknown as UnknownRecord).tab_id = -1;
    }
  }
  if (isFiniteNumber(value.auth_started_ms))
    migrated.auth_started_ms = value.auth_started_ms;
  if (isFiniteNumber(value.federated_login_routed_ms))
    migrated.federated_login_routed_ms = value.federated_login_routed_ms;
  const landingRecheckCount = value.landing_recheck_count;
  if (
    isFiniteNumber(landingRecheckCount) &&
    Number.isInteger(landingRecheckCount) &&
    landingRecheckCount >= 0
  )
    migrated.landing_recheck_count = landingRecheckCount;
  if (isFiniteNumber(value.landing_rechecked_ms))
    migrated.landing_rechecked_ms = value.landing_rechecked_ms;
  if (value.primo_followed === true) migrated.primo_followed = true;
  if (value.alma_followed === true) migrated.alma_followed = true;
  const expectedRaw = value.expected;
  if (isRecord(expectedRaw)) {
    const expected: NonNullable<ActiveJob["expected"]> = {};
    if (typeof expectedRaw.title === "string" && !isURLLike(expectedRaw.title))
      expected.title = expectedRaw.title;
    if (typeof expectedRaw.doi === "string" && !isURLLike(expectedRaw.doi))
      expected.doi = expectedRaw.doi;
    if (Object.keys(expected).length > 0) migrated.expected = expected;
  }
  if (typeof value.requires_auth === "boolean")
    migrated.requires_auth = value.requires_auth;
  if (typeof value.direct_terminal === "boolean")
    migrated.direct_terminal = value.direct_terminal;
  const driveEpoch = migratedDriveEpoch(value.drive_epoch);
  if (driveEpoch !== undefined) migrated.drive_epoch = driveEpoch;
  delete migrated.generic_drive_epoch;
  const genericDriveEpoch = migratedDriveEpoch(value.generic_drive_epoch);
  if (genericDriveEpoch?.strategy === "generic")
    migrated.generic_drive_epoch = genericDriveEpoch;
  const envelopeRaw = value.direct_envelope;
  if (isRecord(envelopeRaw)) {
    const allowedOrigin = safeOrigin(envelopeRaw.allowed_origin);
    const pathFamily = envelopeRaw.path_family;
    const expectedIdentifier = envelopeRaw.expected_identifier;
    if (
      allowedOrigin !== undefined &&
      typeof pathFamily === "string" &&
      !isURLLike(pathFamily) &&
      typeof expectedIdentifier === "string" &&
      !isURLLike(expectedIdentifier)
    ) {
      migrated.direct_envelope = {
        allowed_origin: allowedOrigin,
        path_family: pathFamily,
        expected_identifier: expectedIdentifier,
      };
    }
  }
  const genericAttemptedStrategies = value.generic_attempted_strategies;
  if (Array.isArray(genericAttemptedStrategies)) {
    const strategies: unknown[] = genericAttemptedStrategies;
    migrated.generic_attempted_strategies = strategies.filter(
      (strategy): strategy is string =>
        typeof strategy === "string" && !isURLLike(strategy),
    );
  }
  if (isFiniteNumber(value.generic_positive_attempts))
    migrated.generic_positive_attempts = value.generic_positive_attempts;
  if (typeof value.generic_terminal === "boolean")
    migrated.generic_terminal = value.generic_terminal;
  if (typeof value.generic_deferred === "boolean")
    migrated.generic_deferred = value.generic_deferred;
  if (typeof value.engagement_required === "boolean")
    migrated.engagement_required = value.engagement_required;
  if (typeof value.fresh_handoff === "boolean")
    migrated.fresh_handoff = value.fresh_handoff;
  if (value.claim_identity_known === true) migrated.claim_identity_known = true;
  if (value.manual_delivery_required === true) {
    migrated.manual_delivery_required = true;
    const viewer = value.manual_viewer_tab_id;
    if (typeof viewer === "number" && Number.isInteger(viewer) && viewer >= 0)
      migrated.manual_viewer_tab_id = viewer;
  }
  if (typeof value.download_initiated === "boolean")
    migrated.download_initiated = value.download_initiated;
  const unknownCount = value.unknown_count;
  if (isFiniteNumber(unknownCount) && Number.isInteger(unknownCount))
    migrated.unknown_count = unknownCount;
  if (isFiniteNumber(value.last_unknown_ms))
    migrated.last_unknown_ms = value.last_unknown_ms;
  if (typeof value.needs_terms_consent === "boolean")
    migrated.needs_terms_consent = value.needs_terms_consent;
  const blockedProviderHost = safeHost(value.blocked_provider_host);
  if (blockedProviderHost !== undefined)
    migrated.blocked_provider_host = blockedProviderHost;
  if (typeof value.challenge_blocked === "boolean")
    migrated.challenge_blocked = value.challenge_blocked;
  const challengeHost = safeHost(value.challenge_host);
  if (challengeHost !== undefined) migrated.challenge_host = challengeHost;
  if (
    value.challenge_kind === "cloudflare" ||
    value.challenge_kind === "redirect_loop"
  ) {
    migrated.challenge_kind = value.challenge_kind;
  }
  if (isFiniteNumber(value.challenge_blocked_at))
    migrated.challenge_blocked_at = value.challenge_blocked_at;
  if (typeof value.claim_tab_id === "number" && Number.isInteger(value.claim_tab_id) && value.claim_tab_id >= 0)
    migrated.claim_tab_id = value.claim_tab_id;
  if (typeof value.handoffAckPending === "boolean")
    migrated.handoffAckPending = value.handoffAckPending;
  const droppedWaitAuthority =
    raw.waiting_for_session === true ||
    raw.waiting_for_session_key !== undefined ||
    raw.institution_claim_key !== undefined;
  if (droppedWaitAuthority) {
    // These belonged to the retired federatedLoginOwners mechanism (Slice
    // 3) and are never carried forward; parked_with_tab/parked_at/
    // parked_reason are stripped alongside it only here, because the one
    // retired write path (parkHandoffWaitingForSession) always set
    // parked_with_tab together with waiting_for_session — an ordinary
    // handoff-timeout park (parkHandoffForManual) never sets the latter.
    const migratedRecord = migrated as unknown as UnknownRecord;
    for (const key of [
      "waiting_for_session",
      "waiting_since",
      "waiting_deadline",
      "waiting_reason",
      "waitingReason",
      "parked_with_tab",
      "parked_at",
      "parked_reason",
    ]) {
      delete migratedRecord[key];
    }
  } else if (typeof value.parked_with_tab === "boolean") {
    migrated.parked_with_tab = value.parked_with_tab;
  }
  return migrated;
}

function migratedPendingDelivery(value: unknown): PendingDelivery | undefined {
  if (
    !isRecord(value) ||
    typeof value.job_id !== "string" ||
    !isFiniteNumber(value.initiated_at)
  )
    return undefined;
  const migrated: PendingDelivery = {
    job_id: value.job_id,
    initiated_at: value.initiated_at,
  };
  if (
    typeof value.status === "string" &&
    DELIVERY_STATUSES.includes(value.status as PendingDeliveryStatus)
  ) {
    migrated.status = value.status as PendingDeliveryStatus;
  }
  const pageHost = safeHost(value.page_host);
  if (pageHost !== undefined) migrated.page_host = pageHost;
  if (typeof value.error === "string" && !isURLLike(value.error))
    migrated.error = value.error;
  if (
    value.session_evidence === "fresh_auth" ||
    value.session_evidence === "warm" ||
    value.session_evidence === "none"
  ) {
    migrated.session_evidence = value.session_evidence;
  }
  const pageIdentity = value.page_identity;
  if (isRecord(pageIdentity)) {
    const tabId = pageIdentity["tab_id"];
    const navSeq = pageIdentity["nav_seq"];
    const sourceURL = pageIdentity["source_url"];
    const documentId = pageIdentity["document_id"];
    if (
      typeof tabId === "number" &&
      Number.isInteger(tabId) &&
      tabId >= 0 &&
      typeof navSeq === "number" &&
      Number.isInteger(navSeq) &&
      navSeq >= 0 &&
      typeof sourceURL === "string" &&
      sourceURL.length > 0 &&
      sourceURL.length <= 4000
    ) {
      const pi: PageIdentity = {
        tab_id: tabId,
        nav_seq: navSeq,
        source_url: sourceURL,
        ...(typeof documentId === "string" && documentId.length > 0
          ? { document_id: documentId }
          : {}),
      };
      // Only waiting_manual continuations carry page identity; drop otherwise
      // so a stale non-manual record cannot borrow manual authority.
      if (migrated.status === "waiting_manual") migrated.page_identity = pi;
    }
  }
  // A legacy `waiting_manual` without page_identity was written before the
  // picker existed and cannot be revalidated against a page identity. It
  // must fail closed rather than silently correlate by stale tab. Mark it
  // failed so the job returns to a pickable state and the background's
  // adoption guard (`page_identity !== undefined`) rejects it.
  if (migrated.status === "waiting_manual" && migrated.page_identity === undefined) {
    migrated.status = "failed";
    migrated.error = "That download prompt expired — click Send this PDF again.";
  }
  return migrated;
}

function migratedOriginMap(value: unknown): Record<string, number> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, number> = {};
  for (const [origin, timestamp] of Object.entries(value)) {
    const normalized = safeOrigin(origin);
    if (normalized !== undefined && isFiniteNumber(timestamp))
      out[normalized] = timestamp;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

function migratedNumberMap(value: unknown): Record<string, number> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, number> = {};
  for (const [key, numberValue] of Object.entries(value)) {
    if (isFiniteNumber(numberValue)) out[key] = numberValue;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

/** Child tab id -> job id, kept only for integer tab ids and active jobs. */
function migratedViewerChildTabs(value: unknown, activeJobs: readonly ActiveJob[]): Record<string, string> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, string> = {};
  for (const [tabID, jobID] of Object.entries(value)) {
    if (/^\d{1,15}$/u.test(tabID) && typeof jobID === "string" && activeJobs.some((job) => job.job_id === jobID))
      out[tabID] = jobID;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

function migratedLeaseMap(
  value: unknown,
): Record<string, ProviderDrainLease> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, ProviderDrainLease> = {};
  for (const [key, candidate] of Object.entries(value)) {
    const providerKey = safeHost(key);
    if (
      !providerKey ||
      !isRecord(candidate) ||
      !isFiniteNumber(candidate.expiresAt)
    )
      continue;
    const lease: ProviderDrainLease = {
      providerKey,
      expiresAt: candidate.expiresAt,
    };
    if (candidate.parkedReason === "challenge")
      lease.parkedReason = "challenge";
    out[providerKey] = lease;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

function migratedCooldownMap(
  value: unknown,
): Record<string, number> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, number> = {};
  for (const [key, numberValue] of Object.entries(value)) {
    const host = safeHost(key);
    if (host !== undefined && isFiniteNumber(numberValue))
      out[host] = numberValue;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

function migratedMaterializations(
  value: unknown,
): Record<string, MaterializationCorrelation> | undefined {
  if (!isRecord(value)) return undefined;
  const out: Record<string, MaterializationCorrelation> = {};
  for (const [jobID, candidate] of Object.entries(value)) {
    if (
      !validMaterializationCorrelation(candidate) ||
      candidate.job_id !== jobID
    )
      continue;
    const correlation: MaterializationCorrelation = {
      job_id: candidate.job_id,
      candidate_id: candidate.candidate_id,
      materialization_kind: "browser_tab",
      candidate_expires_at: candidate.candidate_expires_at,
      phase: candidate.phase,
      tab_id: candidate.tab_id,
    };
    if (candidate.claim_id !== undefined)
      correlation.claim_id = candidate.claim_id;
    if (candidate.binding_id !== undefined)
      correlation.binding_id = candidate.binding_id;
    if (candidate.browser_holder_generation !== undefined) {
      correlation.browser_holder_generation =
        candidate.browser_holder_generation;
    }
    if (candidate.lease_until !== undefined)
      correlation.lease_until = candidate.lease_until;
    if (candidate.route_issuance_ordinal !== undefined) {
      correlation.route_issuance_ordinal = candidate.route_issuance_ordinal;
    }
    if (candidate.route_replay_ordinal !== undefined) {
      correlation.route_replay_ordinal = candidate.route_replay_ordinal;
    }
    if (candidate.institutional_request_id !== undefined) {
      correlation.institutional_request_id = candidate.institutional_request_id;
    }
    if (candidate.expected_effect_ordinal !== undefined) {
      correlation.expected_effect_ordinal = candidate.expected_effect_ordinal;
    }
    if (candidate.effect_ordinal !== undefined) {
      correlation.effect_ordinal = candidate.effect_ordinal;
    }
    if (candidate.retry_attempts !== undefined)
      correlation.retry_attempts = candidate.retry_attempts;
    if (candidate.retry_after !== undefined)
      correlation.retry_after = candidate.retry_after;
    out[jobID] = correlation;
  }
  return Object.keys(out).length === 0 ? undefined : out;
}

function migratedUnusedRoutes(value: unknown): StoreShape["unusedInstitutionalRoutes"] {
  if (!isRecord(value)) return undefined;
  const out: Record<string, UnusedInstitutionalRoute> = {};
  for (const [jobID, route] of Object.entries(value)) {
    if (!validMaterializationID(jobID) || !isRecord(route)) continue;
    const { claim_id, binding_id, tab_id, route_issuance_ordinal, effect_ordinal, institutional_request_id } = route;
    if (!validMaterializationID(claim_id) || !validMaterializationID(binding_id) ||
        !validMaterializationID(institutional_request_id) ||
        !isFiniteNumber(tab_id) || !Number.isSafeInteger(tab_id) || tab_id < 0 ||
        !isFiniteNumber(route_issuance_ordinal) || !Number.isSafeInteger(route_issuance_ordinal) || route_issuance_ordinal < 1 ||
        !isFiniteNumber(effect_ordinal) || !Number.isSafeInteger(effect_ordinal) || effect_ordinal < 1) continue;
    out[jobID] = { claim_id, binding_id, tab_id, route_issuance_ordinal, effect_ordinal, institutional_request_id };
  }
  return Object.keys(out).length ? out : undefined;
}

function migratedString(value: unknown): string | null | undefined {
  if (value === null) return null;
  return typeof value === "string" && !isURLLike(value) ? value : undefined;
}

function migratedHosts(value: unknown): string[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const hostValues: unknown[] = value;
  const hosts = hostValues
    .map(safeHost)
    .filter((host): host is string => host !== undefined);
  return hosts.length === 0 ? undefined : [...new Set(hosts)];
}
function migratedState(raw: UnknownRecord): StoreShape {
  if (!Array.isArray(raw.activeJobs)) return emptyStore();
  const jobs: unknown[] = raw.activeJobs;
  // A malformed job is not allowed to silently become an empty active job.
  const validJobs = jobs.filter(validActiveJob);
  if (validJobs.length !== jobs.length) return emptyStore();
  const activeJobs = validJobs.map((job) => migratedJob(job));
  const output: StoreShape = {
    ...emptyStore(),
    activeJobs,
  };

  const pending = migratedPendingDelivery(raw.pendingDelivery);
  if (pending !== undefined) output.pendingDelivery = pending;
  const lastAuthReturnedAt = raw.lastAuthReturnedAt;
  if (isFiniteNumber(lastAuthReturnedAt))
    output.lastAuthReturnedAt = lastAuthReturnedAt;
  const authEvidenceByOrigin = migratedOriginMap(raw.authEvidenceByOrigin);
  if (authEvidenceByOrigin !== undefined)
    output.authEvidenceByOrigin = authEvidenceByOrigin;
  const signInWallsByOrigin = migratedOriginMap(raw.signInWallsByOrigin);
  if (signInWallsByOrigin !== undefined)
    output.signInWallsByOrigin = signInWallsByOrigin;
  const authAttempts = migratedNumberMap(raw.authAttempts);
  if (authAttempts !== undefined) output.authAttempts = authAttempts;
  const providerDrainLeases = migratedLeaseMap(raw.providerDrainLeases);
  if (providerDrainLeases !== undefined)
    output.providerDrainLeases = providerDrainLeases;
  const workWindowID = raw.workWindowID;
  if (isFiniteNumber(workWindowID) && Number.isInteger(workWindowID))
    output.workWindowID = workWindowID;
  const handoffGroupID = raw.handoffGroupID;
  if (isFiniteNumber(handoffGroupID) && Number.isInteger(handoffGroupID))
    output.handoffGroupID = handoffGroupID;
  if (
    raw.connectionStatus === "connected" ||
    raw.connectionStatus === "disconnected" ||
    raw.connectionStatus === "session_elsewhere" ||
    raw.connectionStatus === "daemon_outdated" ||
    raw.connectionStatus === "extension_outdated"
  ) {
    output.connectionStatus = raw.connectionStatus;
  }
  const daemonVersion = migratedString(raw.daemonVersion);
  if (daemonVersion !== undefined) output.daemonVersion = daemonVersion;
  if (typeof raw.daemonUpdateHint === "boolean")
    output.daemonUpdateHint = raw.daemonUpdateHint;
  const daemonFeatures = raw.daemonFeatures;
  if (Array.isArray(daemonFeatures)) {
    const featureValues: unknown[] = daemonFeatures;
    output.daemonFeatures = featureValues.filter(
      (feature): feature is string =>
        typeof feature === "string" && !isURLLike(feature),
    );
  }
  const resolverOrigins = raw.resolverOrigins;
  if (Array.isArray(resolverOrigins)) {
    const originValues: unknown[] = resolverOrigins;
    output.resolverOrigins = originValues
      .map(safeOrigin)
      .filter((origin): origin is string => origin !== undefined);
  }
  const materializations = migratedMaterializations(raw.materializations);
  if (materializations !== undefined)
    output.materializations = materializations;
  const unusedRoutes = migratedUnusedRoutes(raw.unusedInstitutionalRoutes);
  if (unusedRoutes !== undefined) output.unusedInstitutionalRoutes = unusedRoutes;
  const termsEffects = migratedTermsEffects(raw.termsEffects);
  if (termsEffects !== undefined) output.termsEffects = termsEffects;
  const blockedProviderHosts = migratedHosts(raw.blockedProviderHosts);
  if (blockedProviderHosts !== undefined)
    output.blockedProviderHosts = blockedProviderHosts;
  const challengeCooldowns = migratedCooldownMap(raw.challengeCooldowns);
  if (challengeCooldowns !== undefined)
    output.challengeCooldowns = challengeCooldowns;
  const viewerChildTabs = migratedViewerChildTabs(raw.viewerChildTabs, activeJobs);
  if (viewerChildTabs !== undefined) output.viewerChildTabs = viewerChildTabs;
  return output;
}

/** Migrate a raw managed-state value without side effects. Unknown/future and
 * malformed versions fail closed to an empty managed state. */
export function migrateManagedState(raw: unknown): StoreShape {
  if (!isRecord(raw) || !Array.isArray(raw.activeJobs)) return emptyStore();
  const version = raw.version;
  if (
    version !== undefined &&
    version !== 1 &&
    version !== 2 &&
    version !== 3 &&
    version !== 4 &&
    version !== 5 &&
    version !== 6 &&
    version !== 7 &&
    version !== 8 &&
    version !== MANAGED_STATE_VERSION
  )
    return emptyStore();
  return migratedState(raw);
}

function serializeManagedState(store: StoreShape): UnknownRecord {
  const migrated = migratedState({ ...store, activeJobs: store.activeJobs });
  return { version: MANAGED_STATE_VERSION, ...migrated };
}

/** chrome.storage-backed StateBackend. Prefers session storage (cleared when
 * the browser restarts) and falls back to local when session is unavailable. */
export function chromeBackend(storage: typeof chrome.storage): StateBackend {
  const area: chrome.storage.StorageArea = storage.session ?? storage.local;
  return {
    async load(): Promise<StoreShape> {
      const got: Record<string, unknown> = await area.get(STORAGE_KEY);
      const migrated = migrateManagedState(got[STORAGE_KEY]);
      // Persist the cutover immediately, so a legacy URL-bearing blob is not
      // left behind until some later unrelated state update.
      try {
        await area.set({ [STORAGE_KEY]: serializeManagedState(migrated) });
      } catch {
        // Storage can be temporarily unavailable; keep the sanitized in-memory
        // result and retry on the next normal save.
      }
      return migrated;
    },
    async save(store: StoreShape): Promise<void> {
      await area.set({ [STORAGE_KEY]: serializeManagedState(store) });
    },
  };
}
