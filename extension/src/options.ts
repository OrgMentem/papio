// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Options page: source and library-resolver host permission grant/revoke. The
// button click is the user gesture chrome.permissions.request requires.
// Selecting the daemon's `delegated` access mode never grants a Chrome permission
// by itself. The options page and popup request access on a user gesture.

import {
  migrateManagedState,
  publisherHost,
  STORAGE_KEY,
  ALL_SITES_ORIGIN,
  CATCH_UP_ENABLED_KEY,
  IN_PAGE_TOAST_KEY,
  PAGE_CAPTURE_CONSENT_KEY,
  SUCCESS_ACK_MODE_KEY,
  TOOLBAR_COUNT_MODE_KEY,
  WORK_WINDOW_KEY,
  HANDOFF_SURFACE_KEY,
  type StoreShape,
} from "./state";
import { renderPapio } from "./dom";
import {
  BLOCKED_PUBLISHERS, blockedPublishers, missingPublishers,
  coveredByManifest, coveringPattern, individualSites, readPublisherGrants, rememberPublisherSites,
} from "./publisher-grants";
import { adapters, deliveryOrigins, type AdapterSpec } from "./adapters/types";
export {
  ALL_SITES_ORIGIN,
  CATCH_UP_ENABLED_KEY,
  IN_PAGE_TOAST_KEY,
  SUCCESS_ACK_MODE_KEY,
  TOOLBAR_COUNT_MODE_KEY,
} from "./state";
export type { SuccessAckMode, ToolbarCountMode } from "./state";
import {
  clampKeepaliveInterval,
  keepaliveModeFromStorage,
  KEEPALIVE_MODE_KEY,
  LEGACY_KEEPALIVE_ENABLED_KEY,
  type KeepaliveMode,
} from "./keepalive";

export interface Source {
  label: string;
  origin: string;
  /** A provider's delivery-host origins (AdapterSpec.deliveryHosts). The row
   * grants and revokes them with `origin`, and reads as granted only when all
   * of them are. */
  deliveryOrigins?: readonly string[];
}

const ALL_SITES_SOURCE: Source = {
  label: "All sites (covers every site)",
  origin: ALL_SITES_ORIGIN,
};
const ALL_SITES_SOURCES: readonly Source[] = [ALL_SITES_SOURCE];
const ALL_SITES_PATTERNS: readonly string[] = [ALL_SITES_ORIGIN];

const ADAPTER_LABELS: Readonly<Record<string, string>> = {
  acm: "ACM Digital Library",
  annualreviews: "Annual Reviews",
  bmj: "BMJ",
  cambridge: "Cambridge Core",
  ebsco: "EBSCO",
  emerald: "Emerald Insight",
  hal: "HAL",
  jamanetwork: "JAMA Network",
  jstor: "JSTOR",
  lww: "Lippincott Williams & Wilkins",
  mitpress: "MIT Press Direct",
  nature: "Nature",
  oup: "Oxford Academic",
  proquest: "ProQuest",
  psychiatryonline: "PsychiatryOnline",
  psycnet: "APA PsycNet",
  sage: "SAGE Journals",
  sciencedirect: "ScienceDirect (Elsevier)",
  springer: "Springer Nature Link",
  tandfonline: "Taylor & Francis Online",
  taylorfrancis: "Taylor & Francis eBooks",
  thieme: "Thieme Connect",
  wiley: "Wiley Online Library",
};

function adapterLabel(adapter: AdapterSpec): string {
  const known = ADAPTER_LABELS[adapter.id];
  if (known) return known;
  const words = adapter.id
    .split(/[-_]+/)
    .filter(Boolean)
    .map((word) => word.charAt(0).toUpperCase() + word.slice(1));
  return words.join(" ") || adapter.hosts[0] || "Unknown provider";
}

/** Produce host permissions that match the provider and all its subdomains.
 * A provider's delivery hosts ride on its own rows, never as rows of their own. */
export function providerSourcesFromAdapters(adapterSpecs: readonly AdapterSpec[]): Source[] {
  const sources = new Map<string, Source>();
  for (const adapter of adapterSpecs) {
    const delivery = deliveryOrigins(adapter);
    for (const host of adapter.hosts) {
      const origin = `https://*.${host.toLowerCase()}/*`;
      if (!sources.has(origin))
        sources.set(origin, { label: adapterLabel(adapter), origin, ...(delivery.length > 0 ? { deliveryOrigins: delivery } : {}) });
    }
  }
  return [...sources.values()];
}

/** Every origin one source's switch grants or revokes. */
export function sourceOrigins(source: Source): string[] {
  return [source.origin, ...(source.deliveryOrigins ?? [])];
}

export const PROVIDER_SOURCES = providerSourcesFromAdapters(adapters);

// Must mirror manifest.json host_permissions exactly.
const LIBRARY_RESOLVERS: Source[] = [
  { label: "Ex Libris Alma", origin: "https://*.alma.exlibrisgroup.com/*" },
  { label: "Ex Libris Primo", origin: "https://*.primo.exlibrisgroup.com/*" },
];

type PermissionSnapshot = {
  origins: readonly string[];
  allSitesGranted: boolean;
  libraries: readonly string[];
};

// Options observes the worker's store. A backend load also writes the migrated
// store back, which could overwrite a new blocker or trigger our own listener.
const stateArea = chrome.storage.session ?? chrome.storage.local;
async function readOptionsStore(): Promise<StoreShape> {
  return migrateManagedState((await stateArea.get(STORAGE_KEY))[STORAGE_KEY]);
}

