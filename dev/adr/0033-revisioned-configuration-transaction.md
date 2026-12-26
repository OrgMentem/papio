# ADR-0033: Revisioned configuration transaction and live reload

Status: Proposed (2026-12-25), implemented for the owner's review. It amends
ADR-0030's statement that a configuration change requires a daemon restart:
that now holds for restart-only fields, credentials included.

## Problem

`config.toml` had safe compare-and-swap publication
(`internal/config/save.go:SaveIfUnchangedWithBackup`) and a fail-closed
validator, but no way to read settings without secrets, change one, or load a
change without stopping the daemon. A settings UI would have needed a second
preference store.

## Decision

1. `config.toml` stays the only store. The daemon serves four new methods:
   `config.snapshot_v1`, `config.validate_v1`, `config.apply_v1` and
   `config.reload_v1`. Their results are strict-decoded, so a changed shape
   takes a new method name.
2. The revision is the SHA-256 of the file's bytes. Validate and apply name the
   revision they were made for; another revision is a `conflict`, and the save
   checks the bytes again under the config lock.
3. A patch is a JSON merge patch (RFC 7396) over the TOML tables. It goes
   through the validator that loads the file. Unknown keys and removals of
   absent names are refused.
4. The snapshot withholds literal credentials, command lines (which can embed a
   token) and patron references. A patch may clear a literal credential and
   never set one; `papio config credentials` stays the way to store one.
   `data_dir` is read-only, because it names the running daemon's socket and
   lock.
5. Fields are restart-only unless listed as live. Live are `[notify]` except
   its webhook credential, `[drive]` and `[actions]`. Replacement notification
   services are built before the save and swapped after it, so a failure
   changes neither the file nor the daemon. An operation already running
   finishes under the routing it started with.
6. The running configuration is the startup configuration with only the live
   fields replaced (`internal/config/schema.go:WithReloadable`). Pending
   restarts are computed by comparing it with the file, not remembered.
7. A rewrite that would turn an explicit zero back into a default is refused,
   because the encoder omits those keys. The file must be edited directly.
8. The commands are hidden from MCP with the rest of `papio config`: text from
   a web page must not reach a settings write.

## Alternatives

- **Reload sources, institutions and access mode live.** Rejected for now. The
  bridge, the acquisition service and the resolver chain read them without
  synchronization, and authentication claims and job policies depend on them.
  Each needs its own swap design; the field classification does not change
  shape when one becomes live.
- **A server-side draft between patch and apply.** Rejected: the client holds
  the patch, and the revision already detects a conflict.
- **Browser protocol frames for settings.** Deferred until there is a settings
  page to consume them, behind a feature flag.

## Consequences

Saving re-encodes the file, so comments are lost and the previous bytes are
kept in `config.toml.bak`, as for every existing config writer. Editing the
file by hand and running `papio config reload` keeps comments. A separate
`papio mcp` process keeps the configuration it started with.
