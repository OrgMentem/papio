# ADR-0034: Profile snapshot and restore

Status: Proposed (2026-12-25). Implemented for the owner's review.

## Problem

A bundle carries one acquisition. Nothing carries a profile. The queue,
history, watches, delivery requests and notification state are in a live WAL
database; validated PDFs are in `artifacts/`; campaign and batch manifests are
JSON files; the config is somewhere else. Copying the data directory while the
daemon runs can miss the WAL and gives no way to tell a good copy from a bad
one. It also takes captures, logs, caches and unvalidated files along.

## Decision

### 1. One file, `papio-profile-snapshot/1`

A snapshot is an uncompressed tar archive. Its first entry, `manifest.json`,
names the format, the *papio* version and the database schema, and lists every
other entry with its size and SHA-256. A reader refuses an unknown format, a
name the format does not define, and an entry the inventory does not list.
The digests detect damage. They do not authenticate the author, and the file
is not encrypted.

### 2. The daemon writes it

`papio snapshot create` calls `profile.snapshot_v1`. `internal/store/backup.go:BackupTo`
runs `VACUUM INTO` on a separate read-only connection, so the copy is one read
transaction and the daemon keeps writing. Three orderings make the parts agree
(`internal/profilesnapshot/create.go:Create`):

1. Campaign and batch manifests are copied before the database. An older
   manifest repeats a submission that the database deduplicates. A newer one
   would claim jobs the database does not hold.
2. The database is copied next.
3. The PDFs that copy names are read last. They are immutable, their rows
   commit after their bytes are durable, and *papio* never deletes one that a
   job refers to.

The finished file is read back through the restore checks before it gets its
name. It never replaces a file and cannot lie inside the data directory.

### 3. What is left out

- **Credentials, always.** Literal keys and the webhook URL are removed and
  named. References stay, because they hold no secret.
- **Command lines, unless `--include-commands`.** `hooks.on_ready`,
  `agent.command` and library commands are free text that can embed a token,
  and another computer would execute them.
- **Files awaiting validation or review, unless `--include-quarantine`.** Only
  files that open work refers to are ever taken.
- **Captures and logs, unless `--include-diagnostics`.**
- **Always:** the adoption roots, caches, exported bundles, Zotio plan and
  staging files, and `incident.key`. All of them are rebuilt or belong to the
  browser. A restored profile makes a new incident key, so incident
  identifiers from before the move do not match later ones.

A missing or damaged stored PDF fails the snapshot. `--skip-damaged` lists it
instead, so one lost file does not prevent a backup of the rest.

### 4. Restore only creates

`papio snapshot restore` needs a new or empty data directory and a config path
that does not exist. It verifies everything in a staging directory beside the
destination, refuses a schema newer than the binary, applies pending
migrations there, and then renames the result into place. A failure leaves
neither a data directory nor a config.

Paths inside the old data directory are rewritten in the database and the
config. Paths outside it are kept, and reported when they do not exist. Cached
Zotio plans are dropped: each is sealed over absolute paths, and a row without
its file would block that import for good. The next import plans again after it
syncs the library. Restore counts imports whose outcome was never confirmed so
that a person can check those papers in Zotero first.

Restore reports each credential reference that this computer cannot resolve.

### 5. Terminal only

The commands are hidden from MCP. Snapshot writes the complete reading history
to a path the caller names, and untrusted page text reaches agents.

## Limits

A restored profile continues the pending work of the original, including
document delivery. Running both can submit the same request twice. Restore
says so; nothing enforces it.

Snapshot needs free space for a second copy of the database and the finished
file on the destination volume.

## Alternatives

- **Stop the daemon and copy the directory.** Simple, but it takes private
  files along and cannot be verified.
- **SQLite's online backup API.** It copies freed pages and restarts when
  another connection writes. `VACUUM INTO` does neither.
- **Merge into an existing profile.** Rejected: it needs conflict rules for
  every table, and a mistake would damage the profile it is meant to protect.
