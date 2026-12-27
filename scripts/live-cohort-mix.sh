#!/bin/sh
# Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
# Emit a private benchmark to stdout. Never submit it or put it in the tree.
set -eu
exec jq -es '
  if length != 2 or any(.[]; .schema_version != "papio-bench-cohort/1")
    or (.[0].works | length) != 30 or (.[1].works | length) != 18
  then error("expected a private 30-work cohort and the public 18-work baseline") end
  | {schema_version: .[0].schema_version, id: "reliability-48-v1",
     description: "Private failure panel plus public controls. Expectations from the source cohorts.",
     works: (.[0].works + .[1].works)}
  | if (.works | unique_by(.key) | length) != 48
       or (.works | unique_by(.request.doi | ascii_downcase) | length) != 48
    then error("duplicate key or DOI") end
' "${1:?supply a private 30-work cohort}" dev/cohorts/open-access-v1.json
