// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
import { expect, test } from "bun:test";
import { HandoffPreparation, HandoffScheduler } from "../src/handoff-scheduler";

test("nested wakes retain distinct origins and retry an active scope before external waiters resume", async () => {
  const events: (string | undefined)[] = [];
  const gate = Promise.withResolvers<void>();
  const scheduler = new HandoffScheduler({
    async drive() {},
    current: () => true,
    async explicit() {},
    settled() {},
    async automatic(scope) {
      events.push(scope);
      if (events.length === 1) await gate.promise;
    },
  });
  const first = scheduler.release({ scope: "a", wait: false });
  const external = scheduler.release({ scope: "b", wait: true }).then(() => events.push("ready"));
  await scheduler.release({ scope: "b", wait: false });
  await scheduler.release({ scope: "a", wait: false });
  await scheduler.release({ scope: undefined, wait: false });
  expect(events).toEqual(["a"]);
  gate.resolve();
  await Promise.all([first, external]);
  expect(events).toEqual(["a", "b", "a", undefined, "ready"]);
});

test("an operator request cannot transfer to a replacement offer while another pass runs", async () => {
  const gate = Promise.withResolvers<void>();
  let current = { id: "paper" };
  const opened: object[] = [];
  const scheduler = new HandoffScheduler({
    async drive() {},
    automatic: () => gate.promise,
    current: job => current === job,
    async explicit(job) { opened.push(job); },
    settled() {},
  });
  const first = scheduler.release({ scope: undefined, wait: false });
  const stale = scheduler.release({ explicit: current });
  current = { ...current };
  const fresh = scheduler.release({ explicit: current });
  gate.resolve();
  await Promise.all([first, stale, fresh]);
  expect(opened).toHaveLength(1);
  expect(opened[0]).toBe(current);
});

test("a failed drive releases deferred evidence and does not poison the next drive", async () => {
  const events: string[] = [];
  const scheduler: HandoffScheduler<object> = new HandoffScheduler({
    async drive() {
      events.push("drive");
      if (events.length !== 1) return;
      await scheduler.release({ scope: "a", wait: false });
      events.push("failed");
      throw new Error("interrupted");
    },
    async automatic(scope) { events.push(scope ?? "global"); },
    current: () => true,
    async explicit() {},
    settled() { scheduler.resume(); },
  });
  const first = scheduler.drive();
  const second = scheduler.drive();
  await expect(first).rejects.toThrow("interrupted");
  await second;
  expect(events).toEqual(["drive", "failed", "a", "drive"]);
  expect(scheduler.busy).toBe(false);
});

test("a preparation is spent once, joins a read in flight and drops a discarded or failed one", async () => {
  const preparation = new HandoffPreparation<{ id: string }, string>(() => 0, 10, 100);
  const read = Promise.withResolvers<string>();
  const page = { id: "a" };
  preparation.start(page, () => read.promise);
  const joined = preparation.take(page);
  expect(await preparation.take(page)).toBeUndefined();
  read.resolve("normal");
  expect(await joined).toBe("normal");
  // The spent page is remembered, so it is not read ahead again.
  expect(preparation.usable(held => held === page)).toBeUndefined();
  expect(preparation.holds(held => held === page)).toBe(true);

  const replaced = Promise.withResolvers<string>();
  preparation.start(page, () => replaced.promise);
  const stale = preparation.take(page);
  preparation.discard(held => held === page);
  replaced.resolve("normal");
  expect(await stale).toBeUndefined();

  preparation.start(page, async () => { throw new Error("frame removed"); });
  expect(await preparation.take(page)).toBeUndefined();
});

test("a read that does not answer expires before a finished result does", async () => {
  let now = 0;
  const preparation = new HandoffPreparation<{ id: string }, string>(() => now, 10, 100);
  const page = { id: "a" };
  preparation.start(page, () => new Promise(() => {}));
  now = 10;
  expect(preparation.usable(() => true)).toBeUndefined();
  expect(await preparation.take(page)).toBeUndefined();

  preparation.start(page, async () => "normal");
  for (let i = 0; i < 5; i += 1) await Promise.resolve();
  now = 109;
  expect(preparation.usable(() => true)).toBe(page);
  now = 110;
  expect(preparation.usable(() => true)).toBeUndefined();
});