function render(
  list: HTMLUListElement,
  sources: readonly Source[],
  permissionSnapshot: PermissionSnapshot,
): void {
  list.replaceChildren();
  for (const source of sources) {
    const item = document.createElement("li");
    const patterns = sourceOrigins(source);
    // Provider switches can include a second domain for PDF delivery.
    // Show the full scope before the click, including on touch screens.
    if (list !== sourceList) item.setAttribute("data-tip", source.origin);

    const meta = document.createElement("div");
    const label = document.createElement("div");
    label.className = "source-label";
    label.textContent = source.label;
    meta.append(label);
    for (const pattern of patterns) {
      const host = document.createElement("div");
      host.className = "source-host hint";
      host.textContent = pattern;
      meta.append(host);
    }

    const specificallyGranted = patterns.every((origin) => permissionSnapshot.origins.includes(origin));
    if (list === sourceList && !specificallyGranted && !permissionSnapshot.allSitesGranted) {
      const active = patterns.filter((pattern) => permissionSnapshot.origins.includes(pattern));
      if (active.length) {
        const partial = document.createElement("div");
        partial.className = "hint";
        partial.textContent = `Already allowed: ${active.join(", ")}. Turn on the switch to allow the remaining sites.`;
        meta.append(partial);
      }
    }
    const coveredByAllSites =
      source.origin !== ALL_SITES_ORIGIN &&
      !specificallyGranted &&
      coveredByAllSitesGrant(source.origin, permissionSnapshot.allSitesGranted);
    if (coveredByAllSites) {
      const coverage = document.createElement("div");
      coverage.className = "hint";
      coverage.textContent = "Covered by all-sites access. Turn it off above to control this provider separately.";
      meta.append(coverage);
      item.append(meta);
      list.append(item);
      continue;
    }

    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.className = "switch";
    toggle.setAttribute("role", "switch");
    toggle.setAttribute("aria-checked", specificallyGranted ? "true" : "false");
    toggle.setAttribute("aria-label", `Access to ${source.label} (${patterns.join(", ")})`);

    toggle.addEventListener("click", () => {
      // permissions.request must be invoked directly in the trusted click
      // callback. Awaiting a state read first loses Chrome's user gesture.
      toggle.disabled = true;
      const change = specificallyGranted
        ? revokeOrigins(patterns).then(() => true)
        : chrome.permissions.request({ origins: patterns });
      void change.catch(() => false).then(async (accepted) => {
        await renderPermissionLists();
        if (toggle.isConnected) toggle.disabled = false;
        if (!accepted && list === sourceList) {
          setProviderPermissionNotice(`The browser did not ${specificallyGranted ? "remove" : "allow"} access to ${source.label}. Check site access in your browser.`);
        }
      });
    });

    item.append(meta, toggle);
    list.append(item);
  }
}

async function permissionScope(): Promise<PermissionSnapshot> {
  const [permissions, store] = await Promise.all([chrome.permissions.getAll(), readOptionsStore()]);
  const origins = permissions.origins ?? [];
  return { origins, allSitesGranted: origins.includes(ALL_SITES_ORIGIN), libraries: libraryPatterns(store) };
}

function libraryPatterns(store: StoreShape): string[] {
  return (store.resolverOrigins ?? []).map((origin) => `${origin}/*`);
}

/** Revoke `patterns` and report the origins the browser accepted.
 *
 * Chrome never removes a host permission the manifest requires, and refuses
 * the whole call when one is named. Firefox treats the same ones as optional,
 * so they are left out only after the browser refused.
 *
 * Firefox removes only the patterns named, so a grant for one host that a
 * source's wildcard covers (the popup's Allow button makes these) is named
 * too, except a configured library's.
 *
 * Chrome removes every grant a named pattern contains, so the all-sites
 * pattern is named only when it is granted. */
async function revokeOrigins(patterns: readonly string[], scope?: PermissionSnapshot): Promise<readonly string[]> {
  const { origins: granted, libraries } = scope ?? await permissionScope();
  const named = patterns.filter((pattern) => pattern !== ALL_SITES_ORIGIN || granted.includes(pattern));
  const wildcards = named.filter((pattern) => pattern !== ALL_SITES_ORIGIN);
  const origins = [
    ...named,
    ...granted.filter(
      (origin) =>
        origin !== ALL_SITES_ORIGIN &&
        !named.includes(origin) &&
        !libraries.includes(origin) &&
        coveredByPatterns(origin, wildcards),
    ),
  ];
  try {
    await chrome.permissions.remove({ origins });
    return origins;
  } catch (error) {
    const optional = origins.filter((origin) => !coveredByManifest(origin));
    if (optional.length === 0 || optional.length === origins.length) throw error;
    await chrome.permissions.remove({ origins: optional });
    return optional;
  }
}

/** Revoke every provider grant and keep the library's: the hosts the manifest
 * requires and the configured resolvers. In Chrome, removing all-sites access
 * (or a provider wildcard) also removes the grants it contains, so those are
 * requested again. Returns false when the browser did not give them back. */
async function revokeProviderAccess(providers: readonly string[]): Promise<boolean> {
  const scope = await permissionScope();
  const { origins: before, libraries } = scope;
  // Firefox accepts removal of its manifest grants, including the library
  // domains that also appear in the adapter list. Keep those out up front.
  const revoked = await revokeOrigins([
    ...providers.filter((origin) => !libraries.includes(origin) && !coveredByManifest(origin)),
    ...individualSites(before, libraries),
    ALL_SITES_ORIGIN,
  ], scope);
  const after = (await chrome.permissions.getAll()).origins ?? [];
  const lost = before.filter(
    (origin) =>
      (coveredByManifest(origin) || libraries.includes(origin)) &&
      !revoked.includes(origin) &&
      !after.includes(origin),
  );
  if (lost.length === 0) return true;
  return chrome.permissions.request({ origins: lost }).catch(() => false);
}

// Bulk grants keep Firefox's one-click prompt. Revocation includes the broad
// optional origin so its label remains true when that grant is active.
function wireProviderBulk(sources: readonly Source[]): void {
  const origins = [...new Set(sources.flatMap(sourceOrigins))];
  const grantAll = document.getElementById("grant-all");
  const revokeAll = document.getElementById("revoke-all");
  if (grantAll instanceof HTMLButtonElement) {
    grantAll.addEventListener("click", () => {
      // permissions.request must reach Chrome before any await.
      const change = chrome.permissions.request({ origins });
      void change.catch(() => false).then(async (allowed) => {
        await renderPermissionLists();
        if (!allowed) setProviderPermissionNotice("The browser did not allow all listed providers. Check the switches below.");
      });
    });
  }
  if (revokeAll instanceof HTMLButtonElement) {
    revokeAll.addEventListener("click", () => {
      void revokeProviderAccess(origins).then(
        (libraryKept) => void renderPermissionLists(true, libraryKept),
        () => setProviderPermissionNotice("Could not revoke all provider access. Check site access in your browser."),
      );
    });
  }
}

