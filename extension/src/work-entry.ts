// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// "Type the identifier, get the PDF": the entry box shared by the popup and
// the inbox, and the address-bar keyword. Neither guesses what was typed. The
// text goes to the daemon as is, which holds the only identifier classifier
// (internal/typedid) and names what it understood in the reply.

import { WORK_ACQUIRE_FEATURE } from "./protocol";

export const WORK_ACQUIRE_MESSAGE = "papio.work.acquire";
/** Matches work_acquire.input's bound. */
export const WORK_INPUT_MAX = 2000;
/** chrome.storage.session key: how an address-bar request reaches the inbox,
 * which may still be loading when the daemon answers. */
export const WORK_RECEIPT_KEY = "papio_work_receipt_v1";
const WORK_RECEIPT_MAX_AGE_MS = 5 * 60_000;

export type WorkAcquireReply =
  | {
      ok: true;
      job_id: string;
      outcome: "submitted" | "already_queued" | "already_validated";
      work?: string;
    }
  | { ok: false; error: { code: string; message: string } };

export interface WorkReceipt {
  at: number;
  input: string;
  reply: WorkAcquireReply;
  /** The tab whose toolbar badge points at this receipt. */
  tabId?: number;
}

const KIND_LABELS: Record<string, string> = {
  doi: "DOI",
  pmid: "PMID",
  pmcid: "PMCID",
  arxiv: "arXiv",
  isbn: "ISBN",
  openalex: "OpenAlex",
};

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isReply(value: unknown): value is WorkAcquireReply {
  if (!isRecord(value)) return false;
  if (value["ok"] === true) return typeof value["outcome"] === "string";
  return (
    value["ok"] === false &&
    isRecord(value["error"]) &&
    typeof value["error"]["message"] === "string"
  );
}

export function workAcquireCopy(reply: WorkAcquireReply): {
  text: string;
  tone: "success" | "info" | "error";
} {
  if (!reply.ok) return { text: reply.error.message, tone: "error" };
  const cut = reply.work?.indexOf(":") ?? -1;
  const label = KIND_LABELS[reply.work?.slice(0, cut) ?? ""];
  const paper = label === undefined ? "this paper" : `${label} ${reply.work!.slice(cut + 1)}`;
  switch (reply.outcome) {
    case "already_queued":
      return { text: `papio is already getting ${paper}`, tone: "info" };
    case "already_validated":
      return { text: `papio already has ${paper}`, tone: "info" };
    default:
      return { text: `papio is getting ${paper}`, tone: "success" };
  }
}

function controls(doc: Document): {
  form: HTMLFormElement;
  input: HTMLInputElement;
  submit: HTMLButtonElement;
  result: HTMLElement;
} | undefined {
  const form = doc.getElementById("work-entry") as HTMLFormElement | null;
  const input = doc.getElementById("work-entry-input") as HTMLInputElement | null;
  const submit = doc.getElementById("work-entry-submit") as HTMLButtonElement | null;
  const result = doc.getElementById("work-entry-result");
  if (form === null || input === null || submit === null || result === null) return undefined;
  return { form, input, submit, result };
}

/** Fail closed: no box unless the connected daemon advertised the feature. The
 * result line stands outside the box, so a refusal stays readable. */
export function renderWorkEntry(doc: Document, daemonFeatures: readonly string[] | undefined): void {
  const entry = controls(doc);
  if (entry === undefined) return;
  entry.form.hidden = !(daemonFeatures ?? []).includes(WORK_ACQUIRE_FEATURE);
}

function paint(doc: Document, text: string, tone: string): void {
  const entry = controls(doc);
  if (entry === undefined) return;
  entry.result.textContent = text;
  entry.result.dataset["tone"] = tone;
  entry.result.hidden = text === "";
  // The popup has one announcer; the inbox result is its own live region.
  const announcer = doc.getElementById("popup-operation-status");
  if (announcer !== null) announcer.textContent = text;
}

async function sendWorkAcquire(input: string): Promise<WorkAcquireReply> {
  try {
    const reply: unknown = await chrome.runtime.sendMessage({
      type: WORK_ACQUIRE_MESSAGE,
      request: { input },
    });
    if (isReply(reply)) return reply;
  } catch {
    // Reported below: a worker that did not answer queued nothing we know of.
  }
  return { ok: false, error: { code: "unavailable", message: "papio could not send this request. Try again" } };
}

