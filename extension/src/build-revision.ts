// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The source revision a worker bundle was built from: 40 lowercase hex digits,
// plus `_dirty` when the build inputs differed from that commit. Unknown is
// null and is never advertised, so a peer cannot mistake a guess for a build.

/** Replaced by extension/build.ts in bundles; unset in source-mode tests. */
declare const __PAPIO_BUILD_REVISION__: string | null;

const REVISION = /^[0-9a-f]{40}(?:_dirty)?$/;

/** Tracked and untracked paths, relative to extension/, that decide what the
 * shipped bundles contain. Keep in step with build.ts and with every import
 * from src/ that leaves src/. Docs, tests and generated output are not inputs. */
const BUILD_INPUTS = [
  "src",
  "icons",
  "manifest.json",
  "build.ts",
  "package.json",
  "tsconfig.json",
  "tools/page-spike-delivery.ts",
] as const;

/** Trimmed stdout of one git command run in extension/, or null if it failed. */
export type GitQuery = (...args: string[]) => string | null;

function revisionFromGit(git: GitQuery): string | null {
  // A source archive unpacked inside some other repository must not take that
  // repository's HEAD, so this directory has to be its tracked extension/.
  if (git("rev-parse", "--show-prefix") !== "extension/") return null;
  if (git("ls-files", "--error-unmatch", "--", "build.ts") === null) return null;
  const head = git("rev-parse", "--verify", "HEAD");
  const changes = git("status", "--porcelain", "--untracked-files=all", "--", ...BUILD_INPUTS);
  if (head === null || changes === null || !REVISION.test(head)) return null;
  return changes === "" ? head : `${head}_dirty`;
}

/** Build-time only. `explicit` is PAPIO_EXTENSION_REVISION, for a staged copy
 * that has no repository of its own. Where git can answer, the two must agree. */
export function resolveBuildRevision(explicit: string | undefined, git: GitQuery): string | null {
  if (explicit !== undefined && !REVISION.test(explicit)) {
    throw new Error("PAPIO_EXTENSION_REVISION must be 40 lowercase hex digits, optionally followed by _dirty");
  }
  const derived = revisionFromGit(git);
  if (explicit !== undefined && derived !== null && explicit !== derived) {
    throw new Error(`PAPIO_EXTENSION_REVISION is ${explicit}, but this checkout is ${derived}`);
  }
  return explicit ?? derived;
}

/** The hello feature that names this worker's build; empty when unknown. */
export function buildRevisionFeatures(): string[] {
  return typeof __PAPIO_BUILD_REVISION__ === "string" ? [`build_${__PAPIO_BUILD_REVISION__}`] : [];
}
