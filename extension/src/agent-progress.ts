// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Progress of one agent actions v2 attempt. A page rarely comes back exactly
// as it was: clocks, request ids, tips and related links change on every
// render. This tracker decides whether an action led anywhere new, so the loop
// can refuse one that only repeats. It holds page data in memory for the life
// of the attempt and hands out only fixed advice names.
import type { AgentActionV2, AgentControlV2 } from "./protocol";

/** Dispatches of one action from one page state that may lead nowhere new
 * before the action is refused there. */
const TRY_LIMIT = 3;
/** Returns to known page states since the last new one that make a loop. From
 * then on, an action that was part of it even once is refused. */
const RETURN_LIMIT = 4;

/** What the model should hear about the last action. `repeating` and
 * `returning` leave one more try; `exhausted` and `looping` do not. */
export type AgentProgressNote = "repeating" | "returning" | "exhausted" | "looping";

export interface AgentProgressView {
  /** Host and path of the bound document. */
  place: string;
  title: string;
  contentType: string;
  text: readonly string[];
  controls: readonly AgentControlV2[];
  /** agentV2View's exact comparison key. */
  content: string;
}

interface PageState {
  place: string;
  process: string;
  lines: ReadonlySet<string>;
  controls: ReadonlySet<string>;
  /** The controls by nameOf. */
  looseControls: ReadonlySet<string>;
}

