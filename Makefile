.PHONY: build test vet identity-corpus openalex-yield live-cohort docs-gen docs-build docs-serve ext-bump hooks dev-deploy store-assets launch-demo-env

build:
	go build ./...

# -race because CI runs -race, and a suite that is green without it proves less
# than it looks: two shipped defects (a double cmd.Wait on one *exec.Cmd, and a
# ProcessState read racing the reaper that writes it) were invisible locally and
# caught only by CI. Matching the flag here is what makes "suite green" mean the
# same thing in both places.
test:
	go test -race ./...

vet:
	go vet ./...

# Measure the PDF identity rules against the operator's own Zotero library:
# every paper against its own metadata must pass, against every other paper's
# must not. Reports the wrong-accept count the windows in internal/pdf/identity.go
# are tuned against. Run it before AND after touching those rules; see
# dev/identity-corpus.md. Pass -candidates to measure the OTHER rule instead —
# pdf.SelectAutoBindCandidate choosing one candidate from a pool of N, over the
# DOI-less subset — which reports wrong-BINDS per document and reads the live
# papio store read-only for its backlog arm. Output names your own library —
# never commit a run.
identity-corpus:
	go run ./cmd/identity-corpus

# Label the composite review file the candidate-binding measurement needs: the
# proposer's flagged rows plus an audit sample it did NOT flag, which is what
# bounds recall. One keystroke per row, resumable, saved after every answer.
# Until these are labelled the composite arm measures nothing and "composites
# are rare in this library" is unfalsifiable. Shows the extracted text the
# identity rules actually read, not the rendered PDF, so a label cannot rest on
# evidence the rule cannot see. Reads your own library — never commit the file.
composite-labels: LABELS ?= dev/scratch/labels/composites.json
composite-labels:
	@test -f $(LABELS) || go run ./cmd/identity-corpus -candidates -composite-labels $(LABELS)
	go run ./cmd/composite-label -labels $(LABELS)

# Measure the yield of OpenAlex's title.search query shape against your own
# papio store: accepted artifacts attributable to a title search, per
# title.search credit spent. Free, read-only, no provider requests — see
# dev/openalex-yield.md. Pass -compare -confirm-spend to ALSO run the paid
# three-shape comparison (spends real OpenAlex credits; refuses without
# -confirm-spend). Output names your own library — never commit a run.
openalex-yield:
	go run ./cmd/openalexyield

# Measure what papio does UNATTENDED against a cohort of real works, through
# the running daemon: real resolvers, real providers, the real browser bridge.
# The live counterpart to `papio bench`, which is hermetic and so can see none
# of the failures that matter in the field. Reports WRONG ACCEPTS first — the
# unconditional gate — then autonomous completions, then why each work
# stopped. Submits REAL jobs with auto_import off and cancels the ones that
# produced no artifact; see dev/live-cohort.md. A cohort built from your own
# backlog names your own papers — keep it in dev/scratch and never commit it.
live-cohort: COHORT ?= dev/cohorts/open-access-v1.json
live-cohort:
	go run ./cmd/live-cohort -cohort $(COHORT)

# Regenerate the code-generated reference page (docs/reference/commands.md) from
# the cobra command tree. Drift-gated in CI — run after any command/flag change.
docs-gen:
	go run ./cmd/docs-gen

# Build the static site (regenerates the command reference first).
# Requires the docs toolchain: pip install -r docs/requirements.txt
docs-build: docs-gen
	zensical build

# Live-preview the site locally (regenerates the command reference first).
docs-serve: docs-gen
	zensical serve

# Bump the browser-extension version in BOTH files that must move together
# (extension/manifest.json + extension/package.json — CI's compat preflight
# fails if they differ). Usage: make ext-bump VERSION=0.3.2
ext-bump:
ifndef VERSION
	$(error usage: make ext-bump VERSION=x.y.z)
endif
	python3 scripts/release_metadata.py bump-extension --repo-root . --version $(VERSION)

# Enable the committed git hooks (.githooks/) for this clone. One-time setup;
# pre-commit = identity guard + gofmt + staged secret scan, pre-push = vet +
# compat preflight. CI remains the authority.
hooks:
	git config core.hooksPath .githooks

