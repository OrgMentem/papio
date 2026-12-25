import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { Window } from "happy-dom";

import { handleInboxRuntimeMessage, type Bridge } from "../src/background";
import {
  renderZoteroAutoFetch,
  type ZoteroAutoFetchState,
} from "../src/zotero-auto-fetch";

const page = (name: string): string =>
  `chrome-extension://papio-test-id/${name}.html`;
const urls = {
  runtimeID: "papio-test-id",
  inboxURL: page("inbox"),
  popupURL: page("popup"),
  historyURL: page("history"),
  optionsURL: page("options"),
  pageBulkURL: page("page-bulk"),
  toastURL: page("toast"),
};

function popup() {
  const window = new Window();
  window.document.write(
    readFileSync(new URL("../src/popup.html", import.meta.url), "utf8"),
  );
  const doc = window.document as unknown as Document;
  return {
    doc,
    section: doc.getElementById("zotero-auto-fetch")!,
    toggle: doc.getElementById("zotero-auto-fetch-toggle") as HTMLInputElement,
  };
}

async function settle(): Promise<void> {
  for (let i = 0; i < 5; i += 1) await Promise.resolve();
}

test("the Zotero switch stays hidden until the daemon has something to switch", () => {
  const { doc, section, toggle } = popup();
  expect(section.hidden).toBe(true);
  const announce = () => {};
  renderZoteroAutoFetch(doc, undefined, announce);
  expect(section.hidden).toBe(true);
  renderZoteroAutoFetch(doc, { available: false, enabled: false }, announce);
  expect(section.hidden).toBe(true);
  renderZoteroAutoFetch(doc, { available: true, enabled: true }, announce);
  expect(section.hidden).toBe(false);
  expect(toggle.checked).toBe(true);
});

test("the Zotero switch sends the change and shows the daemon's answer", async () => {
  const { doc, toggle } = popup();
  const announced: string[] = [];
  const asked: boolean[] = [];
  let answer: ZoteroAutoFetchState | undefined = {
    available: true,
    enabled: true,
  };
  renderZoteroAutoFetch(
    doc,
    { available: true, enabled: false },
    (message) => announced.push(message),
    async (enabled) => {
      asked.push(enabled);
      return answer;
    },
  );
  toggle.click();
  expect(toggle.disabled).toBe(true);
  // A popup refresh during the change must not repaint the old value.
  renderZoteroAutoFetch(doc, { available: true, enabled: false }, () => {});
  expect(toggle.checked).toBe(true);
  await settle();
  expect(asked).toEqual([true]);
  expect(toggle.disabled).toBe(false);
  expect(toggle.checked).toBe(true);
  expect(announced).toEqual([]);

  answer = undefined;
  toggle.click();
  await settle();
  expect(asked).toEqual([true, false]);
  expect(toggle.checked).toBe(true);
  expect(announced).toEqual([
    "Could not change Zotero auto-fetch. Try again.",
  ]);
});

test("only the popup can read or change Zotero auto-fetch", async () => {
  const calls: (boolean | undefined)[] = [];
  const bridge = {
    requestZoteroAutoFetch: async (enabled?: boolean) => {
      calls.push(enabled);
      return { ok: true, available: true, enabled: enabled === true };
    },
  } as unknown as Bridge;
  const send = (message: unknown, url = urls.popupURL, id = urls.runtimeID) =>
    handleInboxRuntimeMessage(bridge, message, { id, url }, urls);

  for (const [url, id] of [
    [urls.inboxURL, urls.runtimeID],
    ["https://provider.example/article", urls.runtimeID],
    [urls.popupURL, "other-extension"],
  ] as const)
    expect(
      await send({ type: "papio.zotero.autoFetch", enabled: true }, url, id),
    ).toMatchObject({ ok: false, error: { code: "unauthorized" } });
  for (const extra of [{ enabled: "yes" }, { enabled: null }, { other: 1 }])
    expect(
      await send({ type: "papio.zotero.autoFetch", ...extra }),
    ).toMatchObject({ ok: false, error: { code: "invalid_request" } });
  expect(calls).toEqual([]);

  await send({ type: "papio.zotero.autoFetch" });
  await send({ type: "papio.zotero.autoFetch", enabled: false });
  expect(calls).toEqual([undefined, false]);
});
