// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The Manage watches view of the inbox. It shows each standing watch and sends
// one bounded request per action; the daemon keeps every rule about recovery
// and deletion. All daemon text goes through textContent.

import type {
  WatchCreateFields,
  WatchEditFields,
  WatchListItem,
  WatchListResponsePayload,
  WatchManageRequestPayload,
  WatchMode,
} from "./protocol";

type WatchCommand = Omit<WatchManageRequestPayload, "request_id">;
type SeedKind = "query" | "cites" | "cited_by";

const RUN_POLL_MS = 3_000;
const DEFAULT_CADENCE_HOURS = 24;
const DEFAULT_PER_RUN_CAP = 10;

export interface WatchManagerOptions {
  toolbar: HTMLElement;
  summary: HTMLElement;
  toggle: HTMLButtonElement;
  view: HTMLElement;
  send: (type: string, request: Record<string, unknown>) => Promise<unknown>;
  announce: (text: string) => void;
  /** The view opened or closed, or the watch list changed. */
  changed: () => void;
  /** A run ended or a removal discarded hits, so the hit list is stale. */
  hitsChanged: () => void;
  /** Bring the panel that holds this view to the front. */
  show: () => void;
}

export interface WatchManager {
  setAvailable(available: boolean): void;
  isOpen(): boolean;
  refresh(): Promise<void>;
  /** What an empty hit list means, or undefined when the daemon did not say. */
  emptyMessage(): string | undefined;
  followCitations(doi: string): void;
}

function node<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  text?: string,
  className?: string,
): HTMLElementTagNameMap[K] {
  const created = document.createElement(tag);
  if (text !== undefined) created.textContent = text;
  if (className !== undefined) created.className = className;
  return created;
}