const TERMS_CONSENT_KEY = "papio_terms_consent_v1";

/** Reflect the stored consent on the switch; the hint row shows only while the
 * choice is still unset (a two-state switch can't express "ask on first use"). */
async function renderTermsConsent(): Promise<void> {
  const toggle = document.getElementById("terms-consent-toggle");
  if (!(toggle instanceof HTMLButtonElement)) return;
  let consent: "accept" | "manual" | undefined;
  try {
    const got = await chrome.storage.local.get(TERMS_CONSENT_KEY);
    const v = got[TERMS_CONSENT_KEY];
    consent = v === "accept" || v === "manual" ? v : undefined;
  } catch {
    consent = undefined;
  }
  toggle.setAttribute("aria-checked", consent === "accept" ? "true" : "false");
  toggle.disabled = false;
  const hint = document.getElementById("terms-consent-hint");
  if (hint instanceof HTMLElement) hint.hidden = consent !== undefined;
}

function wireTermsConsent(): void {
  const toggle = document.getElementById("terms-consent-toggle");
  if (!(toggle instanceof HTMLButtonElement)) return;
  toggle.addEventListener("click", () => {
    // Turning the switch off is an explicit "manual" choice, not back to unset.
    const next = toggle.getAttribute("aria-checked") === "true" ? "manual" : "accept";

    toggle.disabled = true;
    void chrome.storage.local.set({ [TERMS_CONSENT_KEY]: next }).then(renderTermsConsent, () => {
      toggle.disabled = false;
    });
  });
}
/** Reflect Firefox's pre-140 page-capture consent. Chrome and Firefox 140+
 * ignore this setting in the background, but keeping the choice durable lets
 * an upgrade preserve the operator's decision. */
export async function renderPageCaptureConsent(): Promise<void> {
  const checkbox = document.getElementById("page-capture-consent");
  if (!(checkbox instanceof HTMLElement) || checkbox.tagName !== "INPUT") return;
  const input = checkbox as HTMLInputElement;
  let consent = false;
  try {
    const got = await chrome.storage.local.get(PAGE_CAPTURE_CONSENT_KEY);
    consent = got[PAGE_CAPTURE_CONSENT_KEY] === true;
  } catch {
    consent = false;
  }
  input.checked = consent;
  input.disabled = false;
}

export function wirePageCaptureConsent(): void {
  const checkbox = document.getElementById("page-capture-consent");
  if (!(checkbox instanceof HTMLElement) || checkbox.tagName !== "INPUT") return;
  const input = checkbox as HTMLInputElement;
  input.addEventListener("change", () => {
    input.disabled = true;
    void chrome.storage.local
      .set({ [PAGE_CAPTURE_CONSENT_KEY]: input.checked })
      .then(renderPageCaptureConsent, () => {
        input.disabled = false;
      });
  });
}

/** Apply the all-sites grant to the in-page-toast row, using the snapshot the
 * caller already read. No `permissions.contains` probe of its own: the grant
 * lists render from one `getAll()` snapshot, and adding a second read here
 * would reintroduce the per-origin probing those rows exist to avoid.
 *
 * The row is hidden until the grant exists because the preference has no
 * effect without it. Once granted, a missing preference selects the in-page
 * route. Revocation still clears the stored value: a later re-grant must not
 * restore page injection after the researcher crossed that boundary. */
async function applyInPageToastGrant(granted: boolean): Promise<void> {
  const row = document.getElementById("in-page-toast-row");
  const input = document.getElementById("in-page-toast");
  if (!(row instanceof HTMLElement) || !(input instanceof HTMLInputElement))
    return;
  row.hidden = !granted;
  if (granted) return;
  input.checked = false;
  input.dataset.lastPersisted = "false";
  await chrome.storage.local
    .set({ [IN_PAGE_TOAST_KEY]: false })
    .catch(() => undefined);
}

async function renderFeedbackSettings(): Promise<void> {
  const toolbar = document.getElementById("toolbar-count-mode");
  const catchUp = document.getElementById("catch-up-enabled");
  const success = document.getElementById("success-ack-mode");
  // Read in the SAME batch as its siblings. Its row's visibility is owned by
  // applyInPageToastGrant, which the permission render drives; this only
  // reflects the stored value.
  const inPageToast = document.getElementById("in-page-toast");
  if (!(toolbar instanceof HTMLSelectElement) || !(catchUp instanceof HTMLInputElement) || !(success instanceof HTMLSelectElement)) return;
  try {
    const values = await chrome.storage.local.get([TOOLBAR_COUNT_MODE_KEY, CATCH_UP_ENABLED_KEY, SUCCESS_ACK_MODE_KEY, IN_PAGE_TOAST_KEY]);
    const mode = values[TOOLBAR_COUNT_MODE_KEY];
    toolbar.value = mode === "all" || mode === "off" ? mode : "required";
    catchUp.checked = values[CATCH_UP_ENABLED_KEY] !== false;
    const ack = values[SUCCESS_ACK_MODE_KEY];
    success.value = ack === "errors" || ack === "off" ? ack : "all";
    if (inPageToast instanceof HTMLInputElement) {
      inPageToast.checked = values[IN_PAGE_TOAST_KEY] !== false;
      inPageToast.dataset.lastPersisted = String(inPageToast.checked);
    }
  } catch {
    toolbar.value = "required";
    catchUp.checked = true;
    success.value = "all";
    if (inPageToast instanceof HTMLInputElement) {
      // Fail closed: an unreadable preference must not enable an injected
      // surface.
      inPageToast.checked = false;
      inPageToast.dataset.lastPersisted = "false";
    }
  }
  toolbar.dataset.lastPersisted = toolbar.value;
  catchUp.dataset.lastPersisted = String(catchUp.checked);
  success.dataset.lastPersisted = success.value;
  setFeedbackSettingsNotice(null);
}

