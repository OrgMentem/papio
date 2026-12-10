// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The offscreen document's save handler (src/offscreen-save.ts): it answers
// only the extension's own worker, rebuilds the PDF from ordered chunks within
// the page's cap, and revokes its one blob URL.
import { expect, test } from "bun:test";
import { AGENT_PDF_MAX_BYTES, OFFSCREEN_SAVE_CHANNEL, offscreenSaveHandler, type OffscreenSaveMessage } from "../src/offscreen-save";

const runtimeID = "papio-extension-id";
const worker = { id: runtimeID };
const channel = OFFSCREEN_SAVE_CHANNEL;
const base64 = (bytes: Uint8Array) => Buffer.from(bytes).toString("base64");
const pdf = (size: number) => {
  const body = new Uint8Array(size);
  body.set([0x25, 0x50, 0x44, 0x46, 0x2d]);
  for (let i = 5; i < size; i++) body[i] = i % 251;
  return body;
};

function document() {
  const blobs: Blob[] = [];
  const revoked: string[] = [];
  const handle = offscreenSaveHandler(runtimeID, {
    create: blob => { blobs.push(blob); return `blob:chrome-extension://${runtimeID}/${blobs.length}`; },
    revoke: url => { revoked.push(url); },
  });
  const send = (message: OffscreenSaveMessage, sender: { id?: string; tab?: unknown } = worker) => handle(message, sender);
  return { blobs, revoked, send, handle };
}

test("a save rebuilt from its ordered chunks becomes one PDF blob, revoked on request", async () => {
  const d = document();
  const body = pdf(3000);
  expect(d.send({ channel, op: "begin", save: "s1", bytes: body.length, chunks: 2 })).toEqual({ ok: true });
  expect(d.send({ channel, op: "chunk", save: "s1", index: 0, base64: base64(body.subarray(0, 2000)) })).toEqual({ ok: true });
  expect(d.send({ channel, op: "chunk", save: "s1", index: 1, base64: base64(body.subarray(2000)) })).toEqual({ ok: true });
  const made = d.send({ channel, op: "url", save: "s1" });
  expect(made).toEqual({ ok: true, url: `blob:chrome-extension://${runtimeID}/1` });
  expect(d.blobs[0]!.type).toBe("application/pdf");
  expect(new Uint8Array(await d.blobs[0]!.arrayBuffer())).toEqual(body);
  expect(d.send({ channel, op: "revoke", save: "s1" })).toEqual({ ok: true });
  expect(d.revoked).toEqual([`blob:chrome-extension://${runtimeID}/1`]);
  // The save is gone: its address cannot be asked for again.
  expect(d.send({ channel, op: "url", save: "s1" })).toEqual({ ok: false, reason: "stale" });
});

test("only the extension's own worker is answered", () => {
  const d = document();
  const begin: OffscreenSaveMessage = { channel, op: "begin", save: "s1", bytes: 10, chunks: 1 };
  expect(d.send(begin, { id: "another-extension" })).toBeUndefined();
  expect(d.send(begin, { id: runtimeID, tab: { id: 77 } })).toBeUndefined();
  expect(d.send(begin, {})).toBeUndefined();
  expect(d.handle({ channel: "something_else", op: "begin", save: "s1", bytes: 10, chunks: 1 }, worker)).toBeUndefined();
  expect(d.handle("not an object", worker)).toBeUndefined();
});

test("a chunk out of order, a body larger than declared, or a body that is not a PDF makes no blob", () => {
  const d = document();
  const body = pdf(100);
  d.send({ channel, op: "begin", save: "s1", bytes: 100, chunks: 2 });
  expect(d.send({ channel, op: "chunk", save: "s1", index: 1, base64: base64(body.subarray(50)) })).toEqual({ ok: false, reason: "invalid" });
  expect(d.send({ channel, op: "url", save: "s1" })).toEqual({ ok: false, reason: "stale" });

  d.send({ channel, op: "begin", save: "s2", bytes: 50, chunks: 1 });
  expect(d.send({ channel, op: "chunk", save: "s2", index: 0, base64: base64(body) })).toEqual({ ok: false, reason: "too_large" });

  const html = new TextEncoder().encode("<html>sign in</html>");
  d.send({ channel, op: "begin", save: "s3", bytes: html.length, chunks: 1 });
  d.send({ channel, op: "chunk", save: "s3", index: 0, base64: base64(html) });
  expect(d.send({ channel, op: "url", save: "s3" })).toEqual({ ok: false, reason: "incomplete" });

  d.send({ channel, op: "begin", save: "s4", bytes: 100, chunks: 2 });
  d.send({ channel, op: "chunk", save: "s4", index: 0, base64: base64(body.subarray(0, 50)) });
  expect(d.send({ channel, op: "url", save: "s4" })).toEqual({ ok: false, reason: "incomplete" });
  expect(d.blobs).toHaveLength(0);
});

test("the declared size is held to the page's 100 MiB cap", () => {
  const d = document();
  expect(d.send({ channel, op: "begin", save: "s1", bytes: AGENT_PDF_MAX_BYTES, chunks: 100 })).toEqual({ ok: true });
  expect(d.send({ channel, op: "begin", save: "s2", bytes: AGENT_PDF_MAX_BYTES + 1, chunks: 101 })).toEqual({ ok: false, reason: "invalid" });
});

test("a new save revokes the blob of the one before", () => {
  const d = document();
  const body = pdf(10);
  d.send({ channel, op: "begin", save: "s1", bytes: 10, chunks: 1 });
  d.send({ channel, op: "chunk", save: "s1", index: 0, base64: base64(body) });
  const made = d.send({ channel, op: "url", save: "s1" });
  d.send({ channel, op: "begin", save: "s2", bytes: 10, chunks: 1 });
  if (made?.ok !== true || made.url === undefined) throw new Error("the first save made no blob");
  expect(d.revoked).toEqual([made.url]);
});
