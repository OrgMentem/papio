// The popup's "Auto-fetch new Zotero items" switch. The daemon owns the
// setting; the section stays hidden unless it reports something to switch.

export interface ZoteroAutoFetchState {
  available: boolean;
  enabled: boolean;
}

/** Reads the switch, or sets it when `enabled` is given. Undefined means the
 * daemon did not answer. */
export async function requestZoteroAutoFetch(
  enabled?: boolean,
): Promise<ZoteroAutoFetchState | undefined> {
  try {
    const reply: unknown = await chrome.runtime.sendMessage({
      type: "papio.zotero.autoFetch",
      ...(enabled === undefined ? {} : { enabled }),
    });
    if (typeof reply !== "object" || reply === null) return undefined;
    const value = reply as Record<string, unknown>;
    if (
      value["ok"] !== true ||
      typeof value["available"] !== "boolean" ||
      typeof value["enabled"] !== "boolean"
    )
      return undefined;
    return { available: value["available"], enabled: value["enabled"] };
  } catch {
    return undefined;
  }
}

/** Paints the switch. A failed change puts the box back and says so, because
 * the box must show what the daemon does. */
export function renderZoteroAutoFetch(
  doc: Document,
  state: ZoteroAutoFetchState | undefined,
  announce: (message: string) => void,
  request: (
    enabled: boolean,
  ) => Promise<ZoteroAutoFetchState | undefined> = requestZoteroAutoFetch,
): void {
  const section = doc.getElementById("zotero-auto-fetch");
  const toggle = doc.getElementById(
    "zotero-auto-fetch-toggle",
  ) as HTMLInputElement | null;
  if (section === null || toggle === null) return;
  // A change is on its way; its own reply repaints the box.
  if (toggle.disabled) return;
  section.hidden = state?.available !== true;
  toggle.checked = state?.enabled === true;
  toggle.onchange = () => {
    const wanted = toggle.checked;
    toggle.disabled = true;
    void request(wanted).then((next) => {
      toggle.disabled = false;
      if (next === undefined) {
        toggle.checked = !wanted;
        announce("Could not change Zotero auto-fetch. Try again.");
        return;
      }
      renderZoteroAutoFetch(doc, next, announce, request);
    });
  };
}
