#!/usr/bin/env bash
# ci-shard.sh <shard> <total> — print the test packages assigned to one
# parallel CI shard (1-based). Packages are greedily packed into `total`
# bins, heaviest first, using the total line count of their *_test.go files
# as the weight. Every package with tests is included automatically, so new
# test packages need no workflow edit.
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <shard> <total>" >&2
  exit 2
fi
shard=$1
total=$2
if ! [[ $shard =~ ^[1-9][0-9]*$ && $total =~ ^[1-9][0-9]*$ ]] || ((shard > total)); then
  echo "shard must be 1..total with total >= 1 (got shard=$shard total=$total)" >&2
  exit 2
fi

go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}|{{.Dir}}{{end}}' ./... |
  while IFS='|' read -r pkg dir; do
    [[ -n "$pkg" ]] || continue
    lines=$(find "$dir" -maxdepth 1 -name '*_test.go' -exec cat {} + | wc -l)
    printf '%s %s\n' "$lines" "$pkg"
  done |
  LC_ALL=C sort -k1,1nr -k2,2 |
  awk -v shard="$shard" -v total="$total" '
    {
      best = 0
      for (i = 1; i < total; i++) {
        if (w[i] < w[best]) best = i
      }
      w[best] += $1
      items[best] = items[best] (items[best] == "" ? "" : " ") $2
    }
    END {
      if (shard - 1 in items) print items[shard - 1]
    }
  '