export function wireWorkEntry(
  doc: Document,
  send: (input: string) => Promise<WorkAcquireReply> = sendWorkAcquire,
): void {
  const entry = controls(doc);
  if (entry === undefined || entry.form.dataset["wired"] !== undefined) return;
  entry.form.dataset["wired"] = "1";
  let pending = false;
  entry.form.addEventListener("submit", (event) => {
    event.preventDefault();
    const typed = entry.input.value.trim();
    if (pending || typed === "") return;
    pending = true;
    entry.submit.disabled = true;
    paint(doc, "Asking papio…", "progress");
    void send(typed).then((reply) => {
      pending = false;
      entry.submit.disabled = false;
      const copy = workAcquireCopy(reply);
      paint(doc, copy.text, copy.tone);
      // Keep a refused identifier so it can be corrected, and never clear
      // something typed while the request was in flight.
      if (reply.ok && entry.input.value.trim() === typed) entry.input.value = "";
    });
  });
}

interface ReceiptStorage {
  session?: {
    get(key: string): Promise<Record<string, unknown>>;
    remove(key: string): Promise<void>;
  };
  onChanged?: {
    addListener(listener: (changes: Record<string, { newValue?: unknown }>, area: string) => void): void;
  };
}

function clearTabBadge(tabId: number): void {
  // Firefox requires the key; null restores the global badge on both browsers.
  void chrome.action
    ?.setBadgeText({ tabId, text: null as unknown as string })
    .catch(() => undefined);
}

/** Show once, in a popup or inbox that is opening or already open, the result of
 * a request that had no surface of its own: an address-bar entry, or a
 * right-click or shortcut failure the page would not draw. A refused identifier
 * is put back in the box. */
export function watchWorkReceipts(
  doc: Document,
  storage: ReceiptStorage | undefined,
  now: () => number = Date.now,
  seen: (tabId: number) => void = clearTabBadge,
): void {
  const session = storage?.session;
  if (session === undefined) return;
  const show = (value: unknown): void => {
    if (!isRecord(value) || !isReply(value["reply"])) return;
    void session.remove(WORK_RECEIPT_KEY).catch(() => undefined);
    const at = value["at"];
    const tabId = value["tabId"];
    // A badge still points at a kept failure, however long ago it happened.
    if (typeof tabId === "number") seen(tabId);
    else if (typeof at !== "number" || now() - at > WORK_RECEIPT_MAX_AGE_MS) return;
    const entry = controls(doc);
    if (entry === undefined) return;
    const copy = workAcquireCopy(value["reply"]);
    paint(doc, copy.text, copy.tone);
    if (!value["reply"].ok && entry.input.value === "" && typeof value["input"] === "string")
      entry.input.value = value["input"];
  };
  storage?.onChanged?.addListener((changes, area) => {
    if (area === "session") show(changes[WORK_RECEIPT_KEY]?.newValue);
  });
  void session.get(WORK_RECEIPT_KEY).then(
    (got) => show(got[WORK_RECEIPT_KEY]),
    () => undefined,
  );
}

export interface OmniboxAPI {
  setDefaultSuggestion(suggestion: { description: string }): unknown;
  onInputEntered: { addListener(listener: (text: string) => void): void };
}

/** The `papio` address-bar keyword. The address bar can show no result, so
 * the outcome, a refusal included, is left for the inbox, which then opens. */
export function wireOmnibox(
  omnibox: OmniboxAPI,
  deps: {
    acquire(input: string): Promise<WorkAcquireReply>;
    remember(receipt: WorkReceipt): Promise<void>;
    openInbox(): Promise<void>;
    now?: () => number;
  },
): void {
  // Chrome parses this as XML: keep it free of markup characters.
  void omnibox.setDefaultSuggestion({
    description: "Get a paper by DOI, PMID, PMCID, arXiv, ISBN or OpenAlex ID",
  });
  omnibox.onInputEntered.addListener((text) => {
    void (async () => {
      const input = text.trim();
      if (input !== "") {
        const reply = await deps.acquire(input);
        await deps
          .remember({ at: (deps.now ?? Date.now)(), input: input.slice(0, WORK_INPUT_MAX), reply })
          .catch(() => undefined);
      }
      await deps.openInbox();
    })().catch((error) => console.warn("papio: address-bar request failed", error));
  });
}
