// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The build stamp must name the source a bundle came from, or name nothing.

import { afterEach, beforeEach, expect, test } from "bun:test";
import { appendFileSync, cpSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { Bridge, type BridgeDeps, type NativePort } from "../src/background";
import { parseBrowserMessage } from "../src/protocol";
import { emptyStore } from "../src/state";
import { FakeDownloads } from "./fake-downloads";
import { ChromeTabsFake, FakeEmitter } from "./fake-tabs";

const extensionDir = join(import.meta.dir, "..");
const REVISION = "0123456789abcdef0123456789abcdef01234567";
const SPAWN_TIMEOUT_MS = 30_000;

let root = "";
beforeEach(() => {
  root = realpathSync(mkdtempSync(join(tmpdir(), "papio-build-revision-")));
});
afterEach(() => {
  rmSync(root, { recursive: true, force: true });
});

function run(cwd: string, command: string[], revision?: string) {
  const result = Bun.spawnSync(command, {
    cwd,
    // Only what the tools need: no developer git config, hooks or signing key,
    // and no repository above `root` (git never looks inside a ceiling).
    env: {
      PATH: process.env.PATH,
      HOME: root,
      GIT_CONFIG_NOSYSTEM: "1",
      GIT_CEILING_DIRECTORIES: dirname(root),
      ...(revision === undefined ? {} : { PAPIO_EXTENSION_REVISION: revision }),
    },
    stdout: "pipe",
    stderr: "pipe",
  });
  return { ok: result.success, out: result.stdout.toString().trim(), err: result.stderr.toString() };
}

function git(cwd: string, ...args: string[]): string {
  const result = run(cwd, ["git", "-c", "user.name=t", "-c", "user.email=t@example.org", ...args]);
  if (!result.ok) throw new Error(result.err);
  return result.out;
}

const printRevision = (cwd: string, revision?: string) =>
  run(cwd, [process.execPath, "--no-install", "build.ts", "--print-revision"], revision);

/** The few files that --print-revision loads, at `<parent>/extension`. */
function stageSources(parent: string): string {
  const dir = join(parent, "extension");
  for (const path of ["build.ts", "src/build-revision.ts", "tools/page-spike-delivery.ts"]) {
    mkdirSync(dirname(join(dir, path)), { recursive: true });
    cpSync(join(extensionDir, path), join(dir, path));
  }
  return dir;
}

function committedCheckout(): { dir: string; head: string } {
  const dir = stageSources(root);
  mkdirSync(join(dir, "docs"));
  writeFileSync(join(dir, "docs/notes.md"), "notes\n");
  git(root, "init", "-q");
  git(root, "add", "-A");
  git(root, "commit", "-q", "-m", "seed");
  return { dir, head: git(root, "rev-parse", "HEAD") };
}

test("a checkout reports HEAD, and only changed build inputs make it dirty", () => {
  const { dir, head } = committedCheckout();
  expect(printRevision(dir).out).toBe(head);

  appendFileSync(join(dir, "docs/notes.md"), "edited\n");
  mkdirSync(join(dir, "dist"));
  writeFileSync(join(dir, "dist/background.js"), "generated\n");
  writeFileSync(join(root, "unrelated.txt"), "untracked\n");
  expect(printRevision(dir).out).toBe(head);

  writeFileSync(join(dir, "src/new-module.ts"), "export {};\n");
  expect(printRevision(dir).out).toBe(`${head}_dirty`);
  rmSync(join(dir, "src/new-module.ts"));

  appendFileSync(join(dir, "tools/page-spike-delivery.ts"), "// edited\n");
  git(root, "add", "-A");
  expect(printRevision(dir).out).toBe(`${head}_dirty`);
}, SPAWN_TIMEOUT_MS);

test("a copy inside another repository does not take that repository's HEAD", () => {
  git(root, "init", "-q");
  git(root, "commit", "-q", "--allow-empty", "-m", "someone else");
  const untracked = printRevision(stageSources(root));
  expect(untracked.ok).toBe(true);
  expect(untracked.out).toBe("");

  const nested = stageSources(join(root, "vendor"));
  git(root, "add", "-A");
  git(root, "commit", "-q", "-m", "vendored");
  expect(printRevision(nested).out).toBe("");
}, SPAWN_TIMEOUT_MS);

test("an explicit revision must be well formed and must not contradict the checkout", () => {
  const { dir, head } = committedCheckout();
  expect(printRevision(dir, head).out).toBe(head);
  expect(printRevision(dir, REVISION).ok).toBe(false);

  const detached = stageSources(join(root, "stage"));
  rmSync(join(root, ".git"), { recursive: true });
  expect(printRevision(detached).out).toBe("");
  expect(printRevision(detached, `${REVISION}_dirty`).out).toBe(`${REVISION}_dirty`);
  for (const invalid of ["", "HEAD", REVISION.slice(1), REVISION.toUpperCase(), `${REVISION}-dirty`, `${REVISION}\n`]) {
    const result = printRevision(detached, invalid);
    expect(result.ok).toBe(false);
    expect(result.err).toContain("PAPIO_EXTENSION_REVISION");
  }
}, SPAWN_TIMEOUT_MS);

test("a staged build carries the explicit revision into both browser workers", () => {
  const stage = join(root, "extension");
  mkdirSync(stage);
  for (const input of ["src", "tools", "icons"]) symlinkSync(join(extensionDir, input), join(stage, input));
  for (const input of ["manifest.json", "build.ts"]) cpSync(join(extensionDir, input), join(stage, input));

  const built = run(stage, [process.execPath, "--no-install", "build.ts"], `${REVISION}_dirty`);
  if (!built.ok) throw new Error(built.err);
  for (const worker of ["dist/background.js", "firefox/dist/background.js"]) {
    const bundle = readFileSync(join(stage, worker), "utf8");
    expect(bundle).toContain(`${REVISION}_dirty`);
    expect(bundle).not.toContain("__PAPIO_BUILD_REVISION__");
  }
}, SPAWN_TIMEOUT_MS);

async function helloFeatures(firefox: boolean): Promise<unknown> {
  const posted: object[] = [];
  const port: NativePort = {
    postMessage: (message) => { posted.push(message); },
    disconnect: () => {},
    onMessage: new FakeEmitter<[unknown]>(),
    onDisconnect: new FakeEmitter<[]>(),
  };
  const deps: BridgeDeps = {
    firefox,
    connectNative: () => port,
    manifestVersion: "0.1.0",
    randomUUID: () => crypto.randomUUID(),
    now: () => 1_700_000_000_000,
    setTimeout: () => {},
    backend: { load: async () => emptyStore(), save: async () => {} },
    tabs: new ChromeTabsFake(),
    downloads: new FakeDownloads(),
    adapterSpecs: [],
    scripting: { executeScript: async () => [] },
    permissions: { contains: async () => true },
    settings: {
      getTermsConsent: async () => undefined,
      setTermsConsent: async () => {},
      getHandoffSurface: async () => "in-window",
      getInPageToast: async () => false,
    },
    action: { setBadgeText: async () => {}, setBadgeBackgroundColor: async () => {} },
    alarms: { create: () => {}, onAlarm: new FakeEmitter<[{ name: string }]>() },
  };
  await new Bridge(deps).start();
  // The strict parser enforces the feature name, length and count limits that
  // a daemon from before this feature applies.
  return parseBrowserMessage(posted[0]).payload["features"];
}

test("hello names the build on both browser families and adds nothing when it is unknown", async () => {
  const stamped = globalThis as typeof globalThis & { __PAPIO_BUILD_REVISION__?: string };
  for (const firefox of [false, true]) {
    const unstamped = await helloFeatures(firefox);
    stamped.__PAPIO_BUILD_REVISION__ = `${REVISION}_dirty`;
    try {
      expect(await helloFeatures(firefox)).toEqual([`build_${REVISION}_dirty`, ...(unstamped as string[])]);
    } finally {
      delete stamped.__PAPIO_BUILD_REVISION__;
    }
  }
});
