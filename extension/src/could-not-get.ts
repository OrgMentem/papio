// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The history page's "Couldn't get" list: papers papio could not get, why, and
// what can still recover them. "I have the PDF" gives papio a file for the
// same job; the daemon checks that it is that paper. The text comes from the
// daemon and holds third-party titles, so everything is set as text.

import type { PdfSupplyOutcome, UnavailableItem } from "./protocol";
import { renderPapio } from "./dom";

const LIST_MESSAGE = "papio.unavailable.list";
const SUPPLY_MESSAGE = "papio.unavailable.supply";
/** The daemon's page size (MaxUnavailableItems). */
const PAGE = 25;

type Reply = { ok?: unknown; error?: { message?: unknown } } & Record<string, unknown>;

async function send(type: string, request: Record<string, unknown>): Promise<Reply> {
  try {
    const reply: unknown = await chrome.runtime.sendMessage({ type, request });
    if (typeof reply === "object" && reply !== null) return reply as Reply;
  } catch {
    // Reported below as an unusable reply.
  }
  return { ok: false };
}

const OUTCOMES: Record<PdfSupplyOutcome, string> = {
  accepted: "papio has this paper now.",
  needs_review: "papio is not sure that this file is the right paper. Decide in the inbox.",
  rejected: "This file is not a usable PDF of this paper. Choose a different file.",
  refused: "papio did not take the file",
  error: "papio did not take the file",
};

function outcomeText(reply: Reply): string {
  if (reply.ok !== true) {
    const message = reply.error?.message;
    return typeof message === "string" ? message : "papio did not answer. Try again.";
  }
  const outcome = reply["outcome"] as PdfSupplyOutcome;
  const detail = reply["detail"];
  const text = OUTCOMES[outcome] ?? OUTCOMES.error;
  if (outcome !== "refused" && outcome !== "error") return text;
  return typeof detail === "string" && detail !== "" ? `${text}: ${detail}` : `${text}.`;
}

function text<K extends keyof HTMLElementTagNameMap>(tag: K, className: string, value: string): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  el.className = className;
  el.textContent = value;
  return el;
}

/** Wire the list up. Returns a refresh function, or a no-op on a page without
 * the section. */
export function mountCouldNotGet(): () => Promise<void> {
  const panel = document.getElementById("could-not-get");
  const list = document.getElementById("could-not-get-list");
  const more = document.getElementById("could-not-get-more");
  const showMore = document.getElementById("could-not-get-show-more") as HTMLButtonElement | null;
  const status = document.getElementById("could-not-get-status");
  const picker = document.getElementById("could-not-get-file") as HTMLInputElement | null;
  if (panel === null || list === null || more === null || showMore === null || status === null || picker === null) {
    return async () => {};
  }

  let shown = "";
  /** How many papers the person asked to see. */
  let wanted = PAGE;
  /** The paper the open file dialog is for. */
  let picking: UnavailableItem | undefined;
  let supplying = false;

  const setBusy = (busy: boolean): void => {
    supplying = busy;
    for (const button of list.querySelectorAll("button")) button.disabled = busy;
  };

  const row = (item: UnavailableItem): HTMLElement => {
    const li = document.createElement("li");
    li.className = "could-not-get-row";
    li.append(text("p", "could-not-get-title", item.title));
    const facts = [item.identifier, `since ${item.settled_at.slice(0, 10)}`].filter(Boolean).join(" · ");
    li.append(text("p", "stat-note", facts));
    if (item.guidance) li.append(text("p", "could-not-get-text", item.guidance));
    const steps = document.createElement("ul");
    steps.className = "could-not-get-steps";
    for (const step of item.next_steps) {
      if (step.kind === "supply_pdf") {
        const button = text("button", "", "I have the PDF");
        button.type = "button";
        button.disabled = supplying;
        button.setAttribute("aria-label", `I have the PDF of ${item.title}`);
        button.addEventListener("click", () => {
          picking = item;
          picker.value = "";
          picker.click();
        });
        li.append(button);
        continue;
      }
      const entry = text("li", "", step.text);
      if (step.command) entry.append(" ", text("code", "", step.command));
      steps.append(entry);
    }
    if (steps.childElementCount > 0) li.append(steps);
    return li;
  };

  const refresh = async (): Promise<void> => {
    const items: UnavailableItem[] = [];
    let total = 0;
    do {
      const reply = await send(LIST_MESSAGE, items.length === 0 ? {} : { offset: items.length });
      // An older daemon has no list, and a disconnect is already on the page.
      if (reply.ok !== true || !Array.isArray(reply["items"])) return;
      total = Number(reply["total"]);
      const page = reply["items"] as UnavailableItem[];
      items.push(...page);
      if (page.length < PAGE) break; // the last page
    } while (items.length < Math.min(wanted, total));
    const next = JSON.stringify([items, total]);
    if (next === shown) return; // keep focus where it is
    shown = next;
    list.replaceChildren(...items.map(row));
    more.hidden = total <= items.length;
    more.textContent = `The newest ${items.length} of ${total}. papio jobs list --state unavailable --limit 500 lists more.`;
    showMore.hidden = more.hidden;
    panel.hidden = items.length === 0 && status.textContent === "";
  };
  showMore.addEventListener("click", () => {
    wanted += PAGE;
    showMore.disabled = true;
    void refresh().finally(() => {
      showMore.disabled = false;
    });
  });

  const supply = async (item: UnavailableItem, file: File): Promise<void> => {
    setBusy(true);
    const say = (message: string): void => renderPapio(status, `“${item.title}” — ${message}`);
    try {
      if (!(await file.slice(0, 5).text()).startsWith("%PDF-")) {
        say("This file is not a PDF. Choose a different file.");
        return;
      }
      say("papio is checking the file…");
      const url = URL.createObjectURL(file);
      try {
        say(outcomeText(await send(SUPPLY_MESSAGE, { job_id: item.job_id, url })));
      } finally {
        URL.revokeObjectURL(url);
      }
    } catch {
      say("The browser could not read this file.");
    } finally {
      setBusy(false);
      await refresh();
    }
  };

  picker.addEventListener("change", () => {
    const file = picker.files?.[0];
    const item = picking;
    picking = undefined;
    if (file !== undefined && item !== undefined && !supplying) void supply(item, file);
  });
  return refresh;
}
