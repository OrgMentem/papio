#!/usr/bin/env bash
# Sign and submit the papio Firefox extension to addons.mozilla.org (AMO).
#
#   extension/scripts/submit-firefox.sh [listed|unlisted]
#
# listed (default): submits the built version for AMO review. The FIRST listed
#   submission creates the public listing; the signed .xpi may not be available
#   immediately (review can take days). Store-installed users auto-update.
# unlisted: self-distribution signing; the signed .xpi lands in
#   web-ext-artifacts/ for manual `about:addons` installation.
#
# The Firefox bundle is produced by bun (build.ts, IIFE background), so AMO
# reviewers cannot read the shipped code directly. This script therefore also
# builds a human-readable source archive and passes it with --upload-source-code
# (an AMO requirement for processed sources). See docs/amo-listing.md for the
# listing text and reviewer build instructions.
#
# A version number AMO has already seen — on either channel, listed or
# unlisted — is rejected outright, so this script asks scripts/amo-status.ts
# first and stops before building; run `bun run status:firefox` any time to see
# the listing's versions and what is still in AMO's review queue.
#
# AMO API credentials come from extension/.env:
#   WEB_EXT_API_KEY     JWT issuer   (addons.mozilla.org -> Manage API Keys)
#   WEB_EXT_API_SECRET  JWT secret
set -Eeuo pipefail

CHANNEL="${1:-listed}"
case "$CHANNEL" in
  listed | unlisted) ;;
  *)
    echo "usage: $(basename "$0") [listed|unlisted]" >&2
    exit 64
    ;;
esac

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
EXTENSION_DIR=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd -P)
cd "$EXTENSION_DIR"

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi
if [[ -z "${WEB_EXT_API_KEY:-}" || -z "${WEB_EXT_API_SECRET:-}" ]]; then
  echo "error: WEB_EXT_API_KEY / WEB_EXT_API_SECRET missing (set them in extension/.env)" >&2
  echo "       generate a key at https://addons.mozilla.org/developers/addon/api/key/" >&2
  exit 1
fi

# Preflight: AMO rejects a version number that was ever uploaded on either
# channel, and web-ext only discovers that after building, packaging the
# reviewer source archive, and signing. Ask AMO first.
echo "==> checking AMO listing status"
set +e
bun run "$SCRIPT_DIR/amo-status.ts" --gate
status_exit=$?
set -e
case $status_exit in
  0) ;;
  3)
    echo "error: this version already exists on AMO; bump the version and re-run" >&2
    exit 1
    ;;
  *)
    echo "error: could not read the AMO listing status (exit $status_exit)" >&2
    exit 1
    ;;
esac

VERSION=$(python3 -c "import json; print(json.load(open('manifest.json'))['version'])")

# The build stamps the background script with its source revision. A reviewer has
# no repository to derive it from, so the archive carries the same value. Pass
# it to the build explicitly: build.ts then refuses a checkout that has moved.
REVISION=$(bun run build.ts --print-revision)
if [[ $REVISION == *_dirty ]]; then
  echo "error: commit the extension build inputs before submitting to AMO" >&2
  exit 1
fi
if [[ -n $REVISION ]]; then
  export PAPIO_EXTENSION_REVISION="$REVISION"
fi

echo "==> building extension (Chrome dist/ + Firefox firefox/)"
bun run build

SOURCE_ZIP="$EXTENSION_DIR/web-ext-artifacts/papio-firefox-source-${VERSION}.zip"
mkdir -p web-ext-artifacts
rm -f "$SOURCE_ZIP"
echo "==> packaging reviewer source archive $SOURCE_ZIP"
# Human-readable inputs needed to reproduce the shipped bundle. Excludes build
# outputs (dist/, firefox/), the dev profile, secrets, and node_modules.
source_entries=(manifest.json build.ts package.json tsconfig.json bun.lock web-ext-config.mjs src tools/page-spike-delivery.ts)
[[ -d icons ]] && source_entries+=(icons)
[[ -d test ]] && source_entries+=(test)
[[ -f docs/amo-listing.md ]] && source_entries+=(docs/amo-listing.md)
zip -X -q -r "$SOURCE_ZIP" "${source_entries[@]}"
if [[ -n $REVISION ]]; then
  evidence_dir=$(mktemp -d)
  trap 'rm -rf "$evidence_dir"' EXIT
  printf '%s\n' "$REVISION" >"$evidence_dir/SOURCE_REVISION"
  zip -X -q -j "$SOURCE_ZIP" "$evidence_dir/SOURCE_REVISION"
fi

# The bundle and the archive were read from the working tree at different
# moments. Stop before upload if it changed revision, or if another build (a
# running `bun run dev`, for example) replaced the stamped bundle.
revision_now=$(bun run build.ts --print-revision)
if [[ $revision_now != "$REVISION" ]]; then
  echo "error: source revision changed during the build: '${REVISION:-unknown}' -> '${revision_now:-unknown}'" >&2
  exit 1
fi
if [[ -n $REVISION ]]; then
  stamped=$(grep -oE "${REVISION}(_dirty)?" firefox/dist/background.js | sort -u || true)
  if [[ $stamped != "$REVISION" ]]; then
    echo "error: firefox/dist/background.js is not stamped with $REVISION" >&2
    exit 1
  fi
fi

echo "==> web-ext sign (channel=$CHANNEL) from firefox/"
sign_args=(
  --channel="$CHANNEL"
  --source-dir="firefox"
  --artifacts-dir="web-ext-artifacts"
  --upload-source-code="$SOURCE_ZIP"
  --api-key="$WEB_EXT_API_KEY"
  --api-secret="$WEB_EXT_API_SECRET"
  # Return once the version is submitted; listed review is a multi-day human
  # step, so don't block the shell polling for approval.
  --approval-timeout=0
)
# Listed versions require a license (AMO rejects the version without one);
# amo-metadata.json carries it. Unlisted self-distribution does not need it.
if [[ $CHANNEL == listed ]]; then
  sign_args+=(--amo-metadata="amo-metadata.json")
fi
bunx web-ext sign "${sign_args[@]}"

echo "==> done. Artifacts in extension/web-ext-artifacts/"