function wireFeedbackSettings(): void {
  const toolbar = document.getElementById("toolbar-count-mode");
  const catchUp = document.getElementById("catch-up-enabled");
  const success = document.getElementById("success-ack-mode");
  const feedbackError = "papio could not save this preference";
  const inPageToast = document.getElementById("in-page-toast");
  inPageToast?.addEventListener("change", () => {
    if (!(inPageToast instanceof HTMLInputElement) || inPageToast.disabled)
      return;
    const pendingChecked = inPageToast.checked;
    const previous = inPageToast.dataset.lastPersisted === "true";
    inPageToast.disabled = true;
    setFeedbackSettingsNotice(null);
    void chrome.storage.local
      .set({ [IN_PAGE_TOAST_KEY]: pendingChecked })
      .then(
        () => {
          void renderFeedbackSettings()
            .catch(() => {
              setFeedbackSettingsNotice("papio could not refresh preferences");
            })
            .finally(() => {
              inPageToast.disabled = false;
            });
        },
        () => {
          inPageToast.checked = previous;
          inPageToast.disabled = false;
          setFeedbackSettingsNotice(feedbackError);
        },
      );
  });
  toolbar?.addEventListener("change", () => {
    if (!(toolbar instanceof HTMLSelectElement) || toolbar.disabled) return;
    const pendingValue = toolbar.value === "all" || toolbar.value === "off" ? toolbar.value : "required";
    const previous = toolbar.dataset.lastPersisted ?? "required";
    toolbar.disabled = true;
    setFeedbackSettingsNotice(null);
    void chrome.storage.local.set({ [TOOLBAR_COUNT_MODE_KEY]: pendingValue }).then(
      () => {
        void renderFeedbackSettings()
          .catch(() => {
            setFeedbackSettingsNotice("papio could not refresh preferences");
          })
          .finally(() => {
            toolbar.disabled = false;
          });
      },
      () => {
        toolbar.value = previous;
        toolbar.disabled = false;
        setFeedbackSettingsNotice(feedbackError);
      },
    );
  });
  catchUp?.addEventListener("change", () => {
    if (!(catchUp instanceof HTMLInputElement) || catchUp.disabled) return;
    const pendingChecked = catchUp.checked;
    const previous = catchUp.dataset.lastPersisted === "false" ? false : true;
    catchUp.disabled = true;
    setFeedbackSettingsNotice(null);
    void chrome.storage.local.set({ [CATCH_UP_ENABLED_KEY]: pendingChecked }).then(
      () => {
        void renderFeedbackSettings()
          .catch(() => {
            setFeedbackSettingsNotice("papio could not refresh preferences");
          })
          .finally(() => {
            catchUp.disabled = false;
          });
      },
      () => {
        catchUp.checked = previous;
        catchUp.disabled = false;
        setFeedbackSettingsNotice(feedbackError);
      },
    );
  });
  success?.addEventListener("change", () => {
    if (!(success instanceof HTMLSelectElement) || success.disabled) return;
    const pendingValue = success.value === "errors" || success.value === "off" ? success.value : "all";
    const previous = success.dataset.lastPersisted ?? "all";
    success.disabled = true;
    setFeedbackSettingsNotice(null);
    void chrome.storage.local.set({ [SUCCESS_ACK_MODE_KEY]: pendingValue }).then(
      () => {
        void renderFeedbackSettings()
          .catch(() => {
            setFeedbackSettingsNotice("papio could not refresh preferences");
          })
          .finally(() => {
            success.disabled = false;
          });
      },
      () => {
        success.value = previous;
        success.disabled = false;
        setFeedbackSettingsNotice(feedbackError);
      },
    );
  });
}

export const KEEPALIVE_INTERVAL_KEY = "keepalive.interval";

/** Reflect keep-warm preferences from the same storage keys the background
 * manager reads. The input is deliberately clamped before it is displayed. */
export async function renderKeepalive(): Promise<void> {
  const mode = document.getElementById("keepalive-mode");
  const inputElement = document.getElementById("keepalive-interval");
  if (!(mode instanceof HTMLSelectElement) || !(inputElement instanceof HTMLElement) || inputElement.tagName !== "INPUT") {
    return;
  }
  const input = inputElement as HTMLInputElement;
  let values: Record<string, unknown> = {};
  try {
    values = await chrome.storage.local.get([
      KEEPALIVE_MODE_KEY,
      LEGACY_KEEPALIVE_ENABLED_KEY,
      KEEPALIVE_INTERVAL_KEY,
    ]);
  } catch {
    // Use the manager's defaults when storage is temporarily unavailable.
  }
  const storedMode = keepaliveModeFromStorage(values);
  mode.value = storedMode;
  mode.dataset.lastPersisted = storedMode;
  mode.disabled = false;
  input.value = String(clampKeepaliveInterval(values[KEEPALIVE_INTERVAL_KEY]));
  input.dataset.lastPersisted = input.value;
  input.disabled = storedMode === "off";
}