function plural(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? "" : "s"}`;
}

export function cadenceText(hours: number): string {
  if (hours % 24 !== 0) return hours === 1 ? "every hour" : `every ${hours} hours`;
  return hours === 24 ? "every day" : `every ${hours / 24} days`;
}

function timeText(iso: string): string {
  const at = new Date(iso);
  return Number.isNaN(at.getTime())
    ? iso
    : at.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}

function seedText(watch: WatchListItem): string {
  if (watch.kind === "backfill") return "Library papers with no PDF";
  if (watch.cites !== undefined) return `Papers that cite ${watch.cites}`;
  if (watch.cited_by !== undefined) return `Papers cited by ${watch.cited_by}`;
  return `Search: ${watch.query ?? watch.label}`;
}

function filterText(watch: WatchListItem): string[] {
  const facts: string[] = [];
  if (watch.source) facts.push(watch.source);
  if (watch.author_id) facts.push(`author ${watch.author_id}`);
  if (watch.source_issn) facts.push(`venue ${watch.source_issn}`);
  if (watch.cites_library) facts.push(`citations of library ${watch.cites_library}`);
  if (watch.cites_collection) facts.push(`citations of collection ${watch.cites_collection}`);
  if (watch.tags?.length) facts.push(`tags: ${watch.tags.join(", ")}`);
  if (watch.year_from && watch.year_to) facts.push(`${watch.year_from}–${watch.year_to}`);
  else if (watch.year_from) facts.push(`from ${watch.year_from}`);
  else if (watch.year_to) facts.push(`up to ${watch.year_to}`);
  if (watch.oa_only) facts.push("open access only");
  return facts;
}

/** What saving a watch will make papio do. Shown before the save button. */
export function consequenceText(mode: WatchMode, cap: number, collection: string): string {
  const target = collection === "" ? "a collection named after the search or DOI" : `“${collection}”`;
  if (mode === "alert")
    return `Each run adds up to ${plural(cap, "new paper")} to Watch hits. papio downloads nothing until you choose Acquire on a hit. A paper you acquire is filed in ${target}.`;
  return `Each run starts acquiring up to ${plural(cap, "new paper")} without asking you. When a PDF is ready, papio asks Zotero to import it into ${target}, even if automatic import is off in your settings. Pausing automatic import still stops the import.`;
}

function asList(value: unknown): WatchListResponsePayload | undefined {
  if (typeof value !== "object" || value === null) return undefined;
  const reply = value as { ok?: unknown; list?: unknown };
  return reply.ok === true ? (reply.list as WatchListResponsePayload) : undefined;
}

function failureText(value: unknown): string {
  const error = (value as { error?: { message?: unknown } } | null | undefined)?.error;
  return typeof error?.message === "string" ? error.message : "The daemon did not answer.";
}

interface WatchForm {
  root: HTMLFormElement;
  dirty: () => boolean;
}

export function createWatchManager(options: WatchManagerOptions): WatchManager {
  const { toolbar, summary, toggle, view, send, announce, changed, hitsChanged, show } = options;
  let available = false;
  let open = false;
  let loaded = false;
  let watches: WatchListItem[] = [];
  let listedAt = "";
  let refreshSerial = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let form: WatchForm | undefined;
  let pendingFollow: string | undefined;
  /** The watch whose removal waits for a second click. */
  let removing: number | undefined;
  const busy = new Set<number>();
  const notes = new Map<number, string>();

  const head = node("div", undefined, "watch-head");
  const newButton = node("button", "New watch", "watch-primary");
  newButton.type = "button";
  newButton.id = "watch-new";
  head.append(node("h2", "Watches"), newButton);
  const notice = node("p", undefined, "watch-note");
  notice.hidden = true;
  const formSlot = node("div");
  const rows = node("div", undefined, "watch-rows");
  view.append(head, notice, formSlot, rows);

  function say(text: string): void {
    notice.textContent = text;
    notice.hidden = text === "";
    if (text !== "") announce(text);
  }

  function offWatches(): WatchListItem[] {
    return watches.filter((watch) => !watch.enabled);
  }

  function renderToolbar(): void {
    toolbar.hidden = !available;
    view.hidden = !available || !open;
    toggle.textContent = open ? "Back to watch hits" : "Manage watches";
    toggle.setAttribute("aria-expanded", String(open));
    const off = offWatches().length;
    summary.textContent = !loaded
      ? ""
      : watches.length === 0
        ? "No watches yet"
        : off === 0
          ? `${watches.length} ${watches.length === 1 ? "watch" : "watches"}, on schedule`
          : `${off} of ${watches.length} ${watches.length === 1 ? "watch" : "watches"} off`;
  }

  function setOpen(next: boolean): void {
    open = next;
    removing = undefined;
    renderToolbar();
    changed();
    if (open) void refresh();
  }

  function closeForm(): void {
    form = undefined;
    formSlot.replaceChildren();
    newButton.hidden = false;
  }

  function openForm(watch?: WatchListItem, cites?: string): void {
    form = buildForm(watch, cites);
    formSlot.replaceChildren(form.root);
    newButton.hidden = true;
    say("");
    form.root.querySelector<HTMLElement>("input, select")?.focus();
  }

  function button(label: string, key: string, onClick: () => void, className?: string): HTMLButtonElement {
    const created = node("button", label, className);
    created.type = "button";
    created.dataset.watchKey = key;
    created.addEventListener("click", onClick);
    return created;
  }

  function stateLine(watch: WatchListItem): HTMLElement {
    const line = node("p", undefined, "watch-state");
    if (watch.running) {
      line.textContent = "Running now.";
      line.dataset.tone = "ok";
    } else if (!watch.enabled) {
      line.dataset.tone = "warning";
      line.textContent = watch.recovered
        ? "Off, but the last run worked. Resume to put it back on schedule."
        : `Off after ${plural(watch.consecutive_failures, "failed run")} in a row. Choose Run now. When a run works, you can resume the watch.`;
    } else if (watch.next_run_at === undefined) {
      line.dataset.tone = "warning";
      line.textContent = "Not scheduled: papio cannot read the time of the last run. Choose Run now to repair it.";
    } else {
      line.dataset.tone = watch.consecutive_failures > 0 ? "warning" : "ok";
      const due = watch.next_run_at <= listedAt;
      const next = due ? "Next run: due now." : `Next run: ${timeText(watch.next_run_at)}.`;
      line.textContent = watch.consecutive_failures > 0
        ? `${next} ${plural(watch.consecutive_failures, "failed run")} in a row.`
        : next;
    }
    return line;
  }

  function renderRow(watch: WatchListItem): HTMLElement {
    const row = node("article", undefined, "watch-row");
    row.dataset.watchId = String(watch.id);
    const locked = busy.has(watch.id);
    row.append(node("h3", watch.label));
    if (watch.kind === "backfill" || watch.cites || watch.cited_by || (watch.query && watch.query !== watch.label)) row.append(node("p", seedText(watch)));
    const facts = [
      watch.mode === "alert"
        ? `Alert: reports up to ${plural(watch.per_run_cap, "paper")} a run`
        : `Acquire: queues up to ${plural(watch.per_run_cap, "paper")} a run`,
      cadenceText(watch.cadence_hours),
      ...filterText(watch),
      ...(watch.collection === undefined ? [] : [`files in “${watch.collection}”`]),
    ];
    row.append(node("p", facts.join(" · "), "watch-facts"));
    row.append(stateLine(watch));
    const history = [watch.last_run_at === undefined ? "Never ran" : `Last run: ${timeText(watch.last_run_at)}`];
    if (watch.pending_hits > 0) history.push(`${plural(watch.pending_hits, "hit")} to review`);
    row.append(node("p", history.join(" · "), "watch-facts"));
    if (watch.last_error !== undefined) row.append(node("p", `Last error: ${watch.last_error}`, "watch-note watch-error"));
    const note = notes.get(watch.id);
    if (note !== undefined) row.append(node("p", note, "watch-note"));

    const buttons = node("div", undefined, "watch-buttons");
    if (removing === watch.id) {
      row.append(
        node(
          "p",
          watch.pending_hits > 0
            ? `Remove this watch and delete ${plural(watch.pending_hits, "hit")} that you have not reviewed? You cannot undo this.`
            : "Remove this watch and its history? You cannot undo this. Papers you already acquired stay.",
          "watch-error",
        ),
      );
      buttons.append(
        button("Keep watch", `cancel:${watch.id}`, () => {
          removing = undefined;
          renderRows(`remove:${watch.id}`);
        }),
        button(
          watch.pending_hits > 0 ? "Remove watch and hits" : "Remove watch",
          `confirm:${watch.id}`,
          () => void remove(watch),
          "watch-danger",
        ),
      );
    } else {
      const run = button(watch.running ? "Running…" : "Run now", `run:${watch.id}`, () => void act(watch, { op: "run", watch_id: watch.id }));
      run.disabled = watch.running;
      buttons.append(run);
      if (!watch.enabled) {
        const resume = button("Resume", `resume:${watch.id}`, () => void act(watch, { op: "resume", watch_id: watch.id }));
        resume.disabled = !watch.recovered || watch.running;
        buttons.append(resume);
      }
      buttons.append(
        button("Edit", `edit:${watch.id}`, () => {
          if (blockedByForm()) return;
          openForm(watch);
        }),
      );
      const removeButton = button("Remove", `remove:${watch.id}`, () => {
        removing = watch.id;
        renderRows(`cancel:${watch.id}`);
      });
      removeButton.disabled = watch.running;
      buttons.append(removeButton);
    }
    if (locked) for (const control of Array.from(buttons.querySelectorAll("button"))) control.disabled = true;
    row.append(buttons);
    return row;
  }

  function renderRows(focusKey?: string): void {
    const active = document.activeElement as HTMLElement | null;
    const key = focusKey ?? (active !== null && rows.contains(active) ? active.dataset.watchKey : undefined);
    rows.replaceChildren();
    if (!loaded) rows.append(node("p", "Loading watches…", "watch-note"));
    else if (watches.length === 0)
      rows.append(
        node("p", "You have no watches. A watch repeats a search, or follows the citations of a paper, and tells you about new papers.", "watch-note"),
      );
    for (const watch of watches) rows.append(renderRow(watch));
    if (key !== undefined)
      Array.from(rows.querySelectorAll<HTMLButtonElement>("button"))
        .find((control) => control.dataset.watchKey === key)
        ?.focus();
  }

  function blockedByForm(): boolean {
    if (form?.dirty() !== true) return false;
    say("Save or cancel the open form first.");
    form.root.querySelector<HTMLElement>("input, select")?.focus();
    return true;
  }

  async function refresh(): Promise<void> {
    if (!available) return;
    const serial = ++refreshSerial;
    const next: WatchListItem[] = [];
    let generatedAt = "";
    let failed: string | undefined;
    for (;;) {
      const last = next[next.length - 1];
      let reply: unknown;
      try {
        reply = await send("papio.watches.list", last === undefined ? {} : { after_id: last.id });
      } catch {
        reply = undefined;
      }
      if (serial !== refreshSerial) return;
      const list = asList(reply);
      if (list === undefined) {
        failed = failureText(reply);
        break;
      }
      if ((list.watches.length === 0 && list.has_more) || (last && list.watches.length > 0 && list.watches[0]!.id <= last.id)) {
        failed = "The watch list did not advance.";
        break;
      }
      generatedAt = list.generated_at;
      next.push(...list.watches);
      if (!list.has_more || list.watches.length === 0) break;
    }
    if (failed !== undefined) {
      if (open) say(`Could not read the watches: ${failed}`);
      schedulePoll();
      return;
    }
    const previous = new Map(watches.map((watch) => [watch.id, watch]));
    let ended = false;
    for (const watch of next) {
      const before = previous.get(watch.id);
      if (watch.running || !before || (!before.running && watch.last_run_at === before.last_run_at)) continue;
      ended = true;
      notes.set(watch.id, watch.last_error === undefined ? "Run finished." : "Run failed.");
    }
    watches = next;
    listedAt = generatedAt;
    loaded = true;
    renderToolbar();
    renderRows();
    changed();
    schedulePoll();
    if (ended) {
      announce("Watch run finished.");
      hitsChanged();
    }
  }

  /** A run answers "started" at once, so follow it until it ends. */
  function schedulePoll(): void {
    if (pollTimer !== undefined) clearTimeout(pollTimer);
    pollTimer = undefined;
    if (!available || !watches.some((watch) => watch.running)) return;
    pollTimer = setTimeout(() => {
      pollTimer = undefined;
      void refresh();
    }, RUN_POLL_MS);
  }

  /** Sends one operation. A lost reply is never sent again: the change may
   * have happened, and the list shows whether it did. */
  async function manage(command: WatchCommand): Promise<{ outcome: string; detail: string }> {
    let reply: unknown;
    try {
      reply = await send("papio.watches.manage", { ...command });
    } catch {
      reply = undefined;
    }
    const result = reply as { ok?: unknown; outcome?: unknown; detail?: unknown } | undefined;
    if (result?.ok === true && typeof result.outcome === "string")
      return { outcome: result.outcome, detail: typeof result.detail === "string" ? result.detail : "" };
    return { outcome: "unanswered", detail: `${failureText(reply)} Check the list before you try again: the change may already be saved.` };
  }

  async function act(watch: WatchListItem, command: WatchCommand): Promise<string> {
    if (busy.has(watch.id)) return "busy";
    busy.add(watch.id);
    notes.delete(watch.id);
    say("");
    renderRows();
    const { outcome, detail } = await manage(command);
    busy.delete(watch.id);
    const done: Record<string, string> = {
      started: "Run started.",
      already_running: "This watch is already running.",
      applied: command.op === "resume" ? "Back on schedule." : "Done.",
    };
    // A run can finish before the first list response. Remember admission
    // even if we never observe running=true on the wire.
    if (outcome === "started" || outcome === "already_running") {
      const current = watches.find((row) => row.id === watch.id);
      if (current) current.running = true;
    }
    const note = done[outcome] ?? (detail === "" ? "The daemon refused this change." : detail);
    if (!(outcome === "applied" && command.op === "remove")) notes.set(watch.id, note);
    announce(note);
    await refresh();
    return outcome;
  }

  async function remove(watch: WatchListItem): Promise<void> {
    // Only a confirmation that named the hits may delete them. When hits
    // arrived after this list was read, the daemon refuses and the refreshed
    // row asks again with the real count.
    const outcome = await act(watch, {
      op: "remove",
      watch_id: watch.id,
      ...(watch.digest_revision ? { digest_revision: watch.digest_revision } : {}),
    });
    if (outcome === "digest_pending") {
      renderRows(`cancel:${watch.id}`);
      return;
    }
    removing = undefined;
    renderRows();
    if (outcome === "applied") {
      say(`Removed “${watch.label}”.`);
      if (watch.pending_hits > 0) hitsChanged();
      newButton.focus();
    }
  }

  function buildForm(watch: WatchListItem | undefined, cites: string | undefined): WatchForm {
    const root = node("form", undefined, "watch-form");
    root.noValidate = true;
    let touched = cites !== undefined;

    const field = <T extends HTMLElement>(label: string, control: T, wide = false): T => {
      const wrap = node("label", label, wide ? "watch-field wide" : "watch-field");
      wrap.append(control);
      current.append(wrap);
      return control;
    };
    const input = (name: string, value: string, type = "text"): HTMLInputElement => {
      const created = node("input");
      created.type = type;
      created.name = name;
      created.value = value;
      created.autocomplete = "off";
      return created;
    };
    const number = (name: string, value: string, min: number, max: number): HTMLInputElement => {
      const created = input(name, value, "number");
      created.min = String(min);
      created.max = String(max);
      return created;
    };
    const select = (name: string, choices: [string, string][], value: string): HTMLSelectElement => {
      const created = node("select");
      created.name = name;
      for (const [key, text] of choices) {
        const option = node("option", text);
        option.value = key;
        created.append(option);
      }
      created.value = value;
      return created;
    };

    root.append(node("h3", watch === undefined ? "New watch" : `Edit “${watch.label}”`));
    let current = node("div", undefined, "watch-fields");
    root.append(current);
    let seedKind: HTMLSelectElement | undefined;
    let seed: HTMLInputElement | undefined;
    let modes: HTMLInputElement[] = [];
    // Beside the mode, not beside Save: a long form would hide it there.
    const consequence = node("p", undefined, "watch-consequence");
    if (watch === undefined) {
      seedKind = field(
        "Follow",
        select(
          "seed-kind",
          [["query", "A search"], ["cites", "Papers that cite a paper"], ["cited_by", "Papers that a paper cites"]],
          cites === undefined ? "query" : "cites",
        ),
      );
      seed = field("Search words or DOI", input("seed", cites ?? ""), true);
      seed.maxLength = 500;
      const group = node("fieldset", undefined, "watch-modes");
      group.append(node("legend", "When a run finds new papers"));
      modes = (["alert", "acquire"] as const).map((mode) => {
        const radio = input("mode", mode, "radio");
        radio.checked = mode === "alert";
        const label = node("label", undefined, "watch-choice");
        label.append(radio, node("span", mode === "alert" ? "Alert: list them for me" : "Acquire: get them automatically"));
        group.append(label);
        return radio;
      });
      root.append(group, consequence);
      current = node("div", undefined, "watch-fields");
      root.append(current);
    } else {
      current.append(
        node("p", `${seedText(watch)}. ${watch.mode === "alert" ? "Alert" : "Acquire"} mode. To change either, make a new watch.`, "watch-note"),
      );
      current = node("div", undefined, "watch-fields");
      root.append(consequence, current);
    }

    const hours = watch?.cadence_hours ?? DEFAULT_CADENCE_HOURS;
    const inDays = hours % 24 === 0;
    const every = field("Run every", number("cadence", String(inDays ? hours / 24 : hours), 1, 87_600));
    const unit = field("Unit", select("cadence-unit", [["24", "days"], ["1", "hours"]], inDays ? "24" : "1"));
    const cap = field("Most papers per run", number("cap", String(watch?.per_run_cap ?? DEFAULT_PER_RUN_CAP), 1, 50));
    const discovery = watch?.kind !== "backfill";
    const yearFrom = discovery ? field("From year (optional)", number("year-from", String(watch?.year_from || ""), 1, 9999)) : undefined;
    const yearTo = discovery ? field("To year (optional)", number("year-to", String(watch?.year_to || ""), 1, 9999)) : undefined;
    const label = field(watch === undefined ? "Name (optional)" : "Name", input("label", watch?.label ?? ""), true);
    const collection = field(watch === undefined ? "Zotero collection (optional)" : "Zotero collection", input("collection", watch?.collection ?? ""), true);
    label.maxLength = 200;
    collection.maxLength = 200;
    for (const [control, shortened] of [[label, watch?.label_shortened], [collection, watch?.collection_shortened]] as const) {
      if (!shortened) continue;
      control.placeholder = control.value;
      control.value = "";
      control.parentElement?.append(node("small", "Shortened for display. Leave blank to keep the full value."));
    }
    const tags = field("Zotero tags (one per line)", node("textarea"), true);
    tags.name = "tags";
    tags.rows = 2;
    tags.value = watch?.tags?.join("\n") ?? "";
    let openAccess: HTMLInputElement | undefined;
    if (discovery) {
      openAccess = input("oa-only", "1", "checkbox");
      openAccess.checked = watch?.oa_only ?? false;
      const wrap = node("label", undefined, "watch-choice");
      wrap.append(openAccess, node("span", "Open access papers only"));
      root.append(wrap);
    }

    const schedule = node("p", undefined, "watch-note");
    const error = node("p", undefined, "watch-note watch-error");
    error.setAttribute("role", "alert");
    error.hidden = true;
    const save = node("button", watch === undefined ? "Create watch" : "Save changes", "watch-primary");
    save.type = "submit";
    const cancel = node("button", "Cancel");
    cancel.type = "button";
    const buttons = node("div", undefined, "watch-buttons");
    buttons.append(save, cancel);
    root.append(schedule, error, buttons);

    const mode = (): WatchMode =>
      watch?.mode ?? (modes.some((radio) => radio.checked && radio.value === "acquire") ? "acquire" : "alert");
    const refuse = (text: string, control: HTMLElement): undefined => {
      error.textContent = text;
      error.hidden = false;
      control.focus();
      return undefined;
    };
    const whole = (control: HTMLInputElement, min: number, max: number): number | undefined => {
      const value = Number(control.value);
      return control.value.trim() !== "" && Number.isInteger(value) && value >= min && value <= max ? value : undefined;
    };
    const describe = (): void => {
      consequence.dataset.mode = mode();
      const limit = whole(cap, 1, 50) ?? watch?.per_run_cap ?? DEFAULT_PER_RUN_CAP;
      consequence.textContent = watch?.kind === "backfill"
        ? `Each run starts acquiring PDFs for up to ${plural(limit, "library paper")} without asking you.`
        : consequenceText(mode(), limit, collection.value.trim());
      schedule.textContent = watch === undefined
        ? "The first run starts about a minute after you save."
        : "Hits and run history stay when you save.";
    };
    root.addEventListener("input", () => {
      touched = true;
      describe();
    });
    root.addEventListener("change", () => {
      touched = true;
      describe();
    });

    interface Settings {
      cadence_hours: number;
      per_run_cap: number;
      year_from: number;
      year_to: number;
      oa_only: boolean;
      label: string;
      collection: string;
      tags: string[];
    }
    const readSettings = (): Settings | undefined => {
      const count = whole(every, 1, 87_600);
      const cadence = (count ?? 0) * Number(unit.value);
      if (count === undefined || cadence > 87_600) return refuse("Enter how often the watch runs: 1 hour to 3650 days.", every);
      const limit = whole(cap, 1, 50);
      if (limit === undefined) return refuse("Enter 1 to 50 papers per run.", cap);
      const names = tags.value.split("\n").map((name) => name.replace(/^ +| +$/g, "")).filter(Boolean);
      if (names.length > 50 || names.some((name) => [...name].length > 255)) return refuse("Enter up to 50 tags of 255 characters each.", tags);
      const years: number[] = [];
      for (const control of [yearFrom, yearTo]) {
        const blank = control === undefined || (control.value.trim() === "" && control.validity?.badInput !== true);
        const year = blank ? 0 : whole(control, 1, 9999);
        if (year === undefined) return refuse("Enter a year such as 2020, or leave it empty.", control!);
        years.push(year);
      }
      const [from, to] = years as [number, number];
      if (from > 0 && to > 0 && from > to) return refuse("The first year is after the last year.", yearFrom!);
      return {
        cadence_hours: cadence,
        per_run_cap: limit,
        year_from: from,
        year_to: to,
        oa_only: openAccess?.checked ?? false,
        label: label.value.trim(),
        collection: collection.value.trim(),
        tags: names,
      };
    };
    const createCommand = (settings: Settings): WatchCommand | undefined => {
      const kind = seedKind!.value as SeedKind;
      const value = kind === "query"
        ? seed!.value.trim()
        : seed!.value.trim().replace(/^https?:\/\/(?:dx\.)?doi\.org\//i, "").replace(/^doi:\s*/i, "");
      if (value === "") return refuse(kind === "query" ? "Enter the words to search for." : "Enter the DOI of the paper.", seed!);
      if (kind !== "query" && !/^10\.\d{4,9}\/\S+$/.test(value)) return refuse("Enter a DOI such as 10.1000/example.", seed!);
      const create: WatchCreateFields = {
        mode: mode(),
        [kind]: value,
        cadence_hours: settings.cadence_hours,
        per_run_cap: settings.per_run_cap,
        ...(settings.label === "" ? {} : { label: settings.label }),
        ...(settings.collection === "" ? {} : { collection: settings.collection }),
        ...(settings.tags.length ? { tags: settings.tags } : {}),
        ...(settings.year_from === 0 ? {} : { year_from: settings.year_from }),
        ...(settings.year_to === 0 ? {} : { year_to: settings.year_to }),
        ...(settings.oa_only ? { oa_only: true } : {}),
      };
      return { op: "create", create };
    };
    // Only changed settings: the list shortens long text, so sending every
    // field back could cut a long name or collection.
    const editCommand = (before: WatchListItem, settings: Settings): WatchCommand | undefined => {
      if (!before.label_shortened && settings.label === "") return refuse("Enter a name.", label);
      const edit: WatchEditFields = {
        ...(settings.cadence_hours === before.cadence_hours ? {} : { cadence_hours: settings.cadence_hours }),
        ...(settings.per_run_cap === before.per_run_cap ? {} : { per_run_cap: settings.per_run_cap }),
        ...(settings.label === (before.label_shortened ? "" : before.label.trim()) ? {} : { label: settings.label }),
        ...(settings.collection === (before.collection_shortened ? "" : (before.collection ?? "").trim()) ? {} : { collection: settings.collection }),
        ...(settings.tags.join("\n") === (before.tags ?? []).join("\n") ? {} : { tags: settings.tags }),
        ...(!discovery || settings.year_from === (before.year_from ?? 0) ? {} : { year_from: settings.year_from }),
        ...(!discovery || settings.year_to === (before.year_to ?? 0) ? {} : { year_to: settings.year_to }),
        ...(!discovery || settings.oa_only === before.oa_only ? {} : { oa_only: settings.oa_only }),
      };
      if (Object.keys(edit).length === 0) return refuse("Nothing changed.", save);
      return { op: "edit", watch_id: before.id, edit };
    };
    root.addEventListener("submit", (event) => {
      event.preventDefault();
      if (save.disabled) return;
      error.hidden = true;
      const settings = readSettings();
      if (settings === undefined) return;
      const command = watch === undefined ? createCommand(settings) : editCommand(watch, settings);
      if (command === undefined) return;
      save.disabled = true;
      cancel.disabled = true;
      void manage(command).then(async ({ outcome, detail }) => {
        save.disabled = false;
        cancel.disabled = false;
        if (outcome === "applied") {
          closeForm();
          say(watch === undefined ? "Watch created." : "Changes saved.");
          newButton.focus();
        } else {
          refuse(detail === "" ? "The daemon refused this watch." : detail, save);
        }
        await refresh();
      });
    });
    cancel.addEventListener("click", () => {
      closeForm();
      newButton.focus();
    });
    describe();
    return { root, dirty: () => touched };
  }

  function followCitations(doi: string): void {
    // The page opens before the daemon's features are known; keep the DOI
    // until they are.
    if (!available) {
      pendingFollow = doi;
      return;
    }
    pendingFollow = undefined;
    show();
    if (!open) setOpen(true);
    if (blockedByForm()) return;
    openForm(undefined, doi);
  }

  toggle.addEventListener("click", () => setOpen(!open));
  newButton.addEventListener("click", () => openForm());
  renderToolbar();
  renderRows();

  return {
    setAvailable(next) {
      if (next === available) return;
      available = next;
      renderToolbar();
      if (available && pendingFollow !== undefined) {
        const doi = pendingFollow;
        // Not inside the caller's render pass, which this would re-enter.
        queueMicrotask(() => followCitations(doi));
      }
    },
    isOpen: () => available && open,
    refresh,
    emptyMessage() {
      if (!available || !loaded) return undefined;
      if (watches.length === 0) return "You have no watches. Choose Manage watches to follow a search or a paper's citations.";
      const off = offWatches().length;
      if (off === watches.length)
        return watches.length === 1
          ? "No new hits. Your watch is off after failed runs. Choose Manage watches to repair it."
          : "No new hits. All your watches are off after failed runs. Choose Manage watches to repair them.";
      if (off > 0)
        return `No new hits. ${off} of your ${watches.length} watches ${off === 1 ? "is" : "are"} off after failed runs. Choose Manage watches to repair ${off === 1 ? "it" : "them"}.`;
      return watches.length === 1 ? "No new hits. Your watch is on schedule." : `No new hits. Your ${watches.length} watches are on schedule.`;
    },
    followCitations,
  };
}
