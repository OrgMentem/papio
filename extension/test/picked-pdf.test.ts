// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

import { expect, test } from "bun:test";

import { PickedPDFs, PickedPDFSaveError } from "../src/picked-pdf";
import { FakeDownloads } from "./fake-downloads";

const JOB = "job_picked_0001";
const URL_ = "blob:chrome-extension://papio-test-id/0001";
const PATH = `papio/supplied/${JOB}/supplied-abc.pdf`;

function setup(): { downloads: FakeDownloads; picked: PickedPDFs; timers: Array<() => void> } {
  const downloads = new FakeDownloads();
  const timers: Array<() => void> = [];
  const picked = new PickedPDFs({
    downloads,
    setTimeout: (callback) => timers.push(callback),
    randomName: () => "supplied-abc",
  });
  return { downloads, picked, timers };
}

function finish(downloads: FakeDownloads, id: number, filename: string, state = "complete"): void {
  downloads.items.set(id, { id, url: URL_, filename, state });
}

test("the saved copy is named to the daemon, then removed with its history entry", async () => {
  const { downloads, picked } = setup();
  // The download is claimed before its id is known, so no job or grab
  // correlation can take it.
  downloads.afterCreate = (id) => {
    expect(picked.owns({ id, url: URL_ })).toBe(true);
    expect(picked.filenameFor({ url: URL_ })).toBe(PATH);
  };
  const seen: string[] = [];
  const done = picked.withSavedCopy(JOB, URL_, async (name) => {
    seen.push(name);
    expect(downloads.removedFiles).toEqual([]);
    return "answer";
  });
  await Bun.sleep(0);
  expect(seen).toEqual([]);
  finish(downloads, 901, `/home/reader/Downloads/${PATH}`);
  picked.noteChanged({ id: 901, state: { current: "complete" } });

  expect(await done).toBe("answer");
  expect(downloads.started).toEqual([{ url: URL_, filename: PATH, conflictAction: "uniquify", saveAs: false }]);
  expect(seen).toEqual(["supplied-abc.pdf"]);
  expect(downloads.removedFiles).toEqual([901]);
  expect(downloads.erased).toEqual([901]);
  expect(picked.owns({ id: 901, url: URL_ })).toBe(false);
});

test("a copy that ended before its id was known is read from the browser", async () => {
  const { downloads, picked } = setup();
  downloads.afterCreate = (id) => finish(downloads, id, `C:\\Users\\reader\\Downloads\\${PATH.replaceAll("/", "\\")}`);
  expect(await picked.withSavedCopy(JOB, URL_, async (name) => name)).toBe("supplied-abc.pdf");
});

for (const [name, arrange] of [
  ["the browser refuses the download", (d: FakeDownloads) => { d.failDownload = true; }],
  ["the download is interrupted", (d: FakeDownloads) => { d.afterCreate = (id) => finish(d, id, `/d/${PATH}`, "interrupted"); }],
  ["the copy lands in another folder", (d: FakeDownloads) => { d.afterCreate = (id) => finish(d, id, "/d/supplied-abc.pdf"); }],
] as const) {
  test(`the daemon is not asked when ${name}`, async () => {
    const { downloads, picked } = setup();
    arrange(downloads);
    let asked = false;
    await expect(picked.withSavedCopy(JOB, URL_, async () => { asked = true; })).rejects.toBeInstanceOf(PickedPDFSaveError);
    expect(asked).toBe(false);
    expect(picked.owns({ id: 901, url: URL_ })).toBe(false);
  });
}

test("a save that never ends gives up and removes what it started", async () => {
  const { downloads, picked, timers } = setup();
  const done = picked.withSavedCopy(JOB, URL_, async () => undefined);
  // Bun's `rejects` blocks the event loop, so catch here and assert later.
  const failed = done.catch((error: unknown) => error);
  await Bun.sleep(0);
  timers[0]?.();
  expect(String(await failed)).toContain("too long");
  expect(downloads.removedFiles).toEqual([901]);
});
