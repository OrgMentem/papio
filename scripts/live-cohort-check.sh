#!/usr/bin/env bash
# Schedule only after reviewing the real-job side effects in dev/live-cohort.md.
set -euo pipefail
umask 077

usage() {
    echo 'Usage: live-cohort-check.sh [--live --resolver NAME] [--baseline FILE]'
    echo 'Default: dry run. --live submits real jobs and retains acquired PDFs.'
}

live=false
resolver=
baseline=
while (($#)); do
    case $1 in
        --live) live=true ;;
        --resolver|--baseline)
            if [[ ! ${2-} =~ [^[:space:]] || $2 == -* ]]; then
                usage >&2
                exit 2
            fi
            if [[ $1 == --resolver ]]; then
                resolver=$2
            else
                baseline=$2
            fi
            shift ;;
        --help|-h) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
    shift
done
if $live && [[ -z $resolver ]]; then
    usage >&2
    exit 2
fi
if [[ -n $baseline ]]; then
    if [[ ! -f $baseline || ! -r $baseline || ! -s $baseline ]]; then
        echo 'Supply a readable, nonempty baseline report.' >&2
        exit 2
    fi
    [[ $baseline == /* ]] || baseline=$PWD/$baseline
fi

cd "$(dirname "$0")/.."
cohort=dev/cohorts/sentinel-v1.json
output=dev/scratch/live-cohort-check
budget=8m
# A larger replacement file must not turn a scheduled check into a bulk run.
jq -e '.id == "live-sentinel-v1" and (.works | length == 6)' "$cohort" >/dev/null || {
    echo 'Expected the six-work sentinel cohort. Check the file and jq installation.' >&2
    exit 1
}
if ! $live; then
    echo "Dry run: $cohort (6 works, $budget per work), output under $output."
    if [[ -n $baseline ]]; then echo 'Compare with the baseline after success.'; fi
    echo 'No jobs submitted. Supply --live --resolver NAME to run.'
    exit 0
fi

mkdir -p "$output"
lock=$output/.lock
if ! mkdir "$lock"; then
    echo 'Cannot take the sentinel lock. Check for an active run.' >&2
    exit 1
fi
trap 'rmdir "$lock"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

run=$(mktemp -d "$output/$(date -u +%Y%m%dT%H%M%SZ).XXXXXX")
echo "Sentinel results: $run"
# Keep job details and resolver diagnostics out of cron mail. Preserve partial reports.
go run ./cmd/live-cohort -cohort "$cohort" -resolver "$resolver" -budget "$budget" -json \
    >"$run/partial.json" 2>"$run/run.log" || {
    echo "Measurement failed. See $run/run.log" >&2
    exit 1
}
if ! jq -e --slurpfile panel "$cohort" '
    (.journal_failures | length) == 0 and (.skipped | length) == 0 and
    ([.results[].key] | sort) == ([$panel[0].works[].key] | sort)
' "$run/partial.json" >/dev/null 2>>"$run/run.log"; then
    echo "Incomplete sentinel. Inspect $run/partial.json for skips and journal failures." >&2
    exit 1
fi
mv "$run/partial.json" "$run/report.json"
if [[ -n $baseline ]]; then
    go run ./cmd/live-cohort-compare -baseline "$baseline" -current "$run/report.json" \
        >"$run/comparison.txt" 2>"$run/compare.log" || {
        echo "Comparison returned nonzero. See $run/comparison.txt and $run/compare.log" >&2
        exit 1
    }
fi
