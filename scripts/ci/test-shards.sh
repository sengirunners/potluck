#!/usr/bin/env bash
# test-shards.sh PKG N: prints N lines, each a go test -run pattern naming a share of PKG's top-level tests, examples
# and fuzz targets (go test -list), dealt out in name order one at a time. Every name is in exactly one line, so N
# go test runs of PKG with these patterns run the whole package. A package's tests run one at a time inside its one
# test binary; ci.yml runs the slow packages as N binaries at once, which is where most of their time goes.
# Fails when PKG lists no tests (a pattern of nothing would run nothing and pass).
set -euo pipefail
pkg=${1:?usage: test-shards.sh PKG N}
n=${2:?usage: test-shards.sh PKG N}
names=$(go test -list . "$pkg" | grep -E '^(Test|Example|Fuzz)' || true)
[ -n "$names" ] || { echo "test-shards: $pkg lists no tests" >&2; exit 1; }
printf '%s\n' "$names" | sort | awk -v n="$n" '
  { i = (NR - 1) % n; s[i] = (i in s) ? s[i] "|" $0 : $0 }
  END { for (i = 0; i < n; i++) if (i in s) print "^(" s[i] ")$" }'
