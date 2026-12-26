# Back up or move a profile

`papio snapshot` saves *papio* state, not your Zotero library or managed folder. It creates a new
profile from it. Use it before an experiment, as a backup, or to move to
another computer. Do not copy the data directory of a running daemon: the copy
can be incomplete, and nothing tells you that it is.

## Make a snapshot

```sh
papio snapshot create ~/Backups/papio-2026-12.papio-snapshot
papio snapshot verify ~/Backups/papio-2026-12.papio-snapshot
```

The daemon keeps working while the snapshot is made. *papio* verifies the file
before it reports success, and never replaces an existing file. The disk that
receives the file needs room for the snapshot and a second copy of the
database.

| In the snapshot | Not in the snapshot |
|---|---|
| Jobs, history, watches, delivery requests, notification state | API keys, tokens and webhook URLs |
| Each PDF in the *papio* artifact store, once | Command lines in the config (`--include-commands` keeps them) |
| Campaign and batch manifests | Files that wait for validation or your review (`--include-quarantine` adds them) |
| The config, with credential references | Page captures and logs (`--include-diagnostics` adds them) |
| | Browser downloads awaiting adoption, caches, exported bundles |

The snapshot is **not encrypted**. It holds your papers, your email address
from the config, and a record of what you have been reading. Keep it where you
would keep the profile itself.

If a stored PDF is missing or damaged, *papio* refuses to make the snapshot.
Add `--skip-damaged` to back up everything else.

## Restore

On a computer without a *papio* profile:

```sh
papio snapshot restore papio-2026-12.papio-snapshot
```

Beside an existing profile, name both parts of the new one:

```sh
papio --config ~/papio-test/config.toml snapshot restore papio-2026-12.papio-snapshot --data-dir ~/papio-test/data
```

Restore checks every file first. It refuses a damaged snapshot, a snapshot from
a newer *papio*, a data directory that is not empty, and a config file that
exists. When it refuses, it creates nothing.

Restore then lists what needs you:

- **Credentials** that this computer cannot find. Set each one again with
  `papio config credentials set`.
- **LibKey profiles that switched to `link`.** The snapshot keeps key references
  but removes literal keys. If a profile used a literal key, restore the key
  before switching [LibKey lookups](../reference/config-reference.md#libkey-lookups)
  back to `api`. A shared key does not replace a removed profile key.
- **Commands** that the snapshot left out. Add them to the config again.
- **Folders and programs** in the config that do not exist here.
- **Papers whose file did not travel** because it waited for validation or your
  review. Retry or dismiss them.
- **Zotero imports without a confirmed result.** Look for those papers in
  Zotero before you import them again.

!!! warning "Use one copy"
    A restored profile continues the same pending work, including library
    document-delivery requests. Stop the original with `papio daemon stop` and
    do not use both. For an experiment on a copy, expect it to act on that
    pending work.

Run `papio doctor` afterwards. On a new computer, also run
`papio native-host install` so that the browser extension can reach *papio*.
