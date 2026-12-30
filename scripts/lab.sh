#!/bin/bash
# macOS: scripts/lab.sh [-run TestAcquisition/redirect]
# LAB_BATCH=30 scripts/lab.sh runs all three paths ten times in one browser.
# Set LAB_CHROME to a local Chrome for Testing executable if not in Puppeteer's cache.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ -z ${LAB_CHROME:-} ]]; then
  for chrome in "$HOME"/.cache/puppeteer/chrome/*/*/*.app/Contents/MacOS/'Google Chrome for Testing'; do
    [[ ! -x $chrome ]] || LAB_CHROME=$chrome
  done
fi
[[ -x ${LAB_CHROME:-} && ${LAB_CHROME##*/} = 'Google Chrome for Testing' ]] || { echo 'Set LAB_CHROME to Chrome for Testing' >&2; exit 1; }
[[ $LAB_CHROME = /* ]] || LAB_CHROME="$PWD/$LAB_CHROME"
for tool in sandbox-exec bun go pdftotext pdfinfo; do command -v "$tool" >/dev/null; done
export LAB_CHROME GOMAXPROCS=2 GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local TMPDIR=/tmp
umask 077
LAB_ROOT=$(mktemp -d /tmp/papio-lab.XXXXXXXX)
trap 'rm -rf "$LAB_ROOT"' EXIT
go build -p 2 -o "$LAB_ROOT/papio" ./cmd/papio
# A hard link keeps the host basename after symlink resolution. If the
# daemon dies, the host cannot autostart an unsupervised replacement.
ln "$LAB_ROOT/papio" "$LAB_ROOT/papio-native-host"
# Run the normal bundler without writing into a developer's loaded extension.
mkdir "$LAB_ROOT/extension"
for input in src tools icons node_modules; do ln -s "$PWD/extension/$input" "$LAB_ROOT/extension/"; done
cp extension/{manifest.json,build.ts} "$LAB_ROOT/extension/"
# The staged copy has no repository, so tell it which source it was built from.
revision=$(cd extension && bun --no-install build.ts --print-revision)
(cd "$LAB_ROOT/extension" && env -i HOME="$LAB_ROOT" PATH="$PATH" ${revision:+PAPIO_EXTENSION_REVISION="$revision"} bun --no-install build.ts)
rm "$LAB_ROOT/extension/"{src,tools,node_modules,build.ts}
go test -race -p 2 -count=1 -timeout 30m -v ./dev/lab "$@" -lab-root="$LAB_ROOT"
# go test exits zero even if -run selected no test or no matching subtest.
[[ -f "$LAB_ROOT/completed" ]] || { echo 'No acquisition ran. Check -run and LAB_BATCH.' >&2; exit 1; }