/** Every token that holds a digit becomes "#": counters, clocks, ids. */
const loose = (value: string): string =>
  value.toLowerCase().replace(/[\p{L}\p{N}_-]+/gu, token => /\p{N}/u.test(token) ? "#" : token)
    .replace(/#(?:[:.,/]#)+/g, "#").trim();
/** Only tokens no person would write become "#": session parameters, UUIDs,
 * long hashes. Article numbers and slugs stay. */
const opaque = (value: string): string =>
  value.replace(/;[a-z_]*s(?:ess(?:ion)?)?id=[^/;\s]*/gi, "")
    .replace(/[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}|[a-z0-9_]{16,}/gi, token => token.includes("-") ||
      (/\d/.test(token) && /[a-z]/i.test(token) && (token.length >= 24 || /^[0-9a-f]+$/i.test(token))) ? "#" : token);

/** A position in a process, whose number is the progress. */
const processStep = /\b(?:step|stage|part|page|question)\s+\d+\b|\b\d{1,3}\s?%/gi;
/** Labels of controls that lead to a file, access or the next step. Long
 * labels are article titles, not such controls. */
const wayForward = /\b(?:e?pdf|epub|download|full[ -]?text|access|sign[ -]?in|log[ -]?in|institution|continue|submit|agree|accept|confirm|proceed)\b/i;
/** What a control is called across rerenders, without its id or position. */
const nameOf = (control: AgentControlV2): string => `${control.role} ${loose(control.label)} ${loose(control.href ?? "")}`;

function stateOf(view: AgentProgressView): PageState {
  const process = new Set<string>();
  const controls = new Set<string>();
  const looseControls = new Set<string>();
  for (const control of view.controls) {
    const label = loose(control.label);
    controls.add(opaque(`${control.role} ${control.label} ${control.href ?? ""}`));
    looseControls.add(nameOf(control));
    const field = !/^(?:button|link|menuitem|tab|option)$/.test(control.role);
    if (field || control.checked === true || control.expanded === true)
      process.add(JSON.stringify([control.role, label, control.disabled, control.checked === true, control.expanded === true,
        control.filled === true, control.options?.map(loose) ?? []]));
    else if (control.pdf === true || (control.label.length <= 60 && wayForward.test(control.label)))
      process.add(JSON.stringify([control.role, label, control.disabled, control.pdf === true ? opaque(control.href ?? "") : ""]));
  }
  // agentPage marks a heading with "# ". The first one names the page or the
  // step; later ones may belong to rotating cards.
  const heading = view.text.find(line => line.startsWith("# ")) ?? "";
  const steps = view.text.flatMap(line => line.match(processStep) ?? []).map(step => step.toLowerCase());
  return {
    place: opaque(view.place),
    process: JSON.stringify([view.contentType, loose(heading), steps, [...process].sort()]),
    lines: new Set([view.title, ...view.text].map(loose).filter(line => line !== "")),
    controls, looseControls,
  };
}

/** `now` shows nothing the attempt can use that `known` did not. Different:
 * another address, step, field state or way forward; more controls with none
 * gone (a menu, a longer list); or text that is mostly new. */
function sameState(known: PageState, now: PageState): boolean {
  if (known.place !== now.place || known.process !== now.process) return false;
  if (now.controls.size > known.controls.size && [...known.looseControls].every(control => now.looseControls.has(control))) return false;
  let added = 0;
  for (const line of now.lines) if (!known.lines.has(line)) added++;
  return added * 2 <= now.lines.size;
}

export class AgentProgress {
  private readonly states: PageState[] = [];
  private current = -1;
  private content = "";
  /** Per action and page state: dispatches that led nowhere new since the
   * attempt last reached a new state. */
  private readonly tries = new Map<string, number>();
  /** Actions that led from one known state to another since then. */
  private readonly returning = new Set<string>();
  private returns = 0;
  /** Choices the loop refused since the attempt last reached a new state. */
  refusals = 0;
  /** The last dispatched action, until it reaches another state. Its effect
   * can show only after a wait, so an observation that changed nothing counts
   * it once and keeps it. */
  private last: { key: string; state: number; content: string; counted: boolean } | undefined;

  /** Take in an observation. Answers a note only when it says something new
   * about the last dispatched action. */
  observe(view: AgentProgressView): AgentProgressNote | undefined {
    const now = stateOf(view);
    this.content = view.content;
    // The current state first: a page that only churns must not flip between
    // two states that both resemble it.
    const here = this.states[this.current];
    if (here === undefined || !sameState(here, now)) this.current = this.states.findIndex(state => sameState(state, now));
    if (this.current < 0) {
      this.current = this.states.push(now) - 1;
      this.tries.clear();
      this.returning.clear();
      this.returns = this.refusals = 0;
      this.last = undefined;
      return undefined;
    }
    const last = this.last;
    if (last === undefined) return undefined;
    const moved = this.current !== last.state;
    if (last.counted && !moved) return undefined;
    if (!last.counted) {
      last.counted = true;
      const before = this.tries.get(last.key) ?? 0;
      // The first use of another action that changed the page may have
      // cleared the way (a closed banner): what was exhausted gets one more
      // try. Each action does this once, so it cannot keep a loop alive.
      if (before === 0 && view.content !== last.content) {
        for (const [key, count] of this.tries) if (count >= TRY_LIMIT) this.tries.set(key, TRY_LIMIT - 1);
        this.returns = Math.min(this.returns, RETURN_LIMIT - 1);
      }
      this.tries.set(last.key, before + 1);
    }
    if (moved) {
      this.returns++;
      this.returning.add(last.key);
      this.last = undefined;
    }
    if (this.exhausted(last.key)) return moved ? "looping" : "exhausted";
    if (moved) return this.returns === RETURN_LIMIT - 1 ? "returning" : undefined;
    return this.tries.get(last.key) === TRY_LIMIT - 1 ? "repeating" : undefined;
  }

  /** Name an action on the observed page. Control ids and positions change
   * on a rerender, so a control is its role, label and link address, and its
   * order among the controls that share them. `text` names the typed value's
   * source. */
  key(action: AgentActionV2, controls: readonly AgentControlV2[], text: string): string {
    const target = action.control === undefined ? undefined : controls.find(control => control.id === action.control);
    const name = target === undefined ? "" : nameOf(target);
    let order = 0;
    if (target !== undefined) for (const control of controls) {
      if (control === target) break;
      if (nameOf(control) === name) order++;
    }
    let address = action.url ?? "";
    try {
      const url = new URL(address);
      address = opaque(`${url.host}${url.pathname}`);
    } catch { /* no address, or not one: compare it as given */ }
    return JSON.stringify([this.current, action.kind, name, order, action.option ?? -1, text, action.submit === true,
      action.direction ?? "", address]);
  }

  /** The action was sent to the page or the browser. */
  dispatched(key: string): void {
    this.last = { key, state: this.current, content: this.content, counted: false };
  }

  /** The action led nowhere new often enough that it must not run again until
   * the attempt reaches a new state. */
  exhausted(key: string): boolean {
    return (this.tries.get(key) ?? 0) >= TRY_LIMIT || (this.returns >= RETURN_LIMIT && this.returning.has(key));
  }
}
