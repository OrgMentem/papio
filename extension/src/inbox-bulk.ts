// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Bulk triage for the inbox page: which decisions a row allows in a batch, and
// how a selection is sent to the daemon and read back. The page (inbox.ts) owns
// the selection, the rows, and the undo window.

import {
  MAX_TRIAGE_BATCH_ITEM_ID_CHARS,
  MAX_TRIAGE_DECIDE_BATCH,
  TRIAGE_BATCH_HIT_ID_RE,
  type TriageDecideBatchEntry,
  type TriageSnapshotItem,
} from "./protocol";

export type BulkOp = TriageDecideBatchEntry["op"];

export interface BulkOutcome {
  item: TriageSnapshotItem;
  status: "applied" | "conflict" | "failed";
  message?: string;
  /** The worker could not be reached at all, as opposed to a refusal. */
  offline?: true;
  /** The daemon never answered for this entry, so it may have applied it. */
  unknown?: true;
}

/** An acquire may ask zotio whether the paper is already held, so it goes out
 * in small frames, one after another. */
const ACQUIRE_CHUNK = 10;

const BULK_OPS: readonly BulkOp[] = ["acquire", "dismiss", "reject"];

/** The wire entry for one decision, or null when the row may not be decided in
 * a batch. Accept never is: it is bound to a viewed file. Captured PDFs and
 * retraction notices stay single decisions as well. */
export function bulkEntry(item: TriageSnapshotItem, op: BulkOp): TriageDecideBatchEntry | null {
  if (!item.ops.includes(op)) return null;
  if (item.kind === "watch_hit") {
    if (op === "reject" || !TRIAGE_BATCH_HIT_ID_RE.test(item.id)) return null;
    if (Array.from(item.id).length > MAX_TRIAGE_BATCH_ITEM_ID_CHARS) return null;
    return { item_id: item.id, op };
  }
  if (item.kind !== "human_action" || op === "acquire") return null;
  if (!Number.isSafeInteger(item.action_id) || !Number.isSafeInteger(item.revision)) return null;
  return { item_id: `action:${item.action_id}`, op, expected_revision: item.revision as number };
}

export function bulkOps(item: TriageSnapshotItem): BulkOp[] {
  return BULK_OPS.filter((op) => bulkEntry(item, op) !== null);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

/** Reads one broker reply. Every entry gets an outcome: a reply that does not
 * name an entry leaves that entry failed and unknown, never applied. */
function readReply(items: TriageSnapshotItem[], entries: TriageDecideBatchEntry[], reply: unknown): BulkOutcome[] {
  const results = isRecord(reply) && reply["ok"] === true && Array.isArray(reply["results"]) ? reply["results"] : null;
  if (results === null) {
    const error = isRecord(reply) && isRecord(reply["error"]) ? reply["error"]["message"] : undefined;
    const message = typeof error === "string" ? error : "The daemon could not complete that request.";
    return items.map((item) => ({ item, status: "failed", message, unknown: true }));
  }
  const byID = new Map<unknown, Record<string, unknown>>();
  for (const result of results) if (isRecord(result)) byID.set(result["item_id"], result);
  return items.map((item, index): BulkOutcome => {
    const result = byID.get(entries[index]!.item_id);
    switch (result?.["outcome"]) {
      case "applied":
      case "already_applied":
        return { item, status: "applied" };
      case "conflict":
        return { item, status: "conflict", message: "changed elsewhere — refreshed" };
      case "error":
        return {
          item,
          status: "failed",
          message: typeof result["detail"] === "string" && result["detail"] !== ""
            ? result["detail"]
            : "The daemon could not apply this change.",
        };
      default:
        return { item, status: "failed", message: "The daemon did not answer for this item.", unknown: true };
    }
  });
}

async function sendChunk(
  items: TriageSnapshotItem[],
  op: BulkOp,
  send: (entries: TriageDecideBatchEntry[]) => Promise<unknown>,
): Promise<BulkOutcome[]> {
  const entries = items.map((item) => bulkEntry(item, op)!);
  try {
    return readReply(items, entries, await send(entries));
  } catch (error) {
    const message = error instanceof Error ? error.message : "The daemon is unavailable.";
    return items.map((item) => ({ item, status: "failed", message, offline: true, unknown: true }));
  }
}

/** Sends one decision for every item, in as many frames as it takes. It never
 * rejects. Items the caller passes must have a bulkEntry for `op`.
 *
 * Dismiss and reject frames all leave before the first await, because a page
 * that is being hidden may not live to send a second one. Acquire frames go
 * one at a time and stop at the first frame without an answer. */
export async function decideInBatches(
  items: TriageSnapshotItem[],
  op: BulkOp,
  send: (entries: TriageDecideBatchEntry[]) => Promise<unknown>,
): Promise<BulkOutcome[]> {
  const size = op === "acquire" ? ACQUIRE_CHUNK : MAX_TRIAGE_DECIDE_BATCH;
  const chunks: TriageSnapshotItem[][] = [];
  for (let start = 0; start < items.length; start += size) chunks.push(items.slice(start, start + size));
  if (op !== "acquire") return (await Promise.all(chunks.map((chunk) => sendChunk(chunk, op, send)))).flat();
  const outcomes: BulkOutcome[] = [];
  let stopped = false;
  for (const chunk of chunks) {
    if (stopped) {
      for (const item of chunk) outcomes.push({ item, status: "failed", message: "Not sent: an earlier request got no answer." });
      continue;
    }
    const settled = await sendChunk(chunk, op, send);
    outcomes.push(...settled);
    stopped = settled.every((outcome) => outcome.unknown === true);
  }
  return outcomes;
}
