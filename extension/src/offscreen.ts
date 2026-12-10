// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// The offscreen document (reason BLOBS) that turns PDF bytes the worker read
// from a page into one blob URL for chrome.downloads. It has no visible
// surface; the worker creates it for one save and closes it afterwards. See
// offscreen-save.ts.

import { offscreenSaveHandler } from "./offscreen-save";

const handle = offscreenSaveHandler(chrome.runtime.id, {
  create: (blob) => URL.createObjectURL(blob),
  revoke: (url) => URL.revokeObjectURL(url),
});

chrome.runtime.onMessage.addListener((message, sender, sendResponse) => {
  const reply = handle(message, sender);
  if (reply === undefined) return false;
  sendResponse(reply);
  return false;
});
