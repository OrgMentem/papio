// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";

import { bulkEntry, bulkOps, decideInBatches } from "../src/inbox-bulk";
import {
  isTriageDecideBatchEntries,
  MAX_BROWSER_MESSAGE_BYTES,
  MAX_TRIAGE_BATCH_DETAIL_CHARS,
  MAX_TRIAGE_BATCH_ITEM_ID_CHARS,
  MAX_TRIAGE_DECIDE_BATCH,
  parseBrowserMessage,
  type TriageDecideBatchEntry,
  type TriageSnapshotItem,
} from "../src/protocol";

function hit(id: string): TriageSnapshotItem {
  return { kind: "watch_hit", id, rank: 1, title: id, facts: [], links: [], ops: ["acquire", "dismiss", "open"] } as TriageSnapshotItem;
}

function action(actionID: number, ops: TriageSnapshotItem["ops"]): TriageSnapshotItem {
  return {
    kind: "human_action", id: `action:${actionID}`, rank: 1, title: "action", facts: [], links: [], ops,
    action_id: actionID, revision: 3, action_kind: "verify_identity", job_state: "needs_review",
  } as TriageSnapshotItem;
}

const applyAll = async (entries: TriageDecideBatchEntry[]): Promise<unknown> =>
  ({ ok: true, results: entries.map((entry) => ({ item_id: entry.item_id, outcome: "applied" })) });

test("only revision-guarded decisions without a byte binding can be batched", () => {
  expect(bulkOps(hit("hit:1:a"))).toEqual(["acquire", "dismiss"]);
  // Accept is bound to the SHA-256 of a viewed file, so it never appears.
  expect(bulkOps(action(7, ["accept", "reject", "open"]))).toEqual(["reject"]);
  expect(bulkEntry(action(7, ["dismiss"]), "dismiss")).toEqual({ item_id: "action:7", op: "dismiss", expected_revision: 3 });
  const unrevised = action(7, ["dismiss"]);
  delete unrevised.revision;
  expect(bulkOps(unrevised)).toEqual([]);
  expect(bulkOps({ ...hit("retraction:x"), kind: "retraction", ops: ["dismiss"] } as TriageSnapshotItem)).toEqual([]);
  expect(bulkOps({ ...hit("pdf_grab:x"), kind: "pdf_grab", ops: ["dismiss"] } as TriageSnapshotItem)).toEqual([]);
  expect(bulkOps(hit(`hit:${"a".repeat(MAX_TRIAGE_BATCH_ITEM_ID_CHARS)}`))).toEqual([]);
});

test("the largest legal batch and result fit one frame", () => {
  // A quote is the worst character this encoder can meet inside the id rules
  // short of a control character, which takes six bytes.
  const entries = Array.from({ length: MAX_TRIAGE_DECIDE_BATCH }, (_, index) => {
    const head = `hit:${String(index).padStart(2, "0")}:`;
    return { item_id: head + "\u0001".repeat(MAX_TRIAGE_BATCH_ITEM_ID_CHARS - head.length), op: "dismiss" as const };
  });
  const frame = (type: string, payload: Record<string, unknown>): Record<string, unknown> =>
    ({ protocol: "papio-browser/1", type, msg_id: "batch-frame-01", seq: 1, payload: { request_id: "r".repeat(64), ...payload } });
  const frames = [
    frame("triage_decide_batch", { entries }),
    frame("triage_decide_batch_result", {
      results: entries.map(({ item_id }) => ({ item_id, outcome: "error", detail: "\u0001".repeat(MAX_TRIAGE_BATCH_DETAIL_CHARS) })),
    }),
  ];
  for (const candidate of frames) {
    expect(new TextEncoder().encode(JSON.stringify(candidate)).byteLength).toBeLessThan(MAX_BROWSER_MESSAGE_BYTES);
    expect(() => parseBrowserMessage(candidate)).not.toThrow();
  }
  expect(isTriageDecideBatchEntries([...entries, { item_id: "hit:1:extra", op: "dismiss" }])).toBe(false);
  expect(isTriageDecideBatchEntries([{ item_id: "hit:1:a", op: "acquire" }, { item_id: "hit:1:a", op: "dismiss" }])).toBe(false);
});

test("every dismiss frame leaves before the first reply", async () => {
  const sizes: number[] = [];
  const items = Array.from({ length: 120 }, (_, index) => hit(`hit:1:${index}`));
  const pending = decideInBatches(items, "dismiss", (entries) => {
    sizes.push(entries.length);
    return applyAll(entries);
  });
  // Synchronous on purpose: a page being hidden may not live past an await.
  expect(sizes).toEqual([50, 50, 20]);
  expect((await pending).every((outcome) => outcome.status === "applied")).toBe(true);
});

test("acquire goes out in small frames and stops when one gets no answer", async () => {
  const sizes: number[] = [];
  const items = Array.from({ length: 25 }, (_, index) => hit(`hit:1:${index}`));
  const outcomes = await decideInBatches(items, "acquire", async (entries) => {
    sizes.push(entries.length);
    if (sizes.length === 2) return { ok: false, error: { code: "timeout", message: "The daemon did not answer" } };
    return applyAll(entries);
  });
  expect(sizes).toEqual([10, 10]);
  expect(outcomes.filter((outcome) => outcome.status === "applied")).toHaveLength(10);
  expect(outcomes.filter((outcome) => outcome.unknown === true)).toHaveLength(10);
  expect(outcomes.at(-1)?.message).toContain("Not sent");
});

test("a reply that skips an item never counts as applied", async () => {
  const outcomes = await decideInBatches([hit("hit:1:a"), hit("hit:1:b")], "dismiss", async () =>
    ({ ok: true, results: [{ item_id: "hit:1:b", outcome: "applied" }] }));
  expect(outcomes.map((outcome) => outcome.status)).toEqual(["failed", "applied"]);
});