export function wireKeepalive(): void {
  const mode = document.getElementById("keepalive-mode");
  const inputElement = document.getElementById("keepalive-interval");
  if (!(mode instanceof HTMLSelectElement) || !(inputElement instanceof HTMLElement) || inputElement.tagName !== "INPUT") {
    return;
  }
  const input = inputElement as HTMLInputElement;
  const notice = document.getElementById("keepalive-message");
  mode.addEventListener("change", () => {
    if (notice) notice.textContent = "";
    const pendingMode: KeepaliveMode =
      mode.value === "off" || mode.value === "always" ? mode.value : "demand";
    const previous = keepaliveModeFromStorage({ [KEEPALIVE_MODE_KEY]: mode.dataset.lastPersisted });
    mode.disabled = true;
    input.disabled = true;
    void chrome.storage.local.set({ [KEEPALIVE_MODE_KEY]: pendingMode }).then(
      async () => {
        try {
          await chrome.storage.local.remove(LEGACY_KEEPALIVE_ENABLED_KEY);
        } catch {
          // The new mode wins even if obsolete local state cannot be removed.
        }
        await renderKeepalive();
      },
      () => {
        mode.value = previous;
        mode.disabled = false;
        input.disabled = previous === "off";
        if (notice) notice.textContent = "papio could not save the keep-warm mode";
      },
    );
  });
  input.addEventListener("change", () => {
    if (notice) notice.textContent = "";
    const interval = clampKeepaliveInterval(input.valueAsNumber);
    mode.disabled = true;
    input.value = String(interval);
    input.disabled = true;
    void chrome.storage.local
      .set({ [KEEPALIVE_INTERVAL_KEY]: interval })
      .then(renderKeepalive, () => {
        input.value = input.dataset.lastPersisted ?? input.defaultValue;
        mode.disabled = false;
        input.disabled = mode.value === "off";
        if (notice) notice.textContent = "papio could not save the refresh interval";
      });
  });
}

type HandoffSurface = "in-window" | "work-window" | "tab-group";

async function currentHandoffSurface(): Promise<HandoffSurface> {
  try {
    const got = await chrome.storage.local.get([HANDOFF_SURFACE_KEY, WORK_WINDOW_KEY]);
    const v = got[HANDOFF_SURFACE_KEY];
    if (v === "in-window" || v === "work-window" || v === "tab-group") return v;
    return got[WORK_WINDOW_KEY] === false ? "in-window" : "work-window";
  } catch {
    return "work-window";
  }
}

const HANDOFF_SURFACE_BUTTONS: Record<HandoffSurface, string> = {
  "tab-group": "handoff-tab-group",
  "work-window": "handoff-work-window",
  "in-window": "handoff-in-window",
};

async function renderHandoffSurface(): Promise<void> {
  const current = await currentHandoffSurface();
  for (const [surface, id] of Object.entries(HANDOFF_SURFACE_BUTTONS)) {
    const btn = document.getElementById(id);
    if (!(btn instanceof HTMLButtonElement)) continue;
    btn.setAttribute("aria-pressed", surface === current ? "true" : "false");
  }
}

function wireHandoffSurface(): void {
  for (const [surface, id] of Object.entries(HANDOFF_SURFACE_BUTTONS) as [
    HandoffSurface,
    string,
  ][]) {
    const btn = document.getElementById(id);
    if (!(btn instanceof HTMLButtonElement)) continue;
    btn.addEventListener("click", () => {
      const previous = Object.entries(HANDOFF_SURFACE_BUTTONS).find(([, v]) => {
        const b = document.getElementById(v);
        return b instanceof HTMLButtonElement && b.getAttribute("aria-pressed") === "true";
      })?.[0] as HandoffSurface | undefined;
      for (const [, bid] of Object.entries(HANDOFF_SURFACE_BUTTONS)) {
        const b = document.getElementById(bid);
        if (b instanceof HTMLButtonElement) b.disabled = true;
      }
      setHandoffSurfaceNotice(null);
      void chrome.storage.local
        .set({ [HANDOFF_SURFACE_KEY]: surface, [WORK_WINDOW_KEY]: surface !== "in-window" })
        .then(
          () => {
            void renderHandoffSurface()
              .catch(() => {
                setHandoffSurfaceNotice("papio could not refresh handoff preference");
              })
              .finally(() => {
                for (const [, bid] of Object.entries(HANDOFF_SURFACE_BUTTONS)) {
                  const b = document.getElementById(bid);
                  if (b instanceof HTMLButtonElement) b.disabled = false;
                }
              });
          },
          () => {
            if (previous !== undefined) {
              for (const [s, bid] of Object.entries(HANDOFF_SURFACE_BUTTONS)) {
                const b = document.getElementById(bid);
                if (b instanceof HTMLButtonElement) b.setAttribute("aria-pressed", s === previous ? "true" : "false");
              }
            }
            for (const [, bid] of Object.entries(HANDOFF_SURFACE_BUTTONS)) {
              const b = document.getElementById(bid);
              if (b instanceof HTMLButtonElement) b.disabled = false;
            }
            setHandoffSurfaceNotice("papio could not save this preference");
          },
        );
    });
  }
}

async function renderDaemonFooter(): Promise<void> {
  const footer = document.getElementById("daemon-footer");
  if (!footer) return;

  const extensionVersion = chrome.runtime.getManifest().version;
  let daemon: Pick<StoreShape, "connectionStatus" | "daemonVersion"> = {
    connectionStatus: "disconnected",
    daemonVersion: null,
  };
  try {
    // Share the popup's persisted bridge-state read rather than opening a
    // second native connection from this page.
    daemon = await readOptionsStore();
  } catch {
    // A storage failure is indistinguishable from an unavailable daemon here.
  }

  const prefix = `papio extension v${extensionVersion} · `;
  switch (daemon.connectionStatus ?? "disconnected") {
    case "connected":
      renderPapio(
        footer,
        typeof daemon.daemonVersion === "string" && daemon.daemonVersion.length > 0
          ? `${prefix}daemon v${daemon.daemonVersion} (connected)`
          : `${prefix}daemon connected (version unknown)`,
      );
      return;
    case "daemon_outdated":
      renderPapio(
        footer,
        typeof daemon.daemonVersion === "string" && daemon.daemonVersion.length > 0
          ? `${prefix}daemon v${daemon.daemonVersion} (outdated)`
          : `${prefix}daemon connected (outdated)`,
      );
      return;
    case "extension_outdated":
      renderPapio(footer, `${prefix}daemon connected (extension outdated)`);
      return;
    case "session_elsewhere":
      renderPapio(
        footer,
        typeof daemon.daemonVersion === "string" && daemon.daemonVersion.length > 0
          ? `${prefix}daemon v${daemon.daemonVersion} (another browser holds the papio session)`
          : `${prefix}daemon reachable (another browser holds the papio session)`,
      );
      return;
    case "disconnected":
      renderPapio(footer, `${prefix}daemon not connected`);
      return;
  }
}