# Local dev deploy of the daemon + native host + extension in one atomic step, so
# no manual step (extension build, binary rebuild, symlink repoint, host restart,
# extension reload) gets skipped. Installs the daemon to a stable path under $HOME
# that Homebrew never touches — pinning the native host there avoids the
# dangling-symlink disconnect you get when it resolves to a versioned Caskroom path
# that `brew upgrade` later deletes. Rebuilds the extension FIRST so a broken
# extension build aborts before the daemon binary is swapped in, never leaving a
# half-deployed (new daemon, stale extension) pair on disk — see the "Optional
# field" note in AGENTS.md for why that pairing matters. Still reload the unpacked
# extension by hand afterward (make cannot reach into the browser).
# Usage: make dev-deploy            (installs to ~/.local/bin/papio)
#        make dev-deploy DEV_BIN=/custom/path/papio
DEV_BIN ?= $(HOME)/.local/bin/papio
# A stable signing identity makes macOS TCC grants survive dev rebuilds. Keep
# the workstation-specific identity outside the repository:
#   DEV_CODESIGN_IDENTITY := My Local Code Signing
DEV_CODESIGN_CONFIG ?= $(HOME)/.config/papio/dev.mk
-include $(DEV_CODESIGN_CONFIG)
DEV_CODESIGN_IDENTITY ?=
DEV_CODESIGN_IDENTIFIER ?= com.orgmentem.papio.dev
# Stamp the NEXT patch as a prerelease (v0.18.0 -> 0.18.1-dev.<sha>), never the
# released tag itself. `0.18.0-dev.<sha>` is semver-LOWER than `0.18.0`, and the
# extension's MIN_DAEMON_VERSION floor (extension/src/background.ts) compares
# prereleases: stamping the tag made every post-release dev build report
# `daemon_outdated`, which silently disables every gated capability
# (page capture, triage snapshots, activity feed, session evidence) while
# `papio doctor` still prints "extension connected".
# A tagless or shallow checkout used to collapse this to the bare string
# `-dev.<sha>`, which parseSemver rejects — and isSemverLowerThan returns false
# on an unparseable version, so the build would have sailed past the floor
# reporting `connected`. That is this bug with the sign flipped: silently wrong
# instead of silently disabled. Fall back to a floor-satisfying 0.0.0 and say so,
# so a mis-stamped build is loud at the terminal rather than quiet in the browser.
DEV_TAG := $(shell git describe --tags --abbrev=0 --match 'v*' 2>/dev/null | sed 's/^v//')
ifeq ($(strip $(DEV_TAG)),)
DEV_VERSION ?= 0.0.0-dev.$(shell git rev-parse --short HEAD)
$(warning no v* tag found: stamping $(DEV_VERSION), which is BELOW the extension's MIN_DAEMON_VERSION floor and will report daemon_outdated. Fetch tags with `git fetch --tags`.)
else
DEV_VERSION ?= $(shell echo '$(DEV_TAG)' | awk -F. '{print $$1"."$$2"."$$3+1}')-dev.$(shell git rev-parse --short HEAD)
endif

dev-deploy:
	@# Build BOTH extension bundles (Chrome dist/ + Firefox firefox/) before touching the
	@# daemon binary — a broken extension build fails the deploy instead of leaving a
	@# newer daemon paired with a stale loaded extension.
	cd extension && bun run build
	@mkdir -p $(dir $(DEV_BIN))
	go build -ldflags "-X papio/internal/api.Version=$(DEV_VERSION)" -o $(DEV_BIN).new ./cmd/papio
	@if [ -n "$(DEV_CODESIGN_IDENTITY)" ]; then \
		codesign --force --sign "$(DEV_CODESIGN_IDENTITY)" \
			--identifier "$(DEV_CODESIGN_IDENTIFIER)" "$(DEV_BIN).new"; \
	fi
	@# macOS SIGKILLs an overwritten signed-binary inode; rm then mv for a fresh one.
	rm -f $(DEV_BIN)
	mv $(DEV_BIN).new $(DEV_BIN)
	@# Reinstall a matching service before any client can start an unmanaged daemon.
	$(DEV_BIN) daemon stop --deploy
	@# Pins the host symlink to $(DEV_BIN) (this binary) — stable across brew upgrades.
	$(DEV_BIN) native-host install
	@# Drop any running host so the browser respawns it from the new binary.
	-pkill -f papio-native-host
	@# A normal read autostarts the new daemon and runs migrations; doctor itself never autostarts.
	@$(DEV_BIN) jobs list --json >/dev/null
	$(DEV_BIN) doctor
	@echo "dev-deploy: $(DEV_VERSION) -> $(DEV_BIN) (host symlink repointed)"
	@# Used to need a manual click; a click on Chrome's Reload button reports success even when it silently does nothing — papio browser reload instead reports the NEW browser session id as proof the new bundle is live.
	@# Prefixed with - so dev-deploy still succeeds with no browser connected or with a store-installed extension (the extension refuses dev_reload unless the browser reports it as an unpacked development load).
	-$(DEV_BIN) browser reload
	@echo "dev-deploy: manual fallback if reload was refused or no browser connected — Chrome: chrome://extensions -> Reload; Firefox: about:debugging -> This Firefox -> Reload"

# Regenerate every Chrome Web Store visual asset (3 screenshots + 2 promo tiles)
# from the real extension UI. Outputs to extension/web-ext-artifacts/store-assets/
# (git-ignored). Requires system Chrome and ImageMagick. Run after UI changes.
store-assets:
	cd extension && bun run capture:store

# Provision the isolated launch-demo rehearsal environment (separate Zotero
# profile on connector port 23119, credential-clearing zotio wrapper, pristine
# library snapshot). The plan and gates live in dev/active/launch-demo.md.
# Pass a subcommand: make launch-demo-env ARGS=status
launch-demo-env:
	scripts/launch-demo-env.sh $(or $(ARGS),init)
