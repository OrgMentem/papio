# Getting started

*papio* finds scholarly papers, checks each PDF is the paper you asked for, and
offers finished PDFs toward your reference library — into Zotero through
`zotio`, which always shows you a preview before it writes anything, or toward
papis, a plain folder, or your own script through a best-effort
[`on_ready` hook](hooks.md). Hook failures never fail or retry the acquisition job.

## 1. Install

*papio* has two parts: the **CLI & daemon** — it finds papers, validates each PDF, and offers finished artifacts for your library (Zotero through `zotio`, anywhere else through a best-effort [hook](hooks.md) handoff) — and a **browser extension** that hands off publisher-gated downloads from your logged-in browser. Install the CLI, load the extension, then wire them together with `papio init` ([step 2](#2-initialize-the-local-profile)).

### The CLI & daemon

*papio* runs on macOS, Linux, and Windows. For PDF validation it shells out to **Poppler** (`pdftotext`, for text-based identity checks) and, for scanned papers, **Tesseract** (OCR). Poppler is strongly recommended — without it papio can't read a PDF's text and flags candidates for manual review instead of auto-validating. Tesseract is optional: it only matters for image-only/scanned PDFs, and you can turn OCR off with `pdf.ocr_enabled = false`. Structural checks run inside the papio binary and need neither. Install the released binary plus these helpers:

=== "macOS"

    ```bash
    brew install orgmentem/tap/papio   # brew upgrade tracks new releases
    brew install poppler tesseract     # PDF validation + OCR
    ```

=== "Linux"

    **Distro packages** — every [GitHub release](https://github.com/OrgMentem/papio/releases) ships `.deb`, `.rpm`, and `.apk` for amd64/arm64. Download the file for your arch, then install it alongside Poppler/Tesseract:

    ```bash
    # Debian / Ubuntu
    sudo dpkg -i papio_<version>_linux_amd64.deb
    sudo apt install poppler-utils tesseract-ocr

    # Fedora / RHEL / openSUSE
    sudo rpm -i papio_<version>_linux_amd64.rpm
    sudo dnf install poppler-utils tesseract

    # Alpine
    sudo apk add --allow-untrusted papio_<version>_linux_amd64.apk
    sudo apk add poppler-utils tesseract-ocr
    ```

=== "Windows"

    **Scoop** — recommended: it tracks releases directly, so it is current the
    moment one is tagged:

    ```powershell
    scoop bucket add orgmentem https://github.com/OrgMentem/scoop-bucket
    scoop install papio               # scoop update papio tracks new releases
    scoop install poppler tesseract   # PDF validation + OCR
    ```

    **WinGet** — ships with Windows 10 and 11, but trails a release; see the note below:

    ```powershell
    winget install OrgMentem.papio
    winget install oschwartz10612.Poppler        # PDF validation
    winget install UB-Mannheim.TesseractOCR      # OCR (optional)
    ```

    !!! note "WinGet trails a release"
        Every papio release opens a pull request against `microsoft/winget-pkgs`,
        and WinGet serves the new version only once that PR merges — so it lands
        after the tag, and `winget upgrade OrgMentem.papio` finds nothing until
        then. That matters more here than for most tools: the browser extension
        enforces a minimum daemon version, so a daemon far enough behind makes the
        popup report that papio is out of date. If you see that, or you want
        releases as they land, use Scoop or the prebuilt archive below.

=== "Prebuilt binary"

    Every [GitHub release](https://github.com/OrgMentem/papio/releases) ships archives for macOS, Linux, and Windows (amd64/arm64) with cosign-signed checksums and SBOMs. Unpack and put `papio` on your `PATH`:

    - **macOS:** clear the Gatekeeper quarantine — `xattr -d com.apple.quarantine papio`, then `chmod +x papio`
    - **Linux:** `chmod +x papio`
    - **Windows:** unzip and add the folder to your `PATH`

    Install Poppler (and Tesseract for OCR) from your OS package manager — see the macOS / Linux / Windows tabs above.

=== "From source"

    ```sh
    go build ./cmd/papio
    ```

    Requires Poppler (and Tesseract for OCR) on your `PATH` — see the macOS / Linux / Windows tabs above.

### zotio, for Zotero users

Install `zotio` if you want *papio* to import finished PDFs into Zotero. The two
programs are separate installs with separate version numbers. Install and set up
`zotio` before you run `papio init`, so that *papio* can find it.

**Not a Zotero user?** Skip this part — answer `none` at the zotio prompt (or pass `--zotio-path ""`) and use a best-effort [`on_ready` hook](hooks.md) handoff instead; hook failures never fail or retry the acquisition job.

1. Install `zotio`:

    === "macOS"

        ```bash
        brew install orgmentem/tap/zotio
        ```

    === "Linux"

        Install the `.deb`, `.rpm`, or `.apk` for your architecture from the
        [zotio releases](https://github.com/OrgMentem/zotio/releases). The
        [zotio install guide](https://orgmentem.github.io/zotio/guide/install/)
        gives the commands for each package.

    === "Windows"

        With the Scoop bucket that you added for *papio*:

        ```powershell
        scoop install zotio
        ```

        Or with WinGet:

        ```powershell
        winget install OrgMentem.zotio
        ```

    === "Prebuilt binary or source"

        Follow the [zotio install guide](https://orgmentem.github.io/zotio/guide/install/),
        and put `zotio` on your `PATH`.

2. Open Zotero desktop. In **Settings → Advanced**, turn on **Allow other
   applications to communicate with Zotero**.
3. Set up `zotio` and check it:

    ```sh
    zotio init
    zotio doctor
    ```

    Give any Zotero API key to `zotio`, not to *papio*. *papio* does not store
    Zotero credentials.

After `papio init`, [check the pairing](#check-the-zotio-pairing).

### The browser extension

For automatic downloads, we recommend **Settings → All-sites access** in each
browser profile you use for papers. Turn on **All sites** and confirm the browser
prompt. This lets *papio* read and change data on every HTTPS site in that
profile, including unrelated sites. A separate research profile limits that reach.
To allow individual sites instead, use **Provider access** and allow your library.

*papio* bundles a browser extension that runs in any Chromium browser — Chrome, Edge, Vivaldi, Brave, Opera — or Firefox. It reaches the daemon through a native-messaging connector that `papio init` installs.

=== "Chrome / Chromium"

    1. Install [**papio** from the Chrome Web Store](https://chromewebstore.google.com/detail/papio/npccengdhjmpojpjmjoeeclpdhcjelhf). The store package keeps one fixed extension ID — `npccengdhjmpojpjmjoeeclpdhcjelhf` — across every Chromium browser, and `papio init` uses it by default, so there is nothing to copy.
    2. Open *papio*'s **Settings** and choose site access as described above.

    Store-installed extensions update automatically. (If you install a differently keyed build — e.g. a future Edge Add-ons store copy, which carries a different ID — add its ID to `browser.extension_ids`.)

=== "Firefox"

    1. Install [**papio** from Firefox Add-ons](https://addons.mozilla.org/firefox/addon/papio/). The signed add-on carries the fixed ID `papio@orgmentem.com`, which `papio init` allows by default, so there is nothing to copy.
    2. Open *papio*'s **Settings** and choose site access as described above. For selective access, also allow **Library resolver access**.

    Store-installed add-ons update automatically. Pass `--firefox-extension-id` to `papio init` only when the allowed add-on ID must differ — for example a locally built or self-signed copy. To load a development build instead, open `about:debugging#/runtime/this-firefox`, choose **Load Temporary Add-on**, and select `extension/firefox/manifest.json`; temporary add-ons do not persist across Firefox restarts.

=== "Development install (unpacked)"

    For hacking on the extension itself, load it unpacked from a checkout.
    The manifest points at generated bundles, so build them first:

    ```sh
    cd extension && bun install && bun run build
    ```

    1. Open `chrome://extensions`, enable **Developer mode**, choose **Load unpacked**, and select `extension/` (the extension root — `dist/` is generated, not the load target).
    2. Hand the ID to `papio init --extension-id <id>` — or pass the extension *folder path* instead and *papio* computes the ID itself (macOS/Linux only: Chrome derives unpacked IDs from the load directory, but Windows hashes paths differently, so paste the literal ID there).

    Manually loaded builds do not auto-update; reload after each rebuild.

    **In a separate data directory.** Install the extension once with **Load unpacked** in that browser. Chrome discards [DevTools installations and their permissions](https://github.com/chromium/chromium/blob/main/extensions/browser/extension_prefs.cc#L2707-L2715) at the next start. Keep the extension folder in place. A new path can change the ID. Then follow [Use a separate browser profile](#use-a-separate-browser-profile) from the checkout root, with `extension_id=./extension`.

!!! note "Windows connector refresh"
    On Windows the connector is registered under the current-user registry (`HKCU\Software\{Google\Chrome,Mozilla}\NativeMessagingHosts`) and runs from a copy of the `papio` binary — rerun `papio init` after upgrading *papio* so that copy is refreshed. On macOS and Linux the connector is a symlink and needs no refresh.

### The agent skill

Optional, and only if you drive *papio* from a coding agent: a single
[`SKILL.md`](https://github.com/OrgMentem/papio/blob/main/SKILL.md) in the repo
teaches an agent to drive the CLI directly — no MCP server process or MCP round
trip between the agent and the daemon the CLI already talks to.

**Recommended — the [`skills` CLI](https://skills.sh)** (works across Claude Code,
Cursor, Codex, Cline, opencode, and 40+ agents):

```bash
npx skills add OrgMentem/papio          # detect your agents and install
npx skills add OrgMentem/papio --list   # preview without installing
npx skills add OrgMentem/papio -g       # install globally (all projects)
```

**Manual:**

- **Claude Code:** copy `SKILL.md` into `~/.claude/skills/papio/SKILL.md` (or your
  project's `.claude/skills/papio/`).
- **Any other agent:** point it at the raw file —
  `https://raw.githubusercontent.com/OrgMentem/papio/main/SKILL.md` — or paste it
  into your agent's skill store.

See [Use in a coding agent](agent-skill.md) for how to drive it, and
[MCP tools](../reference/mcp-tools.md) if your host speaks MCP instead of shell.

## 2. Initialize the local profile

Run the guided first-run setup:

```sh
papio init
```

`papio init` writes your configuration, creates the data folder and its database,
checks the `zotio` program, installs the browser connector, and asks: “Check for
*papio* and zotio updates once a day? Queries GitHub releases only; nothing else
is sent. [Y/n]” It defaults to yes and then runs `doctor`. You can run it again
safely — it updates your setup without creating a second profile.

The interactive setup asks for:

1. A contact email for polite API pools.
2. The `zotio` executable and attachment mode (`stored` or `linked-file`).
   Answer `none` for the executable if you don't use Zotero; the
   attachment-mode question is then skipped and `papio doctor` reports zotio as
   `not configured (optional)` rather than failing.
3. Whether to install browser integration.
4. Browser extension identities: the Chrome extension ID (defaults to the
   Chrome Web Store package's fixed ID; only unpacked development builds need
   a different one) and the Firefox add-on ID, which defaults to the built
   add-on's fixed ID, `papio@orgmentem.com`.
5. Institution settings when browser integration is enabled: paste your library's
   discovery or search URL (Primo, SFX, WorldCat, or EBSCO) or the OpenURL base
   directly; *papio* derives the resolver base and, when present, the ProQuest
   account ID. If Zotero is installed with a resolver already configured,
   `papio init` offers it as the default. For scripted setup, use
   `--institution-url`.

For unattended watches, use `papio init --install-service` or run `papio daemon install` later.
See [Keep the background service running](user-guide.md#keep-the-background-service-running).

```sh
papio init --institution-url "https://university.primo.exlibrisgroup.com/discovery/search?vid=UNIV:LIBRARY"
```

For an unattended setup, `--non-interactive` retains existing values unless a
flag overrides them. Use `--skip-browser` to omit Chrome/Firefox and browser-connector
setup:

```sh
papio init --non-interactive --email you@example.org --skip-browser
```

These flags set the corresponding setup values:

| Flag | Value |
| --- | --- |
| `--email` | Contact email for polite API pools. |
| `--zotio-path` | zotio executable path; `--zotio-path ""` disables Zotero integration. |
| `--attachment-mode` | `stored` or `linked-file`. |
| `--institution-url` | Library discovery or search URL (Primo, SFX, WorldCat, EBSCO) or an OpenURL base directly; papio derives the resolver base and, when present, the ProQuest account ID. |
| `--openurl-base` | Institution OpenURL resolver base URL. |
| `--resolver` | Create or update one named institution profile. Omit this flag to edit the default profile. |
| `--institution-name` | Name for institutional sign-in and LibKey library matching. |
| `--openathens-domain` | OpenAthens sign-in domain. OpenAthens takes precedence over EZproxy. Pass `--openathens-domain=""` to clear it. |
| `--ezproxy-prefix` | EZproxy login prefix or a full library link, such as `https://proxy.example.edu/login?url=https://doi.org/`. *papio* discards the destination. Pass an empty value to disable EZproxy. |
| `--shibboleth-entity-id` | Shibboleth IdP entityID for federated login-routing. |
| `--proquest-account-id` | A ProQuest account ID or URL containing `accountid=`. |
| `--libkey-library-id` | Numeric Third Iron library ID or a BrowZine/LibKey.io URL containing `/libraries/<id>`. An empty value disables LibKey and removes this profile's key or reference. |
| `--libkey-mode` | Use `link` for [keyless links](../reference/config-reference.md#browser), `api` for article lookup, or `off` to clear the ID and profile key. |
| `--libkey-key-scope` | Save a new key for one library (`profile`) or a partner key for multiple libraries (`shared`, the default). A profile key takes precedence. |
| `--extension-id` | Chrome extension ID permitted to reach the connector. |
| `--firefox-extension-id` | Firefox add-on ID permitted to reach the connector. |
| `--check-updates` | Allow a once-daily GitHub releases check for new *papio* and zotio versions (default `true`). |
| `--install-service` | Run the daemon as a background service that starts when you sign in, like `papio daemon install` (default `false`). |
| `--non-interactive` | Do not prompt; retain existing values unless a flag overrides them. |
| `--skip-browser` | Skip Chrome extension and connector setup. |

### Check the zotio pairing

Zotero users: run these commands after `papio init`:

```sh
papio zotio preflight              # version and required commands
papio zotio preflight --delivery   # PDF route; does not write to Zotero
```

The first command fails if `zotio` is missing, too old, or lacks a command that
*papio* needs. For a version problem, the error names the program to update.
In `stored` mode, the second command also needs Zotero desktop to be open. In
`linked-file` mode it skips the desktop check. Neither command tests Web API access.

If you installed `zotio` after `papio init`, or moved it:

1. Run `papio init` again. At the zotio prompt, check the path. If the prompt
   shows an old path, enter the new one. For scripts, use
   `papio init --non-interactive --skip-browser --zotio-path /path/to/zotio`.
2. Run `papio daemon stop`. The next command starts the service with the new path.
3. Run both checks again.

Update *papio* and `zotio` separately, then run `papio zotio preflight` after
either update. Some optional features need a newer `zotio` than the basic import
does; the [`[zotio]` settings](../reference/config-reference.md#zotio) give those versions.

### Add another library

To add another library, run `papio init --resolver second` and enter its resolver URL.
Use the same profile name when you request a paper. For example, to set up
keyless links after the first run:

```sh
papio init --non-interactive --resolver second --openurl-base https://resolver.example.edu/openurl --libkey-library-id 1234 --libkey-mode link
```

For article lookup, enter the Third Iron key at the hidden terminal prompt.
For scripts, supply `PAPIO_LIBKEY_API_KEY` through the environment. Never put a key on the command line.
*papio* writes the key to `config.toml` (mode `0600`). Use `papio config credentials migrate` to move it into the OS credential store.

With a shared key and no ID, guided setup looks for your institution by name or resolver domain.
It selects a single match and asks you to choose among multiple matches.
For scripts, use `--libkey-mode api` to request discovery. Supply `--libkey-library-id` if the search cannot identify one library.
A new ID selects `api` when a key exists and `link` otherwise. An explicit mode overrides this choice.
If a daemon already runs, use `papio daemon stop` so the next start reads the new settings.

### Use a separate browser profile

Optional. Use this when you want one browser profile for library work, or one
for each library. For a single everyday browser, `papio init` is enough.
Library work in the browser also needs the `assisted` or `delegated`
[access mode](../concepts/access-modes.md).

Profiles that you switch between inside one running Chromium browser share its
environment, so they cannot have different profile IDs. Give each dedicated
Chromium browser its own user data directory. Firefox needs a separate Firefox
profile instead.

1. **Register the connector.** Do this only for a Chromium browser with its own
   data directory on macOS or Linux. On Windows, and in Firefox, the registration
   from `papio init` covers every profile. Set `CHROME_DATA` to the absolute path
   of the user data directory, not its `Default` subdirectory:

    ```sh
    CHROME_DATA="$HOME/browser-profiles/work-2"
    extension_id=npccengdhjmpojpjmjoeeclpdhcjelhf   # Chrome Web Store build
    hosts="${CHROME_DATA:?Set the user data directory}/NativeMessagingHosts"
    papio native-host install --manifest-dir "$hosts" --extension-id "$extension_id"
    papio native-host status --manifest-dir "$hosts" --extension-id "$extension_id" --json
    ```

    Check that `manifest_matches` is `true`. The command reuses the connector from
    `papio init` and leaves other browsers alone. The extension ID must already
    be in `browser.extension_id` or `browser.extension_ids`.

2. **Map the profile to a library.** Choose an ID such as `work-2`: lowercase
   letters, digits, hyphens or underscores, starting with a letter or digit. Add
   it to `config.toml`, with the name of a library that you already set up:

    ```toml
    [browser.profile_resolvers]
    work-2 = "default"
    ```

    `default` is the library from the first `papio init`. For another library, use
    its `--resolver` name. Then run `papio daemon stop` to load the change on the
    next start. Skip this step, and leave `BROWSER_PROFILE_ID` unset in the next
    one, if the browser can serve any library.

3. **Start the browser with that ID.** Quit any copy that already uses the
   profile, because a running browser keeps its old environment. Set `BROWSER` to
   the browser program, for example
   `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome` on macOS:

    === "Chromium on macOS or Linux"

        ```sh
        BROWSER_PROFILE_ID=work-2 "$BROWSER" --user-data-dir="$CHROME_DATA"
        ```

    === "Firefox on macOS or Linux"

        Set `FIREFOX_PROFILE` to the directory of an existing Firefox profile:

        ```sh
        BROWSER_PROFILE_ID=work-2 "$BROWSER" --profile "$FIREFOX_PROFILE"
        ```

    === "Chromium on Windows"

        Set `$browser` to the full path of the browser program. In a new
        PowerShell window:

        ```powershell
        $env:BROWSER_PROFILE_ID = "work-2"
        & $browser --user-data-dir="$HOME\browser-profiles\work-2"
        ```

    Start the browser this way each time, for example from a small script. If you
    open it from its usual icon, it does not get the ID.

4. **Install the extension in that profile.** Extensions and site permissions
   belong to one profile. Follow [The browser extension](#the-browser-extension)
   in this browser, and allow the sites that you need. Then sign in to your library.
5. **Check the connection.** Run `papio browser sessions`. The list shows each
   connected browser, but not its profile ID. Then run
   `papio doctor --unattended` to check the library route.
   [Check readiness](#3-check-readiness) explains what that check needs.

An ID that is empty, invalid or not in the table gets no automatic library work.
The ID does not sign you in or grant site access. See
[how *papio* chooses a browser](../concepts/browser-handoff.md#one-browser-receives-handoffs-every-browser-can-still-act).

To disconnect only the browser from step 1, run
`papio native-host uninstall --manifest-dir "$hosts"`.

## 3. Check readiness

Run the health check after setup, especially after changing configuration:

```sh
papio doctor
```

It checks *papio* itself plus the pieces it depends on: your configuration, the
background service and browser extension, the connector, and zotio.

For unattended library access, run `papio doctor --unattended`. This extra check
does not change settings, open tabs, grant site access or import a paper.

1. Review the access mode and the drive. Choose delegated access only if you
   want *papio* to act on your behalf. Leave the drive off for manual opens.
2. Open the browser for your library. Run `papio browser sessions` to see
   which browser handles papers. A connected browser does not prove a sign-in.
3. Sign in through your library. Try one paper that your library provides.
   In the extension, allow only the sites that you need.
4. If you use automatic Zotero import, run `papio zotio preflight --delivery`
   to check the route. For stored files, open Zotero desktop first.

The extra check fails without recent sign-in evidence for at least one active
route. Other libraries can still show warnings. A signed-in library page does
not guarantee access to every paper. A site warning counts waiting papers
with a recent permission error. Only the browser knows the current permissions.

## 4. Acquire a first paper

Queue one DOI and wait for its job to settle:

```sh
papio acquire <doi> --wait
```

*papio* also ingests standard bibliographic batches—RIS, BibTeX, CSL-JSON, and
MEDLINE/NBIB—through `acquire --batch`:

```sh
papio acquire --batch refs.ris --label "thesis background"
```

A validated PDF is held in *papio*'s content-addressed artifact store. Choose
where to offer it:

=== "Zotero"

    ```sh
    papio zotio plan <job-id>                              # preview the exact changes
    papio zotio apply <plan-id> --confirm-sha256 <sha256>   # applies exactly that preview
    ```

    `acquire --auto-import` routes through the same plan/apply machinery.

=== "papis"

    ```toml
    [hooks]
    on_ready = 'papis add --from doi "$PAPIO_DOI" "$PAPIO_PDF"'
    ```

    This is a best-effort handoff. If the hook fails, *papio* records the
    failure without failing or retrying the acquisition job.

=== "Plain folder"

    ```toml
    [hooks]
    on_ready = 'cp "$PAPIO_PDF" "$HOME/Papers/"'
    ```

=== "Your own script"

    ```toml
    [hooks]
    on_ready = '/usr/local/bin/file-paper.sh'
    ```

    The job's identity arrives in `PAPIO_DOI`, `PAPIO_TITLE`, `PAPIO_PDF`, and
    `PAPIO_SHA256`; the full contract is in [filing & hooks](hooks.md).

Next, choose an [access mode](../concepts/access-modes.md), follow the
[User guide](user-guide.md) for discovery and browser handoffs, or review every
setting in the [configuration reference](../reference/config-reference.md).