function coveredByPatterns(origin: string, patterns: readonly string[]): boolean {
  return coveringPattern(origin, patterns) !== undefined;
}

function coveredByAllSitesGrant(origin: string, allSitesGranted: boolean): boolean {
  if (!allSitesGranted) return false;
  return coveredByPatterns(origin, ALL_SITES_PATTERNS);
}

function setProviderPermissionNotice(message: string | null): void {
  const notice = document.getElementById("provider-permission-message");
  if (!(notice instanceof HTMLElement)) return;
  if (message === null) {
    notice.hidden = true;
    notice.textContent = "";
    notice.removeAttribute("data-tone");
    return;
  }
  notice.hidden = false;
  notice.textContent = message;
  notice.setAttribute("data-tone", "degraded");
}


function setFeedbackSettingsNotice(message: string | null): void {
  const notice = document.getElementById("feedback-settings-message");
  if (!(notice instanceof HTMLElement)) return;
  if (message === null) {
    notice.hidden = true;
    notice.textContent = "";
    notice.removeAttribute("data-tone");
    return;
  }
  notice.hidden = false;
  notice.textContent = message;
  notice.setAttribute("data-tone", "degraded");
}

function setHandoffSurfaceNotice(message: string | null): void {
  const notice = document.getElementById("handoff-surface-message");
  if (!(notice instanceof HTMLElement)) return;
  if (message === null) {
    notice.hidden = true;
    notice.textContent = "";
    notice.removeAttribute("data-tone");
    return;
  }
  notice.hidden = false;
  notice.textContent = message;
  notice.setAttribute("data-tone", "degraded");
}

function setConfiguredResolversNotice(message: string | null): void {
  const notice = document.getElementById("configured-resolvers-message");
  if (!(notice instanceof HTMLElement)) return;
  if (message === null) {
    notice.hidden = true;
    notice.textContent = "";
    notice.removeAttribute("data-tone");
    return;
  }
  notice.hidden = false;
  notice.textContent = message;
  notice.setAttribute("data-tone", "degraded");
}


