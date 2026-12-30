// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

type Scope = string | undefined;

interface HandoffPasses<Job extends object> {
  drive(): Promise<void>;
  automatic(scope: Scope): Promise<void>;
  current(job: Job): boolean;
  explicit(job: Job): Promise<void>;
  settled(queue: "drive" | "handoff"): void;
}

/** Worker-local serialization only. The worker owns eligibility, leases and effects. */
export class HandoffScheduler<Job extends object> {
  private driveTail = Promise.resolve();
  private driving = false;
  private releasing = false;
  private settledWait: { promise: Promise<void>; resolve(): void } | undefined;
  // undefined is a real global wake, not an empty queue or a union of origins.
  private readonly scopes = new Set<Scope>();

  constructor(private readonly passes: HandoffPasses<Job>) {}

  get busy(): boolean {
    return this.driving || this.releasing;
  }

  async drive(): Promise<void> {
    const queued = this.driveTail.then(async () => {
      this.driving = true;
      try {
        await this.passes.drive();
      } finally {
        this.driving = false;
        this.passes.settled("drive");
      }
    });
    // Propagate failure to this caller without poisoning subsequent passes.
    this.driveTail = queued.catch(() => undefined);
    await queued;
  }

  resume(): void {
    const next = this.scopes.values().next();
    if (!this.busy && !next.done) void this.release({ scope: next.value, wait: false });
  }

  private untilSettled(): Promise<void> {
    return (this.settledWait ??= Promise.withResolvers<void>()).promise;
  }

  async release(request: { scope: Scope; wait: boolean } | { explicit: Job }): Promise<void> {
    if ("explicit" in request) {
      // Never enqueue operator authority. Recheck the exact offer after contention.
      while (this.releasing) await this.untilSettled();
      if (!this.passes.current(request.explicit)) return;
    } else {
      this.scopes.add(request.scope);
      if (this.busy) {
        // Only an external caller can wait. A nested wake would await itself.
        if (request.wait) await this.untilSettled();
        return;
      }
    }

    this.releasing = true;
    try {
      if ("explicit" in request) await this.passes.explicit(request.explicit);
      for (const scope of this.scopes) {
        // Delete before dispatch so a wake during the pass gets another turn.
        this.scopes.delete(scope);
        await this.passes.automatic(scope);
      }
    } finally {
      this.releasing = false;
      this.settledWait?.resolve();
      this.settledWait = undefined;
      this.passes.settled("handoff");
    }
  }
}

interface PreparedSlot<Page extends object, Result> {
  readonly page: Page;
  readonly startedAt: number;
  readonly result: Promise<Result | undefined>;
  pending: boolean;
  taken: boolean;
  discarded: boolean;
}

/** One read-only result, read ahead for the job that drives next. It carries
 * no authority: a lost, stale or late result costs one fresh read. */
export class HandoffPreparation<Page extends object, Result> {
  private slot: PreparedSlot<Page, Result> | undefined;

  constructor(
    private readonly now: () => number,
    private readonly pendingMs: number,
    private readonly resultMs: number,
  ) {}

  /** True once this page was read ahead, even when the result is spent. The
   * same document is never read ahead twice. */
  holds(matches: (page: Page) => boolean): boolean {
    return this.slot !== undefined && matches(this.slot.page);
  }

  /** The page whose result can still be taken. */
  usable(matches: (page: Page) => boolean): Page | undefined {
    const slot = this.slot;
    if (slot === undefined || slot.taken || !matches(slot.page) ||
        this.now() - slot.startedAt >= (slot.pending ? this.pendingMs : this.resultMs)) return undefined;
    return slot.page;
  }

  start(page: Page, read: () => Promise<Result>): void {
    const slot: PreparedSlot<Page, Result> = {
      page, startedAt: this.now(), pending: true, taken: false, discarded: false,
      result: read().catch(() => undefined).finally(() => { slot.pending = false; }),
    };
    this.slot = slot;
  }

  /** Spend the result once, joining a read that is still in flight. */
  async take(page: Page): Promise<Result | undefined> {
    const slot = this.slot;
    if (slot === undefined || this.usable(held => held === page) === undefined) return undefined;
    slot.taken = true;
    const result = await slot.result;
    return slot.discarded ? undefined : result;
  }

  discard(matches: (page: Page) => boolean): void {
    if (this.slot === undefined || !matches(this.slot.page)) return;
    this.slot.discarded = true;
    this.slot = undefined;
  }
}
