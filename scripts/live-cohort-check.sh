#!/usr/bin/env bash
# See dev/live-cohort.md for real-job side effects.
set -euo pipefail
umask 077

usage() {
    echo 'Usage: live-cohort-check.sh [--live --resolver NAME] [--authenticated PANEL] [--baseline FILE]'
    echo 'Default: dry run. --live submits real jobs and retains acquired PDFs.'
}

live=false
resolver=
baseline=
panel=
while (($#)); do
    case $1 in
        --live) live=true ;;
        --resolver|--baseline|--authenticated)
            if [[ ! ${2-} =~ [^[:space:]] || $2 == -* ]]; then
                usage >&2
                exit 2
            fi
            if [[ $1 == --resolver ]]; then
                resolver=$2
            elif [[ $1 == --authenticated ]]; then
                panel=$2
                [[ $panel == /* ]] || panel=$PWD/$panel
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
set --
if [[ -n $panel ]]; then
    cohort=$panel
    budget=30m
    set -- -authenticated -park-settle 15m
    jq -e '(.works | type == "array" and length > 0 and length <= 48)' "$cohort" >/dev/null 2>&1 || {
        echo 'Supply an authenticated panel of 1 to 48 works.' >&2
        exit 2
    }
elif ! jq -e '.id == "live-sentinel-v1" and (.works | length == 6)' "$cohort" >/dev/null; then
    echo 'Expected the six-work sentinel cohort. Check the file and jq installation.' >&2
    exit 1
fi
if [[ -n $baseline ]]; then
    # Reject obvious mismatches before spending a provider request. The Go
    # comparator checks the full request digest and observed evidence later.
    if ! jq -es --slurpfile panel "$cohort" --arg resolver "$resolver" \
        --arg mode "$panel" --arg budget "${budget}0s" '
        length == 1 and (.[0] |
            .cohort_id == $panel[0].id and
            (.panel_sha256 | test("^[0-9a-f]{64}$")) and
            ($resolver == "" or .resolver == $resolver) and
            .authenticated == ($mode != "") and .force == false and
            .per_work_budget == $budget and .poll == "2s" and .rpc_timeout == "30s" and
            .park_settle == (if $mode == "" then "1m0s" else "15m0s" end) and
            (.skipped | length) == 0 and (.journal_failures | length) == 0 and
            .stop_rule.stopped == null and
            .measured == ($panel[0].works | length) and
            all(.results[]; .outcome != "withheld") and
            all(.results[]; .auto_import == false and
                ((has("audited_import") | not) or .audited_import == false) and
                .created_by_run == true and
                (.request_id | test("^[^[:space:]]+$")) and (.job_id | test("^[^[:space:]]+$"))) and
            ([.results[].request_id] | unique | length) == .measured and
            ([.results[] | .job_id, (.corrected_job_id // empty)] | length == (unique | length)) and
            ([.results[] | [.key, .expected_class]] | sort) ==
                ([$panel[0].works[] | [.key, .expected_class]] | sort))
    ' "$baseline" >/dev/null 2>&1; then
        echo 'Baseline does not match this check. No jobs submitted.' >&2
        exit 2
    fi
fi
if ! $live; then
    echo "Dry run: $(jq '.works | length' "$cohort") works, $budget per work, output under $output."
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
if [[ -n $baseline ]]; then
    # The display keys can stay the same when a citation or its source changes.
    # Validate the full digest offline before opening the provider window.
    go run ./cmd/live-cohort-replay -cohort "$cohort" -panel-only "$baseline" \
        >/dev/null 2>"$run/baseline.log" || {
        echo "Cannot validate the baseline. See $run/baseline.log. No jobs submitted." >&2
        exit 2
    }
fi
if [[ -n ${PAPIO_PROVIDER_BUDGET_DIR:-} ]]; then
    python3 scripts/cohort-requests.py "$PAPIO_PROVIDER_BUDGET_DIR" >"$run/before.json"
fi
# Keep job details and resolver diagnostics in private files. Preserve partial reports.
go run ./cmd/live-cohort -cohort "$cohort" -resolver "$resolver" -budget "$budget" -json "$@" \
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
if [[ -n ${PAPIO_PROVIDER_BUDGET_DIR:-} ]]; then
    python3 scripts/cohort-requests.py "$PAPIO_PROVIDER_BUDGET_DIR" \
        --compare "$run/before.json" "$run/report.json" >"$run/requests.tmp" || {
        echo 'Report saved. Cannot measure provider traffic. Do not rerun the panel for this error.' >&2
        exit 1
    }
    mv "$run/requests.tmp" "$run/requests.json"
fi
if [[ -n $panel && -z $baseline ]] && ! jq -e '
    .authenticated and .fresh_institutional_verified > 0 and .wrong_accepts == 0 and
    all(.results[] | select(.outcome == "autonomous_ready" or .outcome == "assisted_ready" or .late_completion);
        .verified_full_text and .independent_audit.bytes == "intact" and .independent_audit.identity == "match")
' "$run/report.json" >/dev/null; then
    echo "Inconclusive institutional access or PDF evidence. Inspect $run/report.json." >&2
    exit 1
fi
if [[ -n $baseline ]]; then
    go run ./cmd/live-cohort-compare -cohort "$cohort" -baseline "$baseline" -current "$run/report.json" \
        >"$run/comparison.txt" 2>"$run/compare.log" || {
        echo "Comparison returned nonzero. See $run/comparison.txt and $run/compare.log" >&2
        exit 1
    }
fi
