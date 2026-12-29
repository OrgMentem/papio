import { expect, test } from "bun:test";
import {
  downloadRoute, isDownloadRoute, pendingGrabIDFor, pendingJobFor, trackedGrabFor, trackedJobFor,
} from "../src/download-tracking";

test("a redirect may match two pending routes but must identify only one job", () => {
  const start = "https://example.org/start";
  const end = "https://cdn.example.org/file";
  const item = { url: `${start}?ticket=1`, finalUrl: `${end}?ticket=2` };
  const jobs = new Map([[start, "a"], [end, "a"]]);
  expect(pendingJobFor(item, jobs)).toBe("a");
  jobs.set(end, "b");
  expect(pendingJobFor(item, jobs)).toBeUndefined();
  expect(pendingGrabIDFor(item, new Map([[end, { grabID: "b" }], [start, { grabID: "a" }]]))).toBe("b");
});

test("a repeated download ID cannot select a job by insertion order", () => {
  const tracks = new Map([["a", { ids: new Set([4, 5]) }], ["b", { ids: new Set([4]) }]]);
  expect(trackedJobFor(4, tracks)).toBeUndefined();
  expect(trackedJobFor(5, tracks)).toBe("a");
  expect(trackedGrabFor(4, tracks)).toBe("a");
});

test("only a bare web route can survive worker restart", () => {
  const signed = "https://user@example.org/file?ticket=1#page=2";
  expect(downloadRoute(signed)).toBe("https://example.org/file");
  expect(isDownloadRoute(signed)).toBe(false);
  expect(isDownloadRoute("file:///file")).toBe(false);
  expect(isDownloadRoute("https://example.org/file")).toBe(true);
});