// Render the user's configured resolver origins (from the daemon, via hello_ack)
// that aren't already covered by a static wildcard. Each is grantable exactly
// like a provider source, so institution identity stays in config, not code.
function renderConfiguredResolvers(permissionSnapshot: PermissionSnapshot, store: StoreShape | undefined): void {
  const list = document.getElementById("configured-resolvers");
  if (!(list instanceof HTMLUListElement)) return;
  const section = document.getElementById("configured-resolvers-section");
  if (!store) {
    if (section instanceof HTMLElement) section.hidden = false;
    list.replaceChildren();
    setConfiguredResolversNotice("papio could not load your library resolvers");
    const item = document.createElement("li");
    item.textContent = "Your library resolvers are unavailable.";
    item.className = "hint row";
    list.append(item);
    return;
  }
  setConfiguredResolversNotice(null);
  const custom = (store.resolverOrigins ?? []).filter((origin) => !coveredByManifest(origin));
  if (section instanceof HTMLElement) section.hidden = custom.length === 0;
  render(
    list,
    custom.map((origin) => ({ label: origin.replace(/^https:\/\//, ""), origin: `${origin}/*` })),
    permissionSnapshot,
  );
}

const allSitesList = document.getElementById("all-sites-access");
const sourceList = document.getElementById("sources");
const libraryResolverList = document.getElementById("library-resolvers");
const publisherInput = document.querySelector<HTMLInputElement>("#publisher-host")!;
const publisherSubmit = document.querySelector<HTMLButtonElement>("#allow-site")!;
const publisherScope = document.getElementById("publisher-scope")!;
const publisherHint = publisherScope.textContent;
const publisherForm = document.getElementById("publisher-form")!;
const publisherList = document.getElementById("publisher-sites")!;
const publisherMessage = document.getElementById("publisher-message")!;
let snapshot: PermissionSnapshot | undefined;
let permissionGeneration = 0;
let changingSite = false;

function publisherNotice(message = "", degraded = true): void {
  publisherMessage.hidden = !message;
  publisherMessage.textContent = message;
  publisherMessage.dataset.tone = degraded ? "degraded" : "success";
}

function previewPublisher(): string | undefined {
  const value = publisherInput.value.trim();
  const host = publisherHost(value);
  publisherSubmit.disabled = true;
  publisherInput.setAttribute("aria-invalid", String(!!value && !host));
  publisherScope.toggleAttribute("data-invalid", !!value && !host);
  if (!host) {
    publisherScope.textContent = value ? "Enter a hostname such as journals.example.org, without a path or wildcard." : publisherHint;
    return;
  }
  const origin = `https://${host}/*`;
  if (!snapshot) {
    publisherScope.textContent = `Cannot verify access to ${origin} yet.`;
    return;
  }
  const grant = coveringPattern(origin, snapshot.origins);
  if (grant) {
    publisherScope.textContent = `Already allowed by ${grant}`;
    return;
  }
  publisherScope.textContent = `Allow ${origin} only`;
  publisherSubmit.disabled = changingSite;
  return origin;
}

const review = document.getElementById("publisher-review")!;
const allowSelected = document.querySelector<HTMLButtonElement>("#allow-selected")!;
const selections = new Map<string, HTMLInputElement>();

function selectedOrigins(): string[] {
  return [...selections].filter(([, box]) => box.checked).map(([origin]) => origin);
}

function updateSelection(): void {
  const count = selectedOrigins().length;
  allowSelected.disabled = changingSite || !count;
  allowSelected.textContent = count ? `Allow selected (${count})` : "Allow selected";
}

// Keep the browser call inside the click/submit gesture. The worker handles
// onAdded and resumes waiting pages; no settings action opens a paper tab.
async function applySiteChange(origins: string[], revoke: boolean): Promise<PermissionSnapshot | undefined> {
  if (changingSite || !origins.length) return;
  changingSite = true;
  publisherSubmit.disabled = true;
  allowSelected.disabled = true;
  for (const control of publisherList.querySelectorAll<HTMLInputElement | HTMLButtonElement>("input, button")) control.disabled = true;
  publisherNotice(revoke ? `Removing ${origins[0]}…` : "Waiting for the browser to confirm access…", false);
  try {
    if (revoke) await chrome.permissions.remove({ origins });
    else await chrome.permissions.request({ origins });
  } catch {
    // Browsers can reject, resolve false, or change only some permissions.
  }
  changingSite = false;
  return renderPermissionLists();
}

allowSelected.addEventListener("click", async () => {
  const origins = selectedOrigins();
  const current = await applySiteChange(origins, false);
  if (!current) return;
  const missing = origins.filter((origin) => !coveringPattern(origin, current.origins));
  if (missing.length) {
    publisherNotice(missing.length === 1
      ? `Access is still missing for ${missing[0]}. Check browser settings or try again.`
      : `Access is still missing for ${missing.length} of ${origins.length} selected sites. Check browser settings or try again.`);
  } else publisherNotice("The browser allows all selected sites.", false);
  if (document.activeElement === document.body) {
    (selections.get(missing[0] ?? "") ?? publisherInput).focus({ preventScroll: true });
  }
});

function renderPublisherSites(current: PermissionSnapshot, store: StoreShape | undefined, observed: Set<string> | undefined, history: string[]): void {
  const focused = document.activeElement;
  const focusOrigin = focused instanceof HTMLButtonElement || focused instanceof HTMLInputElement ? focused.dataset.origin : undefined;
  const selected = new Set(selectedOrigins());
  selections.clear();
  publisherList.replaceChildren();
  const papers = new Map<string, string[]>();
  for (const job of store?.activeJobs ?? []) {
    const host = publisherHost(job.blocked_provider_host ?? "");
    if (!host) continue;
    const labels = papers.get(host) ?? [];
    labels.push(job.expected?.title?.trim() || job.expected?.doi?.trim() || job.job_id);
    papers.set(host, labels);
  }
  const live = store?.blockedProviderHosts ?? [];
  const sites = store ? missingPublishers(store, current.origins, history, observed ?? new Set<string>()).missing : new Set<string>();
  review.hidden = sites.size === 0;
  document.getElementById("missing-count")!.textContent = `Missing access to ${sites.size} ${sites.size === 1 ? "site" : "sites"}`;
  if (store) {
    const allowed = individualSites(current.origins, current.libraries);
    // Show effective wildcard coverage, but only offer Revoke for the
    // individual publisher grants below, never for a resolver or manifest host.
    for (const origin of individualSites(live.map((host) => `https://${host}/*`), current.libraries)) {
      if (coveringPattern(origin, current.origins, true)) sites.add(origin);
    }
    for (const origin of allowed) sites.add(origin);
    if (observed) void rememberPublisherSites(observed, allowed);
  }
  for (const origin of sites) {
    const granted = current.origins.includes(origin);
    const broader = coveringPattern(origin, current.origins, true);
    const host = new URL(origin).hostname;
    const restore = !granted && !broader && observed?.has(host);
    const item = document.createElement("li");
    const meta = document.createElement("div");
    const label = document.createElement("span");
    label.className = "source-label";
    label.textContent = origin;
    const status = document.createElement("span");
    status.className = "hint";
    if (broader) status.textContent = `${granted ? "Also allowed" : "Allowed"} by ${broader}`;
    else if (granted) status.textContent = "Allowed";
    else {
      status.classList.add("waiting");
      status.textContent = restore ? "Previously allowed. Access is now missing."
        : observed ? "No previous grant recorded." : "Grant history unavailable.";
      const labels = papers.get(host);
      if (labels) status.textContent += ` Needed for ${labels.length} ${labels.length === 1 ? "paper" : "papers"}: ${labels.join("; ")}`;
      else if (history.includes(host) || live.includes(host)) status.textContent += " Previously blocked.";
      const box = document.createElement("input");
      box.type = "checkbox";
      box.dataset.origin = origin;
      box.checked = selected.has(origin);
      box.disabled = changingSite;
      box.setAttribute("aria-label", `Select ${host}`);
      box.addEventListener("change", updateSelection);
      selections.set(origin, box);
      item.append(box);
    }
    meta.append(label, status);
    item.append(meta);
    publisherList.append(item);
    if (!granted && broader) continue;
    const button = document.createElement("button");
    button.type = "button";
    button.className = "btn";
    button.dataset.origin = origin;
    button.dataset.action = granted ? "revoke" : "allow";
    button.textContent = granted ? "Revoke" : restore ? "Restore" : "Allow";
    button.setAttribute("aria-label", `${button.textContent} access to ${host}`);
    button.disabled = changingSite;
    button.addEventListener("click", () => void changeSite(origin, granted));
    item.append(button);
    if (origin === focusOrigin) {
      const control = focused instanceof HTMLInputElement ? selections.get(origin) ?? button : button;
      control.focus({ preventScroll: true });
    }
  }
  updateSelection();
  previewPublisher();
}

async function changeSite(origin: string, revoke: boolean): Promise<void> {
  const current = await applySiteChange([origin], revoke);
  if (!current) return;
  const granted = current.origins.includes(origin);
  const broader = coveringPattern(origin, current.origins, true);
  if (revoke && granted) {
    publisherNotice(`Access to ${origin} is still active. Check site access in your browser.`);
  } else if (broader) {
    publisherNotice(`${origin} stays accessible through ${broader}.`);
  } else if (!revoke && !granted) {
    publisherNotice(`The browser did not allow ${origin}. Try again or check site access in your browser.`);
  } else {
    publisherNotice(revoke ? `Removed access to ${origin}` : `Allowed ${origin}`, false);
    if (!revoke && publisherHost(publisherInput.value) === new URL(origin).hostname) {
      publisherInput.value = "";
      previewPublisher();
    }
  }
  if (document.activeElement === document.body) {
    const next = Array.from(publisherList.querySelectorAll("button")).find((button) => button.dataset.origin === origin);
    (next ?? publisherInput).focus({ preventScroll: true });
  }
}

// Reduce a pasted article link before it enters the field. Validate the raw
// authority so URL normalization cannot hide credentials or a default port.
publisherInput.addEventListener("paste", (event) => {
  const text = event.clipboardData?.getData("text/plain").trim();
  if (!text || !/^https:\/\//i.test(text)) return;
  event.preventDefault();
  const authority = /^https:\/\/([^/?#]+)(?:[/?#]|$)/i.exec(text)?.[1];
  const host = authority && !/[\s\\]/.test(text) && publisherHost(authority);
  publisherInput.value = host || "";
  publisherNotice();
  previewPublisher();
  if (!host) publisherNotice("Paste one HTTPS link without credentials or a port, or enter the publisher hostname.");
});
publisherInput.addEventListener("input", () => {
  publisherNotice();
  previewPublisher();
});
publisherForm.addEventListener("submit", (event) => {
  event.preventDefault();
  const origin = previewPublisher();
  if (origin) void changeSite(origin, false);
});

async function renderPermissionLists(
  reportAllSitesStillActive = false,
  libraryKept = true,
): Promise<PermissionSnapshot | undefined> {
  const generation = ++permissionGeneration;
  const [permissions, store, observed, history] = await Promise.all([
    chrome.permissions.getAll().catch(() => undefined),
    readOptionsStore().catch(() => undefined),
    readPublisherGrants().catch(() => undefined),
    blockedPublishers(),
  ]);
  if (generation !== permissionGeneration) return;
  for (const button of document.querySelectorAll<HTMLButtonElement>("#provider-bulk button")) {
    button.disabled = !permissions || (!store && button.id === "revoke-all");
  }
  if (!permissions) {
    snapshot = undefined;
    publisherList.replaceChildren();
    selections.clear();
    review.hidden = true;
    updateSelection();
    sourceList?.replaceChildren();
    allSitesList?.replaceChildren();
    libraryResolverList?.replaceChildren();
    document.getElementById("configured-resolvers")?.replaceChildren();
    previewPublisher();
    publisherNotice("Could not check site access. Reload settings to try again.");
    return;
  }

  const origins = permissions.origins ?? [];
  const permissionSnapshot: PermissionSnapshot = {
    origins,
    allSitesGranted: origins.includes(ALL_SITES_ORIGIN),
    libraries: store ? libraryPatterns(store) : [],
  };
  snapshot = store ? permissionSnapshot : undefined;
  renderPublisherSites(permissionSnapshot, store, observed, history ?? []);
  if (!store) publisherNotice("Could not load individual sites. Reload settings to try again.");
  else if (!history || !observed) publisherNotice("Could not load all site history. Reload settings to try again.");
  if (allSitesList instanceof HTMLUListElement) {
    render(allSitesList, ALL_SITES_SOURCES, permissionSnapshot);
  }
  if (sourceList instanceof HTMLUListElement) {
    render(sourceList, PROVIDER_SOURCES, permissionSnapshot);
  }
  if (libraryResolverList instanceof HTMLUListElement) {
    render(libraryResolverList, LIBRARY_RESOLVERS, permissionSnapshot);
  }
  renderConfiguredResolvers(permissionSnapshot, store);
  // Gated on the all-sites grant this function just read, so every grant and
  // revoke path applies it here rather than each call site remembering to.
  void applyInPageToastGrant(permissionSnapshot.allSitesGranted);
  setProviderPermissionNotice(
    reportAllSitesStillActive && permissionSnapshot.allSitesGranted
      ? "All-sites access is still active. Turn it off with the All-sites access control above to manage providers separately."
      : libraryKept
        ? null
        : "Library access also ended. Allow your library resolver again, or reload the extension.",
  );
  return snapshot;
}

if (sourceList instanceof HTMLUListElement) {
  wireProviderBulk(PROVIDER_SOURCES);
}
function refreshPermissions(): void {
  // A request in progress always re-reads the full snapshot when it settles.
  if (changingSite) return;
  publisherNotice();
  void renderPermissionLists();
}
chrome.permissions.onAdded.addListener(refreshPermissions);
chrome.permissions.onRemoved.addListener(refreshPermissions);
chrome.storage.onChanged.addListener((changes, area) => {
  if (changingSite) return;
  if (area === "local" && changes[BLOCKED_PUBLISHERS]) {
    void renderPermissionLists();
    return;
  }
  if (area !== (chrome.storage.session ? "session" : "local")) return;
  const change = changes[STORAGE_KEY];
  if (!change) return;
  // Most writes are job progress. Do not replace focused controls for those.
  const beforeJobs = (change.oldValue as Partial<StoreShape> | undefined)?.activeJobs ?? [];
  const afterJobs = (change.newValue as Partial<StoreShape> | undefined)?.activeJobs ?? [];
  if (beforeJobs.some((job) => job.blocked_provider_host) || afterJobs.some((job) => job.blocked_provider_host)) {
    const before = beforeJobs.filter((job) => job.blocked_provider_host);
    const after = afterJobs.filter((job) => job.blocked_provider_host);
    if (before.length !== after.length || before.some((job, i) =>
      job.job_id !== after[i]?.job_id || job.blocked_provider_host !== after[i]?.blocked_provider_host ||
      job.expected?.title !== after[i]?.expected?.title || job.expected?.doi !== after[i]?.expected?.doi)) {
      void renderPermissionLists();
      return;
    }
  }
  for (const key of ["blockedProviderHosts", "resolverOrigins"] as const) {
    const before = (change.oldValue as Partial<StoreShape> | undefined)?.[key];
    const after = (change.newValue as Partial<StoreShape> | undefined)?.[key];
    if (before === after || (Array.isArray(before) && Array.isArray(after) &&
        before.length === after.length && before.every((value, index) => value === after[index]))) continue;
    void renderPermissionLists();
    return;
  }
});
void renderPermissionLists();
wireTermsConsent();
void renderTermsConsent();
wirePageCaptureConsent();
void renderPageCaptureConsent();
wireFeedbackSettings();
void renderFeedbackSettings();
wireHandoffSurface();
void renderHandoffSurface();
void renderDaemonFooter();
wireKeepalive();
void renderKeepalive();
