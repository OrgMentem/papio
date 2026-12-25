// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The history page's "I have the PDF" picker, worker side. PDF bytes never
// cross native messaging (ADR-0020), so the browser saves a copy of the picked
// file under the reserved papio/supplied/<job_id>/ folder and the daemon reads
// it from there. That copy belongs to no handoff or grab: the bridge asks
// `owns` first, so its download never reaches job or grab correlation.

import { PDF_SUPPLY_FILENAME_RE } from "./protocol";

const SAVE_TIMEOUT_MS = 60_000;

interface SavedItem {
  id: number;
  url?: string | undefined;
  filename?: string | undefined;
  state?: string | undefined;
}

export interface PickedPDFDeps {
  downloads: {
    download(options: { url: string; filename: string; conflictAction: "uniquify"; saveAs: false }): Promise<number>;
    search(query: { id: number }): Promise<SavedItem[]>;
    removeFile(id: number): Promise<void>;
    erase(query: { id: number }): Promise<number[]>;
  };
  setTimeout(callback: () => void, ms: number): unknown;
  randomName(): string;
}

/** Why the browser's copy did not reach the reserved folder. */
export class PickedPDFSaveError extends Error {}

export class PickedPDFs {
  /** Reserved filename by blob URL, from before download() returns an id. */
  private readonly saving = new Map<string, string>();
  private readonly ids = new Set<number>();
  private readonly settled = new Map<number, () => void>();

  constructor(private readonly deps: PickedPDFDeps) {}

  /** True for a download this class started. */
  owns(item: { id: number; url?: string | undefined }): boolean {
    return this.ids.has(item.id) || (item.url !== undefined && this.saving.has(item.url));
  }

  /** The reserved name, for Chrome's onDeterminingFilename. */
  filenameFor(item: { url?: string | undefined }): string | undefined {
    return item.url === undefined ? undefined : this.saving.get(item.url);
  }

  noteChanged(delta: { id: number; state?: { current?: string | undefined } | undefined }): void {
    if (delta.state?.current === "complete" || delta.state?.current === "interrupted") this.settled.get(delta.id)?.();
  }

  /** Save the picked file, hand its name to `use`, then remove the copy. */
  async withSavedCopy<T>(jobID: string, url: string, use: (filename: string) => Promise<T>): Promise<T> {
    const folder = `papio/supplied/${jobID}/`;
    const path = `${folder}${this.deps.randomName()}.pdf`;
    this.saving.set(url, path);
    let id: number | undefined;
    try {
      try {
        id = await this.deps.downloads.download({ url, filename: path, conflictAction: "uniquify", saveAs: false });
      } catch {
        throw new PickedPDFSaveError("The browser could not save a copy of the file.");
      }
      this.ids.add(id);
      const saved = (await this.finished(id)).replaceAll("\\", "/");
      const name = saved.split("/").pop() ?? "";
      if (!saved.endsWith(`/${folder}${name}`) || !PDF_SUPPLY_FILENAME_RE.test(name))
        throw new PickedPDFSaveError("The browser saved the copy in a different folder.");
      return await use(name);
    } finally {
      this.saving.delete(url);
      if (id !== undefined) {
        // The daemon removes the copy it reads, so a missing file is normal.
        await this.deps.downloads.removeFile(id).catch(() => undefined);
        await this.deps.downloads.erase({ id }).catch(() => undefined);
        this.ids.delete(id);
      }
    }
  }

  /** The saved path, once the download has ended. */
  private async finished(id: number): Promise<string> {
    let timedOut = false;
    const ended = new Promise<void>((resolve) => {
      this.settled.set(id, resolve);
      this.deps.setTimeout(() => {
        timedOut = true;
        resolve();
      }, SAVE_TIMEOUT_MS);
    });
    try {
      // The download can end before its id is known here; then no change event
      // follows, so read the item first.
      let [item] = await this.deps.downloads.search({ id });
      if (item?.state === "in_progress") {
        await ended;
        [item] = await this.deps.downloads.search({ id });
      }
      if (item?.state !== "complete" || !item.filename)
        throw new PickedPDFSaveError(timedOut ? "The browser took too long to save a copy of the file." : "The browser could not save a copy of the file.");
      return item.filename;
    } finally {
      this.settled.delete(id);
    }
  }
}
