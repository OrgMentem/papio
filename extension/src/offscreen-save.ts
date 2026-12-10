// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Saving a PDF the page fetched (dev/plans/agent-actions-v2/spec.md, section
// 5). An MV3 service worker has no URL.createObjectURL, and a data: URL above
// Chrome's 2 MiB URL limit fails, so the worker hands the bytes to an
// offscreen document (reason BLOBS, no visible surface). The document builds
// one blob URL; the worker downloads it and owns the download by the returned
// id. Worker and document exchange only these messages.

export const OFFSCREEN_SAVE_CHANNEL = "papio_offscreen_save_v1";
/** The page function's own cap on a PDF it reads (agent-page.ts pdf_begin). */
export const AGENT_PDF_MAX_BYTES = 100 * 1024 * 1024;

export type OffscreenSaveMessage =
  | { channel: typeof OFFSCREEN_SAVE_CHANNEL; op: "begin"; save: string; bytes: number; chunks: number }
  | { channel: typeof OFFSCREEN_SAVE_CHANNEL; op: "chunk"; save: string; index: number; base64: string }
  | { channel: typeof OFFSCREEN_SAVE_CHANNEL; op: "url"; save: string }
  | { channel: typeof OFFSCREEN_SAVE_CHANNEL; op: "revoke"; save: string };

export type OffscreenSaveReply = { ok: true; url?: string } | { ok: false; reason: string };

interface PendingSave {
  save: string;
  bytes: number;
  chunks: number;
  received: number;
  size: number;
  parts: Uint8Array[];
  url?: string;
}

/** The document's message handler. It answers only the extension's own worker
 * (same extension id, no tab), keeps one save at a time, and returns
 * undefined for any message that is not on its channel. */
export function offscreenSaveHandler(
  runtimeID: string,
  urls: { create(blob: Blob): string; revoke(url: string): void },
): (message: unknown, sender: { id?: string; tab?: unknown }) => OffscreenSaveReply | undefined {
  let current: PendingSave | undefined;
  const drop = (): void => {
    if (current?.url !== undefined) urls.revoke(current.url);
    current = undefined;
  };
  const refuse = (reason: string): OffscreenSaveReply => {
    drop();
    return { ok: false, reason };
  };
  return (raw, sender) => {
    if (typeof raw !== "object" || raw === null) return undefined;
    const message = raw as Record<string, unknown>;
    if (message["channel"] !== OFFSCREEN_SAVE_CHANNEL) return undefined;
    if (sender.id !== runtimeID || sender.tab !== undefined) return undefined;
    const save = message["save"];
    if (typeof save !== "string" || save === "") return { ok: false, reason: "invalid" };
    switch (message["op"]) {
      case "begin": {
        const bytes = message["bytes"], chunks = message["chunks"];
        drop();
        if (typeof bytes !== "number" || !Number.isSafeInteger(bytes) || bytes < 5 || bytes > AGENT_PDF_MAX_BYTES ||
          typeof chunks !== "number" || !Number.isSafeInteger(chunks) || chunks < 1 || chunks > bytes) return refuse("invalid");
        current = { save, bytes, chunks, received: 0, size: 0, parts: [] };
        return { ok: true };
      }
      case "chunk": {
        if (current?.save !== save || current.url !== undefined) return refuse("stale");
        const index = message["index"], base64 = message["base64"];
        if (index !== current.received || typeof base64 !== "string") return refuse("invalid");
        let part: Uint8Array;
        try {
          const binary = atob(base64);
          part = new Uint8Array(binary.length);
          for (let offset = 0; offset < binary.length; offset++) part[offset] = binary.charCodeAt(offset);
        } catch {
          return refuse("invalid");
        }
        if (current.size + part.length > current.bytes) return refuse("too_large");
        current.parts.push(part);
        current.size += part.length;
        current.received++;
        return { ok: true };
      }
      case "url": {
        if (current?.save !== save) return refuse("stale");
        if (current.url !== undefined) return { ok: true, url: current.url };
        const first = current.parts[0];
        const pdf = first !== undefined && first.length >= 5 && first[0] === 0x25 && first[1] === 0x50 &&
          first[2] === 0x44 && first[3] === 0x46 && first[4] === 0x2d;
        if (current.received !== current.chunks || current.size !== current.bytes || !pdf) return refuse("incomplete");
        const blob = new Blob(current.parts as BlobPart[], { type: "application/pdf" });
        current.parts = [];
        current.url = urls.create(blob);
        return { ok: true, url: current.url };
      }
      case "revoke":
        if (current?.save === save) drop();
        return { ok: true };
      default:
        return { ok: false, reason: "invalid" };
    }
  };
}
